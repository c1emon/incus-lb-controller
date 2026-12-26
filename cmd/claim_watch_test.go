package main

import (
	"context"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/controller"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/lxc/incus/v7/shared/api"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Reuse the manager test's in-memory Incus peer. Only Kubernetes traffic
// (including the independent dynamic informer) uses the real API server.
type watchLB struct {
	replicaLB
	writes chan incus.Snapshot
	marks  map[netip.Addr][]incus.Mark
	onBind func(context.Context, incus.Snapshot)
}

func (w watchLB) ReadVIP(_ context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	w.state.Lock()
	defer w.state.Unlock()
	obj, ok := w.state.objects[ip]
	if !ok {
		obj.identity.DeploymentUID = dep
	}
	return incus.Snapshot{Reservation: incus.Reservation{VIP: ip, Owner: obj.identity}, Exists: ok, RulesKnown: true, Rules: obj.rules, Claims: slices.Clone(w.marks[ip])}, nil
}

var _ controller.SnapshotStore = watchLB{}

func (w watchLB) Unresolved(netip.Addr) bool            { return false }
func (w watchLB) UnresolvedOperation(netip.Addr) string { return "" }
func (w watchLB) Commit(ctx context.Context, old, next incus.Snapshot, _ string) error {
	if w.onBind != nil && old.Owner.UID == "" && next.Owner.UID != "" {
		w.onBind(ctx, next)
	}
	w.state.Lock()
	if w.marks != nil {
		w.marks[next.VIP] = slices.Clone(next.Claims)
	}
	if next.Exists {
		w.state.objects[next.VIP] = replicaObject{identity: next.Owner, owner: next.Owner.UID, rules: next.Rules}
	} else {
		delete(w.state.objects, next.VIP)
	}
	w.state.Unlock()
	select {
	case w.writes <- next:
	default:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// Observe index hits, not periodic requeues or a coincidental retry on a
// failed reconcile. A Claim update must look up Services for both addresses.
type watchIndex struct {
	client.Client
	hits chan string
}

func (w watchIndex) List(ctx context.Context, out client.ObjectList, opts ...client.ListOption) error {
	if err := w.Client.List(ctx, out, opts...); err != nil {
		return err
	}
	o := new(client.ListOptions).ApplyOptions(opts)
	if services, ok := out.(*core.ServiceList); ok && o.FieldSelector != nil {
		if key, matched := o.FieldSelector.RequiresExactMatch(v.Group + "/interest"); matched {
			if len(services.Items) == 0 {
				select {
				case w.hits <- key + "=":
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			for _, s := range services.Items {
				select {
				case w.hits <- key + "=" + s.Name:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
	}
	return nil
}
func TestIndependentClaimWatch(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires envtest")
	}
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	env := &envtest.Environment{UseExistingCluster: new(false), CRDDirectoryPaths: []string{"../config/claims/crd"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	must(err)
	defer func() { must(env.Stop()) }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	admin, err := client.New(cfg, client.Options{})
	must(err)
	const ns = "lb-test"
	for _, n := range []string{ns, "incus-lb-system"} {
		must(admin.Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n}}))
	}
	installRBAC(t, admin, "../config/rbac/common/access.yaml", "")
	installRBAC(t, admin, "../config/rbac/restricted/binding.yaml", "")
	opts := managerOptions([]string{ns}, "incus-lb-system", "0")
	opts.Controller.SkipNameValidation = new(true)
	opts.HealthProbeBindAddress = "0"
	mgr, err := ctrl.NewManager(controllerCredentials(cfg), opts)
	must(err)
	if e := mgr.GetAPIReader().List(ctx, &v.VIPReservationClaimList{}); !apierrors.IsForbidden(e) {
		t.Fatalf("expected Claim List forbidden, got %v", e)
	}
	vip := netip.MustParseAddr("192.0.2.40")
	create := func(name, key, value string) *core.Service {
		s := &core.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: map[string]string{key: value}},
			Spec: core.ServiceSpec{
				Type: core.ServiceTypeLoadBalancer, LoadBalancerClass: new(controller.LoadBalancerClass),
				LoadBalancerSourceRanges: []string{"192.0.2.0/24"},
				Ports:                    []core.ServicePort{{Protocol: core.ProtocolTCP, Port: 80}},
			},
		}
		must(admin.Create(ctx, s))
		return s
	}
	s := create("old", controller.VIP4Annotation, vip.String())
	create("new", controller.VIP4Annotation, vip.Next().String())
	create("ref", controller.VIP4Annotation+"-claim", "move")
	owner := incus.ServiceOwner{Namespace: ns, Name: s.Name, DeploymentUID: "deployment", UID: string(s.UID)}
	rules := incus.Rules{
		Ports:    []api.NetworkLoadBalancerPort{{ListenPort: "80", Protocol: "tcp", TargetBackend: []string{"old"}}},
		Backends: []api.NetworkLoadBalancerBackend{{Name: "old", TargetAddress: "10.42.0.10", TargetPort: "30001"}},
	}
	state := &sharedLB{
		objects: map[netip.Addr]replicaObject{vip: {identity: owner, owner: owner.UID, rules: rules}},
		creates: map[netip.Addr]int{},
	}
	store := watchLB{replicaLB{state: state}, make(chan incus.Snapshot, 32), nil, nil}
	index := watchIndex{mgr.GetClient(), make(chan string, 256)}
	r := controller.Reconciler{
		Client: index, Reader: mgr.GetAPIReader(), Store: store,
		Endpoint: "https://incus.example.net", Network: "n", Project: "p",
		DeploymentUID: owner.DeploymentUID, WatchNamespaces: []string{ns},
		Allowed: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
	}
	must(r.SetupWithManager(mgr))
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() { cancel(); must(<-done) }()
	select {
	case n := <-store.writes:
		if !n.Exists || n.Owner != owner || !incus.EqualRules(n.Rules, incus.Rules{}) {
			t.Fatal("unsafe change during Claim outage")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Service shutdown blocked by forbidden Claim list")
	}
	installRBAC(t, admin, "../config/claims/rbac.yaml", "")
	// No Service can generate either of the following ref keys. Use them
	// as barriers to distinguish informer events from Service self-updates.
	c := &v.VIPReservationClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "move"},
		Spec: v.VIPReservationClaimSpec{
			VIP:        vip.String(),
			ServiceRef: &v.ServiceReference{Namespace: "outside", Name: "before"},
		},
	}
	must(admin.Create(ctx, c))
	await := func(keys ...string) {
		t.Helper()
		timer := time.NewTimer(20 * time.Second)
		defer timer.Stop()
		for len(keys) > 0 {
			select {
			case got := <-index.hits:
				if i := slices.Index(keys, got); i >= 0 {
					keys = slices.Delete(keys, i, i+1)
				}
			case <-timer.C:
				t.Fatalf("missing Claim notifications %v", keys)
			}
		}
	}
	await("service/outside/before=")
	await(vip.String() + "=old")
	must(admin.Get(ctx, client.ObjectKeyFromObject(c), c))
	must(admin.Patch(ctx, c, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"vip":"192.0.2.41","serviceRef":{"name":"after"}}}`))))
	await("service/outside/before=")
	await(vip.String()+"=old", "claim/move=ref", "service/outside/after=", vip.Next().String()+"=new")
}

func (w watchLB) Reservations(ctx context.Context, dep string) ([]incus.Reservation, error) {
	w.state.Lock()
	defer w.state.Unlock()
	var list []incus.Reservation
	for ip, o := range w.state.objects {
		if o.identity.DeploymentUID == dep {
			list = append(list, incus.Reservation{Owner: o.identity, VIP: ip})
		}
	}
	return list, nil
}
