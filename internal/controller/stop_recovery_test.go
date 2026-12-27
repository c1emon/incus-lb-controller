package controller

import (
	"context"
	"net/netip"
	"slices"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type unavailableOwnerGET struct{ client.Reader }

func (k unavailableOwnerGET) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*core.Service); ok {
		return context.DeadlineExceeded
	}
	return k.Reader.Get(ctx, key, obj, opts...)
}
func TestClaimStopDoesNotDependOnServiceGET(t *testing.T) {
	for _, mode := range []string{"normal", "admission-unavailable"} {
		t.Run(mode, func(t *testing.T) { checkClaimStop(t, mode) })
	}
}

func checkClaimStop(t *testing.T, mode string) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("x", f.get()))
	misroute(t, f, m)
	if mode == "admission-unavailable" {
		f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	}
	f.r.Reader = unavailableOwnerGET{f.k}
	f.r.Store = uncertainCommit{m}
	c = attemptClaim(t, f, c)
	if len(m.lbs[vipA].rules.Ports) != 0 || len(c.Status.PendingOperations) != 1 {
		t.Error("stop not recorded on initiator")
	}
	f.r.CheckAdmission = nil
	f.restart()
	c.Spec.Intent = lbapi.IntentRelease
	c.Spec.RequestID = "release"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	for range 4 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result == lbapi.ResultReleased {
		t.Fatal("unsettled stop lost on restart")
	}
}

func TestPreviousVIPRiskOnClaimListFailure(t *testing.T) {
	for _, target := range []string{vipB.String(), "198.51.100.42"} {
		t.Run(target, func(t *testing.T) { checkPreviousVIPRisk(t, target) })
	}
}

func checkPreviousVIPRisk(t *testing.T, target string) {
	f, m := claimFixture(t)
	f.edit(func(s *core.Service) {
		s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "udp", Protocol: "UDP", Port: 53, NodePort: 31053})
	})
	c := makeClaim(t, f, proposal("pre", f.get()))
	f.edit(func(s *core.Service) {
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
	})
	f.steps(5)
	if len(m.lbs[vipA].rules.Ports) != 2 {
		t.Fatal("setup")
	}
	c.Spec.VIP = vipB.String()
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	delete(m.marks, vipA)
	f.r.Store = uncertainCommit{m}
	c = attemptClaim(t, f, c)
	if op := c.Status.PendingOperations[vipA.String()].Operation; op == nil || op.Phase != "Dispatching" {
		t.Fatal("missing uncertain PUT")
	}
	// The watch must find A even if no rotation slot survives.
	indexed := c.DeepCopy()
	indexed.Status = receipt{PendingOperations: c.Status.PendingOperations}
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(indexed)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := claimKeys(&unstructured.Unstructured{Object: raw})
	if err != nil || !slices.Contains(keys, vipA.String()) {
		t.Fatal("missing pending VIP index", err)
	}
	if c.Spec.VIP != target {
		c.Spec.VIP = target
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	f.edit(func(s *core.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
	f.restart()
	f.r.Reader = failedAPIList{f.r.Reader, false}
	c = attemptClaim(t, f, c)
	if len(m.lbs[vipA].rules.Ports) != 0 || c.Status.PendingOperations[vipA.String()].Operation == nil {
		t.Fatal("missed risk on previous VIP")
	}
}

type stopReadTimeout struct {
	*testLBStore
	sent bool
}

func (m *stopReadTimeout) ReadVIP(ctx context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	if m.sent {
		return incus.Snapshot{}, context.DeadlineExceeded
	}
	return m.testLBStore.ReadVIP(ctx, dep, ip)
}
func (m *stopReadTimeout) Commit(ctx context.Context, a, b incus.Snapshot, uid string) error {
	if err := m.testLBStore.Commit(ctx, a, b, uid); err != nil {
		return err
	}
	m.sent = true
	return &incus.CommitError{Outcome: incus.Succeeded, Err: context.DeadlineExceeded}
}
func TestVerifiedStopRetriesPostRead(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
	f.r.Reader = unavailableServiceInventory{f.r.Reader}
	x := &stopReadTimeout{testLBStore: m}
	f.r.Store = x
	_ = f.step()
	f.r.Store = m
	f.r.Reader = f.k
	if !x.sent || !f.view().unresolved(vipA) || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("expected stop with outstanding read")
	}
	for range 5 {
		_ = f.step()
	}
	if f.view().unresolved(vipA) || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("same term lost terminal evidence")
	}
}

func TestClaimStopProofRequiresOriginalOwner(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("held", f.get()))
	misroute(t, f, m)
	f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	x := &stopReadTimeout{testLBStore: m}
	f.r.Store = x
	c = attemptClaim(t, f, c)
	f.r.CheckAdmission = nil
	f.r.Store = m
	if !x.sent || c.Status.PendingOperations[vipA.String()].EmergencyStop == nil {
		t.Fatal("stop lacked a Claim checkpoint")
	}
	original := m.lbs[vipA]
	other := original
	other.uid = "successor"
	m.lbs[vipA] = other
	if f.view().resume(f.ctx) || !f.view().unresolved(vipA) {
		t.Fatal("acknowledged against a different owner")
	}
	m.lbs[vipA] = original
	if !f.view().resume(f.ctx) || f.view().unresolved(vipA) {
		t.Fatal("lost definitive response during owner mismatch")
	}
}
