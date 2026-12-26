package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const unresolvedPrefix = "UnresolvedIncusWrite "

type claimWrite struct {
	ip netip.Addr
	op string
}

func (r *reconcileView) unresolved(a netip.Addr) bool {
	return r.disputed[a] || r.Store.Unresolved(a)
}

// The worker rechecks durable evidence before relying on a newly empty
// address. A successful retry cannot fence a request already sent to OVN.
func (r *reconcileView) recoverDisputes(ctx context.Context) error {
	for _, c := range r.claims {
		r.noteDispute(c)
	}
	services, e := r.services(ctx)
	if e != nil {
		return e
	}
	for i := range services {
		s := &services[i]
		// Negative evidence remains useful if the finalizer or a slot was
		// lost. This partial decode must never authorize an Incus mutation.
		var b struct {
			UID, Endpoint, Project, Network string
			UnresolvedWrites                map[netip.Addr]string
		}
		raw := s.Annotations[lbapi.BindingAnnotation]
		if raw == "" || json.Unmarshal([]byte(raw), &b) != nil || b.UID == "" || b.UID != string(s.UID) ||
			strings.TrimSuffix(b.Endpoint, "/") != strings.TrimSuffix(r.Endpoint, "/") || b.Project != r.Project || b.Network != r.Network {
			continue
		}
		for ip, op := range b.UnresolvedWrites {
			// Inventory can discover an owned address outside every slot.
			// A temporarily absent LB does not settle its last write.
			if r.allowedAddress(ip) && (op == "PUT" || op == "POST" || op == "DELETE") {
				r.disputed[ip] = true
			}
		}
	}
	// List independently of the order of queue keys.
	_, e = r.Store.Reservations(ctx, r.DeploymentUID)
	return e
}

func (r *reconcileView) commit(ctx context.Context, old, next incus.Snapshot, uid string) error {
	a := old.VIP
	if r.unresolved(a) && (!next.Exists || !old.Exists || old.Owner != next.Owner || !incus.EqualRules(next.Rules, incus.Rules{}) || len(old.Claims) != len(next.Claims)) {
		return incus.ErrUncertain
	}
	e := r.Store.Commit(ctx, old, next, uid)
	if !errors.Is(e, incus.ErrUncertain) {
		return e
	}
	r.disputed[a] = true
	operation := "PUT"
	if !next.Exists {
		operation = "DELETE"
	} else if !old.Exists {
		operation = "POST"
	}
	owner := old.Owner
	if owner.UID == "" {
		owner = next.Owner
	}
	if owner.UID != "" && r.WatchNamespaces.Contains(owner.Namespace) {
		res := incus.Reservation{Owner: owner, VIP: a}
		r.pendingBindings[res] = operation
		e = errors.Join(e, r.checkpointBinding(ctx, res, operation))
	}
	for _, c := range r.claims {
		if strings.HasPrefix(c.Status.Message, unresolvedPrefix) {
			continue
		}
		if old.Index(string(c.UID)) < 0 && next.Index(string(c.UID)) < 0 {
			continue
		}
		reason := history(c)
		result := lbapi.ResultUnknown
		if c.Spec.Intent == lbapi.IntentRelease {
			reason = lbapi.ReasonReleaseUnverified
			if sameRound(c) && c.Status.Reason == lbapi.ReasonReleaseInProgress {
				reason = lbapi.ReasonReleaseInProgress
			}
		} else if c.Spec.Intent == "" {
			reason = lbapi.ReasonWriteUnresolved
		} else if c.Status.Result == lbapi.ResultInvalidated {
			e = errors.Join(e, r.recordInvalidatedWrite(ctx, c, a, operation))
			continue
		}
		msg := fmt.Sprintf("%s%s %s", unresolvedPrefix, a, operation)
		err := r.report(ctx, c, c.Status, result, reason, msg)
		if err != nil && c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete {
			// This address may have come from inventory alone. The spec
			// and the three status slots can all change before retry.
			if _, pending := r.pendingClaims[c.UID]; !pending {
				r.pendingClaims[c.UID] = claimWrite{a, operation}
			}
		}
		e = errors.Join(e, err)
	}
	return e
}

// The old receipt may still be needed to acknowledge a pending event.
// Never stamp that invalidation with the renewing request's ID.
func (r *reconcileView) recordInvalidatedWrite(ctx context.Context, c *claim, ip netip.Addr, op string) error {
	st := c.Status
	st.Message = fmt.Sprintf("%s%s %s", unresolvedPrefix, ip, op)
	return r.persistStatus(ctx, c, st)
}

// Ordinary deletion may never reach report again while a write is pending.
// Retry the checkpoint even if the next inventory request failed.
func (r *reconcileView) retryClaimCheckpoint(ctx context.Context, c *claim) error {
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyExplicit && !strings.HasPrefix(c.Status.Message, unresolvedPrefix) {
		ip := address(c.Spec.VIP)
		if op := r.Store.UnresolvedOperation(ip); op != "" {
			if c.Status.Result == lbapi.ResultInvalidated {
				return errors.Join(incus.ErrUncertain, r.recordInvalidatedWrite(ctx, c, ip, op))
			}
			// Persist the operation before advancing even the first Release
			// checkpoint. This may be our last successful API write.
			return r.unknown(ctx, c, incus.ErrUncertain)
		}
	}
	if c.Spec.ReleasePolicy != lbapi.ReleasePolicyOnDelete || !slices.Contains(c.Finalizers, r.marker()) {
		return nil
	}
	if w, ok := r.pendingClaims[c.UID]; ok {
		msg := fmt.Sprintf("%s%s %s", unresolvedPrefix, w.ip, w.op)
		err := r.report(ctx, c, c.Status, lbapi.ResultUnknown, lbapi.ReasonWriteUnresolved, msg)
		if err == nil {
			delete(r.pendingClaims, c.UID)
		}
		return errors.Join(incus.ErrUncertain, err)
	}
	if strings.HasPrefix(c.Status.Message, unresolvedPrefix) {
		return nil
	}
	for _, raw := range []string{c.Status.CurrentVIP, c.Status.CandidateVIP, c.Status.RetiringVIP, c.Spec.VIP} {
		ip := address(raw)
		if !r.allowedAddress(ip) {
			continue
		}
		if op := r.Store.UnresolvedOperation(ip); op != "" {
			msg := fmt.Sprintf("%s%s %s", unresolvedPrefix, ip, op)
			return errors.Join(incus.ErrUncertain, r.report(ctx, c, c.Status, lbapi.ResultUnknown, lbapi.ReasonWriteUnresolved, msg))
		}
	}
	return nil
}

func (r *reconcileView) checkpointBinding(ctx context.Context, res incus.Reservation, op string) error {
	var s corev1.Service
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: res.Owner.Namespace, Name: res.Owner.Name}, &s); err != nil {
		return err
	}
	if r.serviceOwner(&s) != res.Owner {
		delete(r.pendingBindings, res)
		return incus.ErrConflict
	}
	b, err := r.loadBinding(&s)
	if err != nil || b == nil {
		return errors.Join(err, errors.New("cannot checkpoint unresolved VIP without binding"))
	}
	if b.UnresolvedWrites == nil {
		b.UnresolvedWrites = map[netip.Addr]string{}
	}
	b.UnresolvedWrites[res.VIP] = op
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	before := s.DeepCopy()
	s.Annotations[lbapi.BindingAnnotation] = string(raw)
	if err := r.Client.Patch(ctx, &s, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	delete(r.pendingBindings, res)
	return nil
}

func (r *reconcileView) noteDispute(c *claim) {
	if strings.HasPrefix(c.Status.Message, unresolvedPrefix) {
		ip, _, _ := strings.Cut(strings.TrimPrefix(c.Status.Message, unresolvedPrefix), " ")
		if a := address(ip); r.allowedAddress(a) {
			r.disputed[a] = true
		}
	}
}
