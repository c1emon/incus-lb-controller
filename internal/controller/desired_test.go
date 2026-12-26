package controller

import (
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

func TestServiceExamples(t *testing.T) {
	document, err := os.ReadFile("../../docs/services.md")
	if err != nil {
		t.Fatal(err)
	}
	entries := strings.Split(string(document), "```yaml\n")[1:]
	if len(entries) != 4 {
		t.Fatalf("want two Services, one Claim and an annotation block, got %d", len(entries))
	}
	allowed := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8::/64")}
	for i, entry := range entries[:2] {
		body, _, _ := strings.Cut(entry, "```")
		var svc corev1.Service
		if err := yaml.UnmarshalStrict([]byte(body), &svc); err != nil {
			t.Fatal(err)
		}
		svc.Namespace = "business"
		svc.Spec.Ports[0].NodePort = 32080
		request, err := RequestedVIPs(&svc, allowed)
		if err != nil || len(request) != i+1 {
			t.Fatalf("%s: %v %v", svc.Name, request, err)
		}
		if !Managed(&svc, []string{"business"}) || Managed(&svc, []string{"other"}) || ValidatePorts(&svc) != nil {
			t.Fatalf("incorrect admission for %s", svc.Name)
		}
		if i == 1 {
			var c claim
			body, _, _ = strings.Cut(entries[2], "```")
			if err := yaml.UnmarshalStrict([]byte(body), &c); err != nil {
				t.Fatal(err)
			}
			var m metav1.ObjectMeta
			body, _, _ = strings.Cut(entries[3], "```")
			if err := yaml.UnmarshalStrict([]byte(body), &m); err != nil {
				t.Fatal(err)
			}
			mixed := svc.DeepCopy()
			mixed.Namespace = "lb-test"
			mixed.Annotations = m.Annotations
			got, err := (claimSet{c.Name: &c}).resolve(mixed, allowed)
			if err != nil || !reflect.DeepEqual(got, request) {
				t.Fatalf("mixed sources: %v %v", got, err)
			}
		}
		oldClass := svc.Spec.LoadBalancerClass
		for _, class := range []*string{nil, ptr.To("other"), ptr.To("incus-lb-controller.io/ovn")} {
			svc.Spec.LoadBalancerClass = class
			if Managed(&svc, []string{"business"}) {
				t.Error("accepted other class")
			}
		}
		svc.Spec.LoadBalancerClass = oldClass
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		if Managed(&svc, []string{"business"}) {
			t.Error("accepted ClusterIP")
		}
	}
}

func TestInvalidVIPAndPortDeclarations(t *testing.T) {
	allowed := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8::/64")}
	svc := corev1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}, Spec: corev1.ServiceSpec{IPFamilies: []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}}}
	svc.Annotations["incus-lb-controller.io/vips"] = "192.0.2.44,2001:db8::4"
	if got, err := RequestedVIPs(&svc, allowed); err == nil || len(got) != 0 {
		t.Fatal("legacy vips authorized addresses")
	}
	for _, pair := range [][2]string{
		{"", "2001:db8::4"},
		{"bad", "2001:db8::4"},
		{"192.0.2.44", ""},
		{"192.0.2.44,192.0.2.45", "2001:db8::4"},
		{"192.0.2.44", "2001:db8:1::4"},
		{"192.0.2.44", "2001:db8::4%eth0"},
		{"::ffff:192.0.2.44", "2001:db8::4"},
	} {
		svc.Annotations[lbapi.VIP4Annotation], svc.Annotations[lbapi.VIP6Annotation] = pair[0], pair[1]
		partial, err := RequestedVIPs(&svc, allowed)
		if err == nil || len(partial) != 1 {
			t.Errorf("expected only the valid family for %q, got %v, %v", pair, partial, err)
		}
	}
	svc.Annotations[lbapi.VIP4Annotation], svc.Annotations[lbapi.VIP6Annotation] = "192.0.2.44", "2001:db8::4"
	request, err := RequestedVIPs(&svc, allowed)
	if err != nil || request[svc.Spec.IPFamilies[0]].String() != "2001:db8::4" {
		t.Fatalf("IPv6 priority: %v %v", request, err)
	}
	svc.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
	delete(svc.Annotations, lbapi.VIP6Annotation)
	svc.Annotations[lbapi.VIP4Annotation] = "2001:db8::4"
	if _, err := RequestedVIPs(&svc, allowed); err == nil {
		t.Error("accepted wrong family")
	}
	for _, port := range []corev1.ServicePort{{Port: 80, Protocol: corev1.ProtocolTCP}, {Port: 80, NodePort: 65536, Protocol: corev1.ProtocolTCP}, {Port: 0, NodePort: 30001, Protocol: corev1.ProtocolTCP}, {Port: 80, NodePort: 30001, Protocol: corev1.ProtocolSCTP}} {
		svc.Spec.Ports = []corev1.ServicePort{port}
		if ValidatePorts(&svc) == nil {
			t.Fatalf("accepted invalid port %+v", port)
		}
	}
}

func desiredTestNode(name string, addresses ...string) corev1.Node {
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"ingress": "yes"}}}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	for _, addr := range addresses {
		node.Status.Addresses = append(node.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: addr})
	}
	return node
}

func desiredTestSlice(family discoveryv1.AddressType, portName, node string) discoveryv1.EndpointSlice {
	return discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Labels: map[string]string{discoveryv1.LabelServiceName: "web"}}, AddressType: family,
		Ports:     []discoveryv1.EndpointPort{{Name: ptr.To(portName), Port: ptr.To(int32(8080))}},
		Endpoints: []discoveryv1.Endpoint{{NodeName: ptr.To(node)}}}
}

func TestDesiredRulesByFamilyAndPort(t *testing.T) {
	s := corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web"}, Spec: corev1.ServiceSpec{ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyCluster, Ports: []corev1.ServicePort{
		{Name: "http", Port: 80, NodePort: 30123, Protocol: corev1.ProtocolTCP}, {Name: "metrics", Port: 9090, NodePort: 31456, Protocol: corev1.ProtocolTCP}}}}
	nodes := []corev1.Node{desiredTestNode("b", "10.9.0.3", "2001:db8:9::3"), desiredTestNode("a", "10.9.0.2", "2001:db8:9::2", "10.10.0.2", "10.9.0.2")}
	inputs := []discoveryv1.EndpointSlice{desiredTestSlice(discoveryv1.AddressTypeIPv4, "http", "a"), desiredTestSlice(discoveryv1.AddressTypeIPv4, "metrics", "b"), desiredTestSlice(discoveryv1.AddressTypeIPv6, "http", "a")}
	build := func(f corev1.IPFamily) (incus.Rules, []nodeAddressMismatch) {
		prefix := "10.9.0.0/24"
		if f == corev1.IPv6Protocol {
			prefix = "2001:db8:9::/64"
		}
		rules, warnings, _ := DesiredRules(&s, f, netip.MustParsePrefix(prefix), map[string]string{"ingress": "yes"}, nodes, inputs)
		return rules, warnings
	}
	for _, f := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
		rules, warnings := build(f)
		if len(rules.Ports) != 2 || len(rules.Backends) != 4 || len(warnings) != 0 {
			t.Fatalf("Cluster %s: %+v %v", f, rules, warnings)
		}
		slices.Reverse(nodes)
		again, _ := build(f)
		if !reflect.DeepEqual(rules, again) {
			t.Error("unstable node order")
		}
	}
	s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	v4, _ := build(corev1.IPv4Protocol)
	if len(v4.Ports) != 2 || len(v4.Backends) != 2 || v4.Backends[0].TargetAddress != "10.9.0.2" || v4.Backends[0].TargetPort != "30123" ||
		v4.Backends[1].TargetAddress != "10.9.0.3" || v4.Backends[1].TargetPort != "31456" {
		t.Fatalf("asymmetric ports: %+v", v4)
	}
	for i, p := range v4.Ports {
		if !slices.Equal(p.TargetBackend, []string{v4.Backends[i].Name}) {
			t.Fatalf("backend names: %+v", v4)
		}
	}
	v6, _ := build(corev1.IPv6Protocol)
	if len(v6.Ports) != 1 || len(v6.Backends) != 1 || v6.Backends[0].TargetAddress != "2001:db8:9::2" {
		t.Fatalf("IPv6: %+v", v6)
	}
	inputs[2].Endpoints = nil
	v6, _ = build(corev1.IPv6Protocol)
	v4Again, _ := build(corev1.IPv4Protocol)
	if len(v6.Ports)+len(v6.Backends) != 0 || !reflect.DeepEqual(v4, v4Again) {
		t.Fatal("IPv6 endpoint removal changed IPv4 or retained forwarding")
	}
	inputs[1].Endpoints[0].Conditions.Terminating = ptr.To(true)
	v4, _ = build(corev1.IPv4Protocol)
	if len(v4.Ports) != 1 || v4.Ports[0].ListenPort != "80" {
		t.Fatalf("terminating endpoint: %+v", v4)
	}
	for i := range nodes {
		if nodes[i].Name == "a" {
			nodes[i].Status.Conditions[0].Status = corev1.ConditionFalse
		}
	}
	v4, _ = build(corev1.IPv4Protocol)
	if len(v4.Backends) != 0 {
		t.Fatalf("unready node: %+v", v4)
	}
}

func TestDesiredInternalIPsAndUnnamedPort(t *testing.T) {
	s := corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps"}, Spec: corev1.ServiceSpec{ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal, Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolUDP, Port: 53, NodePort: 30553}}}}
	nodes := []corev1.Node{desiredTestNode("a", "10.9.0.2", "10.10.0.2"), desiredTestNode("b", "10.9.0.3", "10.9.0.4"), desiredTestNode("c", "10.10.0.4"), desiredTestNode("d", "10.9.0.5")}
	nodes[3].Labels = nil
	slice := desiredTestSlice(discoveryv1.AddressTypeIPv4, "", "a")
	s.UID = "new-service"
	slice.Ports[0].Name = nil
	slice.Ports[0].Protocol = ptr.To(corev1.ProtocolUDP)
	build := func() (incus.Rules, []nodeAddressMismatch) {
		rules, warnings, _ := DesiredRules(&s, corev1.IPv4Protocol, netip.MustParsePrefix("10.9.0.0/24"), map[string]string{"ingress": "yes"}, nodes, []discoveryv1.EndpointSlice{slice})
		return rules, warnings
	}
	rules, warnings := build()
	if len(rules.Backends) != 1 || rules.Backends[0].TargetAddress != "10.9.0.2" || rules.Ports[0].Protocol != "udp" || len(warnings) != 2 ||
		warnings[0].node.Name != "b" || warnings[0].matching != 2 || warnings[1].node.Name != "c" || warnings[1].matching != 0 {
		t.Fatalf("got %+v %v", rules, warnings)
	}
	slice.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: s.Name, UID: s.UID}}
	if rules, _ := build(); len(rules.Ports) != 1 {
		t.Fatal("rejected current Service owner")
	}
	for _, modify := range []func(*discoveryv1.EndpointSlice){
		func(slice *discoveryv1.EndpointSlice) { slice.OwnerReferences[0].UID = "previous-service" },
		func(s *discoveryv1.EndpointSlice) { s.Namespace = "other" },
		func(s *discoveryv1.EndpointSlice) { s.Labels[discoveryv1.LabelServiceName] = "other" },
		func(s *discoveryv1.EndpointSlice) { s.Ports[0].Protocol = nil },
		func(s *discoveryv1.EndpointSlice) { s.Ports[0].Port = nil },
		func(s *discoveryv1.EndpointSlice) { s.Ports[0].Port = ptr.To(int32(0)) },
		func(s *discoveryv1.EndpointSlice) { s.Endpoints[0].Conditions.Ready = ptr.To(false) },
	} {
		original := slice.DeepCopy()
		modify(&slice)
		if rules, _ := build(); len(rules.Ports) != 0 {
			t.Errorf("accepted ineligible slice %+v", slice)
		}
		slice = *original
	}
}
