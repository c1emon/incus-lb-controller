package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

func (m *testLBStore) Reservations(_ context.Context, deploymentUID, namespace string) ([]incus.Reservation, error) {
	var reservations []incus.Reservation
	for addr, obj := range m.lbs {
		if obj.deploymentUID == deploymentUID && obj.namespace == namespace && obj.uid != "" && obj.name != "" {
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
	if res.AllowUnmarked && obj.name == "" && obj.namespace == "" && obj.deploymentUID == "" {
		return nil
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
	k      client.Client
	store  *testLBStore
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
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps", UID: "first-uid", Annotations: map[string]string{VIPsAnnotation: vipA.String()}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, LoadBalancerClass: ptr.To(LoadBalancerClass), IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol}, ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyCluster, Ports: []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, NodePort: 31080}}}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"ingress": "yes"}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}, Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.20.0.8"}, {Type: corev1.NodeInternalIP, Address: "fd42::8"}}}}
	k := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(s, node).WithObjects(s, node).Build()
	store := &testLBStore{lbs: make(map[netip.Addr]storedLB), created: make(map[netip.Addr]int)}
	rec := events.NewFakeRecorder(256)
	r := &Reconciler{Client: k, Reader: k, Store: store, Recorder: rec, DeploymentUID: "deployment", Namespace: "apps", Project: "infra", Network: "private", Endpoint: "https://incus.example", Selector: map[string]string{"ingress": "yes"}, Allowed: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8::/64")}}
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
	f.edit(func(s *corev1.Service) { s.Annotations[VIPsAnnotation] = vip.String() })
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
func (f *reconcileFixture) restart() { r := *f.r; f.r = &r }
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

func TestLifecycleFirstBindAndPartialConflict(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIPsAnnotation] += ", " + vip6.String()
	})
	f.store.lbs[vip6] = storedLB{uid: "someone-else"}
	f.steps(1)
	if len(f.store.lbs) != 1 || !slices.Contains(f.get().Finalizers, Finalizer) || f.get().Annotations[bindingKey] == "" {
		t.Fatal("missing durable reservation before first external write")
	}
	if f.step() == nil {
		t.Fatal("expected IPv6 conflict")
	}
	f.status(false, vipA)
	f.assertEvent("VIPConflict")
	delete(f.store.lbs, vip6)
	f.steps(3)
	f.status(true, vipA, vip6)
	if f.store.created[vipA] != 1 {
		t.Fatal("IPv4 recreated after IPv6 was released")
	}
	f.store.subnetErr = context.DeadlineExceeded
	if f.step() == nil {
		t.Fatal("expected subnet read failure")
	}
	f.status(true, vipA, vip6)
	f.store.subnetErr = nil
	f.store.lbs[vipA] = storedLB{uid: "unrelated"}
	if f.step() == nil {
		t.Fatal("ownership loss was not reported")
	}
	f.status(false, vip6)
}

func TestLifecycleConsecutiveChangesAcrossRestart(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.status(true, vipA)
	f.request(vipB)
	f.steps(1)
	f.store.lbs[vipB] = storedLB{uid: "another"}
	if f.step() == nil {
		t.Fatal("expected candidate conflict")
	}
	f.status(false, vipA)
	delete(f.store.lbs, vipB)
	f.restart()
	f.steps(1)
	f.status(true, vipB)
	if _, ok := f.store.lbs[vipA]; !ok {
		t.Fatal("old address dropped before switch checkpoint")
	}
	f.request(vipC)
	f.store.deleteFailure = vipA
	f.restart()
	f.steps(1)
	if f.step() == nil {
		t.Fatal("expected retire timeout")
	}
	f.status(false, vipB)
	if _, ok := f.store.lbs[vipC]; ok {
		t.Fatal("next candidate created before retiring A")
	}
	f.restart()
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 31111 })
	if f.step() == nil {
		t.Fatal("expected repeated timeout")
	}
	if f.store.lbs[vipB].rules.Backends[0].TargetPort != "31111" {
		t.Fatal("published B stopped reconciling while retiring A")
	}
	f.store.deleteFailure = netip.Addr{}
	f.steps(5)
	f.status(true, vipC)
	if len(f.store.lbs) != 1 || f.store.created[vipB] != 1 {
		t.Fatalf("unexpected external state %+v", f.store.lbs)
	}
}

func TestLifecycleSourceRangeShutdownAndRecovery(t *testing.T) {
	f := newReconcileFixture(t)
	restrict := func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} }
	f.edit(restrict)
	f.steps(1)
	f.status(false)
	f.assertEvent("UnsupportedLoadBalancerSourceRanges")
	if len(f.store.lbs) != 0 || len(f.get().Finalizers) != 0 {
		t.Fatal("first restricted request created binding")
	}
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{} })
	f.steps(3)
	f.status(true, vipA)
	f.request(vipB)
	f.steps(1)
	// Make status publication race a Service change *after* both objects have
	// listeners. Optimistic concurrency must reject publication of B.
	f.store.afterEnsure = func(addr netip.Addr) {
		if addr == vipB {
			f.edit(func(s *corev1.Service) { restrict(s); s.Annotations[VIPsAnnotation] = "invalid" })
		}
	}
	if err := f.step(); !apierrors.IsConflict(err) {
		t.Fatalf("expected status conflict, got %v", err)
	}
	f.store.afterEnsure = nil
	if len(f.store.lbs[vipB].rules.Ports) != 1 {
		t.Fatal("test requires a live candidate")
	}
	f.restart()
	f.store.disableFailure = vipB
	if f.step() == nil {
		t.Fatal("expected closure retry")
	}
	if len(f.store.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("old listener survived restriction")
	}
	f.status(false, vipA)
	f.store.disableFailure = netip.Addr{}
	f.steps(1)
	for _, ip := range []netip.Addr{vipA, vipB} {
		if obj := f.store.lbs[ip]; obj.uid == "" || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
			t.Fatal("incomplete disable", ip)
		}
	}
	f.edit(func(s *corev1.Service) {
		s.Spec.LoadBalancerSourceRanges = nil
		s.Spec.Ports[0].NodePort = 31222
		s.Annotations[VIPsAnnotation] = vipB.String()
	})
	f.steps(4)
	f.status(true, vipB)
	if f.store.lbs[vipB].rules.Backends[0].TargetPort != "31222" {
		t.Fatal("recovery used stale nodePort")
	}
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 0 })
	f.steps(1)
	f.status(true, vipB)
	if len(f.store.lbs[vipB].rules.Ports) != 0 {
		t.Fatal("invalid ports left obsolete forwarding active")
	}
}

func TestLifecycleShrinkFamilyAndDelete(t *testing.T) {
	f := newReconcileFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIPsAnnotation] += "," + vip6.String()
	})
	f.steps(3)
	f.request(vipA)
	f.steps(1)
	f.status(false, vipA, vip6)
	f.edit(func(s *corev1.Service) { s.Spec.IPFamilies = s.Spec.IPFamilies[:1] })
	f.store.deleteFailure = vip6
	if f.step() == nil {
		t.Fatal("expected family cleanup timeout")
	}
	f.status(true, vipA, vip6)
	f.store.deleteFailure = netip.Addr{}
	f.steps(2)
	f.status(true, vipA)
	if _, ok := f.store.lbs[vip6]; ok {
		t.Fatal("removed family retained")
	}
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.store.deleteFailure = vipA
	if f.step() == nil || !slices.Contains(f.get().Finalizers, Finalizer) {
		t.Fatal("lost finalizer despite timeout")
	}
	f.store.lbs[vipA] = storedLB{uid: "new-uid"}
	f.store.deleteFailure = netip.Addr{}
	f.restart()
	f.steps(1)
	if err := f.k.Get(f.ctx, f.req.NamespacedName, new(corev1.Service)); !apierrors.IsNotFound(err) {
		t.Fatalf("cleanup did not finish: %v", err)
	}
	if f.store.lbs[vipA].uid != "new-uid" {
		t.Fatal("deleted foreign object")
	}
}

func TestLifecycleScopeRecovery(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(2)
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	original := f.r.Allowed
	f.r.Allowed = []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}
	if f.step() == nil || f.store.lbs[vipA].uid == "" || !slices.Contains(f.get().Finalizers, Finalizer) {
		t.Fatal("narrowed scope discarded cleanup information")
	}
	f.r.Allowed = original
	f.steps(1)
	if len(f.store.lbs) != 0 {
		t.Fatal("restored scope did not finish cleanup")
	}
	if err := f.k.Get(f.ctx, f.req.NamespacedName, new(corev1.Service)); !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

func TestLifecycleSupersededInitialReservation(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(1)
	f.request(vipB)
	f.store.lbs[vipB] = storedLB{uid: "someone-else"}
	f.steps(1)
	if f.step() == nil {
		t.Fatal("expected requested address conflict")
	}
	f.status(false)
	if f.store.created[vipA] != 0 {
		t.Fatal("obsolete first reservation opened a listener")
	}
	delete(f.store.lbs, vipB)
	f.steps(3)
	f.status(true, vipB)
}

func TestLifecycleLostPublishedOwnershipDuringRetirement(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.request(vipB)
	f.steps(2)
	f.status(true, vipB)
	f.request(vipC)
	f.store.lbs[vipB] = storedLB{uid: "foreign"}
	f.restart()
	f.steps(1)
	if f.step() == nil {
		t.Fatal("expected B ownership conflict")
	}
	f.status(false)
	if _, exists := f.store.lbs[vipA]; exists {
		t.Fatal("old A retained after B lost ownership")
	}
	f.steps(1)
	if f.step() == nil {
		t.Fatal("expected B conflict while C was prepared")
	}
	f.status(true, vipC)
	f.steps(3)
	if f.store.lbs[vipB].uid != "foreign" || f.store.created[vipC] != 1 {
		t.Fatal("foreign B touched or C failed to converge")
	}
}

func TestLifecycleConfirmedMissingPublishedAddress(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.status(true, vipA)
	delete(f.store.lbs, vipA)
	f.store.createRejected = vipA
	if f.step() == nil {
		t.Fatal("expected create rejection")
	}
	f.status(false)
	f.store.createRejected = netip.Addr{}
	f.steps(1)
	f.status(true, vipA)
}

func TestInvalidRequestClosesUnpublishedCandidate(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	f.request(vipB)
	f.steps(1)
	f.store.afterEnsure = func(address netip.Addr) {
		if address == vipB {
			f.edit(func(s *corev1.Service) {
				delete(s.Annotations, VIPsAnnotation)
				s.Spec.Ports[0].NodePort = 31111
			})
		}
	}
	if err := f.step(); !apierrors.IsConflict(err) {
		t.Fatalf("expected publication conflict, got %v", err)
	}
	f.store.afterEnsure = nil
	f.restart()
	f.store.disableFailure = vipB
	if f.step() == nil {
		t.Fatal("expected shutdown retry")
	}
	f.status(false, vipA)
	if f.store.lbs[vipA].rules.Backends[0].TargetPort != "31111" {
		t.Fatal("published listener was not updated")
	}
	f.store.disableFailure = netip.Addr{}
	f.store.subnetErr = context.DeadlineExceeded
	if f.step() == nil {
		t.Fatal("expected subnet failure")
	}
	obj := f.store.lbs[vipB]
	if obj.uid == "" || len(obj.rules.Backends)+len(obj.rules.Ports) != 0 {
		t.Fatal("candidate should remain owned with forwarding disabled")
	}
	f.store.subnetErr = nil
	f.request(vipB)
	f.steps(5)
	f.status(true, vipB)
	if f.store.lbs[vipB].rules.Backends[0].TargetPort != "31111" || f.store.created[vipB] != 1 {
		t.Fatal("candidate did not recover with the latest port")
	}
}
