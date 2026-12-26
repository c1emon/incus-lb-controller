package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	"k8s.io/apimachinery/pkg/types"
)

// reconcileView is discarded after one queue item. Never share its
// claims, fallback lookups or derived disputes with the next item.
type reconcileView struct {
	*Reconciler
	claims         claimSet
	incompleteView bool
	stopHints      func(netip.Addr) claimSet
	snapshots      SnapshotStore
	disputed       map[netip.Addr]bool
}

// A single pass owns a fresh view. Event indexes never authorize mutations.
func (r *Reconciler) view(ctx context.Context) (*reconcileView, error) {
	pass := &reconcileView{Reconciler: r}
	store, ok := r.Store.(SnapshotStore)
	if !ok {
		return pass, nil
	}
	if r.pendingBindings == nil {
		r.pendingBindings = make(map[incus.Reservation]string)
	}
	if r.pendingClaims == nil {
		r.pendingClaims = make(map[types.UID]claimWrite)
	}

	pass.snapshots = store
	pass.disputed = map[netip.Addr]bool{}
	for res := range r.pendingBindings {
		pass.disputed[res.VIP] = true
	}
	for _, w := range r.pendingClaims {
		pass.disputed[w.ip] = true
	}
	cs, e := r.listClaims(ctx)
	if e != nil {
		return pass, e
	}
	pass.claims = cs.forScope(r)
	if r.watch != nil && !r.watch.HasSynced() {
		return pass, errors.New("waiting for Claim ListWatch")
	}
	for _, c := range cs {
		if slices.Contains(c.Finalizers, pass.marker()) {
			pass.noteDispute(c)
		}
	}
	if e := pass.recoverDisputes(ctx); e != nil {
		return pass, e
	}
	return pass, nil
}
