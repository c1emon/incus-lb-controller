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

// A transferred reservation protects the published Current but revokes an
// unpublished candidate, including one requested by literal IP.
func (p *reconcilePass) transferred(ip netip.Addr) bool {
	if ip.IsValid() {
		for _, c := range p.claims {
			if c.Spec.ReleasePolicy == "OnDelete" && address(c.Spec.VIP) == ip && refers(c, ip) && !matches(c.Spec.ServiceRef, p.s) {
				return true
			}
		}
	}
	return false
}

// The status commit may have published a candidate since inventory was read.
func (p *reconcilePass) verifyUnpublished(ctx context.Context, ip netip.Addr) error {
	var live corev1.Service
	if err := p.Reader.Get(ctx, client.ObjectKeyFromObject(p.s), &live); err != nil {
		return errors.Join(err, p.disableAddress(ctx, addressFamily(ip), ip))
	}
	if live.UID != p.s.UID || live.ResourceVersion != p.s.ResourceVersion || confirmedPublication(&live, ip) {
		return errors.New("candidate publication changed, recheck")
	}
	return nil
}

func (p *reconcilePass) candidateTarget(f corev1.IPFamily) netip.Addr {
	want := p.request[f]
	if p.transferred(want) {
		return netip.Addr{}
	}
	return want
}

func (p *reconcilePass) prepareFamilies() {
	records := publicationRecords(p.s)
	for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
		if p.frozen[f] {
			continue
		}
		var want netip.Addr
		if p.action(f) == reconcileFamily {
			want = p.candidateTarget(f)
			if !want.IsValid() && p.inputReason == "" {
				p.inputReason, p.inputMessage = "VIPConflict", fmt.Sprintf("%s reserved for another user", p.request[f])
			}
		}
		fb := p.b.Families[f]
		if fb == nil {
			if !want.IsValid() {
				continue
			}
			fb = new(familyBinding)
			p.b.Families[f] = fb
		}
		*fb = fb.checkpoint(p.s, records[f], want)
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
	rulesByFamily := make(map[corev1.IPFamily]incus.Rules)
	if readErr == nil {
		missingByFamily := make(map[corev1.IPFamily][]listenerPort)
		for f, vip := range listenerFamilies(p.s, p.request, p.b) {
			subnet := subnets[f == corev1.IPv4Protocol]
			rules, warnings, missing := DesiredRules(p.s, f, subnet, p.Selector, nodes.Items, endpoints.Items)
			rulesByFamily[f] = rules
			if subnet.IsValid() && p.Recorder != nil {
				for _, warning := range warnings {
					// The broadcaster keys series by the entire related reference.
					// Keep Node identity stable across unrelated resourceVersion changes.
					related := &corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: warning.node.Name, UID: warning.node.UID}
					action := nodeAddressAction(vip, subnet, warning.matching)
					p.Recorder.Eventf(p.s, related, corev1.EventTypeWarning, "NodeAddressMismatch", action,
						"%s VIP %s: node %s has %d matching %s InternalIPs in %s", f, vip, warning.node.Name, warning.matching, f, subnet)
				}
			}
			if p.Recorder != nil {
				for _, listener := range missing {
					// The events.k8s.io broadcaster groups by action and ignores the note.
					action := fmt.Sprintf("ReconcileListener-%s-%s-%d", f, listener.protocol, listener.port)
					p.Recorder.Eventf(p.s, nil, corev1.EventTypeWarning, "NoEligibleBackends", action,
						"%s %s/%d has no eligible backends", f, listener.protocol, listener.port)
				}
			}
			if len(missing) > 0 {
				missingByFamily[f] = missing
			}
		}
		p.metrics.replaceListeners(p.s, missingByFamily)
	}
	var result error
	records := publicationRecords(p.s)
	for f, fb := range p.b.Families {
		want := p.candidateTarget(f)
		action := p.action(f)
		removed := action == releaseFamily
		// Freeze the handoff only. Never create or publish a replacement
		// here, but keep an independently authorized Current up to date.
		if p.maintainCurrent[f] && (action == reconcileFamily || action == maintainCurrent) {
			if readErr != nil {
				result = errors.Join(result, readErr)
			} else {
				result = errors.Join(result, p.ensure(ctx, f, fb.Current, rulesByFamily[f], false))
			}
			continue
		}
		// Recovery has already stopped removed families using every available hint.
		if p.frozen[f] || publishedOnly && removed || action == parkFamily {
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
		// A discovery failure must not keep obsolete forwarding active.
		decision := fb.decideSlot(want, p.blockCandidate[f])
		if decision.disable.IsValid() && p.snapshots != nil && !publishedOnly &&
			(p.s.Annotations[directKey(f)+"-claim"] != "" || p.transferred(fb.Candidate)) {
			if err := p.verifyUnpublished(ctx, fb.Candidate); err != nil {
				result = errors.Join(result, err)
				continue
			}
			decision = slotDecision{retire: fb.Candidate}
		}
		if addr := decision.disable; addr.IsValid() {
			result = errors.Join(result, p.disableAddress(ctx, f, addr))
		}
		if addr := decision.retire; addr.IsValid() {
			if err := p.retire(ctx, f, addr); err != nil {
				result = errors.Join(result, err)
			} else {
				fb.retired(addr, want, p.s)
				if !fb.Current.IsValid() && !fb.Candidate.IsValid() {
					delete(p.b.Families, f)
					continue
				}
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
				owned, err := p.store.owns(ctx, current)
				if err != nil {
					result = errors.Join(result, p.failure(f, current, err))
				} else if !owned {
					p.forgetPublication(f, current)
				}
			}
			result = errors.Join(result, p.failure(f, address, readErr))
			continue
		}
		rules := rulesByFamily[f]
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
		if decision.ensure.IsValid() {
			if err := p.ensure(ctx, f, fb.Candidate, rules, true); err != nil {
				result = errors.Join(result, err)
			} else if fb.canPublishCandidate(len(rules.Ports) > 0) {
				if p.candidateRules == nil {
					p.candidateRules = make(map[corev1.IPFamily]incus.Rules)
				}
				p.candidateRules[f] = rules
				p.published[f] = fb.Candidate
				p.tracked[fb.Candidate] = true
				fb.PreexistingIngress = false
			}
		}
	}
	return result
}

// The broadcaster keeps the initial note for a series. The related reference
// identifies the Node; the VIP, subnet and count distinguish its diagnoses.
func nodeAddressAction(vip netip.Addr, subnet netip.Prefix, count int) string {
	return fmt.Sprintf("CheckNodeIPs-%s-in-%s-count-%d", vip, subnet, count)
}

func (p *reconcilePass) ensure(ctx context.Context, f corev1.IPFamily, addr netip.Addr, rules incus.Rules, allowCreate bool) error {
	var err error
	if p.snapshots != nil {
		err = p.applyService(ctx, p.s, addr, rules, allowCreate && p.request[f] == addr)
	} else if allowCreate && p.request[f] == addr {
		err = p.store.ensure(ctx, addr, rules)
	} else {
		err = p.store.update(ctx, addr, rules)
	}
	if err != nil {
		if errors.Is(err, incus.ErrConflict) || errors.Is(err, incus.ErrNotFound) {
			// ETag and authorization conflicts alone do not prove loss.
			if p.snapshots != nil {
				if owned, probeErr := p.store.owns(ctx, addr); probeErr != nil || owned {
					return p.failure(f, addr, errors.Join(err, probeErr))
				}
			}
			p.metrics.released(p.store.reservation(addr))
			p.forgetPublication(f, addr)
		}
		return p.failure(f, addr, err)
	}
	p.metrics.observedOwned(p.store.reservation(addr))
	if len(rules.Ports) == 0 {
		p.warn(p.s, "NoEligibleBackends", fmt.Sprintf("%s VIP %s has no eligible backends", f, addr))
	}
	return nil
}
