package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	"github.com/lxc/incus/v7/shared/api"
	core "k8s.io/api/core/v1"
)

// One PUT may both change forwarding and affect multiple protection members.
// The checkpoint and the dispatch gate use the same membership difference.
type mutation struct {
	old, next incus.Snapshot
	marks     []markChange
	resolved  string
}

func newMutation(old, next incus.Snapshot) mutation {
	m := mutation{old: old, next: next, marks: markChanges(old, next)}
	for _, d := range m.marks {
		if d.action == protection.RemoveMark || d.action == protection.ClearEvent {
			m.resolved = d.before.UID
		}
	}
	return m
}

type markChange struct {
	action        protection.Action
	before, after incus.Mark
}

func markChanges(a, b incus.Snapshot) []markChange {
	var changes []markChange
	for _, m := range a.Claims {
		i := b.Index(m.UID)
		if i < 0 {
			changes = append(changes, markChange{action: protection.RemoveMark, before: m})
			continue
		}
		n := b.Claims[i]
		if m == n {
			continue
		}
		action := protection.RecordEvent
		if m.Generation != n.Generation {
			action = protection.ChangeMark
		} else if n.InvalidationPending == "" {
			action = protection.ClearEvent
		}
		changes = append(changes, markChange{action, m, n})
	}
	for _, m := range b.Claims {
		if a.Index(m.UID) < 0 {
			changes = append(changes, markChange{action: protection.AddMark, after: m})
		}
	}
	return changes
}

// A subset may remove listeners/backends, never replace a target or its port.
func reducesRules(old, next incus.Rules) bool {
	for _, b := range next.Backends {
		if !slices.Contains(old.Backends, b) {
			return false
		}
	}
	for _, p := range next.Ports {
		if !slices.ContainsFunc(old.Ports, func(o api.NetworkLoadBalancerPort) bool {
			return o.Protocol == p.Protocol && o.ListenPort == p.ListenPort && o.Description == p.Description && slices.Equal(o.TargetBackend, p.TargetBackend)
		}) {
			return false
		}
	}
	return true
}

func requireAction(f protection.Facts, a protection.Action) error {
	if d := f.Decide(a); !d.Allowed() {
		return fmt.Errorf("%w: %s", incus.ErrConflict, d.Missing)
	}
	return nil
}

// Called only with fresh, complete lists and one matching Dispatching record.
func (r *reconcileView) authorizeDispatch(ctx context.Context, s operationSubject, m mutation, cs claimSet, services []core.Service) error {
	old, next, resolved := m.old, m.next, m.resolved
	ip := old.VIP
	f := protection.Facts{
		Owner:      protection.Seen(old.Owner.DeploymentUID == r.DeploymentUID && next.Owner.DeploymentUID == r.DeploymentUID),
		Rules:      protection.Seen(!old.Exists || old.RulesKnown),
		Subject:    protection.Seen(s.object().GetUID() != "" && len(s.object().GetFinalizers()) != 0),
		Inventory:  protection.Seen(!r.incompleteView && r.inventoryErr == nil && cs != nil),
		Pending:    protection.Seen(len(r.operations[ip]) > 0 || r.Store.Unresolved(ip)),
		User:       protection.Seen(old.Owner.UID != ""),
		Forwarding: protection.Seen(!incus.EqualRules(old.Rules, incus.Rules{})),
		Events:     protection.Seen(slices.ContainsFunc(old.Claims, func(m incus.Mark) bool { return m.UID != resolved && m.InvalidationPending != "" })),
	}
	for _, change := range m.marks {
		if err := r.authorizeMark(ctx, f, s, old, change, cs, services, resolved); err != nil {
			return err
		}
	}
	if old.Owner != next.Owner && old.Owner.UID != "" {
		if s.service == nil || old.Owner != r.serviceOwner(s.service) || next.Owner.UID != "" {
			return incus.ErrConflict
		}
		if err := r.verifyOthers(cs, old, ""); err != nil {
			return err
		}
		if err := requireAction(f, protection.Detach); err != nil {
			return err
		}
	}
	if !next.Exists {
		if !old.Exists || old.Unmarked() || !incus.EqualRules(next.Rules, incus.Rules{}) {
			return incus.ErrConflict
		}
		if err := r.verifyOthers(cs, old, resolved); err != nil {
			return err
		}
		// A service exiting this very transaction may still have the old binding.
		f.User = protection.Seen(next.Owner.UID != "" || slices.ContainsFunc(services, func(svc core.Service) bool { return r.serviceOwner(&svc) != old.Owner && r.userEvidence(&svc, ip) }))
		f.OtherDuties = protection.Seen(len(next.Claims) > 0)
		return requireAction(f, protection.Delete)
	}
	takeover := old.Owner != next.Owner && next.Owner.UID != ""
	forward := !reducesRules(old.Rules, next.Rules)
	if takeover || forward {
		if s.service == nil {
			return incus.ErrConflict
		}
		sourceErr := r.checkServiceSource(ctx, s.service, s.binding, old, cs, services)
		f.Source = protection.Seen(next.Owner == r.serviceOwner(s.service) && sourceErr == nil)
		if sourceErr != nil {
			return sourceErr
		}
		if takeover {
			if forward {
				return incus.ErrConflict
			}
			return requireAction(f, protection.TakeOver)
		}
		// A pending interruption affects only its own endpoint.
		f.Events = protection.Seen(slices.ContainsFunc(next.Claims, func(m incus.Mark) bool {
			if m.InvalidationPending == "" {
				return false
			}
			c := cs.uid(m.UID)
			return c == nil || hasEndpoint(c, next.Rules)
		}))
		return requireAction(f, protection.Forward)
	}
	return nil
}

// The expected location is the preimage, including the original generation.
// Never infer permission to edit an existing member solely from its UID.
func (r *reconcileView) verifyLocation(ctx context.Context, c *claim, ip netip.Addr, generation int64) error {
	if c == nil || !r.scope(c) || !r.protectionAddress(c, ip) {
		return incus.ErrConflict
	}
	if c.Spec.ReleasePolicy != lbapi.ReleasePolicyExplicit {
		return nil
	}
	if !r.identified(c) {
		return incus.ErrConflict
	}
	locations, err := r.locations(ctx, c)
	if err != nil {
		return err
	}
	if generation == 0 && len(locations) == 0 || generation > 0 && len(locations) == 1 && locations[ip] == generation {
		return nil
	}
	return incus.ErrConflict
}

func (r *reconcileView) authorizeMark(ctx context.Context, f protection.Facts, s operationSubject, old incus.Snapshot, change markChange, cs claimSet, services []core.Service, resolved string) error {
	a, b := change.before, change.after
	uid := a.UID
	if uid == "" {
		uid = b.UID
	}
	c := cs.uid(uid)
	actor := s.claim != nil && string(s.claim.UID) == uid
	ip := old.VIP
	if change.action == protection.RecordEvent {
		f.TargetMark = protection.Seen(a.UID != "" && (a.InvalidationPending != "Confirmed" || b.InvalidationPending == "Confirmed"))
		return requireAction(f, change.action)
	}
	if err := r.verifyLocation(ctx, c, ip, a.Generation); err != nil {
		return errors.Join(incus.ErrConflict, err)
	}
	f.Location = protection.Present
	validOld := a.UID == "" || r.validProtection(c, ip, a.Generation)
	switch change.action {
	case protection.RemoveMark:
		if err := r.verifyOthers(cs, old, uid); err != nil {
			return err
		}
		cleanup := releaseStarted(c) || c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && (c.DeletionTimestamp != nil || address(c.Spec.VIP) != ip)
		f.TargetMark = protection.Seen(validOld && actor && resolved == uid && cleanup)
	case protection.ClearEvent:
		acknowledged := c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete || c.Spec.Intent == lbapi.IntentReserve && requestFacts(c).History == protection.Invalidated && a.Generation == protectionGeneration(c)
		f.TargetMark = protection.Seen(validOld && actor && resolved == uid && acknowledged)
	case protection.AddMark, protection.ChangeMark:
		if !validOld || b.Generation <= a.Generation || !r.validProtection(c, ip, b.Generation) || c.Spec.Intent == lbapi.IntentRelease || a.InvalidationPending != "" {
			return incus.ErrConflict
		}
		// A supplementary mark is allowed only for a previously confirmed stop.
		state := requestFacts(c).Derive()
		supplement := a.UID == "" && b.InvalidationPending != "" && state.History == protection.Confirmed && b.Generation == protectionGeneration(c)
		f.TargetMark = protection.Seen(actor || supplement)
		first := needsQualification(c, ip, b.Generation)
		if first {
			if !actor || c.DeletionTimestamp != nil {
				return incus.ErrConflict
			}
			if a.UID == "" {
				if err := r.checkApplicants(ctx, old, cs, nil, c, services); err != nil {
					return err
				}
			}
			if _, err := r.qualifyReserve(ctx, c, old, services, false); err != nil {
				return err
			}
		}
		f.Source = protection.Seen(first || c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete || state.Duty == protection.Held)
	}
	return requireAction(f, change.action)
}
