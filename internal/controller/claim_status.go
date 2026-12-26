package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type receipt = v.VIPReservationClaimStatus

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
	if result == "Unknown" && r.snapshots != nil && !strings.HasPrefix(msg, unresolvedPrefix) {
		ip := address(c.Spec.VIP)
		if op := r.snapshots.UnresolvedOperation(ip); op != "" {
			msg = fmt.Sprintf("%s%s %s", unresolvedPrefix, ip, op)
		}
	}
	if strings.HasPrefix(c.Status.Message, unresolvedPrefix) && msg != c.Status.Message {
		if result == "Invalidated" && sameRound(c) {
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
	if st == c.Status {
		return nil
	}
	if e := r.fresh(ctx, c); e != nil {
		return e
	}
	next := c.DeepCopy()
	next.Status = st
	if e := r.Client.Status().Update(ctx, next); e != nil {
		var got claim
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(c), &got); err != nil || got.UID != c.UID || got.Generation != c.Generation || got.Status != st {
			return e
		}
	}
	return nil
}

func (r *reconcileView) claimFailure(ctx context.Context, c *claim, e error) error {
	result, reason := "Unknown", "VerificationFailed"
	switch {
	case errors.Is(e, errRejected):
		result, reason = "Rejected", "AllocationMismatch"
	case errors.Is(e, errCandidate):
		result, reason = "Pending", "AwaitingPublication"
	case errors.Is(e, incus.ErrConflict):
		result, reason = "Pending", "VIPConflict"
	}
	if result == "Unknown" && c.Spec.ReleasePolicy == "Explicit" {
		return r.unknown(ctx, c, e)
	}
	err := r.report(ctx, c, c.Status, result, reason, e.Error())
	if result == "Unknown" {
		return errors.Join(e, err)
	}
	return err
}

const (
	previous  = "PreviouslyReserved"
	first     = "ReserveUnverified"
	lost      = "ReserveHistoryUnknown"
	releasing = "ReleaseInProgress"
)

func sameRound(c *claim) bool {
	st := c.Status
	return st.RequestID == c.Spec.RequestID && (st.ObservedGeneration == c.Generation || c.DeletionTimestamp != nil && st.ObservedGeneration+1 == c.Generation)
}

func history(c *claim) string {
	if !sameRound(c) {
		if c.Status.Result == "Invalidated" && c.Status.RequestID != c.Spec.RequestID && c.Status.ObservedGeneration+1 == c.Generation {
			return first
		}
		if c.Status.Result == "" && c.Generation == 1 {
			for _, field := range c.ManagedFields {
				if field.Subresource == "status" {
					return lost
				}
			}
			return first
		}
		return lost
	}
	switch c.Status.Result {
	case "Reserved":
		return previous
	case "Pending", "Rejected":
		return first
	case "Unknown":
		if c.Status.Reason == previous || c.Status.Reason == first {
			return c.Status.Reason
		}
	}
	return lost
}

func (r *reconcileView) unknown(ctx context.Context, c *claim, e error) error {
	if c.Status.Result == "Released" && sameRound(c) {
		return e
	}
	reason := history(c)
	if c.Status.Result == "" {
		if locations, err := r.locations(ctx, c); err != nil || len(locations) > 0 {
			reason = lost
		}
	}
	if c.Spec.Intent == "Release" {
		reason = "ReleaseUnverified"
		if sameRound(c) && c.Status.Reason == releasing {
			reason = releasing
		}
	} else if c.Status.Result == "Invalidated" {
		return e
	}
	msg := e.Error()
	if strings.HasPrefix(c.Status.Message, unresolvedPrefix) {
		msg = c.Status.Message
	}
	return errors.Join(e, r.report(ctx, c, c.Status, "Unknown", reason, msg))
}
