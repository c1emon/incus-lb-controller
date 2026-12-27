package controller

import (
	"context"
	"errors"
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	ctrl "sigs.k8s.io/controller-runtime"
)

func appendStop(prior *lbapi.EmergencyStop) lbapi.EmergencyStop {
	now := metav1.Now().Rfc3339Copy()
	e := lbapi.EmergencyStop{Batch: string(uuid.NewUUID()), Revision: string(uuid.NewUUID()), First: now, Last: now}
	if prior != nil {
		e.Batch = prior.Batch
		e.First = prior.First
		e.Prior = true
	}
	return e
}

func (r *reconcileView) saveStop(ctx context.Context, s operationSubject, ip netip.Addr, e lbapi.EmergencyStop, clear bool) (operationSubject, error) {
	p, ok := s.records()[ip.String()]
	identity := r.pendingFor(s, ip)
	if !ok {
		p = identity
	}
	bare := p
	bare.Operation, bare.EmergencyStop = nil, nil
	if bare != identity || e.Batch == "" || e.Revision == "" {
		return s, incus.ErrConflict
	}
	if clear {
		if p.EmergencyStop == nil || p.EmergencyStop.Batch != e.Batch || p.EmergencyStop.Revision != e.Revision || p.EmergencyStop.Prior {
			return s, incus.ErrConflict
		}
		p.EmergencyStop = nil
	} else {
		if prev := p.EmergencyStop; prev != nil {
			if prev.Revision == e.Revision && prev.Batch == e.Batch {
				return s, nil
			}
			e.Batch, e.First, e.Prior = prev.Batch, prev.First, true
		}
		p.EmergencyStop = &e
	}
	return r.saveRecord(ctx, s, p, false)
}

type stopSubject struct {
	VIP       netip.Addr
	Owner     incus.ServiceOwner
	ClaimUID  types.UID
	ClaimName string
}

type pendingStop struct {
	stop    lbapi.EmergencyStop
	outcome incus.Outcome
}

// An ordinary Claim may have moved since the stop. Its original UID
// and deployment finalizer still own the negative evidence for this VIP.
// This grants no rights to dispatch, settle or act on the new target.
func (r *reconcileView) stopHolder(ctx context.Context, res stopSubject) (operationSubject, error) {
	if res.ClaimUID == "" && res.ClaimName == "" {
		return r.serviceSubject(ctx, res.Owner, res.VIP, true)
	}
	if res.ClaimUID == "" || res.ClaimName == "" || res.Owner.DeploymentUID != r.DeploymentUID || !r.allowedAddress(res.VIP) {
		return operationSubject{}, incus.ErrConflict
	}
	ref := &claim{ObjectMeta: metav1.ObjectMeta{Name: res.ClaimName, UID: res.ClaimUID}}
	s, err := (operationSubject{claim: ref}).reload(ctx, r)
	if err != nil {
		return s, err
	}
	c := s.claim
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete {
		if len(c.Finalizers) != 1 || c.Finalizers[0] != r.marker() {
			return operationSubject{}, incus.ErrConflict
		}
		return s, nil
	}
	return r.claimSubject(c, res.VIP)
}

// Appending negative evidence needs only the original protected object.
// A conflict may rebase an append, never an acknowledgement or a send right.
func (r *reconcileView) checkpointStop(ctx context.Context, res stopSubject, e lbapi.EmergencyStop) (operationSubject, string, error) {
	for attempt := 0; ; attempt++ {
		s, err := r.stopHolder(ctx, res)
		if err != nil {
			return s, "", err
		}
		if p, ok := s.records()[res.VIP.String()]; ok {
			r.disputed[res.VIP] = max(r.disputed[res.VIP], pendingRisk(p))
		}
		saved, err := r.saveStop(ctx, s, res.VIP, e, false)
		if !apierrors.IsConflict(err) || attempt >= 2 {
			return saved, s.object().GetResourceVersion(), err
		}
	}
}

func (r *reconcileView) flushStops(ctx context.Context) bool {
	changed := false
	for res, pending := range r.pendingStops {
		if saved, _, e := r.checkpointStop(ctx, res, pending.stop); e == nil {
			p := saved.records()[res.VIP.String()]
			if pending.outcome != "" && !p.EmergencyStop.Prior {
				r.remember(stopIdentity(p), terminalProof{outcome: pending.outcome, owner: res.Owner})
			}
			delete(r.pendingStops, res)
			changed = true
		}
	}
	return changed
}

type stopPlan struct {
	next      incus.Snapshot
	prune     bool
	confirmed []*claim
}

// A failed ordinary dispatch or a rebased emergency append may span a
// Service change. Recompute the unsafe subset before applying whole-VIP
// policy. A successful append alone does not authorize the original plan.
func (r *reconcileView) refreshStop(ctx context.Context, old incus.Snapshot, plan *stopPlan, holder operationSubject, version string, own terminalKey) {
	if old.Owner.UID == "" || !plan.prune && (r.active == nil || r.serviceOwner(r.active) != old.Owner) {
		return
	}
	live, err := r.stopOwner(ctx, old.Owner)
	if err != nil {
		// A retry of the append may itself have observed newer ports.
		// Otherwise an outage cannot undo a previously proven danger.
		if holder.service == nil || r.serviceOwner(holder.service) != old.Owner {
			return
		}
		live = holder.service
	}
	keep := incus.Rules{}
	if live != nil {
		if !plan.prune && (live.ResourceVersion == r.active.ResourceVersion ||
			holder.service != nil && live.ResourceVersion == holder.service.ResourceVersion && version == r.active.ResourceVersion) {
			// The Service is unchanged apart from this checkpoint. Preserve
			// explicit shutdowns (e.g. missing subnet or retirement).
			return
		}
		b, _ := r.loadBinding(live)
		keep = retainedRules(r.forwardingService(ctx, live, b, old), old.Rules)
	}
	if incus.EqualRules(keep, plan.next.Rules) {
		return
	}
	n := old.Clone()
	n.Rules = keep
	plan.confirmed = append(plan.confirmed, r.recordStop(ctx, old, &n, own)...)
	n.Claims = n.Claims[:len(old.Claims)]
	plan.next = n
}

// The caller has proved a concrete danger. Store.Commit rechecks the
// original snapshot and ETag. This path may never add a protection member.
func (r *reconcileView) executeEmergency(ctx context.Context, old incus.Snapshot, plan *stopPlan, c *claim) error {
	n := plan.next
	ip := old.VIP
	if !old.Exists || !old.RulesKnown || old.Owner.DeploymentUID != r.DeploymentUID || old.Owner != n.Owner || !n.Exists || !r.allowedAddress(ip) {
		return incus.ErrConflict
	}
	if n.VIP != ip || len(n.Claims) != len(old.Claims) || !reducesRules(old.Rules, n.Rules) {
		return incus.ErrConflict
	}
	for i, m := range old.Claims {
		x := n.Claims[i]
		if x.UID != m.UID || x.Generation != m.Generation || x != m && (m.InvalidationPending == "Confirmed" || x.InvalidationPending != "Unverified" && x.InvalidationPending != "Confirmed") {
			return incus.ErrConflict
		}
	}
	res := stopSubject{VIP: ip, Owner: old.Owner}
	if c != nil {
		res.ClaimName, res.ClaimUID = c.Name, c.UID
	}
	e := appendStop(nil)
	if prior, ok := r.pendingStops[res]; ok {
		e = appendStop(&prior.stop)
	}
	s, version, err := r.checkpointStop(ctx, res, e)
	refreshClaim := err == nil && c != nil && c.ResourceVersion == version
	refresh := err == nil && c == nil && r.active != nil && r.active.UID == s.service.UID && r.active.ResourceVersion == version
	var own terminalKey
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "cannot persist emergency stop", "vip", ip.String(), "subject", old.Owner.UID, "batch", e.Batch)
		if r.pendingStops == nil {
			r.pendingStops = map[stopSubject]pendingStop{}
		}
		r.pendingStops[res] = pendingStop{stop: e}
	} else {
		e = *s.records()[ip.String()].EmergencyStop
		own = stopIdentity(s.records()[ip.String()])
		delete(r.pendingStops, res)
	}
	r.refreshStop(ctx, old, plan, s, version, own)
	n = plan.next
	alreadyOpen := r.openWrites[ip]
	whole := r.dispute(ip) == mayAffectForwarding
	r.openWrites[ip] = true
	var writeErr error
	outcome := incus.Unsent
	if incus.EqualRules(old.Rules, n.Rules) {
		writeErr = errStaleService
	} else {
		if whole {
			n.Rules = incus.Rules{}
		}
		writeErr = r.Store.Commit(ctx, old, n, "")
		outcome = incus.MutationOutcome(writeErr)
	}
	if outcome == incus.Indeterminate || e.Prior {
		return errors.Join(writeErr, incus.ErrUncertain)
	}
	// Keep proof before the first fallible read or checkpoint. A new
	// leader, a new revision or a batch of attempts cannot reuse it.
	var key terminalKey
	if version != "" {
		// The append can have landed even when its response and readback
		// were both lost. Only this exact revision may consume the proof.
		p := r.pendingFor(s, ip)
		p.EmergencyStop = &e
		key = stopIdentity(p)
		r.remember(key, terminalProof{outcome: outcome, owner: old.Owner, casVersion: version})
	}
	if err != nil {
		r.pendingStops[res] = pendingStop{stop: e, outcome: outcome}
	}
	if writeErr != nil {
		if readErr := r.verifyStop(ctx, ip, old.Owner); readErr != nil {
			return errors.Join(writeErr, readErr, incus.ErrUncertain)
		}
	}
	if err == nil {
		clean, clearErr := r.saveStop(ctx, s, ip, e, true)
		if clearErr != nil {
			return errors.Join(writeErr, clearErr)
		}
		delete(r.terminal, key)
		if refreshClaim {
			c.ResourceVersion = clean.claim.ResourceVersion
		}
		if refresh {
			r.active.ResourceVersion = clean.service.ResourceVersion
		}
	} else {
		delete(r.pendingStops, res)
	}
	if !alreadyOpen {
		delete(r.openWrites, ip)
	}
	return writeErr
}

func (r *reconcileView) verifyStop(ctx context.Context, ip netip.Addr, owner incus.ServiceOwner) error {
	actual, err := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
	if err != nil {
		return err
	}
	if actual.VIP != ip || actual.Exists && (!actual.RulesKnown || actual.Owner != owner) {
		return incus.ErrConflict
	}
	return nil
}

// Choose once for both the normal and emergency paths. A background
// scan cannot select an arbitrary Claim for a Service or among siblings.
func (r *reconcileView) stopClaim(snap incus.Snapshot, c *claim) *claim {
	if c == nil && snap.Owner.UID == "" && len(snap.Claims) == 1 {
		c = r.claims.uid(snap.Claims[0].UID)
	}
	if c == nil || !r.scope(c) || !r.protectionAddress(c, snap.VIP) {
		return nil
	}
	if i := snap.Index(string(c.UID)); i >= 0 && r.validProtection(c, snap.VIP, snap.Claims[i].Generation) {
		return c
	}
	if p, ok := c.Status.PendingOperations[snap.VIP.String()]; ok {
		p.Operation, p.EmergencyStop = nil, nil
		if p == r.pendingFor(operationSubject{claim: c}, snap.VIP) {
			return c
		}
	}
	if r.identified(c) && sameRound(c) && responsible(c, snap.VIP) && ownerMatches(c, snap.Owner) {
		return c
	}
	return nil
}
