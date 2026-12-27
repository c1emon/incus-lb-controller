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
func forwardingIssue(c *claim, s incus.Snapshot, others []corev1.Service) string {
	issue := ""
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
					issue = "Unverified"
				} else if !ownerMatches(c, s.Owner) {
					return "Confirmed"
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
								return "Confirmed"
							}
						} else if strconv.Itoa(int(sp.Port)) == p.ListenPort && strconv.Itoa(int(sp.NodePort)) == b.TargetPort {
							matched = true
						}
					}
				}
				// A removed port can also have been reassigned outside scope.
				if !matched {
					issue = "Unverified"
				}
			}
		}
	}
	return issue
}

// A different NodePort must be stopped even if its recipient is unknown.
// With a complete Service list and no other UID using it, a port change
// alone does not establish an interruption.
func (r *reconcileView) stopEvidence(c *claim, s incus.Snapshot, services []corev1.Service, listErr error) string {
	issue := forwardingIssue(c, s, services)
	if listErr != nil && issue != "Confirmed" && hasEndpoint(c, s.Rules) {
		return "Unverified"
	}
	if issue == "Unverified" && s.Owner.UID != "" && len(r.WatchNamespaces) == 0 {
		return ""
	}
	return issue
}

// A Claim can run before the Service key. Apply the same NodePort pruning
// so that a removed TCP listener cannot take down an unrelated UDP port.
func (r *reconcileView) stopAffected(ctx context.Context, c *claim, snap incus.Snapshot, services []corev1.Service) error {
	for i := range services {
		s := &services[i]
		if r.serviceOwner(s) != snap.Owner || !ownerMatches(c, snap.Owner) {
			continue
		}
		b, _ := r.loadBinding(s)
		if r.forwardingService(ctx, s, b, snap) != nil && !incus.EqualRules(snap.Rules, retainedRules(s, snap.Rules)) {
			return r.reduce(ctx, snap, s)
		}
	}
	return r.reduce(ctx, snap, nil)
}

// Capture evidence in the same conditional update that stops forwarding.
func (r *reconcileView) recordStop(ctx context.Context, s incus.Snapshot, n *incus.Snapshot) (direct []*claim) {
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
	claims := r.claims
	if claims == nil && r.stopHints != nil {
		claims = r.stopHints(s.VIP)
	}
	r.observeStopRisk(s.VIP, claims, services)
	if err != nil {
		services = nil
	}
	for _, c := range claims {
		if r.identified(c) && c.Spec.Intent == lbapi.IntentReserve && requestFacts(c).Derive().History == protection.Confirmed && address(c.Spec.VIP) == s.VIP && s.Index(string(c.UID)) < 0 {
			issue := r.stopEvidence(c, s, services, err)
			if issue == "" {
				continue
			}
			if r.unresolved(s.VIP) || r.incompleteView || r.verifyLocation(ctx, c, s.VIP, 0) != nil {
				// Only an in-place stop with unchanged membership is safe.
				if issue == "Confirmed" {
					direct = append(direct, c)
				}
				continue
			}
			// Deletion can advance the observed generation without
			// changing the original protection.
			generation := protectionGeneration(c)
			n.Claims = append(n.Claims, incus.Mark{UID: string(c.UID), Generation: generation, InvalidationPending: issue})
		}
	}
	for i, m := range s.Claims {
		if m.InvalidationPending == "Confirmed" {
			continue
		}
		c := claims.uid(m.UID)
		if c == nil {
			n.Claims[i].InvalidationPending = "Unverified"
			continue
		}
		if c.Spec.Intent != lbapi.IntentReserve || requestFacts(c).Derive().History != protection.Confirmed {
			continue
		}
		if m.Generation != protectionGeneration(c) || !r.identified(c) {
			n.Claims[i].InvalidationPending = "Unverified"
			continue
		}
		if issue := r.stopEvidence(c, s, services, err); issue != "" {
			n.Claims[i].InvalidationPending = issue
		}
	}
	return direct
}
