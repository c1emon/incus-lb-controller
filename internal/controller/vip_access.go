package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *reconcileView) services(ctx context.Context) ([]corev1.Service, error) {
	services, err := r.serviceInventory(ctx)
	if err != nil {
		return nil, err
	}
	return services, nil
}

// Partial results can prove a risk or a specific UID match, never absence.
func (r *reconcileView) serviceInventory(ctx context.Context) ([]corev1.Service, error) {
	ns := []string(r.WatchNamespaces)
	if len(ns) == 0 {
		ns = []string{""}
	}
	var services []corev1.Service
	var failures error
	for _, n := range ns {
		var list corev1.ServiceList
		if e := r.Reader.List(ctx, &list, client.InNamespace(n)); e != nil {
			failures = errors.Join(failures, e)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		services = append(services, list.Items...)
	}
	return services, failures
}

func (r *reconcileView) userEvidence(s *corev1.Service, ip netip.Addr) bool {
	if b, _ := r.loadBinding(s); b != nil {
		if fb := b.Families[addressFamily(ip)]; fb != nil && fb.Current == ip {
			return true
		}
	}
	return Managed(s, r.WatchNamespaces) && confirmedPublication(s, ip)
}

func (r *reconcileView) verifyNoUser(ctx context.Context, ip netip.Addr) error {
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
func (r *reconcileView) access(ctx context.Context, snap incus.Snapshot, cs claimSet, svc *corev1.Service, target *claim) error {
	ip := snap.VIP
	if r.unresolved(ip) {
		return incus.ErrUncertain
	}
	return r.checkApplicants(ctx, snap, cs, svc, target, nil)
}

func (r *reconcileView) checkApplicants(ctx context.Context, snap incus.Snapshot, cs claimSet, svc *corev1.Service, target *claim, services []corev1.Service) error {
	ip := snap.VIP
	if snap.Unmarked() {
		return errors.New("unmarked VIP requires recovery of existing protection")
	}
	var active, applicants []*lbapi.ServiceReference
	var wanted *lbapi.ServiceReference
	if svc != nil {
		if snap.Exists && snap.Owner.UID != "" && snap.Owner != r.serviceOwner(svc) {
			return incus.ErrConflict
		}
		wanted = &lbapi.ServiceReference{Namespace: svc.Namespace, Name: svc.Name, UID: svc.UID}
	} else {
		wanted = target.Spec.ServiceRef
	}
	if snap.Owner.UID != "" {
		active = append(active, &lbapi.ServiceReference{Namespace: snap.Owner.Namespace, Name: snap.Owner.Name, UID: types.UID(snap.Owner.UID)})
	}
	for _, m := range snap.Claims {
		c := cs.uid(m.UID)
		if c == nil || !r.scope(c) || m.InvalidationPending != "" || c.Spec.Intent == lbapi.IntentRelease || c.DeletionTimestamp != nil || c.Status.Result == lbapi.ResultUnknown || c.Status.Result == lbapi.ResultInvalidated {
			return incus.ErrConflict
		}
		// A second edit may supersede a committed destination before
		// either side rotates its slots. Only its actual user can finish it.
		committed := svc != nil && snap.Owner == r.serviceOwner(svc) && c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete &&
			c.Status.Result == lbapi.ResultReserved && c.Status.ObservedGeneration == m.Generation && m.Generation < c.Generation &&
			refers(c, ip) && matches(c.Spec.ServiceRef, svc) && confirmedPublication(svc, ip)
		if !committed && address(c.Spec.VIP) != ip {
			return incus.ErrConflict
		}
		if !committed && c.Generation != m.Generation && !(svc != nil && c.Spec.Intent == lbapi.IntentReserve && m.Generation+1 == c.Generation &&
			sameRound(c) && requestFacts(c).Derive().History == protection.First && refers(c, ip) && matches(c.Spec.ServiceRef, svc)) {
			return incus.ErrConflict
		}
		// A rebuilt marker cannot prove continuity. The Service key may
		// run before the Claim key has reported the lost history.
		if c.Spec.Intent == lbapi.IntentReserve && (!r.identified(c) || c.Status.Result == "" || requestFacts(c).Derive().History == protection.Unknown || requestFacts(c).Derive().History == protection.Invalidated) {
			return incus.ErrConflict
		}
		active = append(active, c.Spec.ServiceRef)
	}
	eligible := func(ref *lbapi.ServiceReference) bool {
		return !slices.ContainsFunc(active, func(a *lbapi.ServiceReference) bool { return !compatible(a, ref) })
	}
	if !eligible(wanted) {
		return incus.ErrConflict
	}
	waiting := false
	for _, c := range cs {
		if released(c) || snap.Index(string(c.UID)) >= 0 {
			continue
		}
		if responsible(c, ip) {
			return fmt.Errorf("missing protection %s", c.Name)
		}
		if address(c.Spec.VIP) != ip || !r.scope(c) {
			continue
		}
		if c.DeletionTimestamp != nil && c.Spec.Intent == lbapi.IntentReserve && sameRound(c) &&
			c.Status.Result == lbapi.ResultRejected && c.Status.CurrentVIP == "" && c.Status.CandidateVIP == "" && c.Status.RetiringVIP == "" {
			// A rejected first request with no mark has no protection to extend.
			continue
		}
		if c.Spec.Intent == lbapi.IntentRelease || c.Spec.ReleasePolicy == lbapi.ReleasePolicyExplicit && (c.DeletionTimestamp != nil || c.Status.Result == lbapi.ResultInvalidated || requestFacts(c).Derive().History != protection.First) {
			return incus.ErrConflict
		}
		if c.DeletionTimestamp != nil || c.Spec.RequireAllocated || !eligible(c.Spec.ServiceRef) {
			continue
		}
		applicants = append(applicants, c.Spec.ServiceRef)
		waiting = true
	}
	if snap.Owner.UID == "" {
		if services == nil {
			var e error
			services, e = r.services(ctx)
			if e != nil {
				return e
			}
		}
		scoped := cs.forScope(r.Reconciler)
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
			ref := &lbapi.ServiceReference{Namespace: x.Namespace, Name: x.Name, UID: x.UID}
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
func (r *reconcileView) permitsPrevious(s *corev1.Service, snap incus.Snapshot, cs claimSet) bool {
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
		previous := c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && source.uid == m.UID &&
			address(c.Status.CurrentVIP) == snap.VIP && c.Status.CurrentVIPGeneration == m.Generation &&
			address(c.Status.CandidateVIP) == published && m.Generation < source.generation && source.generation <= c.Generation
		if !previous && !matches(c.Spec.ServiceRef, s) {
			return false
		}
	}
	return true
}

// Source validity and the right to make progress are distinct. An
// unrelated pending write alone is not a reason to close a listener.
func (r *reconcileView) serviceSource(ctx context.Context, s *corev1.Service, ip netip.Addr) (incus.Snapshot, error) {
	snap, e := r.safeSnapshot(ctx, ip)
	if e != nil {
		return snap, e
	}
	cs, e := r.listClaims(ctx)
	if e != nil {
		return snap, e
	}
	return snap, r.checkLiveSource(ctx, s, snap, cs)
}

// Temporary failure of the final point read blocks the checkpoint.
// It is not evidence of a revoked candidate.
var errSourceRead = errors.New("cannot verify current Service version")
var errStaleService = errors.New("Service changed during allocation")

func (r *reconcileView) checkLiveSource(ctx context.Context, s *corev1.Service, snap incus.Snapshot, cs claimSet) error {
	var live corev1.Service
	if e := r.Reader.Get(ctx, client.ObjectKeyFromObject(s), &live); e != nil {
		if client.IgnoreNotFound(e) != nil {
			return errors.Join(errSourceRead, e)
		}
		return e
	}
	if live.UID == s.UID && live.ResourceVersion != s.ResourceVersion && live.DeletionTimestamp == nil && Managed(&live, r.WatchNamespaces) {
		// This pass lost its write authority. The new version may already
		// have promoted this listener, so it is not evidence for a stop.
		return errStaleService
	}
	if live.UID != s.UID || live.DeletionTimestamp != nil || !Managed(&live, r.WatchNamespaces) {
		return incus.ErrConflict
	}
	b, e := r.loadBinding(&live)
	if e != nil || b == nil {
		return errors.New("missing durable binding")
	}
	return r.checkServiceSource(ctx, &live, b, snap, cs, nil)
}

// Publication and dispatch must authorize the same source against the latest
// service version. Pending operations are checked separately at each boundary.
func (r *reconcileView) checkServiceSource(ctx context.Context, s *corev1.Service, b *binding, snap incus.Snapshot, cs claimSet, services []corev1.Service) error {
	ip := snap.VIP
	if s.DeletionTimestamp != nil || !Managed(s, r.WatchNamespaces) {
		return incus.ErrConflict
	}
	f := addressFamily(ip)
	fb := b.Families[f]
	if fb == nil || !slices.Contains(fb.addresses(), ip) {
		return incus.ErrConflict
	}
	if snap.Owner == r.serviceOwner(s) && fb.Current == ip {
		if published := publicationRecords(s)[f]; published.IsValid() && published != ip && !r.permitsPrevious(s, snap, cs) {
			return incus.ErrConflict
		}
		for _, c := range cs {
			if responsible(c, ip) && snap.Index(string(c.UID)) < 0 && c.Spec.Intent != lbapi.IntentRelease {
				return errors.New("missing protection on current VIP")
			}
		}
		for _, m := range snap.Claims {
			c := cs.uid(m.UID)
			if c == nil || c.Spec.ReleasePolicy == lbapi.ReleasePolicyExplicit && !matches(c.Spec.ServiceRef, s) {
				return incus.ErrConflict
			}
		}
		return nil
	}
	scoped := cs.forScope(r.Reconciler)
	req, _ := scoped.resolve(s, r.Allowed)
	if req[f] != ip {
		return incus.ErrConflict
	}
	if name := s.Annotations[claimKey(f)]; name != "" {
		a, b := r.claims[name], scoped[name]
		if a == nil || b == nil || a.UID != b.UID || a.Generation != b.Generation || snap.Index(string(b.UID)) < 0 {
			return incus.ErrConflict
		}
	}
	return r.checkApplicants(ctx, snap, cs, s, nil, services)
}
