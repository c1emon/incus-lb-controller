package controller

import (
	"context"
	"errors"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// snapshotObservation is shared by recovery, degraded reads, pre-repair
// checks and final confirmation. A marker event belongs to one generation.
func (r *Reconciler) snapshotObservation(c *claim, s incus.Snapshot, readErr error) protection.Observation {
	var o protection.Observation
	if c.Spec.Intent != lbapi.IntentReserve || !r.identified(c) || !sameRound(c) || s.VIP != address(c.Spec.VIP) {
		return o
	}
	switch {
	case errors.Is(readErr, incus.ErrConflict):
		o.Reservation = protection.Conflict
	case readErr != nil:
		o.Reservation = protection.Unreadable
	case !s.Exists:
		o.Reservation = protection.Absent
	case s.Owner.DeploymentUID != r.DeploymentUID || s.Owner.UID != "" && !ownerMatches(c, s.Owner):
		o.Reservation = protection.Conflict
	default:
		o.Reservation = protection.Present
	}
	if readErr != nil || !s.Exists || s.Owner.DeploymentUID != r.DeploymentUID {
		return o
	}
	o.Mark = protection.Absent
	if i := s.Index(string(c.UID)); i >= 0 {
		m := s.Claims[i]
		if m.Generation != protectionGeneration(c) {
			o.Mark = protection.Conflict
		} else {
			o.Mark = protection.Present
			switch m.InvalidationPending {
			case "Confirmed":
				o.Event = protection.Present
			case "":
				o.Event = protection.Absent
			default:
				o.Event = protection.Unreadable
			}
		}
	}
	if s.RulesKnown {
		o.Rules = protection.Present
		if !hasEndpoint(c, s.Rules) {
			o.Impact = protection.Legal
		}
	}
	return o
}

// If the stop failed, its PUT cannot be relied upon to carry the event.
// A checkpoint may have changed resourceVersion, so attest the original
// request again and retain all current operation records in the status CAS.
func (r *reconcileView) persistInterruption(ctx context.Context, original *claim) error {
	var live claim
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(original), &live); err != nil {
		return err
	}
	if live.UID != original.UID || live.Spec.Intent != lbapi.IntentReserve || !r.identified(&live) ||
		!sameRound(&live) || requestFacts(&live).Reserve != requestFacts(original).Reserve {
		return incus.ErrConflict
	}
	return r.invalid(ctx, &live)
}

// confirm is the sole writer of explicit Reserved receipts. First eligibility
// is verified after the write. A continuation must have complete evidence of
// the original generation and the absence of an outstanding event.
func (r *reconcileView) confirm(ctx context.Context, c *claim, st receipt, s incus.Snapshot, o protection.Observation) error {
	state := requestFacts(c).Derive().Observe(o)
	if state.History == protection.Invalidated {
		return r.invalid(ctx, c)
	}
	if !r.identified(c) || !sameRound(c) || r.incompleteView || r.unresolved(s.VIP) {
		return r.unknown(ctx, c, incus.ErrUncertain)
	}
	eligible := protection.Unchecked
	if state.History == protection.First {
		impact, err := r.verifyFirst(ctx, c, s)
		if err != nil {
			return r.claimFailure(ctx, c, err)
		}
		eligible = protection.Present
		o.Impact = impact
	}
	if !state.CanConfirm(c.DeletionTimestamp != nil, eligible, o) {
		return r.unknown(ctx, c, errors.New("incomplete protection evidence"))
	}
	if err := r.verifyLocation(ctx, c, s.VIP, protectionGeneration(c)); err != nil {
		return r.unknown(ctx, c, errors.Join(err, errors.New("cannot confirm unique protection location")))
	}
	st = st.DeepCopy()
	st.CurrentVIP = s.VIP.String()
	p := st.Protection
	p.History, p.Effective, p.Previous = "Confirmed", p.Generation, nil
	return r.writeReceipt(ctx, c, st, lbapi.ResultReserved, lbapi.ReasonProtected, "VIP reservation verified")
}
