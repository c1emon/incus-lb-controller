package controller

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestClaimProtectsAfterExit(t *testing.T) {
	f, m := claimFixture(t)
	f.r.metrics = new(controllerMetrics)
	f.steps(5)
	s := f.get()
	for _, c := range []*claim{proposal("admin", s), explicit("endpoint", s)} {
		got := makeClaim(t, f, c)
		if got.Status.Result != "Reserved" {
			t.Fatal(got.Status)
		}
	}
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(3)
	if f.r.metrics.count() != 0 {
		t.Fatal("retained VIP counted as pending")
	}
	if obj, ok := m.lbs[vipA]; !ok || obj.uid != "" || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 || len(m.marks[vipA]) != 2 {
		t.Fatal("unsafe exit", obj)
	}
	s.UID = "replacement"
	s.ResourceVersion = ""
	s.Finalizers = nil
	delete(s.Annotations, lbapi.BindingAnnotation)
	s.Status = corev1.ServiceStatus{}
	if e := f.k.Create(f.ctx, s); e != nil {
		t.Fatal(e)
	}
	f.restart()
	for range 4 {
		_ = f.step()
	}
	if m.lbs[vipA].uid != "" || hasIngress(f.get(), vipA) {
		t.Fatal("unexpected takeover")
	}
}

type lostClaimResponse struct{ client.Client }

func (c lostClaimResponse) Status() client.SubResourceWriter { return missingAck{c.Client.Status()} }

type missingAck struct{ client.SubResourceWriter }

func (w missingAck) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if e := w.SubResourceWriter.Update(ctx, obj, opts...); e != nil {
		return e
	}
	return context.DeadlineExceeded
}

func TestReleaseCheckpointsAndLostResponses(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	other := makeClaim(t, f, explicit("sibling", f.get()))
	if c.Status.Result != "Reserved" || other.Status.Result != "Reserved" {
		t.Fatal(c.Status, other.Status)
	}
	c.Spec.Intent = lbapi.IntentRelease
	c.Spec.RequestID = "release"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Client = cleanupStatusConflict{f.k}
	c = attemptClaim(t, f, c)
	if len(m.marks[vipA]) != 2 || c.Status.Reason == "ReleaseInProgress" {
		t.Fatal("cleanup without progress")
	}
	f.r.Client = lostClaimResponse{f.k}
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Pending" || c.Status.Reason != "ReleaseInProgress" || len(m.marks[vipA]) != 2 {
		t.Fatal("progress", c.Status)
	}
	f.restart()
	m = f.r.Store.(*testLBStore)
	m.blocked = vipA
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" || c.Status.Reason != "ReleaseInProgress" || len(m.marks[vipA]) != 2 {
		t.Fatal(c.Status)
	}
	m.blocked = netip.Addr{}
	f.r.Client = releaseReceiptConflict{f.k}
	c = attemptClaim(t, f, c)
	if c.Status.Result == "Released" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != string(other.UID) {
		t.Fatal("partial cleanup", c.Status)
	}
	f.restart()
	m = f.r.Store.(*testLBStore)
	f.r.Client = lostClaimResponse{f.k}
	m.after = func() { t.Fatal("repeated cleanup after durable removal") }
	c = runClaim(t, f, c, 3)
	if !released(c) || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal(c.Status)
	}
}

func TestEarlyReleaseAndStatusLoss(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := explicit("waiting", f.get())
	c.Spec.ServicePort = 443
	c = makeClaim(t, f, c)
	if c.Status.Result != "Rejected" {
		t.Fatal(c.Status)
	}
	c.Spec.Intent = lbapi.IntentRelease
	c.Spec.RequestID = "cancel"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Pending" || c.Status.RequestID != "cancel" {
		t.Fatal(c.Status)
	}
	f.restart()
	c = runClaim(t, f, c, 2)
	if !released(c) || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal(c.Status)
	}
	c.Status = receipt{}
	if e := f.k.Status().Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Unknown" {
		t.Fatal("invented release progress", c.Status)
	}
}

func TestReleaseCannotEraseUnreportedPost(t *testing.T) {
	f, m := claimFixture(t)
	c := explicit("hold", f.get())
	c.Spec.RequireAllocated = false
	c.Spec.ServiceRef = nil
	c.Spec.Protocol = ""
	c.Spec.ServicePort = 0
	c = makeClaim(t, f, c)
	if c.Status.Result != "Pending" {
		t.Fatal(c.Status)
	}
	f.request(vipC)
	store := &lostCreation{testLBStore: m}
	f.r.Store = store
	store.afterSend = func() { f.r.Client = cleanupStatusConflict{f.k} }
	c = attemptClaim(t, f, c)
	if !store.sent || c.Status.Result != "Pending" {
		t.Fatal("expected pending POST", c.Status)
	}
	c.Generation++
	c.Spec.Intent = lbapi.IntentRelease
	c.Spec.RequestID = "release"
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Client = f.k
	c = attemptClaim(t, f, c)
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Unknown" || c.Status.Reason != "ReleaseUnverified" || pendingMethod(c.Status.PendingOperations, vipA) != "POST" {
		t.Fatal(c.Status)
	}
}

func TestExplicitReleaseRequiresNoOtherMarkedAddress(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("hold", f.get()))
	if c.Status.Result != lbapi.ResultReserved {
		t.Fatal(c.Status)
	}
	m.lbs[vip6] = storedLB{deploymentUID: f.r.DeploymentUID}
	m.marks[vip6] = []incus.Mark{{UID: string(c.UID), Generation: 1}}
	c.Generation++
	c.Spec.Intent, c.Spec.RequestID = lbapi.IntentRelease, "release"
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c = runClaim(t, f, c, 1)
	f.restart()
	c = attemptClaim(t, f, c)
	if released(c) || c.Status.Reason != lbapi.ReasonReleaseInProgress || len(m.marks[vip6]) != 1 {
		t.Fatal("ignored or modified an unexpected Claim location", c.Status)
	}
	delete(m.marks, vip6)
	delete(m.lbs, vip6)
	if c = runClaim(t, f, c, 2); !released(c) {
		t.Fatal(c.Status)
	}
}

func TestReleaseReceiptAfterForeignSuccession(t *testing.T) {
	for _, residual := range []bool{false, true} {
		f, m := claimFixture(t)
		c := explicit("hold", f.get())
		c.Spec.RequireAllocated = false
		c.Spec.ServiceRef = nil
		c.Spec.Protocol = ""
		c.Spec.ServicePort = 0
		f.request(vipC)
		c = makeClaim(t, f, c)
		if c.Status.Result != "Reserved" {
			t.Fatal(c.Status)
		}
		c.Generation++
		c.Spec.RequestID = "release"
		c.Spec.Intent = lbapi.IntentRelease
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		c = runClaim(t, f, c, 1)
		f.r.Client = releaseReceiptConflict{f.k}
		c = attemptClaim(t, f, c)
		if _, ok := m.lbs[vipA]; ok || c.Status.Reason != lbapi.ReasonReleaseInProgress {
			t.Fatal("missed released object", c.Status)
		}
		m.lbs[vipA] = storedLB{deploymentUID: "successor", namespace: "apps", name: "new", uid: "other"}
		if residual {
			m.marks[vipA] = []incus.Mark{{UID: string(c.UID), Generation: 1}}
		}
		f.restart()
		c = attemptClaim(t, f, c)
		if released(c) == residual || m.lbs[vipA].uid != "other" || residual && len(m.marks[vipA]) != 1 {
			t.Fatal("unsafe successor handling", c.Status)
		}
	}
}

func TestOrdinaryCleanupAfterForeignSuccession(t *testing.T) {
	for _, deleting := range []bool{true, false} {
		f, m := claimFixture(t)
		f.request(vipC)
		c := makeClaim(t, f, proposal("ordinary", nil))
		if deleting {
			if err := f.k.Delete(f.ctx, c); err != nil {
				t.Fatal(err)
			}
		} else {
			c.Generation++
			c.Spec.VIP = vipB.String()
			if err := f.k.Update(f.ctx, c); err != nil {
				t.Fatal(err)
			}
			c = runClaim(t, f, c, 1)
			if c.Status.RetiringVIP != vipA.String() {
				t.Fatal(c.Status)
			}
		}
		// The last mark was removed just before the old leader stopped.
		delete(m.marks, vipA)
		m.lbs[vipA] = storedLB{deploymentUID: "other", uid: "new", namespace: "ns", name: "other"}
		f.restart()
		if _, err := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c)}); err != nil {
			t.Fatal(err)
		}
		err := f.k.Get(f.ctx, client.ObjectKeyFromObject(c), c)
		if deleting && !apierrors.IsNotFound(err) || !deleting && (err != nil || c.Status.RetiringVIP != "") || m.lbs[vipA].uid != "new" {
			t.Fatal("ordinary cleanup incomplete", c.Status, err)
		}
	}
}

func TestOrdinaryCleanupRetainsFinalizerForForeignMarkAfterStatusLoss(t *testing.T) {
	f, m := claimFixture(t)
	f.request(vipC)
	c := makeClaim(t, f, proposal("ordinary", nil))
	// The old address is no longer discoverable through spec or status.
	c.Generation++
	c.Spec.VIP = vipB.String()
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c.Status = receipt{}
	if err := f.k.Status().Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := f.k.Delete(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	m.lbs[vipA] = foreignLB("new")
	f.restart()
	key := client.ObjectKeyFromObject(c)
	if _, err := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: key}); !errors.Is(err, incus.ErrConflict) {
		t.Fatalf("expected conflict with remaining mark, got %v", err)
	}
	var live claim
	if err := f.k.Get(f.ctx, key, &live); err != nil || len(live.Finalizers) != 1 || live.Finalizers[0] != c.Finalizers[0] {
		t.Fatal("lost cleanup responsibility", live.Finalizers, err)
	}
	if m.lbs[vipA].uid != "new" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != string(c.UID) {
		t.Fatal("foreign reservation changed")
	}
	delete(m.marks, vipA)
	if _, err := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := f.k.Get(f.ctx, key, &live); !apierrors.IsNotFound(err) {
		t.Fatal("cleanup did not resume", err)
	}
}

type unreadableSuccessor struct{ *testLBStore }

func (unreadableSuccessor) ReadVIP(context.Context, string, netip.Addr) (incus.Snapshot, error) {
	return incus.Snapshot{}, incus.ErrConflict
}

func TestCleanupRequiresVerifiedForeignSnapshot(t *testing.T) {
	f, m := claimFixture(t)
	c := proposal("ordinary", nil)
	r := f.view()
	m.lbs[vipA] = foreignLB("new")
	m.marks[vipA] = []incus.Mark{{UID: string(c.UID), Generation: 1}}
	if err := r.drop(f.ctx, c, vipA); !errors.Is(err, incus.ErrConflict) {
		t.Fatal("accepted residual mark on point read", err)
	}
	f.r.Store = unreadableSuccessor{m}
	if err := r.drop(f.ctx, c, vipA); !errors.Is(err, incus.ErrConflict) {
		t.Fatal("accepted unreadable foreign snapshot", err)
	}
}

func TestCleanupRejectsFutureMarker(t *testing.T) {
	for _, p := range []string{lbapi.ReleasePolicyExplicit, lbapi.ReleasePolicyOnDelete} {
		t.Run(p, func(t *testing.T) {
			f, m := claimFixture(t)
			c := emptyProtection(t, f, p)
			m.marks[vipA][0].Generation = 99
			for range 2 {
				c = attemptClaim(t, f, c)
			}
			if released(c) || len(m.marks[vipA]) != 1 || len(c.Finalizers) == 0 {
				t.Fatal("destroyed disputed protection", c.Status)
			}
		})
	}
}

func TestReleasePendingSiblings(t *testing.T) {
	for _, event := range []string{"Confirmed", "Unverified"} {
		t.Run(event, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			claims := []*claim{makeClaim(t, f, explicit("one", f.get())), makeClaim(t, f, explicit("two", f.get()))}
			if e := f.k.Delete(f.ctx, f.get()); e != nil {
				t.Fatal(e)
			}
			f.steps(2)
			for i, c := range claims {
				m.marks[vipA][i].InvalidationPending = event
				c.Spec.Intent = lbapi.IntentRelease
				c.Spec.RequestID = "release"
				c.Generation++
				if e := f.k.Update(f.ctx, c); e != nil {
					t.Fatal(e)
				}
				claims[i] = runClaim(t, f, c, 1)
			}
			f.restart()
			for i, c := range claims {
				c = attemptClaim(t, f, c)
				if !released(c) {
					t.Fatal("blocked by sibling", c.Status)
				}
				if i == 0 && (len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != "two" || m.marks[vipA][0].InvalidationPending != event) {
					t.Fatal("changed sibling")
				}
				f.restart()
			}
			if _, exists := m.lbs[vipA]; exists {
				t.Fatal("not retired")
			}
		})
	}
}

type failedClaimLookup struct{ *testLBStore }

func (failedClaimLookup) ClaimVIPs(context.Context, string, string) (map[netip.Addr]int64, error) {
	return nil, context.DeadlineExceeded
}

func cancellationEvents(t *testing.T, f *reconcileFixture) *claim {
	c := explicit("cancel", f.get())
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c.Spec.Intent = lbapi.IntentRelease
	c.Spec.RequestID = "new"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	return c
}
func TestCancellationWatchBehindDirectRead(t *testing.T) {
	f, _ := claimFixture(t)
	c := cancellationEvents(t, f)
	f.restart()
	c = runClaim(t, f, c, 1)
	if c.Status.Release == nil || c.Status.Release.Phase != "Started" || c.Annotations[lbapi.UnstartedAnnotation] != "" {
		t.Fatal(c.Status)
	}
	f.restart()
	if c = runClaim(t, f, c, 1); !released(c) {
		t.Fatal(c.Status)
	}
}
func TestObservedCancellationBeforeFirstReconcile(t *testing.T) {
	f, _ := claimFixture(t)
	c := cancellationEvents(t, f)
	f.r.Store = failedClaimLookup{f.store}
	key := client.ObjectKeyFromObject(c)
	if _, err := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: key}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected retry after inventory timeout, got %v", err)
	}
	var live claim
	if err := f.k.Get(f.ctx, key, &live); err != nil || !live.Status.Equal(receipt{}) || len(live.Finalizers) != 1 {
		t.Fatal("failed lookup changed release state", live.Status, live.Finalizers, err)
	}
	f.r.Store = f.store
	c = runClaim(t, f, c, 1)
	if c.Status.Reason != lbapi.ReasonReleaseInProgress {
		t.Fatal(c.Status)
	}
	c = runClaim(t, f, c, 2)
	if !released(c) {
		t.Fatal(c.Status)
	}
}

func TestLostReleaseHistoryRemainsUnknown(t *testing.T) {
	f, _ := claimFixture(t)
	c := explicit("lost", f.get())
	c.Annotations = nil
	c.Spec.Intent = lbapi.IntentRelease
	c.Spec.RequestID = "new"
	c.Generation++
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	r, e := f.r.view(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = r.release(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 3)
	if c.Status.Result != "Unknown" || c.Status.Reason != "ReleaseHistoryUnknown" {
		t.Fatal(c.Status)
	}
}

type interruptedProof struct {
	client.Client
	applied bool
}

func (w interruptedProof) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*claim); !ok {
		return w.Client.Patch(ctx, obj, p, opts...)
	}
	if w.applied {
		if err := w.Client.Patch(ctx, obj, p, opts...); err != nil {
			return err
		}
	}
	return context.DeadlineExceeded
}

func TestReleaseProofInterruption(t *testing.T) {
	for _, applied := range []bool{false, true} {
		f, m := claimFixture(t)
		c := cancellationEvents(t, f)
		f.r.Client = interruptedProof{f.k, applied}
		c = attemptClaim(t, f, c)
		if c.Status.Release == nil || c.Status.Release.Phase != "Started" || (c.Annotations[lbapi.UnstartedAnnotation] == "v1") == applied || len(m.lbs) != 0 {
			t.Fatal("unexpected checkpoint", applied, c.Status)
		}
		f.restart()
		c = runClaim(t, f, c, 3)
		if !released(c) || len(m.lbs) != 0 {
			t.Fatal(applied, c.Status)
		}
	}
}

func TestIntentChangeWithInitialCheckpoint(t *testing.T) {
	f, m := claimFixture(t)
	c := explicit("before-consume", f.get())
	if err := f.k.Create(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.r.Client = interruptedProof{f.k, false}
	c = attemptClaim(t, f, c)
	if c.Status.Protection == nil || c.Annotations[lbapi.UnstartedAnnotation] != "v1" {
		t.Fatal("missing initial proof")
	}
	c.Spec.Intent = lbapi.IntentRelease
	c.Spec.RequestID = "release"
	c.Generation++
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.restart()
	c = runClaim(t, f, c, 3)
	if !released(c) || len(m.lbs) != 0 {
		t.Fatal(c.Status)
	}
}

type releaseReceiptConflict struct{ client.Client }
type releaseReceiptWriter struct{ client.SubResourceWriter }

func (w releaseReceiptConflict) Status() client.SubResourceWriter {
	return releaseReceiptWriter{w.Client.Status()}
}
func (w releaseReceiptWriter) Update(ctx context.Context, o client.Object, opts ...client.SubResourceUpdateOption) error {
	if c, ok := o.(*claim); ok && c.Status.Result == lbapi.ResultReleased {
		return context.DeadlineExceeded
	}
	return w.SubResourceWriter.Update(ctx, o, opts...)
}

func TestCompletedReleaseOnlyRefreshesObservation(t *testing.T) {
	f, m := claimFixture(t)
	c := emptyProtection(t, f, lbapi.ReleasePolicyExplicit)
	c = runClaim(t, f, c, 2)
	if !released(c) || c.Status.Release.Original == nil {
		t.Fatal(c.Status)
	}
	generation := c.Status.Release.Generation
	m.lbs[vipA] = foreignLB("successor")
	if err := f.k.Delete(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c = runClaim(t, f, c, 0)
	if c.Generation == generation {
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	f.restart()
	f.r.Store = failedVIPRead{f.store}
	c = runClaim(t, f, c, 1)
	if !released(c) || c.Status.Release.Generation != generation || m.lbs[vipA].uid != "successor" {
		t.Fatal(c.Status)
	}
}
