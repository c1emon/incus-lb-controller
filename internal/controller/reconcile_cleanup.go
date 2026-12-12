package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (p *reconcilePass) boundAndDiscoveredVIPs() map[netip.Addr]bool {
	targets := make(map[netip.Addr]bool)
	for _, fb := range p.b.Families {
		for _, addr := range fb.addresses() {
			targets[addr] = true
		}
	}
	for _, addr := range p.unrecorded {
		targets[addr] = true
	}
	return targets
}

// Exiting a Service requires proof of ownership, but no choice of a current
// VIP. Even two published, owned IPs of the same family can be retired.
func (p *reconcilePass) cleanupExit(ctx context.Context) error {
	if err := p.discoverUnrecorded(p.store.exitInventory(ctx)); err != nil {
		return errors.Join(errOwnership, err, p.disableForRecovery(ctx))
	}
	targets := p.boundAndDiscoveredVIPs()
	for addr := range targets {
		p.metrics.setCleanup(p.store.reservation(addr), bindingCleanup, true)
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
		owned, err := p.store.owns(ctx, addr)
		if err != nil {
			return errors.Join(errOwnership, p.failure(addressFamily(addr), addr, err), p.disableForRecovery(ctx))
		}
		if owned && !targets[addr] {
			p.metrics.setCleanup(p.store.reservation(addr), bindingCleanup, true)
			targets[addr] = true
			p.unrecorded = append(p.unrecorded, addr)
		}
		if owned || confirmedPublication(s, addr) {
			withdraw[addr] = true
		}
	}
	p.metrics.observedCleanup(s)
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

// Retired addresses must stop forwarding even if deletion fails. Both
// operations independently re-read ownership, including after an ambiguous
// delete response. Keep the binding and retry until deletion is confirmed.
func (p *reconcilePass) retire(ctx context.Context, f corev1.IPFamily, addr netip.Addr) error {
	res := p.store.reservation(addr)
	p.metrics.setCleanup(res, bindingCleanup, true)
	if err := p.store.delete(ctx, addr); err != nil {
		return errors.Join(errRetirement, p.failure(f, addr, err), p.disableAddress(ctx, f, addr))
	}
	p.metrics.released(p.store.reservation(addr))
	p.forgetPublication(f, addr)
	if p.vipReleased != nil {
		p.vipReleased(ctx, client.ObjectKeyFromObject(p.s), addr)
	}
	return nil
}

func (p *reconcilePass) removeFamily(ctx context.Context, f corev1.IPFamily, fb *familyBinding) error {
	var result error
	for _, addr := range fb.addresses() {
		if err := p.retire(ctx, f, addr); err != nil {
			result = errors.Join(result, err)
		}
	}
	if result == nil {
		delete(p.b.Families, f)
	}
	return result
}

func (p *reconcilePass) cleanupRemovedFamily(ctx context.Context, f corev1.IPFamily, retire bool) error {
	targets := p.boundAndDiscoveredVIPs()
	if published := publicationRecords(p.s)[f]; p.allowedAddress(published) {
		targets[published] = true
	}
	if !retire {
		// Status supplies point-lookup hints when inventory is unavailable.
		for _, entry := range p.s.Status.LoadBalancer.Ingress {
			if addr := ingressAddr(entry); addressFamily(addr) == f && p.allowedAddress(addr) {
				targets[addr] = true
			}
		}
	}
	var result error
	for addr := range targets {
		if addressFamily(addr) != f {
			continue
		}
		if retire {
			result = errors.Join(result, p.retire(ctx, f, addr))
		} else {
			result = errors.Join(result, p.disableAddress(ctx, f, addr))
		}
	}
	return result
}

func (p *reconcilePass) disable(ctx context.Context) error {
	var result error
	for f, fb := range p.b.Families {
		if p.request != nil && !p.request[f].IsValid() {
			result = errors.Join(result, p.removeFamily(ctx, f, fb))
			continue
		}
		for _, addr := range fb.addresses() {
			result = errors.Join(result, p.disableAddress(ctx, f, addr))
		}
	}
	return result
}

// When the recorded and published addresses cannot be reconciled, both
// sources still identify potential listeners. Disable rechecks ownership for
// each address; keep the annotation, status, and finalizer intact for recovery.
func (p *reconcilePass) disableForRecovery(ctx context.Context) error {
	result := p.disable(ctx)
	// The shared ingress and the binding can both lag the publication record.
	// Point-check every in-scope hint even when the network inventory fails.
	targets := make(map[netip.Addr]bool)
	for _, addr := range p.unrecorded {
		targets[addr] = true
	}
	for _, addr := range publicationRecords(p.s) {
		targets[addr] = true
	}
	for _, entry := range p.s.Status.LoadBalancer.Ingress {
		targets[ingressAddr(entry)] = true
	}
	for _, fb := range p.b.Families {
		for _, addr := range fb.addresses() {
			targets[addr] = true
		}
	}
	p.addRequestHints(p.s, targets)
	for addr := range targets {
		if !p.allowedAddress(addr) {
			continue
		}
		f := addressFamily(addr)
		if fb := p.b.Families[f]; fb != nil && slices.Contains(fb.addresses(), addr) {
			continue
		}
		result = errors.Join(result, p.disableAddress(ctx, f, addr))
	}
	return result
}

// Disable only verified, owned objects. An absent or foreign address already
// satisfies the shutdown request. Keep its binding for subsequent recovery.
func (p *reconcilePass) disableAddress(ctx context.Context, f corev1.IPFamily, addr netip.Addr) error {
	err := p.store.disable(ctx, addr)
	if errors.Is(err, incus.ErrNotFound) || errors.Is(err, incus.ErrConflict) {
		p.metrics.released(p.store.reservation(addr))
		p.forgetPublication(f, addr)
		if errors.Is(err, incus.ErrConflict) {
			p.failure(f, addr, err)
		}
		return nil
	}
	if err != nil {
		return p.failure(f, addr, err)
	}
	p.metrics.observedOwned(p.store.reservation(addr))
	return nil
}
