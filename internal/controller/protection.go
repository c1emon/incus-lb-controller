package controller

import (
	"context"
	"errors"
	"fmt"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"net/netip"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"slices"
	"strconv"
	"strings"
)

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
func (r *Reconciler) unknown(ctx context.Context, c *claim, e error) error {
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
func (r *Reconciler) release(ctx context.Context, c *claim) error {
	st := c.Status
	ip := address(c.Spec.VIP)
	done := sameRound(c) && st.Result == "Released"
	observed := false
	if r.earlyReleases != nil {
		id, ok := r.earlyReleases.Load(c.UID)
		observed = ok && id == c.Spec.RequestID
	}
	if observed && (st.Result == "" || st.Reason == "ReleaseHistoryUnknown") {
		locations, e := r.locations(ctx, c)
		if e != nil || len(locations) > 0 || r.unresolved(ip) {
			observed = false
		}
		for _, field := range c.ManagedFields {
			if field.Subresource == "status" && st.Result == "" {
				observed = false
			}
		}
	}
	if !observed && (st.Result == "" || st.Reason == "ReleaseHistoryUnknown") {
		if r.earlyReleases != nil {
			r.earlyReleases.Delete(c.UID)
		}
		return r.report(ctx, c, st, "Unknown", "ReleaseHistoryUnknown", "cannot establish previous release progress")
	}
	if released(c) {
		return nil
	}
	if !done && (!sameRound(c) || st.Reason != releasing) {
		return r.report(ctx, c, st, "Pending", releasing, "verifying release")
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
	if e != nil && !(errors.Is(e, incus.ErrConflict) && r.verifiedSuccessor(snap, c)) {
		return r.unknown(ctx, c, e)
	}
	if snap.Unmarked() || snap.Index(string(c.UID)) >= 0 || r.unresolved(ip) {
		return r.unknown(ctx, c, errors.New("release incomplete"))
	}
	if e = r.report(ctx, c, receipt{}, "Released", "ReleaseComplete", "protection removed"); e != nil {
		return e
	}
	if r.notify != nil {
		r.notify(ctx, []string{ip.String()}, client.ObjectKey{})
	}
	return nil
}
func endpoint(c *claim, proto, port string) bool {
	return c.Spec.Protocol == "" || strings.EqualFold(c.Spec.Protocol, proto) && strconv.Itoa(int(c.Spec.ServicePort)) == port
}

// Attribute only a listener that demonstrably forwarded for another UID.
// A removed Service port or a backend outage alone is not invalidation.
func forwardingIssue(c *claim, s incus.Snapshot, others []core.Service) string {
	issue := ""
	for _, p := range s.Rules.Ports {
		if !endpoint(c, p.Protocol, p.ListenPort) {
			continue
		}
		for _, name := range p.TargetBackend {
			for _, b := range s.Rules.Backends {
				if b.Name != name {
					continue
				}
				if s.Owner.UID == "" {
					issue = "Unverified"
				} else if !ownerMatches(c, s.Owner) {
					return "Confirmed"
				}
				matched := false
				for i := range others {
					x := &others[i]
					for _, sp := range x.Spec.Ports {
						if sp.NodePort == 0 || !strings.EqualFold(string(sp.Protocol), p.Protocol) {
							continue
						}
						sameUser := string(x.UID) == s.Owner.UID
						if s.Owner.UID == "" {
							sameUser = matches(c.Spec.ServiceRef, x)
						}
						if !sameUser {
							target := address(b.TargetAddress)
							if strconv.Itoa(int(sp.NodePort)) == b.TargetPort && target.IsValid() &&
								addressFamily(target) == addressFamily(s.VIP) && slices.Contains(x.Spec.IPFamilies, addressFamily(s.VIP)) {
								return "Confirmed"
							}
						} else if strconv.Itoa(int(sp.Port)) == p.ListenPort && strconv.Itoa(int(sp.NodePort)) == b.TargetPort {
							matched = true
						}
					}
				}
				// A removed port can also have been reassigned outside scope.
				if !matched {
					issue = "Unverified"
				}
			}
		}
	}
	return issue
}

// A different NodePort must be stopped even if its recipient is unknown.
// With a complete Service list and no other UID using it, a port change
// alone does not establish an interruption.
func (r *Reconciler) stopEvidence(c *claim, s incus.Snapshot, services []core.Service, listErr error) string {
	issue := forwardingIssue(c, s, services)
	if listErr != nil && issue != "Confirmed" {
		for _, p := range s.Rules.Ports {
			if endpoint(c, p.Protocol, p.ListenPort) {
				return "Unverified"
			}
		}
	}
	if issue == "Unverified" && s.Owner.UID != "" && len(r.WatchNamespaces) == 0 {
		return ""
	}
	return issue
}

// A Claim can run before the Service key. Apply the same NodePort pruning
// so that a removed TCP listener cannot take down an unrelated UDP port.
func (r *Reconciler) stopAffected(ctx context.Context, c *claim, snap incus.Snapshot, services []core.Service) error {
	for i := range services {
		s := &services[i]
		if r.serviceOwner(s) != snap.Owner || !ownerMatches(c, snap.Owner) {
			continue
		}
		b, _ := r.loadBinding(s)
		if r.forwardingService(ctx, s, b, snap) != nil && !incus.EqualRules(snap.Rules, retainedRules(s, snap.Rules)) {
			return r.reduce(ctx, snap, s)
		}
	}
	return r.reduce(ctx, snap, nil)
}

// Capture evidence in the same conditional update that stops forwarding.
func (r *Reconciler) recordStop(ctx context.Context, s incus.Snapshot, n *incus.Snapshot) (direct []*claim) {
	if len(s.Rules.Ports) == 0 {
		return nil
	}
	services, err := r.services(ctx)
	claims := r.claims
	if claims == nil && r.stopHints != nil {
		claims = r.stopHints(s.VIP)
	}
	for _, c := range claims {
		if c.Spec.Intent == "Reserve" && history(c) == previous && address(c.Spec.VIP) == s.VIP && s.Index(string(c.UID)) < 0 {
			issue := r.stopEvidence(c, s, services, err)
			if issue == "" {
				continue
			}
			if r.unresolved(s.VIP) {
				// Only an in-place stop with unchanged membership is safe.
				if issue == "Confirmed" {
					direct = append(direct, c)
				}
				continue
			}
			// Deletion can advance the observed generation without
			// changing the original protection.
			generation := protectionGeneration(c)
			n.Claims = append(n.Claims, incus.Mark{UID: string(c.UID), Generation: generation, InvalidationPending: issue})
		}
	}
	for i, m := range s.Claims {
		if m.InvalidationPending == "Confirmed" {
			continue
		}
		c := claims.uid(m.UID)
		if c == nil {
			n.Claims[i].InvalidationPending = "Unverified"
			continue
		}
		if c.Spec.Intent != "Reserve" || history(c) != previous {
			continue
		}
		if issue := r.stopEvidence(c, s, services, err); issue != "" {
			n.Claims[i].InvalidationPending = issue
		}
	}
	return direct
}
func (r *Reconciler) clearEvent(ctx context.Context, c *claim, s incus.Snapshot, i int) error {
	if e := r.fresh(ctx, c); e != nil {
		return e
	}
	n := s.Clone()
	n.Claims[i].InvalidationPending = ""
	return r.commit(ctx, s, n, string(c.UID))
}
func (r *Reconciler) invalid(ctx context.Context, c *claim) error {
	return r.report(ctx, c, c.Status, "Invalidated", "ProtectionInterrupted", "a new Reserve request is required")
}
func protectionGeneration(c *claim) int64 {
	generation := c.Status.ObservedGeneration
	if c.DeletionTimestamp != nil && generation == c.Generation && generation > 1 {
		generation--
	}
	return generation
}

func (r *Reconciler) recoverExplicit(ctx context.Context, c *claim) (bool, error) {
	ip := address(c.Spec.VIP)
	st := c.Status
	uid := string(c.UID)
	s, e := r.safeSnapshot(ctx, ip)
	knownInvalid := st.Result == "Invalidated" && sameRound(c)
	if e != nil {
		if errors.Is(e, incus.ErrConflict) && history(c) == previous {
			return true, r.invalid(ctx, c)
		}
		if knownInvalid {
			return true, r.invalid(ctx, c)
		}
		return true, r.unknown(ctx, c, e)
	}
	i := s.Index(uid)
	if len(s.Rules.Ports) > 0 && (r.unresolved(ip) || i >= 0 && s.Claims[i].InvalidationPending != "") {
		services, err := r.services(ctx)
		if err != nil || forwardingIssue(c, s, services) != "" {
			if err := r.stopAffected(ctx, c, s, services); err != nil {
				return true, err
			}
			return true, nil
		}
	}
	if i >= 0 && s.Claims[i].InvalidationPending != "" {
		m := s.Claims[i]
		if st.Result == "Invalidated" && st.ObservedGeneration >= m.Generation &&
			(sameRound(c) || st.ObservedGeneration+1 == c.Generation && st.RequestID != c.Spec.RequestID) {
			return true, r.clearEvent(ctx, c, s, i)
		}
		if m.InvalidationPending == "Confirmed" && sameRound(c) && history(c) == previous &&
			(m.Generation == c.Generation || c.DeletionTimestamp != nil && m.Generation+1 == c.Generation) {
			return true, r.invalid(ctx, c)
		}
		return true, r.unknown(ctx, c, errors.New("unattributed forwarding interruption"))
	}
	if r.unresolved(ip) {
		return true, r.unknown(ctx, c, incus.ErrUncertain)
	}
	renewing := st.Result == "Invalidated" && !sameRound(c) && st.RequestID != c.Spec.RequestID && st.ObservedGeneration+1 == c.Generation
	if renewing && i >= 0 {
		return true, r.report(ctx, c, st, "Pending", "CheckingRequest", "checking new Reserve")
	}
	// Restore the old hold before acknowledging a new round. A lost LB
	// during a pending renewal must not turn this into a fresh allocation.
	restoreHold := renewing || (i < 0 && sameRound(c) && history(c) == first && refers(c, ip) && c.Generation > 1)
	if !restoreHold && !knownInvalid && history(c) == first && !(st.Result == "" && i >= 0) {
		if c.DeletionTimestamp != nil {
			return true, r.report(ctx, c, st, "Rejected", "Deleting", "waiting for Release")
		}
		return false, nil
	}
	if !restoreHold && !knownInvalid && history(c) != previous {
		return true, r.report(ctx, c, st, "Unknown", lost, "cannot recover confirmation history")
	}
	if s.Exists && !s.RulesKnown {
		return true, r.unknown(ctx, c, errors.New("rules not observable"))
	}
	if !s.Exists && !knownInvalid && !restoreHold {
		return true, r.invalid(ctx, c)
	}
	if s.Exists && len(s.Rules.Ports) > 0 {
		services, err := r.services(ctx)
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
			if other.UID != c.UID && address(other.Spec.VIP) == ip && other.Spec.Intent == "Reserve" && history(other) == previous && !s.Exists {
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
			generation = c.Generation - 1
		}
		mark := incus.Mark{UID: uid, Generation: generation}
		if !knownInvalid && !restoreHold && s.Exists && s.Owner.UID != "" {
			// A stop during a Claim outage may have had neither a mark
			// nor a readable Claim to associate with the lost endpoint.
			mark.InvalidationPending = "Unverified"
			for _, port := range s.Rules.Ports {
				if endpoint(c, port.Protocol, port.ListenPort) {
					mark.InvalidationPending = ""
					break
				}
			}
		}
		n.Claims = append(n.Claims, mark)
		if err := r.commit(ctx, s, n, ""); err != nil {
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
	if s.Claims[i].Generation != c.Generation && !(c.DeletionTimestamp != nil && s.Claims[i].Generation+1 == c.Generation) {
		return true, r.unknown(ctx, c, fmt.Errorf("unexpected effective generation %d", s.Claims[i].Generation))
	}
	return true, r.report(ctx, c, st, "Reserved", "Protected", "VIP reservation verified")
}

// Report all demonstrable interruptions before any ordinary repair can
// obscure the original disappearance. Successful siblings are idempotent.
// Use the actual write precondition, never an earlier independent read.
func (r *Reconciler) beforeRepair(ctx context.Context, c *claim, ip netip.Addr, s incus.Snapshot, e error) error {
	var failures error
	for _, x := range r.claims {
		if x.UID == c.UID || x.Spec.Intent != "Reserve" || address(x.Spec.VIP) != ip || history(x) != previous {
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
