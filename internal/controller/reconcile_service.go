package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *reconcileView) reconcileService(ctx context.Context, s *corev1.Service) (ctrl.Result, error) {
	input := r.classify(s)
	leaving, shutdown := input.leaving, input.shutdown()
	portErr, restriction := input.portErr, input.restriction
	restricted := restriction != ""
	const sourceRangesReason = lbapi.ReasonUnsupportedLoadBalancerSourceRanges
	sourceRangesMessage := "Unsupported source restriction in " + restriction
	if restricted && !leaving {
		r.warn(s, sourceRangesReason, sourceRangesMessage)
	}
	if portErr != nil && !leaving {
		r.warn(s, lbapi.ReasonInvalidPorts, portErr.Error())
	}
	b, err := r.loadBinding(s)
	if err == nil {
		r.metrics.pruneCleanupSlots(client.ObjectKeyFromObject(s), string(s.UID), b)
	}
	requested, requestErr := input.request, input.requestErr
	if leaving || shutdown {
		r.metrics.replaceListeners(s, nil)
	} else if err == nil {
		r.metrics.pruneListeners(s, listenerFamilies(s, requested, b))
	}
	store := r.storeFor(s)
	var parkErr, listErr error
	var owned []netip.Addr
	parking := !shutdown && input.hasParkedFamily()
	if parking {
		owned, listErr = store.inventory(ctx)
		park := newReconcilePass(r, store, s, b)
		park.unrecorded = owned
		parkErr = park.parkRemoved(ctx, listErr)
		if apierrors.IsConflict(parkErr) {
			return ctrl.Result{}, parkErr
		}
		if parkErr != nil {
			parkErr = errors.Join(errOwnership, parkErr)
		}
	}
	if b == nil && (shutdown || leaving) && (err != nil || !leaving) {
		// A damaged checkpoint cannot authorize writes. Only current-target
		// reservations with the complete deployment and Service identity can.
		found, closeErr := r.disableUnboundReservations(ctx, s)
		err = errors.Join(err, closeErr)
		if found && err == nil {
			err = errors.New("Service reservation without a valid binding")
		}
	}
	if err != nil {
		r.warn(s, "InvalidBinding", err.Error())
		return ctrl.Result{}, errors.Join(errOwnership, err)
	}
	if b == nil {
		records := publicationRecords(s)
		if len(records) == 0 && parkErr != nil {
			return ctrl.Result{}, parkErr
		}
		for _, addr := range records {
			if !r.allowedAddress(addr) {
				return ctrl.Result{}, fmt.Errorf("%w: published VIP %s outside allowedVIPCIDRs", errOwnership, addr)
			}
		}
		if len(records) > 0 {
			if !leaving {
				// A failed inventory for a parked family does not invalidate
				// direct ownership checks for a surviving publication.
				result, restoreErr := r.restoreUnboundPublications(ctx, s, records)
				if parkErr != nil {
					return ctrl.Result{}, errors.Join(parkErr, restoreErr)
				}
				return result, restoreErr
			}
			// Close any verified listener before withdrawing the last evidence.
			// The collector will delete remaining reservations for the exited Service.
			if _, err := r.disableUnboundReservations(ctx, s); err != nil {
				return ctrl.Result{}, errors.Join(errOwnership, err)
			}
			s.Status.LoadBalancer.Ingress = slices.DeleteFunc(s.Status.LoadBalancer.Ingress, func(entry corev1.LoadBalancerIngress) bool {
				addr := ingressAddr(entry)
				return addr.IsValid() && records[addressFamily(addr)] == addr
			})
		}
		r.metrics.observedCleanup(s)
	}
	if leaving && b == nil {
		removed := meta.RemoveStatusCondition(&s.Status.Conditions, lbapi.ConditionIPRequestSatisfied)
		if meta.RemoveStatusCondition(&s.Status.Conditions, lbapi.ConditionReconciled) || removed {
			return ctrl.Result{}, r.Client.Status().Update(ctx, s)
		}
		return ctrl.Result{}, nil
	}
	if s.UID == "" {
		return ctrl.Result{}, errors.New("missing Service UID")
	}
	// Classify recorded slots before recovery starts verifying their ownership.
	store.observeBoundCleanup(s, b, leaving, requested)
	if leaving {
		run := newReconcilePass(r, store, s, b)
		return ctrl.Result{}, run.cleanupExit(ctx)
	}
	recovery := r.recoverBinding(ctx, store, s, b)
	if recovery.changed {
		store.observeBoundCleanup(s, b, false, requested)
	}
	run := newReconcilePass(r, store, s, b)
	run.serviceInput = input
	run.frozen = recovery.frozen
	run.maintainCurrent = recovery.maintainCurrent
	for _, addr := range recovery.lostPublications {
		run.tracked[addr] = true
		run.forgetPublication(addressFamily(addr), addr)
	}
	var recoveryErr error // Report the failed family after advancing a healthy sibling.
	// Parking already required a fresh inventory. Use it for the surviving
	// family too, even if the shared snapshot predates a candidate.
	if run.needsFreshInventory(ctx, requested, parking || shutdown || recovery.changed || recovery.err != nil) {
		if !parking {
			owned, listErr = store.inventory(ctx)
		}
		inventoryErr := run.discoverUnrecorded(owned, listErr)
		var blockingErr error
		if inventoryErr == nil && recovery.err == nil {
			b.InventoryPending = len(run.unrecorded) != 0
		} else {
			familyErr := recovery.err
			advanceHealthy := false
			for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
				if input.action(f) == releaseFamily {
					// A removed family has no switch to reconstruct.
					familyErr = errors.Join(familyErr, run.cleanupRemovedFamily(ctx, f, inventoryErr == nil))
					continue
				}
				if recovery.maintainCurrent[f] || !recovery.frozen[f] && (requested[f].IsValid() || b.Families[f] != nil) {
					advanceHealthy = true
				}
			}
			if advanceHealthy && inventoryErr == nil && !shutdown {
				recoveryErr = errors.Join(errOwnership, familyErr)
			} else {
				blockingErr = errors.Join(familyErr, inventoryErr)
			}
		}
		var checkpointErr error
		checkpointPending := recovery.changed && blockingErr != nil
		if recovery.changed && !checkpointPending {
			_, checkpointErr = run.saveBinding(ctx)
			blockingErr = errors.Join(blockingErr, checkpointErr)
		}
		if (blockingErr != nil || recovery.changed) && shutdown {
			blockingErr = errors.Join(blockingErr, run.disableForRecovery(ctx))
			if input.hasParkedFamily() && checkpointErr == nil {
				blockingErr = errors.Join(blockingErr, run.withdrawParked(ctx))
			}
		} else if inventoryErr != nil {
			for _, addr := range run.unrecorded {
				// An out-of-scope object can invalidate an otherwise readable
				// inventory. Keep verified in-scope extras reserved and closed.
				f := addressFamily(addr)
				if input.action(f) != parkFamily && !recovery.frozen[f] && !confirmedPublication(s, addr) {
					blockingErr = errors.Join(blockingErr, run.disableAddress(ctx, f, addr))
				}
			}
			blockingErr = errors.Join(blockingErr, run.reconcileFamilies(ctx, true))
		}
		if checkpointErr == nil {
			blockingErr = errors.Join(blockingErr, run.withdrawLostPublications(ctx, checkpointPending, recovery.frozen))
		}
		if blockingErr != nil {
			r.warn(s, "BindingRecoveryFailed", blockingErr.Error())
			return ctrl.Result{}, errors.Join(errOwnership, blockingErr, parkErr)
		}
		if recovery.changed {
			return ctrl.Result{RequeueAfter: time.Millisecond}, errors.Join(parkErr, recoveryErr)
		}
	}
	if recovery.err == nil && run.inputReason != lbapi.ReasonOwnershipUnknown {
		defer r.metrics.observedCleanup(s)
	}
	if requestErr != nil {
		run.inputReason, run.inputMessage = lbapi.ReasonInvalidVIPRequest, requestErr.Error()
		r.warn(s, lbapi.ReasonInvalidVIPRequest, requestErr.Error())
	}
	if restricted {
		run.inputReason, run.inputMessage = sourceRangesReason, sourceRangesMessage
	}
	if portErr != nil && !restricted {
		run.inputReason, run.inputMessage = lbapi.ReasonInvalidPorts, portErr.Error()
	}
	if b == nil && (run.request == nil || shutdown) {
		return run.finish(ctx, nil)
	}
	if b == nil {
		run.b = r.newBinding(s)
	}
	unrecordedErr := errors.Join(parkErr, run.reconcileUnrecorded(ctx, shutdown))
	run.prepareFamilies()
	changed, err := run.saveBinding(ctx)
	if err != nil || changed {
		if shutdown {
			// Closing owned listeners does not depend on publishing the
			// candidate-to-current checkpoint or any Service metadata write.
			err = errors.Join(err, newReconcilePass(r, store, s, run.b).disable(ctx))
		}
		return ctrl.Result{RequeueAfter: time.Millisecond}, errors.Join(err, unrecordedErr, recoveryErr)
	}
	if shutdown {
		return run.finish(ctx, errors.Join(unrecordedErr, run.disable(ctx)))
	}
	return run.finish(ctx, errors.Join(recoveryErr, unrecordedErr, run.reconcileFamilies(ctx, false)))
}
