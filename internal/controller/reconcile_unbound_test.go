package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
)

type unboundReservationStore struct {
	*testLBStore
	listed []incus.Reservation
}

func (m *unboundReservationStore) Reservations(context.Context, string, string) ([]incus.Reservation, error) {
	return m.listed, nil
}

func (m *unboundReservationStore) DisableReservation(ctx context.Context, res incus.Reservation) error {
	return m.Disable(ctx, res.Owner.UID, res.VIP)
}

func TestUnsafeServiceWithoutBinding(t *testing.T) {
	for _, damage := range []string{"missing annotation", "missing finalizer", "malformed", "old target", "both absent"} {
		t.Run(damage, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			s := f.get()
			owner := incus.ServiceOwner{DeploymentUID: f.r.DeploymentUID, Namespace: s.Namespace, Name: s.Name, UID: string(s.UID)}
			foreign := owner
			foreign.DeploymentUID = "other-deployment"
			outside := netip.MustParseAddr("198.51.100.1")
			store := &unboundReservationStore{f.store, []incus.Reservation{
				{Owner: foreign, VIP: vipB}, {Owner: owner, VIP: vipA}, {Owner: owner, VIP: vipC}, {Owner: owner, VIP: outside},
			}}
			for _, res := range store.listed {
				store.lbs[res.VIP] = store.lbs[vipA]
			}
			f.r.Store = store
			f.edit(func(s *corev1.Service) {
				if damage == "missing finalizer" {
					s.Spec.Ports[0].NodePort = 0
				} else {
					s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"}
				}
				switch damage {
				case "both absent", "missing annotation":
					delete(s.Annotations, bindingKey)
				case "malformed":
					s.Annotations[bindingKey] = "{"
				case "old target":
					f.r.Endpoint = "https://new-incus.example"
				}
				if damage == "both absent" || damage == "missing finalizer" {
					s.Finalizers = nil
				}
			})
			before := f.get()
			if err := f.step(); !errors.Is(err, errOwnership) {
				t.Fatalf("expected unresolved ownership: %v", err)
			}
			for _, addr := range []netip.Addr{vipA, vipC} {
				if obj, ok := store.lbs[addr]; !ok || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
					t.Fatalf("reservation %s was not preserved and closed", addr)
				}
			}
			if len(store.lbs[vipB].rules.Ports) == 0 || len(store.lbs[outside].rules.Ports) == 0 {
				t.Fatal("changed foreign or out-of-scope listener")
			}
			if damage == "missing finalizer" {
				f.assertEvent("InvalidPorts")
			} else {
				f.assertEvent("UnsupportedLoadBalancerSourceRanges")
			}
			after := f.get()
			condition := meta.FindStatusCondition(after.Status.Conditions, syncCondition)
			if condition == nil || condition.Reason != "OwnershipUnknown" || !slices.Equal(before.Finalizers, after.Finalizers) ||
				before.Annotations[bindingKey] != after.Annotations[bindingKey] || !hasIngress(after, vipA) {
				t.Fatal("lost ownership diagnosis or modified checkpoint or ingress")
			}
			if damage == "both absent" {
				store.lbs[vipA] = store.lbs[vipB]
				if err := f.r.collectReservations(f.ctx); err != nil {
					t.Fatal(err)
				}
				if obj, ok := store.lbs[vipA]; !ok || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
					t.Fatal("collector failed to preserve and close active Service reservation")
				}
			}
		})
	}
}
