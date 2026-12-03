package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (p *reconcilePass) prepareFamilies(allowReservation bool) {
	// Publication is a durable commit point even if the leader exited before
	// rotating these slots. Record it before any operation can change ingress.
	for f, fb := range p.b.Families {
		if p.frozen[f] {
			continue
		}
		// A separate status writer may have cleared ingress since our commit.
		// The publication record still identifies the chosen address. Ensure
		// will verify current Incus ownership before republishing it.
		if fb.Candidate.IsValid() && confirmedPublication(p.s, fb.Candidate) && !fb.externalCandidate(p.s) {
			fb.Retiring, fb.Current, fb.Candidate = fb.Current, fb.Candidate, netip.Addr{}
			fb.PreexistingIngress = false
		}
	}
	if allowReservation {
		for f, want := range p.request {
			if p.frozen[f] {
				continue
			}
			fb := p.b.Families[f]
			if fb == nil {
				fb = &familyBinding{}
				p.b.Families[f] = fb
			}
			if want != fb.Current && !fb.Candidate.IsValid() && !fb.Retiring.IsValid() {
				fb.reserve(p.s, want)
			}
		}
	}
}

func (p *reconcilePass) reconcileFamilies(ctx context.Context, publishedOnly bool) error {
	var nodes corev1.NodeList
	var endpoints discoveryv1.EndpointSliceList
	subnets, subnetErr := p.Store.Subnets(ctx)
	readErr := subnetErr
	if readErr == nil {
		readErr = p.Client.List(ctx, &nodes, client.MatchingLabels(p.Selector))
	}
	if readErr == nil && p.s.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal {
		readErr = p.Client.List(ctx, &endpoints, client.InNamespace(p.s.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: p.s.Name})
	}
	var result error
	records := publicationRecords(p.s)
	for f, fb := range p.b.Families {
		want := p.request[f]
		removed := p.request != nil && !want.IsValid()
		// Recovery has already stopped removed families using every available hint.
		if p.frozen[f] || publishedOnly && removed {
			continue
		}
		if publishedOnly {
			// Keep the durable slots intact while inventory is incomplete. The
			// status commit may already have switched to an unrotated candidate.
			current := fb.Current
			if published := records[f]; published.IsValid() {
				current = published
			}
			if current != fb.Current && current != fb.Candidate {
				current = netip.Addr{}
			}
			for _, addr := range fb.addresses() {
				if addr != current {
					result = errors.Join(result, p.disableAddress(ctx, f, addr))
				}
			}
			if !current.IsValid() {
				continue
			}
			fb = &familyBinding{Current: current}
		}
		if removed {
			result = errors.Join(result, p.removeFamily(ctx, f, fb))
			continue
		}
		// An invalid declaration cannot authorize an unpublished listener.
		// Closing it requires ownership only, even if discovery failed.
		if p.request == nil && fb.Candidate.IsValid() {
			result = errors.Join(result, p.disableAddress(ctx, f, fb.Candidate))
		}
		// Retirement and cancellation depend only on recorded ownership. A
		// failed discovery read must not keep obsolete forwarding active.
		retired := fb.Retiring
		superseded := fb.Candidate.IsValid() && want.IsValid() && want != fb.Candidate
		if superseded {
			retired = fb.Candidate
		}
		if retired.IsValid() {
			if err := p.retire(ctx, f, retired); err != nil {
				result = errors.Join(result, err)
			} else if superseded {
				fb.Candidate = netip.Addr{}
				fb.PreexistingIngress = false
				if !fb.Current.IsValid() {
					fb.reserve(p.s, want)
				}
			} else {
				fb.Retiring = netip.Addr{}
			}
		}
		address := fb.addresses()[0]
		subnet := subnets[address.Is4()]
		if subnetErr == nil && !subnet.IsValid() {
			// No node address can qualify for this family. Close existing
			// listeners even if the subsequent Kubernetes discovery failed.
			for _, addr := range fb.addresses() {
				result = errors.Join(result, p.disableAddress(ctx, f, addr))
			}
			result = errors.Join(result, p.failure(f, address, errors.New("missing OVN business subnet")))
			continue
		}
		if readErr != nil {
			// A leader may have saved a recovered Current and then lost its
			// status write. Verify that publication even while discovery is down.
			if current := fb.Current; current.IsValid() && p.acknowledged[f] == current {
				owned, err := p.Store.Owns(ctx, p.b.UID, current)
				if err != nil {
					result = errors.Join(result, p.failure(f, current, err))
				} else if !owned {
					p.forgetPublication(f, current)
				}
			}
			result = errors.Join(result, p.failure(f, address, readErr))
			continue
		}
		rules, warnings := DesiredRules(p.s, f, subnet, p.Selector, nodes.Items, endpoints.Items)
		for _, warning := range warnings {
			p.warn(p.s, "NodeAddressMismatch", fmt.Sprintf("%s VIP %s: %s", f, address, warning))
		}
		if fb.Current.IsValid() {
			if err := p.ensure(ctx, f, fb.Current, rules, !publishedOnly); err != nil {
				result = errors.Join(result, err)
			} else {
				p.published[f] = fb.Current
				p.tracked[fb.Current] = true
			}
		}
		// A replacement for a superseded reservation is persisted by finish
		// before the next pass can open it.
		if !p.blockCandidate[f] && !retired.IsValid() && fb.Candidate.IsValid() && fb.Candidate == want {
			if err := p.ensure(ctx, f, fb.Candidate, rules, true); err != nil {
				result = errors.Join(result, err)
			} else if !fb.Current.IsValid() || len(rules.Ports) > 0 {
				p.published[f] = fb.Candidate
				p.tracked[fb.Candidate] = true
				fb.PreexistingIngress = false
			}
		}
	}
	return result
}

func (p *reconcilePass) ensure(ctx context.Context, f corev1.IPFamily, addr netip.Addr, rules incus.Rules, allowCreate bool) error {
	var err error
	if allowCreate && p.request[f] == addr {
		owner := incus.ServiceOwner{DeploymentUID: p.DeploymentUID, Namespace: p.s.Namespace, Name: p.s.Name, UID: p.b.UID}
		err = p.Store.Ensure(ctx, owner, addr, rules)
	} else {
		err = p.Store.UpdateOwned(ctx, p.b.UID, addr, rules)
	}
	if err != nil {
		if errors.Is(err, incus.ErrConflict) || errors.Is(err, incus.ErrNotFound) {
			p.forgetPublication(f, addr)
		}
		return p.failure(f, addr, err)
	}
	if len(rules.Ports) == 0 {
		p.warn(p.s, "NoEligibleBackends", fmt.Sprintf("%s VIP %s has no eligible backends", f, addr))
	}
	return nil
}
