package main

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/controller"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	coord "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Both replicas see the same external objects. The first replica's old-VIP
// delete fails so shutdown occurs after publication and before cleanup.
type sharedLB struct {
	sync.Mutex
	objects map[netip.Addr]incus.Rules
	creates map[netip.Addr]int
	calls   [2]int
	blocked bool
}

type replicaLB struct {
	state   *sharedLB
	replica int
}

func (r replicaLB) Subnets(context.Context) (map[bool]netip.Prefix, error) {
	return map[bool]netip.Prefix{true: netip.MustParsePrefix("10.42.0.0/24")}, nil
}

func (r replicaLB) Ensure(_ context.Context, _ string, a netip.Addr, v incus.Rules) error {
	s := r.state
	s.Lock()
	defer s.Unlock()
	s.calls[r.replica]++
	if _, ok := s.objects[a]; !ok {
		s.creates[a]++
	}
	s.objects[a] = v
	return nil
}

func (r replicaLB) Disable(ctx context.Context, uid string, a netip.Addr) error {
	return r.Ensure(ctx, uid, a, incus.Rules{})
}

func (r replicaLB) Delete(_ context.Context, _ string, a netip.Addr) error {
	s := r.state
	s.Lock()
	defer s.Unlock()
	s.calls[r.replica]++
	if r.replica == 0 {
		s.blocked = true
		return errors.New("injected cleanup failure")
	}
	delete(s.objects, a)
	return nil
}

func TestManagersTransferPublishedVIP(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run local API server and etcd")
	}
	env := &envtest.Environment{UseExistingCluster: new(false)}
	kube, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx := t.Context()
	api, err := client.New(kube, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	eventually := func(desc string, f func() bool) {
		t.Helper()
		limit := time.Now().Add(25 * time.Second)
		for time.Now().Before(limit) {
			if f() {
				return
			}
			time.Sleep(75 * time.Millisecond)
		}
		t.Fatal(desc)
	}
	const ns = "lb-test"
	for _, n := range []string{ns, "incus-lb-system"} {
		must(api.Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n}}))
	}
	// Exercise the deployment roles with the same namespace split as the example.
	rbac, err := os.Open("../config/rbac/access.yaml")
	must(err)
	defer rbac.Close()
	decoder := yaml.NewYAMLOrJSONDecoder(rbac, 4096)
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj)
		if errors.Is(err, io.EOF) {
			break
		}
		must(err)
		must(api.Create(ctx, &obj))
	}
	replicaConfig := rest.CopyConfig(kube)
	replicaConfig.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:incus-lb-system:incus-lb-controller",
		Groups:   []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:incus-lb-system"},
	}
	for name, address := range map[string]string{"worker-a": "10.42.0.10", "worker-b": "10.42.0.11"} {
		n := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"entry": "yes"}}}
		must(api.Create(ctx, n))
		n.Status = core.NodeStatus{
			Conditions: []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}},
			Addresses:  []core.NodeAddress{{Type: core.NodeInternalIP, Address: address}},
		}
		must(api.Status().Update(ctx, n))
	}
	old := netip.MustParseAddr("192.0.2.40")
	next := old.Next()
	const annotation = controller.VIPsAnnotation
	svc := &core.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns, Annotations: map[string]string{annotation: old.String()}},
		Spec: core.ServiceSpec{
			Type:                  core.ServiceTypeLoadBalancer,
			LoadBalancerClass:     new(controller.LoadBalancerClass),
			ExternalTrafficPolicy: core.ServiceExternalTrafficPolicyLocal,
			Ports:                 []core.ServicePort{{Name: "web", Protocol: core.ProtocolTCP, Port: 80}},
		},
	}
	must(api.Create(ctx, svc))
	ep := &discovery.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "web-v4", Namespace: ns, Labels: map[string]string{discovery.LabelServiceName: svc.Name, discovery.LabelManagedBy: "integration-test"}},
		AddressType: discovery.AddressTypeIPv4,
		Ports:       []discovery.EndpointPort{{Name: new("web"), Protocol: new(core.ProtocolTCP), Port: new(int32(8080))}},
		Endpoints:   []discovery.Endpoint{{NodeName: new("worker-a"), Addresses: []string{"10.8.0.2"}}},
	}
	must(api.Create(ctx, ep))
	state := &sharedLB{objects: map[netip.Addr]incus.Rules{}, creates: map[netip.Addr]int{}}
	start := func(id int) context.CancelFunc {
		opts := managerOptions(ns, "incus-lb-system")
		opts.Controller.SkipNameValidation = new(true)
		opts.LeaseDuration = new(5 * time.Second)
		opts.RenewDeadline = new(3 * time.Second)
		opts.RetryPeriod = new(time.Second)
		mgr, err := ctrl.NewManager(replicaConfig, opts)
		must(err)
		r := controller.Reconciler{
			Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Recorder: mgr.GetEventRecorder(controller.LeaseName),
			Endpoint: "https://incus.example.net", Project: "p", Network: "n", Namespace: ns,
			Allowed:  []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
			Selector: map[string]string{"entry": "yes"}, Store: replicaLB{state, id},
		}
		must(r.SetupWithManager(mgr))
		mctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(mctx) }()
		t.Cleanup(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(15 * time.Second):
				t.Error("manager did not stop")
			}
		})
		return cancel
	}
	published := func(a netip.Addr) bool {
		var got core.Service
		if api.Get(ctx, client.ObjectKeyFromObject(svc), &got) != nil {
			return false
		}
		ing := got.Status.LoadBalancer.Ingress
		return len(ing) == 1 && ing[0].IP == a.String() && ing[0].IPMode != nil && *ing[0].IPMode == core.LoadBalancerIPModeProxy
	}
	backend := func(ip string) bool {
		state.Lock()
		defer state.Unlock()
		bs := state.objects[old].Backends
		return len(bs) == 1 && bs[0].TargetAddress == ip
	}
	stopFirst := start(0)
	eventually("existing service was not reconciled", func() bool { return published(old) && backend("10.42.0.10") })
	start(1)
	ep.Endpoints[0].NodeName = new("worker-b")
	must(api.Update(ctx, ep))
	eventually("endpoint migration did not move traffic", func() bool { return backend("10.42.0.11") })
	// A Node address change alone must still update the active listener.
	var worker core.Node
	must(api.Get(ctx, client.ObjectKey{Name: "worker-b"}, &worker))
	worker.Status.Addresses = []core.NodeAddress{{Type: core.NodeInternalIP, Address: "10.42.0.12"}}
	must(api.Status().Update(ctx, &worker))
	eventually("Node address change did not update the backend", func() bool { return backend("10.42.0.12") })
	must(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := api.Get(ctx, client.ObjectKeyFromObject(svc), svc); err != nil {
			return err
		}
		svc.Annotations[annotation] = next.String()
		return api.Update(ctx, svc)
	}))
	eventually("new VIP was not published before old cleanup", func() bool {
		state.Lock()
		blocked := state.blocked
		state.Unlock()
		return blocked && published(next)
	})
	var lease coord.Lease
	leaseKey := client.ObjectKey{Namespace: "incus-lb-system", Name: controller.LeaseName}
	must(api.Get(ctx, leaseKey, &lease))
	firstHolder := *lease.Spec.HolderIdentity
	state.Lock()
	earlyCalls := state.calls[1]
	state.Unlock()
	if earlyCalls != 0 {
		t.Fatal("standby wrote before takeover")
	}
	stopFirst()
	eventually("standby did not recover pending cleanup", func() bool {
		state.Lock()
		defer state.Unlock()
		_, hasOld := state.objects[old]
		return !hasOld && state.calls[1] > 0 && state.creates[next] == 1
	})
	must(api.Get(ctx, leaseKey, &lease))
	if *lease.Spec.HolderIdentity == firstHolder || !published(next) {
		t.Fatal("expected new Lease holder and unchanged published VIP")
	}
}
