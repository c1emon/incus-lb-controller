package controller

import (
	"context"

	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

const LeaseName = "incus-lb-controller"

func (r *Reconciler) SetupWithManager(m ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(m).
		For(&core.Service{}).
		Watches(&discovery.EndpointSlice{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []ctrl.Request {
			name := obj.GetLabels()[discovery.LabelServiceName]
			if name == "" {
				return nil
			}
			return []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: obj.GetNamespace(), Name: name}}}
		})).
		Watches(&core.Node{}, handler.EnqueueRequestsFromMapFunc(r.servicesForNode)).
		Complete(r)
}

func (r *Reconciler) servicesForNode(ctx context.Context, _ client.Object) []ctrl.Request {
	var list core.ServiceList
	if err := r.Client.List(ctx, &list, client.InNamespace(r.Namespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list Services for Node event")
		return nil
	}
	var requests []ctrl.Request
	for i := range list.Items {
		s := &list.Items[i]
		if Managed(s, r.Namespace) {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)})
		}
	}
	return requests
}
