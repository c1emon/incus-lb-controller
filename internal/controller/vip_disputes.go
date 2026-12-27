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

// Severity is monotone within a view. Supplementary GETs and incomplete
// lists contribute only negative evidence, never records for resume().
type operationRisk uint8

const (
	noDispute operationRisk = iota
	blocksProgress
	mayAffectForwarding
)

func pendingRisk(p lbapi.Pending) operationRisk {
	op := p.Operation
	if p.EmergencyStop == nil && op != nil {
		if op.Phase == "Prepared" && op.Outcome == "" || op.Phase == "Settled" && (op.Outcome == "Unsent" || op.Outcome == "Rejected") {
			return blocksProgress
		}
	}
	return mayAffectForwarding
}

func inventoryRisk(entries []heldOperation) operationRisk {
	var risk operationRisk
	for _, h := range entries {
		risk = max(risk, pendingRisk(h.record))
	}
	return risk
}

func (r *reconcileView) dispute(ip netip.Addr) operationRisk {
	if r.openWrites[ip] || r.inventoryErr != nil || r.Store.Unresolved(ip) {
		return mayAffectForwarding
	}
	return max(r.disputed[ip], inventoryRisk(r.operations[ip]))
}

func (r *reconcileView) unresolved(ip netip.Addr) bool {
	return r.dispute(ip) != noDispute
}

// Negative evidence survives cancellation of the current send. Only its
// exact dispatch record can be discounted, never an emergency on it.
func (r *reconcileView) observeOperations(claims claimSet, services []core.Service, own terminalKey) (operationSet, error) {
	set, err := r.inventory(claims, services)
	if err != nil {
		r.inventoryErr = errors.Join(r.inventoryErr, err)
	}
	for ip, entries := range set {
		for _, h := range entries {
			p := h.record
			if own.revision != "" && p.EmergencyStop != nil && !p.EmergencyStop.Prior && p.UID == string(h.object.GetUID()) && stopIdentity(p) == own {
				// Discount only our own append, never a concurrent operation.
				p.EmergencyStop = nil
				if p.Operation == nil {
					continue
				}
			}
			if p.EmergencyStop == nil && p.Operation != nil && p.Operation.Phase == "Dispatching" && p.UID == string(h.object.GetUID()) && terminalIdentity(p) == own {
				continue
			}
			r.disputed[ip] = max(r.disputed[ip], pendingRisk(p))
		}
	}
	return set, err
}

func (r *reconcileView) recoverDisputes(ctx context.Context, all claimSet) error {
	services, e := r.serviceInventory(ctx)
	r.operations, r.inventoryErr = r.inventory(all, services)
	if e != nil || all == nil {
		return e
	}
	if len(r.terminal) != 0 {
		r.versions = make(map[string]string)
		for _, c := range all {
			r.versions[string(c.UID)] = c.ResourceVersion
		}
		for i := range services {
			r.versions[string(services[i].UID)] = services[i].ResourceVersion
		}
	}
	_, e = r.Store.Reservations(ctx, r.DeploymentUID)
	return e
}

func (r *reconcileView) resume(ctx context.Context) bool {
	// Absence is inconclusive while a timed-out CAS can still land on
	// the inventoried version. Once that version moves, only an exact
	// operation or stop revision below can keep the proof alive.
	previous := r.terminal
	r.terminal = nil
	for key, proof := range previous {
		if proof.casVersion != "" && r.versions[key.subject.UID] == proof.casVersion {
			r.remember(key, proof)
		}
	}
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

// Term-local evidence is tied to one exact operation or stop revision.
// A Claim may have stopped a VIP with an active Service owner.
type terminalProof struct {
	outcome    incus.Outcome
	owner      incus.ServiceOwner
	casVersion string
}

func (r *reconcileView) remember(key terminalKey, proof terminalProof) {
	if r.terminal == nil {
		r.terminal = map[terminalKey]terminalProof{}
	}
	r.terminal[key] = proof
}

func (r *reconcileView) retrySettlement(ctx context.Context, ip netip.Addr, h heldOperation, key terminalKey, proof terminalProof) error {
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
		if err := r.verifyStop(ctx, ip, proof.owner); err != nil {
			return err
		}
		_, err = r.saveStop(ctx, live, ip, *h.record.EmergencyStop, true)
		return err
	}
	_, err = r.advance(ctx, live, ip, key.id, "Dispatching", "Settled", proof.outcome)
	return err
}
