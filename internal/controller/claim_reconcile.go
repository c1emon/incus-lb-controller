package controller

import (
	"context"
	"errors"
	"slices"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *reconcileView) reconcileClaim(ctx context.Context, key client.ObjectKey) (ctrl.Result, error) {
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
