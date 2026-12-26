package controller

import (
	"context"
	"maps"
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	runtimecontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

const LeaseName = "incus-lb-controller"
const waitingVIPIndex = lbapi.Group + "/waiting-vip"

func (r *Reconciler) SetupWithManager(m ctrl.Manager) error {
	ready := make(chan struct{})
	return ctrl.NewControllerManagedBy(m).
		// Serialize reservation collection with Service ownership checkpoints.
		WithOptions(runtimecontroller.Options{MaxConcurrentReconciles: 1, EnableWarmup: new(false)}).
		For(&core.Service{}).
		Watches(&core.Service{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []ctrl.Request {
			select {
			case <-ready:
			default:
				return nil
			}
			if r.notify != nil {
				r.notify(ctx, r.interests(o), client.ObjectKeyFromObject(o))
			}
			return nil
		})).
		WatchesRawSource(source.Func(func(ctx context.Context, queue workqueue.TypedRateLimitingInterface[ctrl.Request]) error {
			// Register on the leader before workers start. Service retirements
			// can then enqueue waiters even if their conflict retry is far off.
			if err := m.GetFieldIndexer().IndexField(ctx, &core.Service{}, waitingVIPIndex, r.waitingVIPs); err != nil {
				return err
			}
			if err := r.startClaimWatch(ctx, m, queue.Add); err != nil {
				return err
			}
			r.vipReleased = func(ctx context.Context, owner client.ObjectKey, vip netip.Addr) {
				r.enqueueVIPWaiters(ctx, owner, vip, queue.Add)
				if r.notify != nil {
					r.notify(ctx, []string{vip.String()}, owner)
				}
			}
			if err := r.startMetrics(ctx, func(key client.ObjectKey) { queue.Add(ctrl.Request{NamespacedName: key}) }); err != nil {
				return err
			}
			close(ready)
			queue.Add(ctrl.Request{})
			return nil
		})).
		Watches(&discovery.EndpointSlice{}, r.sliceHandler()).
		Watches(&core.Node{}, r.nodeHandler(),
			builder.WithPredicates(nodeEvents(r.Selector))).
		Complete(r)
}

func (r *Reconciler) waitingVIPs(obj client.Object) []string {
	s := obj.(*core.Service)
	input := classifyService(s, r.WatchNamespaces, r.Allowed)
	requested := input.request
	if input.leaving || input.shutdown() {
		return nil
	}
	var waiting []string
	for _, addr := range requested {
		if !hasIngress(s, addr) || !confirmedPublication(s, addr) {
			waiting = append(waiting, addr.String())
		}
	}
	return waiting
}

func (r *Reconciler) enqueueVIPWaiters(ctx context.Context, owner client.ObjectKey, vip netip.Addr, enqueue func(ctrl.Request)) {
	var waiting core.ServiceList
	if err := r.Client.List(ctx, &waiting, client.MatchingFields{waitingVIPIndex: vip.String()}); err != nil {
		// The normal conflict retry still runs if this hint cannot be delivered.
		ctrl.LoggerFrom(ctx).Error(err, "list Services waiting for released VIP", "vip", vip.String())
		return
	}
	for i := range waiting.Items {
		key := client.ObjectKeyFromObject(&waiting.Items[i])
		if key != owner {
			enqueue(ctrl.Request{NamespacedName: key})
		}
	}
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
	if err := r.Client.List(ctx, &list); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list Services for Node event")
		return nil
	}
	var requests []ctrl.Request
	for i := range list.Items {
		s := &list.Items[i]
		if Managed(s, r.WatchNamespaces) {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)})
		}
	}
	return requests
}

func (r *Reconciler) serviceForSlice(ctx context.Context, obj client.Object) []ctrl.Request {
	key := client.ObjectKey{Namespace: obj.GetNamespace(), Name: obj.GetLabels()[discovery.LabelServiceName]}
	if key.Name == "" {
		return nil
	}
	var s core.Service
	err := r.Client.Get(ctx, key, &s)
	if apierrors.IsNotFound(err) || err == nil && (!Managed(&s, r.WatchNamespaces) || s.Spec.ExternalTrafficPolicy != core.ServiceExternalTrafficPolicyLocal) {
		return nil
	}
	// On cache errors, let the worker perform its normal authoritative read.
	return []ctrl.Request{{NamespacedName: key}}
}

func (r *Reconciler) nodeHandler() handler.EventHandler {
	mapped := handler.EnqueueRequestsFromMapFunc(r.servicesForNode)
	return handler.Funcs{
		CreateFunc:  mapped.Create,
		DeleteFunc:  mapped.Delete,
		GenericFunc: mapped.Generic,
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[ctrl.Request]) {
			// nodeEvents already compared the old and new Node. Both map to the same Services.
			for _, req := range r.servicesForNode(ctx, e.ObjectNew) {
				q.Add(req)
			}
		},
	}
}

func (r *Reconciler) sliceHandler() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(r.serviceForSlice)
}
