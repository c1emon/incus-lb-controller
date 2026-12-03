package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (m *testLBStore) Owns(_ context.Context, uid string, addr netip.Addr) (bool, error) {
	obj, found := m.lbs[addr]
	return found && obj.uid == uid, nil
}

func (m *testLBStore) ObservedVIPs(ctx context.Context, uid string) ([]netip.Addr, error) {
	return m.OwnedVIPs(ctx, uid)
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

type ownershipReadFailure struct {
	*testLBStore
	address netip.Addr
}

func (s ownershipReadFailure) Owns(ctx context.Context, uid string, addr netip.Addr) (bool, error) {
	if addr == s.address {
		return false, context.DeadlineExceeded
	}
	return s.testLBStore.Owns(ctx, uid, addr)
}

func (s ownershipReadFailure) OwnsReservation(ctx context.Context, res incus.Reservation) (bool, error) {
	if res.VIP == s.address {
		return false, context.DeadlineExceeded
	}
	return s.testLBStore.OwnsReservation(ctx, res)
}

func staleSingleStackBinding(t *testing.T) *reconcileFixture {
	t.Helper()
	f := newReconcileFixture(t)
	f.steps(4)
	old := f.get().Annotations[bindingKey]
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIPsAnnotation] += "," + vip6.String()
	})
	f.steps(4)
	f.status(true, vipA, vip6)
	f.edit(func(s *corev1.Service) { s.Annotations[bindingKey] = old })
	f.restart()
	return f
}

func TestRecoveredAddressShutdownAndDelete(t *testing.T) {
	f := staleSingleStackBinding(t)
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
	f.steps(2)
	f.status(true, vipA, vip6)
	for _, addr := range []netip.Addr{vipA, vip6} {
		obj := f.store.lbs[addr]
		if obj.uid == "" || len(obj.rules.Ports) != 0 || len(obj.rules.Backends) != 0 {
			t.Fatalf("missing ownership or active rules on restricted %s", addr)
		}
	}
	f.restart()
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.steps(1)
	if len(f.store.lbs) != 0 {
		t.Fatal("orphan after deleting recovered Service")
	}
}

func TestDeleteWaitsForMissingBindingOwnership(t *testing.T) {
	f := staleSingleStackBinding(t)
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.r.Store = ownershipReadFailure{f.store, vip6}
	if f.step() == nil || !slices.Contains(f.get().Finalizers, Finalizer) {
		t.Fatal("unverified status entry should block finalization")
	}
	f.r.Store = f.store
	// Exit re-reads the full inventory without first choosing a current VIP.
	f.restart()
	f.steps(1)
	if len(f.store.lbs) != 0 {
		t.Fatal("delete left recovered LB behind")
	}
	if err := f.k.Get(f.ctx, f.req.NamespacedName, new(corev1.Service)); !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected Service after delete: %v", err)
	}
}

func TestForeignIngressDuringBindingRecovery(t *testing.T) {
	f := staleSingleStackBinding(t)
	foreign := netip.MustParseAddr("192.0.2.99")
	other := f.store.lbs[vipA]
	other.uid = "foreign"
	f.store.lbs[foreign] = other
	s := f.get()
	s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: foreign.String()})
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
	f.steps(3)
	if !hasIngress(f.get(), foreign) || len(f.store.lbs[foreign].rules.Ports) == 0 {
		t.Fatal("foreign status or listener modified by recovery")
	}
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.steps(1)
	if len(f.store.lbs) != 1 || f.store.lbs[foreign].uid != "foreign" {
		t.Fatal("cleanup did not preserve foreign LB")
	}
}

func TestRetiringAddressShutdownDuringDeleteFailure(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.request(vipB)
	f.steps(3)
	f.status(true, vipB)
	f.store.deleteFailure = vipA
	f.store.subnetErr = context.DeadlineExceeded
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 31222 })
	if f.step() == nil {
		t.Fatal("expected failed retirement")
	}
	if old := f.store.lbs[vipA]; old.uid == "" || len(old.rules.Ports)+len(old.rules.Backends) != 0 {
		t.Fatal("retiring VIP kept stale forwarding while discovery failed")
	}
	f.store.subnetErr = nil
	if f.step() == nil || f.store.lbs[vipB].rules.Backends[0].TargetPort != "31222" {
		t.Fatal("published listener did not track port change")
	}
	f.store.deleteFailure = netip.Addr{}
	f.restart()
	f.steps(3)
	if len(f.store.lbs) != 1 || f.store.lbs[vipB].uid == "" {
		t.Fatal("retirement did not finish")
	}
}

func TestSupersededCandidateShutdownDuringDeleteFailure(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.request(vipB)
	f.steps(1)
	f.store.afterEnsure = func(addr netip.Addr) {
		if addr == vipB {
			f.request(vipC)
		}
	}
	if !apierrors.IsConflict(f.step()) {
		t.Fatal("expected B publication conflict")
	}
	f.store.afterEnsure = nil
	f.store.deleteFailure = vipB
	if f.step() == nil {
		t.Fatal("expected obsolete candidate delete failure")
	}
	if old := f.store.lbs[vipB]; old.uid == "" || len(old.rules.Ports)+len(old.rules.Backends) != 0 {
		t.Fatal("superseded candidate retained old listener")
	}
	f.status(false, vipA)
	if _, ok := f.store.lbs[vipC]; ok {
		t.Fatal("next candidate created before cleanup")
	}
	f.store.deleteFailure = netip.Addr{}
	f.steps(6)
	f.status(true, vipC)
}

func TestAmbiguousOwnedIngressStopsBothListeners(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.store.lbs[vipB] = f.store.lbs[vipA]
	foreign := f.store.lbs[vipA]
	foreign.uid = "foreign"
	f.store.lbs[vipC] = foreign
	s := f.get()
	s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: vipB.String()}, corev1.LoadBalancerIngress{IP: vipC.String()})
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	before := f.get().Annotations[bindingKey]
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
	if err := f.step(); err == nil {
		t.Fatal("expected ambiguous state to be reported")
	}
	for _, addr := range []netip.Addr{vipA, vipB} {
		if old := f.store.lbs[addr]; old.uid == "" || len(old.rules.Ports)+len(old.rules.Backends) != 0 {
			t.Fatalf("owned %s not disabled", addr)
		}
	}
	if len(f.store.lbs[vipC].rules.Ports) == 0 {
		t.Fatal("foreign ingress touched")
	}
	after := f.get()
	if after.Annotations[bindingKey] != before || !slices.Contains(after.Finalizers, Finalizer) || len(after.Status.LoadBalancer.Ingress) != 3 {
		t.Fatal("ambiguous recovery evidence lost")
	}
}

func TestRecoveredCurrentKeepsPreviousOwnedAddressUntilRetired(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	old := f.get().Annotations[bindingKey]
	f.request(vipB)
	f.steps(2)
	f.status(true, vipB)
	f.edit(func(s *corev1.Service) { s.Annotations[bindingKey] = old })
	f.restart()
	f.steps(1)
	b, err := f.r.loadBinding(f.get())
	if err != nil {
		t.Fatal(err)
	}
	fb := b.Families[corev1.IPv4Protocol]
	if fb.Current != vipB || fb.Retiring != vipA || f.store.lbs[vipA].uid == "" {
		t.Fatal("previously owned VIP lost before durable retirement")
	}
	f.steps(2)
	f.status(true, vipB)
	if len(f.store.lbs) != 1 || f.store.created[vipB] != 1 {
		t.Fatal("unexpected churn after recovery")
	}
}

type recoveryWriteConflict struct {
	client.Client
}

func (c recoveryWriteConflict) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	return apierrors.NewConflict(corev1.Resource("services"), obj.GetName(), nil)
}

func TestRecoveryCheckpointConflictStopsListeners(t *testing.T) {
	for _, state := range []string{"restricted", "deleting"} {
		t.Run(state, func(t *testing.T) {
			f := staleSingleStackBinding(t)
			before := f.get().Annotations[bindingKey]
			if state == "restricted" {
				f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
			} else if err := f.k.Delete(f.ctx, f.get()); err != nil {
				t.Fatal(err)
			}
			f.r.Client = recoveryWriteConflict{f.k}
			for range 2 {
				if err := f.step(); !apierrors.IsConflict(err) {
					t.Fatalf("expected checkpoint conflict, got %v", err)
				}
				for _, addr := range []netip.Addr{vipA, vip6} {
					if obj := f.store.lbs[addr]; (state == "restricted" && obj.uid == "") || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 {
						t.Fatalf("unexpected VIP after %s checkpoint conflict: %s", state, addr)
					}
				}
			}
			after := f.get()
			if after.Annotations[bindingKey] != before || !slices.Contains(after.Finalizers, Finalizer) || hasIngress(after, vip6) != (state == "restricted") {
				t.Fatal("checkpoint conflict lost recovery evidence")
			}
			f.r.Client = f.k
			f.steps(2)
			if state == "deleting" && len(f.store.lbs) != 0 {
				t.Fatal("cleanup did not complete after conflict cleared")
			}
		})
	}
}

func TestHealthyFamilyTracksBackendsDuringOwnershipRecovery(t *testing.T) {
	f := staleSingleStackBinding(t)
	f.r.Store = ownershipReadFailure{f.store, vip6}
	before := f.get()
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 31222 })
	for range 2 {
		if err := f.step(); err == nil {
			t.Fatal("missing IPv6 ownership failure")
		}
		after := f.get()
		if after.Annotations[bindingKey] != before.Annotations[bindingKey] ||
			!apiequality.Semantic.DeepEqual(before.Status.LoadBalancer, after.Status.LoadBalancer) ||
			!apiequality.Semantic.DeepEqual(meta.FindStatusCondition(before.Status.Conditions, requestCondition), meta.FindStatusCondition(after.Status.Conditions, requestCondition)) {
			t.Fatal("pending recovery changed bindings, ingress, or publication records")
		}
		if c := meta.FindStatusCondition(after.Status.Conditions, syncCondition); c == nil || c.Status != metav1.ConditionFalse || c.Reason != "OwnershipUnknown" {
			t.Fatalf("missing recovery condition: %+v", c)
		}
		if got := f.store.lbs[vipA].rules.Backends[0].TargetPort; got != "31222" {
			t.Fatalf("healthy IPv4 backend still uses %s", got)
		}
		if got := f.store.lbs[vip6].rules.Backends[0].TargetPort; got != "31080" {
			t.Fatalf("unconfirmed IPv6 backend changed to %s", got)
		}
	}
	// With Local policy and no EndpointSlices, only the confirmed family's
	// backend set may be updated until a shutdown applies to both families.
	f.edit(func(s *corev1.Service) { s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal })
	if err := f.step(); err == nil || len(f.store.lbs[vipA].rules.Ports) != 0 || len(f.store.lbs[vip6].rules.Ports) == 0 {
		t.Fatal("healthy IPv4 listener did not follow Local endpoint selection independently")
	}
	f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
	if err := f.step(); err == nil {
		t.Fatal("expected recovery error during restricted shutdown")
	}
	for _, addr := range []netip.Addr{vipA, vip6} {
		if len(f.store.lbs[addr].rules.Ports) != 0 {
			t.Fatalf("restricted VIP %s still forwarding", addr)
		}
	}
	f.r.Store = f.store
	f.edit(func(s *corev1.Service) {
		s.Spec.LoadBalancerSourceRanges = nil
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
	})
	f.steps(4)
	f.status(true, vipA, vip6)
	for _, addr := range []netip.Addr{vipA, vip6} {
		if got := f.store.lbs[addr].rules.Backends[0].TargetPort; got != "31222" {
			t.Fatalf("recovered VIP %s uses stale port %s", addr, got)
		}
	}
}

func TestHealthyFamilyRotatesDuringSiblingRecovery(t *testing.T) {
	f := staleSingleStackBinding(t)
	f.r.Store = ownershipReadFailure{f.store, vip6}
	f.edit(func(s *corev1.Service) { s.Annotations[VIPsAnnotation] = vipB.String() + "," + vip6.String() })
	before := f.store.lbs[vip6]
	for range 6 {
		if err := f.step(); !errors.Is(err, errOwnership) {
			t.Fatalf("lost sibling ownership diagnosis: %v", err)
		}
	}
	s := f.get()
	if !hasIngress(s, vipB) || hasIngress(s, vipA) || !hasIngress(s, vip6) || !confirmedPublication(s, vip6) || !confirmedPublication(s, vipB) {
		t.Fatalf("unexpected publication after IPv4 rotation: %+v", s.Status)
	}
	if _, exists := f.store.lbs[vipA]; exists || !apiequality.Semantic.DeepEqual(before.rules, f.store.lbs[vip6].rules) {
		t.Fatal("old IPv4 listener survived or frozen IPv6 rules changed")
	}
	b, err := f.r.loadBinding(s)
	if err != nil || b.Families[corev1.IPv6Protocol] != nil || b.Families[corev1.IPv4Protocol].Current != vipB {
		t.Fatalf("unexpected checkpoint: %+v, %v", b, err)
	}
	f.r.Store = f.store
	f.steps(4)
	f.status(true, vipB, vip6)
}

type singleSubnetStore struct{ *testLBStore }

func (m singleSubnetStore) Subnets(context.Context) (map[bool]netip.Prefix, error) {
	return map[bool]netip.Prefix{true: netip.MustParsePrefix("10.20.0.0/16")}, nil
}

func TestDisabledSubnetStopsOnlyItsFamily(t *testing.T) {
	f := staleSingleStackBinding(t)
	f.steps(4)
	f.r.Store = singleSubnetStore{f.store}
	if err := f.step(); err == nil {
		t.Fatal("missing subnet was not reported")
	}
	if len(f.store.lbs[vip6].rules.Ports)+len(f.store.lbs[vip6].rules.Backends) != 0 || f.store.lbs[vip6].uid == "" || len(f.store.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("incorrect listeners after IPv6 subnet was disabled")
	}
	f.status(true, vipA, vip6)
	f.r.Store = f.store
	f.steps(2)
	if len(f.store.lbs[vip6].rules.Ports) == 0 {
		t.Fatal("IPv6 listener did not recover")
	}
}
