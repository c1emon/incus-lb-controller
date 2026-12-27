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
	corev1 "k8s.io/api/core/v1"
)

type binding struct {
	Version                    string                             `json:"version"`
	PendingOperations          map[string]lbapi.Pending           `json:"pendingOperations,omitempty"`
	UnresolvedWrites           map[netip.Addr]string              `json:"unresolvedWrites,omitempty"`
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
	// ResourceVersion used to publish Current, compared only for equality.
	CurrentVersion string     `json:"currentVersion,omitempty"`
	Current        netip.Addr `json:"current"`
	Candidate      netip.Addr `json:"candidate,omitzero"`
	Retiring       netip.Addr `json:"retiring,omitzero"`
	// A status entry already present at reservation time cannot acknowledge
	// this candidate until an owned listener has been successfully reconciled.
	PreexistingIngress bool `json:"preexistingIngress,omitempty"`
	externalRetiring   bool
}

func (fb *familyBinding) reserve(s *corev1.Service, addr netip.Addr) {
	fb.Candidate = addr
	fb.PreexistingIngress = hasIngress(s, addr)
}

func (fb *familyBinding) promoteCandidate() {
	fb.Retiring, fb.Current, fb.Candidate = fb.Current, fb.Candidate, netip.Addr{}
	fb.PreexistingIngress = false
}

func (fb *familyBinding) externalCandidate(s *corev1.Service) bool {
	// Our status write replaces Current and records the selected VIP in the
	// same resourceVersion. Other writers can replace the whole ingress list.
	return hasIngress(s, fb.Candidate) && !confirmedPublication(s, fb.Candidate)
}

// A binding can be rolled back to the same IP from an earlier allocation.
// Only a matching publication can acknowledge the current one.
func (fb *familyBinding) confirms(s *corev1.Service, ip netip.Addr) bool {
	records, sources := readPublications(s)
	return fb != nil && fb.Current == ip && records[addressFamily(ip)] == ip && fb.CurrentVersion == sources[ip].version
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
	return &binding{Version: lbapi.ProtectionVersion, RequireReservationIdentity: true, UID: string(s.UID), Endpoint: r.Endpoint, Project: r.Project, Network: r.Network, Families: make(map[corev1.IPFamily]*familyBinding)}
}

func (r *Reconciler) loadBinding(s *corev1.Service) (*binding, error) {
	raw, marked := s.Annotations[lbapi.BindingAnnotation]
	finalized := slices.Contains(s.Finalizers, lbapi.ServiceFinalizer)
	if !marked && !finalized {
		return nil, nil
	}
	b := new(binding)
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if !marked || !finalized || !json.Valid([]byte(raw)) || decoder.Decode(b) != nil || b.Version != lbapi.ProtectionVersion ||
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

func addressFamily(addr netip.Addr) corev1.IPFamily {
	if addr.Is4() {
		return corev1.IPv4Protocol
	}
	return corev1.IPv6Protocol
}

// The ownership inventory is durable even when a stale annotation loses an
// unpublished candidate or several retiring addresses. A pending inventory
// keeps recovery active across restarts until every extra address is accounted for.
func (p *reconcilePass) discoverUnrecorded(owned []netip.Addr, err error) error {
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
		p.metrics.observedOwned(p.store.reservation(addr))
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
		// The parking pass already checked every removed-family target in
		// this inventory. Global shutdown handles both families here.
		if p.frozen[f] || !shutdown && p.action(f) == parkFamily {
			continue
		}
		want := p.request[f]
		// A rollback may have erased the candidate slot. A separately
		// confirmed Current identifies the unpublished extra, even if
		// the referenced reservation has since been deleted.
		fb := p.b.Families[f]
		_, direct := p.s.Annotations[directKey(f)]
		revoked := p.transferred(addr) || !direct && p.action(f) == maintainCurrent && p.s.Annotations[claimKey(f)] != ""
		// A valid request can adopt an unpublished candidate through the
		// usual reservation path. Keep it closed until that path succeeds.
		var err error
		if !shutdown && fb != nil && fb.Current.IsValid() && fb.confirms(p.s, fb.Current) && revoked {
			err = p.verifyUnpublished(ctx, addr)
		} else if p.action(f) == maintainCurrent || p.action(f) == parkFamily || p.request == nil || want.IsValid() && (shutdown || want == addr) {
			p.metrics.setCleanup(p.store.reservation(addr), slotCleanup, false)
			result = errors.Join(result, p.disableAddress(ctx, f, addr))
			continue
		}
		if err == nil {
			err = p.retire(ctx, f, addr)
		}
		if err != nil {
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
