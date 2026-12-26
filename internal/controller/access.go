package controller

import (
	"context"
	"errors"
	"fmt"
	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"net/netip"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"slices"
)

type SnapshotStore interface {
	ReadVIP(context.Context, string, netip.Addr) (incus.Snapshot, error)
	Commit(context.Context, incus.Snapshot, incus.Snapshot, string) error
	Unresolved(netip.Addr) bool
	UnresolvedOperation(netip.Addr) string
}

var _ SnapshotStore = (*incus.Client)(nil)

func (r *Reconciler) marker() string { return Finalizer + "-" + r.DeploymentUID }
func (r *Reconciler) scope(c *claim) bool {
	s := c.Spec
	ip, e := netip.ParseAddr(s.VIP)
	if e != nil || !r.allowedAddress(ip) || s.ServiceRef != nil && !r.WatchNamespaces.Contains(s.ServiceRef.Namespace) {
		return false
	}
	if s.LoadBalancerClass != LoadBalancerClass && (s.LoadBalancerClass != "" || s.ReleasePolicy == "Explicit") {
		return false
	}
	if s.ReleasePolicy == "Explicit" {
		return s.Requester != "" && s.RequestID != "" && len(c.Finalizers) == 1
	}
	return len(c.Finalizers) == 0 && c.Status == (receipt{}) || len(c.Finalizers) == 1 && c.Finalizers[0] == r.marker()
}
func (cs claimSet) uid(uid string) *claim {
	for _, c := range cs {
		if string(c.UID) == uid {
			return c
		}
	}
	return nil
}
func address(raw string) netip.Addr { a, _ := netip.ParseAddr(raw); return a }
func (c claimSet) forScope(r *Reconciler) claimSet {
	out := claimSet{}
	for name, x := range c {
		if r.scope(x) {
			out[name] = x
		}
	}
	return out
}
func compatible(a, b *v.ServiceReference) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Name == b.Name && a.Namespace == b.Namespace && (a.UID == "" || b.UID == "" || a.UID == b.UID)
}
func refers(c *claim, ip netip.Addr) bool {
	return address(c.Status.CurrentVIP) == ip || address(c.Status.CandidateVIP) == ip || address(c.Status.RetiringVIP) == ip
}
func released(c *claim) bool {
	return c.Spec.Intent == "Release" && c.Status.Result == "Released" && c.Status.RequestID == c.Spec.RequestID && c.Generation == c.Status.ObservedGeneration
}
func (r *Reconciler) services(ctx context.Context) ([]core.Service, error) {
	ns := []string(r.WatchNamespaces)
	if len(ns) == 0 {
		ns = []string{""}
	}
	var services []core.Service
	for _, n := range ns {
		var list core.ServiceList
		if e := r.Reader.List(ctx, &list, client.InNamespace(n)); e != nil {
			return nil, e
		}
		services = append(services, list.Items...)
	}
	return services, nil
}

func (r *Reconciler) userEvidence(s *core.Service, ip netip.Addr) bool {
	if b, _ := r.loadBinding(s); b != nil {
		if fb := b.Families[addressFamily(ip)]; fb != nil && fb.Current == ip {
			return true
		}
	}
	return Managed(s, r.WatchNamespaces) && confirmedPublication(s, ip)
}

func (r *Reconciler) verifyNoUser(ctx context.Context, ip netip.Addr) error {
	services, err := r.services(ctx)
	if err != nil {
		return err
	}
	for i := range services {
		if r.userEvidence(&services[i], ip) {
			return errors.New("ownerless VIP still has a current binding or publication")
		}
	}
	return nil
}

// Check all eligible applicants together. An unresolved first allocation
// request cannot exclude the Service whose allocation it needs to verify.
func (r *Reconciler) access(ctx context.Context, snap incus.Snapshot, cs claimSet, svc *core.Service, target *claim) error {
	ip := snap.VIP
	if r.unresolved(ip) {
		return incus.ErrUncertain
	}
	if snap.Unmarked() {
		return errors.New("unmarked VIP requires recovery of existing protection")
	}
	var active, applicants []*v.ServiceReference
	var wanted *v.ServiceReference
	if svc != nil {
		if snap.Exists && snap.Owner.UID != "" && snap.Owner != r.serviceOwner(svc) {
			return incus.ErrConflict
		}
		wanted = &v.ServiceReference{Namespace: svc.Namespace, Name: svc.Name, UID: svc.UID}
	} else {
		wanted = target.Spec.ServiceRef
	}
	if snap.Owner.UID != "" {
		active = append(active, &v.ServiceReference{Namespace: snap.Owner.Namespace, Name: snap.Owner.Name, UID: types.UID(snap.Owner.UID)})
	}
	for _, m := range snap.Claims {
		c := cs.uid(m.UID)
		if c == nil || !r.scope(c) || m.InvalidationPending != "" || c.Spec.Intent == "Release" || c.DeletionTimestamp != nil || c.Status.Result == "Unknown" || c.Status.Result == "Invalidated" {
			return incus.ErrConflict
		}
		// A second edit may supersede a committed destination before
		// either side rotates its slots. Only its actual user can finish it.
		committed := svc != nil && snap.Owner == r.serviceOwner(svc) && c.Spec.ReleasePolicy == "OnDelete" &&
			c.Status.Result == "Reserved" && c.Status.ObservedGeneration == m.Generation && m.Generation < c.Generation &&
			refers(c, ip) && matches(c.Spec.ServiceRef, svc) && confirmedPublication(svc, ip)
		if !committed && address(c.Spec.VIP) != ip {
			return incus.ErrConflict
		}
		if !committed && c.Generation != m.Generation && !(svc != nil && c.Spec.Intent == "Reserve" && m.Generation+1 == c.Generation &&
			sameRound(c) && history(c) == first && refers(c, ip) && matches(c.Spec.ServiceRef, svc)) {
			return incus.ErrConflict
		}
		// A rebuilt marker cannot prove continuity. The Service key may
		// run before the Claim key has reported the lost history.
		if c.Spec.Intent == "Reserve" && (c.Status.Result == "" || history(c) == lost) {
			return incus.ErrConflict
		}
		active = append(active, c.Spec.ServiceRef)
	}
	eligible := func(ref *v.ServiceReference) bool {
		return !slices.ContainsFunc(active, func(a *v.ServiceReference) bool { return !compatible(a, ref) })
	}
	if !eligible(wanted) {
		return incus.ErrConflict
	}
	waiting := false
	for _, c := range cs {
		if released(c) || snap.Index(string(c.UID)) >= 0 {
			continue
		}
		if refers(c, ip) {
			return fmt.Errorf("missing protection %s", c.Name)
		}
		if address(c.Spec.VIP) != ip || !r.scope(c) {
			continue
		}
		if c.Spec.Intent == "Release" || c.Spec.ReleasePolicy == "Explicit" && (c.DeletionTimestamp != nil || c.Status.Result == "Invalidated" || history(c) != first) {
			return incus.ErrConflict
		}
		if c.DeletionTimestamp != nil || c.Spec.RequireAllocated || !eligible(c.Spec.ServiceRef) {
			continue
		}
		applicants = append(applicants, c.Spec.ServiceRef)
		waiting = true
	}
	if snap.Owner.UID == "" {
		services, e := r.services(ctx)
		if e != nil {
			return e
		}
		scoped := cs.forScope(r)
		for i := range services {
			x := &services[i]
			if svc != nil && x.UID != svc.UID {
				// A surviving Claim alone does not prove that the previous
				// user exited. Its owner fields may have been lost separately.
				if r.userEvidence(x, ip) {
					return incus.ErrConflict
				}
			}
			if !Managed(x, r.WatchNamespaces) || x.DeletionTimestamp != nil || ValidatePorts(x) != nil || sourceRestriction(x) != "" {
				continue
			}
			req, _ := scoped.resolve(x, r.Allowed)
			ref := &v.ServiceReference{Namespace: x.Namespace, Name: x.Name, UID: x.UID}
			if req[addressFamily(ip)] == ip && eligible(ref) {
				applicants = append(applicants, ref)
			}
		}
	}
	for i, a := range applicants {
		for _, b := range applicants[i+1:] {
			if !compatible(a, b) {
				return incus.ErrConflict
			}
		}
	}
	if svc != nil && waiting {
		return incus.ErrConflict
	}
	return nil
}

// A historical Current can now be a new, unpublished candidate at the
// same IP. Without a matching publication it cannot inherit an exemption
// from a transferred reservation solely because the Service UID matches.
func (r *Reconciler) permitsPrevious(s *core.Service, snap incus.Snapshot, cs claimSet) bool {
	records, sources := readPublications(s)
	published := records[addressFamily(snap.VIP)]
	for _, m := range snap.Claims {
		c := cs.uid(m.UID)
		if c == nil || !r.scope(c) {
			return false
		}
		// During a contested switch the Claim itself can still prove
		// which allocation preceded the disputed status commit.
		// The same Claim can move back and forth. Its published
		// destination must be newer than the mark on the old VIP.
		source := sources[published]
		previous := c.Spec.ReleasePolicy == "OnDelete" && source.uid == m.UID &&
			address(c.Status.CurrentVIP) == snap.VIP && c.Status.CurrentVIPGeneration == m.Generation &&
			address(c.Status.CandidateVIP) == published && m.Generation < source.generation && source.generation <= c.Generation
		if !previous && !matches(c.Spec.ServiceRef, s) {
			return false
		}
	}
	return true
}

func (r *Reconciler) authorize(ctx context.Context, s *core.Service, ip netip.Addr) (incus.Snapshot, error) {
	snap, e := r.safeSnapshot(ctx, ip)
	if e != nil {
		return snap, e
	}
	cs, e := r.listClaims(ctx)
	if e != nil {
		return snap, e
	}
	var live core.Service
	if e = r.Reader.Get(ctx, client.ObjectKeyFromObject(s), &live); e != nil {
		return snap, e
	}
	if live.UID != s.UID || live.ResourceVersion != s.ResourceVersion || live.DeletionTimestamp != nil || !Managed(&live, r.WatchNamespaces) {
		return snap, errors.New("Service changed during allocation")
	}
	b, e := r.loadBinding(&live)
	if e != nil || b == nil {
		return snap, errors.New("missing durable binding")
	}
	f := addressFamily(ip)
	fb := b.Families[f]
	if fb == nil || !slices.Contains(fb.addresses(), ip) {
		return snap, incus.ErrConflict
	}
	if snap.Owner == r.serviceOwner(s) && fb.Current == ip {
		if published := publicationRecords(&live)[f]; published.IsValid() && published != ip && !r.permitsPrevious(&live, snap, cs) {
			return snap, incus.ErrConflict
		}
		for _, c := range cs {
			if refers(c, ip) && !released(c) && snap.Index(string(c.UID)) < 0 && c.Spec.Intent != "Release" {
				return snap, errors.New("missing protection on current VIP")
			}
		}
		for _, m := range snap.Claims {
			c := cs.uid(m.UID)
			if c == nil || c.Spec.ReleasePolicy == "Explicit" && !matches(c.Spec.ServiceRef, s) {
				return snap, incus.ErrConflict
			}
		}
		if r.unresolved(ip) {
			return snap, incus.ErrUncertain
		}
		return snap, nil
	}
	scoped := cs.forScope(r)
	req, _ := scoped.resolve(&live, r.Allowed)
	if req[f] != ip {
		return snap, incus.ErrConflict
	}
	if name := s.Annotations[directKey(f)+"-claim"]; name != "" {
		a, b := r.claims[name], scoped[name]
		if a == nil || b == nil || a.UID != b.UID || a.Generation != b.Generation || snap.Index(string(b.UID)) < 0 {
			return snap, incus.ErrConflict
		}
	}
	return snap, r.access(ctx, snap, cs, s, nil)
}
