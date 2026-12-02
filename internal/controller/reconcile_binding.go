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
)

type binding struct {
	UID      string                             `json:"uid"`
	Endpoint string                             `json:"endpoint"`
	Project  string                             `json:"project"`
	Network  string                             `json:"network"`
	Families map[corev1.IPFamily]*familyBinding `json:"families"`
}

// Candidate becomes Current only after Kubernetes has published it. Until Retiring
// is cleared, this family cannot reserve another candidate.
type familyBinding struct {
	Current   netip.Addr `json:"current"`
	Candidate netip.Addr `json:"candidate,omitzero"`
	Retiring  netip.Addr `json:"retiring,omitzero"`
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

func (r *Reconciler) loadBinding(s *corev1.Service) (*binding, error) {
	raw, marked := s.Annotations[bindingKey]
	finalized := slices.Contains(s.Finalizers, Finalizer)
	if !marked && !finalized {
		return nil, nil
	}
	b := new(binding)
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if !marked || !finalized || !json.Valid([]byte(raw)) || decoder.Decode(b) != nil || b.Endpoint != r.Endpoint || b.Project != r.Project || b.Network != r.Network || b.UID != string(s.UID) || b.UID == "" || len(b.Families) == 0 {
		return nil, errors.New("incomplete binding or deployment target mismatch")
	}
	for family, fb := range b.Families {
		if fb == nil || (!fb.Current.IsValid() && (!fb.Candidate.IsValid() || fb.Retiring.IsValid())) || (fb.Candidate.IsValid() && fb.Retiring.IsValid()) {
			return nil, errors.New("incomplete family binding")
		}
		seen := map[netip.Addr]bool{}
		published := 0
		for _, addr := range fb.addresses() {
			if (addr.Is4() && family != corev1.IPv4Protocol) || (addr.Is6() && family != corev1.IPv6Protocol) || !r.allowedAddress(addr) || seen[addr] {
				return nil, errors.New("invalid or out-of-scope address in binding")
			}
			seen[addr] = true
			if hasIngress(s, addr) {
				published++
			}
		}
		if published > 1 || (fb.Retiring.IsValid() && hasIngress(s, fb.Retiring)) {
			return nil, errors.New("published addresses contradict the family binding")
		}
	}
	return b, nil
}

// A Service may be restored with an older copy of its binding annotation.
// Reconstruct missing published addresses only when Incus confirms this UID owns
// them. A status entry alone is never permission to update or delete an LB.
func (r *Reconciler) recoverPublished(ctx context.Context, s *corev1.Service, b *binding) (bool, error) {
	changed := false
	for _, entry := range s.Status.LoadBalancer.Ingress {
		addr := ingressAddr(entry)
		if !r.allowedAddress(addr) {
			continue
		}
		family := corev1.IPv6Protocol
		if addr.Is4() {
			family = corev1.IPv4Protocol
		}
		before := b.Families[family]
		if before != nil && slices.Contains(before.addresses(), addr) {
			continue
		}
		owned, err := r.Store.Owns(ctx, b.UID, addr)
		if err != nil {
			return changed, fmt.Errorf("check ownership of published %s VIP %s: %w", family, addr, err)
		}
		if !owned {
			continue
		}
		recovered := &familyBinding{Current: addr}
		if before != nil {
			for _, old := range before.addresses() {
				owned, err := r.Store.Owns(ctx, b.UID, old)
				if err != nil {
					return changed, fmt.Errorf("check ownership of recorded %s VIP %s: %w", family, old, err)
				}
				if !owned {
					continue
				}
				if hasIngress(s, old) || recovered.Retiring.IsValid() {
					return changed, fmt.Errorf("ambiguous published or retiring addresses for %s VIP %s", family, addr)
				}
				recovered.Retiring = old
			}
		}
		b.Families[family] = recovered
		changed = true
	}
	return changed, nil
}

func ingressAddr(entry corev1.LoadBalancerIngress) netip.Addr {
	addr, _ := netip.ParseAddr(entry.IP)
	return addr
}
func hasIngress(s *corev1.Service, addr netip.Addr) bool {
	return addr.IsValid() && slices.ContainsFunc(s.Status.LoadBalancer.Ingress, func(e corev1.LoadBalancerIngress) bool { return ingressAddr(e) == addr })
}
