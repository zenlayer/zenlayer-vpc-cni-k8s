// Copyright 2026 The Zenlayer Authors
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	zecTypes "github.com/zenlayer/zenlayer-vpc-cni-k8s/types"
)

// countingK8s serves pods from a cache map and answers every API read with
// apiErr (NotFound when nil), counting the reads.
type countingK8s struct {
	mu     sync.Mutex
	cached map[string]*corev1.Pod
	apiErr error
	gets   int
}

func (k *countingK8s) GetLocalCachedPod(namespace, name string) (*corev1.Pod, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if p, ok := k.cached[namespace+"/"+name]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("not in cache")
}

func (k *countingK8s) GetPod(_ context.Context, _, name string) (*corev1.Pod, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gets++
	if k.apiErr != nil {
		return nil, k.apiErr
	}
	return nil, apierrors.NewNotFound(corev1.Resource("pods"), name)
}

// retireAged puts aged retirements of 10.0.1.<i> owned by owners[i] in f, the
// hook wired to k.
func retireAged(f *crdIPFactory, k *countingK8s, owners ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hooks.podHolds = func(owner string, offline bool) (podHold, error) { return podHoldOf(k, owner, offline) }
	at := time.Now().Add(-2 * crdRetiredHold)
	for i, owner := range owners {
		f.retired[fmt.Sprintf("10.0.1.%d", i)] = retiredAddr{eni: "eni-9", owner: owner, at: at}
	}
}

// With the API server unreachable, GC (the pool paused) makes one API read,
// not one per retired address: every one whose pod is not cached is kept for
// a later pass, and one whose pod is cached is still answered.
func TestRetiredCheckStopsAfterUnansweredLookup(t *testing.T) {
	f, _, _ := vanishedFixture(t)
	k := &countingK8s{
		cached: map[string]*corev1.Pod{"default/moved": runningPod("default", "moved", "10.0.2.1")},
		apiErr: apierrors.NewServiceUnavailable("down"),
	}
	owners := []string{"default/moved"}
	for i := range 30 {
		owners = append(owners, fmt.Sprintf("default/p-%d", i))
	}
	retireAged(f, k, owners...)

	checked := f.retiredReleasable(map[string]addrUser{}, true)
	if k.gets != 1 {
		t.Fatalf("%d API reads in one pass, want 1", k.gets)
	}
	for ip, c := range checked {
		if want := ip == "10.0.1.0"; c.release != want {
			t.Fatalf("%s release=%v, want %v (only the cached pod's moved address)", ip, c.release, want)
		}
	}
}

// One owner is asked once per pass: as both the recorded and the reported
// user of an address, and across addresses.
func TestRetiredCheckAsksEachOwnerOnce(t *testing.T) {
	f, _, _ := vanishedFixture(t)
	k := &countingK8s{}
	retireAged(f, k, "default/gone", "default/gone")
	users := map[string]addrUser{"10.0.1.0": {owner: "default/gone"}, "10.0.1.1": {owner: "default/gone"}}
	checked := f.retiredReleasable(users, true)
	if k.gets != 1 {
		t.Fatalf("%d API reads for one owner, want 1", k.gets)
	}
	if !checked["10.0.1.0"].release || !checked["10.0.1.1"].release {
		t.Fatalf("checked %+v; want both released, their pod is gone", checked)
	}
}

// A retirement makes GC due once its hold is over; a pass that keeps it (its
// pod still running) ends that, and the release of its pod's resource makes
// GC due again, not before crdRetiredHold.
func TestRetiredCheckDue(t *testing.T) {
	f, zn, k := vanishedFixture(t)
	dropENI2(t, f, zn) // web-1 keeps running on 10.0.0.21
	due := func(at time.Time) bool {
		f.mu.RLock()
		defer f.mu.RUnlock()
		return f.gcDueLocked(at)
	}
	if due(time.Now()) {
		t.Fatal("GC due right after the retirement")
	}
	if !due(time.Now().Add(crdRetiredHold + time.Second)) {
		t.Fatal("GC not due once the hold is over")
	}
	ageRetirements(f)
	_ = f.GC()
	if !isRetired(f, "10.0.0.21") {
		t.Fatal("10.0.0.21 released while web-1 runs")
	}
	if due(time.Now().Add(10 * crdRetiredHold)) {
		t.Fatal("GC still due after a pass kept the address: it would be woken for the life of the pod")
	}

	// web-1 is deleted: its resource is released (the interface is gone, so
	// the factory no longer holds it), then its stored record is deleted.
	res := &zecTypes.ENIIP{ENI: &zecTypes.ENI{ID: "eni-2"}, IPSet: zecTypes.IPSet{IPv4: net.ParseIP("10.0.0.21")}}
	if _, err := f.ReleaseInValid(res); err != nil {
		t.Fatal(err)
	}
	k.deletePod("default/web-1")
	if due(time.Now()) {
		t.Fatal("GC due at once after the release, before the record is gone")
	}
	if !due(time.Now().Add(crdRetiredHold + time.Second)) {
		t.Fatal("GC not due after its pod was released")
	}
	ageRetirements(f)
	_ = f.GC()
	if isRetired(f, "10.0.0.21") || due(time.Now().Add(10*crdRetiredHold)) {
		t.Fatal("10.0.0.21 not released, or GC still due, once its pod is gone")
	}
}

func isRetired(f *crdIPFactory, ip string) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.isRetiredLocked(ip)
}
