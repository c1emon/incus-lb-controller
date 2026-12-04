package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
)

// serviceStore captures the identity and legacy addresses authorized by this binding.
type serviceStore struct {
	raw        LBStore
	owner      incus.ServiceOwner
	legacyVIPs []netip.Addr
	metrics    *controllerMetrics
}

func (r *Reconciler) storeFor(s *corev1.Service, b *binding) serviceStore {
	store := serviceStore{raw: r.Store, owner: r.serviceOwner(s), metrics: r.metrics}
	if b != nil {
		store.legacyVIPs = b.LegacyVIPs
	}
	return store
}

func (s serviceStore) reservation(vip netip.Addr) incus.Reservation {
	return incus.Reservation{VIP: vip, Owner: s.owner, AllowUnmarked: slices.Contains(s.legacyVIPs, vip)}
}

func (s serviceStore) owns(ctx context.Context, vip netip.Addr) (bool, error) {
	res := s.reservation(vip)
	owned, err := s.raw.OwnsReservation(ctx, res)
	if err == nil {
		if owned {
			s.metrics.observedOwned(res)
		} else {
			s.metrics.released(res)
		}
	}
	return owned, err
}

func (s serviceStore) inventory(ctx context.Context) ([]netip.Addr, error) {
	if s.owner.DeploymentUID == "" || s.owner.Namespace == "" || s.owner.Name == "" || s.owner.UID == "" {
		return nil, errors.New("missing reservation scope")
	}
	reservations, err := s.raw.Reservations(ctx, s.owner.DeploymentUID)
	if err != nil {
		return nil, err
	}
	var owned []netip.Addr
	for _, res := range reservations {
		if res.Owner == s.owner {
			owned = append(owned, res.VIP)
		}
	}
	return owned, nil
}

// Finalizer release needs a fresh UID inventory. An unrecorded object with
// this UID but incomplete scope markers cannot prove cleanup.
func (s serviceStore) exitInventory(ctx context.Context) ([]netip.Addr, error) {
	addresses, err := s.raw.OwnedVIPs(ctx, s.owner.UID)
	if err != nil {
		return nil, err
	}
	var owned []netip.Addr
	for _, addr := range addresses {
		ok, err := s.owns(ctx, addr)
		if err != nil {
			return nil, fmt.Errorf("check reservation %s: %w", addr, err)
		}
		if ok {
			owned = append(owned, addr)
		}
	}
	return owned, nil
}

func (s serviceStore) observed(ctx context.Context) ([]netip.Addr, error) {
	return s.raw.ObservedReservations(ctx, s.owner)
}

func (s serviceStore) ensure(ctx context.Context, vip netip.Addr, rules incus.Rules) error {
	return s.raw.EnsureReservation(ctx, s.reservation(vip), rules)
}

func (s serviceStore) update(ctx context.Context, vip netip.Addr, rules incus.Rules) error {
	return s.raw.UpdateReservation(ctx, s.reservation(vip), rules)
}

func (s serviceStore) delete(ctx context.Context, vip netip.Addr) error {
	return s.raw.DeleteReservation(ctx, s.reservation(vip))
}

func (s serviceStore) disable(ctx context.Context, vip netip.Addr) error {
	return s.raw.DisableReservation(ctx, s.reservation(vip))
}
