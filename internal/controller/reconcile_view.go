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
	active *core.Service
	*Reconciler
	claims         claimSet
	incompleteView bool
	stopHints      func(netip.Addr) claimSet
	disputed       map[netip.Addr]bool
	operations     operationSet
	inventoryErr   error
}

// A single pass owns a fresh view. Event indexes never authorize mutations.
func (r *Reconciler) view(ctx context.Context) (*reconcileView, error) {
	pass := &reconcileView{Reconciler: r}
	pass.disputed = map[netip.Addr]bool{}
	for res := range r.pendingStops {
		pass.disputed[res.VIP] = true
	}
	cs, e := r.listClaims(ctx)
	if e != nil {
		return pass, e
	}
	pass.claims = cs.forScope(r)
	if r.watch != nil && !r.watch.HasSynced() {
		return pass, errors.New("waiting for Claim ListWatch")
	}
	if e := pass.recoverDisputes(ctx, cs); e != nil {
		return pass, e
	}
	return pass, nil
}
