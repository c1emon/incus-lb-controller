package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

func (r *reconcileView) unresolved(a netip.Addr) bool {
	return len(r.operations[a]) != 0 || r.inventoryErr != nil || r.disputed[a] || r.Store.Unresolved(a)
}

// Partial reads can add blockers, never establish permission to resume.
func (r *reconcileView) observeStopRisk(ip netip.Addr, claims claimSet, services []core.Service) {
	set, err := r.inventory(claims, services)
	if err != nil {
		r.inventoryErr = errors.Join(r.inventoryErr, err)
	}
	if hasForwardingRisk(set[ip]) {
		r.disputed[ip] = true
	}
}

func (r *reconcileView) forwardingRisk(ip netip.Addr) bool {
	if r.inventoryErr != nil || r.disputed[ip] || r.Store.Unresolved(ip) {
		return true
	}
	return hasForwardingRisk(r.operations[ip])
}

func hasForwardingRisk(entries []heldOperation) bool {
	for _, h := range entries {
		if h.record == (lbapi.Pending{}) || risk(h.record) {
			return true
		}
	}
	return false
}

func (r *reconcileView) recoverDisputes(ctx context.Context, all claimSet) error {
	services, e := r.serviceInventory(ctx)
	r.operations, r.inventoryErr = r.inventory(all, services)
	if e != nil || all == nil {
		return e
	}
	_, e = r.Store.Reservations(ctx, r.DeploymentUID)
	return e
}

func (r *reconcileView) resume(ctx context.Context) bool {
	// Only evidence still tied to a live attempt survives a complete inventory.
	previous := r.terminal
	r.terminal = nil
	changed := false
	for ip, entries := range r.operations {
		for _, held := range entries {
			p := held.record
			if p == (lbapi.Pending{}) {
				ctrl.LoggerFrom(ctx).Error(incus.ErrConflict, "unsupported binding blocks VIP", "vip", ip.String(), "subject", held.object.GetUID())
				continue
			}
			if p.DeploymentUID != r.DeploymentUID || !r.allowedAddress(ip) {
				continue
			}
			if stop := p.EmergencyStop; stop != nil {
				key := stopIdentity(p)
				if outcome, ok := previous[key]; ok && !stop.Prior {
					if err := r.retrySettlement(ctx, ip, held, key, outcome); err != nil {
						r.remember(key, outcome)
						ctrl.LoggerFrom(ctx).Error(err, "cannot acknowledge emergency stop", "vip", ip.String())
					} else {
						changed = true
					}
				} else {
					ctrl.LoggerFrom(ctx).Error(incus.ErrUncertain, "verify all emergency attempts and rollback", "subject", p.UID, "vip", ip.String(), "batch", p.EmergencyStop.Batch, "revision", p.EmergencyStop.Revision)
				}
			}
			op := p.Operation
			if op == nil {
				continue
			}
			key := terminalIdentity(p)
			if op.Phase == "Dispatching" {
				if outcome, ok := previous[key]; ok {
					if err := r.retrySettlement(ctx, ip, held, key, outcome); err == nil {
						changed = true
					} else {
						r.remember(key, outcome)
						ctrl.LoggerFrom(ctx).Error(err, "cannot settle operation", "vip", ip.String())
					}
					continue
				}
				ctrl.LoggerFrom(ctx).Error(incus.ErrUncertain, "missing termination and rollback evidence", "subject", p.UID, "vip", ip.String(), "operation", op.ID, "phase", op.Phase)
				continue
			}
			if e := r.resumeOne(ctx, ip, held); e != nil {
				ctrl.LoggerFrom(ctx).Error(e, "cannot resume VIP operation", "subject", p.UID, "vip", ip.String(), "operation", op.ID, "phase", op.Phase)
				continue
			}
			changed = true
		}
	}
	return changed
}

func (r *reconcileView) resumeOne(ctx context.Context, ip netip.Addr, h heldOperation) error {
	p := h.record
	op := p.Operation
	if p.UID != string(h.object.GetUID()) || op.SourceVersion == "" || op.Action == "" || op.Postcondition == "" || (op.Method != "POST" && op.Method != "PUT" && op.Method != "DELETE") {
		return errors.New("invalid operation identity")
	}
	var c *claim
	var owner incus.ServiceOwner
	switch obj := h.object.(type) {
	case *claim:
		c = obj
	case *core.Service:
		owner = r.serviceOwner(obj)
	}
	s, e := r.subject(ctx, c, owner, ip)
	if e != nil {
		return e
	}
	if s.object().GetResourceVersion() != h.object.GetResourceVersion() {
		return incus.ErrConflict
	}
	switch op.Phase {
	case "Prepared":
		if op.Outcome != "" {
			return incus.ErrConflict
		}
	case "Settled":
		actual, err := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
		if err != nil {
			return err
		}
		if actual.VIP != ip || actual.Exists && (!actual.RulesKnown || actual.Owner.DeploymentUID != r.DeploymentUID) {
			return fmt.Errorf("unverified actual state for %s", ip)
		}
	default:
		return incus.ErrUncertain
	}
	// No replay. The next view re-evaluates the latest intent even if the
	// observed result of a terminated call no longer matches the old plan.
	_, e = r.advance(ctx, s, ip, op.ID, op.Phase, "", "")
	return e
}

func pendingMethod(m map[string]lbapi.Pending, ip netip.Addr) string {
	if op := m[ip.String()].Operation; op != nil {
		return op.Method
	}
	return ""
}

type terminalKey struct {
	subject             lbapi.Pending
	id, batch, revision string
}

func terminalIdentity(p lbapi.Pending) terminalKey {
	id := p.Operation.ID
	p.Operation, p.EmergencyStop = nil, nil
	return terminalKey{subject: p, id: id}
}

func stopIdentity(p lbapi.Pending) terminalKey {
	e := p.EmergencyStop
	p.Operation, p.EmergencyStop = nil, nil
	return terminalKey{subject: p, batch: e.Batch, revision: e.Revision}
}

func (r *reconcileView) remember(key terminalKey, outcome incus.Outcome) {
	if r.terminal == nil {
		r.terminal = map[terminalKey]incus.Outcome{}
	}
	r.terminal[key] = outcome
}
func (r *reconcileView) retrySettlement(ctx context.Context, ip netip.Addr, h heldOperation, key terminalKey, outcome incus.Outcome) error {
	var s operationSubject
	switch obj := h.object.(type) {
	case *claim:
		s.claim = obj
	case *core.Service:
		s.service = obj
	default:
		return incus.ErrConflict
	}
	live, err := s.reload(ctx, r)
	if err != nil {
		return err
	}
	if key.subject != r.pendingFor(live, ip) {
		return incus.ErrConflict
	}
	if key.batch != "" {
		actual, e := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
		if e != nil {
			return e
		}
		if actual.VIP != ip || actual.Exists && (!actual.RulesKnown || actual.Owner.DeploymentUID != r.DeploymentUID || live.service != nil && actual.Owner != r.serviceOwner(live.service) || live.claim != nil && actual.Owner.UID != "") {
			return incus.ErrConflict
		}
		_, err = r.saveStop(ctx, live, ip, *h.record.EmergencyStop, true)
		return err
	}
	_, err = r.advance(ctx, live, ip, key.id, "Dispatching", "Settled", outcome)
	return err
}
