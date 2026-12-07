// Copyright 2026 The Zenlayer Authors
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/tracing"
	zecTypes "github.com/zenlayer/zenlayer-vpc-cni-k8s/types"
)

// EventReasonInterfaceVanished is on the Node: an interface carrying pod
// addresses is no longer reported for it. A fixed string, because it is what
// an operator filters `kubectl get events` on.
const EventReasonInterfaceVanished = "InterfaceVanished"

// vanishedPod is one pod that was using an address on an interface no longer
// reported for the node.
type vanishedPod struct {
	Owner string // pod key, namespace/name
	IPv4  string
	ENI   string
}

// vanishedReport is one interface that left this node's status while the pool
// held addresses on it.
type vanishedReport struct {
	ENI  string
	Held []string      // the IPv4s held on it, retired ones included
	Pods []vanishedPod // who was using them, when Known
	// Known: whether the pods could be told. When not, the held addresses are
	// named instead.
	Known bool
}

// addrUser is who may still be using an address on this node: the pod a
// stored record names (recorded), or else a pod the informer cache reports
// with that address.
type addrUser struct {
	owner    string
	recorded bool
}

// podLookup is how podHoldOf reads a pod; the daemon's k8s.K8sService
// provides it.
type podLookup interface {
	GetLocalCachedPod(namespace, name string) (*corev1.Pod, error)
	GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error)
}

// podIPs is every address the API server reports for a pod. PodIPs, falling
// back to PodIP on objects that predate it; see livePodAddresses.
func podIPs(p *corev1.Pod) []string {
	var ips []string
	for _, ip := range p.Status.PodIPs {
		if ip.IP != "" {
			ips = append(ips, ip.IP)
		}
	}
	if len(ips) == 0 && p.Status.PodIP != "" {
		ips = append(ips, p.Status.PodIP)
	}
	return ips
}

// podHold is what is known of a pod's hold on addresses on this node.
type podHold struct {
	gone bool     // not found, or finished longer than podTerminalGrace
	ips  []string // its addresses; none yet counts as holding any
}

// holds reports whether the pod may still be using ip. It checks the address,
// not just the name: a StatefulSet pod comes back under the same name with a
// new address.
func (h podHold) holds(ip string) bool {
	return !h.gone && (len(h.ips) == 0 || slices.Contains(h.ips, ip))
}

// errPodNotCached: offline, and the informer cache does not have the pod.
var errPodNotCached = errors.New("pod not in the informer cache")

// podHoldOf reads owner's hold from the informer cache and, unless offline,
// on a miss from the API server (bounded). An error means it could not tell,
// which callers take as holding: a wrong "holding" costs one address until the
// next GC, a wrong "not holding" puts two pods on one address.
func podHoldOf(k podLookup, owner string, offline bool) (podHold, error) {
	namespace, name, found := strings.Cut(owner, "/")
	if !found || namespace == "" || name == "" {
		return podHold{gone: true}, nil
	}
	pod, err := k.GetLocalCachedPod(namespace, name)
	if err != nil {
		if offline {
			return podHold{}, errPodNotCached
		}
		ctx, cancel := context.WithTimeout(context.Background(), ownerAliveAPITimeout)
		defer cancel()
		if pod, err = k.GetPod(ctx, namespace, name); err != nil {
			if k8sErrors.IsNotFound(err) {
				return podHold{gone: true}, nil
			}
			return podHold{}, err
		}
	}
	if finishedLongerThan(pod, podTerminalGrace) {
		return podHold{gone: true}, nil
	}
	return podHold{ips: podIPs(pod)}, nil
}

// reportVanished builds crdIPFactory's onVanished: a Warning event on the Node
// and a log line naming the interface and its pods. Such pods stay Ready with
// no network if the interface was removed; recreating them is left to the
// operator, not a network plugin's call. The wording does not claim the
// interface is gone: one merely no longer managed also leaves status.
func reportVanished(k interface {
	RecordNodeEvent(eventType, reason, message string)
}) func(vanishedReport) {
	return func(v vanishedReport) {
		var head string
		var items []string
		if v.Known {
			for _, p := range v.Pods {
				items = append(items, p.Owner+" ("+p.IPv4+")")
			}
			head = fmt.Sprintf("interface %s is no longer reported for this node; %d pod(s) used its addresses "+
				"(%d held on it). If it was detached or deleted, they have no network and must be recreated: ",
				v.ENI, len(v.Pods), len(v.Held))
		} else {
			items = slices.Clone(v.Held)
			head = fmt.Sprintf("interface %s is no longer reported for this node with %d address(es) held on it; "+
				"which pods used them could not be read. If it was detached or deleted, recreate the pods "+
				"with these addresses: ", v.ENI, len(v.Held))
		}
		sort.Strings(items)
		log.Warnf("%s%s", head, strings.Join(items, ", "))
		k.RecordNodeEvent(corev1.EventTypeWarning, EventReasonInterfaceVanished,
			fitList(head, items, tracing.MaxEventMessage))
	}
}

// fitList appends to head as many items as fit in budget runes, keeping room
// to say how many more there are, so an event's cut never lands inside one.
func fitList(head string, items []string, budget int) string {
	more := func(n int) string { return fmt.Sprintf(" and %d more (see the daemon log)", n) }
	// What the items may take while some could still be left out: the count
	// needs its place.
	room := budget - utf8.RuneCountInString(more(len(items)))
	var b strings.Builder
	b.WriteString(head)
	n := utf8.RuneCountInString(head)
	for i, it := range items {
		sep := ""
		if i > 0 {
			sep = ", "
		}
		n += utf8.RuneCountInString(sep + it)
		// The last item may use the count's room too: no count follows it.
		if last := i == len(items)-1; n > room && (!last || n > budget) {
			b.WriteString(more(len(items) - i))
			break
		}
		b.WriteString(sep + it)
	}
	return b.String()
}

// crdAddrUsers builds the addrUsers hook: stored records first, then the
// informer cache, which covers a pod whose record was lost. Local reads only:
// it runs inside pool.GC.
func crdAddrUsers(records func() ([]*zecTypes.Pod, error), cachedPods func() ([]*corev1.Pod, error)) func() (map[string]addrUser, error) {
	return func() (map[string]addrUser, error) {
		users := map[string]addrUser{}
		pods, err := records()
		if err != nil {
			return nil, fmt.Errorf("list stored pod records: %w", err)
		}
		for _, item := range zecTypes.GetNetResourceAllocatedFromPods(pods)[zecTypes.NetResourceTypeEniIp] {
			ri := item.Resource.GetResourceItem()
			for _, ip := range []string{ri.IPv4, ri.IPv6} {
				if ip != "" {
					users[ip] = addrUser{owner: item.Owner, recorded: true}
				}
			}
		}
		live, err := cachedPods()
		if err != nil {
			return nil, fmt.Errorf("list this node's pods from the cache: %w", err)
		}
		for _, p := range live {
			if p == nil || p.Spec.HostNetwork || finishedLongerThan(p, podTerminalGrace) {
				continue
			}
			for _, ip := range podIPs(p) {
				if _, seen := users[ip]; !seen {
					users[ip] = addrUser{owner: zecTypes.PodKey(p.Namespace, p.Name)}
				}
			}
		}
		return users, nil
	}
}
