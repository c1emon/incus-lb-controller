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
	"k8s.io/apimachinery/pkg/util/uuid"
)

func planOperation(s operationSubject, a, b incus.Snapshot) lbapi.Operation {
	obj := s.object()
	op := lbapi.Operation{ID: string(uuid.NewUUID()), Phase: "Prepared", SourceVersion: obj.GetResourceVersion(), Generation: obj.GetGeneration(), Method: "PUT", Action: "Protection", OriginalOwner: a.Owner.UID, TargetOwner: b.Owner.UID, Postcondition: "VerifyProtection"}
	if s.claim != nil {
		op.RequestID = s.claim.Spec.RequestID
		if sameRound(s.claim) {
			f := requestFacts(s.claim)
			op.Generation = f.Reserve.Generation
			if f.Releasing {
				op.Generation = f.ReleaseKey.Generation
			}
		}
	}
	switch {
	case !b.Exists:
		op.Method, op.Action, op.Postcondition = "DELETE", "Delete", "Absent"
	case !a.Exists:
		op.Method, op.Action, op.Postcondition = "POST", "Reserve", "Occupied"
	case a.Owner != b.Owner:
		op.Action, op.Postcondition = "ChangeUser", "VerifyUser"
	case !incus.EqualRules(a.Rules, b.Rules):
		op.Action, op.Postcondition = "Forwarding", "RecomputeRules"
	}
	for _, m := range a.Claims {
		if i := b.Index(m.UID); i < 0 || b.Claims[i] != m {
			op.Marks = append(op.Marks, lbapi.Marker{UID: m.UID, Generation: m.Generation})
		}
	}
	for _, m := range b.Claims {
		if i := a.Index(m.UID); i < 0 || a.Claims[i].Generation != m.Generation {
			op.Marks = append(op.Marks, lbapi.Marker{UID: m.UID, Generation: m.Generation})
		}
	}
	for _, p := range b.Rules.Ports {
		op.Listeners = append(op.Listeners, p.Protocol+"/"+p.ListenPort)
	}
	return op
}

func (r *reconcileView) checkDispatch(ctx context.Context, s operationSubject, old, next incus.Snapshot, id string, qualify bool) error {
	ip := old.VIP
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.CheckAdmission != nil {
		if err := r.CheckAdmission(ctx); err != nil {
			return err
		}
	}
	cs, e := r.listClaims(ctx)
	if e != nil {
		return e
	}
	services, e := r.services(ctx)
	if e != nil {
		return e
	}
	if !stableClaims(r.claims, cs.forScope(r.Reconciler), s, ip) {
		return incus.ErrConflict
	}
	set, e := r.inventory(cs, services)
	if e != nil {
		return e
	}
	if len(set[ip]) != 1 {
		return incus.ErrUncertain
	}
	current := set[ip][0]
	p := current.record
	if p.EmergencyStop != nil || p.Operation == nil || p.Operation.ID != id || p.Operation.Phase != "Dispatching" || current.object.GetUID() != s.object().GetUID() || current.object.GetResourceVersion() != s.object().GetResourceVersion() {
		return incus.ErrConflict
	}
	if qualify && s.claim == nil {
		return incus.ErrConflict
	}
	if qualify && old.Index(string(s.claim.UID)) < 0 || s.service != nil && old.Owner.UID == "" && p.Operation.TargetOwner != "" {
		if err := r.checkApplicants(ctx, old, cs, s.service, s.claim, services); err != nil {
			return err
		}
	}
	// Membership changes require the same proof regardless of who owns the checkpoint.
	for _, mark := range next.Claims {
		if old.Index(mark.UID) >= 0 {
			continue
		}
		if err := r.verifyNewMark(ctx, cs.uid(mark.UID)); err != nil {
			return err
		}
	}
	if qualify {
		if err := r.qualifyReserve(ctx, s.claim, old, services, false); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (r *reconcileView) commit(ctx context.Context, old, next incus.Snapshot, uid string, c *claim) error {
	return r.execute(ctx, old, next, writeOptions{resolved: uid, claim: c})
}

type writeOptions struct {
	resolved string
	claim    *claim
	qualify  bool
	sent     *bool
}

func (r *reconcileView) execute(ctx context.Context, old, next incus.Snapshot, opts writeOptions) error {
	uid, c, sent := opts.resolved, opts.claim, opts.sent
	ip := old.VIP
	if r.unresolved(ip) || r.incompleteView {
		return incus.ErrUncertain
	}
	if old.Exists == next.Exists && old.Owner == next.Owner && slices.Equal(old.Claims, next.Claims) && incus.EqualRules(old.Rules, next.Rules) {
		return nil
	}
	owner := old.Owner
	if owner.UID == "" {
		owner = next.Owner
	}
	s, err := r.subject(ctx, c, owner, ip)
	if err != nil {
		return err
	}
	active := r.active
	if c == nil && active != nil && active.UID == s.service.UID && active.ResourceVersion != s.service.ResourceVersion {
		return incus.ErrConflict
	}
	if err := r.authorizeMutation(s, old, next, uid); err != nil {
		return err
	}
	op := planOperation(s, old, next)
	prepared, err := r.prepare(ctx, s, ip, op)
	if err != nil {
		return err
	}
	r.disputed[ip] = true
	sending, err := r.advance(ctx, prepared, ip, op.ID, "Prepared", "Dispatching", "")
	if err != nil {
		r.cancelUnsent(ctx, prepared, ip, op.ID)
		return err
	}
	err = r.checkDispatch(ctx, sending, old, next, op.ID, opts.qualify)
	outcome := incus.Unsent
	if err == nil {
		if sent != nil {
			*sent = true
		}
		err = r.Store.Commit(ctx, old, next, uid)
		outcome = incus.MutationOutcome(err)
	}
	if outcome == incus.Indeterminate {
		return errors.Join(err, fmt.Errorf("%w: %s %s subject %s operation %s Dispatching lacks termination evidence", incus.ErrUncertain, op.Method, ip, s.object().GetUID(), op.ID))
	}
	settled, e := r.advance(ctx, sending, ip, op.ID, "Dispatching", "Settled", outcome)
	if e != nil {
		key := terminalIdentity(sending.records()[ip.String()])
		r.remember(key, outcome)
		// A concurrent intent change invalidates this pass, but does not
		// invalidate terminal evidence for the exact operation we sent.
		live, readErr := sending.reload(ctx, r)
		if readErr != nil {
			return errors.Join(err, e, readErr)
		}
		_, retryErr := r.advance(ctx, live, ip, op.ID, "Dispatching", "Settled", outcome)
		if retryErr == nil {
			delete(r.terminal, key)
		}
		return errors.Join(err, e, retryErr)
	}
	if err != nil && outcome == incus.Succeeded {
		return err
	}
	if err != nil {
		if _, e = r.Store.ReadVIP(ctx, r.DeploymentUID, ip); e != nil {
			return errors.Join(err, e)
		}
	}
	// A nil Commit includes the store's verified post-write read.
	clean, e := r.advance(ctx, settled, ip, op.ID, "Settled", "", "")
	if e != nil {
		return errors.Join(err, e)
	}
	delete(r.disputed, ip)
	if c != nil {
		c.ResourceVersion = clean.claim.ResourceVersion
	} else if active != nil && active.UID == clean.service.UID {
		active.ResourceVersion = clean.service.ResourceVersion
		active.Annotations[lbapi.BindingAnnotation] = clean.service.Annotations[lbapi.BindingAnnotation]
	}
	return err
}

// Recheck other participants as well as the checkpoint holder. A new
// reservation or a concurrent release invalidates the original decision.
func stableClaims(before, after claimSet, subject operationSubject, ip netip.Addr) bool {
	for _, set := range []claimSet{before, after} {
		for name, c := range set {
			if subject.claim != nil && subject.claim.UID == c.UID || address(c.Spec.VIP) != ip && !responsible(c, ip) {
				continue
			}
			a, b := before[name], after[name]
			if a == nil || b == nil || a.UID != b.UID || a.ResourceVersion != b.ResourceVersion {
				return false
			}
		}
	}
	return true
}

// Verify the concrete transition after resolving its protected holder.
// access and checkOthers establish compatibility before reaching this gate.
func (r *reconcileView) authorizeMutation(s operationSubject, old, next incus.Snapshot, resolved string) error {
	if old.VIP != next.VIP || old.Owner.DeploymentUID != r.DeploymentUID || next.Owner.DeploymentUID != r.DeploymentUID {
		return incus.ErrConflict
	}
	facts := protection.Facts{Owner: protection.Present, Subject: protection.Present, Inventory: protection.Present, Pending: protection.Absent,
		User: protection.Absent, Events: protection.Absent, Forwarding: protection.Absent, OtherDuties: protection.Absent}
	if r.incompleteView || r.inventoryErr != nil {
		facts.Inventory = protection.Unreadable
	}
	if r.unresolved(old.VIP) {
		facts.Pending = protection.Present
	}
	if !old.Exists || old.RulesKnown {
		facts.Rules = protection.Present
	}
	if !incus.EqualRules(old.Rules, incus.Rules{}) {
		facts.Forwarding = protection.Present
	}
	if old.Owner.UID != "" {
		facts.User = protection.Present
	}
	for _, m := range old.Claims {
		if m.UID == resolved && s.claim != nil && string(s.claim.UID) == resolved && r.validProtection(s.claim, old.VIP, m.Generation) {
			facts.TargetMark = protection.Present
			continue
		}
		if next.Index(m.UID) < 0 {
			return incus.ErrConflict
		}
		if m.InvalidationPending != "" {
			facts.Events = protection.Present
		}
	}
	require := func(a protection.Action) error {
		if d := facts.Decide(a); !d.Allowed() {
			return fmt.Errorf("%w: %s for %s", incus.ErrConflict, d.Missing, old.VIP)
		}
		return nil
	}
	if resolved != "" && next.Index(resolved) < 0 {
		if err := require(protection.RemoveMark); err != nil {
			return err
		}
	}
	if old.Owner.UID != "" && old.Owner != next.Owner {
		if s.service == nil || r.serviceOwner(s.service) != old.Owner || next.Owner.UID != "" {
			return incus.ErrConflict
		}
		if err := require(protection.Detach); err != nil {
			return err
		}
		facts.User = protection.Absent
	}
	if !next.Exists {
		if len(next.Claims) > 0 || next.Owner.UID != "" {
			facts.OtherDuties = protection.Present
		}
		return require(protection.Delete)
	}
	if next.Owner.UID != "" && old.Owner != next.Owner {
		if s.service != nil && r.serviceOwner(s.service) == next.Owner {
			facts.Source = protection.Present
		}
		facts.Competition = protection.Absent // access checked all eligible sources
		return require(protection.TakeOver)
	}
	return nil
}

// This executor has not called Incus. Never cancel a different attempt.
func (r *reconcileView) cancelUnsent(ctx context.Context, s operationSubject, ip netip.Addr, id string) {
	key := terminalIdentity(s.records()[ip.String()])
	r.remember(key, incus.Unsent)
	live, err := s.reload(ctx, r)
	if err != nil {
		return
	}
	p := live.records()[ip.String()]
	if p.Operation == nil || p.Operation.ID != id || p.EmergencyStop != nil {
		return
	}
	switch p.Operation.Phase {
	case "Prepared":
		_, err = r.advance(ctx, live, ip, id, "Prepared", "", "")
	case "Dispatching":
		_, err = r.advance(ctx, live, ip, id, "Dispatching", "Settled", incus.Unsent)
	case "Settled":
		if p.Operation.Outcome != "Unsent" {
			return
		}
	default:
		return
	}
	if err == nil {
		delete(r.terminal, key)
		delete(r.disputed, ip)
	}
}
