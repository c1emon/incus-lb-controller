package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestListenerMetricsPartialFailureAndRecovery(t *testing.T) {
	f := newReconcileFixture(t)
	m := new(controllerMetrics)
	f.r.metrics = m
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIPsAnnotation] = vipA.String() + "," + vip6.String()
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
	f.edit(func(s *corev1.Service) { s.Annotations[VIPsAnnotation] = vipB.String() + "," + vip6.String() })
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
