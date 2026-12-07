// Copyright 2026 The Zenlayer Authors
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	zecApi "github.com/zenlayer/zenlayercloud-sdk-go/zenlayercloud/zec20250901"

	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/apis/network/v1alpha1"
	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/daemon/factory"
	"github.com/zenlayer/zenlayer-vpc-cni-k8s/pkg/providerid"
)

// emptyLookup answers every instance query with an empty list, as the
// platform answers an instance id it does not know.
type emptyLookup struct{}

func (emptyLookup) DescribeInstances([]string) (*zecApi.DescribeInstancesResponse, error) {
	return &zecApi.DescribeInstancesResponse{Response: &zecApi.DescribeInstancesResponseParams{TotalCount: new(0)}}, nil
}

func (emptyLookup) DescribeInstancesByIPv4(string, int) (*zecApi.DescribeInstancesResponse, error) {
	return &zecApi.DescribeInstancesResponse{Response: &zecApi.DescribeInstancesResponseParams{TotalCount: new(0)}}, nil
}

// ---- verification: what the instance list says ----

// An instance the platform does not list is gone only for a silent node; for
// a node whose kubelet still reports, the answer is inconclusive. Either way
// the reason is InstanceNotFound.
func TestVerifyMissingInstanceIsNotFound(t *testing.T) {
	cfg := &Config{VpcID: "vpc-1", Identity: IdentityConfig{ProviderID: IdentityAuto}}
	only := lookupFixture()
	delete(only.instances, "i-1")
	for name, api := range map[string]instanceLookup{"none listed": emptyLookup{}, "only it missing": only} {
		for ready, wantInconclusive := range map[corev1.ConditionStatus]bool{
			"": true, corev1.ConditionTrue: true, corev1.ConditionFalse: true, corev1.ConditionUnknown: false,
		} {
			n := node(providerid.Format("asia-east-1", "i-1"), "10.0.0.2")
			if ready != "" {
				n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}
			}
			if _, verr := verifyIdentity(api, cfg, n, goodClaim()); verr == nil ||
				verr.reason != v1alpha1.ReasonInstanceNotFound || verr.inconclusive != wantInconclusive {
				t.Errorf("%s, Ready=%q: got %+v; want %s with inconclusive=%v",
					name, ready, verr, v1alpha1.ReasonInstanceNotFound, wantInconclusive)
			}
		}
	}
	// A reused name: the kubelet reports, but the daemon claims another
	// instance than providerID names, so the unlisted one is gone.
	other := goodClaim()
	other.InstanceID = "i-2"
	n := node(providerid.Format("asia-east-1", "i-1"), "10.0.0.2")
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if _, verr := verifyIdentity(emptyLookup{}, cfg, n, other); verr == nil ||
		verr.reason != v1alpha1.ReasonInstanceNotFound || verr.inconclusive {
		t.Errorf("claim of another instance: got %+v; want a conclusive %s", verr, v1alpha1.ReasonInstanceNotFound)
	}
}

// A Node name reused by a new machine: providerID still names the deleted
// instance and the new daemon claims its own. The node must show
// InstanceVerified=False with InstanceNotFound, not stay True with the old
// instance while its daemon waits forever.
func TestReusedNodeNameShowsInstanceNotFound(t *testing.T) {
	ctx := context.Background()
	r, req := reconcileFixture(t, primaryOnly())
	pass(t, r, req)
	if r.state(req.Name).id == nil {
		t.Fatal("node not verified by the first pass")
	}
	n := &corev1.Node{}
	if err := r.Get(ctx, req.NamespacedName, n); err != nil {
		t.Fatal(err)
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := r.Status().Update(ctx, n); err != nil {
		t.Fatal(err)
	}
	zn := storedZecNode(t, r, req)
	zn.Spec.Identity = v1alpha1.IdentityClaim{InstanceID: "i-2", PrimaryMAC: "02:00:00:00:00:BB", PrimaryIP: "10.0.0.2"}
	if err := r.Update(ctx, zn); err != nil {
		t.Fatal(err)
	}
	r.Lookup = emptyLookup{}
	pass(t, r, req)
	c := meta.FindStatusCondition(storedZecNode(t, r, req).Status.Conditions, v1alpha1.ConditionInstanceVerified)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonInstanceNotFound {
		t.Fatalf("InstanceVerified %+v; want False with %s", c, v1alpha1.ReasonInstanceNotFound)
	}
}

// A verified node whose re-verification finds its instance unlisted stays
// verified and bound while its kubelet reports -- also across a controlplane
// restart -- and is unbound once the node is Unknown.
func TestUnlistedInstanceUnbindsOnlySilentNode(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		ready   corev1.ConditionStatus
		restart bool
		unbound bool
	}{
		"Ready":            {corev1.ConditionTrue, false, false},
		"Ready, restart":   {corev1.ConditionTrue, true, false},
		"Unknown":          {corev1.ConditionUnknown, false, true},
		"Unknown, restart": {corev1.ConditionUnknown, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			r, req := reconcileFixture(t, primaryOnly())
			pass(t, r, req)
			if r.state(req.Name).id == nil {
				t.Fatal("node not verified by the first pass")
			}
			n := &corev1.Node{}
			if err := r.Get(ctx, req.NamespacedName, n); err != nil {
				t.Fatal(err)
			}
			n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: tc.ready}}
			if err := r.Status().Update(ctx, n); err != nil {
				t.Fatal(err)
			}
			r.Lookup = emptyLookup{}
			if tc.restart {
				r.nodes = nil
			} else {
				r.state(req.Name).verifiedAt = time.Time{} // re-verification due
			}
			pass(t, r, req)
			verified := meta.IsStatusConditionTrue(storedZecNode(t, r, req).Status.Conditions, v1alpha1.ConditionInstanceVerified)
			bound := r.state(req.Name).id != nil
			if tc.unbound && verified {
				t.Fatalf("InstanceVerified still True for a silent node whose instance is unlisted")
			}
			if !tc.unbound && (!verified || (!tc.restart && !bound)) {
				t.Fatalf("verified %v, bound %v; want the node kept verified", verified, bound)
			}
		})
	}
}

// A listed instance that comes back without its primary interface was not
// read whole: every instance keeps its primary.
func TestVerifyInstanceWithoutInterfacesIsFailedRead(t *testing.T) {
	l := lookupFixture()
	l.instances["i-1"].Nics = nil
	cfg := &Config{VpcID: "vpc-1", Identity: IdentityConfig{ProviderID: IdentityAuto}}
	n := node(providerid.Format("asia-east-1", "i-1"), "10.0.0.2")
	if _, verr := verifyIdentity(l, cfg, n, goodClaim()); verr == nil ||
		verr.reason != reasonPlatformRead || !verr.inconclusive {
		t.Fatalf("got %v; want an inconclusive %s", verr, reasonPlatformRead)
	}
}

// After a controlplane restart, a node verified before stays verified while
// the platform lists its instance without the primary interface.
func TestRestartWithInstanceWithoutInterfacesKeepsNodeVerified(t *testing.T) {
	r, req := reconcileFixture(t, primaryOnly())
	pass(t, r, req)
	partial := lookupFixture()
	partial.instances["i-1"].Nics = nil
	r.nodes, r.Lookup = nil, partial // the restart: nothing bound in memory
	pass(t, r, req)
	if !meta.IsStatusConditionTrue(storedZecNode(t, r, req).Status.Conditions, v1alpha1.ConditionInstanceVerified) {
		t.Fatal("a restart unbound a verified node on an answer without its interfaces")
	}
}

// ---- the interfaces' read ----

// switchNode answers describe with no interface at all while down is set.
// With limitsGone its limits read fails too, as the platform's does on an
// instance it does not list.
type switchNode struct {
	*fakeNode
	down, limitsGone bool
}

func (n *switchNode) DescribeAttachedNICs() ([]*zecApi.NicInfo, error) {
	if n.down {
		return nil, factory.ErrNoAttachedNIC
	}
	return n.fakeNode.DescribeAttachedNICs()
}

func (n *switchNode) GetInstanceLimit() (*factory.InstanceLimits, error) {
	if n.limitsGone {
		return nil, errors.New("describe instance failed, no result")
	}
	return n.fakeNode.GetInstanceLimit()
}

// scriptedNode answers each describe by its script: "ok" lists the
// interfaces as they are and "none" lists no interface at all. Past the
// script it lists them as they are.
type scriptedNode struct {
	*fakeNode
	script []string
	calls  int
}

func (n *scriptedNode) DescribeAttachedNICs() ([]*zecApi.NicInfo, error) {
	step := "ok"
	if n.calls < len(n.script) {
		step = n.script[n.calls]
	}
	n.calls++
	if step == "none" {
		return nil, factory.ErrNoAttachedNIC
	}
	return n.fakeNode.DescribeAttachedNICs()
}

func reconcileFixture(t *testing.T, fn nodePlatform) (*Reconciler, ctrl.Request) {
	t.Helper()
	n := node(providerid.Format("asia-east-1", "i-1"), "10.0.0.2")
	zn := &v1alpha1.ZecNode{ObjectMeta: metav1.ObjectMeta{Name: n.Name},
		Spec: v1alpha1.ZecNodeSpec{Identity: goodClaim(), IPv4: v1alpha1.IPDemand{Requested: 1}}}
	c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(n, zn).
		WithStatusSubresource(&v1alpha1.ZecNode{}).Build()
	r := testReconciler("ipv4")
	r.Client = c
	r.Cfg.Identity = IdentityConfig{ProviderID: IdentityAuto}
	r.Lookup = lookupFixture()
	r.Recorder = record.NewFakeRecorder(100)
	r.NewNodePlatform = func(*identity) nodePlatform { return fn }
	return r, ctrl.Request{NamespacedName: client.ObjectKey{Name: n.Name}}
}

// pass runs one Reconcile, past minPassInterval.
func pass(t *testing.T, r *Reconciler, req ctrl.Request) ctrl.Result {
	t.Helper()
	r.state(req.Name).passAt = time.Time{}
	res, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A node whose kubelet reports, read with no interface at all, has a failed
// read: nothing is acted on, the interfaces the node had stay listed, and
// the binding stands.
func TestNoInterfaceReadKeepsNodeVerified(t *testing.T) {
	fn := &switchNode{fakeNode: primaryOnly()}
	fn.nics[0].secondary = []string{"10.0.0.10"}
	r, req := reconcileFixture(t, fn)
	pass(t, r, req)
	ns := r.state(req.Name)
	verifiedAt := ns.verifiedAt
	if verifiedAt.IsZero() || ns.id == nil {
		t.Fatal("node not verified by the first pass")
	}

	fn.down = true
	pass(t, r, req)
	if !ns.verifiedAt.Equal(verifiedAt) || ns.id == nil {
		t.Fatalf("verifiedAt %v (was %v), binding %v; want the verification kept", ns.verifiedAt, verifiedAt, ns.id)
	}
	if fn.nextIP != 0 || fn.created != 0 || len(fn.freed) != 0 {
		t.Fatalf("acted on a failed read: assigned %d, created %d, freed %v", fn.nextIP, fn.created, fn.freed)
	}
	zn := &v1alpha1.ZecNode{}
	if err := r.Get(context.Background(), req.NamespacedName, zn); err != nil {
		t.Fatal(err)
	}
	if !meta.IsStatusConditionTrue(zn.Status.Conditions, v1alpha1.ConditionInstanceVerified) {
		t.Fatalf("conditions %+v; want InstanceVerified kept True", zn.Status.Conditions)
	}
	if c := meta.FindStatusCondition(zn.Status.Conditions, v1alpha1.ConditionIPAllocationFailed); c == nil ||
		c.Status != metav1.ConditionTrue || c.Reason != reasonPlatformRead {
		t.Fatalf("IPAllocationFailed %+v; want True with reason %s", c, reasonPlatformRead)
	}
	if len(zn.Status.ENIs) != 1 || len(zn.Status.ENIs[0].IPv4) != 1 {
		t.Fatalf("status interfaces %+v; want the last good read kept", zn.Status.ENIs)
	}
}

// A read with no interface at all ends the binding only when the node is
// Unknown -- its kubelet stopped reporting -- and the platform no longer
// lists the instance: the gone instance is reported, verified again and
// unbound. Anything else is a failed read that leaves the node verified. The
// limits are due for a refresh, and their read fails as the platform's does
// unless the instance is listed: it must not get in the way.
func TestNoInterfaceReadUnbindsOnlySilentUnlisted(t *testing.T) {
	ctx := context.Background()
	lookups := map[string]instanceLookup{"listed": nil, "unlisted": emptyLookup{}, "lookup fails": failingLookup{}}
	for name, tc := range map[string]struct {
		ready  corev1.ConditionStatus // "": no Ready condition
		lookup string
		gone   bool
	}{
		"Unknown, unlisted":      {corev1.ConditionUnknown, "unlisted", true},
		"Unknown, listed":        {corev1.ConditionUnknown, "listed", false},
		"Unknown, lookup fails":  {corev1.ConditionUnknown, "lookup fails", false},
		"Ready, unlisted":        {corev1.ConditionTrue, "unlisted", false},
		"NotReady, unlisted":     {corev1.ConditionFalse, "unlisted", false},
		"no condition, unlisted": {"", "unlisted", false},
	} {
		t.Run(name, func(t *testing.T) {
			fn := &switchNode{fakeNode: primaryOnly()}
			fn.nics[0].secondary = []string{"10.0.0.10"}
			r, req := reconcileFixture(t, fn)
			pass(t, r, req)
			ns := r.state(req.Name)
			if ns.id == nil {
				t.Fatal("node not verified by the first pass")
			}
			if tc.ready != "" {
				n := &corev1.Node{}
				if err := r.Get(ctx, req.NamespacedName, n); err != nil {
					t.Fatal(err)
				}
				n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: tc.ready}}
				if err := r.Status().Update(ctx, n); err != nil {
					t.Fatal(err)
				}
			}

			fn.down, fn.limitsGone = true, tc.lookup != "listed"
			if l := lookups[tc.lookup]; l != nil {
				r.Lookup = l
			}
			ns.limitsAt = time.Time{}
			pass(t, r, req)
			reason := ""
			if c := meta.FindStatusCondition(storedZecNode(t, r, req).Status.Conditions, v1alpha1.ConditionIPAllocationFailed); c != nil {
				reason = c.Reason
			}
			pass(t, r, req) // the re-verification a gone instance asks for
			if fn.nextIP != 0 || fn.created != 0 || len(fn.freed) != 0 {
				t.Fatalf("acted on the read: assigned %d, created %d, freed %v", fn.nextIP, fn.created, fn.freed)
			}
			verified := meta.FindStatusCondition(storedZecNode(t, r, req).Status.Conditions, v1alpha1.ConditionInstanceVerified)
			if tc.gone {
				if reason != v1alpha1.ReasonInstanceNotFound || verified == nil ||
					verified.Status != metav1.ConditionFalse || verified.Reason != v1alpha1.ReasonInstanceNotFound || ns.id != nil {
					t.Fatalf("reason %q, InstanceVerified %+v, binding %v; want %s and unbound",
						reason, verified, ns.id, v1alpha1.ReasonInstanceNotFound)
				}
				return
			}
			if reason != reasonPlatformRead || verified == nil || verified.Status != metav1.ConditionTrue || ns.id == nil {
				t.Fatalf("reason %q, InstanceVerified %+v, binding %v; want %s and still verified",
					reason, verified, ns.id, reasonPlatformRead)
			}
		})
	}
}

// The re-read before freeing takes a read of no interface at all as the
// pass's first read does: for a silent node whose instance is not listed,
// the gone instance is reported, not a failed read.
func TestReReadOfNoInterfaceChecksTheInstance(t *testing.T) {
	fn := &scriptedNode{fakeNode: primaryOnly(), script: []string{"ok", "none"}}
	r := testReconciler("ipv4")
	r.Lookup = emptyLookup{}
	ns := &nodeState{api: fn, id: &identity{instanceID: "i-1"}, silent: true}
	_, res := runState(t, r, ns, zecNode(0))
	if fn.calls != 2 || !errors.Is(res.err, errInstanceGone) || res.reason != v1alpha1.ReasonInstanceNotFound {
		t.Fatalf("after %d reads got %v (%s); want the gone instance reported by the re-read",
			fn.calls, res.err, res.reason)
	}
}

// storedZecNode reads the node's ZecNode back from the API server.
func storedZecNode(t *testing.T, r *Reconciler, req ctrl.Request) *v1alpha1.ZecNode {
	t.Helper()
	zn := &v1alpha1.ZecNode{}
	if err := r.Get(context.Background(), req.NamespacedName, zn); err != nil {
		t.Fatal(err)
	}
	return zn
}
