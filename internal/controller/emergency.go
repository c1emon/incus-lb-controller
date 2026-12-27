package controller

import (
	"context"
	"errors"
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func (r *reconcileView) flushStops(ctx context.Context) bool {
	changed := false
	for res, e := range r.pendingStops {
		s, err := r.subject(ctx, nil, res.Owner, res.VIP)
		if err != nil {
			continue
		}
		if _, err = r.saveStop(ctx, s, res.VIP, e, false); err == nil {
			delete(r.pendingStops, res)
			changed = true
		}
	}
	return changed
}

// The caller has proved a concrete danger. Store.Commit rechecks the
// original snapshot and ETag. This path may never add a protection member.
func (r *reconcileView) emergency(ctx context.Context, old, n incus.Snapshot) error {
	ip := old.VIP
	if !old.Exists || !old.RulesKnown || old.Owner.DeploymentUID != r.DeploymentUID || old.Owner != n.Owner || !n.Exists || !r.allowedAddress(ip) {
		return incus.ErrConflict
	}
	if r.unresolved(ip) {
		n.Rules = incus.Rules{}
	}
	if n.VIP != ip || len(n.Claims) < len(old.Claims) {
		return incus.ErrConflict
	}
	for i, m := range old.Claims {
		x := n.Claims[i]
		if x.UID != m.UID || x.Generation != m.Generation || m.InvalidationPending == "Confirmed" && x != m {
			return incus.ErrConflict
		}
	}
	n.Claims = n.Claims[:len(old.Claims)]
	res := old.Reservation
	e := appendStop(nil)
	if prior, ok := r.pendingStops[res]; ok {
		e = appendStop(&prior)
	}
	s, err := r.subject(ctx, nil, old.Owner, ip)
	refresh := err == nil && r.active != nil && r.active.UID == s.service.UID && r.active.ResourceVersion == s.service.ResourceVersion
	if err == nil {
		if prior := s.records()[ip.String()].EmergencyStop; prior != nil {
			e = appendStop(prior)
		}
		s, err = r.saveStop(ctx, s, ip, e, false)
	}
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "cannot persist emergency stop", "vip", ip.String(), "subject", old.Owner.UID, "batch", e.Batch)
		if r.pendingStops == nil {
			r.pendingStops = map[incus.Reservation]lbapi.EmergencyStop{}
		}
		r.pendingStops[res] = e
	} else {
		delete(r.pendingStops, res)
	}
	blocked := r.unresolved(ip)
	r.disputed[ip] = true
	writeErr := r.Store.Commit(ctx, old, n, "")
	outcome := incus.MutationOutcome(writeErr)
	if outcome == incus.Indeterminate || e.Prior {
		return errors.Join(writeErr, incus.ErrUncertain)
	}
	if writeErr != nil {
		actual, readErr := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
		if readErr != nil || actual.Exists && (!actual.RulesKnown || actual.Owner != old.Owner) {
			return errors.Join(writeErr, readErr, incus.ErrUncertain)
		}
	}
	if err == nil {
		clean, clearErr := r.saveStop(ctx, s, ip, e, true)
		if clearErr != nil {
			return clearErr
		}
		if refresh {
			r.active.ResourceVersion = clean.service.ResourceVersion
		}
	} else {
		delete(r.pendingStops, res)
	}
	if !blocked {
		delete(r.disputed, ip)
	}
	return writeErr
}
