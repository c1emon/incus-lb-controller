package controller

import (
	"context"
	"errors"
	"slices"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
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
		if slices.Contains(c.Finalizers, lbapi.ServiceFinalizer+"-"+r.DeploymentUID) {
			return ctrl.Result{}, errors.New("unsupported ordinary Claim cleanup identity; verify protocol cutover")
		}
		if slices.Contains(c.Finalizers, r.marker()) {
			return ctrl.Result{}, r.report(ctx, &c, c.Status, lbapi.ResultRejected, lbapi.ReasonOutsideDeployment, "restore the original deployment scope")
		}
		return ctrl.Result{}, nil
	}
	r.initiator = &c
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && len(c.Finalizers) == 0 {
		if c.DeletionTimestamp != nil {
			return ctrl.Result{}, nil
		}
		old := c.DeepCopy()
		c.Finalizers = []string{r.marker()}
		return ctrl.Result{RequeueAfter: time.Millisecond}, r.Client.Patch(ctx, &c, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{}))
	}
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyExplicit {
		if p := c.Status.Protection; p != nil && p.DeploymentUID != "" && p.DeploymentUID != r.DeploymentUID {
			return ctrl.Result{}, errors.New("Claim progress belongs to another deployment")
		}
		if _, ok := c.Annotations[lbapi.UnstartedAnnotation]; ok {
			return ctrl.Result{}, r.initializeExplicit(ctx, &c)
		}
		if !r.identified(&c) {
			return ctrl.Result{}, r.missingProgress(ctx, &c)
		}
	}
	return ctrl.Result{RequeueAfter: time.Minute}, r.reserve(ctx, &c)
}
