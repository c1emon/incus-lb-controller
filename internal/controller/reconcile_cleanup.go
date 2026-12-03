package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Exiting a Service requires proof of ownership, but no choice of a current
// VIP. Even two published, owned IPs of the same family can be retired.
func (p *reconcilePass) cleanupExit(ctx context.Context) error {
	if err := p.discoverUnrecorded(ctx); err != nil {
		return errors.Join(errOwnership, err, p.disableForRecovery(ctx))
	}
	targets := make(map[netip.Addr]bool)
	for _, fb := range p.b.Families {
		for _, addr := range fb.addresses() {
			targets[addr] = true
		}
	}
	for _, addr := range p.unrecorded {
		targets[addr] = true
	}

	// Withdraw our ingress before deleting an unrecorded LB. If the status
	// write conflicts, the LB still supplies ownership evidence after restart.
	s := p.s
	withdraw := make(map[netip.Addr]bool)
	for _, entry := range s.Status.LoadBalancer.Ingress {
		addr := ingressAddr(entry)
		if !p.allowedAddress(addr) {
			continue
		}
		owned, err := p.Store.Owns(ctx, p.b.UID, addr)
		if err != nil {
			return errors.Join(errOwnership, p.failure(addressFamily(addr), addr, err), p.disableForRecovery(ctx))
		}
		if owned && !targets[addr] {
			targets[addr] = true
			p.unrecorded = append(p.unrecorded, addr)
		}
		if owned || confirmedPublication(s, addr) {
			withdraw[addr] = true
		}
	}
	if meta.RemoveStatusCondition(&s.Status.Conditions, requestCondition) || len(withdraw) > 0 {
		s.Status.LoadBalancer.Ingress = slices.DeleteFunc(s.Status.LoadBalancer.Ingress, func(entry corev1.LoadBalancerIngress) bool {
			return withdraw[ingressAddr(entry)]
		})
		if err := p.Client.Status().Update(ctx, s); err != nil {
			return errors.Join(err, p.disableForRecovery(ctx))
		}
	}
	var cleanupErr error
	for _, addr := range slices.SortedFunc(maps.Keys(targets), netip.Addr.Compare) {
		cleanupErr = errors.Join(cleanupErr, p.retire(ctx, addressFamily(addr), addr))
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	clear(p.b.Families)
	if _, err := p.saveBinding(ctx); err != nil {
		return fmt.Errorf("%w: release Service finalizer: %w", errRetirement, err)
	}
	// Keep the failure condition stable until the finalizer update succeeds.
	// Removing the last finalizer can delete the Service immediately.
	if s.DeletionTimestamp.IsZero() && meta.RemoveStatusCondition(&s.Status.Conditions, syncCondition) {
		return client.IgnoreNotFound(p.Client.Status().Update(ctx, s))
	}
	return nil
}
