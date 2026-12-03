package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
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
		if err := f.r.collectReservations(f.ctx); !errors.Is(err, context.DeadlineExceeded) || m.count() != 2 || !m.scanObserved() {
			t.Fatalf("orphan retry: count=%d baseline=%t err=%v", m.count(), m.scanObserved(), err)
		}
	}
	// Reassignment settles the old claim even when the old owner is now
	// absent from the scoped inventory. An incomplete identity stays unknown.
	other.deploymentUID = ""
	f.store.lbs[vipC] = other
	if err := f.r.collectReservations(f.ctx); err == nil || m.count() != 2 {
		t.Fatalf("ambiguous ownership: count=%d err=%v", m.count(), err)
	}
	other.uid = "foreign"
	f.store.lbs[vipC] = other
	if err := f.r.collectReservations(f.ctx); err != nil || m.count() != 1 {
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
	if err := f.r.collectReservations(f.ctx); !errors.Is(err, context.DeadlineExceeded) || m.count() != 0 || m.scanObserved() {
		t.Fatalf("unknown ownership published a baseline: count=%d err=%v", m.count(), err)
	}
	f.r.Reader = f.k
	if err := f.r.collectReservations(f.ctx); err != nil || !m.scanObserved() || m.count() != 0 {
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

type ambiguousRetirementStore struct {
	*testLBStore
	reassign bool
}

func (s ambiguousRetirementStore) DeleteReservation(ctx context.Context, res incus.Reservation) error {
	if res.VIP == vipA {
		if s.reassign {
			obj := s.lbs[vipA]
			obj.uid = "replacement"
			s.lbs[vipA] = obj
		} else {
			delete(s.lbs, vipA)
		}
		return context.DeadlineExceeded
	}
	return s.testLBStore.DeleteReservation(ctx, res)
}

func TestPendingCleanupClearedByDisableAfterAmbiguousDelete(t *testing.T) {
	for _, reassign := range []bool{false, true} {
		f := newReconcileFixture(t)
		f.r.metrics = new(controllerMetrics)
		f.steps(4)
		f.request(vipB)
		f.steps(3)
		f.r.Store = ambiguousRetirementStore{f.store, reassign}
		if err := f.step(); !errors.Is(err, context.DeadlineExceeded) || f.r.metrics.count() != 0 {
			t.Fatalf("after disable confirmed release (reassigned=%t): count=%d err=%v", reassign, f.r.metrics.count(), err)
		}
	}
}

func TestCleanupBaselineWaitsForPublicationRecovery(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, bindingKey)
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
