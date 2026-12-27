package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"k8s.io/apimachinery/pkg/util/uuid"
)

func (m mutation) operation(s operationSubject) lbapi.Operation {
	a, b := m.old, m.next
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
	for _, delta := range m.marks {
		if delta.before.UID != "" {
			op.Marks = append(op.Marks, lbapi.Marker{UID: delta.before.UID, Generation: delta.before.Generation})
		}
		if delta.after.UID != "" && delta.after.Generation != delta.before.Generation {
			op.Marks = append(op.Marks, lbapi.Marker{UID: delta.after.UID, Generation: delta.after.Generation})
		}
	}
	for _, p := range b.Rules.Ports {
		op.Listeners = append(op.Listeners, p.Protocol+"/"+p.ListenPort)
	}
	return op
}

func (r *reconcileView) checkDispatch(ctx context.Context, s operationSubject, change mutation, id string) error {
	ip := change.old.VIP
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
	if err := r.authorizeDispatch(ctx, s, change, cs, services); err != nil {
		return err
	}
	return ctx.Err()
}

func (r *reconcileView) commit(ctx context.Context, old, next incus.Snapshot, c *claim) error {
	_, err := r.execute(ctx, newMutation(old, next), c)
	return err
}

// A caller may switch to emergency reduction only if no send was attempted.
func (r *reconcileView) execute(ctx context.Context, change mutation, c *claim) (sent bool, failure error) {
	old, next := change.old, change.next
	ip := old.VIP
	if r.unresolved(ip) || r.incompleteView {
		return sent, incus.ErrUncertain
	}
	if old.Exists == next.Exists && old.Owner == next.Owner && slices.Equal(old.Claims, next.Claims) && incus.EqualRules(old.Rules, next.Rules) {
		return sent, nil
	}
	owner := old.Owner
	if owner.UID == "" {
		owner = next.Owner
	}
	s, err := r.subject(ctx, c, owner, ip)
	if err != nil {
		return sent, err
	}
	active := r.active
	if c == nil && active != nil && active.UID == s.service.UID && active.ResourceVersion != s.service.ResourceVersion {
		return sent, incus.ErrConflict
	}
	if old.VIP != next.VIP || old.Owner.DeploymentUID != r.DeploymentUID || next.Owner.DeploymentUID != r.DeploymentUID || old.Exists && !old.RulesKnown {
		return sent, incus.ErrConflict
	}
	op := change.operation(s)
	prepared, err := r.prepare(ctx, s, ip, op)
	if err != nil {
		return sent, err
	}
	r.disputed[ip] = mayAffectForwarding
	sending, err := r.advance(ctx, prepared, ip, op.ID, "Prepared", "Dispatching", "")
	if err != nil {
		r.cancelUnsent(ctx, prepared, ip, op.ID)
		return sent, err
	}
	err = r.checkDispatch(ctx, sending, change, op.ID)
	outcome := incus.Unsent
	if err == nil {
		sent = true
		err = r.Store.Commit(ctx, old, next, change.resolved)
		outcome = incus.MutationOutcome(err)
	}
	if outcome == incus.Indeterminate {
		return sent, errors.Join(err, fmt.Errorf("%w: %s %s subject %s operation %s Dispatching lacks termination evidence", incus.ErrUncertain, op.Method, ip, s.object().GetUID(), op.ID))
	}
	settled, e := r.advance(ctx, sending, ip, op.ID, "Dispatching", "Settled", outcome)
	if e != nil {
		key := terminalIdentity(sending.records()[ip.String()])
		r.remember(key, terminalProof{outcome: outcome})
		// A concurrent intent change invalidates this pass, but does not
		// invalidate terminal evidence for the exact operation we sent.
		live, readErr := sending.reload(ctx, r)
		if readErr != nil {
			return sent, errors.Join(err, e, readErr)
		}
		_, retryErr := r.advance(ctx, live, ip, op.ID, "Dispatching", "Settled", outcome)
		if retryErr == nil {
			delete(r.terminal, key)
		}
		return sent, errors.Join(err, e, retryErr)
	}
	if err != nil && outcome == incus.Succeeded {
		return sent, err
	}
	if err != nil {
		if _, e = r.Store.ReadVIP(ctx, r.DeploymentUID, ip); e != nil {
			return sent, errors.Join(err, e)
		}
	}
	// A nil Commit includes the store's verified post-write read.
	clean, e := r.advance(ctx, settled, ip, op.ID, "Settled", "", "")
	if e != nil {
		return sent, errors.Join(err, e)
	}
	delete(r.disputed, ip)
	if c != nil {
		c.ResourceVersion = clean.claim.ResourceVersion
	} else if active != nil && active.UID == clean.service.UID {
		active.ResourceVersion = clean.service.ResourceVersion
		active.Annotations[lbapi.BindingAnnotation] = clean.service.Annotations[lbapi.BindingAnnotation]
	}
	return sent, err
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

// This executor has not called Incus. Never cancel a different attempt.
func (r *reconcileView) cancelUnsent(ctx context.Context, s operationSubject, ip netip.Addr, id string) {
	key := terminalIdentity(s.records()[ip.String()])
	r.remember(key, terminalProof{outcome: incus.Unsent})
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
