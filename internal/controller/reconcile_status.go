package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Keep uncertain and third-party status intact during inventory recovery. A
// definitive point lookup can still withdraw our own publication independently.
func (p *reconcilePass) withdrawLostPublications(ctx context.Context, checkpoint bool, frozen map[corev1.IPFamily]bool) error {
	if len(p.lostPublications) == 0 {
		return nil
	}
	s := p.s
	records := publicationRecords(s)
	requested := p.request
	for _, addr := range p.lostPublications {
		f := addressFamily(addr)
		removed := p.action(f) == releaseFamily
		// A retained frozen family still needs its last switch record to recover its slots.
		if (!frozen[f] || removed) && records[f] == addr {
			// Preserve the committed switch before removing its status evidence.
			if fb := p.b.Families[f]; !removed && fb != nil && fb.Candidate == addr {
				fb.promoteCandidate()
				checkpoint = true
			}
			delete(records, f)
		}
	}
	if checkpoint {
		p.b.InventoryPending = true
		if _, err := p.saveBinding(ctx); err != nil {
			return err
		}
	}
	before := s.Status.DeepCopy()
	s.Status.LoadBalancer.Ingress = slices.DeleteFunc(s.Status.LoadBalancer.Ingress, func(entry corev1.LoadBalancerIngress) bool {
		return slices.Contains(p.lostPublications, ingressAddr(entry))
	})
	ok := p.requestErr == nil && len(requested) == len(s.Spec.IPFamilies) && len(requested) > 0
	for f, want := range requested {
		ok = ok && records[f] == want && hasIngress(s, want)
	}
	setRequestCondition(s, publicationOrder(s), records, ok)
	if apiequality.Semantic.DeepEqual(before, &s.Status) {
		return nil
	}
	return p.Client.Status().Update(ctx, s)
}

func (p *reconcilePass) finish(ctx context.Context, workErr error) (ctrl.Result, error) {
	s := p.s
	before := s.Status.DeepCopy()
	proxy := corev1.LoadBalancerIPModeProxy
	var ingress []corev1.LoadBalancerIngress
	order := publicationOrder(s)
	for _, f := range order {
		if p.frozen[f] {
			p.published[f] = publicationRecords(s)[f]
			for _, old := range before.LoadBalancer.Ingress {
				if addr := ingressAddr(old); addr.IsValid() && addressFamily(addr) == f {
					ingress = append(ingress, old)
					p.tracked[addr] = true
				}
			}
			continue
		}
		// A parked family keeps its commit record, but must not advertise
		// an address that is no longer in the Service's actual families.
		if p.action(f) == parkFamily && p.acknowledged[f].IsValid() {
			delete(p.published, f)
			p.tracked[p.acknowledged[f]] = true
			continue
		}
		if addr := p.published[f]; addr.IsValid() {
			entry := corev1.LoadBalancerIngress{IP: addr.String(), IPMode: &proxy}
			for _, old := range before.LoadBalancer.Ingress {
				if ingressAddr(old) == addr {
					entry = old
					entry.IPMode = &proxy
					break
				}
			}
			ingress = append(ingress, entry)
		}
	}
	for _, old := range before.LoadBalancer.Ingress {
		if !p.tracked[ingressAddr(old)] {
			ingress = append(ingress, old)
		}
	}
	s.Status.LoadBalancer.Ingress = ingress

	ok := p.requestErr == nil && len(p.request) == len(s.Spec.IPFamilies) && len(p.request) > 0
	for f, want := range p.request {
		ok = ok && p.published[f] == want && !p.maintainCurrent[f] && (!p.frozen[f] || hasIngress(s, want))
	}
	records := make(map[corev1.IPFamily]netip.Addr)
	for _, f := range order {
		records[f] = p.published[f]
		if !records[f].IsValid() {
			// A status writer can clear ingress while Incus is unavailable.
			records[f] = p.acknowledged[f]
		}
	}
	old, sources := readPublications(s)
	if sources == nil {
		sources = make(map[netip.Addr]publicationSource)
	}
	for f, ip := range records {
		if ip.IsValid() && ip != old[f] && p.published[f] == ip && !p.frozen[f] {
			source := publicationSource{version: s.ResourceVersion}
			// Only a verified candidate proves the Claim that authorized
			// this publication. Restoring Current cannot infer its original
			// source from an annotation that may have changed since.
			_, verified := p.publicationRules[ip]
			candidate := verified && p.b != nil && p.b.Families[f] != nil && p.b.Families[f].Candidate == ip
			if c := p.claims[s.Annotations[claimKey(f)]]; candidate && c != nil && p.request[f] == ip {
				source.uid = string(c.UID)
				source.generation = c.Generation
			}
			sources[ip] = source
		}
	}
	writePublications(s, order, records, sources, ok)
	statusChanged := !apiequality.Semantic.DeepEqual(before, &s.Status)
	if statusChanged {
		// Re-advertising Current is a positive publication even when the
		// durable condition survived and only ingress is missing.
		restoring := map[corev1.IPFamily]bool{}
		for f, ip := range p.published {
			restoring[f] = ip.IsValid() && (old[f] != ip || !hasIngress(&corev1.Service{Status: *before}, ip))
		}
		if e := p.verifyPublications(ctx, records, restoring); e != nil {
			return ctrl.Result{}, errors.Join(workErr, e)
		}
		// ResourceVersion covers the direct Service read, including its request,
		// policy and all status fields. On conflict the next pass recomputes.
		if err := p.Client.Status().Update(ctx, s); err != nil {
			return ctrl.Result{}, errors.Join(workErr, err)
		}
		if e := p.verifyPublications(ctx, records, restoring); e != nil {
			return ctrl.Result{}, errors.Join(workErr, e)
		}
		if p.b != nil {
			for f, fb := range p.b.Families {
				if fb.Current.IsValid() && fb.Candidate.IsValid() && records[f] == fb.Candidate {
					p.metrics.setCleanup(p.store.reservation(fb.Current), slotCleanup, true)
				}
			}
		}
	}
	changed, err := p.saveBinding(ctx)
	if err != nil || workErr != nil {
		return ctrl.Result{}, errors.Join(workErr, err)
	}
	reason, message := p.inputReason, p.inputMessage
	if reason == "" && !ok {
		reason, message = lbapi.ReasonAwaitingPublication, "Waiting for all requested VIPs to be published"
	}
	if reason == "" {
		reason, message = lbapi.ReasonSucceeded, "Service configuration reconciled"
	}
	if err := p.writeSyncCondition(ctx, s, reason, message); err != nil {
		return ctrl.Result{}, err
	}
	if changed || statusChanged {
		return ctrl.Result{RequeueAfter: time.Millisecond}, nil
	}
	interval := p.DriftInterval
	if interval <= 0 {
		interval = time.Minute
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

var (
	errRetirement = errors.New("VIP cleanup pending")
	errOwnership  = errors.New("VIP ownership unknown")
)

func (r *Reconciler) writeSyncCondition(ctx context.Context, s *corev1.Service, reason, message string) error {
	state := metav1.ConditionFalse
	if reason == lbapi.ReasonSucceeded {
		state = metav1.ConditionTrue
	}
	before := s.DeepCopy()
	if !meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: lbapi.ConditionReconciled, Status: state, ObservedGeneration: s.Generation, Reason: reason, Message: message,
	}) {
		return nil
	}
	return r.Client.Status().Patch(ctx, s, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// Report only the independent sync condition. A conflicting or replaced Service
// must be re-read before publishing any diagnosis from the previous pass.
func (r *Reconciler) reportSyncError(ctx context.Context, s *corev1.Service, err error) error {
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) || ctx.Err() != nil {
		return err
	}
	current := new(corev1.Service)
	if readErr := r.Reader.Get(ctx, client.ObjectKeyFromObject(s), current); readErr != nil {
		return errors.Join(err, client.IgnoreNotFound(readErr))
	}
	if current.UID != s.UID || current.ResourceVersion != s.ResourceVersion ||
		(!Managed(current, r.WatchNamespaces) && !slices.Contains(current.Finalizers, lbapi.ServiceFinalizer)) {
		return err
	}
	reason := lbapi.ReasonReconcileFailed
	switch {
	case errors.Is(err, errOwnership):
		reason = lbapi.ReasonOwnershipUnknown
	case errors.Is(err, errRetirement):
		reason = lbapi.ReasonCleanupPending
	case errors.Is(err, incus.ErrConflict):
		reason = lbapi.ReasonVIPConflict
	}
	// Joined, per-family errors can arrive in either iteration order.
	lines := strings.Split(err.Error(), "\n")
	slices.Sort(lines)
	return errors.Join(err, r.writeSyncCondition(ctx, current, reason, strings.Join(slices.Compact(lines), "\n")))
}
