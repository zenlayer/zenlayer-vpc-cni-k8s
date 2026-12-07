// Copyright 2026 The Zenlayer Authors
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/daemon/types"
	zecTypes "github.com/zenlayer/zenlayer-vpc-cni-k8s/types"
)

// healK8s is the API server as the vanished-interface path sees it: pod reads
// and node events.
type healK8s struct {
	mu         sync.Mutex
	pods       map[string]*corev1.Pod
	nodeEvents []string
}

func (k *healK8s) get(namespace, name string) (*corev1.Pod, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if p, ok := k.pods[namespace+"/"+name]; ok {
		return p.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(corev1.Resource("pods"), name)
}

func (k *healK8s) GetLocalCachedPod(namespace, name string) (*corev1.Pod, error) {
	return k.get(namespace, name)
}

func (k *healK8s) GetPod(_ context.Context, namespace, name string) (*corev1.Pod, error) {
	return k.get(namespace, name)
}

func (k *healK8s) RecordNodeEvent(eventType, reason, message string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.nodeEvents = append(k.nodeEvents, eventType+" "+reason+": "+message)
}

func (k *healK8s) events() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.nodeEvents...)
}

func (k *healK8s) deletePod(key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.pods, key)
}

func runningPod(ns, name, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip,
			PodIPs: []corev1.PodIP{{IP: ip}}},
	}
}

// vanishedFixture is a factory holding two addresses on eni-2, one of them
// (10.0.0.21) used by default/web-1 according to the stored records, with the
// hooks wired to a fake API server.
func vanishedFixture(t *testing.T) (*crdIPFactory, *fakeZN, *healK8s) {
	t.Helper()
	st := readyStatus(eniStatus("eni-p", "02:00:00:00:00:aa", "10.0.0.2"),
		eniStatus("eni-2", "02:00:00:00:00:bb", "10.0.0.20", "10.0.0.21", "10.0.0.22"))
	f, zn := newTestFactory(t, types.IPStackIPv4, st)
	_ = f.GC() // adopts 10.0.0.21 and 10.0.0.22
	k := &healK8s{pods: map[string]*corev1.Pod{"default/web-1": runningPod("default", "web-1", "10.0.0.21")}}
	f.setVanishedHooks(crdVanishedHooks{
		addrUsers: func() (map[string]addrUser, error) {
			users := map[string]addrUser{}
			k.mu.Lock()
			defer k.mu.Unlock()
			for key, p := range k.pods {
				users[p.Status.PodIP] = addrUser{owner: key}
			}
			return users, nil
		},
		podHolds:   func(owner string, offline bool) (podHold, error) { return podHoldOf(k, owner, offline) },
		onVanished: reportVanished(k),
	})
	return f, zn, k
}

// dropENI2 takes eni-2 out of status and lets GC drop it past the grace.
func dropENI2(t *testing.T, f *crdIPFactory, zn *fakeZN) {
	t.Helper()
	setStatus(f, zn, readyStatus(eniStatus("eni-p", "02:00:00:00:00:aa", "10.0.0.2")))
	_ = f.GC()
	f.mu.Lock()
	f.eniMissingSince["eni-2"] = time.Now().Add(-2 * crdMissingGrace)
	f.mu.Unlock()
	_ = f.GC()
}

// The interface carrying a pod's address is removed by the platform: the pod
// has no working network. The node gets one Warning event naming the
// interface and the pod; the idle address on the same interface names nobody.
func TestVanishedInterfaceNamesThePodsUsingIt(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	k.pods["default/idle-neighbor"] = runningPod("default", "idle-neighbor", "10.0.0.99")
	dropENI2(t, f, zn)

	ev := k.events()
	if len(ev) != 1 || !strings.HasPrefix(ev[0], "Warning "+EventReasonInterfaceVanished) ||
		!strings.Contains(ev[0], "eni-2") || !strings.Contains(ev[0], "default/web-1 (10.0.0.21)") ||
		!strings.Contains(ev[0], "1 pod(s)") || strings.Contains(ev[0], "idle-neighbor") {
		t.Fatalf("node events %v, want one Warning naming eni-2 and default/web-1 only", ev)
	}
	f.mu.RLock()
	r21, idle := f.retired["10.0.0.21"], f.retired["10.0.0.22"]
	f.mu.RUnlock()
	if r21.owner != "default/web-1" || r21.eni != "eni-2" || idle.owner != "" {
		t.Fatalf("retired 10.0.0.21 as %+v and 10.0.0.22 as %+v", r21, idle)
	}
	// The pod itself is left alone: recreating it is the operator's call.
	if _, err := k.get("default", "web-1"); err != nil {
		t.Fatalf("default/web-1 was touched: %v", err)
	}
}

// An interface whose addresses were all idle is logged only: no pod to name.
func TestVanishedIdleInterfaceRecordsNoEvent(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	k.deletePod("default/web-1")
	dropENI2(t, f, zn)
	if ev := k.events(); len(ev) != 0 {
		t.Fatalf("node events %v; want none", ev)
	}
}

// reportOnNewInterface plays the platform attaching a new interface and handing
// out the same number again.
func reportOnNewInterface(t *testing.T, f *crdIPFactory, zn *fakeZN) {
	t.Helper()
	setStatus(f, zn, readyStatus(eniStatus("eni-p", "02:00:00:00:00:aa", "10.0.0.2"),
		eniStatus("eni-3", "02:00:00:00:00:cc", "10.0.0.30", "10.0.0.21")))
}

func ageRetirements(f *crdIPFactory) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for ip, r := range f.retired {
		r.at = r.at.Add(-2 * crdRetiredHold)
		if !r.checkAt.IsZero() {
			r.checkAt = r.checkAt.Add(-2 * crdRetiredHold)
		}
		f.retired[ip] = r
	}
}

func adoptedOn(f *crdIPFactory, eni, ip string) bool {
	l, _ := f.List()
	for _, r := range l[zecTypes.ResStatusNormal] {
		res := r.(*zecTypes.ENIIP)
		if res.ENI.ID == eni && res.IPSet.IPv4.String() == ip {
			return true
		}
	}
	return false
}

func refused(f *crdIPFactory) int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.refusedLocked()
}

// Once the pod that used a retired address is gone, the same number on a new
// interface is an ordinary new address: adopted, and no longer counted as
// refused. Before this a retirement lasted the life of the process, and every
// such number shrank the node's capacity by one until the daemon restarted.
func TestRetiredAddressReleasedOnceItsPodIsGone(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	dropENI2(t, f, zn)
	k.deletePod("default/web-1") // the operator recreates it elsewhere
	reportOnNewInterface(t, f, zn)

	// Within the hold it stays refused even with its pod gone.
	_ = f.GC()
	if adoptedOn(f, "eni-3", "10.0.0.21") || refused(f) != 1 {
		t.Fatalf("released within crdRetiredHold: adopted=%v refused=%d",
			adoptedOn(f, "eni-3", "10.0.0.21"), refused(f))
	}

	ageRetirements(f)
	_ = f.GC()
	if !adoptedOn(f, "eni-3", "10.0.0.21") {
		l, _ := f.List()
		t.Fatalf("10.0.0.21 not adopted on eni-3 after its pod was gone: %v", l)
	}
	if n := refused(f); n != 0 {
		t.Fatalf("refusedLocked = %d, want 0", n)
	}
	f.mu.RLock()
	_, still := f.retired["10.0.0.21"]
	f.mu.RUnlock()
	if still {
		t.Fatal("10.0.0.21 still retired")
	}
}

// While the old pod may still be using the number it is not handed to anyone else, on whichever interface
// it comes back, and it keeps counting as refused.
func TestRetiredAddressStaysWhileItsPodHoldsIt(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	dropENI2(t, f, zn) // web-1 keeps running
	reportOnNewInterface(t, f, zn)
	ageRetirements(f)
	_ = f.GC()
	if adoptedOn(f, "eni-3", "10.0.0.21") {
		t.Fatal("10.0.0.21 adopted while default/web-1 still uses it")
	}
	if n := refused(f); n != 1 {
		t.Fatalf("refusedLocked = %d, want 1", n)
	}

	// The pod is gone, but its stored record is not: teardown has not cleared
	// its host rules yet. Still held.
	k.deletePod("default/web-1")
	f.mu.Lock()
	f.hooks.addrUsers = func() (map[string]addrUser, error) {
		return map[string]addrUser{"10.0.0.21": {owner: "default/web-1", recorded: true}}, nil
	}
	f.mu.Unlock()
	_ = f.GC()
	if adoptedOn(f, "eni-3", "10.0.0.21") {
		t.Fatal("10.0.0.21 adopted while a stored record still names it")
	}

	// An unanswerable question keeps it too.
	f.mu.Lock()
	f.hooks.addrUsers = func() (map[string]addrUser, error) { return nil, apierrors.NewServiceUnavailable("down") }
	f.mu.Unlock()
	_ = f.GC()
	if adoptedOn(f, "eni-3", "10.0.0.21") {
		t.Fatal("10.0.0.21 adopted without knowing who uses it")
	}
}
