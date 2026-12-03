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
	f.r.Store = ownershipReadFailure{f.store, vipA}
	f.store.deleteFailure = vip6
	if err := f.step(); !errors.Is(err, errRetirement) {
		t.Fatalf("expected pending IPv6 retirement, got %v", err)
	}
	if lb, ok := f.store.lbs[vip6]; !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
		t.Fatal("removed IPv6 listener still active after delete timeout")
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
	f.status(true, vipA)
	b, err := f.r.loadBinding(f.get())
	if err != nil || b == nil || b.Families[corev1.IPv4Protocol] == nil || b.Families[corev1.IPv6Protocol] != nil {
		t.Fatalf("unexpected recovered binding: %+v, %v", b, err)
	}
}
