package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

type bindingRecovery struct {
	changed          bool
	frozen           map[corev1.IPFamily]bool
	maintainCurrent  map[corev1.IPFamily]bool
	lostPublications []netip.Addr
	err              error
}

func (r *reconcileView) recoverBinding(ctx context.Context, store serviceStore, s *corev1.Service, b *binding) bindingRecovery {
	var result bindingRecovery
	if b == nil {
		return result
	}
	result.frozen = make(map[corev1.IPFamily]bool)
	result.maintainCurrent = make(map[corev1.IPFamily]bool)
	for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
		// Recover into a copy so a failed family cannot checkpoint partial evidence.
		original := b.Families[f]
		if original != nil {
			copy := *original
			b.Families[f] = &copy
		}
		familyResult, familyErr := r.recoverPublishedFamily(ctx, store, s, b, f)
		if familyResult.lostPublication.IsValid() {
			result.lostPublications = append(result.lostPublications, familyResult.lostPublication)
		}
		if familyErr != nil {
			if original == nil {
				delete(b.Families, f)
			} else {
				b.Families[f] = original
			}
			result.frozen[f] = true
			if errors.Is(familyErr, errDisputedPublication) && original != nil && original.Current.IsValid() && !confirmedPublication(s, original.Current) {
				result.maintainCurrent[f] = true
			}
			result.err = errors.Join(result.err, familyErr)
		} else {
			result.changed = result.changed || familyResult.changed
		}
	}
	return result
}

type familyRecovery struct {
	changed         bool
	lostPublication netip.Addr
}

// A Service may be restored with an older copy of its binding annotation.
// Reconstruct missing published addresses only when Incus confirms this UID owns
// them. A status entry alone is never permission to update or delete an LB.
func (r *reconcileView) recoverPublishedFamily(ctx context.Context, store serviceStore, s *corev1.Service, b *binding, family corev1.IPFamily) (familyRecovery, error) {
	var result familyRecovery
	if fb := b.Families[family]; fb != nil {
		if !fb.PreexistingIngress && hasIngress(s, fb.Current) && fb.externalCandidate(s) {
			owned, err := store.owns(ctx, fb.Candidate)
			if err != nil {
				return result, fmt.Errorf("check ownership of published candidate %s: %w", fb.Candidate, err)
			}
			if owned && !confirmedPublication(s, fb.Current) {
				return result, fmt.Errorf("ambiguous published candidate %s alongside current %s", fb.Candidate, fb.Current)
			}
			// Checkpoint the origin of this overlapping status entry so it
			// cannot acknowledge a switch after the old ingress disappears.
			fb.PreexistingIngress = true
			result.changed = true
		}
		if hasIngress(s, fb.Retiring) && !confirmedPublication(s, fb.Retiring) {
			owned, err := store.owns(ctx, fb.Retiring)
			if err != nil {
				return result, fmt.Errorf("check ownership of published retiring VIP %s: %w", fb.Retiring, err)
			}
			if owned && !confirmedPublication(s, fb.Current) {
				return result, fmt.Errorf("published VIP %s contradicts its retirement", fb.Retiring)
			}
			fb.externalRetiring = !owned
		}
	}
	// The condition and ingress were committed in one status write. A later
	// writer can restore old ingress even when the binding is also stale.
	records, sources := readPublications(s)
	published := records[family]
	before := b.Families[family]
	if r.allowedAddress(published) && (before == nil || before.Current != published || before.CurrentVersion != sources[published].version) {
		if e := r.verifyRecovered(ctx, s, published); e != nil {
			if errors.Is(e, errLostPublication) {
				result.lostPublication = published
			}
			return result, e
		}
	}
	if r.allowedAddress(published) && (before == nil || before.Retiring == published || !slices.Contains(before.addresses(), published)) {
		owned, err := store.owns(ctx, published)
		if err != nil {
			return result, fmt.Errorf("check ownership of published %s VIP %s: %w", family, published, err)
		}
		// A newer publication supersedes an older checkpoint even if its
		// listener was reassigned. Only a currently requested VIP can be
		// created; updating the old listener must never recreate it.
		if !owned {
			result.lostPublication = published
			if before == nil {
				return result, nil
			}
		}
		recovered := &familyBinding{Current: published}
		if before != nil {
			for _, old := range before.addresses() {
				if old == published {
					continue
				}
				owned, err := store.owns(ctx, old)
				if err != nil {
					return result, fmt.Errorf("check ownership of recorded %s VIP %s: %w", family, old, err)
				}
				if !owned {
					continue
				}
				if recovered.Retiring.IsValid() {
					return result, fmt.Errorf("ambiguous retiring addresses for %s VIP %s", family, published)
				}
				recovered.Retiring = old
			}
		}
		b.Families[family] = recovered
		result.changed = true
	}
	fb := b.Families[family]
	if fb == nil || !hasIngress(s, fb.Current) {
		return result, nil
	}
	for _, entry := range s.Status.LoadBalancer.Ingress {
		addr := ingressAddr(entry)
		if addressFamily(addr) != family || !r.allowedAddress(addr) || slices.Contains(fb.addresses(), addr) || addr == published {
			continue
		}
		owned, err := store.owns(ctx, addr)
		if err != nil {
			return result, fmt.Errorf("check ownership of additional %s ingress %s: %w", family, addr, err)
		}
		if !owned {
			continue
		}
		// The requested address can be an uncommitted candidate after a
		// status conflict. Reconcile it again before accepting the switch.
		request, _ := r.claims.resolve(s, r.Allowed)
		if published != fb.Current || request[family] != addr || fb.Candidate.IsValid() || fb.Retiring.IsValid() {
			return result, fmt.Errorf("ambiguous owned ingress %s alongside current %s", addr, fb.Current)
		}
		fb.reserve(s, addr)
		result.changed = true
	}
	return result, nil
}

func (p *reconcilePass) needsFreshInventory(ctx context.Context, requested map[corev1.IPFamily]netip.Addr, recovering bool) bool {
	if p.b == nil {
		// The first pass persists the binding before performing external work.
		return false
	}
	if recovering || p.b.InventoryPending {
		return true
	}
	// A shared snapshot may predate a listener whose publication conflicted.
	for f, want := range requested {
		if p.acknowledged[f] != want {
			return true
		}
	}
	observed, err := p.store.observed(ctx)
	if err != nil {
		p.warn(p.s, "InventoryScanFailed", err.Error())
		if requested != nil {
			for f := range p.b.Families {
				if !requested[f].IsValid() {
					p.b.InventoryPending = true
					return true
				}
			}
			for _, entry := range p.s.Status.LoadBalancer.Ingress {
				addr := ingressAddr(entry)
				if p.allowedAddress(addr) && !requested[addressFamily(addr)].IsValid() {
					p.b.InventoryPending = true
					return true
				}
			}
		}
		p.inputReason, p.inputMessage = lbapi.ReasonOwnershipUnknown, err.Error()
		return false
	}
	for _, addr := range observed {
		fb := p.b.Families[addressFamily(addr)]
		if p.allowedAddress(addr) && (fb == nil || !slices.Contains(fb.addresses(), addr)) {
			p.b.InventoryPending = true
			return true
		}
	}
	return false
}
