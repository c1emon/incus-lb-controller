package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *reconcileView) release(ctx context.Context, c *claim) error {
	st := c.Status.DeepCopy()
	ip := address(c.Spec.VIP)
	state := requestFacts(c).Derive()
	if !r.identified(c) || state.Release == protection.Unverified {
		return r.missingProgress(ctx, c)
	}
	if released(c) {
		return nil
	}
	if state.Release == protection.Complete {
		return r.report(ctx, c, st, lbapi.ResultReleased, lbapi.ReasonReleaseComplete, "protection removed")
	}
	if state.Release == protection.Checking {
		p := st.Protection
		if c.Generation-p.Generation == 2 {
			if r.unresolved(ip) {
				return r.unknown(ctx, c, incus.ErrUncertain)
			}
			marks, err := r.locations(ctx, c)
			if err != nil || len(marks) != 1 || marks[ip] != p.Effective {
				return r.unknown(ctx, c, errors.Join(err, errors.New("cannot verify original hold across skipped renewal")))
			}
		}
		st.Release = &lbapi.ReleaseProgress{RequestID: c.Spec.RequestID, Generation: c.Generation, Checkpoint: c.Generation, Phase: "Started", Original: p.Previous}
		if p.Effective > 0 {
			st.Release.Original = &lbapi.Marker{UID: p.ClaimUID, RequestID: p.RequestID, Generation: p.Effective}
		}
		return r.report(ctx, c, st, lbapi.ResultPending, lbapi.ReasonReleaseInProgress, "verifying release")
	}
	if r.unresolved(ip) {
		return r.unknown(ctx, c, incus.ErrUncertain)
	}
	before, err := r.locations(ctx, c)
	if err != nil {
		return r.unknown(ctx, c, err)
	}
	for a, g := range before {
		if a != ip || !r.validProtection(c, a, g) {
			return r.unknown(ctx, c, incus.ErrConflict)
		}
	}
	if e := r.drop(ctx, c, ip); e != nil {
		return r.unknown(ctx, c, e)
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
	st.Release.Phase = "Complete"
	if e = r.report(ctx, c, receipt{Protection: st.Protection, Release: st.Release}, lbapi.ResultReleased, lbapi.ReasonReleaseComplete, "protection removed"); e != nil {
		return e
	}
	if r.notify != nil {
		r.notify(ctx, []string{ip.String()}, client.ObjectKey{})
	}
	return nil
}

// A superseded address can still carry an earlier effective generation.
// Release is a distinct spec change and cannot itself establish protection.
func (r *Reconciler) validProtection(c *claim, ip netip.Addr, generation int64) bool {
	if !r.claimScope(c).ValidMark(ip, generation) {
		return false
	}
	if c.Spec.ReleasePolicy != lbapi.ReleasePolicyExplicit {
		return true
	}
	if !r.identified(c) {
		return false
	}
	p := c.Status.Protection
	return p.RequestID != "" && generation == p.Generation || p.Previous != nil && p.Previous.UID == string(c.UID) && p.Previous.Generation+1 == p.Generation && p.Previous.Generation == generation && p.Previous.RequestID != "" && p.Previous.RequestID != p.RequestID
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
	cleaning := c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete || releaseStarted(c)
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
			return errors.Join(errors.New("recheck ownerless forwarding before release"), r.reduceFor(ctx, s, nil, c))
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
	return r.commit(ctx, s, n, uid, c)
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
	remaining, e := r.locations(ctx, c)
	if e != nil || len(remaining) > 0 || len(c.Status.PendingOperations) > 0 {
		return errors.Join(e, incus.ErrUncertain)
	}
	if e = r.fresh(ctx, c); e != nil {
		return e
	}
	old := c.DeepCopy()
	c.Finalizers = nil
	return r.Client.Patch(ctx, c, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{}))
}
