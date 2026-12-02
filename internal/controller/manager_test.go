package controller

import (
	"slices"
	"testing"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
