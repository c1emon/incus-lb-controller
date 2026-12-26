package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func TestRemovedFamilyWithAmbiguousIngressStopsForwarding(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6Annotation] = vip6.String()
	})
	f.steps(4)
	extra := vip6.Next()
	foreign := extra.Next()
	f.store.lbs[extra] = f.store.lbs[vip6]
	other := f.store.lbs[vip6]
	other.uid = "another-service"
	f.store.lbs[foreign] = other
	s := f.get()
	checkpoint := s.Annotations[lbapi.BindingAnnotation]
	for _, addr := range []netip.Addr{extra, foreign} {
		entry := corev1.LoadBalancerIngress{IP: addr.String()}
		s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, entry)
	}
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
		s.Annotations[lbapi.VIP4Annotation] = vipA.String()
		delete(s.Annotations, lbapi.VIP6Annotation)
	})
	f.r.Store = inventoryReadFailure{f.store}
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected inventory failure, got %v", err)
	}
	for _, addr := range []netip.Addr{vip6, extra} {
		if lb, ok := f.store.lbs[addr]; !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
			t.Fatalf("expected closed reservation at %s during inventory failure", addr)
		}
	}
	if s := f.get(); s.Annotations[lbapi.BindingAnnotation] != checkpoint || !confirmedPublication(s, vip6) {
		t.Fatal("lost checkpoint before inventory recovered")
	}
	f.r.Store = f.store
	if err := f.step(); !errors.Is(err, errOwnership) {
		t.Fatalf("expected publication ambiguity, got %v", err)
	}
	for _, addr := range []netip.Addr{vip6, extra} {
		if _, ok := f.store.lbs[addr]; ok {
			t.Fatalf("removed family retained %s", addr)
		}
	}
	if confirmedPublication(f.get(), vip6) || hasIngress(f.get(), vip6) {
		t.Fatal("retired IPv6 publication survived")
	}
	f.steps(4)
	s = f.get()
	if !confirmedPublication(s, vipA) || !hasIngress(s, vipA) || len(f.store.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("lost healthy IPv4 publication")
	}
	for _, addr := range []netip.Addr{extra, foreign} {
		if !slices.ContainsFunc(s.Status.LoadBalancer.Ingress, func(e corev1.LoadBalancerIngress) bool {
			return e.IP == addr.String() && e.IPMode == nil
		}) {
			t.Fatalf("changed third-party ingress at %s", addr)
		}
	}
	if lb := f.store.lbs[foreign]; lb.uid != other.uid || len(lb.rules.Ports) == 0 {
		t.Fatal("removed family cleanup modified a third-party listener")
	}
}

func TestRemovedSecondaryFamilyRetiresDuringPrimaryRecovery(t *testing.T) {
	for _, policy := range []string{"unrestricted", "source ranges", "invalid port"} {
		t.Run(policy, func(t *testing.T) { verifyRemovedFamilyDuringRecovery(t, policy) })
	}
}

func verifyRemovedFamilyDuringRecovery(t *testing.T, policy string) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6Annotation] = vip6.String()
	})
	f.steps(4)
	f.status(true, vipA, vip6)
	f.edit(func(s *corev1.Service) {
		b, err := f.r.loadBinding(s)
		if err != nil {
			t.Fatal(err)
		}
		delete(b.Families, corev1.IPv4Protocol)
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		s.Annotations[lbapi.BindingAnnotation] = string(raw)
		s.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
		s.Annotations[lbapi.VIP4Annotation] = vipA.String()
		delete(s.Annotations, lbapi.VIP6Annotation)
		switch policy {
		case "source ranges":
			s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
		case "invalid port":
			s.Spec.Ports[0].NodePort = 0
		}
	})
	checkpoint := f.get().Annotations[lbapi.BindingAnnotation]
	// A restored checkpoint can omit a candidate that Incus already opened.
	extra := vip6.Next()
	foreign := extra.Next()
	f.store.lbs[extra] = f.store.lbs[vip6]
	other := f.store.lbs[vip6]
	other.uid = "another-service"
	f.store.lbs[foreign] = other
	s := f.get()
	foreignEntry := s.Status.LoadBalancer.Ingress[1]
	foreignEntry.IP = foreign.String()
	s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, foreignEntry)
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.r.Store = ownershipReadFailure{f.store, vipA}
	f.store.deleteFailure = vip6
	if err := f.step(); !errors.Is(err, errRetirement) {
		t.Fatalf("expected pending IPv6 retirement, got %v", err)
	}
	if lb, ok := f.store.lbs[vip6]; !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
		t.Fatal("removed IPv6 listener still active after delete timeout")
	}
	if _, ok := f.store.lbs[extra]; ok {
		t.Fatal("inventory-only IPv6 candidate survived independent retirement")
	}
	if lb := f.store.lbs[foreign]; lb.uid != other.uid || len(lb.rules.Ports) == 0 || !hasIngress(f.get(), foreign) {
		t.Fatal("retirement changed a third-party IPv6 listener or ingress")
	}
	f.store.deleteFailure = netip.Addr{}
	for range 2 {
		if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected primary ownership error, got %v", err)
		}
		s := f.get()
		if _, ok := f.store.lbs[vip6]; ok || hasIngress(s, vip6) || confirmedPublication(s, vip6) {
			t.Fatal("removed IPv6 reservation or publication survived retirement")
		}
		if s.Annotations[lbapi.BindingAnnotation] != checkpoint || !slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) ||
			!hasIngress(s, vipA) || !confirmedPublication(s, vipA) {
			t.Fatal("lost checkpoint or IPv4 publication during recovery")
		}
	}
	if rules := f.store.lbs[vipA].rules; policy != "unrestricted" && len(rules.Ports)+len(rules.Backends) != 0 {
		t.Fatal("restricted IPv4 reservation is still forwarding")
	}
	f.r.Store = f.store
	f.restart()
	f.steps(4)
	f.status(true, vipA, foreign)
	b, err := f.r.loadBinding(f.get())
	if err != nil || b == nil || b.Families[corev1.IPv4Protocol] == nil || b.Families[corev1.IPv6Protocol] != nil {
		t.Fatalf("unexpected recovered binding: %+v, %v", b, err)
	}
}

func TestRemovedFamilyClosesStatusHintsDuringInventoryFailure(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6Annotation] = vip6.String()
	})
	f.steps(4)
	extra := vip6.Next()
	f.store.lbs[extra] = f.store.lbs[vip6]
	s := f.get()
	// A shared status writer replaces the published address with an
	// unrecorded reservation. Only the publication condition still names vip6.
	for i := range s.Status.LoadBalancer.Ingress {
		if ingressAddr(s.Status.LoadBalancer.Ingress[i]) == vip6 {
			s.Status.LoadBalancer.Ingress[i] = corev1.LoadBalancerIngress{IP: extra.String()}
		}
	}
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = s.Spec.IPFamilies[:1]
		s.Annotations[lbapi.VIP4Annotation] = vipA.String()
		delete(s.Annotations, lbapi.VIP6Annotation)
	})
	f.r.Store = inventoryReadFailure{f.store}
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected inventory failure, got %v", err)
	}
	for _, addr := range []netip.Addr{vip6, extra} {
		if lb, ok := f.store.lbs[addr]; !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
			t.Fatalf("expected a closed allocation at %s", addr)
		}
	}
	f.r.Store = f.store
	f.steps(4)
	for _, addr := range []netip.Addr{vip6, extra} {
		if _, ok := f.store.lbs[addr]; ok {
			t.Fatalf("allocation %s survived inventory recovery", addr)
		}
	}
	if !hasIngress(f.get(), extra) || confirmedPublication(f.get(), vip6) {
		t.Fatal("unexpected removed-family publication or shared ingress")
	}
}

func TestInventoryFailureClosesRemovedFamilyWithOnlySharedIngress(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	// The restored binding and publication condition only describe IPv4.
	// The shared ingress still points to an active IPv6 reservation.
	f.store.lbs[vip6] = f.store.lbs[vipA]
	foreign := vip6.Next()
	other := f.store.lbs[vipA]
	other.uid = "another-service"
	f.store.lbs[foreign] = other
	s := f.get()
	for _, addr := range []netip.Addr{vip6, foreign} {
		s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: addr.String()})
	}
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *corev1.Service) {
		s.Annotations[lbapi.VIP4Annotation] = vipB.String()
		s.Spec.Ports[0].NodePort = 31123
	})
	f.r.Store = inventoryReadFailure{f.store}
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected inventory failure, got %v", err)
	}
	if lb, ok := f.store.lbs[vip6]; !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
		t.Fatal("IPv6 reservation from shared ingress is still forwarding")
	}
	s = f.get()
	backends := f.store.lbs[vipA].rules.Backends
	if !confirmedPublication(s, vipA) || !hasIngress(s, vipA) || len(backends) != 1 || backends[0].TargetPort != "31123" || f.store.created[vipB] != 0 {
		t.Fatal("IPv4 current listener was not maintained while replacement was deferred")
	}
	if lb := f.store.lbs[foreign]; lb.uid != other.uid || len(lb.rules.Ports) == 0 || !hasIngress(s, foreign) {
		t.Fatal("changed foreign IPv6 listener or ingress")
	}
	f.r.Store = f.store
	f.steps(6)
	if !confirmedPublication(f.get(), vipB) {
		t.Fatal("IPv4 replacement stalled after inventory recovery")
	}
	if _, ok := f.store.lbs[vip6]; ok {
		t.Fatal("IPv6 reservation survived inventory recovery")
	}
}
