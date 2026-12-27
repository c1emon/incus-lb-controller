package controller

import (
	"context"
	"slices"
	"strconv"
	"strings"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func endpoint(c *claim, proto, port string) bool {
	return c.Spec.Protocol == "" || strings.EqualFold(c.Spec.Protocol, proto) && strconv.Itoa(int(c.Spec.ServicePort)) == port
}

func hasEndpoint(c *claim, rules incus.Rules) bool {
	for _, p := range rules.Ports {
		if endpoint(c, p.Protocol, p.ListenPort) {
			return true
		}
	}
	return false
}

// Attribute only a listener that demonstrably forwarded for another UID.
// A removed Service port or a backend outage alone is not invalidation.
func endpointImpact(c *claim, s incus.Snapshot, others []corev1.Service) protection.Impact {
	impact := protection.Legal
	for _, p := range s.Rules.Ports {
		if !endpoint(c, p.Protocol, p.ListenPort) {
			continue
		}
		for _, name := range p.TargetBackend {
			for _, b := range s.Rules.Backends {
				if b.Name != name {
					continue
				}
				if s.Owner.UID == "" {
					impact = protection.Endpoint(protection.Present, protection.Unreadable)
				} else if !ownerMatches(c, s.Owner) {
					return protection.Endpoint(protection.Present, protection.Absent)
				}
				matched := false
				for i := range others {
					x := &others[i]
					for _, sp := range x.Spec.Ports {
						if sp.NodePort == 0 || !strings.EqualFold(string(sp.Protocol), p.Protocol) {
							continue
						}
						sameUser := string(x.UID) == s.Owner.UID
						if s.Owner.UID == "" {
							sameUser = matches(c.Spec.ServiceRef, x)
						}
						if !sameUser {
							target := address(b.TargetAddress)
							if strconv.Itoa(int(sp.NodePort)) == b.TargetPort && target.IsValid() &&
								addressFamily(target) == addressFamily(s.VIP) && slices.Contains(x.Spec.IPFamilies, addressFamily(s.VIP)) {
								return protection.Endpoint(protection.Present, protection.Absent)
							}
						} else if strconv.Itoa(int(sp.Port)) == p.ListenPort && strconv.Itoa(int(sp.NodePort)) == b.TargetPort {
							matched = true
						}
					}
				}
				// A removed port can also have been reassigned outside scope.
				if !matched {
					impact = protection.Endpoint(protection.Present, protection.Unreadable)
				}
			}
		}
	}
	return impact
}

// A partial list cannot disprove reuse, but a directly observed recipient
// proves misdelivery even when another namespace is unavailable.
func (r *Reconciler) stopEvidence(c *claim, s incus.Snapshot, services []corev1.Service, listErr error) string {
	if !hasEndpoint(c, s.Rules) {
		return ""
	}
	switch endpointImpact(c, s, services) {
	case protection.Legal:
		return ""
	case protection.Misdirected:
		return "Confirmed"
	case protection.Uncertain:
		if s.Owner.UID == "" || len(r.WatchNamespaces) > 0 {
			return "Unverified"
		}
	}
	if listErr != nil {
		return "Unverified"
	}
	return ""
}

// A Claim can run before the Service key. Apply the same NodePort pruning
// so that a removed TCP listener cannot take down an unrelated UDP port.
func (r *reconcileView) stopAffected(ctx context.Context, c *claim, snap incus.Snapshot, services []corev1.Service) error {
	if snap.Owner.UID != "" && !ownerMatches(c, snap.Owner) && !r.excludes(ctx, c, snap) {
		return incus.ErrConflict
	}
	for i := range services {
		s := &services[i]
		if r.serviceOwner(s) != snap.Owner || !ownerMatches(c, snap.Owner) {
			continue
		}
		b, _ := r.loadBinding(s)
		if r.forwardingService(ctx, s, b, snap) != nil && !incus.EqualRules(snap.Rules, retainedRules(s, snap.Rules)) {
			return r.reduceFor(ctx, snap, s, c)
		}
	}
	return r.reduceFor(ctx, snap, nil, c)
}

// Capture evidence in the same conditional update that stops forwarding.
func (r *reconcileView) recordStop(ctx context.Context, s incus.Snapshot, n *incus.Snapshot, own terminalKey) (confirmed []*claim) {
	// retainedRules preserves listener order. Attribute only removed
	// listeners, using their old backends to identify any misrouting.
	if len(n.Rules.Ports) > 0 {
		var stopped incus.Rules
		kept := n.Rules.Ports
		for _, p := range s.Rules.Ports {
			if len(kept) > 0 && kept[0].Protocol == p.Protocol && kept[0].ListenPort == p.ListenPort && slices.Equal(kept[0].TargetBackend, p.TargetBackend) {
				kept = kept[1:]
				continue
			}
			stopped.Ports = append(stopped.Ports, p)
		}
		s.Rules.Ports = stopped.Ports
	}
	if len(s.Rules.Ports) == 0 {
		return nil
	}
	services, err := r.serviceInventory(ctx)
	// A failed namespace does not negate an exact original owner.
	if o := s.Owner; err != nil && o.UID != "" && r.WatchNamespaces.Contains(o.Namespace) && !slices.ContainsFunc(services, func(x corev1.Service) bool { return r.serviceOwner(&x) == o }) {
		var owner corev1.Service
		if e := r.Reader.Get(ctx, client.ObjectKey{Namespace: o.Namespace, Name: o.Name}, &owner); e == nil && r.serviceOwner(&owner) == o {
			services = append(services, owner)
		}
	}
	claims := r.stopClaims(s.VIP)
	r.observeOperations(claims, services, own)
	// Mark unreadable members conservatively, then attribute each known
	// request once, regardless of whether its mark needs restoration.
	for i, m := range s.Claims {
		if claims.uid(m.UID) == nil && m.InvalidationPending != "Confirmed" {
			n.Claims[i].InvalidationPending = "Unverified"
		}
	}
	for _, c := range claims {
		if c.Spec.Intent != lbapi.IntentReserve || address(c.Spec.VIP) != s.VIP {
			continue
		}
		history := requestFacts(c).Derive().History
		if history != protection.Confirmed && history != protection.Invalidated {
			continue
		}
		uid := string(c.UID)
		i := s.Index(uid)
		if !r.identified(c) || !sameRound(c) {
			if i >= 0 && s.Claims[i].InvalidationPending != "Confirmed" {
				n.Claims[i].InvalidationPending = "Unverified"
			}
			continue
		}
		issue := r.stopEvidence(c, s, services, err)
		if issue == "" {
			continue
		}
		if issue == "Confirmed" && history == protection.Confirmed {
			confirmed = append(confirmed, c)
		}
		// A stale mark cannot carry or disprove a newly observed
		// interruption of the current request.
		if i >= 0 {
			if s.Claims[i].Generation == protectionGeneration(c) && s.Claims[i].InvalidationPending != "Confirmed" {
				n.Claims[i].InvalidationPending = issue
			}
		} else if history == protection.Confirmed && !r.unresolved(s.VIP) && !r.incompleteView && r.verifyLocation(ctx, c, s.VIP, 0) == nil {
			n.Claims = append(n.Claims, incus.Mark{UID: uid, Generation: protectionGeneration(c), InvalidationPending: issue})
		}
	}
	return confirmed
}
