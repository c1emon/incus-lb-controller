package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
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
	// The initial checkpoint may have failed while Kubernetes was
	// unreachable. Do not replace a known operation with a generic error
	// once status writes recover.
	if result == lbapi.ResultUnknown && !strings.HasPrefix(msg, unresolvedPrefix) {
		ip := address(c.Spec.VIP)
		if op := r.Store.UnresolvedOperation(ip); op != "" {
			msg = fmt.Sprintf("%s%s %s", unresolvedPrefix, ip, op)
		}
	}
	if strings.HasPrefix(c.Status.Message, unresolvedPrefix) && msg != c.Status.Message {
		if result == lbapi.ResultInvalidated && sameRound(c) {
			msg = c.Status.Message
		} else {
			return incus.ErrUncertain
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

func sameRound(c *claim) bool {
	st := c.Status
	return st.RequestID == c.Spec.RequestID && (st.ObservedGeneration == c.Generation || c.DeletionTimestamp != nil && st.ObservedGeneration+1 == c.Generation)
}

func history(c *claim) string {
	if !sameRound(c) {
		if c.Status.Result == lbapi.ResultInvalidated && c.Status.RequestID != c.Spec.RequestID && c.Status.ObservedGeneration+1 == c.Generation {
			return lbapi.ReasonReserveUnverified
		}
		if c.Status.Result == "" && c.Generation == 1 {
			for _, field := range c.ManagedFields {
				if field.Subresource == "status" {
					return lbapi.ReasonReserveHistoryUnknown
				}
			}
			return lbapi.ReasonReserveUnverified
		}
		return lbapi.ReasonReserveHistoryUnknown
	}
	switch c.Status.Result {
	case lbapi.ResultReserved:
		return lbapi.ReasonPreviouslyReserved
	case lbapi.ResultPending, lbapi.ResultRejected:
		return lbapi.ReasonReserveUnverified
	case lbapi.ResultUnknown:
		if c.Status.Reason == lbapi.ReasonPreviouslyReserved || c.Status.Reason == lbapi.ReasonReserveUnverified {
			return c.Status.Reason
		}
	}
	return lbapi.ReasonReserveHistoryUnknown
}

func (r *reconcileView) unknown(ctx context.Context, c *claim, e error) error {
	if c.Status.Result == lbapi.ResultReleased && sameRound(c) {
		return e
	}
	reason := history(c)
	if c.Status.Result == "" {
		locations, err := r.locations(ctx, c)
		if err != nil && !errors.Is(err, incus.ErrConflict) && c.Spec.Intent == lbapi.IntentReserve &&
			c.Status.Equal(receipt{}) && reason == lbapi.ReasonReserveUnverified && !r.unresolved(address(c.Spec.VIP)) {
			// Preserve the first-read evidence until we can rule out a lost receipt.
			return errors.Join(e, err)
		}
		if err != nil || len(locations) > 0 {
			reason = lbapi.ReasonReserveHistoryUnknown
		}
	}
	if c.Spec.Intent == lbapi.IntentRelease {
		reason = lbapi.ReasonReleaseUnverified
		if sameRound(c) && c.Status.Reason == lbapi.ReasonReleaseInProgress {
			reason = lbapi.ReasonReleaseInProgress
		}
	} else if c.Status.Result == lbapi.ResultInvalidated {
		return e
	}
	msg := e.Error()
	if strings.HasPrefix(c.Status.Message, unresolvedPrefix) {
		msg = c.Status.Message
	}
	return errors.Join(e, r.report(ctx, c, c.Status, lbapi.ResultUnknown, reason, msg))
}
