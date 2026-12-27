package controller

import (
	"context"
	"errors"
	"net/netip"

	core "k8s.io/api/core/v1"
)

// reconcileView is discarded after one queue item. Never share its
// claims, fallback lookups or derived disputes with the next item.
type reconcileView struct {
	active    *core.Service
	initiator *claim // scoped to the current Claim queue item
	*Reconciler
	claims         claimSet
	incompleteView bool
	stopHints      func(netip.Addr) claimSet
	disputed       map[netip.Addr]operationRisk // supplementary evidence only grows
	openWrites     map[netip.Addr]bool          // this executor's unsettled attempts
	operations     operationSet
	versions       map[string]string // checkpoint holder UID -> inventoried version while a CAS may be late
	inventoryErr   error
	observationErr error
}

// A single pass owns a fresh view. Event indexes never authorize mutations.
func (r *Reconciler) view(ctx context.Context) (*reconcileView, error) {
	pass := &reconcileView{Reconciler: r}
	pass.disputed = map[netip.Addr]operationRisk{}
	pass.openWrites = map[netip.Addr]bool{}
	for res := range r.pendingStops {
		pass.disputed[res.VIP] = mayAffectForwarding
	}
	cs, claimErr := r.listClaims(ctx)
	if claimErr == nil {
		pass.claims = cs.forScope(r)
	}
	if r.watch != nil && !r.watch.HasSynced() {
		claimErr = errors.Join(claimErr, errors.New("waiting for Claim ListWatch"))
	}
	return pass, errors.Join(claimErr, pass.recoverDisputes(ctx, cs))
}
