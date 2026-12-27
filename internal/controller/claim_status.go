package controller

import (
	"context"
	"errors"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type receipt = lbapi.VIPReservationClaimStatus

func (r *reconcileView) fresh(ctx context.Context, c *claim) error {
	var live claim
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(c), &live); err != nil {
		return err
	}
	if live.UID != c.UID || live.ResourceVersion != c.ResourceVersion || live.Generation != c.Generation {
		return errors.New("Claim changed, recompute")
	}
	return nil
}

func (r *reconcileView) report(ctx context.Context, c *claim, st receipt, result, reason, msg string) error {
	st = st.DeepCopy()
	if c.Spec.Intent == lbapi.IntentReserve {
		if result == lbapi.ResultReserved {
			return errors.New("explicit confirmation requires an observation")
		}
		if result == lbapi.ResultInvalidated {
			if !r.identified(c) || !sameRound(c) || st.Protection == nil {
				return errors.New("unverified request instance")
			}
			p := st.Protection
			if p.History != "Confirmed" && p.History != "Invalidated" {
				return errors.New("unconfirmed interruption")
			}
			p.History, p.Effective = "Invalidated", p.Generation
		}
	}
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && result == lbapi.ResultReserved {
		st.Protection = &lbapi.Protection{Version: lbapi.ProtectionVersion, DeploymentUID: r.DeploymentUID, ClaimUID: string(c.UID), VIP: c.Spec.VIP, Generation: c.Generation, Effective: c.Generation, History: "Confirmed"}
	}
	return r.writeReceipt(ctx, c, st, result, reason, msg)
}

func (r *reconcileView) writeReceipt(ctx context.Context, c *claim, st receipt, result, reason, msg string) error {
	if result == lbapi.ResultReserved {
		ip := address(c.Spec.VIP)
		_, services, err := r.progressView(ctx, ip)
		if err != nil {
			return r.unknown(ctx, c, err)
		}
		if needsQualification(c, ip, c.Generation) {
			// A pending operation is not the only negative evidence in the
			// last inventory. Recheck the actual mark and allocation as well.
			snap, err := r.safeSnapshot(ctx, ip)
			if err != nil {
				return r.claimFailure(ctx, c, err)
			}
			i := snap.Index(string(c.UID))
			if !snap.Exists || !snap.RulesKnown || i < 0 || snap.Claims[i].Generation != c.Generation || snap.Claims[i].InvalidationPending != "" {
				return r.claimFailure(ctx, c, errors.New("protection changed before confirmation"))
			}
			if _, err := r.qualifyReserve(ctx, c, snap, services, false); err != nil {
				return r.claimFailure(ctx, c, err)
			}
		}
	}
	st.ObservedGeneration = c.Generation
	st.RequestID = c.Spec.RequestID
	st.Result = result
	st.Reason = reason
	st.Message = msg
	if st.Result != c.Status.Result || st.Reason != c.Status.Reason || st.RequestID != c.Status.RequestID || st.LastTransitionTime.IsZero() {
		st.LastTransitionTime = metav1.Now().Rfc3339Copy()
	}
	return r.persistStatus(ctx, c, st)
}

func (r *reconcileView) persistStatus(ctx context.Context, c *claim, st receipt) error {
	if p := c.Status.Protection; p != nil && p.DeploymentUID != "" && p.DeploymentUID != r.DeploymentUID {
		return errors.New("cannot update foreign protection")
	}
	if st.Protection != nil && st.Protection.Version != lbapi.ProtectionVersion {
		return errors.New("unsupported Claim protection protocol")
	}
	if st.Equal(c.Status) {
		return nil
	}
	if e := r.fresh(ctx, c); e != nil {
		return e
	}
	next := c.DeepCopy()
	next.Status = st
	if e := r.Client.Status().Update(ctx, next); e != nil {
		var got claim
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(c), &got); err != nil || got.UID != c.UID || got.Generation != c.Generation || !got.Status.Equal(st) {
			return e
		}
	}
	return nil
}

func (r *reconcileView) claimFailure(ctx context.Context, c *claim, e error) error {
	result, reason := lbapi.ResultUnknown, lbapi.ReasonVerificationFailed
	switch {
	case errors.Is(e, errRejected):
		result, reason = lbapi.ResultRejected, lbapi.ReasonAllocationMismatch
	case errors.Is(e, errCandidate):
		result, reason = lbapi.ResultPending, lbapi.ReasonAwaitingPublication
	case errors.Is(e, incus.ErrConflict):
		result, reason = lbapi.ResultPending, lbapi.ReasonVIPConflict
	}
	if result == lbapi.ResultUnknown && c.Spec.ReleasePolicy == lbapi.ReleasePolicyExplicit {
		return r.unknown(ctx, c, e)
	}
	err := r.report(ctx, c, c.Status, result, reason, e.Error())
	if result == lbapi.ResultUnknown {
		return errors.Join(e, err)
	}
	return err
}

// Incomplete views can withdraw success, never confirm or clear an event.
func (r *reconcileView) withdrawReceipt(ctx context.Context, c *claim, cause error) error {
	if c.Spec.Intent == lbapi.IntentReserve && requestFacts(c).Derive().History == protection.Confirmed {
		ip := address(c.Spec.VIP)
		readCtx, cancel := context.WithTimeout(ctx, time.Second)
		s, err := r.observeVIP(readCtx, ip)
		cancel()
		o := r.snapshotObservation(c, s, err)
		if o.Rules == protection.Present && hasEndpoint(c, s.Rules) {
			services, _ := r.serviceInventory(ctx)
			o.Impact = endpointImpact(c, s, services)
		}
		if requestFacts(c).Derive().Observe(o).History == protection.Invalidated {
			return r.persistInterruption(ctx, c)
		}
	}
	if c.Status.Result == lbapi.ResultReserved && c.Spec.Intent != lbapi.IntentRelease || releaseStarted(c) || len(c.Status.PendingOperations) != 0 && c.Spec.ReleasePolicy == lbapi.ReleasePolicyExplicit {
		return r.unknown(ctx, c, cause)
	}
	return nil
}

func (r *reconcileView) unknown(ctx context.Context, c *claim, e error) error {
	if released(c) {
		return e
	}
	reason := historyReason(c)
	if c.Spec.Intent == lbapi.IntentRelease {
		reason = lbapi.ReasonReleaseUnverified
		if sameRound(c) && releaseStarted(c) {
			reason = lbapi.ReasonReleaseInProgress
		}
	} else if c.Status.Result == lbapi.ResultInvalidated && (sameRound(c) || renewingRequest(c)) {
		return e
	}
	msg := e.Error()
	return errors.Join(e, r.report(ctx, c, c.Status, lbapi.ResultUnknown, reason, msg))
}
