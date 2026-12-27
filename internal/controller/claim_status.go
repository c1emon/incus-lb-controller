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
	if c.Spec.Intent == lbapi.IntentReserve && (result == lbapi.ResultReserved || result == lbapi.ResultInvalidated) {
		if !r.identified(c) || !sameRound(c) || st.Protection == nil {
			return errors.New("unverified request instance")
		}
		p := st.Protection
		if result == lbapi.ResultReserved {
			if !requestFacts(c).Derive().CanConfirm(c.DeletionTimestamp != nil, true, true) || r.unresolved(address(c.Spec.VIP)) {
				return incus.ErrUncertain
			}
			locations, err := r.locations(ctx, c)
			if err != nil || len(locations) != 1 || locations[address(c.Spec.VIP)] != p.Generation {
				return r.unknown(ctx, c, errors.Join(err, errors.New("cannot confirm unique protection location")))
			}
			p.History = "Confirmed"
			p.Previous = nil
		} else {
			if p.History != "Confirmed" && p.History != "Invalidated" {
				return errors.New("unconfirmed interruption")
			}
			p.History = "Invalidated"
		}
		p.Effective = p.Generation
	}
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && result == lbapi.ResultReserved {
		st.Protection = &lbapi.Protection{Version: lbapi.ProtectionVersion, DeploymentUID: r.DeploymentUID, ClaimUID: string(c.UID), VIP: c.Spec.VIP, Generation: c.Generation, Effective: c.Generation, History: "Confirmed"}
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

func (r *Reconciler) confirmedInterruption(c *claim, s incus.Snapshot) bool {
	if !s.Exists || s.VIP != address(c.Spec.VIP) || s.Owner.DeploymentUID != r.DeploymentUID ||
		!r.identified(c) || !sameRound(c) || requestFacts(c).Derive().History != protection.Confirmed {
		return false
	}
	i := s.Index(string(c.UID))
	return i >= 0 && s.Claims[i].Generation == protectionGeneration(c) && s.Claims[i].InvalidationPending == "Confirmed"
}

// Incomplete views can withdraw success, never confirm or clear an event.
func (r *reconcileView) withdrawReceipt(ctx context.Context, c *claim, cause error) error {
	if c.Spec.Intent == lbapi.IntentReserve && requestFacts(c).Derive().History == protection.Confirmed {
		ip := address(c.Spec.VIP)
		readCtx, cancel := context.WithTimeout(ctx, time.Second)
		s, err := r.Store.ReadVIP(readCtx, r.DeploymentUID, ip)
		cancel()
		if err == nil && r.confirmedInterruption(c, s) {
			return r.invalid(ctx, c)
		}
	}
	if c.Status.Result == lbapi.ResultReserved && c.Spec.Intent != lbapi.IntentRelease || releaseStarted(c) {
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
