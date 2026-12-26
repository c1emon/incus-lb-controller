package controller

import (
	"context"
	"net/netip"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func TestLifecycleFirstBindAndPartialConflict(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIP6Annotation] = vip6.String()
	})
	f.store.lbs[vip6] = storedLB{uid: "someone-else"}
	f.steps(1)
	if len(f.store.lbs) != 1 || !slices.Contains(f.get().Finalizers, Finalizer) || f.get().Annotations[bindingKey] == "" {
		t.Fatal("missing durable reservation before first external write")
	}
	if f.step() == nil {
		t.Fatal("expected IPv6 conflict")
	}
	f.status(false, vipA)
	f.assertEvent("VIPConflict")
	delete(f.store.lbs, vip6)
	f.steps(3)
	f.status(true, vipA, vip6)
	if f.store.created[vipA] != 1 {
		t.Fatal("IPv4 recreated after IPv6 was released")
	}
	f.store.subnetErr = context.DeadlineExceeded
	if f.step() == nil {
		t.Fatal("expected subnet read failure")
	}
	f.status(true, vipA, vip6)
	f.store.subnetErr = nil
	f.store.lbs[vipA] = storedLB{uid: "unrelated"}
	if f.step() == nil {
		t.Fatal("ownership loss was not reported")
	}
	f.status(false, vip6)
}

func TestLifecycleConsecutiveChangesAcrossRestart(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.status(true, vipA)
	f.request(vipB)
	f.steps(1)
	f.store.lbs[vipB] = storedLB{uid: "another"}
	if f.step() == nil {
		t.Fatal("expected candidate conflict")
	}
	f.status(false, vipA)
	delete(f.store.lbs, vipB)
	f.restart()
	f.steps(1)
	f.status(true, vipB)
	if _, ok := f.store.lbs[vipA]; !ok {
		t.Fatal("old address dropped before switch checkpoint")
	}
	f.request(vipC)
	f.restart()
	f.store.deleteFailure = vipA
	f.steps(1)
	if f.step() == nil {
		t.Fatal("expected retire timeout")
	}
	f.status(false, vipB)
	if _, ok := f.store.lbs[vipC]; ok {
		t.Fatal("next candidate created before retiring A")
	}
	f.restart()
	f.store.deleteFailure = vipA
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 31111 })
	if f.step() == nil {
		t.Fatal("expected repeated timeout")
	}
	if f.store.lbs[vipB].rules.Backends[0].TargetPort != "31111" {
		t.Fatal("published B stopped reconciling while retiring A")
	}
	f.store.deleteFailure = netip.Addr{}
	f.steps(5)
	f.status(true, vipC)
	if len(f.store.lbs) != 1 || f.store.created[vipB] != 1 {
		t.Fatalf("unexpected external state %+v", f.store.lbs)
	}
}

func TestLifecycleSourceRangeShutdownAndRecovery(t *testing.T) {
	f := newReconcileFixture(t)
	restrict := func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} }
	f.edit(restrict)
	f.steps(1)
	f.status(false)
	f.assertEvent("UnsupportedLoadBalancerSourceRanges")
	if len(f.store.lbs) != 0 || len(f.get().Finalizers) != 0 {
		t.Fatal("first restricted request created binding")
	}
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{} })
	f.steps(3)
	f.status(true, vipA)
	f.request(vipB)
	f.steps(1)
	// Make status publication race a Service change *after* both objects have
	// listeners. Optimistic concurrency must reject publication of B.
	f.store.afterEnsure = func(addr netip.Addr) {
		if addr == vipB {
			f.edit(func(s *corev1.Service) { restrict(s); s.Annotations[VIP4Annotation] = "invalid" })
		}
	}
	if err := f.step(); !apierrors.IsConflict(err) {
		t.Fatalf("expected status conflict, got %v", err)
	}
	f.store.afterEnsure = nil
	if len(f.store.lbs[vipB].rules.Ports) != 1 {
		t.Fatal("test requires a live candidate")
	}
	f.restart()
	f.store.disableFailure = vipB
	if f.step() == nil {
		t.Fatal("expected closure retry")
	}
	if len(f.store.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("old listener survived restriction")
	}
	f.status(false, vipA)
	f.store.disableFailure = netip.Addr{}
	f.steps(1)
	for _, ip := range []netip.Addr{vipA, vipB} {
		if obj := f.store.lbs[ip]; obj.uid == "" || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
			t.Fatal("incomplete disable", ip)
		}
	}
	f.edit(func(s *corev1.Service) {
		s.Spec.LoadBalancerSourceRanges = nil
		s.Spec.Ports[0].NodePort = 31222
		s.Annotations[VIP4Annotation] = vipB.String()
	})
	f.steps(4)
	f.status(true, vipB)
	if f.store.lbs[vipB].rules.Backends[0].TargetPort != "31222" {
		t.Fatal("recovery used stale nodePort")
	}
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 0 })
	f.steps(1)
	f.status(true, vipB)
	if len(f.store.lbs[vipB].rules.Ports) != 0 {
		t.Fatal("invalid ports left obsolete forwarding active")
	}
}

func TestLifecycleShrinkFamilyAndDelete(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIP6Annotation] = vip6.String()
	})
	f.steps(3)
	f.edit(func(s *corev1.Service) { delete(s.Annotations, VIP6Annotation) })
	f.steps(1)
	f.status(false, vipA, vip6)
	f.edit(func(s *corev1.Service) { s.Spec.IPFamilies = s.Spec.IPFamilies[:1] })
	f.store.deleteFailure = vip6
	if f.step() == nil {
		t.Fatal("expected family cleanup timeout")
	}
	f.status(true, vipA, vip6)
	f.store.deleteFailure = netip.Addr{}
	f.steps(2)
	f.status(true, vipA)
	if _, ok := f.store.lbs[vip6]; ok {
		t.Fatal("removed family retained")
	}
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.store.deleteFailure = vipA
	if f.step() == nil || !slices.Contains(f.get().Finalizers, Finalizer) {
		t.Fatal("lost finalizer despite timeout")
	}
	f.store.lbs[vipA] = storedLB{uid: "new-uid"}
	f.store.deleteFailure = netip.Addr{}
	f.restart()
	f.steps(1)
	if err := f.k.Get(f.ctx, f.req.NamespacedName, new(corev1.Service)); !apierrors.IsNotFound(err) {
		t.Fatalf("cleanup did not finish: %v", err)
	}
	if f.store.lbs[vipA].uid != "new-uid" {
		t.Fatal("deleted foreign object")
	}
}

func TestLifecycleScopeRecovery(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(2)
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	original := f.r.Allowed
	f.r.Allowed = []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}
	if f.step() == nil || f.store.lbs[vipA].uid == "" || !slices.Contains(f.get().Finalizers, Finalizer) {
		t.Fatal("narrowed scope discarded cleanup information")
	}
	f.r.Allowed = original
	f.steps(1)
	if len(f.store.lbs) != 0 {
		t.Fatal("restored scope did not finish cleanup")
	}
	if err := f.k.Get(f.ctx, f.req.NamespacedName, new(corev1.Service)); !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

func TestLifecycleSupersededInitialReservation(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(1)
	f.request(vipB)
	f.store.lbs[vipB] = storedLB{uid: "someone-else"}
	f.steps(1)
	if f.step() == nil {
		t.Fatal("expected requested address conflict")
	}
	f.status(false)
	if f.store.created[vipA] != 0 {
		t.Fatal("obsolete first reservation opened a listener")
	}
	delete(f.store.lbs, vipB)
	f.steps(3)
	f.status(true, vipB)
}

func TestLifecycleLostPublishedOwnershipDuringRetirement(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.request(vipB)
	f.steps(2)
	f.status(true, vipB)
	f.request(vipC)
	f.store.lbs[vipB] = storedLB{uid: "foreign"}
	f.restart()
	f.steps(1)
	if f.step() == nil {
		t.Fatal("expected B ownership conflict")
	}
	f.status(false)
	if _, exists := f.store.lbs[vipA]; exists {
		t.Fatal("old A retained after B lost ownership")
	}
	f.steps(1)
	if f.step() == nil {
		t.Fatal("expected B conflict while C was prepared")
	}
	f.status(true, vipC)
	f.steps(3)
	if f.store.lbs[vipB].uid != "foreign" || f.store.created[vipC] != 1 {
		t.Fatal("foreign B touched or C failed to converge")
	}
}

func TestLifecycleConfirmedMissingPublishedAddress(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.status(true, vipA)
	delete(f.store.lbs, vipA)
	f.store.createRejected = vipA
	if f.step() == nil {
		t.Fatal("expected create rejection")
	}
	f.status(false)
	f.store.createRejected = netip.Addr{}
	f.steps(1)
	f.status(true, vipA)
}

func TestInvalidRequestClosesUnpublishedCandidate(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	f.request(vipB)
	f.steps(1)
	f.store.afterEnsure = func(address netip.Addr) {
		if address == vipB {
			f.edit(func(s *corev1.Service) {
				delete(s.Annotations, VIP4Annotation)
				s.Spec.Ports[0].NodePort = 31111
			})
		}
	}
	if err := f.step(); !apierrors.IsConflict(err) {
		t.Fatalf("expected publication conflict, got %v", err)
	}
	f.store.afterEnsure = nil
	f.restart()
	f.store.disableFailure = vipB
	if f.step() == nil {
		t.Fatal("expected shutdown retry")
	}
	f.status(false, vipA)
	if f.store.lbs[vipA].rules.Backends[0].TargetPort != "31111" {
		t.Fatal("published listener was not updated")
	}
	f.store.disableFailure = netip.Addr{}
	f.store.subnetErr = context.DeadlineExceeded
	if f.step() == nil {
		t.Fatal("expected subnet failure")
	}
	obj := f.store.lbs[vipB]
	if obj.uid == "" || len(obj.rules.Backends)+len(obj.rules.Ports) != 0 {
		t.Fatal("candidate should remain owned with forwarding disabled")
	}
	f.store.subnetErr = nil
	f.request(vipB)
	f.steps(5)
	f.status(true, vipB)
	if f.store.lbs[vipB].rules.Backends[0].TargetPort != "31111" || f.store.created[vipB] != 1 {
		t.Fatal("candidate did not recover with the latest port")
	}
}
