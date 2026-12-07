// Copyright 2026 The Zenlayer Authors
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/apis/network/v1alpha1"
	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/daemon/types"
	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/tracing"
	zecTypes "github.com/zenlayer/zenlayer-vpc-cni-k8s/types"
)

// ---- who may still use an address ----

// podHoldOf carries ownerStillExists' contract plus the address question:
// whatever cannot be answered is an error, which callers take as holding.
// Offline, a cache miss is not looked up.
func TestPodHoldOf(t *testing.T) {
	withIPs := func(p *corev1.Pod, ips ...string) *corev1.Pod {
		for _, ip := range ips {
			p.Status.PodIPs = append(p.Status.PodIPs, corev1.PodIP{IP: ip})
		}
		return p
	}
	for _, tc := range []struct {
		name    string
		owner   string
		fake    *ownerK8s
		want    bool
		offline bool
	}{
		{"same name, new address", "default/web-0", &ownerK8s{cached: true, pod: withIPs(&corev1.Pod{}, "10.0.0.99")}, false, false},
		{"still has it", "default/web-0", &ownerK8s{cached: true, pod: withIPs(&corev1.Pod{}, "10.0.0.21")}, true, false},
		{"no address yet", "default/web-0", &ownerK8s{cached: true, pod: &corev1.Pod{}}, true, false},
		{"finished long ago", "default/web-0", &ownerK8s{cached: true, pod: withIPs(finishedPod(time.Hour), "10.0.0.21")}, false, false},
		{"cache miss, api has it", "default/web-0", &ownerK8s{pod: withIPs(&corev1.Pod{}, "10.0.0.21")}, true, false},
		{"definitely gone", "default/web-0", &ownerK8s{}, false, false},
		{"api refused", "default/web-0", &ownerK8s{liveErr: k8sErrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "web-0", errors.New("rbac"))}, true, false},
		{"api timed out", "default/web-0", &ownerK8s{blockGet: true}, true, false},
		{"not a pod key", "web-0", &ownerK8s{}, false, false},
		{"offline, cached", "default/web-0", &ownerK8s{cached: true, pod: withIPs(&corev1.Pod{}, "10.0.0.99")}, false, true},
		{"offline, cache miss", "default/web-0", &ownerK8s{}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := podHoldOf(tc.fake, tc.owner, tc.offline)
			if got := err != nil || h.holds("10.0.0.21"); got != tc.want {
				t.Fatalf("held = %v (err %v), want %v", got, err, tc.want)
			}
			if tc.offline && tc.fake.gets != 0 {
				t.Fatalf("%d API reads while offline", tc.fake.gets)
			}
		})
	}
}

// A stored record wins over the cache and is marked recorded, for both of its
// addresses; hostNetwork and long-finished pods name nobody; either source
// failing is an error, not a partial answer.
func TestCRDAddrUsers(t *testing.T) {
	rec := func() ([]*zecTypes.Pod, error) {
		return []*zecTypes.Pod{{Namespace: "default", Name: "old", Resources: []zecTypes.ResourceItem{{
			Type: zecTypes.NetResourceTypeEniIp, ID: "eni-2/10.0.0.21-2001:db8::5", ENIId: "eni-2",
			ENIMac: "02:00:00:00:00:bb", IPv4: "10.0.0.21", IPv6: "2001:db8::5"}}}}, nil
	}
	host := runningPod("kube-system", "proxy", "10.0.0.2")
	host.Spec.HostNetwork = true
	done := finishedPod(time.Hour)
	done.Namespace, done.Name = "default", "job"
	done.Status.PodIPs = []corev1.PodIP{{IP: "10.0.0.40"}}
	cache := func() ([]*corev1.Pod, error) {
		return []*corev1.Pod{runningPod("default", "new", "10.0.0.21"), runningPod("default", "live", "10.0.0.30"),
			host, done}, nil
	}
	users, err := crdAddrUsers(rec, cache)()
	if err != nil {
		t.Fatal(err)
	}
	for _, ip := range []string{"10.0.0.21", "2001:db8::5"} {
		if u := users[ip]; u.owner != "default/old" || !u.recorded {
			t.Fatalf("%s -> %+v; want the stored record, recorded", ip, u)
		}
	}
	if u := users["10.0.0.30"]; u.owner != "default/live" || u.recorded {
		t.Fatalf("10.0.0.30 -> %+v; want the cached pod, not recorded", u)
	}
	for _, ip := range []string{"10.0.0.2", "10.0.0.40"} {
		if _, ok := users[ip]; ok {
			t.Fatalf("%s named as used by a hostNetwork or long-finished pod", ip)
		}
	}
	failing := func() ([]*zecTypes.Pod, error) { return nil, errors.New("bolt") }
	if _, err := crdAddrUsers(failing, cache)(); err == nil {
		t.Fatal("a records failure gave a partial answer")
	}
	if _, err := crdAddrUsers(rec, func() ([]*corev1.Pod, error) { return nil, errors.New("cache") })(); err == nil {
		t.Fatal("a cache failure gave a partial answer")
	}
}

// The retirement checked is the one lifted: one made again between the check
// and GC taking f.mu (a new pod, a new stamp) stays.
func TestRetiredReleaseComparesStamp(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	dropENI2(t, f, zn)
	k.deletePod("default/web-1")
	ageRetirements(f)
	f.mu.Lock()
	f.hooks.podHolds = func(string, bool) (podHold, error) {
		f.mu.Lock()
		f.retired["10.0.0.21"] = retiredAddr{eni: "eni-9", owner: "default/web-9", at: time.Now()}
		f.mu.Unlock()
		return podHold{gone: true}, nil
	}
	f.mu.Unlock()
	_ = f.GC()
	f.mu.RLock()
	r, still := f.retired["10.0.0.21"]
	f.mu.RUnlock()
	if !still || r.owner != "default/web-9" {
		t.Fatalf("retired 10.0.0.21 = %+v, %v; want the newer retirement kept", r, still)
	}
}

// Releasing a retired address raises the limit, and with it the pool targets
// clamped to it: GC re-applies the scaler, as onStatus does.
func TestRetiredReleaseRestoresPoolTarget(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	dropENI2(t, f, zn)
	k.deletePod("default/web-1")
	st := readyStatus(eniStatus("eni-p", "02:00:00:00:00:aa", "10.0.0.2"),
		eniStatus("eni-3", "02:00:00:00:00:cc", "10.0.0.30", "10.0.0.21"))
	st.Capacity.Allocatable = 2 // the scaler's Target
	setStatus(f, zn, st)
	if l := f.GetResourceLimit(); l != 1 {
		t.Fatalf("limit %d, want 1: retired 10.0.0.21 is listed again", l)
	}
	target := 0
	f.setCallbacks(func(s v1alpha1.Scaler) { target = min(s.Target, f.GetResourceLimit()) }, nil)
	ageRetirements(f)
	_ = f.GC()
	if target != 2 {
		t.Fatalf("pool target %d after the release, want 2", target)
	}
}

// ---- what is reported ----

// eventMessage is the message of a recorded node event.
func eventMessage(ev string) string {
	_, msg, _ := strings.Cut(ev, ": ")
	return msg
}

// An interface with more pods than an event can name lists whole entries only
// and counts the rest; the recorder's cut never lands inside one.
func TestVanishedEventFitsTheBudget(t *testing.T) {
	const eni = "eni-1234567890123456789"
	var pods []vanishedPod
	var held []string
	for i := range 20 {
		ip := fmt.Sprintf("10.0.16.%d", 100+i)
		pods = append(pods, vanishedPod{Owner: fmt.Sprintf("default/web-7d9f8c6b5d-x%04d", i), IPv4: ip, ENI: eni})
		held = append(held, ip)
	}
	k := &healK8s{}
	reportVanished(k)(vanishedReport{ENI: eni, Held: held, Pods: pods, Known: true})
	msg := eventMessage(k.events()[0])
	if utf8.RuneCountInString(msg) > tracing.MaxEventMessage || tracing.TruncateMessage(msg) != msg {
		t.Fatalf("event of %d runes, over the %d the recorder keeps: %q", utf8.RuneCountInString(msg),
			tracing.MaxEventMessage, msg)
	}
	m := regexp.MustCompile(` and (\d+) more \(see the daemon log\)$`).FindStringSubmatch(msg)
	if m == nil {
		t.Fatalf("event does not count what it left out: %q", msg)
	}
	listed := 0
	for _, p := range pods {
		if strings.Contains(msg, p.Owner+" ("+p.IPv4+")") {
			listed++
		}
	}
	if listed == 0 || fmt.Sprint(len(pods)-listed) != m[1] {
		t.Fatalf("listed %d whole entries and counted %s more of %d: %q", listed, m[1], len(pods), msg)
	}

	// Few enough to fit: all of them, no count.
	k = &healK8s{}
	reportVanished(k)(vanishedReport{ENI: eni, Held: held[:2], Pods: pods[:2], Known: true})
	if msg = eventMessage(k.events()[0]); strings.Contains(msg, "more (see") ||
		!strings.Contains(msg, pods[1].Owner+" ("+pods[1].IPv4+")") {
		t.Fatalf("want both pods and no count: %q", msg)
	}
}

// The event does not claim the platform removed the interface: status also
// stops listing one an operator took out of management.
func TestVanishedEventWordingIsNeutral(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	dropENI2(t, f, zn)
	msg := eventMessage(k.events()[0])
	if strings.Contains(msg, "by the platform") || !strings.Contains(msg, "no longer reported for this node") ||
		!strings.Contains(msg, "If it was detached or deleted") {
		t.Fatalf("wording %q", msg)
	}
}

// When who used the addresses cannot be read, the interface is still reported,
// naming the addresses held on it.
func TestVanishedUnknownUsersStillReported(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	f.mu.Lock()
	f.hooks.addrUsers = func() (map[string]addrUser, error) { return nil, errors.New("bolt") }
	f.mu.Unlock()
	dropENI2(t, f, zn)
	ev := k.events()
	if len(ev) != 1 || !strings.Contains(ev[0], "eni-2") || !strings.Contains(ev[0], "could not be read") ||
		!strings.Contains(ev[0], "10.0.0.21") || !strings.Contains(ev[0], "10.0.0.22") {
		t.Fatalf("node events %v; want one naming eni-2 and both held addresses", ev)
	}
}

// An address retired off an interface at startup is not in the pool, yet its
// pod is named when that interface drops out; one retired off another
// interface is not.
func TestVanishedNamesPodsRetiredAtStartup(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	k.pods["default/web-3"] = runningPod("default", "web-3", "10.0.0.23")
	f.mu.Lock()
	f.retireUnrecordedLocked("eni-2", []net.IP{net.ParseIP("10.0.0.23")}, map[string]bool{},
		map[string]string{"10.0.0.23": "default/web-3"}, nil, time.Now())
	f.retireLocked(zecTypes.IPSet{IPv4: net.ParseIP("10.0.0.91")}, "eni-9", "default/web-9", time.Now())
	f.mu.Unlock()
	dropENI2(t, f, zn)
	ev := k.events()
	if len(ev) != 1 || !strings.Contains(ev[0], "2 pod(s) used its addresses (3 held on it)") ||
		!strings.Contains(ev[0], "default/web-1 (10.0.0.21)") || !strings.Contains(ev[0], "default/web-3 (10.0.0.23)") ||
		strings.Contains(ev[0], "web-9") {
		t.Fatalf("node events %v; want one naming web-1 and web-3, and not web-9", ev)
	}
}

// Records on an interface missing at startup are reported once it has stayed
// missing for crdMissingGrace, as a running daemon reports a dropped one; one
// back in status by then is not.
func TestStartupVanishedReportedAfterGrace(t *testing.T) {
	f, _, k := vanishedFixture(t)
	k.pods["default/old"] = runningPod("default", "old", "10.0.0.91")
	f.mu.Lock()
	f.startupVanished["eni-9"] = startupVanished{since: time.Now(),
		pods: []vanishedPod{{Owner: "default/old", IPv4: "10.0.0.91", ENI: "eni-9"}}}
	f.startupVanished["eni-2"] = startupVanished{since: time.Now().Add(-2 * crdMissingGrace),
		pods: []vanishedPod{{Owner: "default/web-1", IPv4: "10.0.0.21", ENI: "eni-2"}}}
	f.mu.Unlock()

	_ = f.GC()
	if ev := k.events(); len(ev) != 0 {
		t.Fatalf("node events %v within the grace, or for an interface back in status", ev)
	}
	f.mu.Lock()
	_, back := f.startupVanished["eni-2"]
	sv := f.startupVanished["eni-9"]
	sv.since = time.Now().Add(-2 * crdMissingGrace)
	f.startupVanished["eni-9"] = sv
	due := f.gcDueLocked(time.Now())
	f.mu.Unlock()
	if back || !due {
		t.Fatalf("eni-2 entry kept %v, GC due %v; want it dropped and GC woken for eni-9", back, due)
	}
	_ = f.GC()
	ev := k.events()
	if len(ev) != 1 || !strings.Contains(ev[0], "eni-9") || !strings.Contains(ev[0], "default/old (10.0.0.91)") {
		t.Fatalf("node events %v; want one naming eni-9 and default/old", ev)
	}
	f.mu.RLock()
	left := len(f.startupVanished)
	f.mu.RUnlock()
	if left != 0 {
		t.Fatalf("%d startup entries left after reporting", left)
	}
}

// Pods named by records read at startup are named only while their address
// still names them: not one deleted while the daemon was down, its record
// gone since, nor a name a new pod reuses on another address; an interface
// left with none records no event. When that cannot be read, all are named.
func TestStartupVanishedNamesOnlyPodsStillThere(t *testing.T) {
	seed := func(f *crdIPFactory) {
		old := time.Now().Add(-2 * crdMissingGrace)
		f.mu.Lock()
		f.startupVanished["eni-9"] = startupVanished{since: old, pods: []vanishedPod{
			{Owner: "default/live", IPv4: "10.0.0.91", ENI: "eni-9"},
			{Owner: "default/gone", IPv4: "10.0.0.92", ENI: "eni-9"},
			{Owner: "default/web-0", IPv4: "10.0.0.93", ENI: "eni-9"},
		}}
		f.startupVanished["eni-8"] = startupVanished{since: old, pods: []vanishedPod{
			{Owner: "default/gone-8", IPv4: "10.0.0.81", ENI: "eni-8"},
		}}
		f.mu.Unlock()
	}

	f, _, k := vanishedFixture(t)
	k.pods["default/live"] = runningPod("default", "live", "10.0.0.91")
	k.pods["default/web-0"] = runningPod("default", "web-0", "10.0.0.30") // recreated elsewhere
	seed(f)
	_ = f.GC()
	ev := k.events()
	if len(ev) != 1 || !strings.Contains(ev[0], "interface eni-9 ") ||
		!strings.Contains(ev[0], "1 pod(s) used its addresses (1 held on it)") ||
		!strings.Contains(ev[0], "default/live (10.0.0.91)") ||
		strings.Contains(ev[0], "gone") || strings.Contains(ev[0], "web-0") {
		t.Fatalf("node events %v; want one, for eni-9, naming default/live only", ev)
	}
	f.mu.RLock()
	left := len(f.startupVanished)
	f.mu.RUnlock()
	if left != 0 {
		t.Fatalf("%d startup entries left; want both consumed", left)
	}

	f, _, k = vanishedFixture(t)
	f.mu.Lock()
	f.hooks.addrUsers = func() (map[string]addrUser, error) { return nil, errors.New("bolt") }
	f.mu.Unlock()
	seed(f)
	_ = f.GC()
	ev = k.events()
	if len(ev) != 2 {
		t.Fatalf("node events %v; want eni-9 and eni-8 reported when the users cannot be read", ev)
	}
	for _, want := range []string{"default/live (10.0.0.91)", "default/gone (10.0.0.92)",
		"default/web-0 (10.0.0.93)", "default/gone-8 (10.0.0.81)"} {
		if !strings.Contains(strings.Join(ev, "\n"), want) {
			t.Fatalf("node events %v; want %s named", ev, want)
		}
	}
}

// An interface missing at startup that comes back, is built, and goes again
// before GC sees it listed is reported once, by the drop, which names its pod
// from the retirement.
func TestStartupVanishedFlapReportedOnce(t *testing.T) {
	p := eniStatus("eni-p", "02:00:00:00:00:aa", "10.0.0.2")
	e2 := eniStatus("eni-2", "02:00:00:00:00:bb", "10.0.0.20", "10.0.0.21")
	f, zn := newTestFactory(t, types.IPStackIPv4, readyStatus(p)) // eni-2 missing at startup
	k := &healK8s{pods: map[string]*corev1.Pod{"default/web-3": runningPod("default", "web-3", "10.0.0.21")}}
	f.setVanishedHooks(crdVanishedHooks{
		addrUsers: func() (map[string]addrUser, error) {
			return map[string]addrUser{"10.0.0.21": {owner: "default/web-3", recorded: true}}, nil
		},
		podHolds:   func(owner string, offline bool) (podHold, error) { return podHoldOf(k, owner, offline) },
		onVanished: reportVanished(k),
	})
	f.mu.Lock()
	f.sortStoredLocked(map[string]zecTypes.NetResourceAllocated{"r": {Owner: "default/web-3",
		Resource: &zecTypes.ENIIP{ENI: &zecTypes.ENI{ID: "eni-2"}, IPSet: zecTypes.IPSet{IPv4: net.ParseIP("10.0.0.21")}}}},
		time.Now())
	f.mu.Unlock()
	setStatus(f, zn, readyStatus(p, e2)) // back
	f.mu.RLock()
	_, built := f.enis["eni-2"]
	f.mu.RUnlock()
	if !built {
		t.Fatal("eni-2 not built once back in status")
	}
	setStatus(f, zn, readyStatus(p)) // gone again, before any GC
	f.mu.Lock()
	sv := f.startupVanished["eni-2"]
	sv.since = time.Now().Add(-2 * crdMissingGrace)
	f.startupVanished["eni-2"] = sv
	f.eniMissingSince["eni-2"] = time.Now().Add(-2 * crdMissingGrace)
	f.mu.Unlock()

	_ = f.GC()
	_ = f.GC() // nor reported again by a later pass
	ev := k.events()
	if len(ev) != 1 || !strings.Contains(ev[0], "interface eni-2 ") || !strings.Contains(ev[0], "default/web-3 (10.0.0.21)") {
		t.Fatalf("node events %v; want one naming eni-2 and default/web-3", ev)
	}
}

// ---- IPv6 of a retired pair ----

func dualENI(id, mac, primary, prefix string, ips ...string) v1alpha1.ENIStatus {
	es := eniStatus(id, mac, primary, ips...)
	base, _, _ := net.ParseCIDR(prefix)
	gw := make(net.IP, len(base.To16()))
	copy(gw, base.To16())
	gw[15] = 1
	es.IPv6 = &v1alpha1.IPv6Prefix{Prefix: prefix, Primary: gw.String()}
	return es
}

// v6On returns the IPv6 paired with v4 on an interface.
func v6On(t *testing.T, f *crdIPFactory, eni, v4 string) net.IP {
	t.Helper()
	l, _ := f.List()
	for _, r := range l[zecTypes.ResStatusNormal] {
		res := r.(*zecTypes.ENIIP)
		if res.ENI.ID == eni && res.IPSet.IPv4.String() == v4 {
			return res.IPSet.IPv6
		}
	}
	t.Fatalf("%s not held on %s", v4, eni)
	return nil
}

func v6sOn(f *crdIPFactory, eni string) []string {
	var out []string
	l, _ := f.List()
	for _, r := range l[zecTypes.ResStatusNormal] {
		if res := r.(*zecTypes.ENIIP); res.ENI.ID == eni && res.IPSet.IPv6 != nil {
			out = append(out, res.IPSet.IPv6.String())
		}
	}
	return out
}

// The platform can give a removed interface's /96 to the next one it attaches
// here, and every prefix is carved from the same offset. A pod still using an
// IPv6 from the old interface must not see it carved for another on the new
// one -- whether the new interface shows up before the old one is dropped or
// after -- and once that pod is gone, the number is free again.
func TestRetiredIPv6NotCarvedOnReusedPrefix(t *testing.T) {
	const prefix = "2001:db8::/96"
	primary := dualENI("eni-p", "02:00:00:00:00:aa", "10.0.0.2", "2001:db8:1::/96")
	for _, beforeDrop := range []bool{true, false} {
		t.Run(fmt.Sprintf("new interface before the drop: %v", beforeDrop), func(t *testing.T) {
			f, zn := newTestFactory(t, types.IPStackDual, readyStatus(primary,
				dualENI("eni-2", "02:00:00:00:00:bb", "10.0.0.20", prefix, "10.0.0.21", "10.0.0.22")))
			_ = f.GC() // adopts both, carving their IPv6 out of the prefix
			k := &healK8s{pods: map[string]*corev1.Pod{"default/web-1": runningPod("default", "web-1", "10.0.0.21")}}
			f.setVanishedHooks(crdVanishedHooks{
				addrUsers: func() (map[string]addrUser, error) {
					return map[string]addrUser{"10.0.0.21": {owner: "default/web-1", recorded: true}}, nil
				},
				podHolds:   func(owner string, offline bool) (podHold, error) { return podHoldOf(k, owner, offline) },
				onVanished: reportVanished(k),
			})
			inUse := v6On(t, f, "eni-2", "10.0.0.21")
			idle := v6On(t, f, "eni-2", "10.0.0.22")

			eni3 := dualENI("eni-3", "02:00:00:00:00:cc", "10.0.0.30", prefix, "10.0.0.31", "10.0.0.32")
			drop := func() {
				setStatus(f, zn, readyStatus(primary))
				_ = f.GC()
				f.mu.Lock()
				f.eniMissingSince["eni-2"] = time.Now().Add(-2 * crdMissingGrace)
				f.mu.Unlock()
				_ = f.GC()
			}
			if beforeDrop {
				setStatus(f, zn, readyStatus(primary, eni3))
				_ = f.GC() // eni-2 missing, not dropped yet; eni-3 adopted
				drop()
				setStatus(f, zn, readyStatus(primary, eni3))
			} else {
				drop()
				setStatus(f, zn, readyStatus(primary, eni3))
			}
			_ = f.GC()
			got := v6sOn(f, "eni-3")
			if len(got) != 2 {
				t.Fatalf("eni-3 holds IPv6 %v; want both its addresses adopted", got)
			}
			for _, v6 := range got {
				if v6 == inUse.String() || v6 == idle.String() {
					t.Fatalf("eni-3 carved %s, retired off eni-2 (in use %s, idle %s)", v6, inUse, idle)
				}
			}

			// web-1 is gone and its record with it: the pair is released, and
			// the IPv6 may be carved again.
			k.deletePod("default/web-1")
			f.mu.Lock()
			f.hooks.addrUsers = func() (map[string]addrUser, error) { return map[string]addrUser{}, nil }
			f.mu.Unlock()
			ageRetirements(f)
			_ = f.GC()
			f.mu.RLock()
			_, retired := f.retired["10.0.0.21"]
			e3 := f.enis["eni-3"]
			f.mu.RUnlock()
			e3.Lock()
			_, reserved := e3.v6Reserved[inUse.String()]
			e3.Unlock()
			if retired || reserved {
				t.Fatalf("after web-1 left: 10.0.0.21 retired %v, its IPv6 reserved on eni-3 %v; want both lifted",
					retired, reserved)
			}
		})
	}
}

// ---- startup ----

// At startup a stored record on an interface status does not report is
// retired with its IPv6 and kept for GC to name its pod, and an interface
// whose prefix holds that IPv6 reserves it before anything is carved. A
// record of an address this node already gave back is dropped.
func TestStartupSortsStoredRecords(t *testing.T) {
	const prefix = "2001:db8::/96" // eni-9's before, eni-2's now
	f, _ := newTestFactory(t, types.IPStackDual, readyStatus(
		dualENI("eni-p", "02:00:00:00:00:aa", "10.0.0.2", "2001:db8:1::/96"),
		dualENI("eni-2", "02:00:00:00:00:bb", "10.0.0.20", prefix, "10.0.0.21", "10.0.0.22")))
	rec := func(owner, eni, v4, v6 string) zecTypes.NetResourceAllocated {
		return zecTypes.NetResourceAllocated{Owner: owner, Resource: &zecTypes.ENIIP{
			ENI: &zecTypes.ENI{ID: eni}, IPSet: zecTypes.IPSet{IPv4: net.ParseIP(v4), IPv6: net.ParseIP(v6)}}}
	}
	allocated := map[string]zecTypes.NetResourceAllocated{
		"a": rec("default/a", "eni-2", "10.0.0.21", "2001:db8::5"),
		"b": rec("default/b", "eni-9", "10.0.0.91", "2001:db8::9"),
		"c": rec("default/c", "eni-2", "10.0.0.22", "2001:db8::6"),
	}
	f.mu.Lock()
	f.releasing["10.0.0.22"] = true
	kept, recorded := f.sortStoredLocked(allocated, time.Now())
	retired, sv := f.retired["10.0.0.91"], f.startupVanished["eni-9"]
	e2 := f.enis["eni-2"]
	f.mu.Unlock()

	if len(kept) != 1 || kept["a"].Owner != "default/a" || !recorded["10.0.0.21"] || recorded["10.0.0.22"] {
		t.Fatalf("kept %v, recorded %v; want default/a's record only", kept, recorded)
	}
	if retired.owner != "default/b" || !retired.v6.Equal(net.ParseIP("2001:db8::9")) {
		t.Fatalf("retired %+v; want default/b's pair retired, IPv6 included", retired)
	}
	if sv.since.IsZero() || len(sv.pods) != 1 || sv.pods[0].Owner != "default/b" || sv.pods[0].IPv4 != "10.0.0.91" {
		t.Fatalf("startup vanished %+v; want eni-9 kept for GC to name default/b", sv)
	}
	e2.Lock()
	_, reserved := e2.v6Reserved["2001:db8::9"]
	e2.Unlock()
	if !reserved {
		t.Fatal("eni-2 may carve 2001:db8::9, which default/b may still use")
	}
}

// On an interface with no IPv6 prefix yet, a live pod's address without a
// stored record is retired with the pod's IPv6; once the prefix arrives the
// interface reserves that IPv6 rather than carve it for another pod.
func TestUnrecordedAddressRetiredWithItsIPv6(t *testing.T) {
	primary := dualENI("eni-p", "02:00:00:00:00:aa", "10.0.0.2", "2001:db8:1::/96")
	f, zn := newTestFactory(t, types.IPStackDual, readyStatus(primary,
		eniStatus("eni-2", "02:00:00:00:00:bb", "10.0.0.20", "10.0.0.21")))
	v6 := net.ParseIP("2001:db8::3")
	f.mu.Lock()
	f.retireUnrecordedLocked("eni-2", []net.IP{net.ParseIP("10.0.0.21")}, map[string]bool{},
		map[string]string{"10.0.0.21": "default/web-1"}, map[string]net.IP{"default/web-1": v6}, time.Now())
	retired := f.retired["10.0.0.21"]
	f.mu.Unlock()
	if retired.owner != "default/web-1" || !retired.v6.Equal(v6) {
		t.Fatalf("retired %+v; want web-1's address retired with its IPv6", retired)
	}

	setStatus(f, zn, readyStatus(primary, dualENI("eni-2", "02:00:00:00:00:bb", "10.0.0.20", "2001:db8::/96", "10.0.0.21")))
	f.mu.RLock()
	e2 := f.enis["eni-2"]
	f.mu.RUnlock()
	e2.Lock()
	_, reserved := e2.v6Reserved[v6.String()]
	e2.Unlock()
	if !reserved {
		t.Fatal("eni-2's prefix arrived, and it may carve 2001:db8::3, which web-1 still uses")
	}
}
