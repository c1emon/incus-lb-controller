package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const unresolvedPrefix = "UnresolvedIncusWrite "

func (r *Reconciler) unresolved(a netip.Addr) bool { return r.disputed[a] || r.snapshots.Unresolved(a) }

// The worker rechecks durable evidence before relying on a newly empty
// address. A successful retry cannot fence a request already sent to OVN.
func (r *Reconciler) recoverDisputes(ctx context.Context) error {
	for _, c := range r.claims {
		r.noteDispute(c)
	}
	services, e := r.services(ctx)
	if e != nil {
		return e
	}
	for i := range services {
		s := &services[i]
		b, e := r.loadBinding(s)
		if e != nil || b == nil {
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
func (r *Reconciler) commit(ctx context.Context, old, next incus.Snapshot, uid string) error {
	a := old.VIP
	if r.unresolved(a) && (!next.Exists || !old.Exists || old.Owner != next.Owner || !incus.EqualRules(next.Rules, incus.Rules{}) || len(old.Claims) != len(next.Claims)) {
		return incus.ErrUncertain
	}
	e := r.snapshots.Commit(ctx, old, next, uid)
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
		var s core.Service
		if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: owner.Name}, &s); err == nil && r.serviceOwner(&s) == owner {
			b, err := r.loadBinding(&s)
			if err == nil && b != nil {
				if b.UnresolvedWrites == nil {
					b.UnresolvedWrites = map[netip.Addr]string{}
				}
				b.UnresolvedWrites[a] = operation
				raw, err := json.Marshal(b)
				if err == nil {
					before := s.DeepCopy()
					s.Annotations[bindingKey] = string(raw)
					e = errors.Join(e, r.Client.Patch(ctx, &s, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
				}
			}
		}
	}
	for _, c := range r.claims {
		if strings.HasPrefix(c.Status.Message, unresolvedPrefix) {
			continue
		}
		if old.Index(string(c.UID)) < 0 && next.Index(string(c.UID)) < 0 {
			continue
		}
		reason := history(c)
		result := "Unknown"
		if c.Spec.Intent == "Release" {
			reason = "ReleaseUnverified"
			if sameRound(c) && c.Status.Reason == releasing {
				reason = releasing
			}
		} else if c.Spec.Intent == "" {
			reason = "WriteUnresolved"
		} else if c.Status.Result == "Invalidated" && !sameRound(c) {
			continue
		} else if c.Status.Result == "Invalidated" {
			result, reason = c.Status.Result, c.Status.Reason
		}
		msg := fmt.Sprintf("%s%s %s", unresolvedPrefix, a, operation)
		e = errors.Join(e, r.report(ctx, c, c.Status, result, reason, msg))
	}
	return e
}
func (r *Reconciler) noteDispute(c *claim) {
	if strings.HasPrefix(c.Status.Message, unresolvedPrefix) {
		ip, _, _ := strings.Cut(strings.TrimPrefix(c.Status.Message, unresolvedPrefix), " ")
		if a := address(ip); r.allowedAddress(a) {
			r.disputed[a] = true
		}
	}
}
