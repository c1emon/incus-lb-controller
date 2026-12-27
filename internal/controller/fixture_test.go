package controller

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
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

func foreignLB(uid string) storedLB {
	return storedLB{uid: uid, deploymentUID: "foreign-deployment", namespace: "other", name: "other"}
}

type testLBStore struct {
	marks                         map[netip.Addr][]incus.Mark
	blocked                       netip.Addr
	after                         func()
	lbs                           map[netip.Addr]storedLB
	deleteFailure, disableFailure netip.Addr
	created                       map[netip.Addr]int
	subnetErr                     error
	createRejected                netip.Addr
	inventoryReads                int
}

func (m *testLBStore) Subnets(context.Context) (map[bool]netip.Prefix, error) {
	return map[bool]netip.Prefix{true: netip.MustParsePrefix("10.20.0.0/16"), false: netip.MustParsePrefix("fd42::/64")}, m.subnetErr
}
func (obj storedLB) owner() incus.ServiceOwner {
	return incus.ServiceOwner{UID: obj.uid, DeploymentUID: obj.deploymentUID, Namespace: obj.namespace, Name: obj.name}
}

func (m *testLBStore) OwnedVIPs(_ context.Context, uid string) ([]netip.Addr, error) {
	var addresses []netip.Addr
	for addr, obj := range m.lbs {
		if obj.uid == uid {
			addresses = append(addresses, addr)
		}
	}
	return addresses, nil
}

func (m *testLBStore) Reservations(_ context.Context, deploymentUID string) ([]incus.Reservation, error) {
	var reservations []incus.Reservation
	for addr, obj := range m.lbs {
		if obj.deploymentUID == deploymentUID {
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

func (m *testLBStore) Unresolved(a netip.Addr) bool          { return a == m.blocked }
func (m *testLBStore) UnresolvedOperation(netip.Addr) string { return "" }
func (m *testLBStore) ReadVIP(_ context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	obj, ok := m.lbs[ip]
	if !ok {
		obj.deploymentUID = dep
	}
	snap := incus.Snapshot{Reservation: incus.Reservation{VIP: ip, Owner: obj.owner()}, Exists: ok, RulesKnown: ok, Rules: obj.rules, Claims: slices.Clone(m.marks[ip])}
	if obj.deploymentUID == "" || (obj.uid != "" || obj.namespace != "" || obj.name != "") && (obj.uid == "" || obj.namespace == "" || obj.name == "") {
		return incus.Snapshot{}, errors.New("incomplete reservation identity")
	}
	if obj.deploymentUID != dep {
		return snap, incus.ErrConflict
	}
	return snap, nil
}
func (m *testLBStore) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	ip := old.VIP
	cur, e := m.ReadVIP(ctx, old.Owner.DeploymentUID, ip)
	if e != nil {
		return e
	}
	if cur.Exists != old.Exists || cur.Owner != old.Owner || !incus.EqualRules(cur.Rules, old.Rules) || !slices.Equal(cur.Claims, old.Claims) {
		return &incus.CommitError{Outcome: incus.Unsent, Err: incus.ErrConflict}
	}
	if !n.Exists {
		if ip == m.deleteFailure {
			return &incus.CommitError{Outcome: incus.Unsent, Err: context.DeadlineExceeded}
		}
		delete(m.lbs, ip)
		delete(m.marks, ip)
	} else {
		if !old.Exists {
			if ip == m.createRejected {
				return &incus.CommitError{Outcome: incus.Rejected, Err: incus.ErrNotFound}
			}
			m.created[ip]++
		}
		if old.Exists && ip == m.disableFailure && len(n.Rules.Ports) == 0 {
			return &incus.CommitError{Outcome: incus.Unsent, Err: context.DeadlineExceeded}
		}
		o := n.Owner
		m.lbs[ip] = storedLB{o.UID, o.DeploymentUID, o.Namespace, o.Name, n.Rules}
		m.marks[ip] = slices.Clone(n.Claims)
	}
	if m.after != nil {
		fn := m.after
		m.after = nil
		fn()
	}
	return nil
}

// Inject a concurrent edit after verification and before the status CAS.
type publicationRace struct {
	client.Client
	ip   netip.Addr
	edit func()
}

func (p *publicationRace) Status() client.SubResourceWriter {
	return &publicationWriter{p.Client.Status(), p}
}

type publicationWriter struct {
	client.SubResourceWriter
	race *publicationRace
}

func (w *publicationWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	p := w.race
	if s, ok := obj.(*corev1.Service); ok && p.edit != nil && hasIngress(s, p.ip) {
		fn := p.edit
		p.edit = nil
		fn()
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}
func (f *reconcileFixture) beforePublication(ip netip.Addr, fn func()) {
	f.r.Client = &publicationRace{f.r.Client, ip, fn}
}

type reconcileFixture struct {
	t      *testing.T
	ctx    context.Context
	k      client.WithWatch
	store  *testLBStore
	r      *Reconciler
	req    ctrl.Request
	events *events.FakeRecorder
}

func newReconcileFixture(t *testing.T) *reconcileFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := lbapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := discoveryv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps", UID: "first-uid", Annotations: map[string]string{lbapi.VIP4Annotation: vipA.String()}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, LoadBalancerClass: ptr.To(lbapi.LoadBalancerClass), IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol}, ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyCluster, Ports: []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, NodePort: 31080}}}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"ingress": "yes"}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}, Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.20.0.8"}, {Type: corev1.NodeInternalIP, Address: "fd42::8"}}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s, node, &claim{}).WithObjects(s, node).Build()
	store := &testLBStore{marks: make(map[netip.Addr][]incus.Mark), lbs: make(map[netip.Addr]storedLB), created: make(map[netip.Addr]int)}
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
	f.edit(func(s *corev1.Service) { s.Annotations[lbapi.VIP4Annotation] = vip.String() })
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
	f.store.inventoryReads = 0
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
	f.store = &testLBStore{lbs: f.store.lbs, created: f.store.created, marks: f.store.marks}
	f.events = events.NewFakeRecorder(256)
	f.r = &Reconciler{
		Client: api, Reader: api, Recorder: f.events, Store: f.store,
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
	condition := meta.FindStatusCondition(s.Status.Conditions, lbapi.ConditionIPRequestSatisfied)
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
