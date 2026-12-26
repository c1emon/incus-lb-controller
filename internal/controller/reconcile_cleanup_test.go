package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func ambiguousExitFixture(t *testing.T) *reconcileFixture {
	t.Helper()
	f := newReconcileFixture(t)
	f.steps(3)
	f.store.lbs[vipB] = f.store.lbs[vipA]
	other := f.store.lbs[vipA]
	other.uid = "another-service"
	f.store.lbs[vipC] = other
	appendIngress(t, f, vipB)
	appendIngress(t, f, vipC)
	s := f.get()
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: "OtherReady", Status: metav1.ConditionTrue, Reason: "Ready"})
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestExitWithAmbiguousOwnedIngress(t *testing.T) {
	for _, action := range []string{"delete", "ClusterIP"} {
		t.Run(action, func(t *testing.T) {
			f := ambiguousExitFixture(t)
			if action == "delete" {
				// Keep the Service visible after our finalizer has been released.
				f.edit(func(s *corev1.Service) { s.Finalizers = append(s.Finalizers, "example.org/cleanup") })
				if err := f.k.Delete(f.ctx, f.get()); err != nil {
					t.Fatal(err)
				}
			} else {
				f.edit(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
					s.Spec.LoadBalancerClass = nil
				})
			}
			f.store.deleteFailure = vipB
			if err := f.step(); err == nil || !slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) {
				t.Fatal("failed deletion did not retain the finalizer")
			}
			if _, exists := f.store.lbs[vipA]; exists || len(f.store.lbs[vipB].rules.Ports) != 0 {
				t.Fatal("old listener stayed open during cleanup")
			}
			// A belongs to another Service when the next replica retries.
			f.store.lbs[vipA] = f.store.lbs[vipC]
			appendIngress(t, f, vipA)
			f.store.deleteFailure = netip.Addr{}
			f.restart()
			f.steps(1)
			s := f.get()
			if slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) || s.Annotations[lbapi.BindingAnnotation] != "" || hasIngress(s, vipB) ||
				!meta.IsStatusConditionTrue(s.Status.Conditions, "OtherReady") {
				t.Fatal("incomplete cleanup or changed unrelated condition")
			}
			if _, exists := f.store.lbs[vipB]; exists {
				t.Fatal("unrecorded owned address survived retry")
			}
			for _, addr := range []netip.Addr{vipA, vipC} {
				if !hasIngress(s, addr) || f.store.lbs[addr].uid != "another-service" || len(f.store.lbs[addr].rules.Ports) == 0 {
					t.Fatalf("changed foreign VIP %s or its status", addr)
				}
			}
		})
	}
}

type cleanupStatusConflict struct{ client.Client }
type conflictingStatusWriter struct{ client.SubResourceWriter }

func (c cleanupStatusConflict) Status() client.SubResourceWriter {
	return conflictingStatusWriter{c.Client.Status()}
}

func (conflictingStatusWriter) Update(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
	return apierrors.NewConflict(corev1.Resource("services/status"), obj.GetName(), nil)
}

func TestExitStatusConflictPreservesOwnershipEvidence(t *testing.T) {
	f := ambiguousExitFixture(t)
	f.edit(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeClusterIP })
	f.r.Client = cleanupStatusConflict{f.k}
	if err := f.step(); !apierrors.IsConflict(err) {
		t.Fatalf("expected status conflict, got %v", err)
	}
	for _, addr := range []netip.Addr{vipA, vipB} {
		if lb := f.store.lbs[addr]; lb.uid == "" || len(lb.rules.Ports) != 0 || !hasIngress(f.get(), addr) {
			t.Fatalf("conflicted withdrawal lost ownership evidence or left %s open", addr)
		}
	}
	f.r.Client = f.k
	f.restart()
	f.steps(1)
	if s := f.get(); slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) || hasIngress(s, vipA) || hasIngress(s, vipB) || !hasIngress(s, vipC) {
		t.Fatal("did not finish withdrawal after conflict")
	}
}

func TestFinalizerWriteConflictAfterLastDelete(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	replacement := f.store.lbs[vipA]
	replacement.uid = "replacement-service"
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.r.Client = recoveryWriteConflict{f.k}
	if err := f.step(); !apierrors.IsConflict(err) {
		t.Fatalf("expected finalizer write conflict, got %v", err)
	}
	if len(f.store.lbs) != 0 || !slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) {
		t.Fatal("expected successful external delete before the finalizer checkpoint")
	}
	f.store.lbs[vipA] = replacement
	f.r.Client = f.k
	f.restart()
	f.steps(1)
	if err := f.k.Get(f.ctx, f.req.NamespacedName, new(corev1.Service)); !apierrors.IsNotFound(err) {
		t.Fatalf("old Service still present: %v", err)
	}
	if got := f.store.lbs[vipA]; got.uid != replacement.uid || len(got.rules.Ports) == 0 {
		t.Fatal("retry modified the new owner's listener")
	}
}

type forbiddenFinalizerUpdate struct{ client.Client }

func (forbiddenFinalizerUpdate) Update(_ context.Context, s client.Object, _ ...client.UpdateOption) error {
	return apierrors.NewForbidden(corev1.Resource("services"), s.GetName(), errors.New("metadata updates denied"))
}

func TestBlockedFinalizerDoesNotRewriteStableFailure(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.r.Client = forbiddenFinalizerUpdate{f.k}
	if err := f.step(); !apierrors.IsForbidden(err) {
		t.Fatalf("expected metadata denial: %v", err)
	}
	s := f.get()
	c := meta.FindStatusCondition(s.Status.Conditions, lbapi.ConditionReconciled)
	if c == nil || c.Reason != "CleanupPending" || len(f.store.lbs) != 0 {
		t.Fatalf("unexpected cleanup state: %+v", c)
	}
	for range 3 {
		if !apierrors.IsForbidden(f.step()) || f.get().ResourceVersion != s.ResourceVersion {
			t.Fatal("unchanged finalizer failure rewrote status")
		}
	}
	f.r.Client = f.k
	f.steps(1)
	if err := f.k.Get(f.ctx, f.req.NamespacedName, new(corev1.Service)); !apierrors.IsNotFound(err) {
		t.Fatalf("cleanup did not resume: %v", err)
	}
}

func TestDeletingServiceWithDamagedBindingClosesVerifiedListeners(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	s := f.get()
	owner := f.r.serviceOwner(s)
	f.r.Store = &unboundReservationStore{f.store, []incus.Reservation{{Owner: owner, VIP: vipA}}}
	f.edit(func(s *corev1.Service) { delete(s.Annotations, lbapi.BindingAnnotation) })
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	if err := f.step(); !errors.Is(err, errOwnership) {
		t.Fatalf("missing checkpoint diagnosis: %v", err)
	}
	lb, found := f.store.lbs[vipA]
	if !found || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 || !slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) {
		t.Fatal("deleting Service lost ownership evidence or continued forwarding")
	}
}

func TestExitClosesPublishedVIPDespiteStaleBindingAndInventoryFailure(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	old := f.get().Annotations[lbapi.BindingAnnotation]
	f.request(vipB)
	f.steps(5)
	f.status(true, vipB)
	f.edit(func(s *corev1.Service) { s.Annotations[lbapi.BindingAnnotation] = old })
	svc := f.get()
	svc.Status.LoadBalancer.Ingress = nil
	if err := f.k.Status().Update(f.ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.r.Store = inventoryReadFailure{f.store}
	if err := f.step(); !errors.Is(err, errOwnership) {
		t.Fatalf("missing inventory error: %v", err)
	}
	obj, ok := f.store.lbs[vipB]
	if !ok || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 || !slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) || !confirmedPublication(f.get(), vipB) {
		t.Fatal("lost cleanup evidence or left a known VIP forwarding")
	}
}
