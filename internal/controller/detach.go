package controller

import (
	"context"
	"errors"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"net/netip"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"slices"
)

// Check both sides before removing an identity. Never infer a free address
// from a missing marker or treat missing status as a release receipt.
func (r *Reconciler) checkOthers(ctx context.Context, s incus.Snapshot, except string) error {
	if r.unresolved(s.VIP) {
		return incus.ErrUncertain
	}
	cs, e := r.listClaims(ctx)
	if e != nil {
		return e
	}
	for _, m := range s.Claims {
		if m.UID == except {
			continue
		}
		c := cs.uid(m.UID)
		// Releasing one UID leaves sibling events intact. Only detaching
		// the Service could erase the evidence needed to attribute them.
		if c == nil || !r.scope(c) || released(c) || !validProtectionGeneration(c, m.Generation) {
			return errors.New("unverified remaining protection")
		}
		if except == "" && (m.InvalidationPending != "" ||
			c.Spec.Intent == "Reserve" && history(c) == previous && !ownerMatches(c, s.Owner)) {
			return errors.New("unreported protection interruption")
		}
	}
	for _, c := range cs {
		if string(c.UID) != except && refers(c, s.VIP) && !released(c) && s.Index(string(c.UID)) < 0 {
			return errors.New("missing protection marker")
		}
	}
	return nil
}
func (r *Reconciler) detach(ctx context.Context, res incus.Reservation) error {
	if r.snapshots == nil {
		return r.Store.DeleteReservation(ctx, res)
	}
	if r.unresolved(res.VIP) {
		return incus.ErrUncertain
	}
	old, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, res.VIP)
	if errors.Is(e, incus.ErrConflict) {
		return nil
	}
	if e != nil {
		return e
	}
	if old.Exists && old.Owner.UID == "" {
		// A fresh read must confirm the stop before the Service can exit.
		if !old.RulesKnown || !incus.EqualRules(old.Rules, incus.Rules{}) {
			return errors.Join(errors.New("unverified ownerless listener"), r.reduce(ctx, old, nil))
		}
		if old.Unmarked() {
			return errors.New("missing reservation identities")
		}
		return nil
	}
	if !old.Exists || old.Owner != res.Owner {
		return nil
	}
	if e = r.checkOthers(ctx, old, ""); e != nil {
		return e
	}
	n := old.Clone()
	n.Owner = incus.ServiceOwner{DeploymentUID: r.DeploymentUID}
	n.Rules = incus.Rules{}
	n.Exists = len(n.Claims) > 0
	if n.Exists {
		r.recordStop(ctx, old, &n)
	}
	return r.commit(ctx, old, n, "")
}

// A superseded address can still carry an earlier effective generation.
// Release is a distinct spec change and cannot itself establish protection.
func validProtectionGeneration(c *claim, generation int64) bool {
	return generation > 0 && generation <= c.Generation &&
		(c.Spec.Intent != "Release" || generation < c.Generation)
}

func (r *Reconciler) verifiedSuccessor(s incus.Snapshot, c *claim, ip netip.Addr) bool {
	return s.Exists && s.VIP == ip && s.Owner.DeploymentUID != "" &&
		s.Owner.DeploymentUID != r.DeploymentUID && !s.Unmarked() && s.Index(string(c.UID)) < 0
}

func (r *Reconciler) drop(ctx context.Context, c *claim, ip netip.Addr) error {
	if !r.allowedAddress(ip) || r.unresolved(ip) {
		return errors.New("cleanup address unverified")
	}
	s, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, ip)
	cleaning := c.Spec.ReleasePolicy == "OnDelete" || c.Spec.Intent == "Release" && sameRound(c) && c.Status.Reason == releasing
	if errors.Is(e, incus.ErrConflict) && (!refers(c, ip) || cleaning && r.verifiedSuccessor(s, c, ip)) {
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
func (r *Reconciler) deleteClaim(ctx context.Context, c *claim) error {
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

func (r *Reconciler) locations(ctx context.Context, c *claim) (map[netip.Addr]int64, error) {
	uid := string(c.UID)
	if index, ok := r.snapshots.(interface {
		ClaimVIPs(context.Context, string, string) (map[netip.Addr]int64, error)
	}); ok {
		return index.ClaimVIPs(ctx, r.DeploymentUID, uid)
	}
	entries, e := r.Store.Reservations(ctx, r.DeploymentUID)
	if e != nil {
		return nil, e
	}
	out := map[netip.Addr]int64{}
	for _, entry := range entries {
		s, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, entry.VIP)
		if e != nil {
			return nil, e
		}
		if i := s.Index(uid); i >= 0 {
			out[entry.VIP] = s.Claims[i].Generation
		}
	}
	return out, nil
}

// A second address can be a switch in progress, never permission to add
// a third. Recover lost slot evidence before acting on a new generation.
func (r *Reconciler) restoreLocations(ctx context.Context, c *claim) (bool, error) {
	known, e := r.locations(ctx, c)
	if e != nil {
		return false, e
	}
	st := c.Status
	if len(known) > 2 {
		return false, errors.New("ambiguous Claim inventory")
	}
	for a, g := range known {
		if !r.allowedAddress(a) || g > c.Generation {
			return false, errors.New("invalid protection scope or generation")
		}
		if refers(c, a) {
			continue
		}
		if st.CurrentVIP == "" {
			st.CurrentVIP = a.String()
			continue
		}
		if st.CandidateVIP != "" || st.RetiringVIP != "" {
			return false, errors.New("inconsistent protection slots")
		}
		if g < known[address(st.CurrentVIP)] {
			st.CandidateVIP = st.CurrentVIP
			st.CurrentVIP = a.String()
		} else {
			st.CandidateVIP = a.String()
		}
	}
	if g := known[address(st.CurrentVIP)]; g > 0 && (st.CurrentVIP != c.Status.CurrentVIP || st.CurrentVIPGeneration == 0) {
		st.CurrentVIPGeneration = g
	}
	if st != c.Status {
		return true, r.report(ctx, c, st, "Pending", "Recovered", "checking recovered protection")
	}
	return false, nil
}

// Before giving up a superseded destination, distinguish a completed move
// from an abandoned unpublished listener and a disputed status commit.
func (r *Reconciler) priorDestination(ctx context.Context, c *claim, ip netip.Addr) (int64, error) {
	snap, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, ip)
	if errors.Is(e, incus.ErrConflict) && r.verifiedSuccessor(snap, c, ip) {
		return 0, nil
	}
	if e != nil || snap.Owner.UID == "" {
		return 0, e
	}
	o := snap.Owner
	if !r.WatchNamespaces.Contains(o.Namespace) {
		return 0, errors.New("owner outside deployment")
	}
	var svc core.Service
	e = r.Reader.Get(ctx, client.ObjectKey{Namespace: o.Namespace, Name: o.Name}, &svc)
	if e != nil && client.IgnoreNotFound(e) != nil {
		return 0, e
	}
	if e == nil && r.serviceOwner(&svc) == o {
		b, e := r.loadBinding(&svc)
		if e != nil {
			return 0, e
		}
		f := addressFamily(ip)
		if b != nil && b.Families[f].confirms(&svc, ip) {
			i := snap.Index(string(c.UID))
			if i < 0 || !validProtectionGeneration(c, snap.Claims[i].Generation) {
				return 0, errors.New("published destination protection unverified")
			}
			return snap.Claims[i].Generation, nil
		}
		if confirmedPublication(&svc, ip) {
			return 0, errors.Join(errors.New("awaiting Service publication checkpoint"), r.verifyRecovered(ctx, &svc, ip))
		}
		if b != nil && b.Families[f] != nil && b.Families[f].Current == ip {
			return 0, errors.New("waiting for Current publication evidence")
		}
	}
	return 0, r.detach(ctx, snap.Reservation)
}

func (r *Reconciler) stop(ctx context.Context, res incus.Reservation) error {
	if r.snapshots == nil {
		return r.Store.DisableReservation(ctx, res)
	}
	s, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, res.VIP)
	if e == nil {
		switch {
		case !s.Exists:
			e = incus.ErrNotFound
		case s.Owner != res.Owner:
			e = incus.ErrConflict
		default:
			e = r.reduce(ctx, s, nil)
			if errors.Is(e, incus.ErrConflict) {
				return errors.New("conditional stop conflicted, recheck ownership")
			}
		}
	}
	if r.unresolved(res.VIP) {
		return incus.ErrUncertain
	}
	return e
}
