package controller

import (
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRejectedServiceTypeExit(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) { delete(s.Annotations, lbapi.VIP4Annotation) })
	f.steps(1)
	s := f.get()
	if len(s.Finalizers) != 0 || meta.FindStatusCondition(s.Status.Conditions, lbapi.ConditionIPRequestSatisfied) == nil {
		t.Fatal("expected rejected Service with only a status condition")
	}
	otherType := "other.example/TestCondition"
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: otherType, Status: metav1.ConditionTrue, Reason: "Ready"})
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *corev1.Service) {
		s.Spec.Type = corev1.ServiceTypeClusterIP
		s.Spec.LoadBalancerClass = nil
	})
	f.steps(1)
	s = f.get()
	if meta.FindStatusCondition(s.Status.Conditions, lbapi.ConditionIPRequestSatisfied) != nil || !meta.IsStatusConditionTrue(s.Status.Conditions, otherType) {
		t.Fatal("unexpected Service conditions after exit")
	}
	f.steps(1)
	if f.get().ResourceVersion != s.ResourceVersion || len(f.store.lbs) != 0 {
		t.Fatal("subsequent reconcile touched an unmanaged Service")
	}
}

func TestRestrictedServiceRemovesDroppedFamily(t *testing.T) {
	t.Run("source ranges", func(t *testing.T) {
		verifyDisabledFamilyShrink(t, func(s *corev1.Service) {
			s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
		})
	})
	t.Run("missing NodePort", func(t *testing.T) {
		verifyDisabledFamilyShrink(t, func(s *corev1.Service) {
			s.Spec.Ports[0].NodePort = 0
		})
	})
}

func verifyDisabledFamilyShrink(t *testing.T, configure func(*corev1.Service)) {
	t.Helper()
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6Annotation] = vip6.String()
	})
	f.steps(4)
	f.status(true, vipA, vip6)
	f.edit(func(s *corev1.Service) {
		configure(s)
		s.Annotations[lbapi.VIP4Annotation] = vipA.String()
		delete(s.Annotations, lbapi.VIP6Annotation)
	})
	f.steps(1)
	f.status(false, vipA, vip6) // VIP annotation alone is an invalid shrink.
	for _, ip := range []netip.Addr{vipA, vip6} {
		lb, ok := f.store.lbs[ip]
		if !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
			t.Fatalf("expected disabled owned VIP %s", ip)
		}
	}
	f.edit(func(s *corev1.Service) { s.Spec.IPFamilies = s.Spec.IPFamilies[:1] })
	f.store.deleteFailure = vip6
	if err := f.step(); err == nil {
		t.Fatal("expected family cleanup retry")
	}
	f.restart()
	f.store.deleteFailure = netip.Addr{}
	f.steps(3)
	f.status(true, vipA)
	if _, ok := f.store.lbs[vip6]; ok {
		t.Fatal("removed IPv6 allocation survived cleanup")
	}
	if obj, ok := f.store.lbs[vipA]; !ok || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
		t.Fatal("remaining IPv4 allocation should stay owned and disabled")
	}
}
