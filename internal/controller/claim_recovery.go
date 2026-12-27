package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Until the switch commits, the previous VIP still needs its own mark.
// ObservedGeneration may describe a new destination several edits later.
func (r *reconcileView) protectPrevious(ctx context.Context, c *claim) (int64, error) {
	ip := address(c.Status.CurrentVIP)
	if !r.protectionAddress(c, ip) || r.unresolved(ip) {
		return 0, errors.New("unverified previous VIP")
	}
	snap, err := r.safeSnapshot(ctx, ip)
	if e := r.beforeRepair(ctx, c, ip, snap, err); e != nil || err != nil {
		return 0, errors.Join(e, err)
	}
	g := c.Status.CurrentVIPGeneration
	uid := string(c.UID)
	if i := snap.Index(uid); i >= 0 {
		m := snap.Claims[i]
		// A previous authorization change can reach Incus before its
		// status write. Accept progress, never a rollback or this move.
		if m.Generation < 1 || m.Generation < g || m.Generation >= c.Generation {
			return 0, errors.New("inconsistent previous protection generation")
		}
		if m.InvalidationPending != "" {
			return m.Generation, r.clearEvent(ctx, c, snap, i)
		}
		return m.Generation, nil
	}
	if g < 1 || g >= c.Generation {
		return 0, errors.New("missing previous protection generation")
	}
	if err := r.fresh(ctx, c); err != nil {
		return 0, err
	}
	next := snap.Clone()
	next.Exists = true
	next.Claims = append(next.Claims, incus.Mark{UID: uid, Generation: g})
	if err := r.commit(ctx, snap, next, "", c); err != nil {
		return 0, err
	}
	return g, nil
}

func (r *reconcileView) clearEvent(ctx context.Context, c *claim, s incus.Snapshot, i int) error {
	if e := r.fresh(ctx, c); e != nil {
		return e
	}
	n := s.Clone()
	n.Claims[i].InvalidationPending = ""
	return r.commit(ctx, s, n, string(c.UID), c)
}

func (r *reconcileView) invalid(ctx context.Context, c *claim) error {
	return r.report(ctx, c, c.Status, lbapi.ResultInvalidated, lbapi.ReasonProtectionInterrupted, "a new Reserve request is required")
}

func (r *reconcileView) recoverExplicit(ctx context.Context, c *claim) (bool, error) {
	ip := address(c.Spec.VIP)
	st := c.Status
	uid := string(c.UID)
	s, e := r.safeSnapshot(ctx, ip)
	knownInvalid := requestFacts(c).Derive().History == protection.Invalidated
	if e != nil {
		if errors.Is(e, incus.ErrConflict) && requestFacts(c).Derive().History == protection.Confirmed {
			return true, r.invalid(ctx, c)
		}
		if knownInvalid {
			return true, r.invalid(ctx, c)
		}
		return true, r.unknown(ctx, c, e)
	}
	i := s.Index(uid)
	if len(s.Rules.Ports) > 0 && (r.unresolved(ip) || i >= 0 && s.Claims[i].InvalidationPending != "" && hasEndpoint(c, s.Rules)) {
		services, err := r.services(ctx)
		if err != nil {
			return true, r.unknown(ctx, c, errors.Join(err, r.reduceOwner(ctx, s)))
		}
		if forwardingIssue(c, s, services) != "" {
			if err := r.stopAffected(ctx, c, s, services); err != nil {
				return true, err
			}
			return true, nil
		}
	}
	if i >= 0 && s.Claims[i].InvalidationPending != "" {
		m := s.Claims[i]
		if (knownInvalid || renewingRequest(c)) && m.Generation == protectionGeneration(c) {
			return true, r.clearEvent(ctx, c, s, i)
		}
		if m.InvalidationPending == "Confirmed" && sameRound(c) && requestFacts(c).Derive().History == protection.Confirmed &&
			m.Generation == protectionGeneration(c) {
			return true, r.invalid(ctx, c)
		}
		return true, r.unknown(ctx, c, errors.New("unattributed forwarding interruption"))
	}
	if r.unresolved(ip) {
		return true, r.unknown(ctx, c, incus.ErrUncertain)
	}
	renewing := renewingRequest(c)
	if renewing && i >= 0 {
		if s.Claims[i].Generation != protectionGeneration(c) {
			return true, incus.ErrConflict
		}
		st = st.DeepCopy()
		p := st.Protection
		p.Previous = &lbapi.Marker{UID: p.ClaimUID, Generation: p.Generation, RequestID: p.RequestID}
		p.Generation, p.RequestID, p.History, p.Effective = c.Generation, c.Spec.RequestID, "Unconfirmed", 0
		return true, r.report(ctx, c, st, lbapi.ResultPending, lbapi.ReasonCheckingRequest, "checking new Reserve")
	}
	// Restore the old hold before acknowledging a new round. A lost LB
	// during a pending renewal must not turn this into a fresh allocation.
	restoreHold := renewing || (i < 0 && sameRound(c) && requestFacts(c).Derive().History == protection.First && refers(c, ip) && c.Generation > 1)
	if !restoreHold && !knownInvalid && requestFacts(c).Derive().History == protection.First && !(st.Result == "" && i >= 0) {
		if c.DeletionTimestamp != nil {
			return true, r.report(ctx, c, st, lbapi.ResultRejected, lbapi.ReasonDeleting, "waiting for Release")
		}
		return false, nil
	}
	if !restoreHold && !knownInvalid && requestFacts(c).Derive().History != protection.Confirmed {
		return true, r.report(ctx, c, st, lbapi.ResultUnknown, lbapi.ReasonReserveHistoryUnknown, "cannot recover confirmation history")
	}
	if s.Exists && !s.RulesKnown {
		return true, r.unknown(ctx, c, errors.New("rules not observable"))
	}
	if !s.Exists && !knownInvalid && !restoreHold {
		return true, r.invalid(ctx, c)
	}
	if s.Exists && len(s.Rules.Ports) > 0 {
		services, err := r.services(ctx)
		if err != nil && ownerMatches(c, s.Owner) {
			// A failed list says nothing about the current user's NodePorts.
			// Check the owner directly and prune only demonstrably stale rules.
			return true, r.unknown(ctx, c, errors.Join(err, r.reduceOwner(ctx, s)))
		}
		if issue := forwardingIssue(c, s, services); issue != "" {
			if e = r.stopAffected(ctx, c, s, services); e != nil {
				return true, r.unknown(ctx, c, e)
			}
			if !restoreHold && issue == "Confirmed" && (i < 0 || s.Claims[i].Generation == protectionGeneration(c)) {
				return true, r.invalid(ctx, c)
			}
			return true, nil
		}
		if err != nil {
			return true, r.unknown(ctx, c, err)
		}
	}
	if s.Owner.UID != "" && !ownerMatches(c, s.Owner) {
		if restoreHold {
			return true, incus.ErrConflict
		}
		return true, r.invalid(ctx, c)
	}
	if i < 0 {
		// Do not mask an interruption for a sibling by immediately rebuilding.
		for _, other := range r.claims {
			if other.UID != c.UID && address(other.Spec.VIP) == ip && other.Spec.Intent == lbapi.IntentReserve && requestFacts(other).Derive().History == protection.Confirmed && !s.Exists {
				if err := r.invalid(ctx, other); err != nil {
					return true, err
				}
			}
		}
		if e = r.fresh(ctx, c); e != nil {
			return true, e
		}
		n := s.Clone()
		n.Exists = true
		generation := protectionGeneration(c)
		if restoreHold {
			if !renewing {
				generation = previousGeneration(st.Protection)
				if generation == 0 {
					return true, incus.ErrConflict
				}
			}
		}
		mark := incus.Mark{UID: uid, Generation: generation}
		if !knownInvalid && !restoreHold && s.Exists && !hasEndpoint(c, s.Rules) {
			// A stop during a Claim outage may have had neither a mark
			// nor a readable Claim to associate with the lost endpoint.
			mark.InvalidationPending = "Unverified"
		}
		n.Claims = append(n.Claims, mark)
		if err := r.commit(ctx, s, n, "", c); err != nil {
			return true, err
		}
		if mark.InvalidationPending != "" {
			return true, r.unknown(ctx, c, errors.New("missing protection and listener evidence"))
		}
		return true, nil
	}
	if knownInvalid {
		return true, r.invalid(ctx, c)
	}
	if s.Claims[i].Generation != protectionGeneration(c) {
		return true, r.unknown(ctx, c, fmt.Errorf("unexpected effective generation %d", s.Claims[i].Generation))
	}
	return true, r.report(ctx, c, st, lbapi.ResultReserved, lbapi.ReasonProtected, "VIP reservation verified")
}

// Report all demonstrable interruptions before any ordinary repair can
// obscure the original disappearance. Successful siblings are idempotent.
// Use the actual write precondition, never an earlier independent read.
func (r *reconcileView) beforeRepair(ctx context.Context, c *claim, ip netip.Addr, s incus.Snapshot, e error) error {
	var failures error
	for _, x := range r.claims {
		if x.UID == c.UID || x.Spec.Intent != lbapi.IntentReserve || address(x.Spec.VIP) != ip || requestFacts(x).Derive().History != protection.Confirmed {
			continue
		}
		if errors.Is(e, incus.ErrConflict) || e == nil && !s.Exists {
			failures = errors.Join(failures, r.invalid(ctx, x))
			continue
		}
		if e != nil {
			return e
		}
		if i := s.Index(string(x.UID)); i >= 0 && s.Claims[i].InvalidationPending != "" {
			return errors.New("unreported protection event")
		}
	}
	return failures
}

func (r *reconcileView) verifyNewMark(ctx context.Context, c *claim) error {
	if c == nil {
		return incus.ErrConflict
	}
	if c.Spec.ReleasePolicy != lbapi.ReleasePolicyExplicit {
		return nil
	}
	locations, err := r.locations(ctx, c)
	if err != nil || len(locations) != 0 {
		return errors.Join(err, incus.ErrConflict)
	}
	return nil
}

func (r *reconcileView) locations(ctx context.Context, c *claim) (map[netip.Addr]int64, error) {
	uid := string(c.UID)
	if index, ok := r.Store.(interface {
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
		s, e := r.Store.ReadVIP(ctx, r.DeploymentUID, entry.VIP)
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
func (r *reconcileView) restoreLocations(ctx context.Context, c *claim) (bool, error) {
	known, e := r.locations(ctx, c)
	if e != nil {
		return false, e
	}
	st := c.Status
	var slots []netip.Addr
	for _, raw := range []string{st.CurrentVIP, st.CandidateVIP, st.RetiringVIP} {
		if raw != "" {
			slots = append(slots, address(raw))
		}
	}
	var marks []protection.Location
	for ip, g := range known {
		marks = append(marks, protection.Location{Deployment: r.DeploymentUID, VIP: ip, Generation: g})
	}
	if _, ok := r.claimScope(c).Collect(slots, marks, true); !ok {
		return false, errors.New("ambiguous Claim inventory")
	}
	for a, g := range known {
		if !r.validProtection(c, a, g) {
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
	if !st.Equal(c.Status) {
		return true, r.report(ctx, c, st, lbapi.ResultPending, lbapi.ReasonRecovered, "checking recovered protection")
	}
	return false, nil
}

// Before giving up a superseded destination, distinguish a completed move
// from an abandoned unpublished listener and a disputed status commit.
func (r *reconcileView) priorDestination(ctx context.Context, c *claim, ip netip.Addr) (int64, error) {
	if !r.protectionAddress(c, ip) {
		return 0, errors.New("invalid previous destination")
	}
	snap, e := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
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
	var svc corev1.Service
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
			if i < 0 || !r.validProtection(c, ip, snap.Claims[i].Generation) {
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
