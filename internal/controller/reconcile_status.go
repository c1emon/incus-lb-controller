package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

func publicationLine(addr netip.Addr) string {
	return fmt.Sprintf("Published %s VIP: %s", addressFamily(addr), addr)
}

// Only an exact per-family record from this controller's condition acknowledges
// a candidate. Legacy status has no record and is reconciled against Incus again.
func confirmedPublication(s *corev1.Service, addr netip.Addr) bool {
	return addr.IsValid() && publicationRecords(s)[addressFamily(addr)] == addr
}

func publicationRecords(s *corev1.Service) map[corev1.IPFamily]netip.Addr {
	condition := meta.FindStatusCondition(s.Status.Conditions, requestCondition)
	if condition == nil {
		return nil
	}
	header, records, found := strings.Cut(condition.Message, "\n")
	if !found || !((condition.Status == metav1.ConditionTrue && condition.Reason == "Satisfied" && header == satisfiedMessage) ||
		(condition.Status == metav1.ConditionFalse && condition.Reason == "RequestPending" && header == pendingMessage)) {
		return nil
	}
	result := make(map[corev1.IPFamily]netip.Addr)
	for line := range strings.SplitSeq(records, "\n") {
		_, raw, ok := strings.Cut(line, ": ")
		ip, err := netip.ParseAddr(raw)
		if !ok || err != nil || ip.Is4In6() || ip.Zone() != "" || line != publicationLine(ip) {
			return nil
		}
		family := addressFamily(ip)
		if result[family].IsValid() {
			return nil
		}
		result[family] = ip
	}
	return result
}

func (p *reconcilePass) finish(ctx context.Context, workErr error) (ctrl.Result, error) {
	s := p.s
	before := s.Status.DeepCopy()
	proxy := corev1.LoadBalancerIPModeProxy
	var ingress []corev1.LoadBalancerIngress
	order := slices.Clone(s.Spec.IPFamilies)
	for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
		if !slices.Contains(order, f) {
			order = append(order, f)
		}
	}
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

	ok := len(p.request) > 0
	for f, want := range p.request {
		ok = ok && p.published[f] == want && (!p.frozen[f] || hasIngress(s, want))
	}
	condition := metav1.Condition{Type: requestCondition, ObservedGeneration: s.Generation, Status: metav1.ConditionFalse, Reason: "RequestPending", Message: pendingMessage}
	if ok {
		condition.Status = metav1.ConditionTrue
		condition.Reason = "Satisfied"
		condition.Message = satisfiedMessage
	}
	// Record only our selected addresses, excluding preserved foreign ingress.
	// The status subresource commits these records together with ingress, even
	// when the next metadata checkpoint conflicts or the leader exits.
	for _, f := range order {
		addr := p.published[f]
		if !addr.IsValid() {
			// A status writer can clear ingress while Incus is unavailable.
			// Keep the last commit for recovery without republishing its IP.
			addr = p.acknowledged[f]
		}
		if addr.IsValid() {
			condition.Message += "\n" + publicationLine(addr)
		}
	}
	meta.SetStatusCondition(&s.Status.Conditions, condition)
	statusChanged := !apiequality.Semantic.DeepEqual(before, &s.Status)
	if statusChanged {
		// ResourceVersion covers the direct Service read, including its request,
		// policy and all status fields. On conflict the next pass recomputes.
		if err := p.Client.Status().Update(ctx, s); err != nil {
			return ctrl.Result{}, errors.Join(workErr, err)
		}
	}
	changed, err := p.saveBinding(ctx)
	if err != nil || workErr != nil {
		return ctrl.Result{}, errors.Join(workErr, err)
	}
	reason, message := p.inputReason, p.inputMessage
	if reason == "" && !ok {
		reason, message = "AwaitingPublication", "Waiting for all requested VIPs to be published"
	}
	if reason == "" {
		reason, message = "Succeeded", "Service configuration reconciled"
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

const syncCondition = "incus-lb-controller.io/Reconciled"

var (
	errRetirement = errors.New("VIP cleanup pending")
	errOwnership  = errors.New("VIP ownership unknown")
)

func (r *Reconciler) writeSyncCondition(ctx context.Context, s *corev1.Service, reason, message string) error {
	state := metav1.ConditionFalse
	if reason == "Succeeded" {
		state = metav1.ConditionTrue
	}
	before := s.DeepCopy()
	if !meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: syncCondition, Status: state, ObservedGeneration: s.Generation, Reason: reason, Message: message,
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
		(!Managed(current, r.Namespace) && !slices.Contains(current.Finalizers, Finalizer)) {
		return err
	}
	reason := "ReconcileFailed"
	switch {
	case errors.Is(err, errOwnership):
		reason = "OwnershipUnknown"
	case errors.Is(err, errRetirement):
		reason = "CleanupPending"
	case errors.Is(err, incus.ErrConflict):
		reason = "VIPConflict"
	}
	// Joined, per-family errors can arrive in either iteration order.
	lines := strings.Split(err.Error(), "\n")
	slices.Sort(lines)
	return errors.Join(err, r.writeSyncCondition(ctx, current, reason, strings.Join(slices.Compact(lines), "\n")))
}
