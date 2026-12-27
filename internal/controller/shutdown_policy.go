package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func sourceRestriction(s *corev1.Service) string {
	var fields []string
	if len(s.Spec.LoadBalancerSourceRanges) > 0 {
		fields = append(fields, "spec.loadBalancerSourceRanges")
	}
	if s.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey] != "" {
		fields = append(fields, corev1.AnnotationLoadBalancerSourceRangesKey)
	}
	return strings.Join(fields, ", ")
}

// These are lookup hints only. Never use partially parsed input to allocate,
// publish or retire an address. Inventory covers overflow beyond the slot pair.
func (r *reconcileView) addRequestHints(s *corev1.Service, targets map[netip.Addr]bool) {
	counts := map[corev1.IPFamily]int{}
	for _, key := range []string{lbapi.VIP4ClaimAnnotation, lbapi.VIP6ClaimAnnotation} {
		if c := r.claims[s.Annotations[key]]; c != nil {
			if a, e := netip.ParseAddr(c.Spec.VIP); e == nil && r.allowedAddress(a) {
				targets[a] = true
			}
		}
	}
	for _, token := range []string{s.Annotations[lbapi.VIP4Annotation], s.Annotations[lbapi.VIP6Annotation]} {
		addr, err := netip.ParseAddr(strings.TrimSpace(token))
		if err != nil || !r.allowedAddress(addr) || targets[addr] {
			continue
		}
		f := addressFamily(addr)
		if counts[f] < 2 {
			targets[addr] = true
			counts[f]++
		}
	}
}

// Build hints before filtering by family. A clean inventory and no
// checkpoint make a first restricted request a no-op.
func (p *reconcilePass) shutdownTargets(inventoryFailed bool) map[netip.Addr]bool {
	targets := p.boundAndDiscoveredVIPs()
	if p.b != nil {
		for raw := range p.b.PendingOperations {
			addr := address(raw)
			if p.allowedAddress(addr) {
				targets[addr] = true
			}
		}
	}
	for res := range p.pendingStops {
		if res.Owner == p.serviceOwner(p.s) {
			targets[res.VIP] = true
		}
	}
	for _, addr := range publicationRecords(p.s) {
		targets[addr] = true
	}
	for _, entry := range p.s.Status.LoadBalancer.Ingress {
		if addr := ingressAddr(entry); p.allowedAddress(addr) {
			targets[addr] = true
		}
	}
	_, marked := p.s.Annotations[lbapi.BindingAnnotation]
	if inventoryFailed || len(targets) > 0 || marked || slices.Contains(p.s.Finalizers, lbapi.ServiceFinalizer) {
		p.addRequestHints(p.s, targets)
	}
	return targets
}

func removedFromSpec(s *corev1.Service, f corev1.IPFamily) bool {
	return !slices.Contains(s.Spec.IPFamilies, f)
}

// With a mismatched declaration we can stop forwarding but cannot infer
// that the user intended to release a reservation. Do this before discovery.
func (p *reconcilePass) parkRemoved(ctx context.Context, err error) error {
	for addr := range p.shutdownTargets(err != nil) {
		f := addressFamily(addr)
		if p.allowedAddress(addr) && removedFromSpec(p.s, f) {
			err = errors.Join(err, p.disableAddress(ctx, f, addr))
		}
	}
	return errors.Join(err, p.withdrawParked(ctx))
}

// A failed inventory can prevent finish from running. Withdraw only the
// confirmed ingress for the removed family while retaining its commit.
func (p *reconcilePass) withdrawParked(ctx context.Context) error {
	s := p.s
	records := publicationRecords(s)
	old := s.Status.LoadBalancer.Ingress
	next := slices.DeleteFunc(slices.Clone(old), func(e corev1.LoadBalancerIngress) bool {
		a := ingressAddr(e)
		return p.allowedAddress(a) && removedFromSpec(s, addressFamily(a)) && records[addressFamily(a)] == a
	})
	changed := len(next) != len(old)
	for _, a := range p.lostPublications {
		if removedFromSpec(s, addressFamily(a)) && records[addressFamily(a)] == a {
			delete(records, addressFamily(a))
			changed = true
		}
	}
	if changed {
		updated := s.DeepCopy()
		updated.Status.LoadBalancer.Ingress = next
		setRequestCondition(updated, publicationOrder(s), records, false)
		if err := p.Client.Status().Update(ctx, updated); err != nil {
			return err
		}
		*s = *updated
	}
	return nil
}
