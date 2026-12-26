package controller

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"testing"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestListenerMetricsPartialFailureAndRecovery(t *testing.T) {
	f := newReconcileFixture(t)
	m := new(controllerMetrics)
	f.r.metrics = m
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP4Annotation], s.Annotations[lbapi.VIP6Annotation] = vipA.String(), vip6.String()
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
		s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "https", Protocol: corev1.ProtocolTCP, Port: 443, NodePort: 31443})
	})
	for _, family := range []discoveryv1.AddressType{discoveryv1.AddressTypeIPv4, discoveryv1.AddressTypeIPv6} {
		for _, name := range []string{"http", "https"} {
			slice := desiredTestSlice(family, name, "worker")
			slice.Name = string(family) + "-" + name
			if err := f.k.Create(f.ctx, &slice); err != nil {
				t.Fatal(err)
			}
		}
	}
	counts := func(want4, want6 int) {
		t.Helper()
		if v4, v6 := m.listeners.count(corev1.IPv4Protocol), m.listeners.count(corev1.IPv6Protocol); v4 != want4 || v6 != want6 {
			t.Fatalf("missing listeners IPv4=%d IPv6=%d, want %d and %d", v4, v6, want4, want6)
		}
	}
	changeEndpoint := func(available bool) {
		t.Helper()
		var slice discoveryv1.EndpointSlice
		if err := f.k.Get(f.ctx, client.ObjectKey{Namespace: "apps", Name: "IPv4-https"}, &slice); err != nil {
			t.Fatal(err)
		}
		slice.Endpoints[0].Conditions.Ready = &available
		if err := f.k.Update(f.ctx, &slice); err != nil {
			t.Fatal(err)
		}
	}
	f.steps(4)
	counts(0, 0)
	changeEndpoint(false)
	f.steps(2)
	counts(1, 0)
	f.assertEvent("NoEligibleBackends IPv4 TCP/443")
	f.edit(func(s *corev1.Service) {
		s.Annotations[lbapi.VIP4Annotation], s.Annotations[lbapi.VIP6Annotation] = vipB.String(), vip6.String()
	})
	f.steps(4)
	counts(1, 0)

	changeEndpoint(true)
	f.r.Client = unavailableNodeList{f.k}
	if err := f.step(); err == nil {
		t.Fatal("expected discovery failure")
	}
	counts(1, 0)
	f.r.Client = f.k
	f.steps(1)
	counts(0, 0)
	changeEndpoint(false)
	f.steps(1)
	counts(1, 0)
	f.edit(func(s *corev1.Service) { s.Spec.Ports = s.Spec.Ports[:1] })
	f.steps(1)
	counts(0, 0)
	f.edit(func(s *corev1.Service) {
		s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "https", Protocol: corev1.ProtocolTCP, Port: 443, NodePort: 31443})
	})
	f.steps(1)
	counts(1, 0)
	f.edit(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeClusterIP })
	f.steps(1)
	counts(0, 0)
}

func TestListenerMetricsClearPreviousServiceIdentity(t *testing.T) {
	f := newReconcileFixture(t)
	m := new(controllerMetrics)
	s := f.get()
	key := client.ObjectKeyFromObject(s)
	for _, uid := range []types.UID{"replacement-uid", ""} {
		m.replaceListeners(s, map[corev1.IPFamily][]listenerPort{corev1.IPv4Protocol: {{corev1.ProtocolTCP, 443}}})
		m.listenerWaiting = map[client.ObjectKey]types.UID{key: s.UID}
		m.cleanupWaiting = map[client.ObjectKey]types.UID{key: s.UID}
		m.listenerIdentity(key, uid)
		if len(m.listeners)+len(m.listenerWaiting)+len(m.cleanupWaiting) != 0 {
			t.Fatal("previous Service still contributes after direct read")
		}
	}
}

type changedSubnetStore struct{ *testLBStore }

func (m changedSubnetStore) Subnets(ctx context.Context) (map[bool]netip.Prefix, error) {
	subnets, err := m.testLBStore.Subnets(ctx)
	subnets[true] = netip.MustParsePrefix("10.20.0.0/24")
	return subnets, err
}

func TestNodeAddressAction(t *testing.T) {
	subnet := netip.MustParsePrefix("10.20.0.0/16")
	if nodeAddressAction(vipA, subnet, 0) == nodeAddressAction(vipB, subnet, 0) {
		t.Fatal("distinct VIPs share a Node address warning series")
	}
	longestIP := netip.MustParseAddr("ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff")
	action := nodeAddressAction(longestIP, netip.PrefixFrom(longestIP, 128), math.MaxInt)
	if len(action) > 128 {
		t.Fatalf("action exceeds the Event limit: %d bytes", len(action))
	}
}

func TestDiscoveryWarningsSurviveAggregation(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP4Annotation], s.Annotations[lbapi.VIP6Annotation] = vipA.String(), vip6.String()
	})
	f.steps(4)
	f.edit(func(s *corev1.Service) {
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
		s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "https", Protocol: corev1.ProtocolTCP, Port: 443, NodePort: 31443})
	})
	for _, name := range []string{"no-ip-a", "no-ip-b"} {
		node := desiredTestNode(name)
		node.UID = types.UID(name + "-uid")
		if err := f.k.Create(f.ctx, &node); err != nil {
			t.Fatal(err)
		}
	}
	f.steps(2) // Settle the Service status before observing repeated warnings.

	api := fake.NewClientset().EventsV1()
	broadcaster := events.NewBroadcaster(&events.EventSinkImpl{Interface: api})
	t.Cleanup(broadcaster.Shutdown)
	if err := broadcaster.StartRecordingToSinkWithContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.r.Recorder = distinctEventClock{broadcaster.NewRecorder(scheme.Scheme, LeaseName)}
	f.steps(1) // All warnings use the same Service resourceVersion.

	want := map[string]string{}
	for _, family := range []struct{ name, vip, subnet string }{
		{"IPv4", vipA.String(), "10.20.0.0/16"}, {"IPv6", vip6.String(), "fd42::/64"},
	} {
		for _, port := range []int{80, 443} {
			want[fmt.Sprintf("%s TCP/%d has no eligible backends", family.name, port)] = "NoEligibleBackends"
		}
		for _, node := range []string{"no-ip-a", "no-ip-b"} {
			want[fmt.Sprintf("%s VIP %s: node %s has 0 matching %s InternalIPs in %s", family.name, family.vip, node, family.name, family.subnet)] = "NodeAddressMismatch"
		}
	}
	err := wait.PollUntilContextTimeout(t.Context(), 10*time.Millisecond, 3*time.Second, true, func(ctx context.Context) (bool, error) {
		list, err := api.Events(f.req.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		for _, e := range list.Items {
			if e.Regarding.Name == f.req.Name && e.Type == corev1.EventTypeWarning && want[e.Note] == e.Reason {
				delete(want, e.Note)
			}
		}
		return len(want) == 0, nil
	})
	if err != nil {
		t.Fatalf("missing discovery warnings %v: %v", want, err)
	}

	for _, name := range []string{"no-ip-a", "no-ip-b"} {
		var node corev1.Node
		if err := f.k.Get(f.ctx, client.ObjectKey{Name: name}, &node); err != nil {
			t.Fatal(err)
		}
		previousVersion := node.ResourceVersion
		if name == "no-ip-a" {
			node.Annotations = map[string]string{"example.com/updated": "true"}
			err = f.k.Update(f.ctx, &node)
		} else {
			node.Status.Addresses = []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "10.20.0.11"},
				{Type: corev1.NodeInternalIP, Address: "10.20.0.12"},
			}
			err = f.k.Status().Update(f.ctx, &node)
		}
		if err != nil {
			t.Fatal(err)
		}
		if node.ResourceVersion == previousVersion {
			t.Fatal("Node update did not advance resourceVersion")
		}
	}
	f.steps(1)
	wantCounts := map[string]int32{
		fmt.Sprintf("IPv4 VIP %s: node no-ip-a has 0 matching IPv4 InternalIPs in 10.20.0.0/16", vipA): 2,
		fmt.Sprintf("IPv6 VIP %s: node no-ip-a has 0 matching IPv6 InternalIPs in fd42::/64", vip6):    2,
		fmt.Sprintf("IPv4 VIP %s: node no-ip-b has 0 matching IPv4 InternalIPs in 10.20.0.0/16", vipA): 1,
		fmt.Sprintf("IPv4 VIP %s: node no-ip-b has 2 matching IPv4 InternalIPs in 10.20.0.0/16", vipA): 1,
		fmt.Sprintf("IPv6 VIP %s: node no-ip-b has 0 matching IPv6 InternalIPs in fd42::/64", vip6):    2,
	}
	err = wait.PollUntilContextTimeout(t.Context(), 10*time.Millisecond, 3*time.Second, true, func(ctx context.Context) (bool, error) {
		list, err := api.Events(f.req.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		counts := make(map[string]int32)
		for _, e := range list.Items {
			if e.Reason != "NodeAddressMismatch" {
				continue
			}
			if e.Related == nil || e.Related.Kind != "Node" || e.Related.APIVersion != "v1" || e.Related.UID != types.UID(e.Related.Name+"-uid") {
				t.Fatalf("unexpected related Node reference: %+v", e.Related)
			}
			count := int32(1)
			if e.Series != nil {
				count = e.Series.Count
			}
			if _, exists := counts[e.Note]; exists {
				t.Fatalf("duplicate Node warning series for %s", e.Note)
			}
			counts[e.Note] = count
		}
		return maps.Equal(counts, wantCounts), nil
	})
	if err != nil {
		t.Fatalf("Node warning notes or counts did not converge to %v: %v", wantCounts, err)
	}

	rv := f.get().ResourceVersion
	f.r.Store = changedSubnetStore{f.store}
	f.steps(1)
	if f.get().ResourceVersion != rv {
		t.Fatal("subnet change unexpectedly updated the Service")
	}
	wantSubnet := fmt.Sprintf("IPv4 VIP %s: node no-ip-a has 0 matching IPv4 InternalIPs in 10.20.0.0/24", vipA)
	err = wait.PollUntilContextTimeout(t.Context(), 10*time.Millisecond, 3*time.Second, true, func(ctx context.Context) (bool, error) {
		list, err := api.Events(f.req.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		for _, e := range list.Items {
			if e.Reason == "NodeAddressMismatch" && e.Note == wantSubnet {
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("missing refreshed subnet warning %q: %v", wantSubnet, err)
	}
}

// The broadcaster names events using the Service name and wall-clock
// nanoseconds. Separate adjacent samples on coarse clocks so this test
// exercises series aggregation independently of create-name collisions.
type distinctEventClock struct{ events.EventRecorder }

func (d distinctEventClock) Eventf(regarding, related runtime.Object, kind, reason, action, note string, args ...any) {
	d.EventRecorder.Eventf(regarding, related, kind, reason, action, note, args...)
	time.Sleep(time.Millisecond)
}
