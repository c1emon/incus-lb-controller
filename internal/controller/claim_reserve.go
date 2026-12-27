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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var errRejected = errors.New("allocation does not match")
var errCandidate = errors.New("awaiting publication")

func (r *reconcileView) allocated(ctx context.Context, c *claim, snap incus.Snapshot, services []corev1.Service, requireListed bool) error {
	ref := c.Spec.ServiceRef
	if ref == nil {
		return errRejected
	}
	var s corev1.Service
	if e := r.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &s); e != nil {
		if apierrors.IsNotFound(e) {
			return errRejected
		}
		return e
	}
	if requireListed && !slices.ContainsFunc(services, func(listed corev1.Service) bool {
		return listed.UID == s.UID && listed.ResourceVersion == s.ResourceVersion
	}) {
		return errors.New("allocation changed since Service inventory")
	}
	f := addressFamily(snap.VIP)
	if !matches(ref, &s) || s.DeletionTimestamp != nil || !Managed(&s, r.WatchNamespaces) || removedFromSpec(&s, f) {
		return errRejected
	}
	if c.Spec.Protocol != "" && !slices.ContainsFunc(s.Spec.Ports, func(p corev1.ServicePort) bool {
		return string(p.Protocol) == c.Spec.Protocol && p.Port == c.Spec.ServicePort
	}) {
		return errRejected
	}
	b, e := r.loadBinding(&s)
	if e != nil {
		return e
	}
	if b == nil || b.Families[f] == nil {
		return errors.New("no formal allocation")
	}
	fb := b.Families[f]
	if fb.Candidate == snap.VIP {
		return errCandidate
	}
	if fb.Current != snap.VIP || fb.Retiring == snap.VIP {
		return errRejected
	}
	if snap.Owner.UID == "" && snap.Index(string(c.UID)) >= 0 && refers(c, snap.VIP) {
		// The old reservation is present but the original user's
		// allocation still has to be restored and republished.
		return errCandidate
	}
	if !fb.confirms(&s, snap.VIP) || !snap.Exists || snap.Owner != r.serviceOwner(&s) {
		return errors.New("allocation evidence incomplete")
	}
	return nil
}

func needsQualification(c *claim, ip netip.Addr, generation int64) bool {
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete {
		return generation == c.Generation && !refers(c, ip)
	}
	return generation == c.Generation && requestFacts(c).Derive().History == protection.First
}

func (r *reconcileView) verifyFirst(ctx context.Context, c *claim, snap incus.Snapshot) (protection.Impact, error) {
	return r.qualifyReserve(ctx, c, snap, nil, true)
}

// Once Dispatching is recorded, reject a stale plan without starting a nested stop.
func (r *reconcileView) qualifyReserve(ctx context.Context, c *claim, snap incus.Snapshot, services []corev1.Service, allowStop bool) (protection.Impact, error) {
	if c.Spec.RequireAllocated {
		if err := r.allocated(ctx, c, snap, services, !allowStop); err != nil {
			return protection.Uncertain, err
		}
	} else if c.Spec.Intent != lbapi.IntentReserve || snap.Owner.UID == "" {
		return protection.Legal, nil
	} else if !ownerMatches(c, snap.Owner) {
		return protection.Uncertain, incus.ErrConflict
	}
	if !snap.RulesKnown {
		return protection.Uncertain, errors.New("cannot verify allocation rules")
	}
	if len(snap.Rules.Ports) != 0 {
		if allowStop {
			var err error
			services, err = r.services(ctx)
			if err != nil {
				return protection.Uncertain, err
			}
		}
		if impact := endpointImpact(c, snap, services); impact != protection.Legal {
			if !allowStop {
				return protection.Uncertain, incus.ErrConflict
			}
			return impact, errors.Join(errors.New("unexpected allocation backend"), r.stopAffected(ctx, c, snap, services))
		}
	}
	return protection.Legal, nil
}

func (r *reconcileView) reserve(ctx context.Context, c *claim) error {
	if len(c.Status.PendingOperations) > 0 {
		return r.blockedClaim(ctx, c)
	}
	ip := address(c.Spec.VIP)
	uid := string(c.UID)
	st := c.Status
	if c.Spec.Intent == lbapi.IntentRelease {
		return r.release(ctx, c)
	}
	if c.Spec.Intent == lbapi.IntentReserve {
		if handled, e := r.recoverExplicit(ctx, c); handled {
			return e
		}
	}
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && c.DeletionTimestamp != nil {
		return r.deleteClaim(ctx, c)
	}
	if c.DeletionTimestamp != nil {
		return nil
	}
	if st.Result == lbapi.ResultInvalidated && st.RequestID == c.Spec.RequestID {
		return nil
	}
	lostSlot := st.Protection != nil && !refers(c, address(st.Protection.VIP))
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && (lostSlot || !c.Spec.RequireAllocated && (st.CurrentVIP == "" || st.ObservedGeneration != c.Generation)) {
		if changed, e := r.restoreLocations(ctx, c); e != nil || changed {
			return e
		}
	}
	if address(st.RetiringVIP) == ip && ip.IsValid() {
		// The administrator reversed the move before cleanup. Reuse
		// the existing hold rather than releasing the requested VIP.
		st.CandidateVIP, st.RetiringVIP = st.RetiringVIP, ""
	}
	if st.RetiringVIP != "" || st.CandidateVIP != "" && address(st.CandidateVIP) != ip {
		old := st.RetiringVIP
		if old == "" {
			old = st.CandidateVIP
			generation, e := r.priorDestination(ctx, c, address(old))
			if e != nil {
				return e
			}
			if generation > 0 {
				st.RetiringVIP = st.CurrentVIP
				st.CurrentVIP = old
				st.CurrentVIPGeneration = generation
				st.CandidateVIP = ""
				return r.report(ctx, c, st, lbapi.ResultPending, lbapi.ReasonRechecking, "recovering completed switch")
			}
		}
		if e := r.drop(ctx, c, address(old)); e != nil {
			return e
		}
		if p := st.Protection; c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && p != nil && address(p.VIP) == address(old) {
			st.Protection = nil
		}
		if old == st.RetiringVIP {
			st.RetiringVIP = ""
			if address(st.CurrentVIP) == ip && st.ObservedGeneration == c.Generation && st.Result == lbapi.ResultReserved {
				return r.report(ctx, c, st, st.Result, st.Reason, st.Message)
			}
		} else {
			st.CandidateVIP = ""
		}
		return r.report(ctx, c, st, lbapi.ResultPending, lbapi.ReasonRechecking, "previous address retired")
	}
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && st.CurrentVIP != "" && address(st.CurrentVIP) != ip {
		generation, err := r.protectPrevious(ctx, c)
		if err != nil {
			return errors.Join(err, r.report(ctx, c, st, lbapi.ResultUnknown, lbapi.ReasonPreviousVIPUnverified, err.Error()))
		}
		if generation != st.CurrentVIPGeneration {
			st.CurrentVIPGeneration = generation
			return r.report(ctx, c, st, lbapi.ResultPending, lbapi.ReasonRecovered, "recovered previous protection generation")
		}
	}
	snap, e := r.safeSnapshot(ctx, ip)
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete {
		if err := r.beforeRepair(c, snap); err != nil {
			return err
		}
	}
	if e != nil {
		return r.claimFailure(ctx, c, e)
	}
	if r.unresolved(ip) {
		return r.claimFailure(ctx, c, incus.ErrUncertain)
	}
	i := snap.Index(uid)
	// Explicit confirmed requests are handled by recoverExplicit. A
	// retained address during renewal is not confirmation of the new ID.
	established := !needsQualification(c, ip, c.Generation)
	if !established {
		if _, e := r.verifyFirst(ctx, c, snap); e != nil {
			return r.claimFailure(ctx, c, e)
		}
	}
	firstClaim := i < 0 && !established
	if firstClaim {
		cs, e := r.listClaims(ctx)
		if e != nil {
			return e
		}
		if e = r.access(ctx, snap, cs, nil, c); e != nil {
			return r.claimFailure(ctx, c, e)
		}
	}
	if i >= 0 && !r.validProtection(c, ip, snap.Claims[i].Generation) {
		return r.claimFailure(ctx, c, errors.New("inconsistent protection generation"))
	}
	if i >= 0 && snap.Claims[i].InvalidationPending != "" && c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete {
		return r.clearEvent(ctx, c, snap, i)
	}
	if i < 0 || snap.Claims[i].Generation != c.Generation {
		if c.Spec.Intent == lbapi.IntentReserve && st.Result == "" {
			// Establish that this request was still pending before the
			// first Incus write. A lost success receipt is otherwise
			// indistinguishable from lost invalidation history.
			return r.report(ctx, c, st, lbapi.ResultPending, lbapi.ReasonCheckingRequest, "checking first Reserve")
		}
		if e = r.fresh(ctx, c); e != nil {
			return e
		}
		n := snap.Clone()
		n.Exists = true
		mark := incus.Mark{UID: uid, Generation: c.Generation}
		if i < 0 {
			n.Claims = append(n.Claims, mark)
		} else {
			n.Claims[i] = mark
		}
		if e = r.commit(ctx, snap, n, c); e != nil {
			return r.claimFailure(ctx, c, e)
		}
	}
	snap, e = r.safeSnapshot(ctx, ip)
	if e != nil {
		return r.claimFailure(ctx, c, e)
	}
	i = snap.Index(uid)
	if !snap.Exists || !snap.RulesKnown || i < 0 || snap.Claims[i].Generation != c.Generation || snap.Claims[i].InvalidationPending != "" {
		return r.claimFailure(ctx, c, errors.New("protection not verified"))
	}
	if c.Spec.Intent == lbapi.IntentReserve {
		return r.confirm(ctx, c, st, snap, r.snapshotObservation(c, snap, nil))
	}
	if !established {
		if _, e := r.verifyFirst(ctx, c, snap); e != nil {
			return r.claimFailure(ctx, c, e)
		}
	}
	reason, msg := lbapi.ReasonProtected, "VIP reservation verified"
	if snap.Owner.UID != "" && !ownerMatches(c, snap.Owner) {
		reason = lbapi.ReasonWaitingForCurrentService
		msg = fmt.Sprintf("waiting for %s/%s (%s)", snap.Owner.Namespace, snap.Owner.Name, snap.Owner.UID)
	}
	if st.CurrentVIP != "" && address(st.CurrentVIP) != ip {
		wait, e := r.waitForSwitch(ctx, c, ip)
		if e != nil {
			return e
		}
		if wait {
			st.CandidateVIP = ip.String()
			return r.report(ctx, c, st, lbapi.ResultReserved, lbapi.ReasonWaitingForPublication, "new address protected")
		}
		st.RetiringVIP = st.CurrentVIP
	}
	st.CurrentVIP = ip.String()
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete {
		st.CurrentVIPGeneration = c.Generation
	}
	st.CandidateVIP = ""
	return r.report(ctx, c, st, lbapi.ResultReserved, reason, msg)
}

func (r *reconcileView) waitForSwitch(ctx context.Context, c *claim, ip netip.Addr) (bool, error) {
	ref := c.Spec.ServiceRef
	if ref == nil {
		return false, nil
	}
	var s corev1.Service
	if e := r.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &s); e != nil {
		return false, client.IgnoreNotFound(e)
	}
	f := addressFamily(ip)
	if !matches(ref, &s) || !Managed(&s, r.WatchNamespaces) || s.DeletionTimestamp != nil || removedFromSpec(&s, f) || s.Annotations[claimKey(f)] != c.Name {
		return false, nil
	}
	b, e := r.loadBinding(&s)
	if e != nil {
		return false, e
	}
	return b == nil || !b.Families[f].confirms(&s, ip), nil
}
