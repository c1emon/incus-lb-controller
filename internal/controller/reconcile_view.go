package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	"k8s.io/apimachinery/pkg/types"
)

// A single pass owns a fresh view. Event indexes never authorize mutations.
func (r *Reconciler) view(ctx context.Context) (*Reconciler, error) {
	store, ok := r.Store.(SnapshotStore)
	if !ok {
		return r, nil
	}
	if r.pendingBindings == nil {
		r.pendingBindings = make(map[incus.Reservation]string)
	}
	if r.pendingClaims == nil {
		r.pendingClaims = make(map[types.UID]claimWrite)
	}
	pass := *r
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
		return &pass, e
	}
	pass.claims = cs.forScope(&pass)
	if r.watch != nil && !r.watch.HasSynced() {
		return &pass, errors.New("waiting for Claim ListWatch")
	}
	for _, c := range cs {
		if slices.Contains(c.Finalizers, pass.marker()) {
			pass.noteDispute(c)
		}
	}
	if e := pass.recoverDisputes(ctx); e != nil {
		return &pass, e
	}
	return &pass, nil
}
