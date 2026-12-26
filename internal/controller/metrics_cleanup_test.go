package controller

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestPendingCleanupAcrossRetirementAndOrphanRecovery(t *testing.T) {
	f := newReconcileFixture(t)
	m := new(controllerMetrics)
	f.r.metrics = m
	f.steps(4)
	f.request(vipB)
	f.steps(2)
	f.status(true, vipB)
	if m.count() != 1 {
		t.Fatal("published replacement did not mark old VIP pending")
	}
	f.store.deleteFailure = vipA
	f.steps(1) // checkpoint the published switch
	for range 2 {
		if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || m.count() != 1 {
			t.Fatalf("retirement retry: count=%d err=%v", m.count(), err)
		}
	}
	other := f.store.lbs[vipB]
	other.name, other.uid = "deleted", "gone"
	f.store.lbs[vipC] = other
	f.store.deleteFailure = vipC
	for range 2 {
		if err := f.view().collectReservations(f.ctx); !errors.Is(err, context.DeadlineExceeded) || m.count() != 2 || !m.cleanupEvidenceReady() {
			t.Fatalf("orphan retry: count=%d baseline=%t err=%v", m.count(), m.cleanupEvidenceReady(), err)
		}
	}
	// Reassignment settles the old claim even when the old owner is now
	// absent from the scoped inventory. An incomplete identity stays unknown.
	other.deploymentUID = ""
	f.store.lbs[vipC] = other
	if err := f.view().collectReservations(f.ctx); err == nil || m.count() != 2 {
		t.Fatalf("ambiguous ownership: count=%d err=%v", m.count(), err)
	}
	other.uid = "foreign"
	f.store.lbs[vipC] = other
	if err := f.view().collectReservations(f.ctx); err != nil || m.count() != 1 {
		t.Fatalf("after reassignment: count=%d err=%v", m.count(), err)
	}
	f.steps(2)
	if m.count() != 0 {
		t.Fatalf("completed cleanup: count=%d", m.count())
	}
}

func TestCleanupDeduplicatesClaimsWithoutReleasingSuccessor(t *testing.T) {
	m := new(controllerMetrics)
	old := incus.Reservation{VIP: vipA, Owner: incus.ServiceOwner{UID: "old"}}
	next := old
	next.Owner.UID = "new"
	m.setCleanup(old, bindingCleanup, true)
	m.setCleanup(old, orphanCleanup, true)
	m.setCleanup(next, orphanCleanup, true)
	if m.count() != 1 {
		t.Fatal("multiple claims double-counted one address")
	}
	m.released(old)
	if m.count() != 1 {
		t.Fatal("release of old owner removed successor")
	}
	m.released(next)
	if m.count() != 0 {
		t.Fatal("address survived last claim")
	}
}

func TestCleanupUnknownOwnerDelaysScanBaseline(t *testing.T) {
	f := newReconcileFixture(t)
	m := new(controllerMetrics)
	f.r.metrics = m
	f.store.lbs[vipC] = storedLB{deploymentUID: f.r.DeploymentUID, namespace: f.req.Namespace, name: "gone", uid: "old"}
	f.r.Reader = failedOwnerReader{f.k}
	if err := f.view().collectReservations(f.ctx); !errors.Is(err, context.DeadlineExceeded) || m.count() != 0 || m.cleanupEvidenceReady() {
		t.Fatalf("unknown ownership published a baseline: count=%d err=%v", m.count(), err)
	}
	f.r.Reader = f.k
	if err := f.view().collectReservations(f.ctx); err != nil || !m.cleanupEvidenceReady() || m.count() != 0 {
		t.Fatalf("completed scan: count=%d err=%v", m.count(), err)
	}
}

func TestCleanupCountsExitBeforeStatusWithdrawal(t *testing.T) {
	f := newReconcileFixture(t)
	f.r.metrics = new(controllerMetrics)
	f.steps(4)
	f.edit(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeClusterIP })
	f.r.Client = cleanupStatusConflict{f.k}
	if err := f.step(); err == nil || f.r.metrics.count() != 1 {
		t.Fatalf("exit before status withdrawal: count=%d err=%v", f.r.metrics.count(), err)
	}
	f.r.Client = f.k
	f.steps(1)
	if f.r.metrics.count() != 0 {
		t.Fatal("released VIP still pending")
	}
}

// DELETE succeeded but its verification GET timed out. A lost DELETE
// response would instead fence the address with ErrUncertain.
type ambiguousRetirementStore struct {
	*testLBStore
	reassign bool
}

func (s ambiguousRetirementStore) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if !n.Exists && old.VIP == vipA {
		if s.reassign {
			obj := s.lbs[vipA]
			obj.uid = "replacement"
			s.lbs[vipA] = obj
		} else {
			delete(s.lbs, vipA)
		}
		return context.DeadlineExceeded
	}
	return s.testLBStore.Commit(ctx, old, n, uid)
}

// Simulate an outage after Incus confirmed the previous owner's release.
// Even a GET by address now fails, including for an absent VIP.
type unavailableRetirement struct {
	*testLBStore
	vip netip.Addr
}

func (s unavailableRetirement) ReadVIP(ctx context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	if ip == s.vip {
		return incus.Snapshot{}, context.DeadlineExceeded
	}
	return s.testLBStore.ReadVIP(ctx, dep, ip)
}

func TestCleanupGaugeWhenLastInitialCandidateIsResolved(t *testing.T) {
	for _, order := range []string{"scan first", "Service first"} {
		t.Run(order, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(1) // A is checkpointed but has never existed in Incus.
			f.request(vipB)
			reg := prometheus.NewRegistry()
			if err := f.r.RegisterMetrics(reg); err != nil {
				t.Fatal(err)
			}
			if err := f.r.startMetrics(f.ctx, func(client.ObjectKey) {}); err != nil {
				t.Fatal(err)
			}
			assertGauge := func(series, pending int) {
				t.Helper()
				got, err := testutil.GatherAndCount(reg, "incus_lb_controller_pending_cleanup_vips")
				if err != nil {
					t.Fatal(err)
				}
				if backlog := f.r.metrics.count(); got != series || backlog != pending {
					t.Fatalf("cleanup series=%d pending=%d, want %d/%d", got, backlog, series, pending)
				}
			}
			scan := func() {
				t.Helper()
				if err := f.view().collectReservations(f.ctx); err != nil {
					t.Fatal(err)
				}
			}
			if order == "scan first" {
				scan()
				assertGauge(0, 0)
			}
			f.r.Store = unavailableRetirement{f.store, vipA}
			if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected unverified candidate A: %v", err)
			}
			assertGauge(0, 0)
			pending := 0
			if order == "scan first" {
				// A delayed create lands after the first scan.
				s := f.get()
				f.store.lbs[vipA] = storedLB{uid: string(s.UID), deploymentUID: f.r.DeploymentUID, namespace: s.Namespace, name: s.Name}
				pending = 1
			}
			scan() // Resolve A from inventory or a negative point read without a Service pass.
			assertGauge(1, pending)

			f.r.Store = f.store
			f.steps(1) // Replace the checkpoint for A with B.
			f.request(vipC)
			f.r.Store = unavailableRetirement{f.store, vipB}
			if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected unverified candidate B: %v", err)
			}
			assertGauge(1, 0)
		})
	}
}

func TestCleanupOfUnpublishedCandidate(t *testing.T) {
	for _, owned := range []bool{false, true} {
		f := newReconcileFixture(t)
		m := new(controllerMetrics)
		f.r.metrics = m
		f.steps(1) // The binding exists before the first Incus create.
		if owned {
			f.store.lbs[vipA] = storedLB{uid: string(f.get().UID), deploymentUID: f.r.DeploymentUID, namespace: f.req.Namespace, name: f.req.Name}
		}
		f.request(vipB)
		if err := f.r.startMetrics(f.ctx, func(client.ObjectKey) {}); err != nil {
			t.Fatal(err)
		}
		if err := f.view().collectReservations(f.ctx); err != nil {
			t.Fatal(err)
		}
		f.r.Store = unavailableRetirement{f.store, vipA}
		if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("candidate cleanup must still retry: %v", err)
		}
		want := 0
		if owned {
			want = 1
		}
		if got := m.count(); got != want {
			t.Fatalf("owned=%t: count=%d, want %d", owned, got, want)
		}
		if waiting := len(m.cleanupWaiting) != 0 || !m.cleanupEvidenceReady(); waiting == owned {
			t.Fatalf("owned=%t: waiting for initial cleanup observation=%t", owned, waiting)
		}
		if owned {
			f.r.Store = inventoryReadFailure{f.store}
			if err := f.step(); err == nil || m.count() != 1 {
				t.Fatalf("unknown inventory discarded confirmed cleanup: count=%d err=%v", m.count(), err)
			}
		}
		f.r.Store = f.store
		f.steps(4)
		if m.count() != 0 || len(m.cleanupWaiting) != 0 {
			t.Fatal("confirmed release did not settle the initial cleanup observation")
		}
	}
}

func TestCanceledOwnedCandidateRemainsPendingAcrossTimeout(t *testing.T) {
	f := newReconcileFixture(t)
	m := new(controllerMetrics)
	f.r.metrics = m
	f.steps(4)
	f.edit(func(s *corev1.Service) { s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal })
	f.request(vipB)
	f.steps(2)
	f.status(false, vipA)
	if _, owned := f.store.lbs[vipB]; !owned || m.count() != 0 {
		t.Fatal("a wanted candidate without backends should be reserved with no cleanup backlog")
	}
	f.request(vipA)
	f.r.Store = unavailableRetirement{f.store, vipB}
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || m.count() != 1 {
		t.Fatalf("canceling the previously confirmed candidate: count=%d err=%v", m.count(), err)
	}
	f.r.Store = f.store
	f.steps(2)
	if m.count() != 0 || len(m.targets) != 0 {
		t.Fatal("released candidate retained cleanup state")
	}
}

type candidateCreatedAfterInventory struct {
	unavailableRetirement
	reservation storedLB
}

func (s candidateCreatedAfterInventory) OwnedVIPs(ctx context.Context, uid string) ([]netip.Addr, error) {
	addresses, err := s.testLBStore.OwnedVIPs(ctx, uid)
	s.lbs[s.vip] = s.reservation
	return addresses, err
}

func TestCleanupUsesPointEvidenceAfterInventory(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(1)
	f.edit(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeClusterIP })
	s := f.get()
	s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: vipA.String()}}
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	m := new(controllerMetrics)
	f.r.metrics = m
	if err := f.r.startMetrics(f.ctx, func(client.ObjectKey) {}); err != nil {
		t.Fatal(err)
	}
	f.r.Store = candidateCreatedAfterInventory{
		unavailableRetirement{f.store, vipA},
		storedLB{uid: string(s.UID), deploymentUID: f.r.DeploymentUID, namespace: s.Namespace, name: s.Name},
	}
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || m.count() != 1 || len(m.cleanupWaiting) != 0 {
		t.Fatalf("late owned candidate before failed exit: pending=%d waiting=%d err=%v", m.count(), len(m.cleanupWaiting), err)
	}
}

func TestRecoveryConfirmsRetiringVIPReassignedBeforeCleanup(t *testing.T) {
	f := newReconcileFixture(t)
	m := new(controllerMetrics)
	f.r.metrics = m
	f.steps(4)
	f.request(vipB)
	f.steps(3)
	f.status(true, vipB)
	s := f.get()
	s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: vipA.String()})
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.store.lbs[vipA] = foreignLB("new-owner")
	f.r.Store = unavailableRetirement{f.store, vipA}
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || m.count() != 0 {
		t.Fatalf("recovery confirmed reassignment before retirement timed out: pending=%d err=%v", m.count(), err)
	}
}

func TestPendingCleanupClearedByDisableAfterAmbiguousDelete(t *testing.T) {
	for _, reassign := range []bool{false, true} {
		f := newReconcileFixture(t)
		f.r.metrics = new(controllerMetrics)
		f.steps(4)
		f.request(vipB)
		f.steps(3)
		previous := f.store.lbs[vipA]
		f.r.Store = ambiguousRetirementStore{f.store, reassign}
		if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || f.r.metrics.count() != 0 {
			t.Fatalf("after disable confirmed release (reassigned=%t): count=%d err=%v", reassign, f.r.metrics.count(), err)
		}
		f.r.Store = unavailableRetirement{f.store, vipA}
		if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || f.r.metrics.count() != 0 {
			t.Fatalf("stale retiring slot after release: count=%d err=%v", f.r.metrics.count(), err)
		}
		// If the previous owner actually reappears, a fresh inventory can
		// establish the same pending address again.
		f.store.lbs[vipA] = previous
		if err := f.view().collectReservations(f.ctx); err != nil || f.r.metrics.count() != 1 {
			t.Fatalf("after confirmed reappearance: count=%d err=%v", f.r.metrics.count(), err)
		}
		f.r.Store = f.store
		f.steps(3)
		if f.r.metrics.count() != 0 || len(f.r.metrics.targets) != 0 {
			t.Fatal("release survived binding rotation")
		}
	}
}

func TestCleanupBaselineWaitsForPublicationRecovery(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.BindingAnnotation)
		s.Finalizers = nil
	})
	f.r.metrics = new(controllerMetrics)
	if err := f.r.startMetrics(f.ctx, func(client.ObjectKey) {}); err != nil {
		t.Fatal(err)
	}
	f.r.Store = ownershipReadFailure{f.store, vipA}
	if err := f.step(); err == nil || len(f.r.metrics.cleanupWaiting) != 1 {
		t.Fatalf("unresolved publication lost its baseline gate: %v", err)
	}
	f.r.Store = f.store
	f.steps(4)
	if len(f.r.metrics.cleanupWaiting) != 0 {
		t.Fatal("restored Service is still waiting for its cleanup observation")
	}
}

func TestUnboundExitReportedUntilReleaseOrAdoption(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		f := newReconcileFixture(t)
		m := new(controllerMetrics)
		f.r.metrics = m
		f.steps(4)
		if err := f.view().collectReservations(f.ctx); err != nil {
			t.Fatal(err)
		}
		bindingBeforeExit := f.get().Annotations[lbapi.BindingAnnotation]
		f.edit(func(s *corev1.Service) {
			s.Spec.Type = corev1.ServiceTypeClusterIP
			if damaged {
				s.Annotations[lbapi.BindingAnnotation] = "{"
			} else {
				s.Finalizers = nil
				delete(s.Annotations, lbapi.BindingAnnotation)
			}
		})
		if err := f.step(); (err != nil) != damaged || m.count() != 1 {
			t.Fatalf("unbound exit (damage=%t): count=%d err=%v", damaged, m.count(), err)
		}
		if obj, ok := f.store.lbs[vipA]; !ok || len(obj.rules.Ports) != 0 {
			t.Fatal("expected retained disabled reservation")
		}
		f.store.deleteFailure = vipA
		if err := f.view().collectReservations(f.ctx); (!damaged) != errors.Is(err, context.DeadlineExceeded) || m.count() != 1 {
			t.Fatalf("background retry (damage=%t): count=%d err=%v", damaged, m.count(), err)
		}
		if damaged {
			f.edit(func(s *corev1.Service) {
				s.Spec.Type = corev1.ServiceTypeLoadBalancer
				s.Annotations[lbapi.BindingAnnotation] = bindingBeforeExit
			})
			f.steps(1)
		} else {
			f.store.deleteFailure = netip.Addr{}
			if err := f.view().collectReservations(f.ctx); err != nil {
				t.Fatal(err)
			}
		}
		if m.count() != 0 {
			t.Fatal("cleanup survived release or adoption")
		}
	}
}

func TestPartiallyCompletedExitRetainsConfirmedRelease(t *testing.T) {
	f := newReconcileFixture(t)
	m := new(controllerMetrics)
	f.r.metrics = m
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6Annotation] = vip6.String()
	})
	f.steps(4)
	f.edit(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeClusterIP })
	f.store.deleteFailure = vip6
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || m.count() != 1 {
		t.Fatalf("partial exit: count=%d err=%v", m.count(), err)
	}
	if _, ok := f.store.lbs[vipA]; ok {
		t.Fatal("expected IPv4 release")
	}
	f.r.Store = unavailableRetirement{f.store, vipA}
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || m.count() != 1 {
		t.Fatalf("exit retry with unavailable IPv4: count=%d err=%v", m.count(), err)
	}
}

func TestGoneServiceReleasesRemainingCleanupState(t *testing.T) {
	f := newReconcileFixture(t)
	m := new(controllerMetrics)
	f.r.metrics = m
	f.steps(4)
	f.request(vipB)
	f.steps(3)
	f.store.deleteFailure = vipA
	if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || m.count() != 1 {
		t.Fatalf("retirement: count=%d err=%v", m.count(), err)
	}
	f.edit(func(s *corev1.Service) { s.Finalizers = nil; delete(s.Annotations, lbapi.BindingAnnotation) })
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.steps(1)
	if m.count() != 1 {
		t.Fatal("disappearance discarded pending Incus work")
	}
	f.store.deleteFailure = netip.Addr{}
	if err := f.view().collectReservations(f.ctx); err != nil {
		t.Fatal(err)
	}
	if len(m.targets) != 0 {
		t.Fatal("orphan cleanup retained a checkpoint for a deleted Service")
	}
}
