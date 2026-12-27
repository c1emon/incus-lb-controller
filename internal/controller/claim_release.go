package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *reconcileView) release(ctx context.Context, c *claim) error {
	st := c.Status
	ip := address(c.Spec.VIP)
	done := sameRound(c) && st.Result == lbapi.ResultReleased
	observed := false
	if r.earlyReleases != nil {
		id, ok := r.earlyReleases.Load(c.UID)
		observed = ok && id == c.Spec.RequestID
	}
	if observed && (st.Result == "" || st.Reason == lbapi.ReasonReleaseHistoryUnknown) {
		observed = !r.unresolved(ip)
		for _, field := range c.ManagedFields {
			if field.Subresource == "status" && st.Result == "" {
				observed = false
			}
		}
		if observed {
			locations, err := r.locations(ctx, c)
			if err != nil {
				// Retry without writing status: the watch would discard the observed transition.
				return err
			}
			observed = len(locations) == 0
		}
	}
	if !observed && (st.Result == "" || st.Reason == lbapi.ReasonReleaseHistoryUnknown) {
		if r.earlyReleases != nil {
			r.earlyReleases.Delete(c.UID)
		}
		return r.report(ctx, c, st, lbapi.ResultUnknown, lbapi.ReasonReleaseHistoryUnknown, "cannot establish previous release progress")
	}
	if released(c) {
		return nil
	}
	if !done && (!sameRound(c) || st.Reason != lbapi.ReasonReleaseInProgress) {
		return r.report(ctx, c, st, lbapi.ResultPending, lbapi.ReasonReleaseInProgress, "verifying release")
	}
	if r.unresolved(ip) {
		return r.unknown(ctx, c, incus.ErrUncertain)
	}
	if !done {
		if e := r.drop(ctx, c, ip); e != nil {
			return r.unknown(ctx, c, e)
		}
	}
	snap, e := r.safeSnapshot(ctx, ip)
	if e != nil && !(errors.Is(e, incus.ErrConflict) && r.verifiedSuccessor(snap, c, ip)) {
		return r.unknown(ctx, c, e)
	}
	if snap.Unmarked() || snap.Index(string(c.UID)) >= 0 || r.unresolved(ip) {
		return r.unknown(ctx, c, errors.New("release incomplete"))
	}
	if e = r.report(ctx, c, receipt{}, lbapi.ResultReleased, lbapi.ReasonReleaseComplete, "protection removed"); e != nil {
		return e
	}
	if r.notify != nil {
		r.notify(ctx, []string{ip.String()}, client.ObjectKey{})
	}
	return nil
}

// A superseded address can still carry an earlier effective generation.
// Release is a distinct spec change and cannot itself establish protection.
func validProtectionGeneration(c *claim, generation int64) bool {
	return generation > 0 && generation <= c.Generation &&
		(c.Spec.Intent != lbapi.IntentRelease || generation < c.Generation)
}

func (r *reconcileView) verifiedSuccessor(s incus.Snapshot, c *claim, ip netip.Addr) bool {
	return s.Exists && s.VIP == ip && s.Owner.DeploymentUID != "" &&
		s.Owner.DeploymentUID != r.DeploymentUID && !s.Unmarked() && s.Index(string(c.UID)) < 0
}

func (r *reconcileView) drop(ctx context.Context, c *claim, ip netip.Addr) error {
	if !r.allowedAddress(ip) || r.unresolved(ip) {
		return errors.New("cleanup address unverified")
	}
	s, e := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
	uid := string(c.UID)
	cleaning := c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete || c.Spec.Intent == lbapi.IntentRelease && sameRound(c) && c.Status.Reason == lbapi.ReasonReleaseInProgress
	// A foreign snapshot can still prove this UID is present even after status loss.
	if errors.Is(e, incus.ErrConflict) && s.Index(uid) < 0 && (!refers(c, ip) || cleaning && r.verifiedSuccessor(s, c, ip)) {
		return nil
	}
	if e != nil {
		return e
	}
	if s.Unmarked() {
		return errors.New("cannot verify cleanup of unmarked VIP")
	}
	if s.Exists && s.Owner.UID == "" {
		if !s.RulesKnown || !incus.EqualRules(s.Rules, incus.Rules{}) {
			return errors.Join(errors.New("recheck ownerless forwarding before release"), r.reduce(ctx, s, nil))
		}
		if len(s.Claims) == 1 && s.Claims[0].UID == uid {
			if err := r.verifyNoUser(ctx, ip); err != nil {
				return err
			}
		}
	}
	i := s.Index(uid)
	if i < 0 {
		return nil
	}
	if !validProtectionGeneration(c, s.Claims[i].Generation) {
		return errors.New("inconsistent protection generation")
	}
	if e = r.checkOthers(ctx, s, uid); e != nil {
		return e
	}
	if e = r.fresh(ctx, c); e != nil {
		return e
	}
	n := s.Clone()
	n.Claims = slices.Delete(n.Claims, i, i+1)
	n.Exists = n.Owner.UID != "" || len(n.Claims) > 0
	return r.commit(ctx, s, n, uid)
}

func (r *reconcileView) deleteClaim(ctx context.Context, c *claim) error {
	entries, e := r.locations(ctx, c)
	if e != nil {
		return e
	}
	for a, generation := range entries {
		if !r.allowedAddress(a) || !validProtectionGeneration(c, generation) {
			return errors.New("invalid protection scope or generation")
		}
	}
	for _, raw := range []string{c.Spec.VIP, c.Status.CurrentVIP, c.Status.CandidateVIP, c.Status.RetiringVIP} {
		if raw != "" {
			a := address(raw)
			entries[a] = 0
			if !r.allowedAddress(a) || r.unresolved(a) {
				return incus.ErrUncertain
			}
		}
	}
	for a := range entries {
		if e = r.drop(ctx, c, a); e != nil {
			return e
		}
	}
	if e = r.fresh(ctx, c); e != nil {
		return e
	}
	old := c.DeepCopy()
	c.Finalizers = nil
	return r.Client.Patch(ctx, c, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{}))
}
