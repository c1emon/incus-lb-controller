package controller

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type uncertainDelete struct {
	*claimStore
	ip   netip.Addr
	sent bool
}

func (m *uncertainDelete) Commit(ctx context.Context, a, b incus.Snapshot, uid string) error {
	if e := m.claimStore.Commit(ctx, a, b, uid); e != nil {
		return e
	}
	if a.VIP == m.ip && !b.Exists {
		m.sent = true
		return incus.ErrUncertain
	}
	return nil
}
func (m *uncertainDelete) Unresolved(a netip.Addr) bool { return m.sent && a == m.ip }
func (m *uncertainDelete) UnresolvedOperation(a netip.Addr) string {
	if m.Unresolved(a) {
		return "DELETE"
	}
	return ""
}

func TestExitDisputeOutsideSlots(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	m.lbs[vipB] = m.lbs[vipA]
	f.r.Store = &uncertainDelete{claimStore: m, ip: vipB}
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 4; i++ {
		_ = f.step()
		b, e := f.r.loadBinding(f.get())
		if e != nil || b == nil {
			t.Fatal(e)
		}
		if b.UnresolvedWrites[vipB] == "DELETE" {
			break
		}
		if i == 3 {
			t.Fatal("missing durable dispute")
		}
	}
	f.restart()
	f.r.Store = m
	pass, e := f.r.view(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	if !pass.unresolved(vipB) {
		t.Error("new leader ignored extra VIP")
	}
	if f.step() == nil {
		t.Fatal("removed exit responsibility")
	}
	if b, e := f.r.loadBinding(f.get()); e != nil || b == nil || b.UnresolvedWrites[vipB] != "DELETE" {
		t.Fatal("lost cleanup evidence", e)
	}
}

func emptyProtection(t *testing.T, f *reconcileFixture, policy string) *claim {
	t.Helper()
	f.steps(5)
	c := proposal("hold", f.get())
	if policy == "Explicit" {
		c = explicit("hold", f.get())
	}
	c = makeClaim(t, f, c)
	if c.Status.Result != "Reserved" {
		t.Fatal(c.Status)
	}
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(2)
	if policy == "Explicit" {
		c.Spec.Intent = "Release"
		c.Spec.RequestID = "remove"
		c.Generation++
		if e := f.k.Update(f.ctx, c); e != nil {
			t.Fatal(e)
		}
		c = runClaim(t, f, c, 1)
		if c.Status.Reason != releasing {
			t.Fatal(c.Status)
		}
	} else if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	return c
}

type failFirstStatus struct {
	client.Client
	failed bool
}
type statusAttempt struct {
	client.SubResourceWriter
	owner *failFirstStatus
}

func (c *failFirstStatus) Status() client.SubResourceWriter {
	return statusAttempt{c.Client.Status(), c}
}
func (s statusAttempt) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if !s.owner.failed {
		s.owner.failed = true
		return context.DeadlineExceeded
	}
	return s.SubResourceWriter.Update(ctx, obj, opts...)
}
func TestRetryDisputeReceiptBeforeFailover(t *testing.T) {
	for _, mode := range []string{"first-write", "whole-pass"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			c := emptyProtection(t, f, "Explicit")
			f.r.Store = &uncertainDelete{claimStore: m, ip: vipA}
			if mode == "first-write" {
				f.r.Client = &failFirstStatus{Client: f.k}
			} else {
				f.r.Client = cleanupStatusConflict{f.k}
			}
			c = attemptClaim(t, f, c)
			f.r.Client = f.k
			if mode == "whole-pass" {
				c = attemptClaim(t, f, c)
			}
			if !strings.HasPrefix(c.Status.Message, unresolvedPrefix+vipA.String()+" DELETE") {
				t.Error("did not retry lost dispute receipt", c.Status)
			}
			f.restart()
			f.r.Store = m
			c = attemptClaim(t, f, c)
			if c.Status.Result != "Unknown" || c.Status.Reason != releasing {
				t.Fatal("premature release", c.Status)
			}
		})
	}
}

func TestCleanupRejectsFutureMarker(t *testing.T) {
	for _, p := range []string{"Explicit", "OnDelete"} {
		t.Run(p, func(t *testing.T) {
			f, m := claimFixture(t)
			c := emptyProtection(t, f, p)
			m.marks[vipA][0].Generation = 99
			for range 2 {
				c = attemptClaim(t, f, c)
			}
			if released(c) || len(m.marks[vipA]) != 1 || len(c.Finalizers) == 0 {
				t.Fatal("destroyed disputed protection", c.Status)
			}
		})
	}
}

type failingBindingPatch struct{ client.Client }

func (failingBindingPatch) Patch(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
	return context.DeadlineExceeded
}

type failedList struct{ *uncertainDelete }

func (failedList) Reservations(context.Context, string) ([]incus.Reservation, error) {
	return nil, context.DeadlineExceeded
}

func TestDisputeCheckpointAfterAPIRecovery(t *testing.T) {
	for _, policy := range []string{"Explicit", "OnDelete"} {
		t.Run(policy, func(t *testing.T) {
			f, m := claimFixture(t)
			c := emptyProtection(t, f, policy)
			store := &uncertainDelete{claimStore: m, ip: vipA}
			f.r.Store = store
			f.r.Client = cleanupStatusConflict{f.k}
			c = attemptClaim(t, f, c)
			if !store.sent {
				t.Fatal("missing DELETE")
			}
			f.r.Client = f.k
			f.r.Store = failedList{store}
			c = attemptClaim(t, f, c)
			if !strings.HasPrefix(c.Status.Message, unresolvedPrefix+vipA.String()+" DELETE") {
				t.Fatal("lost dispute on inventory failure", c.Status)
			}
			f.restart()
			f.r.Store = m
			c = attemptClaim(t, f, c)
			if released(c) || len(c.Finalizers) == 0 {
				t.Fatal("confirmed unverified cleanup")
			}
		})
	}
}
func TestServiceCheckpointAfterPatchFailure(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	old := m.lbs[vipA]
	m.lbs[vipB] = old
	store := &uncertainDelete{claimStore: m, ip: vipB}
	f.r.Store = store
	f.r.Client = failingBindingPatch{f.k}
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	for range 3 {
		_ = f.step()
		if store.sent {
			break
		}
	}
	if !store.sent {
		t.Fatal("missing DELETE")
	}
	f.r.Client = f.k
	_ = f.step()
	b, e := f.r.loadBinding(f.get())
	if e != nil || b == nil || b.UnresolvedWrites[vipB] != "DELETE" {
		t.Fatal("failed to retry patch", e)
	}
	f.restart()
	m.lbs[vipB] = old
	f.r.Store = failedList{&uncertainDelete{claimStore: m}}
	_ = f.step()
	if len(m.lbs[vipB].rules.Ports) != 0 || m.lbs[vipB].uid == "" {
		t.Fatal("missed rollback during inventory failure")
	}
}

func TestNewDisputeCannotOverwriteOldAddress(t *testing.T) {
	f, m := claimFixture(t)
	c := proposal("move", nil)
	c.Spec.VIP = vipB.String()
	c.Finalizers = []string{f.r.marker()}
	c.Generation = 2
	const original = "UnresolvedIncusWrite 192.0.2.40 POST"
	c.Status = receipt{Result: "Unknown", Reason: "WriteUnresolved", Message: original, ObservedGeneration: 1}
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Store = &uncertainDelete{claimStore: m, ip: vipB, sent: true}
	c = attemptClaim(t, f, c)
	if c.Status.Message != original {
		t.Fatal("destroyed older evidence", c.Status)
	}
	f.r.Store = m
	f.restart()
	pass, e := f.r.view(f.ctx)
	if e != nil || !pass.unresolved(vipA) {
		t.Fatal("old address available after restart", e)
	}
}
