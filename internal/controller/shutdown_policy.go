package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"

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
func (r *Reconciler) addRequestHints(s *corev1.Service, targets map[netip.Addr]bool) {
	counts := map[corev1.IPFamily]int{}
	for token := range strings.SplitSeq(s.Annotations[VIPsAnnotation], ",") {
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

func removedFromSpec(s *corev1.Service, f corev1.IPFamily) bool {
	return !slices.Contains(s.Spec.IPFamilies, f)
}

// With a mismatched declaration we can stop forwarding but cannot infer
// that the user intended to release a reservation. Do this before discovery.
func (r *Reconciler) parkRemoved(ctx context.Context, s *corev1.Service, b *binding) error {
	store := r.storeFor(s, b)
	p := newReconcilePass(r, store, s, b)
	targets := map[netip.Addr]bool{}
	if b != nil {
		targets = p.boundAndDiscoveredVIPs()
	}
	owned, err := store.inventory(ctx)
	for _, addr := range owned {
		targets[addr] = true
	}
	records := publicationRecords(s)
	for _, addr := range records {
		targets[addr] = true
	}
	for _, entry := range s.Status.LoadBalancer.Ingress {
		targets[ingressAddr(entry)] = true
	}
	r.addRequestHints(s, targets)
	for addr := range targets {
		f := addressFamily(addr)
		if r.allowedAddress(addr) && removedFromSpec(s, f) {
			err = errors.Join(err, p.disableAddress(ctx, f, addr))
		}
	}
	old := s.Status.LoadBalancer.Ingress
	next := slices.DeleteFunc(slices.Clone(old), func(e corev1.LoadBalancerIngress) bool {
		a := ingressAddr(e)
		return r.allowedAddress(a) && removedFromSpec(s, addressFamily(a)) && records[addressFamily(a)] == a
	})
	changed := len(next) != len(old)
	for _, a := range p.lostPublications {
		if records[addressFamily(a)] == a {
			delete(records, addressFamily(a))
			changed = true
		}
	}
	if changed {
		s.Status.LoadBalancer.Ingress = next
		setRequestCondition(s, publicationOrder(s), records, false)
		if writeErr := r.Client.Status().Update(ctx, s); writeErr != nil {
			return errors.Join(err, writeErr)
		}
	}
	return err
}
