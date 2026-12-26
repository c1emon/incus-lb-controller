package controller

import (
	"context"
	"errors"
	"fmt"
	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"net/netip"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"slices"
	"strings"
	"time"
)

func (r *Reconciler) reconcileClaim(ctx context.Context, key client.ObjectKey) (ctrl.Result, error) {
	var c claim
	if err := r.Reader.Get(ctx, key, &c); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if c.UID == "" || c.Generation < 1 {
		return ctrl.Result{}, errors.New("missing Claim identity")
	}
	if !r.scope(&c) {
		if slices.Contains(c.Finalizers, r.marker()) {
			return ctrl.Result{}, r.report(ctx, &c, c.Status, "Rejected", "OutsideDeployment", "restore the original deployment scope")
		}
		return ctrl.Result{}, nil
	}
	if c.Spec.ReleasePolicy == "OnDelete" && len(c.Finalizers) == 0 {
		if c.DeletionTimestamp != nil {
			return ctrl.Result{}, nil
		}
		old := c.DeepCopy()
		c.Finalizers = []string{r.marker()}
		return ctrl.Result{RequeueAfter: time.Millisecond}, r.Client.Patch(ctx, &c, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{}))
	}
	return ctrl.Result{RequeueAfter: time.Minute}, r.reserve(ctx, &c)
}

type receipt = v.VIPReservationClaimStatus

func (r *Reconciler) fresh(ctx context.Context, c *claim) error {
	var live claim
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(c), &live); err != nil {
		return err
	}
	if live.UID != c.UID || live.ResourceVersion != c.ResourceVersion || live.Generation != c.Generation {
		return errors.New("Claim changed, recompute")
	}
	return nil
}
func (r *Reconciler) report(ctx context.Context, c *claim, st receipt, result, reason, msg string) error {
	// The initial checkpoint may have failed while Kubernetes was
	// unreachable. Do not replace a known operation with a generic error
	// once status writes recover.
	if result == "Unknown" && r.snapshots != nil && !strings.HasPrefix(msg, unresolvedPrefix) {
		ip := address(c.Spec.VIP)
		if op := r.snapshots.UnresolvedOperation(ip); op != "" {
			msg = fmt.Sprintf("%s%s %s", unresolvedPrefix, ip, op)
		}
	}
	if strings.HasPrefix(c.Status.Message, unresolvedPrefix) && msg != c.Status.Message {
		if result == "Invalidated" && sameRound(c) {
			msg = c.Status.Message
		} else {
			return incus.ErrUncertain
		}
	}
	st.ObservedGeneration = c.Generation
	st.RequestID = c.Spec.RequestID
	st.Result = result
	st.Reason = reason
	st.Message = msg
	if st.Result != c.Status.Result || st.Reason != c.Status.Reason || st.RequestID != c.Status.RequestID || st.LastTransitionTime.IsZero() {
		st.LastTransitionTime = meta.Now().Rfc3339Copy()
	}
	return r.persistStatus(ctx, c, st)
}

func (r *Reconciler) persistStatus(ctx context.Context, c *claim, st receipt) error {
	if st == c.Status {
		return nil
	}
	if e := r.fresh(ctx, c); e != nil {
		return e
	}
	next := c.DeepCopy()
	next.Status = st
	if e := r.Client.Status().Update(ctx, next); e != nil {
		var got claim
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(c), &got); err != nil || got.UID != c.UID || got.Generation != c.Generation || got.Status != st {
			return e
		}
	}
	return nil
}

var errRejected = errors.New("allocation does not match")
var errCandidate = errors.New("awaiting publication")

func (r *Reconciler) allocated(ctx context.Context, c *claim, snap incus.Snapshot) error {
	ref := c.Spec.ServiceRef
	if ref == nil {
		return errRejected
	}
	var s core.Service
	if e := r.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &s); e != nil {
		if apierrors.IsNotFound(e) {
			return errRejected
		}
		return e
	}
	f := addressFamily(snap.VIP)
	if !matches(ref, &s) || s.DeletionTimestamp != nil || !Managed(&s, r.WatchNamespaces) || removedFromSpec(&s, f) {
		return errRejected
	}
	if c.Spec.Protocol != "" && !slices.ContainsFunc(s.Spec.Ports, func(p core.ServicePort) bool {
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

func (r *Reconciler) verifyFirst(ctx context.Context, c *claim, snap incus.Snapshot) error {
	if c.Spec.RequireAllocated {
		if err := r.allocated(ctx, c, snap); err != nil {
			return err
		}
	} else if c.Spec.Intent != "Reserve" || snap.Owner.UID == "" {
		return nil
	} else if !ownerMatches(c, snap.Owner) {
		return incus.ErrConflict
	}
	if !snap.RulesKnown {
		return errors.New("cannot verify allocation rules")
	}
	if len(snap.Rules.Ports) != 0 {
		services, err := r.services(ctx)
		if err != nil {
			return err
		}
		if forwardingIssue(c, snap, services) != "" {
			return errors.Join(errors.New("unexpected allocation backend"), r.stopAffected(ctx, c, snap, services))
		}
	}
	return nil
}
func (r *Reconciler) claimFailure(ctx context.Context, c *claim, e error) error {
	result, reason := "Unknown", "VerificationFailed"
	switch {
	case errors.Is(e, errRejected):
		result, reason = "Rejected", "AllocationMismatch"
	case errors.Is(e, errCandidate):
		result, reason = "Pending", "AwaitingPublication"
	case errors.Is(e, incus.ErrConflict):
		result, reason = "Pending", "VIPConflict"
	}
	if result == "Unknown" && c.Spec.ReleasePolicy == "Explicit" {
		return r.unknown(ctx, c, e)
	}
	err := r.report(ctx, c, c.Status, result, reason, e.Error())
	if result == "Unknown" {
		return errors.Join(e, err)
	}
	return err
}
func (r *Reconciler) reserve(ctx context.Context, c *claim) error {
	if strings.HasPrefix(c.Status.Message, unresolvedPrefix) && c.Spec.Intent != "Reserve" {
		if c.Spec.Intent == "Release" {
			return r.unknown(ctx, c, incus.ErrUncertain)
		}
		return incus.ErrUncertain
	}
	ip := address(c.Spec.VIP)
	uid := string(c.UID)
	st := c.Status
	if c.Spec.Intent == "Release" {
		return r.release(ctx, c)
	}
	if c.Spec.Intent == "Reserve" {
		if handled, e := r.recoverExplicit(ctx, c); handled {
			return e
		}
	}
	if c.Spec.ReleasePolicy == "OnDelete" && c.DeletionTimestamp != nil {
		return r.deleteClaim(ctx, c)
	}
	if c.DeletionTimestamp != nil {
		return nil
	}
	if st.Result == "Invalidated" && st.RequestID == c.Spec.RequestID {
		return nil
	}
	if !c.Spec.RequireAllocated && c.Spec.ReleasePolicy == "OnDelete" && (st.CurrentVIP == "" || st.ObservedGeneration != c.Generation) {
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
				return r.report(ctx, c, st, "Pending", "Rechecking", "recovering completed switch")
			}
		}
		if e := r.drop(ctx, c, address(old)); e != nil {
			return e
		}
		if old == st.RetiringVIP {
			st.RetiringVIP = ""
			if address(st.CurrentVIP) == ip && st.ObservedGeneration == c.Generation && st.Result == "Reserved" {
				return r.report(ctx, c, st, st.Result, st.Reason, st.Message)
			}
		} else {
			st.CandidateVIP = ""
		}
		return r.report(ctx, c, st, "Pending", "Rechecking", "previous address retired")
	}
	if c.Spec.ReleasePolicy == "OnDelete" && st.CurrentVIP != "" && address(st.CurrentVIP) != ip {
		generation, err := r.protectPrevious(ctx, c)
		if err != nil {
			return errors.Join(err, r.report(ctx, c, st, "Unknown", "PreviousVIPUnverified", err.Error()))
		}
		if generation != st.CurrentVIPGeneration {
			st.CurrentVIPGeneration = generation
			return r.report(ctx, c, st, "Pending", "Recovered", "recovered previous protection generation")
		}
	}
	snap, e := r.safeSnapshot(ctx, ip)
	if c.Spec.ReleasePolicy == "OnDelete" {
		if err := r.beforeRepair(ctx, c, ip, snap, e); err != nil {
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
	established := c.Spec.Intent == "" && refers(c, ip) && st.RequestID == c.Spec.RequestID
	if !established {
		if e := r.verifyFirst(ctx, c, snap); e != nil {
			return r.claimFailure(ctx, c, e)
		}
	}
	if i < 0 && !established {
		cs, e := r.listClaims(ctx)
		if e != nil {
			return e
		}
		if e = r.access(ctx, snap, cs, nil, c); e != nil {
			return r.claimFailure(ctx, c, e)
		}
	}
	if i >= 0 && !validProtectionGeneration(c, snap.Claims[i].Generation) {
		return r.claimFailure(ctx, c, errors.New("inconsistent protection generation"))
	}
	if i >= 0 && snap.Claims[i].InvalidationPending != "" && c.Spec.ReleasePolicy == "OnDelete" {
		return r.clearEvent(ctx, c, snap, i)
	}
	if i < 0 || snap.Claims[i].Generation != c.Generation {
		if c.Spec.Intent == "Reserve" && st.Result == "" {
			// Establish that this request was still pending before the
			// first Incus write. A lost success receipt is otherwise
			// indistinguishable from lost invalidation history.
			return r.report(ctx, c, st, "Pending", "CheckingRequest", "checking first Reserve")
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
		if e = r.commit(ctx, snap, n, ""); e != nil {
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
	if !established {
		if e := r.verifyFirst(ctx, c, snap); e != nil {
			return r.claimFailure(ctx, c, e)
		}
	}
	reason, msg := "Protected", "VIP reservation verified"
	if snap.Owner.UID != "" && !ownerMatches(c, snap.Owner) {
		reason = "WaitingForCurrentService"
		msg = fmt.Sprintf("waiting for %s/%s (%s)", snap.Owner.Namespace, snap.Owner.Name, snap.Owner.UID)
	}
	if st.CurrentVIP != "" && address(st.CurrentVIP) != ip {
		wait, e := r.waitForSwitch(ctx, c, ip)
		if e != nil {
			return e
		}
		if wait {
			st.CandidateVIP = ip.String()
			return r.report(ctx, c, st, "Reserved", "WaitingForPublication", "new address protected")
		}
		st.RetiringVIP = st.CurrentVIP
	}
	st.CurrentVIP = ip.String()
	if c.Spec.ReleasePolicy == "OnDelete" {
		st.CurrentVIPGeneration = c.Generation
	}
	st.CandidateVIP = ""
	return r.report(ctx, c, st, "Reserved", reason, msg)
}

// Until the switch commits, the previous VIP still needs its own mark.
// ObservedGeneration may describe a new destination several edits later.
func (r *Reconciler) protectPrevious(ctx context.Context, c *claim) (int64, error) {
	ip := address(c.Status.CurrentVIP)
	if !r.allowedAddress(ip) || ip.Is4() != address(c.Spec.VIP).Is4() || r.unresolved(ip) {
		return 0, errors.New("unverified previous VIP")
	}
	snap, err := r.safeSnapshot(ctx, ip)
	if e := r.beforeRepair(ctx, c, ip, snap, err); e != nil || err != nil {
		return 0, errors.Join(e, err)
	}
	g := c.Status.CurrentVIPGeneration
	uid := string(c.UID)
	if i := snap.Index(uid); i >= 0 {
		m := snap.Claims[i]
		// A previous authorization change can reach Incus before its
		// status write. Accept progress, never a rollback or this move.
		if m.Generation < 1 || m.Generation < g || m.Generation >= c.Generation {
			return 0, errors.New("inconsistent previous protection generation")
		}
		if m.InvalidationPending != "" {
			return m.Generation, r.clearEvent(ctx, c, snap, i)
		}
		return m.Generation, nil
	}
	if g < 1 || g >= c.Generation {
		return 0, errors.New("missing previous protection generation")
	}
	if err := r.fresh(ctx, c); err != nil {
		return 0, err
	}
	next := snap.Clone()
	next.Exists = true
	next.Claims = append(next.Claims, incus.Mark{UID: uid, Generation: g})
	if err := r.commit(ctx, snap, next, ""); err != nil {
		return 0, err
	}
	return g, nil
}

func ownerMatches(c *claim, o incus.ServiceOwner) bool {
	ref := c.Spec.ServiceRef
	return ref != nil && ref.Name == o.Name && ref.Namespace == o.Namespace && (ref.UID == "" || string(ref.UID) == o.UID)
}
func (r *Reconciler) waitForSwitch(ctx context.Context, c *claim, ip netip.Addr) (bool, error) {
	ref := c.Spec.ServiceRef
	if ref == nil {
		return false, nil
	}
	var s core.Service
	if e := r.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, &s); e != nil {
		return false, client.IgnoreNotFound(e)
	}
	f := addressFamily(ip)
	if !matches(ref, &s) || !Managed(&s, r.WatchNamespaces) || s.DeletionTimestamp != nil || removedFromSpec(&s, f) || s.Annotations[directKey(f)+"-claim"] != c.Name {
		return false, nil
	}
	b, e := r.loadBinding(&s)
	if e != nil {
		return false, e
	}
	return b == nil || !b.Families[f].confirms(&s, ip), nil
}
