package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestRemovedFamilyWithAmbiguousIngressStopsForwarding(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIPsAnnotation] += "," + vip6.String()
	})
	f.steps(4)
	extra := vip6.Next()
	foreign := extra.Next()
	f.store.lbs[extra] = f.store.lbs[vip6]
	other := f.store.lbs[vip6]
	other.uid = "another-service"
	f.store.lbs[foreign] = other
	s := f.get()
	checkpoint := s.Annotations[bindingKey]
	for _, addr := range []netip.Addr{extra, foreign} {
		entry := corev1.LoadBalancerIngress{IP: addr.String()}
		s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, entry)
	}
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
		s.Annotations[VIPsAnnotation] = vipA.String()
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
	if s := f.get(); s.Annotations[bindingKey] != checkpoint || !confirmedPublication(s, vip6) {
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
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIPsAnnotation] += "," + vip6.String()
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
		s.Annotations[bindingKey] = string(raw)
		s.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
		s.Annotations[VIPsAnnotation] = vipA.String()
	})
	checkpoint := f.get().Annotations[bindingKey]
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
		if s.Annotations[bindingKey] != checkpoint || !slices.Contains(s.Finalizers, Finalizer) ||
			!hasIngress(s, vipA) || !confirmedPublication(s, vipA) {
			t.Fatal("lost checkpoint or IPv4 publication during recovery")
		}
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
