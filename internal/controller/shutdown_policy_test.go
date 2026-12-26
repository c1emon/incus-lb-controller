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
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type failedListProbe struct {
	inventoryReadFailure
	calls map[netip.Addr]int
}

func (p failedListProbe) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if n.Exists && len(n.Rules.Ports) == 0 {
		p.calls[n.VIP]++
	}
	return p.testLBStore.Commit(ctx, old, n, uid)
}

func TestShutdownAfterBindingRollback(t *testing.T) {
	for _, request := range []string{vipB.String(), "conflict", "invalid," + vipB.String(), vipB.String() + ",invalid", "192.0.2.40,198.51.100.1,192.0.2.41,192.0.2.41,192.0.2.42,192.0.2.43"} {
		t.Run(request, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(4)
			old := f.get().Annotations[lbapi.BindingAnnotation]
			f.request(vipB)
			f.steps(1)
			f.beforePublication(vipB, func() {
				f.edit(func(s *corev1.Service) {
					s.Annotations[lbapi.BindingAnnotation] = old
					s.Annotations[lbapi.VIP4Annotation] = request
					if request == "conflict" {
						s.Annotations[lbapi.VIP4Annotation] = vipB.String()
						s.Annotations[lbapi.VIP4ClaimAnnotation] = "missing"
					}
					s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
				})
			})
			if !apierrors.IsConflict(f.step()) {
				t.Fatal("expected status conflict")
			}
			f.restart()
			p := failedListProbe{inventoryReadFailure{f.store}, map[netip.Addr]int{}}
			f.r.Store = p
			if !errors.Is(f.step(), context.DeadlineExceeded) {
				t.Fatal("missing inventory failure")
			}
			wantB := 0
			if request == vipB.String() || request == "conflict" {
				wantB = 1
			}
			if len(p.calls) != 1+wantB || p.calls[vipA] != 1 || p.calls[vipB] != wantB {
				t.Fatal(p.calls)
			}
			for _, a := range []netip.Addr{vipA, vipB}[:1+wantB] {
				lb, ok := f.store.lbs[a]
				if !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
					t.Fatal("not parked", a)
				}
			}
			s := f.get()
			if !slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) || hasIngress(s, vipB) || !meta.IsStatusConditionFalse(s.Status.Conditions, lbapi.ConditionReconciled) {
				t.Fatal("lost recovery state")
			}
			f.r.Store = f.store
			f.steps(3)
			if len(f.store.lbs) != 2 || hasIngress(f.get(), vipB) || len(f.store.lbs[vipB].rules.Ports)+len(f.store.lbs[vipB].rules.Backends) != 0 {
				t.Fatalf("unexpected release or publication count=%d ingress=%v ports=%d", len(f.store.lbs), hasIngress(f.get(), vipB), len(f.store.lbs[vipB].rules.Ports))
			}
		})
	}
}

func TestLegacySourceRestriction(t *testing.T) {
	f := newReconcileFixture(t)
	const key = corev1.AnnotationLoadBalancerSourceRangesKey
	f.edit(func(s *corev1.Service) { s.Annotations[key] = "bad" })
	f.steps(1)
	f.assertEvent("UnsupportedLoadBalancerSourceRanges")
	if len(f.store.lbs) > 0 || len(f.r.waitingVIPs(f.get())) != 0 {
		t.Fatal("restricted application was admitted")
	}
	f.edit(func(s *corev1.Service) { delete(s.Annotations, key) })
	f.steps(4)
	f.edit(func(s *corev1.Service) {
		s.Annotations[key] = "198.51.100.0/24"
		s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
	})
	f.steps(1)
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = nil; s.Spec.Ports[0].NodePort = 31222 })
	f.steps(1)
	if len(f.store.lbs[vipA].rules.Ports) > 0 {
		t.Fatal("legacy policy ignored")
	}
	f.edit(func(s *corev1.Service) { s.Annotations[key] = "" })
	f.steps(2)
	if f.store.lbs[vipA].rules.Backends[0].TargetPort != "31222" {
		t.Fatal("stale backend")
	}
}

func pendingShrink(t *testing.T) *reconcileFixture {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6Annotation] = vip6.String()
	})
	f.steps(4)
	f.edit(func(s *corev1.Service) { s.Spec.IPFamilies = s.Spec.IPFamilies[:1]; s.Spec.Ports[0].NodePort = 31234 })
	return f
}
func TestPendingShrink(t *testing.T) {
	for _, mode := range []string{"restore", "release", "restricted", "discovery"} {
		t.Run(mode, func(t *testing.T) {
			f := pendingShrink(t)
			s := f.get()
			other := vip6.Next()
			s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: other.String()})
			if err := f.k.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			if mode == "restricted" {
				f.edit(func(s *corev1.Service) { s.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey] = "restricted" })
			}
			if mode == "discovery" {
				f.store.subnetErr = context.DeadlineExceeded
				if !errors.Is(f.step(), context.DeadlineExceeded) || len(f.store.lbs[vip6].rules.Ports) > 0 {
					t.Fatal("discovery blocked shutdown")
				}
				f.store.subnetErr = nil
			}
			f.steps(2)
			f.restart()
			f.steps(1)
			s = f.get()
			if lb, ok := f.store.lbs[vip6]; !ok || len(lb.rules.Ports) > 0 || hasIngress(s, vip6) || !hasIngress(s, other) || !confirmedPublication(s, vip6) || !meta.IsStatusConditionFalse(s.Status.Conditions, lbapi.ConditionIPRequestSatisfied) {
				t.Fatal("incorrect parked state", s.Status)
			}
			if mode != "restricted" {
				if f.store.lbs[vipA].rules.Backends[0].TargetPort != "31234" || meta.FindStatusCondition(s.Status.Conditions, lbapi.ConditionReconciled).Reason != "InvalidVIPRequest" {
					t.Fatal("healthy family stalled")
				}
			} else if len(f.store.lbs[vipA].rules.Ports) > 0 {
				t.Fatal("restriction ignored")
			}
			if mode == "restore" {
				f.edit(func(s *corev1.Service) { s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol) })
				f.steps(3)
				if !hasIngress(f.get(), vip6) || len(f.store.lbs[vip6].rules.Ports) == 0 {
					t.Fatal("failed to restore")
				}
			} else {
				f.edit(func(s *corev1.Service) { delete(s.Annotations, lbapi.VIP6Annotation) })
				f.steps(3)
				if _, ok := f.store.lbs[vip6]; ok {
					t.Fatal("failed to release")
				}
			}
		})
	}
}

func TestUnboundShrinkOrdering(t *testing.T) {
	for _, first := range []bool{true, false} {
		f := pendingShrink(t)
		f.edit(func(s *corev1.Service) { delete(s.Annotations, lbapi.BindingAnnotation); s.Finalizers = nil })
		s := f.get()
		s.Status = corev1.ServiceStatus{}
		if err := f.k.Status().Update(f.ctx, s); err != nil {
			t.Fatal(err)
		}
		// Only the former IPv6 reservation has lost its checkpoint.
		delete(f.store.lbs, vipA)
		notified := false
		observeRelease := func(_ context.Context, _ client.ObjectKey, a netip.Addr) {
			if a == vip6 {
				notified = true
			}
		}
		f.r.vipReleased = observeRelease
		collect := func() {
			if err := f.view().collectReservations(f.ctx); err != nil {
				t.Fatal(err)
			}
		}
		if first {
			collect()
		} else {
			f.steps(1)
		}
		f.restart()
		f.r.vipReleased = observeRelease
		collect()
		f.steps(1)
		if lb, ok := f.store.lbs[vip6]; !ok || len(lb.rules.Ports) > 0 || notified {
			t.Fatal("lost parked reservation")
		}
		f.edit(func(s *corev1.Service) {
			s.Annotations[lbapi.VIP4Annotation] = vipA.String()
			delete(s.Annotations, lbapi.VIP6Annotation)
			s.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey] = "restricted"
		})
		collect()
		if slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) {
			f.steps(3)
		}
		if _, ok := f.store.lbs[vip6]; ok || !notified {
			t.Fatal("did not release confirmed removed family")
		}
	}
}

type onDisableStore struct {
	*testLBStore
	after func()
}

func (m *onDisableStore) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	err := m.testLBStore.Commit(ctx, old, n, uid)
	if n.Exists && len(n.Rules.Ports) == 0 && m.after != nil {
		m.after()
		m.after = nil
	}
	return err
}

func TestShrinkStatusConflictDoesNotBlockShutdown(t *testing.T) {
	f := pendingShrink(t)
	f.edit(func(s *corev1.Service) { s.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey] = "restricted" })
	f.r.Store = &onDisableStore{f.store, func() {
		f.edit(func(s *corev1.Service) { s.Annotations["other"] = "preserved" })
	}}
	if !apierrors.IsConflict(f.step()) {
		t.Fatal("expected withdrawal conflict")
	}
	for _, a := range []netip.Addr{vipA, vip6} {
		if lb, ok := f.store.lbs[a]; !ok || len(lb.rules.Ports) > 0 {
			t.Fatal("not closed", a)
		}
	}
	f.steps(2)
	if s := f.get(); hasIngress(s, vip6) || s.Annotations["other"] != "preserved" || !confirmedPublication(s, vip6) {
		t.Fatal("lost checkpoint or concurrent edit")
	}
}

func TestRemovedCandidateOnlyInMalformedRequest(t *testing.T) {
	f := pendingShrink(t)
	candidate := vip6.Next()
	f.store.lbs[candidate] = f.store.lbs[vip6]
	foreign := candidate.Next()
	obj := f.store.lbs[vip6]
	obj.uid = "another"
	f.store.lbs[foreign] = obj
	f.edit(func(s *corev1.Service) {
		s.Annotations[lbapi.VIP6Annotation] = candidate.String()
		s.Annotations[lbapi.VIP6ClaimAnnotation] = "missing"
	})
	f.r.Store = inventoryReadFailure{f.store}
	f.store.disableFailure = vip6
	if !errors.Is(f.step(), context.DeadlineExceeded) {
		t.Fatal("expected unresolved shutdown")
	}
	if lb, ok := f.store.lbs[candidate]; !ok || len(lb.rules.Ports) != 0 {
		t.Fatal("missed candidate")
	}
	if len(f.store.lbs[foreign].rules.Ports) == 0 || len(f.store.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("closed unrelated target")
	}
	f.store.disableFailure = netip.Addr{}
	f.r.Store = f.store
	f.steps(2)
	if lb, ok := f.store.lbs[vip6]; !ok || len(lb.rules.Ports) > 0 {
		t.Fatal("did not recover")
	}
}

func TestUnboundLegacyRestrictionAndHints(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	f.edit(func(s *corev1.Service) {
		s.Finalizers = nil
		delete(s.Annotations, lbapi.BindingAnnotation)
		s.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey] = "bad"
		s.Annotations[lbapi.VIP4Annotation] = vipB.String()
		s.Annotations[lbapi.VIP4ClaimAnnotation] = "missing"
	})
	f.store.lbs[vipB] = f.store.lbs[vipA]
	f.store.disableFailure = vipA
	f.r.Store = inventoryReadFailure{f.store}
	if !errors.Is(f.step(), context.DeadlineExceeded) {
		t.Fatal("expected retry")
	}
	if lb, ok := f.store.lbs[vipB]; !ok || len(lb.rules.Ports) != 0 {
		t.Fatal("missed unbound candidate")
	}
	f.r.Store = f.store
	f.store.disableFailure = netip.Addr{}
	if err := f.view().collectReservations(f.ctx); err != nil {
		t.Fatal(err)
	}
	if lb, ok := f.store.lbs[vipA]; !ok || len(lb.rules.Ports) > 0 {
		t.Fatal("collector ignored legacy restriction")
	}
}

func TestRestrictedShrinkDuringInventoryFailure(t *testing.T) {
	for _, unbound := range []bool{false, true} {
		f := pendingShrink(t)
		f.edit(func(s *corev1.Service) {
			s.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey] = "restricted"
			if unbound {
				delete(s.Annotations, lbapi.BindingAnnotation)
				s.Finalizers = nil
			}
		})
		f.r.Store = inventoryReadFailure{f.store}
		if !errors.Is(f.step(), context.DeadlineExceeded) {
			t.Fatal("expected pending inventory")
		}
		s := f.get()
		if hasIngress(s, vip6) || !confirmedPublication(s, vip6) || !hasIngress(s, vipA) {
			t.Errorf("unbound=%v: stale publication during shutdown", unbound)
		}
	}
}

func TestUnboundShrinkRecoversHealthyFamilyDuringInventoryFailure(t *testing.T) {
	f := pendingShrink(t)
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.BindingAnnotation)
		s.Finalizers = nil
	})
	f.r.Store = inventoryReadFailure{f.store}
	for range 4 {
		if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected inventory error, got %v", err)
		}
	}
	if rules := f.store.lbs[vipA].rules; len(rules.Backends) != 1 || rules.Backends[0].TargetPort != "31234" {
		t.Fatal("unavailable inventory blocked the confirmed IPv4 backend update")
	}
	if lb, ok := f.store.lbs[vip6]; !ok || len(lb.rules.Ports) > 0 || hasIngress(f.get(), vip6) {
		t.Fatal("removed family was not parked")
	}
}

func TestCollectorClosesRequestedButUncommittedCandidate(t *testing.T) {
	f, _ := fixtureWithUnrecordedCandidate(t)
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.BindingAnnotation)
		s.Finalizers = nil
		s.Annotations[lbapi.VIP4Annotation] = vipB.String()
		// Keep the committed endpoint valid through the pre-collection prune.
		s.Spec.Ports[0].NodePort = 31080
	})
	f.r.Store = ownershipReadFailure{f.store, vipA}
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected former publication recovery to stall, got %v", err)
	}
	if err := f.view().collectReservations(f.ctx); err != nil {
		t.Fatal(err)
	}
	if lb, ok := f.store.lbs[vipB]; !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
		t.Fatal("uncommitted candidate must remain reserved and closed")
	}
	if len(f.store.lbs[vipA].rules.Ports) == 0 || !confirmedPublication(f.get(), vipA) {
		t.Fatal("collector disturbed the committed address")
	}
	f.r.Store = f.store
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 31123 })
	f.steps(6)
	f.status(true, vipB)
	if f.store.lbs[vipB].rules.Backends[0].TargetPort != "31123" {
		t.Fatal("candidate resumed with stale rules")
	}
}

func TestParkUsesOneFreshInventoryAcrossFamilies(t *testing.T) {
	f, _ := fixtureWithUnrecordedCandidate(t)
	f.edit(func(s *corev1.Service) {
		s.Annotations[lbapi.VIP4Annotation], s.Annotations[lbapi.VIP6Annotation] = vipA.String(), vip6.String()
		s.Annotations[lbapi.VIP4ClaimAnnotation] = "missing"
	})
	f.store.lbs[vip6] = f.store.lbs[vipA]
	store := &previousObservation{testLBStore: f.store, observed: vipA}
	f.r.Store = store
	f.steps(1)
	for _, addr := range []netip.Addr{vip6, vipB} {
		if lb, ok := f.store.lbs[addr]; !ok || len(lb.rules.Ports) != 0 {
			t.Errorf("fresh inventory missed unpublished listener %s", addr)
		}
	}
	store.observed = vip6
	f.steps(1)
	if store.freshReads != 6 {
		t.Fatalf("expected two safety scans and one fresh inventory per pass, got %d for two passes", store.freshReads)
	}
}
