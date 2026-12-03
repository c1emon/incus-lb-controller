package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/controller"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	coord "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Both replicas see the same external objects. The first replica's old-VIP
// delete fails so shutdown occurs after publication and before cleanup.
type sharedLB struct {
	sync.Mutex
	objects    map[netip.Addr]replicaObject
	creates    map[netip.Addr]int
	calls      [2]int
	blocked    bool
	onConflict func(netip.Addr)
	onRelease  func(netip.Addr)
}

type replicaObject struct {
	identity incus.ServiceOwner
	owner    string
	rules    incus.Rules
}

type replicaLB struct {
	ready   <-chan struct{}
	state   *sharedLB
	replica int
}

func (r replicaLB) Subnets(ctx context.Context) (map[bool]netip.Prefix, error) {
	if r.ready != nil {
		select {
		case <-r.ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return map[bool]netip.Prefix{true: netip.MustParsePrefix("10.42.0.0/24")}, nil
}

func (r replicaLB) Owns(_ context.Context, uid string, a netip.Addr) (bool, error) {
	r.state.Lock()
	defer r.state.Unlock()
	obj, ok := r.state.objects[a]
	return ok && obj.owner == uid, nil
}

func (r replicaLB) ObservedVIPs(ctx context.Context, uid string) ([]netip.Addr, error) {
	return r.OwnedVIPs(ctx, uid)
}

func (r replicaLB) OwnedVIPs(_ context.Context, uid string) ([]netip.Addr, error) {
	r.state.Lock()
	defer r.state.Unlock()
	var owned []netip.Addr
	for addr, obj := range r.state.objects {
		if obj.owner == uid {
			owned = append(owned, addr)
		}
	}
	return owned, nil
}

func (r replicaLB) Reservations(_ context.Context, deployment, namespace string) ([]incus.Reservation, error) {
	r.state.Lock()
	defer r.state.Unlock()
	var result []incus.Reservation
	for vip, obj := range r.state.objects {
		if obj.identity.DeploymentUID == deployment && obj.identity.Namespace == namespace {
			result = append(result, incus.Reservation{VIP: vip, Owner: obj.identity})
		}
	}
	return result, nil
}
func (r replicaLB) ObservedReservations(ctx context.Context, owner incus.ServiceOwner) ([]netip.Addr, error) {
	reservations, err := r.Reservations(ctx, owner.DeploymentUID, owner.Namespace)
	var result []netip.Addr
	for _, res := range reservations {
		if res.Owner == owner {
			result = append(result, res.VIP)
		}
	}
	return result, err
}
func (r replicaLB) OwnsReservation(_ context.Context, res incus.Reservation) (bool, error) {
	r.state.Lock()
	defer r.state.Unlock()
	obj, ok := r.state.objects[res.VIP]
	return ok && obj.identity == res.Owner, nil
}
func (r replicaLB) EnsureReservation(ctx context.Context, res incus.Reservation, rules incus.Rules) error {
	return r.Ensure(ctx, res.Owner, res.VIP, rules)
}
func (r replicaLB) UpdateReservation(ctx context.Context, res incus.Reservation, rules incus.Rules) error {
	ok, err := r.OwnsReservation(ctx, res)
	if err != nil {
		return err
	}
	if !ok {
		return incus.ErrConflict
	}
	return r.UpdateOwned(ctx, res.Owner.UID, res.VIP, rules)
}
func (r replicaLB) DisableReservation(ctx context.Context, res incus.Reservation) error {
	return r.UpdateReservation(ctx, res, incus.Rules{})
}
func (r replicaLB) DeleteReservation(ctx context.Context, res incus.Reservation) error {
	ok, err := r.OwnsReservation(ctx, res)
	if err != nil || !ok {
		return err
	}
	return r.Delete(ctx, res.Owner.UID, res.VIP)
}
func (r replicaLB) Ensure(_ context.Context, owner incus.ServiceOwner, a netip.Addr, v incus.Rules) error {
	uid := owner.UID
	s := r.state
	s.Lock()
	defer s.Unlock()
	s.calls[r.replica]++
	if obj, ok := s.objects[a]; ok && (obj.owner != uid || obj.identity != owner) {
		if s.onConflict != nil {
			s.onConflict(a)
		}
		return incus.ErrConflict
	} else if !ok {
		s.creates[a]++
	}
	s.objects[a] = replicaObject{owner: uid, rules: v, identity: owner}
	return nil
}

func (r replicaLB) UpdateOwned(_ context.Context, uid string, a netip.Addr, rules incus.Rules) error {
	r.state.Lock()
	defer r.state.Unlock()
	obj, exists := r.state.objects[a]
	if !exists {
		return incus.ErrNotFound
	}
	if obj.owner != uid {
		return incus.ErrConflict
	}
	obj.rules = rules
	r.state.objects[a] = obj
	return nil
}

func (r replicaLB) Disable(_ context.Context, uid string, a netip.Addr) error {
	s := r.state
	s.Lock()
	defer s.Unlock()
	s.calls[r.replica]++
	obj, ok := s.objects[a]
	if !ok {
		return incus.ErrNotFound
	}
	if obj.owner != uid {
		return incus.ErrConflict
	}
	obj.rules = incus.Rules{}
	s.objects[a] = obj
	return nil
}

func (r replicaLB) Delete(_ context.Context, uid string, a netip.Addr) error {
	s := r.state
	s.Lock()
	defer s.Unlock()
	s.calls[r.replica]++
	if obj, ok := s.objects[a]; !ok || obj.owner != uid {
		return nil
	}
	if r.replica == 0 {
		s.blocked = true
		return errors.New("injected cleanup failure")
	}
	delete(s.objects, a)
	if s.onRelease != nil {
		s.onRelease(a)
	}
	return nil
}

func TestReadinessRequiresSyncedCache(t *testing.T) {
	synced := false
	fake := &informertest.FakeInformers{Synced: &synced}
	r := &cacheReadiness{cache: fake}
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.check(req); err == nil {
		t.Fatal("reported ready before cache sync")
	}
	for _, gvk := range []schema.GroupVersionKind{core.SchemeGroupVersion.WithKind("Service"), core.SchemeGroupVersion.WithKind("Node"), discovery.SchemeGroupVersion.WithKind("EndpointSlice")} {
		if fake.InformersByGVK[gvk] == nil {
			t.Fatalf("missing informer for %s", gvk)
		}
	}
	synced = true
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.check(req); err != nil {
		t.Fatalf("cache synced but probe failed: %v", err)
	}
}

func TestManagersTransferPublishedVIP(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run local API server and etcd")
	}
	t.Run("owned old VIP", func(t *testing.T) { testManagerTransfer(t, false) })
	t.Run("reassigned old VIP", func(t *testing.T) { testManagerTransfer(t, true) })
}

func testManagerTransfer(t *testing.T, reassigned bool) {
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
	standbyReady := make(chan struct{})
	state := &sharedLB{objects: map[netip.Addr]replicaObject{}, creates: map[netip.Addr]int{}}
	start := func(id int, watchNamespace string) context.CancelFunc {
		opts := managerOptions(watchNamespace, "incus-lb-system")
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		must(err)
		opts.HealthProbeBindAddress = listener.Addr().String()
		must(listener.Close())
		opts.Controller.SkipNameValidation = new(true)
		opts.LeaseDuration = new(5 * time.Second)
		opts.RenewDeadline = new(3 * time.Second)
		opts.RetryPeriod = new(time.Second)
		mgr, err := ctrl.NewManager(replicaConfig, opts)
		must(err)
		deploymentNS := new(core.Namespace)
		must(mgr.GetAPIReader().Get(ctx, client.ObjectKey{Name: "incus-lb-system"}, deploymentNS))
		if err := mgr.GetAPIReader().Get(ctx, client.ObjectKey{Name: ns}, new(core.Namespace)); !apierrors.IsForbidden(err) {
			t.Fatalf("expected GET of business Namespace object to be forbidden: %v", err)
		}
		store := replicaLB{state: state, replica: id}
		if id == 1 && reassigned {
			store.ready = standbyReady
		}
		r := controller.Reconciler{
			Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Recorder: mgr.GetEventRecorder(controller.LeaseName),
			Endpoint: "https://incus.example.net", Project: "p", Network: "n", Namespace: watchNamespace, DeploymentUID: string(deploymentNS.UID),
			Allowed:  []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
			Selector: map[string]string{"entry": "yes"}, Store: store,
		}
		if id == 1 {
			r.DriftInterval = time.Second
		}
		must(r.SetupWithManager(mgr))
		must(setupCacheReadiness(mgr))
		mctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(mctx) }()
		stop := sync.OnceFunc(func() {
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
		t.Cleanup(stop)
		expectedStatus := http.StatusOK
		if watchNamespace != ns {
			// The standby can read Nodes, but the business namespace Role
			// does not grant it access here. Verify that denial on the API.
			err := mgr.GetAPIReader().List(ctx, &core.ServiceList{}, client.InNamespace(watchNamespace))
			if !apierrors.IsForbidden(err) {
				t.Fatalf("expected standby Service LIST to be forbidden: %v", err)
			}
			nodeInformer, err := mgr.GetCache().GetInformer(ctx, &core.Node{})
			must(err)
			eventually("standby Node informer did not sync", nodeInformer.HasSynced)
			expectedStatus = http.StatusInternalServerError
		}
		// Both the active and standby Pod must be ready during a rolling update.
		// Waiting for leadership here would deadlock the second Pod.
		probeClient := &http.Client{Timeout: 2 * time.Second}
		eventually("manager readiness probe did not succeed", func() bool {
			resp, err := probeClient.Get("http://" + opts.HealthProbeBindAddress + "/readyz")
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			if expectedStatus != http.StatusOK && resp.StatusCode == http.StatusOK {
				t.Fatal("standby ready despite forbidden Service LIST")
			}
			return resp.StatusCode == expectedStatus
		})
		return stop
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
		bs := state.objects[old].rules.Backends
		return len(bs) == 1 && bs[0].TargetAddress == ip
	}
	stopFirst := start(0, ns)
	eventually("existing service was not reconciled", func() bool { return published(old) && backend("10.42.0.10") })
	if !reassigned {
		verifyRejectedServiceExit(t, api)
		stopDeniedStandby := start(1, "default")
		stopDeniedStandby()
	}
	start(1, ns)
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
	var foreign replicaObject
	if reassigned {
		state.Lock()
		foreign = replicaObject{owner: "another-service", rules: state.objects[next].rules}
		state.objects[old] = foreign
		state.Unlock()
		close(standbyReady)
	}
	eventually("standby did not recover pending cleanup", func() bool {
		var current core.Service
		if api.Get(ctx, client.ObjectKeyFromObject(svc), &current) != nil {
			return false
		}
		binding := current.Annotations["incus-lb-controller.io/binding"]
		if !strings.Contains(binding, next.String()) || strings.Contains(binding, old.String()) {
			return false
		}
		state.Lock()
		defer state.Unlock()
		obj, hasOld := state.objects[old]
		retired := !hasOld
		if reassigned {
			retired = hasOld && reflect.DeepEqual(obj, foreign)
		}
		return retired && state.calls[1] > 0 && state.creates[next] == 1
	})
	must(api.Get(ctx, leaseKey, &lease))
	if *lease.Spec.HolderIdentity == firstHolder || !published(next) {
		t.Fatal("expected new Lease holder and unchanged published VIP")
	}
	if !reassigned {
		verifyTimedDriftRepair(t, api, svc, state, next, eventually)
		verifyServiceHandoff(t, api, state, svc.Namespace, next.Next())
	}
}

func verifyTimedDriftRepair(t *testing.T, api client.Client, svc *core.Service, state *sharedLB, vip netip.Addr, eventually func(string, func() bool)) {
	t.Helper()
	ctx := t.Context()
	var baseline core.Service
	if err := api.Get(ctx, client.ObjectKeyFromObject(svc), &baseline); err != nil {
		t.Fatal(err)
	}
	// Let events from the handoff drain before changing only the external store.
	time.Sleep(2 * time.Second)
	state.Lock()
	desired := state.objects[vip]
	state.objects[vip] = replicaObject{owner: desired.owner, identity: desired.identity}
	state.Unlock()
	if len(desired.rules.Backends) == 0 || len(desired.rules.Ports) == 0 {
		t.Fatal("expected working listener before injecting drift")
	}
	eventually("timer did not restore external rules", func() bool {
		state.Lock()
		defer state.Unlock()
		return reflect.DeepEqual(state.objects[vip], desired) && state.creates[vip] == 1
	})
	var after core.Service
	if err := api.Get(ctx, client.ObjectKeyFromObject(svc), &after); err != nil {
		t.Fatal(err)
	}
	if after.ResourceVersion != baseline.ResourceVersion {
		t.Fatal("Service changed during timer-only recovery")
	}
}
