package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	Finalizer        = "incus-lb-controller.io/cleanup"
	bindingKey       = "incus-lb-controller.io/binding"
	requestCondition = "incus-lb-controller.io/IPRequestSatisfied"
	pendingMessage   = "Requested VIPs are not all published"
	satisfiedMessage = "All requested VIPs are published"
)

type binding struct {
	UID                        string                             `json:"uid"`
	Endpoint                   string                             `json:"endpoint"`
	Project                    string                             `json:"project"`
	Network                    string                             `json:"network"`
	Families                   map[corev1.IPFamily]*familyBinding `json:"families"`
	RequireReservationIdentity bool                               `json:"requireReservationIdentity,omitempty"`
	LegacyVIPs                 []netip.Addr                       `json:"legacyVIPs,omitempty"`
	InventoryPending           bool                               `json:"inventoryPending,omitempty"`
}

// Candidate becomes Current only after Kubernetes has published it. Until Retiring
// is cleared, this family cannot reserve another candidate.
type familyBinding struct {
	Current   netip.Addr `json:"current"`
	Candidate netip.Addr `json:"candidate,omitzero"`
	Retiring  netip.Addr `json:"retiring,omitzero"`
	// A status entry already present at reservation time cannot acknowledge
	// this candidate until an owned listener has been successfully reconciled.
	PreexistingIngress bool `json:"preexistingIngress,omitempty"`
	externalRetiring   bool
}

func (fb *familyBinding) reserve(s *corev1.Service, addr netip.Addr) {
	fb.Candidate = addr
	fb.PreexistingIngress = hasIngress(s, addr)
}

func (fb *familyBinding) externalCandidate(s *corev1.Service) bool {
	// Our status write replaces Current and records the selected VIP in the
	// same resourceVersion. Other writers can replace the whole ingress list.
	return hasIngress(s, fb.Candidate) && !confirmedPublication(s, fb.Candidate)
}

func (b familyBinding) addresses() []netip.Addr {
	var addresses []netip.Addr
	if b.Current.IsValid() {
		addresses = append(addresses, b.Current)
	}
	if b.Candidate.IsValid() {
		addresses = append(addresses, b.Candidate)
	}
	if b.Retiring.IsValid() {
		addresses = append(addresses, b.Retiring)
	}
	return addresses
}

func (r *Reconciler) allowedAddress(addr netip.Addr) bool {
	return addr.IsValid() && addr.Zone() == "" && !addr.Is4In6() && slices.ContainsFunc(r.Allowed, func(p netip.Prefix) bool { return p.Contains(addr) })
}

func (r *Reconciler) newBinding(s *corev1.Service) *binding {
	return &binding{RequireReservationIdentity: true, UID: string(s.UID), Endpoint: r.Endpoint, Project: r.Project, Network: r.Network, Families: make(map[corev1.IPFamily]*familyBinding)}
}

func (r *Reconciler) loadBinding(s *corev1.Service) (*binding, error) {
	raw, marked := s.Annotations[bindingKey]
	finalized := slices.Contains(s.Finalizers, Finalizer)
	if !marked && !finalized {
		return nil, nil
	}
	b := new(binding)
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if !marked || !finalized || !json.Valid([]byte(raw)) || decoder.Decode(b) != nil ||
		strings.TrimSuffix(b.Endpoint, "/") != strings.TrimSuffix(r.Endpoint, "/") ||
		b.Project != r.Project || b.Network != r.Network || b.UID != string(s.UID) || b.UID == "" || len(b.Families) == 0 {
		return nil, errors.New("incomplete binding or deployment target mismatch")
	}
	for family, fb := range b.Families {
		if fb == nil || (!fb.Current.IsValid() && (!fb.Candidate.IsValid() || fb.Retiring.IsValid())) || (fb.Candidate.IsValid() && fb.Retiring.IsValid()) {
			return nil, errors.New("incomplete family binding")
		}
		seen := map[netip.Addr]bool{}
		for _, addr := range fb.addresses() {
			if (addr.Is4() && family != corev1.IPv4Protocol) || (addr.Is6() && family != corev1.IPv6Protocol) || !r.allowedAddress(addr) || seen[addr] {
				return nil, errors.New("invalid or out-of-scope address in binding")
			}
			seen[addr] = true
		}
	}
	// Freeze the compatibility scope before a later pass can add a candidate.
	// A restored legacy checkpoint authorizes only addresses already in its slots.
	if !b.RequireReservationIdentity {
		if len(b.LegacyVIPs) != 0 {
			return nil, errors.New("inconsistent legacy VIP checkpoint")
		}
		for _, fb := range b.Families {
			b.LegacyVIPs = append(b.LegacyVIPs, fb.addresses()...)
		}
		slices.SortFunc(b.LegacyVIPs, netip.Addr.Compare)
		b.RequireReservationIdentity = true
	}
	for _, addr := range b.LegacyVIPs {
		fb := b.Families[addressFamily(addr)]
		if fb == nil || !slices.Contains(fb.addresses(), addr) {
			return nil, errors.New("legacy VIP outside binding")
		}
	}
	return b, nil
}

type familyRecovery struct {
	changed         bool
	lostPublication netip.Addr
}

// A Service may be restored with an older copy of its binding annotation.
// Reconstruct missing published addresses only when Incus confirms this UID owns
// them. A status entry alone is never permission to update or delete an LB.
func (r *Reconciler) recoverPublishedFamily(ctx context.Context, s *corev1.Service, b *binding, family corev1.IPFamily) (familyRecovery, error) {
	var result familyRecovery
	if fb := b.Families[family]; fb != nil {
		if !fb.PreexistingIngress && hasIngress(s, fb.Current) && fb.externalCandidate(s) {
			owned, err := r.Store.Owns(ctx, b.UID, fb.Candidate)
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
		if hasIngress(s, fb.Retiring) {
			owned, err := r.Store.Owns(ctx, b.UID, fb.Retiring)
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
	published := publicationRecords(s)[family]
	before := b.Families[family]
	if r.allowedAddress(published) && (before == nil || !slices.Contains(before.addresses(), published)) {
		owned, err := r.Store.Owns(ctx, b.UID, published)
		if err != nil {
			return result, fmt.Errorf("check ownership of published %s VIP %s: %w", family, published, err)
		}
		// A newer publication supersedes an older checkpoint even if its
		// listener was reassigned. Only a currently requested VIP can be
		// created; the old listener is maintained through UpdateOwned.
		if !owned {
			result.lostPublication = published
			if before == nil {
				return result, nil
			}
		}
		recovered := &familyBinding{Current: published}
		if before != nil {
			for _, old := range before.addresses() {
				owned, err := r.Store.Owns(ctx, b.UID, old)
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
		owned, err := r.Store.Owns(ctx, b.UID, addr)
		if err != nil {
			return result, fmt.Errorf("check ownership of additional %s ingress %s: %w", family, addr, err)
		}
		if !owned {
			continue
		}
		// The requested address can be an uncommitted candidate after a
		// status conflict. Reconcile it again before accepting the switch.
		request, _ := RequestedVIPs(s, r.Allowed)
		if published != fb.Current || request[family] != addr || fb.Candidate.IsValid() || fb.Retiring.IsValid() {
			return result, fmt.Errorf("ambiguous owned ingress %s alongside current %s", addr, fb.Current)
		}
		fb.reserve(s, addr)
		result.changed = true
	}
	return result, nil
}

func addressFamily(addr netip.Addr) corev1.IPFamily {
	if addr.Is4() {
		return corev1.IPv4Protocol
	}
	return corev1.IPv6Protocol
}

// The ownership inventory is durable even when a stale annotation loses an
// unpublished candidate or several retiring addresses. A pending inventory
// keeps recovery active across restarts until every extra address is accounted for.
func (p *reconcilePass) discoverUnrecorded(ctx context.Context) error {
	owned, err := p.Store.OwnedVIPs(ctx, p.b.UID)
	if err != nil {
		return fmt.Errorf("list owned VIPs: %w", err)
	}
	var scopeErr error
	for _, addr := range owned {
		f := addressFamily(addr)
		if !p.allowedAddress(addr) {
			scopeErr = errors.Join(scopeErr, fmt.Errorf("owned VIP %s outside allowedVIPCIDRs", addr))
			continue
		}
		if fb := p.b.Families[f]; fb == nil || !slices.Contains(fb.addresses(), addr) {
			p.unrecorded = append(p.unrecorded, addr)
		}
	}
	return scopeErr
}

func (p *reconcilePass) reconcileUnrecorded(ctx context.Context, shutdown bool) error {
	var result error
	for _, addr := range p.unrecorded {
		f := addressFamily(addr)
		if p.frozen[f] {
			continue
		}
		want := p.request[f]
		// A valid request can adopt an unpublished candidate through the
		// usual reservation path. Keep it closed until that path succeeds.
		if p.request == nil || want.IsValid() && (shutdown || want == addr) {
			result = errors.Join(result, p.disableAddress(ctx, f, addr))
			continue
		}
		if err := p.retire(ctx, f, addr); err != nil {
			result = errors.Join(result, err)
			if p.blockCandidate == nil {
				p.blockCandidate = make(map[corev1.IPFamily]bool)
			}
			p.blockCandidate[f] = true
		}
	}
	return result
}

func ingressAddr(entry corev1.LoadBalancerIngress) netip.Addr {
	addr, _ := netip.ParseAddr(entry.IP)
	return addr
}
func hasIngress(s *corev1.Service, addr netip.Addr) bool {
	return addr.IsValid() && slices.ContainsFunc(s.Status.LoadBalancer.Ingress, func(e corev1.LoadBalancerIngress) bool { return ingressAddr(e) == addr })
}
