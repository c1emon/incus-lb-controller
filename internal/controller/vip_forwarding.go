package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *reconcileView) applyService(ctx context.Context, s *corev1.Service, ip netip.Addr, rules incus.Rules, create bool) error {
	if r.unresolved(ip) {
		return incus.ErrUncertain
	}
	snap, e := r.serviceSource(ctx, s, ip)
	if errors.Is(e, errSourceRead) {
		return e
	}
	if e != nil {
		if b, _ := r.loadBinding(s); b != nil {
			if fb := b.Families[addressFamily(ip)]; fb != nil && ip == fb.Candidate {
				return errors.Join(e, r.closeVIP(ctx, r.serviceOwner(s), ip))
			}
		}
		return e
	}
	if !snap.Exists || snap.Owner.UID == "" {
		if !create {
			return incus.ErrNotFound
		}
		next := snap.Clone()
		next.Exists = true
		next.Owner = r.serviceOwner(s)
		next.Rules = incus.Rules{}
		if e = r.commit(ctx, snap, next, nil); e != nil {
			return e
		}
		snap, e = r.serviceSource(ctx, s, ip)
		if e != nil {
			return e
		}
	}
	if snap.Owner != r.serviceOwner(s) {
		return incus.ErrConflict
	}
	// The prune PUT may have conflicted, or the rules may have drifted
	// after prune. Never overwrite stale forwarding without its evidence.
	if !incus.EqualRules(snap.Rules, retainedRules(s, snap.Rules)) {
		return errors.Join(errors.New("stale forwarding, recheck before updating"), r.reduce(ctx, snap, s))
	}
	// A pending event on an established Current must not reopen that
	// endpoint or prevent unrelated ports from tracking backend changes.
	requestedPorts := len(rules.Ports)
	for _, mark := range snap.Claims {
		if mark.InvalidationPending == "" {
			continue
		}
		c := r.claims.uid(mark.UID)
		if c == nil || c.Spec.Protocol == "" {
			return incus.ErrConflict
		}
		allowed := s.DeepCopy()
		allowed.Spec.Ports = slices.DeleteFunc(allowed.Spec.Ports, func(port corev1.ServicePort) bool {
			return endpoint(c, string(port.Protocol), strconv.Itoa(int(port.Port)))
		})
		rules = retainedRules(allowed, rules)
	}
	n := snap.Clone()
	n.Rules = rules
	if err := r.commit(ctx, snap, n, nil); err != nil {
		return err
	}
	if len(rules.Ports) != requestedPorts {
		return errors.New("listener blocked by pending protection event")
	}
	return nil
}

func (r *reconcileView) closeVIP(ctx context.Context, owner incus.ServiceOwner, ip netip.Addr) error {
	snap, e := r.observeVIP(ctx, ip)
	if e != nil || snap.Owner != owner || !snap.Exists {
		return e
	}
	return r.reduce(ctx, snap, nil)
}

// Remove stale NodePorts even when discovering new backends fails.
func retainedRules(s *corev1.Service, rules incus.Rules) incus.Rules {
	var keep incus.Rules
	if s == nil {
		return keep
	}
	targets := map[string]string{}
	for _, b := range rules.Backends {
		if _, dup := targets[b.Name]; dup {
			return keep
		}
		targets[b.Name] = b.TargetPort
	}
	used := map[string]bool{}
	for _, p := range rules.Ports {
		for _, port := range s.Spec.Ports {
			if strings.ToLower(string(port.Protocol)) != p.Protocol || strconv.Itoa(int(port.Port)) != p.ListenPort {
				continue
			}
			if len(p.TargetBackend) == 0 || slices.ContainsFunc(p.TargetBackend, func(name string) bool { return targets[name] != strconv.Itoa(int(port.NodePort)) }) {
				break
			}
			keep.Ports = append(keep.Ports, p)
			for _, name := range p.TargetBackend {
				used[name] = true
			}
			break
		}
	}
	for _, b := range rules.Backends {
		if used[b.Name] {
			keep.Backends = append(keep.Backends, b)
		}
	}
	return keep
}

func (r *reconcileView) reduce(ctx context.Context, snap incus.Snapshot, s *corev1.Service) error {
	return r.reduceFor(ctx, snap, s, r.initiator)
}
func (r *reconcileView) reduceFor(ctx context.Context, snap incus.Snapshot, s *corev1.Service, c *claim) error {
	if !snap.RulesKnown || !snap.Exists || snap.Owner.DeploymentUID != r.DeploymentUID || !r.allowedAddress(snap.VIP) {
		return errors.New("cannot verify forwarding rules")
	}
	keep := retainedRules(s, snap.Rules)
	if incus.EqualRules(snap.Rules, keep) {
		return nil
	}
	n := snap.Clone()
	n.Rules = keep
	// Attribute events to the unsafe subset before expanding a physical stop.
	confirmed := r.recordStop(ctx, snap, &n)
	risk := r.dispute(snap.VIP)
	facts := protection.Facts{
		Owner: protection.Present, Rules: protection.Present, Impact: protection.Revoked,
		Pending: protection.Seen(risk != noDispute), NoForwardingRisk: risk < mayAffectForwarding, Prunable: s != nil,
	}
	decision := facts.Decide(protection.Stop)
	if !decision.Allowed() {
		return errors.New(decision.Missing)
	}
	if decision.WholeVIP {
		n.Rules = incus.Rules{}
	}
	c = r.stopClaim(snap, c)
	sent, err := r.execute(ctx, newMutation(snap, n), c)
	if err != nil && !sent {
		n.Claims = n.Claims[:len(snap.Claims)]
		err = r.emergency(ctx, snap, n, c)
	}
	if err == nil && r.notify != nil && slices.ContainsFunc(n.Claims, func(m incus.Mark) bool {
		return m.InvalidationPending != ""
	}) {
		r.notify(ctx, []string{snap.VIP.String()}, client.ObjectKey{})
	}
	// Only a verified successful PUT carrying this member can substitute for
	// a direct invalidation. Never lose a known interruption on write failure.
	writeErr := err
	for _, c := range confirmed {
		i := n.Index(string(c.UID))
		if writeErr != nil || i < 0 || n.Claims[i].Generation != protectionGeneration(c) || n.Claims[i].InvalidationPending != "Confirmed" {
			err = errors.Join(err, r.persistInterruption(ctx, c))
		}
	}
	return err
}

func (r *reconcileView) prune(ctx context.Context, s *corev1.Service) error {
	b, _ := r.loadBinding(s)
	p := newReconcilePass(r, r.storeFor(s), s, b)
	var err error
	p.unrecorded, err = p.store.inventory(ctx)
	for ip := range p.shutdownTargets(err != nil) {
		if !r.allowedAddress(ip) {
			continue
		}
		snap, e := r.observeVIP(ctx, ip)
		if errors.Is(e, incus.ErrConflict) {
			continue
		}
		if e != nil {
			err = errors.Join(err, e)
			continue
		}
		if snap.Exists && snap.Owner.UID == "" {
			// A missing user identity cannot legitimize any forwarding.
			err = errors.Join(err, r.reduce(ctx, snap, nil))
			continue
		}
		if snap.Owner != r.serviceOwner(s) {
			// A different same-deployment owner is not a successor
			// while an explicit hold excludes that user. Reduce only
			// under the actual Incus identity, never the queued Service.
			if r.excludedOwner(snap) {
				err = errors.Join(err, r.reduce(ctx, snap, nil))
			}
			continue
		}
		live := r.forwardingService(ctx, s, b, snap)
		if snap.RulesKnown || live != nil || len(snap.Claims) > 0 {
			err = errors.Join(err, r.reduce(ctx, snap, live))
		}
	}
	return err
}

func (r *reconcileView) excludedOwner(snap incus.Snapshot) bool {
	if snap.Owner.DeploymentUID != r.DeploymentUID || snap.Owner.UID == "" || !r.WatchNamespaces.Contains(snap.Owner.Namespace) {
		return false
	}
	for _, c := range r.stopClaims(snap.VIP) {
		if c.Spec.Intent != lbapi.IntentReserve || address(c.Spec.VIP) != snap.VIP || !r.identified(c) || !sameRound(c) || ownerMatches(c, snap.Owner) {
			continue
		}
		state := requestFacts(c).Derive()
		if state.History == protection.Confirmed || state.History == protection.Invalidated {
			return true
		}
	}
	return false
}

// Called only after verifying the complete Incus owner. A failed Claim
// LIST permits pruning Current, but cannot authorize a pending handoff.
func (r *reconcileView) forwardingService(ctx context.Context, s *corev1.Service, b *binding, snap incus.Snapshot) *corev1.Service {
	in := r.classify(s)
	f := addressFamily(snap.VIP)
	if in.leaving {
		source := bindingCleanup
		if b != nil && b.Families[f] != nil && slices.Contains(b.Families[f].addresses(), snap.VIP) {
			source = slotCleanup
		}
		r.metrics.setCleanup(snap.Reservation, source, true)
		return nil
	}
	if in.shutdown() || removedFromSpec(s, f) || r.excludedOwner(snap) {
		return nil
	}
	records, sources := readPublications(s)
	committed := b != nil && b.Families[f] != nil && b.Families[f].Current == snap.VIP &&
		(records[f] != snap.VIP || b.Families[f].CurrentVersion == sources[snap.VIP].version)
	if committed && records[f].IsValid() && records[f] != snap.VIP && !r.permitsPrevious(s, snap, r.claims) {
		return nil
	}
	if committed {
		return s
	}
	// Retaining an already published listener only needs its proven
	// owner and current authorization. An inventory or point-read outage
	// still prohibits promotion, dispatch and new publication.
	if records[f] == snap.VIP {
		cs, err := r.listClaims(ctx)
		if err != nil || r.checkRecovered(ctx, s, snap, cs) != nil {
			return nil
		}
		return s
	}
	if r.incompleteView || r.claims == nil {
		return nil
	}
	if b != nil && len(snap.Rules.Ports) > 0 {
		if fb := b.Families[f]; fb != nil && fb.Candidate == snap.VIP {
			cs, err := r.listClaims(ctx)
			if err != nil || r.checkServiceSource(ctx, s, b, snap, cs, nil) != nil {
				return nil
			}
		}
	}
	return s
}

func (r *reconcileView) shrink(ctx context.Context) error {
	// Check the queue item's addresses independently of the network
	// inventory. LIST can fail even when ReadVIP and the owner are readable.
	seen, err := r.shrinkClaim(ctx, r.initiator, false)
	entries, e := r.Store.Reservations(ctx, r.DeploymentUID)
	for _, o := range entries {
		if seen[o.VIP] || !r.allowedAddress(o.VIP) || o.Owner.UID != "" && !r.WatchNamespaces.Contains(o.Owner.Namespace) {
			continue
		}
		seen[o.VIP] = true
		err = errors.Join(err, r.shrinkVIP(ctx, o.VIP, &o.Owner))
	}
	return errors.Join(err, e)
}

func (r *reconcileView) shrinkClaim(ctx context.Context, c *claim, disputedOnly bool) (map[netip.Addr]bool, error) {
	seen := map[netip.Addr]bool{}
	if c == nil {
		return seen, nil
	}
	var err error
	for ip := range claimVIPs(c) {
		if !r.protectionAddress(c, ip) {
			continue
		}
		r.observeOperations(claimSet{c.Name: c}, nil, terminalKey{})
		if !disputedOnly || r.unresolved(ip) {
			seen[ip] = true
			err = errors.Join(err, r.shrinkVIP(ctx, ip, nil))
		}
	}
	return seen, err
}

func (r *reconcileView) blockedClaim(ctx context.Context, c *claim) error {
	_, err := r.shrinkClaim(ctx, c, true)
	return errors.Join(incus.ErrUncertain, err, r.withdrawReceipt(ctx, c, incus.ErrUncertain))
}

func (r *reconcileView) shrinkVIP(ctx context.Context, ip netip.Addr, expected *incus.ServiceOwner) error {
	snap, err := r.observeVIP(ctx, ip)
	if err != nil || !snap.Exists {
		return err
	}
	o := snap.Owner
	if snap.VIP != ip || o.DeploymentUID != r.DeploymentUID || expected != nil && o != *expected ||
		o.UID != "" && !r.WatchNamespaces.Contains(o.Namespace) {
		return incus.ErrConflict
	}
	return r.reduceOwner(ctx, snap)
}

func (r *reconcileView) reduceOwner(ctx context.Context, snap incus.Snapshot) error {
	if snap.Owner.UID == "" {
		return r.reduce(ctx, snap, nil)
	}
	s, err := r.stopOwner(ctx, snap.Owner)
	if err != nil {
		return err
	}
	if s == nil {
		return r.reduce(ctx, snap, nil)
	}
	r.observeOperations(nil, []corev1.Service{*s}, terminalKey{})
	b, _ := r.loadBinding(s)
	return r.reduce(ctx, snap, r.forwardingService(ctx, s, b, snap))
}

// A partial list can supply a concrete object for pruning. The caller
// must still match the full Incus owner before using it.
func (r *reconcileView) listedStopService(ctx context.Context, key client.ObjectKey, readErr error) (*corev1.Service, error) {
	services, listErr := r.serviceInventory(ctx)
	for i := range services {
		if client.ObjectKeyFromObject(&services[i]) == key && services[i].UID != "" {
			return &services[i], nil
		}
	}
	return nil, errors.Join(readErr, listErr)
}

func (r *reconcileView) stopOwner(ctx context.Context, o incus.ServiceOwner) (*corev1.Service, error) {
	var s corev1.Service
	key := client.ObjectKey{Namespace: o.Namespace, Name: o.Name}
	err := r.Reader.Get(ctx, key, &s)
	if client.IgnoreNotFound(err) != nil {
		listed, e := r.listedStopService(ctx, key, err)
		if e != nil || r.serviceOwner(listed) != o {
			return nil, errors.Join(err, e)
		}
		return listed, nil
	}
	if err != nil || r.serviceOwner(&s) != o {
		return nil, nil
	}
	return &s, nil
}
