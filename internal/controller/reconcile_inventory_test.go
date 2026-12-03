package controller

import (
	"context"
	"net/netip"
	"slices"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

func TestRotationConflictStopsListeners(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.request(vipB)
	f.steps(2)
	f.status(true, vipB)
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
	f.r.Client = recoveryWriteConflict{f.k}
	for range 2 {
		if err := f.step(); !apierrors.IsConflict(err) {
			t.Fatalf("expected rotation metadata conflict, got %v", err)
		}
		for _, ip := range []netip.Addr{vipA, vipB} {
			if obj := f.store.lbs[ip]; obj.uid == "" || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
				t.Fatalf("rotation conflict kept %s open", ip)
			}
		}
	}
	f.r.Client = f.k
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = nil })
	f.steps(4)
	f.status(true, vipB)
}

func appendIngress(t *testing.T, f *reconcileFixture, ip netip.Addr) {
	t.Helper()
	s := f.get()
	s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: ip.String()})
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
}

func TestForeignCandidateIngress(t *testing.T) {
	for _, action := range []string{"delete", "release", "withdraw request"} {
		t.Run(action, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			foreign := f.store.lbs[vipA]
			foreign.uid = "other"
			f.store.lbs[vipB] = foreign
			appendIngress(t, f, vipB)
			f.request(vipB)
			f.steps(1)
			f.restart()
			if err := f.step(); err == nil || !hasIngress(f.get(), vipA) || !hasIngress(f.get(), vipB) {
				t.Fatal("expected candidate conflict with both status entries retained")
			}
			f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
			f.steps(2)
			if len(f.store.lbs[vipA].rules.Ports) != 0 || len(f.store.lbs[vipB].rules.Ports) == 0 || !hasIngress(f.get(), vipB) {
				t.Fatal("restriction changed foreign ingress or left current open")
			}
			switch action {
			case "delete":
				f.edit(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
					s.Spec.LoadBalancerClass = nil
				})
				f.steps(1)
				s := f.get()
				if hasIngress(s, vipA) || !hasIngress(s, vipB) || slices.Contains(s.Finalizers, Finalizer) || len(f.store.lbs) != 1 {
					t.Fatal("class exit lost foreign ingress or left cleanup pending")
				}
			case "release":
				delete(f.store.lbs, vipB)
				f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = nil })
				f.steps(5)
				f.status(true, vipB)
			case "withdraw request":
				f.request(vipA)
				f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = nil })
				f.steps(4)
				if !hasIngress(f.get(), vipA) || !hasIngress(f.get(), vipB) || f.store.lbs[vipB].uid != "other" {
					t.Fatal("withdrawing candidate modified foreign ingress or object")
				}
			}
		})
	}
}

func TestReassignedRetiringIngressDoesNotBlockExit(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.request(vipB)
	f.steps(3)
	foreign := f.store.lbs[vipA]
	foreign.uid = "other"
	f.store.lbs[vipA] = foreign
	appendIngress(t, f, vipA)
	f.edit(func(s *corev1.Service) {
		s.Spec.Type = corev1.ServiceTypeClusterIP
		s.Spec.LoadBalancerClass = nil
	})
	f.steps(1)
	s := f.get()
	if slices.Contains(s.Finalizers, Finalizer) || !hasIngress(s, vipA) || hasIngress(s, vipB) || len(f.store.lbs) != 1 || f.store.lbs[vipA].uid != "other" {
		t.Fatal("reassigned retiring address blocked exit or changed foreign state")
	}
}

func TestRestoreWithUnpublishedCandidate(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	old := f.get().Annotations[bindingKey]
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIPsAnnotation] += "," + vip6.String()
	})
	f.steps(4)
	unpublished := netip.MustParseAddr("2001:db8::41")
	f.edit(func(s *corev1.Service) { s.Annotations[VIPsAnnotation] = vipA.String() + "," + unpublished.String() })
	f.steps(1)
	f.store.afterEnsure = func(ip netip.Addr) {
		if ip == unpublished {
			f.edit(func(s *corev1.Service) {
				s.Annotations[bindingKey] = old
				s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
			})
		}
	}
	if !apierrors.IsConflict(f.step()) {
		t.Fatal("expected conflict publishing replacement")
	}
	f.store.afterEnsure = nil
	f.restart()
	f.steps(3)
	if obj := f.store.lbs[unpublished]; obj.uid == "" || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
		t.Fatal("restored binding missed live unpublished candidate")
	}
	f.store.deleteFailure = unpublished
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	if f.step() == nil || !slices.Contains(f.get().Finalizers, Finalizer) {
		t.Fatal("lost finalizer while unpublished candidate deletion failed")
	}
	f.store.deleteFailure = netip.Addr{}
	f.steps(1)
	if len(f.store.lbs) != 0 {
		t.Fatal("orphan after deleting restored Service")
	}
}

func TestDriftDiscoversCandidateAfterBindingAndRequestRestore(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	binding := f.get().Annotations[bindingKey]
	f.request(vipB)
	f.steps(1)
	f.store.afterEnsure = func(addr netip.Addr) {
		if addr == vipB {
			f.edit(func(s *corev1.Service) {
				s.Annotations[bindingKey] = binding
				s.Annotations[VIPsAnnotation] = vipA.String()
				s.Spec.Ports[0].NodePort = 31222
			})
		}
	}
	if !apierrors.IsConflict(f.step()) {
		t.Fatal("expected conflict publishing the newly created candidate")
	}
	f.store.afterEnsure = nil
	f.restart()
	f.steps(4)
	f.status(true, vipA)
	if _, exists := f.store.lbs[vipB]; exists {
		t.Fatal("forgotten candidate still exists after ordinary reconciliation")
	}
	if rules := f.store.lbs[vipA].rules; len(rules.Backends) != 1 || rules.Backends[0].TargetPort != "31222" {
		t.Fatal("restored Service did not update its current listener")
	}
}

type inventoryReadFailure struct{ *testLBStore }

func (inventoryReadFailure) OwnedVIPs(context.Context, string) ([]netip.Addr, error) {
	return nil, context.DeadlineExceeded
}

func (inventoryReadFailure) Reservations(context.Context, string, string) ([]incus.Reservation, error) {
	return nil, context.DeadlineExceeded
}

func (inventoryReadFailure) ObservedReservations(context.Context, incus.ServiceOwner) ([]netip.Addr, error) {
	return nil, context.DeadlineExceeded
}

func TestFinalInventoryWithoutVisibleBindingMismatch(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.r.Store = inventoryReadFailure{f.store}
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 31222 })
	f.steps(1)
	if f.store.lbs[vipA].rules.Backends[0].TargetPort != "31222" {
		t.Fatal("normal backend maintenance depended on inventory")
	}
	for _, ip := range []netip.Addr{vipB, vipC, vip6} {
		f.store.lbs[ip] = f.store.lbs[vipA]
	}
	outside := netip.MustParseAddr("203.0.113.21")
	f.store.lbs[outside] = f.store.lbs[vipA]
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	if f.step() == nil || !slices.Contains(f.get().Finalizers, Finalizer) {
		t.Fatal("missing inventory did not hold cleanup")
	}
	f.r.Store = f.store
	if f.step() == nil || !slices.Contains(f.get().Finalizers, Finalizer) || len(f.store.lbs[outside].rules.Ports) == 0 {
		t.Fatal("scope mismatch did not hold cleanup or changed out-of-scope VIP")
	}
	for _, ip := range []netip.Addr{vipA, vipB, vipC, vip6} {
		if len(f.store.lbs[ip].rules.Ports) != 0 {
			t.Fatalf("owned listener %s remained active", ip)
		}
	}
	f.r.Allowed = append(f.r.Allowed, netip.PrefixFrom(outside, 32))
	f.steps(1)
	if len(f.store.lbs) != 0 {
		t.Fatal("final inventory failed to catch unrecorded VIPs")
	}
}

func TestLegacyOverlappingCandidate(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.request(vipB)
	f.steps(1) // Old binding predates the unrelated status entry.
	f.store.lbs[vipB] = storedLB{uid: "other"}
	appendIngress(t, f, vipB)
	f.steps(1)
	b, err := f.r.loadBinding(f.get())
	if err != nil || !b.Families[corev1.IPv4Protocol].PreexistingIngress {
		t.Fatal("external candidate status was not recorded")
	}
	f.restart()
	f.request(vipA)
	f.steps(3)
	if !hasIngress(f.get(), vipA) || !hasIngress(f.get(), vipB) || f.store.lbs[vipB].uid != "other" {
		t.Fatal("legacy checkpoint lost external status")
	}
}

func TestIncompleteInventoryResumesAfterRestrictionsLift(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.store.lbs[vipC] = f.store.lbs[vipA]
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
	f.steps(2)
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = nil })
	f.store.deleteFailure = vipC
	f.restart()
	if f.step() == nil || len(f.store.lbs[vipC].rules.Ports) != 0 || len(f.store.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("expected retirement retry while recorded VIP resumes forwarding")
	}
	f.store.deleteFailure = netip.Addr{}
	f.steps(3)
	if len(f.store.lbs) != 1 {
		t.Fatal("unrecorded VIP survived release of restrictions")
	}
	f.r.Store = inventoryReadFailure{f.store}
	f.steps(1) // Successful recovery clears the full-inventory requirement.
}
