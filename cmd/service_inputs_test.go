package main

import (
	"os"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/controller"
	v "k8s.io/api/core/v1"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestServiceInputPersistence(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires local envtest")
	}
	e := &envtest.Environment{UseExistingCluster: new(false)}
	e.ControlPlane.GetAPIServer().Configure().Set("service-cluster-ip-range", "10.81.0.0/16,fd81::/108")
	cfg, err := e.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := &v.Service{ObjectMeta: m.ObjectMeta{Name: "input-contract", Namespace: "default", Annotations: map[string]string{v.AnnotationLoadBalancerSourceRangesKey: "198.51.100.0/24", controller.VIPsAnnotation: "192.0.2.40"}}, Spec: v.ServiceSpec{Type: v.ServiceTypeLoadBalancer, LoadBalancerClass: new(controller.LoadBalancerClass), Ports: []v.ServicePort{{Port: 80}}}}
	if err := c.Create(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if s.Annotations[v.AnnotationLoadBalancerSourceRangesKey] == "" || len(s.Spec.LoadBalancerSourceRanges) != 0 {
		t.Fatal("legacy annotation was converted")
	}
	delete(s.Annotations, v.AnnotationLoadBalancerSourceRangesKey)
	s.Spec.IPFamilyPolicy = new(v.IPFamilyPolicyRequireDualStack)
	s.Annotations[controller.VIPsAnnotation] += ",2001:db8::40"
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if len(s.Spec.IPFamilies) != 2 {
		t.Fatal("expected dual stack")
	}
	s.Spec.IPFamilyPolicy = new(v.IPFamilyPolicySingleStack)
	s.Spec.IPFamilies = s.Spec.IPFamilies[:1]
	s.Spec.ClusterIPs = s.Spec.ClusterIPs[:1]
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if len(s.Spec.IPFamilies) != 1 || s.Annotations[controller.VIPsAnnotation] != "192.0.2.40,2001:db8::40" {
		t.Fatal("unexpected shrink result")
	}
}
