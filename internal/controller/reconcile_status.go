package controller

import (
	"context"
	"errors"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

func (p *reconcilePass) finish(ctx context.Context, workErr error, leaving bool) (ctrl.Result, error) {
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
	if leaving {
		meta.RemoveStatusCondition(&s.Status.Conditions, requestCondition)
	} else {
		ok := len(p.request) > 0
		for f, want := range p.request {
			ok = ok && p.published[f] == want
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
			if addr := p.published[f]; addr.IsValid() {
				condition.Message += "\n" + publicationLine(addr)
			}
		}
		meta.SetStatusCondition(&s.Status.Conditions, condition)
	}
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
	if leaving {
		return ctrl.Result{}, nil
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
