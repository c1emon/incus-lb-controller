package controller

import (
	"context"
	"errors"
	"slices"
	"testing"

	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestNodeEvents(t *testing.T) {
	filter := nodeEvents(map[string]string{"ingress": "yes"})
	node := desiredTestNode("gateway", "192.0.2.1", "2001:db8::1")
	for _, tc := range []struct {
		name   string
		update func(*core.Node)
		want   bool
	}{
		{"heartbeat", func(n *core.Node) { n.Status.Conditions[0].LastHeartbeatTime = metav1.Now() }, false},
		{"unrelated label", func(n *core.Node) { n.Labels["zone"] = "east" }, false},
		{"selector exit", func(n *core.Node) { delete(n.Labels, "ingress") }, true},
		{"ready change", func(n *core.Node) { n.Status.Conditions[0].Status = core.ConditionUnknown }, true},
		{"external address", func(n *core.Node) {
			n.Status.Addresses = append(n.Status.Addresses, core.NodeAddress{Type: core.NodeExternalIP, Address: "198.51.100.2"})
		}, false},
		{"IPv4 changed", func(n *core.Node) { n.Status.Addresses[0].Address = "192.0.2.2" }, true},
		{"IPv6 removed", func(n *core.Node) { n.Status.Addresses = n.Status.Addresses[:1] }, true},
		{"address order and duplicates", func(n *core.Node) {
			slices.Reverse(n.Status.Addresses)
			n.Status.Addresses = append(n.Status.Addresses, n.Status.Addresses[0])
		}, false},
		{"equivalent IPv6 spelling", func(n *core.Node) { n.Status.Addresses[1].Address = "2001:0db8::1" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after := node.DeepCopy()
			tc.update(after)
			for _, e := range []event.UpdateEvent{{ObjectOld: &node, ObjectNew: after}, {ObjectOld: after, ObjectNew: &node}} {
				if got := filter.Update(e); got != tc.want {
					t.Fatalf("Update()=%v, want %v", got, tc.want)
				}
			}
		})
	}
	other := node.DeepCopy()
	delete(other.Labels, "ingress")
	newOther := other.DeepCopy()
	newOther.Status.Addresses = nil
	if filter.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: newOther}) {
		t.Fatal("address churn on unselected node triggered event")
	}
	if !filter.Create(event.CreateEvent{Object: &node}) || !filter.Delete(event.DeleteEvent{Object: &node}) {
		t.Fatal("node creation and deletion must still trigger reconciliation")
	}
	if filter.Create(event.CreateEvent{Object: other}) || filter.Delete(event.DeleteEvent{Object: other}) {
		t.Fatal("unselected node creation or deletion triggered reconciliation")
	}
}

func TestSliceEventTargets(t *testing.T) {
	f := newReconcileFixture(t)
	slice := desiredTestSlice(discovery.AddressTypeIPv4, "http", "worker")
	check := func(want bool) {
		t.Helper()
		got := f.r.serviceForSlice(f.ctx, &slice)
		if want && !slices.Equal(got, []ctrl.Request{f.req}) || !want && len(got) != 0 {
			t.Fatalf("unexpected slice targets %v (want enqueue: %v)", got, want)
		}
	}
	check(false) // Cluster policy
	f.edit(func(s *core.Service) { s.Spec.ExternalTrafficPolicy = core.ServiceExternalTrafficPolicyLocal })
	check(true)
	f.edit(func(s *core.Service) { s.Spec.LoadBalancerClass = nil })
	check(false)
	slice.Labels[discovery.LabelServiceName] = "missing"
	check(false)
	slice.Labels[discovery.LabelServiceName] = f.req.Name
	f.r.Client = interceptor.NewClient(f.k, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("cache unavailable")
		},
	})
	check(true)
}

func TestNodeUpdateListsServicesOnce(t *testing.T) {
	f := newReconcileFixture(t)
	lists := 0
	f.r.Client = interceptor.NewClient(f.k, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lists++
			return c.List(ctx, list, opts...)
		},
	})
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[ctrl.Request]())
	defer queue.ShutDown()
	f.r.nodeHandler().Update(f.ctx, event.UpdateEvent{ObjectOld: &core.Node{}, ObjectNew: &core.Node{}}, queue)
	if lists != 1 || queue.Len() != 1 {
		t.Fatalf("got %d lists and %d queued Services", lists, queue.Len())
	}
}

func TestSliceReassignmentEnqueuesBothServices(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *core.Service) { s.Spec.ExternalTrafficPolicy = core.ServiceExternalTrafficPolicyLocal })
	second := &core.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.req.Namespace, Name: "other"},
		Spec:       f.get().Spec,
	}
	if err := f.k.Create(f.ctx, second); err != nil {
		t.Fatal(err)
	}
	before := desiredTestSlice(discovery.AddressTypeIPv4, "http", "worker")
	after := before.DeepCopy()
	after.Labels[discovery.LabelServiceName] = second.Name
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[ctrl.Request]())
	defer queue.ShutDown()
	f.r.sliceHandler().Update(f.ctx, event.UpdateEvent{ObjectOld: &before, ObjectNew: after}, queue)
	want := map[client.ObjectKey]bool{f.req.NamespacedName: true, client.ObjectKeyFromObject(second): true}
	if queue.Len() != len(want) {
		t.Fatalf("queued %d Services, want %v", queue.Len(), want)
	}
	for queue.Len() > 0 {
		req, _ := queue.Get()
		queue.Done(req)
		if !want[req.NamespacedName] {
			t.Fatalf("unexpected request %v, remaining expected keys %v", req, want)
		}
		delete(want, req.NamespacedName)
	}
}
