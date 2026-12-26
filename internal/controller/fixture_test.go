package controller

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var (
	vipA = netip.MustParseAddr("192.0.2.40")
	vipB = netip.MustParseAddr("192.0.2.41")
	vipC = netip.MustParseAddr("192.0.2.42")
	vip6 = netip.MustParseAddr("2001:db8::40")
)

type storedLB struct {
	uid, deploymentUID, namespace, name string
	rules                               incus.Rules
}
type testLBStore struct {
	lbs                           map[netip.Addr]storedLB
	deleteFailure, disableFailure netip.Addr
	created                       map[netip.Addr]int
	subnetErr                     error
	createRejected                netip.Addr
	afterEnsure                   func(netip.Addr)
}

func (m *testLBStore) Subnets(context.Context) (map[bool]netip.Prefix, error) {
	return map[bool]netip.Prefix{true: netip.MustParsePrefix("10.20.0.0/16"), false: netip.MustParsePrefix("fd42::/64")}, m.subnetErr
}
func (obj storedLB) owner() incus.ServiceOwner {
	return incus.ServiceOwner{UID: obj.uid, DeploymentUID: obj.deploymentUID, Namespace: obj.namespace, Name: obj.name}
}

func (m *testLBStore) Reservations(_ context.Context, deploymentUID string) ([]incus.Reservation, error) {
	var reservations []incus.Reservation
	for addr, obj := range m.lbs {
		if obj.deploymentUID == deploymentUID && obj.namespace != "" && obj.uid != "" && obj.name != "" {
			reservations = append(reservations, incus.Reservation{Owner: obj.owner(), VIP: addr})
		}
	}
	return reservations, nil
}

func (m *testLBStore) ObservedReservations(_ context.Context, owner incus.ServiceOwner) ([]netip.Addr, error) {
	var addresses []netip.Addr
	for addr, obj := range m.lbs {
		if obj.owner() == owner {
			addresses = append(addresses, addr)
		}
	}
	return addresses, nil
}

func (m *testLBStore) checkReservation(res incus.Reservation) error {
	obj, ok := m.lbs[res.VIP]
	if !ok {
		return incus.ErrNotFound
	}
	if obj.uid != res.Owner.UID {
		return incus.ErrConflict
	}
	if obj.name == "" || obj.namespace == "" || obj.deploymentUID == "" {
		return errors.New("incomplete reservation identity")
	}
	if obj.owner() != res.Owner {
		return incus.ErrConflict
	}
	return nil
}

func (m *testLBStore) OwnsReservation(_ context.Context, res incus.Reservation) (bool, error) {
	err := m.checkReservation(res)
	if errors.Is(err, incus.ErrConflict) || errors.Is(err, incus.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (m *testLBStore) EnsureReservation(ctx context.Context, res incus.Reservation, rules incus.Rules) error {
	if err := m.checkReservation(res); err != nil && !errors.Is(err, incus.ErrNotFound) {
		return err
	}
	return m.Ensure(ctx, res.Owner, res.VIP, rules)
}

func (m *testLBStore) UpdateReservation(ctx context.Context, res incus.Reservation, rules incus.Rules) error {
	if err := m.checkReservation(res); err != nil {
		return err
	}
	return m.UpdateOwned(ctx, res.Owner.UID, res.VIP, rules)
}

func (m *testLBStore) DisableReservation(ctx context.Context, res incus.Reservation) error {
	if err := m.checkReservation(res); err != nil {
		return err
	}
	return m.Disable(ctx, res.Owner.UID, res.VIP)
}

func (m *testLBStore) DeleteReservation(ctx context.Context, res incus.Reservation) error {
	if err := m.checkReservation(res); err != nil {
		if errors.Is(err, incus.ErrConflict) || errors.Is(err, incus.ErrNotFound) {
			return nil
		}
		return err
	}
	return m.Delete(ctx, res.Owner.UID, res.VIP)
}
func (m *testLBStore) Ensure(ctx context.Context, owner incus.ServiceOwner, ip netip.Addr, rules incus.Rules) error {
	uid := owner.UID
	obj, found := m.lbs[ip]
	if !found && ip == m.createRejected {
		return incus.ErrNotFound
	}
	if found && obj.uid != uid {
		return incus.ErrConflict
	}
	if !found {
		m.created[ip]++
		obj = storedLB{uid: uid, name: owner.Name, namespace: owner.Namespace, deploymentUID: owner.DeploymentUID}
	}
	obj.rules = rules
	m.lbs[ip] = obj
	if m.afterEnsure != nil {
		m.afterEnsure(ip)
	}
	return nil
}
func (m *testLBStore) UpdateOwned(ctx context.Context, uid string, ip netip.Addr, rules incus.Rules) error {
	if _, ok := m.lbs[ip]; !ok {
		return incus.ErrNotFound
	}
	return m.Ensure(ctx, incus.ServiceOwner{UID: uid}, ip, rules)
}
func (m *testLBStore) Delete(ctx context.Context, uid string, ip netip.Addr) error {
	if ip == m.deleteFailure {
		return context.DeadlineExceeded
	}
	if m.lbs[ip].uid == uid {
		delete(m.lbs, ip)
	}
	return nil
}
func (m *testLBStore) Disable(ctx context.Context, uid string, ip netip.Addr) error {
	if ip == m.disableFailure {
		return context.DeadlineExceeded
	}
	obj, ok := m.lbs[ip]
	if !ok {
		return incus.ErrNotFound
	} else if obj.uid != uid {
		return incus.ErrConflict
	}
	obj.rules = incus.Rules{}
	m.lbs[ip] = obj
	return nil
}

type reconcileFixture struct {
	t      *testing.T
	ctx    context.Context
	k      client.WithWatch
	store  *testLBStore
	marks  map[netip.Addr][]incus.Mark
	r      *Reconciler
	req    ctrl.Request
	events *events.FakeRecorder
}

func newReconcileFixture(t *testing.T) *reconcileFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := discoveryv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps", UID: "first-uid", Annotations: map[string]string{VIP4Annotation: vipA.String()}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, LoadBalancerClass: ptr.To(LoadBalancerClass), IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol}, ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyCluster, Ports: []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, NodePort: 31080}}}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"ingress": "yes"}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}, Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.20.0.8"}, {Type: corev1.NodeInternalIP, Address: "fd42::8"}}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s, node).WithObjects(s, node).Build()
	store := &testLBStore{lbs: make(map[netip.Addr]storedLB), created: make(map[netip.Addr]int)}
	rec := events.NewFakeRecorder(256)
	r := &Reconciler{Client: k, Reader: k, Store: store, Recorder: rec, DeploymentUID: "deployment", WatchNamespaces: []string{"apps"}, Project: "infra", Network: "private", Endpoint: "https://incus.example", Selector: map[string]string{"ingress": "yes"}, Allowed: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8::/64")}}
	return &reconcileFixture{t: t, ctx: t.Context(), k: k, store: store, r: r, req: ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s)}, events: rec}
}
func (f *reconcileFixture) get() *corev1.Service {
	f.t.Helper()
	s := new(corev1.Service)
	if err := f.k.Get(f.ctx, f.req.NamespacedName, s); err != nil {
		f.t.Fatal(err)
	}
	return s
}
func (f *reconcileFixture) edit(fn func(*corev1.Service)) {
	f.t.Helper()
	s := f.get()
	fn(s)
	if err := f.k.Update(f.ctx, s); err != nil {
		f.t.Fatal(err)
	}
}
func (f *reconcileFixture) request(vip netip.Addr) {
	f.edit(func(s *corev1.Service) { s.Annotations[VIP4Annotation] = vip.String() })
}
func (f *reconcileFixture) view() *reconcileView {
	f.t.Helper()
	v, err := f.r.view(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *reconcileFixture) step() error {
	_, err := f.r.Reconcile(f.ctx, f.req)
	return err
}
func (f *reconcileFixture) steps(count int) {
	f.t.Helper()
	for range count {
		if err := f.step(); err != nil {
			f.t.Fatal(err)
		}
	}
}

// The fake API and LB objects belong to the servers. A new leader gets
// fresh clients and no failed writes, event history, metrics or callbacks.
func (f *reconcileFixture) restart() {
	old := f.r
	api := &struct{ client.WithWatch }{f.k}
	f.store = &testLBStore{lbs: f.store.lbs, created: f.store.created}
	var peer LBStore = f.store
	if f.marks != nil {
		peer = &claimStore{testLBStore: f.store, marks: f.marks}
	}
	f.events = events.NewFakeRecorder(256)
	f.r = &Reconciler{
		Client: api, Reader: api, Recorder: f.events, Store: peer,
		Endpoint: old.Endpoint, Project: old.Project, Network: old.Network,
		DeploymentUID: old.DeploymentUID, WatchNamespaces: slices.Clone(old.WatchNamespaces),
		Allowed: slices.Clone(old.Allowed), Selector: maps.Clone(old.Selector), DriftInterval: old.DriftInterval,
	}
	if old.metrics != nil {
		f.r.metrics = new(controllerMetrics)
	}
}
func (f *reconcileFixture) status(satisfied bool, ips ...netip.Addr) {
	f.t.Helper()
	s := f.get()
	var actual []netip.Addr
	for _, e := range s.Status.LoadBalancer.Ingress {
		actual = append(actual, ingressAddr(e))
		if e.IPMode == nil || *e.IPMode != corev1.LoadBalancerIPModeProxy {
			f.t.Fatalf("missing Proxy mode for %s", e.IP)
		}
	}
	if !slices.Equal(actual, ips) {
		f.t.Fatalf("published %v want %v", actual, ips)
	}
	condition := meta.FindStatusCondition(s.Status.Conditions, requestCondition)
	want := metav1.ConditionFalse
	if satisfied {
		want = metav1.ConditionTrue
	}
	if condition == nil || condition.Status != want {
		f.t.Fatalf("condition %+v want %v", condition, want)
	}
}
func (f *reconcileFixture) assertEvent(reason string) {
	f.t.Helper()
	for {
		select {
		case event := <-f.events.Events:
			if strings.Contains(event, reason) {
				return
			}
		default:
			f.t.Fatalf("missing event %s", reason)
		}
	}
}
