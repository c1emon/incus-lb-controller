package controller

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/config"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// leaderState lives for one manager leadership term. Only the worker
// changes pending checkpoints.
type leaderState struct {
	terminal     map[terminalKey]terminalProof
	watch        cache.SharedIndexInformer
	notify       func(context.Context, []string, client.ObjectKey)
	pendingStops map[stopSubject]pendingStop
	vipReleased  func(context.Context, client.ObjectKey, netip.Addr)
}

// Reconciler holds the deployment dependencies shared across queue items.
type Reconciler struct {
	CheckAdmission func(context.Context) error
	leaderState
	Client                     client.Client
	Reader                     client.Reader
	Recorder                   events.EventRecorder
	Endpoint, Project, Network string
	WatchNamespaces            config.NamespaceScope
	DeploymentUID              string
	Allowed                    []netip.Prefix
	Selector                   map[string]string
	Store                      LBStore
	DriftInterval              time.Duration // Zero uses the one-minute drift check.
	metrics                    *controllerMetrics
}

func (r *Reconciler) warn(s *corev1.Service, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(s, nil, corev1.EventTypeWarning, reason, "Reconcile", "%s", message)
	}
}

// A direct Service read and resourceVersion-guarded writes prevent an older
// request from publishing a candidate after an annotation or policy change.
func (controller *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reconcileErr error) {
	var admissionErr error
	if controller.CheckAdmission != nil {
		admissionErr = controller.CheckAdmission(ctx)
	}
	r, viewErr := controller.view(ctx)
	if r.inventoryErr != nil {
		ctrl.LoggerFrom(ctx).Error(r.inventoryErr, "cannot localize Service operations")
	}
	// Do not let a LIST or admission failure prevent a point-checked append.
	flushed := r.flushStops(ctx)
	if viewErr == nil && admissionErr == nil && r.inventoryErr == nil && (flushed || r.resume(ctx)) {
		r, viewErr = controller.view(ctx)
	}
	viewErr = errors.Join(viewErr, admissionErr)
	defer func() {
		if r.observationErr != nil {
			reconcileErr = errors.Join(reconcileErr, r.observationErr)
		}
	}()
	claimCtx := ctx
	var hint *claim
	if viewErr != nil {
		r.incompleteView = true
		// A hung Claim API must not monopolize the single worker.
		var cancel context.CancelFunc
		claimCtx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
		if r.claims == nil {
			r.stopHints = func(ip netip.Addr) claimSet {
				return r.readStopHints(claimCtx, ip, hint)
			}
		}
	}
	var c *claim
	if req.Namespace == "" && req.Name != "" {
		c = r.claims[req.Name]
		if viewErr != nil && r.claims == nil {
			// A failed LIST must not prevent withdrawing a stale receipt.
			// A single GET cannot establish a complete allocation view.
			var live claim
			if err := r.Reader.Get(claimCtx, req.NamespacedName, &live); err != nil {
				viewErr = errors.Join(viewErr, client.IgnoreNotFound(err))
			} else if live.UID != "" && live.Generation > 0 {
				// An out-of-scope target can still carry a dispute for
				// this network. Only a scoped Claim may initiate a write.
				hint = &live
				if r.scope(&live) {
					c = &live
				}
			}
		}
	}
	r.initiator = c
	if viewErr != nil && req.Namespace == "" {
		// Inventory failure blocks allocation, but a scoped Claim read can
		// still revoke a stale success while the Kubernetes API is healthy.
		stopErr := r.shrink(ctx)
		if c != nil && sameRound(c) {
			// The Incus scan may have consumed the entire read budget.
			writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			viewErr = errors.Join(viewErr, r.withdrawReceipt(writeCtx, c, viewErr))
		}
		return ctrl.Result{}, errors.Join(viewErr, stopErr)
	}
	if req.Namespace == "" && req.Name != "" {
		return r.reconcileClaim(ctx, req.NamespacedName)
	}
	// The empty key schedules collection even when no Services are present.
	if req == (ctrl.Request{}) {
		if err := r.collectReservations(ctx); err != nil && ctx.Err() == nil {
			ctrl.LoggerFrom(ctx).Error(err, "recover Service reservations")
		}
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	if req.Name == "" || !r.WatchNamespaces.Contains(req.Namespace) {
		return ctrl.Result{}, nil
	}
	s := new(corev1.Service)
	if err := r.Reader.Get(ctx, req.NamespacedName, s); err != nil {
		if apierrors.IsNotFound(err) {
			r.metrics.listenerIdentity(req.NamespacedName, "")
			r.metrics.pruneCleanupSlots(req.NamespacedName, "", nil)
		} else {
			// A listed original UID may still prove a concrete danger. It
			// cannot authorize normal work after a failed point read.
			r.incompleteView = true
			listed, readErr := r.listedStopService(ctx, req.NamespacedName, err)
			if readErr == nil {
				return ctrl.Result{}, errors.Join(viewErr, err, r.prune(ctx, listed))
			}
			err = readErr
		}
		if admissionErr != nil {
			return ctrl.Result{}, errors.Join(viewErr, client.IgnoreNotFound(err), r.shrink(ctx))
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	r.active = s
	r.metrics.listenerIdentity(req.NamespacedName, s.UID)
	if viewErr != nil {
		in := r.classify(s)
		if in.leaving || in.shutdown() {
			r.metrics.replaceListeners(s, nil)
		} else {
			r.metrics.pruneListeners(s, nil)
		}
	}
	// Service keys retain point-read fallback through Binding and publication
	// even when both admission and the Incus inventory are unavailable.
	pruneErr := r.prune(ctx, s)
	if admissionErr != nil {
		return ctrl.Result{}, errors.Join(viewErr, pruneErr)
	}
	if viewErr != nil {
		return ctrl.Result{}, r.reportSyncError(ctx, s, errors.Join(viewErr, pruneErr))
	}
	result, err := r.reconcileService(ctx, s)
	err = errors.Join(err, pruneErr)
	if err != nil {
		err = r.reportSyncError(ctx, s, err)
	}
	return result, err
}
