package main

import (
	"context"
	"net/netip"
	"os"
	"testing"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/config"
	"github.com/c1emon/incus-lb-controller/internal/controller"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestManagerNamespaceWatch(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run local API server and etcd")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	env := &envtest.Environment{UseExistingCluster: new(false), CRDDirectoryPaths: []string{"../config/claims/crd"}, ErrorIfCRDPathMissing: true}
	kube, err := env.Start()
	must(err)
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	api, err := client.New(kube, client.Options{})
	must(err)
	const system = "incus-lb-system"
	const first, second, outside = "lb-test", "lb-blue", "lb-outside"
	for _, ns := range []string{system, first, second, outside} {
		must(api.Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	}
	installRBAC(t, api, "../config/rbac/common/access.yaml", "")
	installRBAC(t, api, "../config/claims/rbac.yaml", "")
	installRBAC(t, api, "../config/rbac/restricted/binding.yaml", "")
	installRBAC(t, api, "../config/rbac/restricted/binding.yaml", second)
	for name, ip := range map[string]string{"node-a": "10.42.0.10", "node-b": "10.42.0.11"} {
		n := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		must(api.Create(ctx, n))
		n.Status.Conditions = []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}
		n.Status.Addresses = []core.NodeAddress{{Type: core.NodeInternalIP, Address: ip}}
		must(api.Status().Update(ctx, n))
	}
	state := &sharedLB{objects: map[netip.Addr]replicaObject{}, creates: map[netip.Addr]int{}}
	var scrape func() string
	start := func(t *testing.T, namespaces config.NamespaceScope) ctrl.Manager {
		t.Helper()
		opts := managerOptions(namespaces, system, "0")
		opts.HealthProbeBindAddress = "0"
		opts.Controller.SkipNameValidation = new(true)
		opts.LeaseDuration = new(5 * time.Second)
		opts.RenewDeadline = new(3 * time.Second)
		opts.RetryPeriod = new(time.Second)
		mgr, err := ctrl.NewManager(controllerCredentials(kube), opts)
		if err != nil {
			t.Fatal(err)
		}
		r := &controller.Reconciler{
			Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), WatchNamespaces: namespaces,
			DeploymentUID: "watch-test", Endpoint: "https://incus.example.net", Project: "p", Network: "n",
			Allowed: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, Store: replicaLB{state: state, replica: 1},
			DriftInterval: time.Hour,
		}
		scrape = replicaMetrics(t, r)
		if err := r.SetupWithManager(mgr); err != nil {
			t.Fatal(err)
		}
		mctx, cancel := context.WithCancel(t.Context())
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
		return mgr
	}
	create := func(t *testing.T, ns, vip, node string) (*core.Service, *discovery.EndpointSlice) {
		t.Helper()
		s := &core.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns, Annotations: map[string]string{lbapi.VIP4Annotation: vip}},
			Spec: core.ServiceSpec{
				Type: core.ServiceTypeLoadBalancer, LoadBalancerClass: new(lbapi.LoadBalancerClass),
				ExternalTrafficPolicy: core.ServiceExternalTrafficPolicyLocal,
				Ports:                 []core.ServicePort{{Name: "web", Port: 80}},
			},
		}
		if err := api.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		ep := &discovery.EndpointSlice{
			ObjectMeta:  metav1.ObjectMeta{Name: "web-v4", Namespace: ns, Labels: map[string]string{discovery.LabelServiceName: s.Name, discovery.LabelManagedBy: "watch-test"}},
			AddressType: discovery.AddressTypeIPv4,
			Endpoints:   []discovery.Endpoint{{NodeName: new(node), Addresses: []string{"10.8.0.2"}}},
			Ports:       []discovery.EndpointPort{{Name: new("web"), Port: new(int32(8080))}},
		}
		if err := api.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
		return s, ep
	}
	waitBackend := func(t *testing.T, s *core.Service, ip string) {
		t.Helper()
		vip := s.Annotations[lbapi.VIP4Annotation]
		err := wait.PollUntilContextTimeout(t.Context(), 50*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
			var got core.Service
			if err := api.Get(ctx, client.ObjectKeyFromObject(s), &got); err != nil {
				return false, err
			}
			ingress := got.Status.LoadBalancer.Ingress
			state.Lock()
			defer state.Unlock()
			obj := state.objects[netip.MustParseAddr(vip)]
			bs := obj.rules.Backends
			return len(ingress) == 1 && ingress[0].IP == vip && obj.identity.UID == string(s.UID) && len(bs) == 1 && bs[0].TargetAddress == ip, nil
		})
		if err != nil {
			t.Fatalf("%s did not publish %s with backend %s: %v", client.ObjectKeyFromObject(s), vip, ip, err)
		}
	}
	t.Run("empty scope", func(t *testing.T) {
		start(t, config.NamespaceScope{first})
		if err := wait.PollUntilContextTimeout(t.Context(), 50*time.Millisecond, 15*time.Second, true, func(context.Context) (bool, error) {
			return hasGauges(scrape(), "0", "0"), nil
		}); err != nil {
			t.Fatalf("empty scope did not establish healthy baselines: %v", err)
		}
	})
	a, ep := create(t, first, "192.0.2.20", "node-a")
	b, _ := create(t, second, "192.0.2.21", "node-b")
	c, _ := create(t, outside, "192.0.2.22", "node-a")

	t.Run("restricted", func(t *testing.T) {
		mgr := start(t, config.NamespaceScope{first, second})
		waitBackend(t, a, "10.42.0.10")
		waitBackend(t, b, "10.42.0.11")
		ep.Endpoints[0].NodeName = new("node-b")
		if err := api.Update(ctx, ep); err != nil {
			t.Fatal(err)
		}
		waitBackend(t, a, "10.42.0.11")

		var node core.Node
		if err := api.Get(ctx, client.ObjectKey{Name: "node-b"}, &node); err != nil {
			t.Fatal(err)
		}
		node.Status.Addresses[0].Address = "10.42.0.12"
		if err := api.Status().Update(ctx, &node); err != nil {
			t.Fatal(err)
		}
		waitBackend(t, a, "10.42.0.12")
		waitBackend(t, b, "10.42.0.12")

		verifyServiceHandoff(t, api, state, first, second, netip.MustParseAddr("192.0.2.24"))

		var got core.Service
		if err := mgr.GetAPIReader().Get(ctx, client.ObjectKeyFromObject(c), &got); !apierrors.IsForbidden(err) {
			t.Fatalf("expected forbidden read outside configured namespaces, got %v", err)
		}
		if err := api.Get(ctx, client.ObjectKeyFromObject(c), &got); err != nil || got.ResourceVersion != c.ResourceVersion {
			t.Fatalf("outside Service changed or was unreadable: %v", err)
		}
	})
	t.Run("cluster wide", func(t *testing.T) {
		installRBAC(t, api, "../config/rbac/cluster-wide/binding.yaml", "")
		start(t, nil)
		waitBackend(t, c, "10.42.0.10")
		const late = "lb-late"
		if err := api.Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: late}}); err != nil {
			t.Fatal(err)
		}
		d, _ := create(t, late, "192.0.2.23", "node-a")
		waitBackend(t, d, "10.42.0.10")
	})
}
