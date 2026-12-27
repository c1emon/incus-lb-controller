package controller

import (
	"context"
	"errors"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *Reconciler) identified(c *claim) bool {
	p := c.Status.Protection
	return p != nil && p.Version == lbapi.ProtectionVersion && p.DeploymentUID == r.DeploymentUID && p.ClaimUID == string(c.UID) && p.VIP == c.Spec.VIP && p.Generation > 0 && p.Generation <= c.Generation
}

func (r *reconcileView) missingProgress(ctx context.Context, c *claim) error {
	reason := lbapi.ReasonReserveHistoryUnknown
	if c.Spec.Intent == lbapi.IntentRelease {
		reason = lbapi.ReasonReleaseHistoryUnknown
	}
	return r.report(ctx, c, c.Status, lbapi.ResultUnknown, reason, "cannot establish protection identity")
}

// initializeExplicit always ends this pass. A subsequent pass must collect
// current intent and all address evidence again before writing Incus.
func (r *reconcileView) initializeExplicit(ctx context.Context, c *claim) error {
	st := c.Status.DeepCopy()
	p := st.Protection
	release := c.Spec.Intent == lbapi.IntentRelease
	if c.Annotations[lbapi.UnstartedAnnotation] != "v1" || c.DeletionTimestamp != nil || len(st.PendingOperations) > 0 ||
		(!release && c.Generation != 1) || (release && c.Generation != 2) || st.CurrentVIP != "" || st.CandidateVIP != "" || st.RetiringVIP != "" ||
		(p != nil && (!r.identified(c) || p.History != "Unconfirmed" || p.Effective != 0 || p.Previous != nil || p.Generation != 1 || !release && p.RequestID != c.Spec.RequestID)) ||
		(p == nil && !st.Equal(receipt{})) {
		return r.missingProgress(ctx, c)
	}
	if r.unresolved(address(c.Spec.VIP)) {
		return errors.New("waiting for VIP dispute before initialization")
	}
	locations, err := r.locations(ctx, c)
	if err != nil {
		return err
	}
	if len(locations) > 0 {
		return r.missingProgress(ctx, c)
	}
	if p == nil {
		p = &lbapi.Protection{Version: lbapi.ProtectionVersion, DeploymentUID: r.DeploymentUID, ClaimUID: string(c.UID), VIP: c.Spec.VIP, Generation: 1, History: "Unconfirmed"}
		if !release {
			p.RequestID = c.Spec.RequestID
		}
		st.Protection = p
	}
	reason := lbapi.ReasonCheckingRequest
	if release {
		reason = lbapi.ReasonReleaseInProgress
		expected := lbapi.ReleaseProgress{RequestID: c.Spec.RequestID, Generation: c.Generation, Checkpoint: c.Generation, Phase: "Started"}
		if st.Release != nil && *st.Release != expected {
			return r.missingProgress(ctx, c)
		}
		st.Release = &expected
	} else if st.Release != nil {
		return r.missingProgress(ctx, c)
	}
	if err = r.report(ctx, c, st, lbapi.ResultPending, reason, "initializing protection"); err != nil {
		return err
	}
	var live claim
	key := client.ObjectKeyFromObject(c)
	if err = r.Reader.Get(ctx, key, &live); err != nil {
		return err
	}
	if live.UID != c.UID || live.Generation != c.Generation || live.Spec.RequestID != c.Spec.RequestID || live.Spec.Intent != c.Spec.Intent || live.DeletionTimestamp != nil || live.Annotations[lbapi.UnstartedAnnotation] != "v1" || live.Status.Result != lbapi.ResultPending || live.Status.RequestID != c.Spec.RequestID || live.Status.ObservedGeneration != c.Generation {
		return errors.New("initialization changed")
	}
	st.ObservedGeneration, st.RequestID, st.Result, st.Reason, st.Message, st.LastTransitionTime = live.Status.ObservedGeneration, live.Status.RequestID, live.Status.Result, live.Status.Reason, live.Status.Message, live.Status.LastTransitionTime
	if !live.Status.Equal(st) {
		return errors.New("initial checkpoint changed")
	}
	next := live.DeepCopy()
	delete(next.Annotations, lbapi.UnstartedAnnotation)
	err = r.Client.Patch(ctx, next, client.MergeFromWithOptions(&live, client.MergeFromWithOptimisticLock{}))
	var got claim
	if e := r.Reader.Get(ctx, key, &got); e != nil {
		return errors.Join(err, e)
	}
	if _, present := got.Annotations[lbapi.UnstartedAnnotation]; present || got.UID != c.UID || got.Generation != c.Generation || !got.Status.Equal(st) {
		return errors.Join(err, errors.New("initial proof consumption not confirmed"))
	}
	// Initializing must not defer emergency pruning of a verified stale listener.
	if !release {
		snap, e := r.Store.ReadVIP(ctx, r.DeploymentUID, address(c.Spec.VIP))
		if e == nil && snap.Exists && snap.RulesKnown && snap.Owner.DeploymentUID == r.DeploymentUID && ownerMatches(c, snap.Owner) && hasEndpoint(c, snap.Rules) {
			return r.reduceOwner(ctx, snap)
		}
	}
	return nil
}
