package controller

import (
	"cmp"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/c1emon/incus-lb-controller/internal/config"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/lxc/incus/v7/shared/api"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	LoadBalancerClass = "incus-lb-controller.io/ovn"
	VIPsAnnotation    = "incus-lb-controller.io/vips"
)

func Managed(s *corev1.Service, scope config.NamespaceScope) bool {
	return scope.Contains(s.Namespace) && s.Spec.Type == corev1.ServiceTypeLoadBalancer &&
		s.Spec.LoadBalancerClass != nil && *s.Spec.LoadBalancerClass == LoadBalancerClass
}

func RequestedVIPs(s *corev1.Service, allowed []netip.Prefix) (map[corev1.IPFamily]netip.Addr, error) {
	requested := make(map[corev1.IPFamily]netip.Addr)
	for _, token := range strings.Split(s.Annotations[VIPsAnnotation], ",") {
		address, err := netip.ParseAddr(strings.TrimSpace(token))
		if err != nil || address.Zone() != "" || address.Is4In6() {
			return nil, fmt.Errorf("%s requires IPv4 or IPv6 address literals", VIPsAnnotation)
		}
		family := corev1.IPv6Protocol
		if address.Is4() {
			family = corev1.IPv4Protocol
		}
		if requested[family].IsValid() || !slices.Contains(s.Spec.IPFamilies, family) {
			return nil, fmt.Errorf("%s has duplicate or unexpected family %s", VIPsAnnotation, family)
		}
		if !slices.ContainsFunc(allowed, func(p netip.Prefix) bool { return p.Contains(address) }) {
			return nil, fmt.Errorf("%s address %s outside allowedVIPCIDRs", VIPsAnnotation, address)
		}
		requested[family] = address
	}
	if len(requested) != len(s.Spec.IPFamilies) {
		return nil, fmt.Errorf("%s must contain one address per spec.ipFamilies entry", VIPsAnnotation)
	}
	return requested, nil
}

func validPort(port int32) bool { return port >= 1 && port <= 65535 }

func ValidatePorts(s *corev1.Service) error {
	if len(s.Spec.Ports) == 0 {
		return fmt.Errorf("spec.ports is empty")
	}
	for i, port := range s.Spec.Ports {
		if !validPort(port.Port) || !validPort(port.NodePort) {
			return fmt.Errorf("spec.ports[%d] requires valid port and nodePort", i)
		}
		if port.Protocol != corev1.ProtocolTCP && port.Protocol != corev1.ProtocolUDP {
			return fmt.Errorf("spec.ports[%d].protocol must be TCP or UDP", i)
		}
	}
	return nil
}

func readyNode(node *corev1.Node) bool {
	return slices.ContainsFunc(node.Status.Conditions, func(condition corev1.NodeCondition) bool {
		return condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
	})
}

// A manual EndpointSlice can be associated by label alone. When the slice
// names a Service owner, require the identity of this incarnation.
func sliceOwnedByService(slice *discoveryv1.EndpointSlice, s *corev1.Service) bool {
	hasServiceOwner := false
	for _, owner := range slice.OwnerReferences {
		if owner.APIVersion == "v1" && owner.Kind == "Service" {
			hasServiceOwner = true
			if owner.Name == s.Name && owner.UID == s.UID {
				return true
			}
		}
	}
	return !hasServiceOwner
}

// localNodes returns eligible node names for one listener. The EndpointSlice port
// identifies which Pods can serve the listener; the forward itself uses NodePort.
func localNodes(s *corev1.Service, family corev1.IPFamily, port corev1.ServicePort, endpointSlices []discoveryv1.EndpointSlice) map[string]bool {
	nodes := make(map[string]bool)
	for _, slice := range endpointSlices {
		if slice.Namespace != s.Namespace || slice.Labels[discoveryv1.LabelServiceName] != s.Name || string(slice.AddressType) != string(family) || !sliceOwnedByService(&slice, s) {
			continue
		}
		match := slices.ContainsFunc(slice.Ports, func(p discoveryv1.EndpointPort) bool {
			var name string
			if p.Name != nil {
				name = *p.Name
			}
			protocol := corev1.ProtocolTCP
			if p.Protocol != nil {
				protocol = *p.Protocol
			}
			return p.Port != nil && validPort(*p.Port) && protocol == port.Protocol && name == port.Name &&
				(name != "" || len(s.Spec.Ports) == 1)
		})
		if !match {
			continue
		}
		for _, ep := range slice.Endpoints {
			if ep.NodeName != nil && (ep.Conditions.Ready == nil || *ep.Conditions.Ready) &&
				(ep.Conditions.Terminating == nil || !*ep.Conditions.Terminating) {
				nodes[*ep.NodeName] = true
			}
		}
	}
	return nodes
}

type nodeAddressMismatch struct {
	node     *corev1.Node
	matching int
}

func DesiredRules(s *corev1.Service, family corev1.IPFamily, subnet netip.Prefix, selector map[string]string, nodes []corev1.Node, endpointSlices []discoveryv1.EndpointSlice) (incus.Rules, []nodeAddressMismatch, []listenerPort) {
	var rules incus.Rules
	var warnings []nodeAddressMismatch
	targets := make(map[string]netip.Addr)
	match := labels.SelectorFromSet(selector)
	for i := range nodes {
		node := &nodes[i]
		if !match.Matches(labels.Set(node.Labels)) || !readyNode(node) {
			continue
		}
		addresses := make(map[netip.Addr]bool)
		for _, item := range node.Status.Addresses {
			address, err := netip.ParseAddr(item.Address)
			if err == nil && item.Type == corev1.NodeInternalIP && !address.Is4In6() &&
				address.Is4() == (family == corev1.IPv4Protocol) && subnet.Contains(address) {
				addresses[address] = true
			}
		}
		if len(addresses) != 1 {
			warnings = append(warnings, nodeAddressMismatch{node: node, matching: len(addresses)})
			continue
		}
		for address := range addresses {
			targets[node.Name] = address
		}
	}
	slices.SortFunc(warnings, func(a, b nodeAddressMismatch) int { return cmp.Compare(a.node.Name, b.node.Name) })
	nodeNames := slices.Sorted(maps.Keys(targets))
	ports := slices.Clone(s.Spec.Ports)
	slices.SortFunc(ports, func(a, b corev1.ServicePort) int {
		return cmp.Or(cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Port, b.Port))
	})
	seen := make(map[listenerPort]bool)
	for _, port := range ports {
		var local map[string]bool
		if s.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal {
			local = localNodes(s, family, port, endpointSlices)
		}
		listener := api.NetworkLoadBalancerPort{Protocol: strings.ToLower(string(port.Protocol)), ListenPort: strconv.Itoa(int(port.Port))}
		for _, node := range nodeNames {
			if local != nil && !local[node] {
				continue
			}
			backend := api.NetworkLoadBalancerBackend{
				Name:          node + "-" + listener.Protocol + "-" + listener.ListenPort,
				TargetAddress: targets[node].String(),
				TargetPort:    strconv.Itoa(int(port.NodePort)),
			}
			rules.Backends = append(rules.Backends, backend)
			listener.TargetBackend = append(listener.TargetBackend, backend.Name)
		}
		if len(listener.TargetBackend) > 0 {
			rules.Ports = append(rules.Ports, listener)
			seen[listenerPort{port.Protocol, port.Port}] = true
		}
	}
	var missing []listenerPort
	for _, port := range s.Spec.Ports {
		key := listenerPort{port.Protocol, port.Port}
		if !seen[key] {
			missing = append(missing, key)
			seen[key] = true
		}
	}
	return rules, warnings, missing
}
