package main

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/controller"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	admission "k8s.io/api/admissionregistration/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

func TestLocalProtectionFlow(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires envtest")
	}
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	env := envtest.Environment{UseExistingCluster: new(false), CRDDirectoryPaths: []string{"../config/claims/crd"}, ErrorIfCRDPathMissing: true}
	cfg, e := env.Start()
	must(e)
	defer func() { must(env.Stop()) }()
	admin, e := client.New(cfg, client.Options{})
	must(e)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const ns = "lb-test"
	const system = "incus-lb-system"
	var dep string
	for _, name := range []string{ns, system} {
		x := &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: name}}
		must(admin.Create(ctx, x))
		dep = string(x.UID)
	}
	for _, path := range []string{"rbac/common/access", "rbac/restricted/binding", "claims/rbac", "claims/admission"} {
		installRBAC(t, admin, "../config/"+path+".yaml", "")
	}
	patch, e := os.ReadFile("../config/examples/consumer-patch.yaml")
	must(e)
	raw, e := yaml.YAMLToJSON(patch)
	must(e)
	must(admin.Patch(ctx, &admission.ValidatingAdmissionPolicy{ObjectMeta: meta.ObjectMeta{Name: "claims.incus-lb.clemon.icu"}}, client.RawPatch(types.JSONPatchType, raw)))
	installRBAC(t, admin, "../config/examples/consumer-rbac.yaml", "")
	const requester = "system:serviceaccount:external-nat-system:external-nat-controller"
	nc := rest.CopyConfig(cfg)
	nc.Impersonate.UserName = requester
	nat, e := client.New(nc, client.Options{})
	must(e)
	node := &core.Node{ObjectMeta: meta.ObjectMeta{Name: "node"}}
	must(admin.Create(ctx, node))
	node.Status.Addresses = []core.NodeAddress{{Type: core.NodeInternalIP, Address: "10.42.0.10"}}
	node.Status.Conditions = []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}
	must(admin.Status().Update(ctx, node))
	state := &sharedLB{objects: map[netip.Addr]replicaObject{}, creates: map[netip.Addr]int{}}
	store := watchLB{replicaLB: replicaLB{state: state, replica: 1}, marks: map[netip.Addr][]incus.Mark{}}
	vip := netip.MustParseAddr("192.0.2.40")
	checkHandoff := func(ctx context.Context) {
		for i := range 2 {
			var c lbapi.VIPReservationClaim
			err := admin.Get(ctx, client.ObjectKey{Name: fmt.Sprintf("ext-nat-flow-%d", i)}, &c)
			if err != nil || c.Spec.Intent != lbapi.IntentRelease || c.Status.Result != "Released" || c.Status.RequestID != c.Spec.RequestID || c.Generation != c.Status.ObservedGeneration {
				t.Errorf("handoff before receipt %d", i)
			}
		}
	}
	start := func(id int) (func(), <-chan struct{}) {
		peer := watchLB{replicaLB: replicaLB{state: state, replica: id}, marks: store.marks}
		var initial string
		peer.onBind = func(ctx context.Context, next incus.Snapshot) {
			if id == 1 {
				if initial == "" {
					initial = next.Owner.UID
				}
				if initial == next.Owner.UID {
					return
				}
			}
			checkHandoff(ctx)
		}
		opts := managerOptions([]string{ns}, system, "0")
		opts.LeaseDuration = new(5 * time.Second)
		opts.RenewDeadline = new(3 * time.Second)
		opts.RetryPeriod = new(time.Second)
		opts.HealthProbeBindAddress = "0"
		opts.Controller.SkipNameValidation = new(true)
		mgr, e := ctrl.NewManager(controllerCredentials(cfg), opts)
		must(e)
		r := controller.Reconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), DeploymentUID: dep, Endpoint: "https://incus.example", Project: "p", Network: "n", Allowed: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, WatchNamespaces: []string{ns}, Store: peer, DriftInterval: time.Hour}
		must(r.SetupWithManager(mgr))
		mctx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(mctx) }()
		return sync.OnceFunc(func() { stop(); must(<-done) }), mgr.Elected()
	}
	stopFirst, _ := start(1)
	defer stopFirst()
	snapshot := func() incus.Snapshot { x, e := store.ReadVIP(ctx, dep, vip); must(e); return x }
	await := func(what string, ok func() bool) {
		t.Helper()
		limit := time.Now().Add(25 * time.Second)
		for !ok() {
			if time.Now().After(limit) {
				t.Fatalf("timeout waiting for %s (owner %s, marks %d)", what, snapshot().Owner.Name, len(snapshot().Claims))
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Log(what)
	}
	ref := &lbapi.ServiceReference{Namespace: ns, Name: "web"}
	reservation := &lbapi.VIPReservationClaim{ObjectMeta: meta.ObjectMeta{Name: "web"}, Spec: lbapi.VIPReservationClaimSpec{VIP: vip.String(), ServiceRef: ref}}
	must(admin.Create(ctx, reservation))
	receipt := func(c *lbapi.VIPReservationClaim, want string) bool {
		must(admin.Get(ctx, client.ObjectKeyFromObject(c), c))
		return c.Status.Result == want && c.Status.RequestID == c.Spec.RequestID && c.Status.ObservedGeneration == c.Generation
	}
	await("admin Reserved without Service", func() bool { return receipt(reservation, "Reserved") && len(snapshot().Claims) == 1 })
	if reservation.Status.CurrentVIPGeneration != reservation.Generation {
		t.Fatal("API did not retain the effective reservation generation")
	}
	create := func() *core.Service {
		s := &core.Service{ObjectMeta: meta.ObjectMeta{Name: "web", Namespace: ns, Annotations: map[string]string{lbapi.VIP4ClaimAnnotation: "web"}}, Spec: core.ServiceSpec{Type: core.ServiceTypeLoadBalancer, LoadBalancerClass: new(lbapi.LoadBalancerClass), Ports: []core.ServicePort{{Name: "tcp", Protocol: lbapi.ProtocolTCP, Port: 443}, {Name: "udp", Protocol: lbapi.ProtocolUDP, Port: 443}}}}
		must(admin.Create(ctx, s))
		return s
	}
	live := func(s *core.Service) bool {
		must(admin.Get(ctx, client.ObjectKeyFromObject(s), s))
		x := snapshot()
		return x.Owner.UID == string(s.UID) && len(x.Rules.Ports) == 2 && len(s.Status.LoadBalancer.Ingress) == 1
	}
	a := create()
	await("A allocated", func() bool { return live(a) })
	var protections []*lbapi.VIPReservationClaim
	for i, p := range []string{lbapi.ProtocolTCP, lbapi.ProtocolUDP} {
		c := &lbapi.VIPReservationClaim{ObjectMeta: meta.ObjectMeta{Annotations: map[string]string{lbapi.UnstartedAnnotation: "v1"}, Name: fmt.Sprintf("ext-nat-flow-%d", i), Finalizers: []string{"external-nat.clemon.icu/protection"}}, Spec: lbapi.VIPReservationClaimSpec{VIP: vip.String(), Protocol: p, ServicePort: 443, Requester: requester, LoadBalancerClass: lbapi.LoadBalancerClass, ServiceRef: &lbapi.ServiceReference{Namespace: ns, Name: "web", UID: a.UID}, RequireAllocated: true, ReleasePolicy: lbapi.ReleasePolicyExplicit, Intent: lbapi.IntentReserve, RequestID: "one"}}
		must(nat.Create(ctx, c))
		await(p+" Reserved", func() bool { return receipt(c, "Reserved") })
		protections = append(protections, c)
	}
	must(admin.Delete(ctx, a))
	await("A deleted, no forwarding", func() bool {
		x := snapshot()
		return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKeyFromObject(a), &core.Service{})) && x.Exists && x.Owner.UID == "" && len(x.Claims) == 3 && incus.EqualRules(x.Rules, incus.Rules{})
	})
	b := create()
	if b.UID == a.UID {
		t.Fatal("expected different Service UID")
	}
	await("B waiting", func() bool {
		must(admin.Get(ctx, client.ObjectKeyFromObject(b), b))
		return len(b.Status.Conditions) > 0 && len(b.Status.LoadBalancer.Ingress) == 0 && snapshot().Owner.UID == ""
	})
	for i, c := range protections {
		c.Spec.Intent = lbapi.IntentRelease
		c.Spec.RequestID = "two"
		must(nat.Update(ctx, c))
		await(c.Spec.Protocol+" Released", func() bool { return receipt(c, "Released") })
		if i == 0 {
			// A fresh manager must rediscover the outstanding UDP hold,
			// including the blocked replacement with the same Service name.
			stopSecond, elected := start(2)
			defer stopSecond()
			stopFirst()
			must(admin.Get(ctx, client.ObjectKeyFromObject(b), b))
			b.Status.Conditions = nil
			must(admin.Status().Update(ctx, b))
			select {
			case <-elected:
			case <-time.After(20 * time.Second):
				t.Fatal("standby did not acquire Lease")
			}
			await("new leader reconciled B while UDP is protected", func() bool {
				must(admin.Get(ctx, client.ObjectKeyFromObject(b), b))
				return len(b.Status.Conditions) > 0 && len(b.Status.LoadBalancer.Ingress) == 0
			})
			if x := snapshot(); len(x.Claims) != 2 || x.Index(string(reservation.UID)) < 0 || x.Index(string(protections[1].UID)) < 0 || x.Owner.UID != "" || !incus.EqualRules(x.Rules, incus.Rules{}) {
				t.Fatal("premature takeover")
			}
		}
	}
	await("B allocated before consumer deletion", func() bool { return live(b) && len(snapshot().Claims) == 1 })
}
