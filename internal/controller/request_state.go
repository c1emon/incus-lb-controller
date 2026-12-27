package controller

import (
	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/protection"
)

func requestFacts(c *claim) protection.RequestFacts {
	uid := string(c.UID)
	f := protection.RequestFacts{Observed: protection.Request{UID: uid, ID: c.Spec.RequestID, Generation: c.Generation}, Releasing: c.Spec.Intent == lbapi.IntentRelease, Deleting: c.DeletionTimestamp != nil, Unstarted: c.Annotations[lbapi.UnstartedAnnotation] == "v1"}
	if p := c.Status.Protection; p != nil {
		if p.Version != lbapi.ProtectionVersion || p.ClaimUID != uid || p.VIP != c.Spec.VIP || p.DeploymentUID == "" {
			f.History = protection.Unknown
			return f
		}
		if m := p.Previous; m != nil {
			f.Previous = protection.Request{UID: m.UID, ID: m.RequestID, Generation: m.Generation}
			if f.Previous == (protection.Request{}) {
				f.History = protection.Unknown
				return f
			}
		}
		if p.RequestID != "" || !f.Releasing || p.History != "Unconfirmed" || p.Effective != 0 {
			f.Reserve = protection.Request{UID: p.ClaimUID, ID: p.RequestID, Generation: p.Generation}
			f.History = protection.History(p.History)
			f.Effective = p.Effective
			// A matching negative receipt can disprove a history, never
			// establish one. Do not revive this instance on the next retry.
			if c.Status.Result == lbapi.ResultInvalidated && c.Status.RequestID == p.RequestID &&
				(c.Status.ObservedGeneration == p.Generation || f.Deleting && c.Status.ObservedGeneration == p.Generation+1) &&
				f.History != protection.Invalidated {
				f.History = protection.Unknown
			}
		}
	}
	if release := c.Status.Release; release != nil {
		f.ReleaseKey = protection.Request{UID: uid, ID: release.RequestID, Generation: release.Generation}
		f.Release = protection.Release(release.Phase)
		if release.Checkpoint != release.Generation || !validOriginal(c.Status.Protection, release.Original) {
			f.Release = protection.Unverified
		}
	}
	return f
}

func sameRound(c *claim) bool {
	f := requestFacts(c)
	if f.Releasing {
		return f.ReleaseKey.Matches(f.Observed, f.Deleting)
	}
	return f.Reserve.Matches(f.Observed, f.Deleting)
}

func historyReason(c *claim) string {
	switch requestFacts(c).Derive().History {
	case protection.Confirmed:
		return lbapi.ReasonPreviouslyReserved
	case protection.First:
		return lbapi.ReasonReserveUnverified
	default:
		return lbapi.ReasonReserveHistoryUnknown
	}
}

func renewingRequest(c *claim) bool {
	f := requestFacts(c)
	return !f.Releasing && f.History == protection.Invalidated && f.Derive().History == protection.First
}

// Previous is installed only after the old invalidation was acknowledged.
// A late event for that mark cannot be charged to the new unconfirmed ID.
func acknowledgedEvent(c *claim, generation int64) bool {
	if c.Spec.Intent != lbapi.IntentReserve || generation <= 0 {
		return false
	}
	f := requestFacts(c)
	state := f.Derive()
	if f.History == protection.Invalidated && state.History != protection.Unknown {
		return generation == f.Reserve.Generation
	}
	return state.History == protection.First && f.Reserve.Matches(f.Observed, f.Deleting) &&
		generation == f.Previous.Generation
}

func protectionGeneration(c *claim) int64 {
	if p := c.Status.Protection; p != nil {
		return p.Generation
	}
	return 0
}

func releaseStarted(c *claim) bool {
	return c.Spec.Intent == lbapi.IntentRelease && requestFacts(c).Derive().Release == protection.Started
}
func releaseComplete(c *claim) bool {
	return c.Spec.Intent == lbapi.IntentRelease && requestFacts(c).Derive().Duty == protection.Released && len(c.Status.PendingOperations) == 0
}

// Deletion may advance metadata.generation without starting another round.
func previousGeneration(p *lbapi.Protection) int64 {
	if p == nil || p.Previous == nil {
		return 0
	}
	m := p.Previous
	if m.UID != p.ClaimUID || m.Generation < 1 || m.Generation+1 != p.Generation || m.RequestID == "" || m.RequestID == p.RequestID {
		return 0
	}
	return m.Generation
}

func validOriginal(p *lbapi.Protection, original *lbapi.Marker) bool {
	if p == nil {
		return false
	}
	expected := p.Previous
	if p.Effective > 0 {
		expected = &lbapi.Marker{UID: p.ClaimUID, RequestID: p.RequestID, Generation: p.Effective}
	}
	if expected == nil {
		return original == nil
	}
	return original != nil && *original == *expected && original.UID == p.ClaimUID && original.RequestID != "" && original.Generation > 0
}
