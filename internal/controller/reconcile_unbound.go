package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

func (r *Reconciler) serviceOwner(s *corev1.Service) incus.ServiceOwner {
	return incus.ServiceOwner{DeploymentUID: r.DeploymentUID, Namespace: s.Namespace, Name: s.Name, UID: string(s.UID)}
}

// With both metadata checkpoints missing, only an acknowledged publication and
// the full Incus reservation identity can establish the old current address.
func (r *Reconciler) restoreUnboundPublications(ctx context.Context, s *corev1.Service, records map[corev1.IPFamily]netip.Addr) (ctrl.Result, error) {
	b := r.newBinding(s)
	b.RequireReservationIdentity = true
	owner := r.serviceOwner(s)
	var recoveryErr error
	run := newReconcilePass(r, s, nil)
	run.frozen = make(map[corev1.IPFamily]bool)
	for family, addr := range records {
		owned, err := r.Store.OwnsReservation(ctx, incus.Reservation{Owner: owner, VIP: addr})
		if err != nil {
			recoveryErr = errors.Join(recoveryErr, fmt.Errorf("%w: check published VIP %s: %w", errOwnership, addr, err))
			run.frozen[family] = true
			continue
		}
		if owned {
			b.Families[family] = &familyBinding{Current: addr}
			run.frozen[family] = true
		} else {
			run.tracked[addr] = true
		}
	}
	if len(run.tracked) > 0 {
		// Withdraw only lost publications before restoring metadata. A retry
		// still has the exact records and ingress of the surviving families.
		return run.finish(ctx, recoveryErr)
	}
	// A healthy requested family may have no prior publication. Reserve it
	// independently when the other family is waiting on an identity check.
	if recoveryErr != nil && ValidatePorts(s) == nil && len(s.Spec.LoadBalancerSourceRanges) == 0 {
		request, _ := RequestedVIPs(s, r.Allowed)
		for f, addr := range request {
			if !records[f].IsValid() {
				fb := new(familyBinding)
				fb.reserve(s, addr)
				b.Families[f] = fb
			}
		}
	}
	if len(b.Families) == 0 {
		return ctrl.Result{}, recoveryErr
	}
	run.b = b
	_, err := run.saveBinding(ctx)
	return ctrl.Result{RequeueAfter: time.Millisecond}, errors.Join(err, recoveryErr)
}
