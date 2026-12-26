package controller

import (
	"context"
	"errors"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"net/netip"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"slices"
	"strconv"
	"strings"
)

// A single pass owns a fresh view. Event indexes never authorize mutations.
func (r *Reconciler) view(ctx context.Context) (*Reconciler, error) {
	store, ok := r.Store.(SnapshotStore)
	if !ok {
		return r, nil
	}
	if r.pendingBindings == nil {
		r.pendingBindings = make(map[incus.Reservation]string)
	}
	if r.pendingClaims == nil {
		r.pendingClaims = make(map[types.UID]claimWrite)
	}
	pass := *r
	pass.snapshots = store
	pass.disputed = map[netip.Addr]bool{}
	for res := range r.pendingBindings {
		pass.disputed[res.VIP] = true
	}
	for _, w := range r.pendingClaims {
		pass.disputed[w.ip] = true
	}
	cs, e := r.listClaims(ctx)
	if e != nil {
		return &pass, e
	}
	pass.claims = cs.forScope(&pass)
	if r.watch != nil && !r.watch.HasSynced() {
		return &pass, errors.New("waiting for Claim ListWatch")
	}
	for _, c := range cs {
		if slices.Contains(c.Finalizers, pass.marker()) {
			pass.noteDispute(c)
		}
	}
	if e := pass.recoverDisputes(ctx); e != nil {
		return &pass, e
	}
	return &pass, nil
}
func (r *Reconciler) applyService(ctx context.Context, s *core.Service, ip netip.Addr, rules incus.Rules, create bool) error {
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
		if e = r.commit(ctx, snap, next, ""); e != nil {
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
		allowed.Spec.Ports = slices.DeleteFunc(allowed.Spec.Ports, func(port core.ServicePort) bool {
			return endpoint(c, string(port.Protocol), strconv.Itoa(int(port.Port)))
		})
		rules = retainedRules(allowed, rules)
	}
	n := snap.Clone()
	n.Rules = rules
	if err := r.commit(ctx, snap, n, ""); err != nil {
		return err
	}
	if len(rules.Ports) != requestedPorts {
		return errors.New("listener blocked by pending protection event")
	}
	return nil
}
func (r *Reconciler) checkPublication(ctx context.Context, s *core.Service, records map[core.IPFamily]netip.Addr, expected map[core.IPFamily]incus.Rules) error {
	if r.snapshots == nil {
		return nil
	}
	b, e := r.loadBinding(s)
	if e != nil || b == nil {
		return e
	}
	for f, fb := range b.Families {
		ip := fb.Candidate
		if !ip.IsValid() || ip != records[f] {
			continue
		}
		snap, err := r.authorize(ctx, s, ip)
		if err != nil || snap.Owner != r.serviceOwner(s) {
			return errors.Join(errors.New("candidate publication disputed"), err, r.closeVIP(ctx, r.serviceOwner(s), ip))
		}
		if rules, ok := expected[f]; ok && (!snap.RulesKnown || !incus.EqualRules(snap.Rules, rules)) {
			return errors.Join(errors.New("candidate forwarding changed before publication"), r.closeVIP(ctx, r.serviceOwner(s), ip))
		}
	}
	return nil
}
func (r *Reconciler) closeVIP(ctx context.Context, owner incus.ServiceOwner, ip netip.Addr) error {
	snap, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, ip)
	if e != nil || snap.Owner != owner || !snap.Exists {
		return e
	}
	return r.reduce(ctx, snap, nil)
}

// Remove stale NodePorts even when discovering new backends fails.
func retainedRules(s *core.Service, rules incus.Rules) incus.Rules {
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
func (r *Reconciler) reduce(ctx context.Context, snap incus.Snapshot, s *core.Service) error {
	if !snap.RulesKnown {
		return errors.New("cannot verify forwarding rules")
	}
	keep := retainedRules(s, snap.Rules)
	if incus.EqualRules(snap.Rules, keep) {
		return nil
	}
	// An uncertain write permits a full stop only. Leave unrelated VIPs
	// alone and preserve the owner and every outstanding protection.
	if r.unresolved(snap.VIP) {
		keep = incus.Rules{}
	}
	n := snap.Clone()
	n.Rules = keep
	direct := r.recordStop(ctx, snap, &n)
	err := r.commit(ctx, snap, n, "")
	if err == nil && r.notify != nil && slices.ContainsFunc(n.Claims, func(m incus.Mark) bool {
		return m.InvalidationPending != ""
	}) {
		r.notify(ctx, []string{snap.VIP.String()}, client.ObjectKey{})
	}
	for _, c := range direct {
		err = errors.Join(err, r.invalid(ctx, c))
	}
	return err
}
func (r *Reconciler) prune(ctx context.Context, s *core.Service) error {
	if r.snapshots == nil {
		return nil
	}
	b, _ := r.loadBinding(s)
	p := newReconcilePass(r, r.storeFor(s, b), s, b)
	var err error
	p.unrecorded, err = p.store.inventory(ctx)
	for ip := range p.shutdownTargets(err != nil) {
		if !r.allowedAddress(ip) {
			continue
		}
		snap, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, ip)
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
func (r *Reconciler) forwardingService(ctx context.Context, s *core.Service, b *binding, snap incus.Snapshot) *core.Service {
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

func (r *Reconciler) shrink(ctx context.Context) error {
	entries, e := r.Store.Reservations(ctx, r.DeploymentUID)
	for _, o := range entries {
		if !r.allowedAddress(o.VIP) || o.Owner.UID != "" && !r.WatchNamespaces.Contains(o.Owner.Namespace) {
			continue
		}
		snap, err := r.snapshots.ReadVIP(ctx, r.DeploymentUID, o.VIP)
		if err != nil || snap.Owner != o.Owner {
			e = errors.Join(e, err)
			continue
		}
		var live *core.Service
		if o.Owner.UID != "" {
			var s core.Service
			err = r.Reader.Get(ctx, client.ObjectKey{Namespace: o.Owner.Namespace, Name: o.Owner.Name}, &s)
			if client.IgnoreNotFound(err) != nil {
				e = errors.Join(e, err)
				continue
			}
			if err == nil && r.serviceOwner(&s) == o.Owner {
				b, _ := r.loadBinding(&s)
				live = r.forwardingService(ctx, &s, b, snap)
			}
		}
		e = errors.Join(e, r.reduce(ctx, snap, live))
	}
	return e
}

// A committed status alone cannot promote a candidate across authorization
// changes. The same test applies when part or all of the binding was lost.
func (r *Reconciler) verifyRecovered(ctx context.Context, s *core.Service, ip netip.Addr) error {
	if r.snapshots == nil {
		return nil
	}
	snap, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, ip)
	if r.unresolved(ip) {
		return incus.ErrUncertain
	}
	// A definitive loss belongs to the normal withdrawal path. Never
	// close a foreign listener or keep advertising it as ours.
	if errors.Is(e, incus.ErrConflict) || e == nil && (!snap.Exists || snap.Owner.UID != "" && snap.Owner != r.serviceOwner(s)) {
		// Losing the destination does not establish authorization for
		// retiring the old address. Withdraw ingress but retain both slots
		// if a transfer, release or deletion crossed the status commit.
		_, sources := readPublications(s)
		cs, err := r.listClaims(ctx)
		if err != nil {
			return errors.Join(errLostPublication, errDisputedPublication, err)
		}
		if uid := sources[ip].uid; uid != "" {
			c := cs.uid(uid)
			if c == nil || !r.scope(c) || c.DeletionTimestamp != nil || c.Spec.Intent == "Release" || !matches(c.Spec.ServiceRef, s) || address(c.Spec.VIP) != ip {
				return errors.Join(errLostPublication, errDisputedPublication)
			}
		}
		for _, c := range cs {
			if !released(c) && refers(c, ip) && (c.Spec.Intent == "Release" || c.DeletionTimestamp != nil || !matches(c.Spec.ServiceRef, s)) {
				return errors.Join(errLostPublication, errDisputedPublication)
			}
		}
		return nil
	}
	if e == nil && snap.Owner != r.serviceOwner(s) {
		return errDisputedPublication
	}
	if e != nil {
		return e
	}
	if e = r.checkRecovered(ctx, s, snap); e != nil {
		return errors.Join(errDisputedPublication, e, r.closeVIP(ctx, r.serviceOwner(s), ip))
	}
	return nil
}

var errDisputedPublication = errors.New("published candidate authorization disputed")
var errLostPublication = errors.New("published candidate lost ownership")

func (r *Reconciler) checkRecovered(ctx context.Context, s *core.Service, snap incus.Snapshot) error {
	cs, err := r.listClaims(ctx)
	if err != nil {
		return err
	}
	ip := snap.VIP
	_, sources := readPublications(s)
	if uid := sources[ip].uid; uid != "" {
		c := cs.uid(uid)
		if c == nil || snap.Index(uid) < 0 || !matches(c.Spec.ServiceRef, s) {
			return incus.ErrConflict
		}
	}
	return r.access(ctx, snap, cs, s, nil)
}

func (p *reconcilePass) verifyCandidates(ctx context.Context, s *core.Service, records map[core.IPFamily]netip.Addr) error {
	if p.snapshots == nil {
		return nil
	}
	candidates := map[core.IPFamily]netip.Addr{}
	for f, ip := range records {
		if !p.frozen[f] {
			candidates[f] = ip
		}
	}
	return p.checkPublication(ctx, s, candidates, p.candidateRules)
}

// An unbound VIP is never a legitimate forwarding source. Stop first so
// that binding, repairing or confirming it cannot erase interruption evidence.
func (r *Reconciler) safeSnapshot(ctx context.Context, ip netip.Addr) (incus.Snapshot, error) {
	s, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, ip)
	if e != nil || !s.Exists || s.Owner.UID != "" {
		return s, e
	}
	if !s.RulesKnown {
		return s, errors.New("unknown rules on unbound VIP")
	}
	if incus.EqualRules(s.Rules, incus.Rules{}) {
		if s.Unmarked() {
			// Loss of both identities can look like an empty reservation.
			// Do not hide a missing current user by restoring only the Claim.
			return s, r.verifyNoUser(ctx, ip)
		}
		return s, nil
	}
	if e = r.reduce(ctx, s, nil); e != nil {
		if errors.Is(e, incus.ErrConflict) {
			return s, errors.New("conditional stop conflicted, recheck unbound VIP")
		}
		return s, e
	}
	return s, errors.New("unexpected forwarding stopped, recheck protection")
}
