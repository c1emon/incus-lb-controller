package controller

import (
	"context"
	"maps"
	"net/netip"

	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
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
		Watches(&core.Node{}, handler.EnqueueRequestsFromMapFunc(r.servicesForNode),
			builder.WithPredicates(nodeEvents(r.Selector))).
		Complete(r)
}

func nodeEvents(selector map[string]string) predicate.Funcs {
	match := labels.SelectorFromSet(selector)
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return match.Matches(labels.Set(e.Object.GetLabels())) },
		DeleteFunc: func(e event.DeleteEvent) bool { return match.Matches(labels.Set(e.Object.GetLabels())) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			before := e.ObjectOld.(*core.Node)
			after := e.ObjectNew.(*core.Node)
			wasSelected := match.Matches(labels.Set(before.Labels))
			isSelected := match.Matches(labels.Set(after.Labels))
			return wasSelected != isSelected || isSelected && (readyNode(before) != readyNode(after) ||
				!maps.Equal(internalIPs(before), internalIPs(after)))
		},
	}
}

func internalIPs(node *core.Node) map[netip.Addr]struct{} {
	ips := make(map[netip.Addr]struct{})
	for _, item := range node.Status.Addresses {
		if item.Type == core.NodeInternalIP {
			addr, err := netip.ParseAddr(item.Address)
			if err == nil && !addr.Is4In6() && addr.Zone() == "" {
				ips[addr] = struct{}{}
			}
		}
	}
	return ips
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
