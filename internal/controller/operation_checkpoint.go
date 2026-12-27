package controller

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (s operationSubject) reload(ctx context.Context, r *reconcileView) (operationSubject, error) {
	if s.claim != nil {
		var c claim
		if e := r.Reader.Get(ctx, client.ObjectKeyFromObject(s.claim), &c); e != nil {
			return operationSubject{}, e
		}
		if c.UID != s.claim.UID {
			return operationSubject{}, incus.ErrConflict
		}
		return operationSubject{claim: &c}, nil
	}
	live := s.service.DeepCopy()
	if e := r.Reader.Get(ctx, client.ObjectKeyFromObject(s.service), live); e != nil {
		return operationSubject{}, e
	}
	if live.UID != s.service.UID {
		return operationSubject{}, incus.ErrConflict
	}
	b, e := r.loadBinding(live)
	if e != nil || b == nil {
		return operationSubject{}, incus.ErrConflict
	}
	return operationSubject{service: live, binding: b}, nil
}

// saveRecord never mutates the input version. An observed Dispatching
// checkpoint is not a send permit, even when the caller lost the response.
func (r *reconcileView) saveRecord(ctx context.Context, s operationSubject, p lbapi.Pending, dispatch bool) (operationSubject, error) {
	records := maps.Clone(s.records())
	if records == nil {
		records = map[string]lbapi.Pending{}
	}
	if p.Operation == nil && p.EmergencyStop == nil {
		delete(records, p.VIP)
	} else {
		records[p.VIP] = p
	}
	var updated operationSubject
	var err error
	if s.claim != nil {
		c := s.claim.DeepCopy()
		c.Status.PendingOperations = records
		if c.Status.Result == "" {
			c.Status.Result = lbapi.ResultPending
			c.Status.Reason = lbapi.ReasonCheckingRequest
			c.Status.ObservedGeneration = c.Generation
			c.Status.LastTransitionTime = metav1.Now().Rfc3339Copy()
		}
		err = r.Client.Status().Update(ctx, c)
		updated.claim = c
	} else {
		b := *s.binding
		b.PendingOperations = records
		raw, e := json.Marshal(b)
		if e != nil {
			return s, e
		}
		next := s.service.DeepCopy()
		next.Annotations[lbapi.BindingAnnotation] = string(raw)
		err = r.Client.Patch(ctx, next, client.MergeFromWithOptions(s.service, client.MergeFromWithOptimisticLock{}))
		updated = operationSubject{service: next, binding: &b}
	}
	if err != nil {
		live, e := s.reload(ctx, r)
		if e != nil || apierrors.IsConflict(err) || !equality.Semantic.DeepEqual(live.records(), records) {
			return s, errors.Join(err, e)
		}
		if dispatch {
			// Only the creator attempts dispatch. A lost response must return
			// without sending, and may revoke only this exact unsent attempt.
			_, cancelErr := r.advance(ctx, live, address(p.VIP), p.Operation.ID, "Dispatching", "Settled", incus.Unsent)
			return s, errors.Join(err, cancelErr)
		}
		updated = live
	}
	if updated.object().GetUID() != s.object().GetUID() || updated.object().GetResourceVersion() == s.object().GetResourceVersion() || !equality.Semantic.DeepEqual(updated.records(), records) {
		return s, incus.ErrConflict
	}
	return updated, nil
}

func (r *reconcileView) prepare(ctx context.Context, s operationSubject, ip netip.Addr, op lbapi.Operation) (operationSubject, error) {
	if _, ok := s.records()[ip.String()]; ok || r.unresolved(ip) || op.ID == "" || op.Phase != "Prepared" || op.SourceVersion != s.object().GetResourceVersion() {
		return s, incus.ErrConflict
	}
	p := r.pendingFor(s, ip)
	p.Operation = &op
	return r.saveRecord(ctx, s, p, false)
}

func (r *reconcileView) advance(ctx context.Context, s operationSubject, ip netip.Addr, id, from, to string, outcome incus.Outcome) (operationSubject, error) {
	p := s.records()[ip.String()]
	op := p.Operation
	p.Operation = nil
	identity := p
	identity.EmergencyStop = nil
	if identity != r.pendingFor(s, ip) || op == nil || op.ID != id || id == "" || op.Phase != from {
		return s, incus.ErrConflict
	}
	switch {
	case from == "Prepared" && to == "Dispatching" && p.EmergencyStop == nil && outcome == "":
	case from == "Dispatching" && to == "Settled" && (outcome == incus.Unsent || outcome == incus.Rejected || outcome == incus.Succeeded):
	case from == "Prepared" && to == "":
	case from == "Settled" && to == "" && (op.Outcome == "Unsent" || op.Outcome == "Rejected" || op.Outcome == "Succeeded"):
	default:
		return s, incus.ErrConflict
	}
	if to != "" {
		next := *op
		next.Phase = to
		next.Outcome = string(outcome)
		p.Operation = &next
	}
	return r.saveRecord(ctx, s, p, to == "Dispatching")
}
