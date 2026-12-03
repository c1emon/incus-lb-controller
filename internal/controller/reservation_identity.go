package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/c1emon/incus-lb-controller/internal/incus"
)

// A recovered binding must keep using the deployment and Service identity that
// established it, including when a later pass discovers another VIP.
type reservationIdentityStore struct {
	LBStore
	owner      incus.ServiceOwner
	cleanup    bool
	legacyVIPs []netip.Addr
}

func (s reservationIdentityStore) reservation(uid string, vip netip.Addr) (incus.Reservation, error) {
	if uid == "" || uid != s.owner.UID {
		return incus.Reservation{}, errors.New("unexpected Service UID for recovered binding")
	}
	return incus.Reservation{VIP: vip, Owner: s.owner, AllowUnmarked: slices.Contains(s.legacyVIPs, vip)}, nil
}

func (s reservationIdentityStore) Owns(ctx context.Context, uid string, vip netip.Addr) (bool, error) {
	res, err := s.reservation(uid, vip)
	if err != nil {
		return false, err
	}
	return s.OwnsReservation(ctx, res)
}

func (s reservationIdentityStore) OwnedVIPs(ctx context.Context, uid string) ([]netip.Addr, error) {
	if uid == "" || uid != s.owner.UID {
		return nil, errors.New("unexpected Service UID for recovered binding")
	}
	if s.cleanup {
		// Finalizer release needs a complete inventory. An unrecorded object
		// with this UID but incomplete scope markers cannot prove cleanup.
		addresses, err := s.LBStore.OwnedVIPs(ctx, uid)
		if err != nil {
			return nil, err
		}
		var owned []netip.Addr
		for _, addr := range addresses {
			ok, err := s.Owns(ctx, uid, addr)
			if err != nil {
				return nil, fmt.Errorf("check reservation %s: %w", addr, err)
			}
			if ok {
				owned = append(owned, addr)
			}
		}
		return owned, nil
	}
	reservations, err := s.Reservations(ctx, s.owner.DeploymentUID, s.owner.Namespace)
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

func (s reservationIdentityStore) ObservedVIPs(ctx context.Context, uid string) ([]netip.Addr, error) {
	if uid == "" || uid != s.owner.UID {
		return nil, errors.New("unexpected Service UID for binding")
	}
	return s.ObservedReservations(ctx, s.owner)
}

func (s reservationIdentityStore) Ensure(ctx context.Context, owner incus.ServiceOwner, vip netip.Addr, rules incus.Rules) error {
	if owner != s.owner {
		return errors.New("unexpected Service owner for recovered binding")
	}
	res, err := s.reservation(owner.UID, vip)
	if err != nil {
		return err
	}
	return s.EnsureReservation(ctx, res, rules)
}

func (s reservationIdentityStore) UpdateOwned(ctx context.Context, uid string, vip netip.Addr, rules incus.Rules) error {
	res, err := s.reservation(uid, vip)
	if err != nil {
		return err
	}
	return s.UpdateReservation(ctx, res, rules)
}

func (s reservationIdentityStore) Delete(ctx context.Context, uid string, vip netip.Addr) error {
	res, err := s.reservation(uid, vip)
	if err != nil {
		return err
	}
	return s.DeleteReservation(ctx, res)
}

func (s reservationIdentityStore) Disable(ctx context.Context, uid string, vip netip.Addr) error {
	res, err := s.reservation(uid, vip)
	if err != nil {
		return err
	}
	return s.DisableReservation(ctx, res)
}
