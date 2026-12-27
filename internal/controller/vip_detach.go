package controller

import (
	"context"
	"errors"
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
)

// Check both sides before removing an identity. Never infer a free address
// from a missing marker or treat missing status as a release receipt.
func (r *reconcileView) checkOthers(ctx context.Context, s incus.Snapshot, except string) error {
	if r.unresolved(s.VIP) {
		return incus.ErrUncertain
	}
	cs, e := r.listClaims(ctx)
	if e != nil {
		return e
	}
	return r.verifyOthers(cs, s, except)
}

func (r *reconcileView) verifyOthers(cs claimSet, s incus.Snapshot, except string) error {
	for _, m := range s.Claims {
		if m.UID == except {
			continue
		}
		c := cs.uid(m.UID)
		// Releasing one UID leaves sibling events intact. Only detaching
		// the Service could erase the evidence needed to attribute them.
		if c == nil || !r.scope(c) || released(c) || !r.validProtection(c, s.VIP, m.Generation) {
			return errors.New("unverified remaining protection")
		}
		if except == "" && (m.InvalidationPending != "" ||
			c.Spec.Intent == lbapi.IntentReserve && requestFacts(c).Derive().History == protection.Confirmed && !ownerMatches(c, s.Owner)) {
			return errors.New("unreported protection interruption")
		}
	}
	for _, c := range cs {
		if string(c.UID) != except && responsible(c, s.VIP) && s.Index(string(c.UID)) < 0 {
			return errors.New("missing protection marker")
		}
	}
	return nil
}

func (r *reconcileView) detach(ctx context.Context, res incus.Reservation) error {
	if r.unresolved(res.VIP) {
		return incus.ErrUncertain
	}
	old, e := r.Store.ReadVIP(ctx, r.DeploymentUID, res.VIP)
	if errors.Is(e, incus.ErrConflict) {
		return nil
	}
	if e != nil {
		return e
	}
	if old.Exists && old.Owner.UID == "" {
		// A fresh read must confirm the stop before the Service can exit.
		if !old.RulesKnown || !incus.EqualRules(old.Rules, incus.Rules{}) {
			return errors.Join(errors.New("unverified ownerless listener"), r.reduce(ctx, old, nil))
		}
		if old.Unmarked() {
			return errors.New("missing reservation identities")
		}
		return nil
	}
	if !old.Exists || old.Owner != res.Owner {
		return nil
	}
	if !old.RulesKnown {
		return errors.New("unverified forwarding before detach")
	}
	if !incus.EqualRules(old.Rules, incus.Rules{}) {
		if err := r.reduce(ctx, old, nil); err != nil {
			return err
		}
		old, e = r.Store.ReadVIP(ctx, r.DeploymentUID, res.VIP)
		if e != nil || !old.Exists || old.Owner != res.Owner {
			return errors.Join(e, incus.ErrConflict)
		}
	}
	if e = r.checkOthers(ctx, old, ""); e != nil {
		return e
	}
	n := old.Clone()
	n.Owner = incus.ServiceOwner{DeploymentUID: r.DeploymentUID}
	n.Rules = incus.Rules{}
	n.Exists = len(n.Claims) > 0
	return r.commit(ctx, old, n, nil)
}

func (r *reconcileView) stop(ctx context.Context, res incus.Reservation) error {
	s, e := r.Store.ReadVIP(ctx, r.DeploymentUID, res.VIP)
	if e == nil {
		switch {
		case !s.Exists:
			e = incus.ErrNotFound
		case s.Owner != res.Owner:
			e = incus.ErrConflict
		default:
			e = r.reduce(ctx, s, nil)
			if errors.Is(e, incus.ErrConflict) {
				return errors.New("conditional stop conflicted, recheck ownership")
			}
		}
	}
	if r.unresolved(res.VIP) {
		return incus.ErrUncertain
	}
	return e
}

// An unbound VIP is never a legitimate forwarding source. Stop first so
// that binding, repairing or confirming it cannot erase interruption evidence.
func (r *reconcileView) safeSnapshot(ctx context.Context, ip netip.Addr) (incus.Snapshot, error) {
	s, e := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
	if e != nil || !s.Exists || s.Owner.UID != "" {
		return s, e
	}
	if !s.RulesKnown {
		return s, errors.New("unknown rules on unbound VIP")
	}
	if incus.EqualRules(s.Rules, incus.Rules{}) {
		if s.Unmarked() {
			// Loss of both identities can look like an empty reservation.
			// Do not hide a missing current user by restoring only the Claim.
			return s, r.verifyNoUser(ctx, ip)
		}
		return s, nil
	}
	if e = r.reduce(ctx, s, nil); e != nil {
		if errors.Is(e, incus.ErrConflict) {
			return s, errors.New("conditional stop conflicted, recheck unbound VIP")
		}
		return s, e
	}
	return s, errors.New("unexpected forwarding stopped, recheck protection")
}
