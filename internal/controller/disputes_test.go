package controller

import (
	"context"
	"errors"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sync"
	"testing"
)

type uncertainCommit struct{ *claimStore }

func (u uncertainCommit) Commit(ctx context.Context, a, b incus.Snapshot, uid string) error {
	if e := u.claimStore.Commit(ctx, a, b, uid); e != nil {
		return e
	}
	return incus.ErrUncertain
}
func TestUncertainAcrossLeaderChange(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	s := f.get()
	f.r.Store = uncertainCommit{m}
	f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
	if !errors.Is(f.step(), incus.ErrUncertain) {
		t.Fatal("lost ambiguity")
	}
	f.restart()
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if f.step() == nil {
			t.Fatal("detached on temporary empty read")
		}
	}
	if f.get().UID != s.UID {
		t.Fatal("lost identity")
	}
}
func TestReleaseCannotConfirmLateDelete(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("late", f.get()))
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(2)
	c.Spec.Intent = "Release"
	c.Spec.RequestID = "release"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	f.r.Store = uncertainCommit{m}
	key := client.ObjectKey{Name: c.Name}
	if _, e := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: key}); e == nil {
		t.Fatal("unconfirmed delete")
	}
	f.r.Store = m
	f.restart()
	_, _ = f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: key})
	if e := f.k.Get(f.ctx, key, c); e != nil {
		t.Fatal(e)
	}
	if c.Status.Result != "Unknown" || c.Status.Reason != releasing {
		t.Fatal(c.Status)
	}
}

func TestObservedCancellationBeforeFirstReconcile(t *testing.T) {
	f, _ := claimFixture(t)
	c := explicit("cancel", f.get())
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.earlyReleases = new(sync.Map)
	event := func() *unstructured.Unstructured {
		obj, e := runtime.DefaultUnstructuredConverter.ToUnstructured(c)
		if e != nil {
			t.Fatal(e)
		}
		return &unstructured.Unstructured{Object: obj}
	}
	old := event()
	c.Spec.Intent = "Release"
	c.Spec.RequestID = "new"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.observeIntent(old, event())
	c = runClaim(t, f, c, 3)
	if !released(c) {
		t.Fatal(c.Status)
	}
}
func TestMisdeletedReserveUsesOriginalGeneration(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("misdeleted", f.get()))
	original := c.Status
	if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	if c.Status.Result != "Reserved" || c.Status.ObservedGeneration != c.Generation || c.Status.LastTransitionTime != original.LastTransitionTime || m.marks[vipA][0].Generation != original.ObservedGeneration {
		t.Fatal(c.Status)
	}
}

func TestLostReleaseHistoryRemainsUnknown(t *testing.T) {
	f, _ := claimFixture(t)
	c := explicit("lost", f.get())
	c.Spec.Intent = "Release"
	c.Spec.RequestID = "new"
	c.Generation++
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.earlyReleases = new(sync.Map)
	f.r.earlyReleases.Store(c.UID, c.Spec.RequestID)
	// The fake client discards managed fields on create. Supply the live API evidence to the first pass.
	c.ManagedFields = []metav1.ManagedFieldsEntry{{Subresource: "status"}}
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

func TestOrphanForwardingOnReservedAddress(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("orphan", f.get()))
	rules := m.lbs[vipA].rules
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(3)
	obj := m.lbs[vipA]
	obj.rules = rules
	m.lbs[vipA] = obj
	misroute(t, f, m)
	f.restart()
	_, _ = f.r.Reconcile(f.ctx, ctrl.Request{})
	if !incus.EqualRules(m.lbs[vipA].rules, incus.Rules{}) || m.marks[vipA][0].InvalidationPending != "Confirmed" {
		t.Fatal("unexpected forwarding left on unbound VIP")
	}
	c = runClaim(t, f, c, 2)
	if c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
}

func TestRestartOnlySharesServerState(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	old := f.r
	old.pendingBindings[incus.Reservation{VIP: vipB}] = "DELETE"
	old.earlyReleases = new(sync.Map)
	old.earlyReleases.Store(c.UID, "early")
	old.metrics = new(controllerMetrics)
	m.blocked = vipC
	m.after = func() { t.Fatal("inherited callback") }
	f.restart()
	r, e := f.r.view(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	if r.Client == old.Client || r.Store == old.Store || r.metrics == old.metrics || r.earlyReleases != nil || r.unresolved(vipB) || r.unresolved(vipC) {
		t.Fatal("inherited process-local evidence")
	}
	if !confirmedPublication(f.get(), vipA) || len(r.claims) != 1 {
		t.Fatal("lost Kubernetes state")
	}
	snap, e := r.snapshots.ReadVIP(f.ctx, r.DeploymentUID, vipA)
	if e != nil || snap.Index(string(c.UID)) < 0 || snap.Owner != r.serviceOwner(f.get()) {
		t.Fatal("lost Incus state", e)
	}
}
