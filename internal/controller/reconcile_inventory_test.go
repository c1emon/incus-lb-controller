package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestInventoryFailureMaintainsPublishedListeners(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6Annotation] = vip6.String()
	})
	ep := desiredTestSlice(discoveryv1.AddressTypeIPv6, "http", "worker")
	ep.Name = "web-v6"
	if err := f.k.Create(f.ctx, &ep); err != nil {
		t.Fatal(err)
	}
	f.steps(4)
	f.store.lbs[vipC] = f.store.lbs[vipA]
	f.store.deleteFailure = vipC
	if f.step() == nil {
		t.Fatal("expected pending IPv4 cleanup")
	}
	checkpoint := f.get().Annotations[lbapi.BindingAnnotation]
	if len(f.store.lbs[vip6].rules.Ports) == 0 {
		t.Fatal("missing initial IPv6 listener")
	}
	if err := f.k.Delete(f.ctx, &ep); err != nil {
		t.Fatal(err)
	}
	f.r.Store = inventoryReadFailure{f.store}
	checkPending := func() {
		t.Helper()
		if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected inventory failure, got %v", err)
		}
		if s := f.get(); s.Annotations[lbapi.BindingAnnotation] != checkpoint || !slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) {
			t.Fatal("lost recovery checkpoint")
		}
	}
	checkPending()
	if rules := f.store.lbs[vip6].rules; len(rules.Ports)+len(rules.Backends) != 0 {
		t.Fatal("last IPv6 endpoint disappeared but forwarding continued")
	}
	f.edit(func(s *corev1.Service) {
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
	})
	checkPending()
	if len(f.store.lbs[vip6].rules.Ports) == 0 {
		t.Fatal("existing listener did not resume after policy change")
	}
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = s.Spec.IPFamilies[:1]
		s.Annotations[lbapi.VIP4Annotation] = vipA.String()
		delete(s.Annotations, lbapi.VIP6Annotation)
	})
	delete(f.store.lbs, vipA)
	// An unavailable point read leaves the last publication intact.
	f.r.Store = inventoryAndPointFailure{inventoryReadFailure{f.store}, vipA}
	f.store.subnetErr = context.DeadlineExceeded
	checkPending()
	f.status(true, vipA, vip6)
	f.r.Store = inventoryReadFailure{f.store}
	f.store.subnetErr = nil
	checkPending()
	f.status(false, vip6)
	if confirmedPublication(f.get(), vipA) || !confirmedPublication(f.get(), vip6) {
		t.Fatal("inventory failure preserved a missing VIP or withdrew an owned VIP")
	}
	if lb, ok := f.store.lbs[vip6]; !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
		t.Fatal("removed family's address must stay reserved and closed")
	}
	if _, ok := f.store.lbs[vipA]; ok {
		t.Fatal("recreated missing IPv4 listener before inventory recovered")
	}
	f.r.Store = f.store
	f.store.deleteFailure = netip.Addr{}
	f.steps(4)
	f.status(true, vipA)
	if len(f.store.lbs) != 1 {
		t.Fatal("did not finish deferred cleanup")
	}
}

type inventoryAndPointFailure struct {
	inventoryReadFailure
	address netip.Addr
}

func (s inventoryAndPointFailure) OwnsReservation(ctx context.Context, res incus.Reservation) (bool, error) {
	if res.VIP == s.address {
		return false, context.DeadlineExceeded
	}
	return s.testLBStore.OwnsReservation(ctx, res)
}

func TestStaleBindingWithdrawsReassignedPublicationWithoutDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name           string
		inventoryFails bool
		statusConflict bool
		oldLookupFails bool
	}{
		{name: "inventory available"},
		{name: "inventory unavailable", inventoryFails: true},
		{name: "retry after status conflict", inventoryFails: true, statusConflict: true},
		{name: "old slot initially unreadable", oldLookupFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(4)
			stale := f.get().Annotations[lbapi.BindingAnnotation]
			f.request(vipB)
			f.steps(2)
			f.status(true, vipB)
			f.edit(func(s *corev1.Service) { s.Annotations[lbapi.BindingAnnotation] = stale })
			foreign := f.store.lbs[vipB]
			foreign.uid = "new-owner"
			f.store.lbs[vipB] = foreign
			f.store.subnetErr = context.DeadlineExceeded
			if tc.oldLookupFails {
				f.r.Store = ownershipReadFailure{f.store, vipA}
				for range 2 {
					if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("expected old slot lookup failure, got %v", err)
					}
					f.status(false)
					s := f.get()
					if !confirmedPublication(s, vipB) || s.Annotations[lbapi.BindingAnnotation] != stale {
						t.Fatal("lost the switch evidence before the old slot could be recovered")
					}
					f.restart()
					f.store.subnetErr = context.DeadlineExceeded
					f.r.Store = ownershipReadFailure{f.store, vipA}
				}
				f.r.Store = f.store
			}
			if tc.inventoryFails {
				f.r.Store = inventoryReadFailure{f.store}
			}
			if tc.statusConflict {
				f.r.Client = cleanupStatusConflict{f.k}
				if err := f.step(); !apierrors.IsConflict(err) {
					t.Fatalf("expected status conflict, got %v", err)
				}
				f.status(true, vipB)
				f.r.Client = f.k
				f.restart()
				f.store.subnetErr = context.DeadlineExceeded
				f.r.Store = inventoryReadFailure{f.store}
			}
			err := f.step()
			if tc.inventoryFails && !errors.Is(err, context.DeadlineExceeded) || !tc.inventoryFails && err != nil {
				t.Fatalf("unexpected recovery error: %v", err)
			}
			f.status(false)
			b, err := f.r.loadBinding(f.get())
			if err != nil || b == nil || b.Families[corev1.IPv4Protocol].Current != vipB || b.Families[corev1.IPv4Protocol].Retiring != vipA {
				t.Fatalf("lost switch checkpoint: %+v, %v", b, err)
			}
			if confirmedPublication(f.get(), vipB) || f.store.lbs[vipB].uid != foreign.uid || len(f.store.lbs[vipB].rules.Ports) == 0 {
				t.Fatal("retained a lost publication or modified its new owner's LB")
			}
		})
	}
}

func TestInventoryFailureWithdrawsReassignedPublication(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		f := newReconcileFixture(t)
		f.steps(4)
		f.request(vipB)
		f.steps(2) // B is published, but the binding still has Current A.
		f.edit(func(s *corev1.Service) {
			b, err := f.r.loadBinding(s)
			if err != nil {
				t.Fatal(err)
			}
			b.InventoryPending = true
			raw, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			s.Annotations[lbapi.BindingAnnotation] = string(raw)
			if shutdown {
				s.Spec.LoadBalancerSourceRanges = []string{"10.0.0.0/8"}
			}
		})
		s := f.get()
		foreignIngress := corev1.LoadBalancerIngress{IP: vipC.String(), Hostname: "external.example"}
		s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, foreignIngress)
		foreignCondition := metav1.Condition{Type: "example.com/Ready", Status: metav1.ConditionTrue, Reason: "Ready", Message: "external"}
		meta.SetStatusCondition(&s.Status.Conditions, foreignCondition)
		if err := f.k.Status().Update(f.ctx, s); err != nil {
			t.Fatal(err)
		}
		foreign := f.store.lbs[vipB]
		foreign.uid = "new-owner"
		f.store.lbs[vipB] = foreign
		for range 2 {
			f.r.Store = inventoryReadFailure{f.store}
			if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected inventory error, got %v", err)
			}
			s = f.get()
			if got := s.Status.LoadBalancer.Ingress; len(got) != 1 || got[0].IP != vipC.String() || got[0].Hostname != foreignIngress.Hostname {
				t.Fatalf("did not withdraw only the reassigned VIP: %+v", got)
			}
			c := meta.FindStatusCondition(s.Status.Conditions, lbapi.ConditionIPRequestSatisfied)
			if confirmedPublication(s, vipB) || c == nil || c.Status != metav1.ConditionFalse || meta.FindStatusCondition(s.Status.Conditions, foreignCondition.Type) == nil {
				t.Fatalf("unexpected conditions: %+v", s.Status.Conditions)
			}
			b, err := f.r.loadBinding(s)
			if err != nil || b == nil || b.Families[corev1.IPv4Protocol].Current != vipB || b.Families[corev1.IPv4Protocol].Retiring != vipA || !b.InventoryPending {
				t.Fatalf("lost committed switch: %+v, %v", b, err)
			}
			if len(f.store.lbs[vipA].rules.Ports) > 0 || f.store.lbs[vipB].uid != foreign.uid || len(f.store.lbs[vipB].rules.Ports) == 0 {
				t.Fatal("reopened the old listener or modified the new owner's LB")
			}
			f.restart()
		}
	}
}

func TestInventoryFailureDuringVIPSwitch(t *testing.T) {
	for _, tc := range []struct {
		name               string
		steps              int
		published, standby netip.Addr
	}{
		{"unpublished candidate", 1, vipA, vipB},
		{"published candidate", 2, vipB, vipA},
		{"retiring old VIP", 3, vipB, vipA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(4)
			f.request(vipB)
			f.steps(tc.steps)
			// Restore a pending inventory checkpoint during the switch.
			f.edit(func(s *corev1.Service) {
				b, err := f.r.loadBinding(s)
				if err != nil {
					t.Fatal(err)
				}
				b.InventoryPending = true
				raw, err := json.Marshal(b)
				if err != nil {
					t.Fatal(err)
				}
				s.Annotations[lbapi.BindingAnnotation] = string(raw)
				s.Spec.Ports[0].NodePort = 31123
			})
			checkpoint := f.get().Annotations[lbapi.BindingAnnotation]
			f.store.lbs[tc.standby] = f.store.lbs[tc.published]
			f.r.Store = inventoryReadFailure{f.store}
			if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected inventory failure, got %v", err)
			}
			if got := f.store.lbs[tc.published].rules.Backends; len(got) != 1 || got[0].TargetPort != "31123" {
				t.Fatalf("published VIP did not update: %v", got)
			}
			if lb, ok := f.store.lbs[tc.standby]; !ok || len(lb.rules.Ports)+len(lb.rules.Backends) != 0 {
				t.Fatal("other slot did not remain reserved and closed")
			}
			if s := f.get(); s.Annotations[lbapi.BindingAnnotation] != checkpoint || !confirmedPublication(s, tc.published) {
				t.Fatal("switch checkpoint changed during inventory failure")
			}
		})
	}
}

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
				t.Fatalf("rotation conflict: %s owned=%v ports=%d backends=%d", ip, obj.uid != "", len(obj.rules.Ports), len(obj.rules.Backends))
			}
		}
	}
	f.r.Client = f.k
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = nil })
	f.steps(4)
	f.status(true, vipB)
}

func TestRestoreWithUnpublishedCandidate(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	old := f.get().Annotations[lbapi.BindingAnnotation]
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6Annotation] = vip6.String()
	})
	f.steps(4)
	unpublished := netip.MustParseAddr("2001:db8::41")
	f.edit(func(s *corev1.Service) { s.Annotations[lbapi.VIP6Annotation] = unpublished.String() })
	f.steps(1)
	f.beforePublication(unpublished, func() {
		f.edit(func(s *corev1.Service) {
			s.Annotations[lbapi.BindingAnnotation] = old
			s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
		})
	})
	if !apierrors.IsConflict(f.step()) {
		t.Fatal("expected conflict publishing replacement")
	}
	f.restart()
	f.steps(3)
	if obj := f.store.lbs[unpublished]; obj.uid == "" || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
		t.Fatal("restored binding missed live unpublished candidate")
	}
	f.store.deleteFailure = unpublished
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	if f.step() == nil || !slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) {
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
	binding := f.get().Annotations[lbapi.BindingAnnotation]
	f.request(vipB)
	f.steps(1)
	f.beforePublication(vipB, func() {
		f.edit(func(s *corev1.Service) {
			s.Annotations[lbapi.BindingAnnotation] = binding
			s.Annotations[lbapi.VIP4Annotation] = vipA.String()
			delete(s.Annotations, lbapi.VIP6Annotation)
			s.Spec.Ports[0].NodePort = 31222
		})
	})
	if !apierrors.IsConflict(f.step()) {
		t.Fatal("expected conflict publishing the newly created candidate")
	}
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

type observationReadFailure struct{ *testLBStore }

func (observationReadFailure) ObservedReservations(context.Context, incus.ServiceOwner) ([]netip.Addr, error) {
	return nil, context.DeadlineExceeded
}

func fixtureWithUnrecordedCandidate(t *testing.T) (*reconcileFixture, string) {
	t.Helper()
	f := newReconcileFixture(t)
	f.steps(4)
	checkpoint := f.get().Annotations[lbapi.BindingAnnotation]
	f.request(vipB)
	f.steps(1)
	f.beforePublication(vipB, func() {
		f.edit(func(s *corev1.Service) {
			s.Annotations[lbapi.BindingAnnotation] = checkpoint
			s.Annotations[lbapi.VIP4Annotation] = vipC.String()
			s.Spec.Ports[0].NodePort = 31123
		})
	})
	if err := f.step(); !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict publishing B, got %v", err)
	}
	return f, checkpoint
}

func TestFailedObservationRequiresFreshInventoryBeforeNextSwitch(t *testing.T) {
	f, checkpoint := fixtureWithUnrecordedCandidate(t)
	f.restart()
	f.r.Store = inventoryReadFailure{f.store}
	for range 2 {
		if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected inventory failure, got %v", err)
		}
		if f.store.created[vipC] != 0 || f.get().Annotations[lbapi.BindingAnnotation] != checkpoint {
			t.Fatal("started replacement before verifying previous candidate cleanup")
		}
	}
	backends := f.store.lbs[vipA].rules.Backends
	if !confirmedPublication(f.get(), vipA) || len(backends) != 1 || backends[0].TargetPort != "31123" {
		t.Fatal("did not maintain the current listener while inventory was unavailable")
	}
	// Observation is still unavailable, but the authoritative list is working.
	f.r.Store = observationReadFailure{f.store}
	f.store.deleteFailure = vipB
	if err := f.step(); !errors.Is(err, errRetirement) || f.store.created[vipC] != 0 || len(f.store.lbs[vipB].rules.Ports) != 0 {
		t.Fatalf("expected B to close and block C until deletion, got %v", err)
	}
	f.store.deleteFailure = netip.Addr{}
	f.steps(6)
	if _, exists := f.store.lbs[vipB]; exists || !confirmedPublication(f.get(), vipC) {
		t.Fatal("fresh inventory did not retire B and finish the switch to C")
	}
}

type previousObservation struct {
	*testLBStore
	freshReads int
	observed   netip.Addr
}

func (m *previousObservation) ObservedReservations(context.Context, incus.ServiceOwner) ([]netip.Addr, error) {
	if !m.observed.IsValid() {
		return nil, nil
	}
	return []netip.Addr{m.observed}, nil
}

func (m *previousObservation) Reservations(ctx context.Context, deploymentUID string) ([]incus.Reservation, error) {
	m.freshReads++
	return m.testLBStore.Reservations(ctx, deploymentUID)
}

func TestStaleObservationCannotSkipPreviousCandidateCleanup(t *testing.T) {
	f, _ := fixtureWithUnrecordedCandidate(t)
	// The successful snapshot predates the conflicted publication of B.
	store := &previousObservation{testLBStore: f.store, observed: vipA}
	f.r.Store = store
	f.store.deleteFailure = vipB
	if err := f.step(); !errors.Is(err, errRetirement) {
		t.Fatalf("expected cleanup of the unrecorded candidate, got %v", err)
	}
	if f.store.created[vipC] != 0 || len(f.store.lbs[vipB].rules.Ports) != 0 {
		t.Fatal("stale observation allowed overlapping switches")
	}
	f.store.deleteFailure = netip.Addr{}
	f.steps(6)
	if _, exists := f.store.lbs[vipB]; exists || !confirmedPublication(f.get(), vipC) {
		t.Fatal("did not retire B and publish C")
	}
	// When observation catches up, stable backend updates need only the dispute and pruning scans.
	store.observed = vipC
	reads := store.freshReads
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 31222 })
	f.steps(1)
	backends := f.store.lbs[vipC].rules.Backends
	if store.freshReads != reads+2 || len(backends) != 1 || backends[0].TargetPort != "31222" {
		t.Fatal("steady backend update required an authoritative list or failed to update C")
	}
}

func TestUnpublishedFamilyRequiresFreshInventory(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "candidate-only checkpoint"
		if missing {
			name = "missing IPv4 slot"
		}
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t)
			if missing {
				f.edit(func(s *corev1.Service) {
					s.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv6Protocol}
					delete(s.Annotations, lbapi.VIP4Annotation)
					s.Annotations[lbapi.VIP6Annotation] = vip6.String()
				})
				f.steps(4)
			} else {
				f.steps(1)
			}
			checkpoint := f.get().Annotations[lbapi.BindingAnnotation]
			request := func(s *corev1.Service, v4 netip.Addr) {
				s.Annotations[lbapi.VIP4Annotation] = v4.String()
				if missing {
					s.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}
					s.Annotations[lbapi.VIP6Annotation] = vip6.String()
				}
			}
			f.edit(func(s *corev1.Service) { request(s, vipB) })
			f.steps(1)
			f.beforePublication(vipB, func() {
				f.edit(func(s *corev1.Service) {
					s.Annotations[lbapi.BindingAnnotation] = checkpoint
					request(s, vipC)
					s.Spec.Ports[0].NodePort = 31123
				})
			})
			if err := f.step(); !apierrors.IsConflict(err) {
				t.Fatalf("expected conflict publishing B, got %v", err)
			}
			store := &previousObservation{testLBStore: f.store}
			if missing {
				store.observed = vip6
			}
			f.r.Store = store
			f.store.deleteFailure = vipB
			for range 3 {
				if err := f.step(); !errors.Is(err, errRetirement) {
					t.Fatalf("expected pending cleanup of B, got %v", err)
				}
			}
			if f.store.created[vipC] != 0 || len(f.store.lbs[vipB].rules.Ports) != 0 {
				t.Fatal("opened C or kept B forwarding during pending cleanup")
			}
			if missing {
				backends := f.store.lbs[vip6].rules.Backends
				if len(backends) != 1 || backends[0].TargetPort != "31123" {
					t.Fatal("IPv4 cleanup blocked the IPv6 backend update")
				}
			}
			f.store.deleteFailure = netip.Addr{}
			f.steps(6)
			if _, exists := f.store.lbs[vipB]; exists || !confirmedPublication(f.get(), vipC) {
				t.Fatal("did not retire B and publish C")
			}
		})
	}
}

func (inventoryReadFailure) OwnedVIPs(context.Context, string) ([]netip.Addr, error) {
	return nil, context.DeadlineExceeded
}

// Let the dispute scan finish, then fail the Service inventory.
func (m inventoryReadFailure) Reservations(ctx context.Context, dep string) ([]incus.Reservation, error) {
	m.inventoryReads++
	if m.inventoryReads == 1 {
		return m.testLBStore.Reservations(ctx, dep)
	}
	return nil, context.DeadlineExceeded
}

func (inventoryReadFailure) ObservedReservations(context.Context, incus.ServiceOwner) ([]netip.Addr, error) {
	return nil, context.DeadlineExceeded
}

// Fail discovery after the two mandatory safety scans have finished.
type discoveryFailure struct{ inventoryReadFailure }

func (m discoveryFailure) Reservations(ctx context.Context, dep string) ([]incus.Reservation, error) {
	m.inventoryReads++
	if m.inventoryReads <= 2 {
		return m.testLBStore.Reservations(ctx, dep)
	}
	return nil, context.DeadlineExceeded
}

func TestFinalInventoryWithoutVisibleBindingMismatch(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.r.Store = discoveryFailure{inventoryReadFailure{f.store}}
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
	if f.step() == nil || !slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) {
		t.Fatal("missing inventory did not hold cleanup")
	}
	f.r.Store = f.store
	if f.step() == nil || !slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) || len(f.store.lbs[outside].rules.Ports) == 0 {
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
	f.store.lbs[vipB] = foreignLB("other")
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
	f.restart()
	f.store.deleteFailure = vipC
	if f.step() == nil || len(f.store.lbs[vipC].rules.Ports) != 0 || len(f.store.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("expected retirement retry while recorded VIP resumes forwarding")
	}
	f.store.deleteFailure = netip.Addr{}
	f.steps(3)
	if len(f.store.lbs) != 1 {
		t.Fatal("unrecorded VIP survived release of restrictions")
	}
	f.r.Store = discoveryFailure{inventoryReadFailure{f.store}}
	f.steps(1) // Successful recovery clears the full-inventory requirement.
}
