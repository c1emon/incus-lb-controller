package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type listedReservations struct {
	*testLBStore
	listed []incus.Reservation
}

func (m *listedReservations) Reservations(context.Context, string) ([]incus.Reservation, error) {
	return m.listed, nil
}

func TestDelayedReservationRecoveredAfterRestart(t *testing.T) {
	f := newReconcileFixture(t)
	f.r.WatchNamespaces = []string{f.req.Namespace, "team-b"}
	f.steps(1)
	m := &lostCreation{testLBStore: f.store}
	f.r.Store = m
	if err := f.step(); !errors.Is(err, incus.ErrUncertain) || !m.sent {
		t.Fatalf("expected unresolved POST, got %v", err)
	}
	owner := f.r.serviceOwner(f.get())
	if !m.pending.Exists || m.pending.Owner != owner || !incus.EqualRules(m.pending.Rules, incus.Rules{}) {
		t.Fatal("POST must reserve a closed VIP")
	}
	check := func() {
		t.Helper()
		s := f.get()
		b, err := f.r.loadBinding(s)
		if err != nil || b == nil || pendingMethod(b.PendingOperations, vipA) != "POST" || !slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) || hasIngress(s, vipA) {
			t.Fatal("lost POST checkpoint or advertised unverified VIP", err)
		}
	}
	check()
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if !f.view().unresolved(vipA) || f.store.Unresolved(vipA) {
		t.Fatal("expected durable evidence only")
	}
	waiter := secondNamespace(t, f, vipA)
	waiter.steps(1)
	for _, arrived := range []bool{false, true} {
		if arrived {
			// The daemon finally commits the exact request sent by the old leader.
			old, err := f.store.ReadVIP(f.ctx, owner.DeploymentUID, vipA)
			if err != nil || old.Exists {
				t.Fatalf("expected absent VIP before late POST: %v", err)
			}
			if err = f.store.Commit(f.ctx, old, m.pending, ""); err != nil {
				t.Fatal(err)
			}
			f.restart()
			waiter.r, waiter.store = f.r, f.store
		}
		if err := f.step(); !errors.Is(err, incus.ErrUncertain) {
			t.Fatalf("exit while POST unresolved: %v", err)
		}
		check()
		if err := waiter.step(); !errors.Is(err, incus.ErrUncertain) || hasIngress(waiter.get(), vipA) {
			t.Fatalf("unverified handoff: %v", err)
		}
		obj, exists := f.store.lbs[vipA]
		if exists != arrived || exists && (obj.owner() != owner || !incus.EqualRules(obj.rules, incus.Rules{})) {
			t.Fatal("unresolved VIP was modified")
		}
	}
}

// An orphan with no surviving dispute checkpoint is independently collectible.
func TestOrphanReservationRecoveredAfterRestart(t *testing.T) {
	for _, kind := range []string{"deleted", "recreated", "type exit", "other finalizer"} {
		t.Run(kind, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(1)
			owner := f.r.serviceOwner(f.get())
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
				if slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) {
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
			f.store.lbs[vipA] = storedLB{uid: owner.UID, name: owner.Name, namespace: owner.Namespace, deploymentUID: owner.DeploymentUID}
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
				f.store.lbs[vipB] = storedLB{uid: owner.UID}
			}
			err := f.view().collectReservations(f.ctx)
			if kind != "type exit" {
				if !errors.Is(err, errNoSubject) || notified || f.store.lbs[vipA].uid != owner.UID {
					t.Fatal("unprotected orphan collected", err)
				}
				return
			}
			s := f.get()
			if err != nil || !slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) || !hasIngress(s, vipA) || f.store.lbs[vipB].uid != owner.UID || notified {
				t.Fatal("failed to restore protected original subject", err)
			}
			if err := f.step(); !errors.Is(err, errOwnership) || f.store.lbs[vipA].uid != owner.UID {
				t.Fatal("incomplete sibling identity permitted cleanup", err)
			}
			f.store.lbs[vipB] = foreignLB("verified-other")
			f.steps(2)
			if _, exists := f.store.lbs[vipA]; exists || slices.Contains(f.get().Finalizers, lbapi.ServiceFinalizer) {
				t.Fatal("recovered subject did not complete cleanup")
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
	store := &listedReservations{testLBStore: f.store}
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
	f.edit(func(s *corev1.Service) { s.Finalizers = nil; delete(s.Annotations, lbapi.BindingAnnotation) })
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.store.deleteFailure = vipA
	if err := f.view().collectReservations(f.ctx); !errors.Is(err, errNoSubject) {
		t.Fatalf("missing orphan warning: %v", err)
	}
	obj, ok := f.store.lbs[vipA]
	if !ok || len(obj.rules.Backends)+len(obj.rules.Ports) != 0 {
		t.Fatal("ambiguous orphan delete left forwarding active")
	}
	f.store.deleteFailure = netip.Addr{}
	if err := f.view().collectReservations(f.ctx); !errors.Is(err, errNoSubject) {
		t.Fatal(err)
	}
	if _, ok := f.store.lbs[vipA]; !ok {
		t.Fatal("collector deleted an unprotected orphan")
	}
}

func TestCollectorPreservesReservationReassignedSinceList(t *testing.T) {
	f := newReconcileFixture(t)
	f.r.WatchNamespaces = nil
	f.steps(4)
	current := f.store.lbs[vipA]
	stale := current.owner()
	stale.Namespace, stale.UID = "former-team", "former-uid"
	f.r.Store = &listedReservations{testLBStore: f.store, listed: []incus.Reservation{{Owner: stale, VIP: vipA}}}
	if err := f.view().collectReservations(f.ctx); err != nil {
		t.Fatal(err)
	}
	if remaining := f.store.lbs[vipA]; remaining.owner() != current.owner() || len(remaining.rules.Ports) == 0 {
		t.Fatal("stale inventory removed or disabled the current owner's listener")
	}
	f.status(true, vipA)
}
