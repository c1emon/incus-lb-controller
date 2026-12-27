package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *reconcileView) applyService(ctx context.Context, s *corev1.Service, ip netip.Addr, rules incus.Rules, create bool) error {
	snap, e := r.authorize(ctx, s, ip)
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
		snap, e = r.authorize(ctx, s, ip)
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
	snap, e := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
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
	facts := protection.Facts{Owner: protection.Present, Rules: protection.Present, Pending: protection.Absent, Impact: protection.Revoked, Prunable: s != nil, NoForwardingRisk: !r.forwardingRisk(snap.VIP)}
	if r.unresolved(snap.VIP) {
		facts.Pending = protection.Present
	}
	decision := facts.Decide(protection.Stop)
	if !decision.Allowed() {
		return errors.New(decision.Missing)
	}
	if decision.WholeVIP {
		n.Rules = incus.Rules{}
	}
	sent, err := r.execute(ctx, newMutation(snap, n), nil)
	if err != nil && !sent {
		n.Claims = n.Claims[:len(snap.Claims)]
		if snap.Owner.UID == "" {
			c = r.stopClaim(snap, c)
		} else {
			c = nil
		}
		err = r.emergencyFor(ctx, snap, n, c)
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
		if writeErr != nil || n.Index(string(c.UID)) < 0 {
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
		snap, e := r.Store.ReadVIP(ctx, r.DeploymentUID, ip)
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
			continue
		}
		live := r.forwardingService(ctx, s, b, snap)
		if snap.RulesKnown || live != nil || len(snap.Claims) > 0 {
			err = errors.Join(err, r.reduce(ctx, snap, live))
		}
	}
	return err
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
	if in.shutdown() || removedFromSpec(s, f) {
		return nil
	}
	records, sources := readPublications(s)
	committed := b != nil && b.Families[f] != nil && b.Families[f].Current == snap.VIP &&
		(records[f] != snap.VIP || b.Families[f].CurrentVersion == sources[snap.VIP].version)
	if committed && records[f].IsValid() && records[f] != snap.VIP && !r.permitsPrevious(s, snap, r.claims) {
		return nil
	}
	if (r.incompleteView || r.claims == nil) && !committed {
		return nil
	}
	if !committed && records[f] == snap.VIP {
		if r.checkRecovered(ctx, s, snap) != nil {
			return nil
		}
	} else if b != nil && len(snap.Rules.Ports) > 0 {
		if fb := b.Families[f]; fb != nil && fb.Candidate == snap.VIP {
			if _, err := r.authorize(ctx, s, snap.VIP); err != nil {
				return nil
			}
		}
	}
	return s
}

func (r *reconcileView) shrink(ctx context.Context) error {
	entries, e := r.Store.Reservations(ctx, r.DeploymentUID)
	for _, o := range entries {
		if !r.allowedAddress(o.VIP) || o.Owner.UID != "" && !r.WatchNamespaces.Contains(o.Owner.Namespace) {
			continue
		}
		snap, err := r.Store.ReadVIP(ctx, r.DeploymentUID, o.VIP)
		if err != nil || snap.Owner != o.Owner {
			e = errors.Join(e, err)
			continue
		}
		e = errors.Join(e, r.reduceOwner(ctx, snap))
	}
	return e
}

func (r *reconcileView) reduceOwner(ctx context.Context, snap incus.Snapshot) error {
	var live *corev1.Service
	if o := snap.Owner; o.UID != "" {
		var s corev1.Service
		err := r.Reader.Get(ctx, client.ObjectKey{Namespace: o.Namespace, Name: o.Name}, &s)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if err == nil && r.serviceOwner(&s) == o {
			b, _ := r.loadBinding(&s)
			live = r.forwardingService(ctx, &s, b, snap)
		}
	}
	return r.reduce(ctx, snap, live)
}
