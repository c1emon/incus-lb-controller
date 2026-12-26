package controller

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
)

type oneUncertainReservation struct{ *unboundReservationStore }

func (m oneUncertainReservation) ReadVIP(ctx context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	if ip == vip6 {
		return incus.Snapshot{}, context.DeadlineExceeded
	}
	return m.unboundReservationStore.ReadVIP(ctx, dep, ip)
}

func (m oneUncertainReservation) OwnsReservation(ctx context.Context, res incus.Reservation) (bool, error) {
	if res.VIP == vip6 {
		return false, context.DeadlineExceeded
	}
	return m.unboundReservationStore.OwnsReservation(ctx, res)
}

func TestPartialIdentityRecoveryWithoutMetadata(t *testing.T) {
	for _, lost := range []bool{false, true} {
		f := staleSingleStackBinding(t)
		f.edit(func(s *corev1.Service) {
			s.Finalizers = nil
			delete(s.Annotations, lbapi.BindingAnnotation)
			s.Spec.Ports[0].NodePort = 31222
		})
		owner := f.r.serviceOwner(f.get())
		store := &unboundReservationStore{f.store, []incus.Reservation{{Owner: owner, VIP: vip6}, {Owner: owner, VIP: vipA}}}
		if lost {
			store.listed[1].Owner.DeploymentUID = "another-deployment"
			foreign := store.lbs[vipA]
			foreign.uid = "other-service"
			store.lbs[vipA] = foreign
		}
		f.r.Store = oneUncertainReservation{store}
		for range 6 {
			if err := f.step(); !errors.Is(err, errOwnership) {
				t.Fatalf("missing recovery failure: %v", err)
			}
		}
		s := f.get()
		if hasIngress(s, vipA) == lost || !hasIngress(s, vip6) || !confirmedPublication(s, vip6) || confirmedPublication(s, vipA) == lost {
			t.Fatalf("unexpected publications after partial recovery: %+v", s.Status)
		}
		if got := f.store.lbs[vip6].rules.Backends[0].TargetPort; got != "31080" {
			t.Fatal("unverified IPv6 changed", got)
		}
		if !lost {
			if got := f.store.lbs[vipA].rules.Backends[0].TargetPort; got != "31222" {
				t.Fatal("verified IPv4 stalled", got)
			}
			b, err := f.r.loadBinding(s)
			if err != nil || b == nil || !b.RequireReservationIdentity {
				t.Fatal("missing scoped checkpoint", err)
			}
			f.r.Store = store
			f.steps(5)
			f.status(true, vipA, vip6)
			if got := f.store.lbs[vip6].rules.Backends[0].TargetPort; got != "31222" {
				t.Fatal("IPv6 did not resume", got)
			}
		}
	}
}
