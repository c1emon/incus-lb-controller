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
	if st.Result == "" || st.Reason == lbapi.ReasonReleaseHistoryUnknown {
		observed, err := r.observedCancellation(ctx, c)
		if err != nil {
			return err
		}
		if !observed {
			return r.report(ctx, c, st, lbapi.ResultUnknown, lbapi.ReasonReleaseHistoryUnknown, "cannot establish previous release progress")
		}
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
	// An explicit Claim cannot move. A second location is evidence of
	// inconsistent ownership, never authority to edit that other LB.
	locations, err := r.locations(ctx, c)
	if err != nil {
		return r.unknown(ctx, c, err)
	}
	if len(locations) != 0 {
		return r.unknown(ctx, c, errors.New("Claim mark remains in the VIP inventory"))
	}
	if e = r.report(ctx, c, receipt{}, lbapi.ResultReleased, lbapi.ReasonReleaseComplete, "protection removed"); e != nil {
		return e
	}
	if r.notify != nil {
		r.notify(ctx, []string{ip.String()}, client.ObjectKey{})
	}
	return nil
}

func (r *reconcileView) observedCancellation(ctx context.Context, c *claim) (bool, error) {
	if r.earlyReleases == nil {
		return false, nil
	}
	id, ok := r.earlyReleases.Load(c.UID)
	if !ok || id != c.Spec.RequestID {
		// The watch may still deliver the transition after this read.
		return false, nil
	}
	verified := !r.unresolved(address(c.Spec.VIP))
	if c.Status.Result == "" {
		for _, field := range c.ManagedFields {
			if field.Subresource == "status" {
				verified = false
			}
		}
	} else if !sameRound(c) {
		verified = false
	}
	if verified {
		locations, err := r.locations(ctx, c)
		if err != nil {
			return false, err
		}
		if len(locations) == 0 {
			return true, nil
		}
	}
	r.earlyReleases.CompareAndDelete(c.UID, id)
	return false, nil
}

// A superseded address can still carry an earlier effective generation.
// Release is a distinct spec change and cannot itself establish protection.
func (r *Reconciler) validProtection(c *claim, ip netip.Addr, generation int64) bool {
	return r.protectionAddress(c, ip) && generation > 0 && generation <= c.Generation &&
		(c.Spec.Intent != lbapi.IntentRelease || generation < c.Generation)
}

func (r *reconcileView) verifiedSuccessor(s incus.Snapshot, c *claim, ip netip.Addr) bool {
	return s.Exists && s.VIP == ip && s.Owner.DeploymentUID != "" &&
		s.Owner.DeploymentUID != r.DeploymentUID && !s.Unmarked() && s.Index(string(c.UID)) < 0
}

func (r *reconcileView) drop(ctx context.Context, c *claim, ip netip.Addr) error {
	if !r.protectionAddress(c, ip) || r.unresolved(ip) {
		return errors.New("cleanup address unverified")
	}
	s, e := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
	cleaning := c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete || c.Spec.Intent == lbapi.IntentRelease && sameRound(c) && c.Status.Reason == lbapi.ReasonReleaseInProgress
	// Missing status cannot prove that an unreadable successor has no mark.
	if errors.Is(e, incus.ErrConflict) && cleaning && r.verifiedSuccessor(s, c, ip) {
		return nil
	}
	if e != nil {
		return e
	}
	uid := string(c.UID)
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
	if !r.validProtection(c, ip, s.Claims[i].Generation) {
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
		if !r.validProtection(c, a, generation) {
			return errors.New("invalid protection scope or generation")
		}
	}
	for _, raw := range []string{c.Spec.VIP, c.Status.CurrentVIP, c.Status.CandidateVIP, c.Status.RetiringVIP} {
		if raw != "" {
			a := address(raw)
			entries[a] = 0
			if !r.protectionAddress(c, a) || r.unresolved(a) {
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
