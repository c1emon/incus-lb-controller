package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Simulate a synchronous request whose daemon work outlives the caller.
type delayedReservationStore struct {
	*testLBStore
	pending incus.Reservation
	listed  []incus.Reservation
}

func (m *delayedReservationStore) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if !old.Exists && n.Exists {
		m.pending = n.Reservation
		return context.DeadlineExceeded
	}
	return m.testLBStore.Commit(ctx, old, n, uid)
}
func (m *delayedReservationStore) commit() {
	o := m.pending.Owner
	m.lbs[m.pending.VIP] = storedLB{uid: o.UID, namespace: o.Namespace, name: o.Name, deploymentUID: o.DeploymentUID}
	m.listed = append(m.listed, m.pending)
}
func (m *delayedReservationStore) Reservations(context.Context, string) ([]incus.Reservation, error) {
	return m.listed, nil
}

func TestDelayedReservationRecoveredAfterRestart(t *testing.T) {
	for _, kind := range []string{"deleted", "recreated", "type exit", "other finalizer"} {
		t.Run(kind, func(t *testing.T) {
			f := newReconcileFixture(t)
			store := &delayedReservationStore{testLBStore: f.store}
			f.r.Store = store
			f.r.DeploymentUID = "deployment"
			f.steps(1)
			if err := f.step(); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("create: %v", err)
			}
			if kind == "other finalizer" {
				f.edit(func(s *corev1.Service) { s.Finalizers = append(s.Finalizers, "example.net/wait") })
			}
			if kind == "type exit" {
				f.edit(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeClusterIP; s.Spec.LoadBalancerClass = nil })
			} else if err := f.k.Delete(f.ctx, f.get()); err != nil {
				t.Fatal(err)
			}
			f.steps(1)
			if kind == "type exit" || kind == "other finalizer" {
				if slices.Contains(f.get().Finalizers, Finalizer) {
					t.Fatal("finalizer still held")
				}
			} else if err := f.k.Get(f.ctx, f.req.NamespacedName, new(corev1.Service)); !apierrors.IsNotFound(err) {
				t.Fatalf("expected completed deletion, got %v", err)
			}
			if kind == "recreated" {
				s := new(corev1.Service)
				s.Name = f.req.Name
				s.Namespace = f.req.Namespace
				s.UID = "replacement"
				if err := f.k.Create(f.ctx, s); err != nil {
					t.Fatal(err)
				}
			}
			store.commit()
			f.restart()
			var notified bool
			f.r.vipReleased = func(_ context.Context, exclude client.ObjectKey, addr netip.Addr) {
				notified = exclude == (client.ObjectKey{Namespace: f.req.Namespace}) && addr == vipA
			}
			if kind == "type exit" {
				s := f.get()
				s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: vipA.String()}}
				if err := f.k.Status().Update(f.ctx, s); err != nil {
					t.Fatal(err)
				}
				store.lbs[vipB] = storedLB{uid: store.pending.Owner.UID}
			}
			if err := f.view().collectReservations(f.ctx); err != nil {
				t.Fatal(err)
			}
			if kind == "type exit" {
				s := f.get()
				if slices.Contains(s.Finalizers, Finalizer) || !hasIngress(s, vipA) || store.lbs[vipB].uid != store.pending.Owner.UID {
					t.Fatal("collector changed the surviving Service or its unlisted VIP")
				}
			}
			if _, exists := store.lbs[vipA]; exists || !notified {
				t.Fatal("orphan reservation survived recovery")
			}
		})
	}
}

type failedOwnerReader struct{ client.Reader }

func (failedOwnerReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return context.DeadlineExceeded
}
func TestReservationScopeAndUncertainRead(t *testing.T) {
	f := newReconcileFixture(t)
	store := &delayedReservationStore{testLBStore: f.store}
	f.r.Store = store
	f.r.DeploymentUID = "deployment"
	owner := incus.ServiceOwner{DeploymentUID: "deployment", Namespace: "apps", Name: "deleted", UID: "old"}
	for i, modify := range []func(*incus.Reservation){
		func(r *incus.Reservation) { r.Owner.DeploymentUID = "another" },
		func(r *incus.Reservation) { r.Owner.Namespace = "other" },
		func(r *incus.Reservation) { r.Owner.Namespace = "" },
		func(r *incus.Reservation) { r.Owner.Name = "bad/name" },
		func(r *incus.Reservation) { r.Owner.UID = "" },
		func(r *incus.Reservation) { r.VIP = netip.MustParseAddr("198.51.100.1") },
		func(r *incus.Reservation) { r.Owner.DeploymentUID = "" },
	} {
		res := incus.Reservation{Owner: owner, VIP: netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)})}
		modify(&res)
		store.listed = append(store.listed, res)
		o := res.Owner
		store.lbs[res.VIP] = storedLB{uid: o.UID, deploymentUID: o.DeploymentUID, namespace: o.Namespace, name: o.Name}
	}
	c := f.view()
	// The UID-less entry still has Service fields and cannot be treated as an empty reservation.
	if err := c.collectReservations(f.ctx); err == nil || !strings.Contains(err.Error(), "incomplete reservation identity") || len(store.lbs) != len(store.listed) {
		t.Fatalf("out-of-scope cleanup: %v", err)
	}
	res := incus.Reservation{Owner: owner, VIP: vipA}
	store.listed = append(store.listed, res)
	store.lbs[vipA] = storedLB{uid: owner.UID, deploymentUID: owner.DeploymentUID, namespace: owner.Namespace, name: owner.Name}
	f.r.Reader = failedOwnerReader{f.k}
	if err := c.collectReservations(f.ctx); !errors.Is(err, context.DeadlineExceeded) || store.lbs[vipA].uid != owner.UID {
		t.Fatalf("uncertain owner read: %v", err)
	}
}

func TestOrphanDeleteFailureStopsForwarding(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	f.edit(func(s *corev1.Service) { s.Finalizers = nil; delete(s.Annotations, bindingKey) })
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.store.deleteFailure = vipA
	if err := f.view().collectReservations(f.ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing delete failure: %v", err)
	}
	obj, ok := f.store.lbs[vipA]
	if !ok || len(obj.rules.Backends)+len(obj.rules.Ports) != 0 {
		t.Fatal("ambiguous orphan delete left forwarding active")
	}
	f.store.deleteFailure = netip.Addr{}
	if err := f.view().collectReservations(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.store.lbs[vipA]; ok {
		t.Fatal("collector did not finish deletion")
	}
}

func TestCollectorPreservesReservationReassignedSinceList(t *testing.T) {
	f := newReconcileFixture(t)
	f.r.WatchNamespaces = nil
	f.steps(4)
	current := f.store.lbs[vipA]
	stale := current.owner()
	stale.Namespace, stale.UID = "former-team", "former-uid"
	f.r.Store = &delayedReservationStore{testLBStore: f.store, listed: []incus.Reservation{{Owner: stale, VIP: vipA}}}
	if err := f.view().collectReservations(f.ctx); err != nil {
		t.Fatal(err)
	}
	if remaining := f.store.lbs[vipA]; remaining.owner() != current.owner() || len(remaining.rules.Ports) == 0 {
		t.Fatal("stale inventory removed or disabled the current owner's listener")
	}
	f.status(true, vipA)
}
