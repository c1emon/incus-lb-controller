package controller

import (
	"context"
	"errors"
	"net/netip"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/config"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// leaderState lives for one manager leadership term. Only the worker
// changes pending checkpoints.
type leaderState struct {
	watch           cache.SharedIndexInformer
	notify          func(context.Context, []string, client.ObjectKey)
	pendingBindings map[incus.Reservation]string // single worker, until the Service patch succeeds
	pendingClaims   map[types.UID]claimWrite
	vipReleased     func(context.Context, client.ObjectKey, netip.Addr)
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
func (controller *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r, viewErr := controller.view(ctx)
	if controller.CheckAdmission != nil {
		if err := controller.CheckAdmission(ctx); err != nil {
			r.incompleteView = true
			return ctrl.Result{}, errors.Join(err, viewErr, r.shrink(ctx))
		}
	}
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
			} else if live.UID != "" && live.Generation > 0 && r.scope(&live) {
				c = &live
				hint = c
			}
		}
		if c != nil {
			viewErr = errors.Join(viewErr, r.retryClaimCheckpoint(claimCtx, c))
		}
	}
	if req.Namespace == "" && viewErr != nil {
		// Inventory failure blocks allocation, but a scoped Claim read can
		// still revoke a stale success while the Kubernetes API is healthy.
		stopErr := r.shrink(ctx)
		if c != nil && sameRound(c) && (c.Status.Result == lbapi.ResultReserved && c.Spec.Intent != lbapi.IntentRelease ||
			c.Spec.Intent == lbapi.IntentRelease && c.Status.Reason == lbapi.ReasonReleaseInProgress) {
			// The Incus scan may have consumed the entire read budget.
			writeCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			viewErr = r.unknown(writeCtx, c, viewErr)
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
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	r.metrics.listenerIdentity(req.NamespacedName, s.UID)
	if viewErr != nil {
		in := r.classify(s)
		if in.leaving || in.shutdown() {
			r.metrics.replaceListeners(s, nil)
		} else {
			r.metrics.pruneListeners(s, nil)
		}
	}
	pruneErr := r.prune(ctx, s)
	for res, op := range r.pendingBindings {
		if res.Owner == r.serviceOwner(s) {
			err := r.checkpointBinding(ctx, res, op)
			return ctrl.Result{RequeueAfter: time.Millisecond}, errors.Join(err, viewErr, pruneErr)
		}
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
