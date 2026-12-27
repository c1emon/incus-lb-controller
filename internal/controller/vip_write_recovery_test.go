package controller

import (
	"context"
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type uncertainDelete struct {
	afterSend func()
	*testLBStore
	ip   netip.Addr
	sent bool
}

func (m *uncertainDelete) Commit(ctx context.Context, a, b incus.Snapshot, uid string) error {
	if e := m.testLBStore.Commit(ctx, a, b, uid); e != nil {
		return e
	}
	if a.VIP == m.ip && !b.Exists {
		m.sent = true
		if m.afterSend != nil {
			m.afterSend()
		}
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
	f.r.Store = &uncertainDelete{testLBStore: m, ip: vipB}
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 4; i++ {
		_ = f.step()
		b, e := f.r.loadBinding(f.get())
		if e != nil || b == nil {
			t.Fatal(e)
		}
		if pendingMethod(b.PendingOperations, vipB) == "DELETE" {
			break
		}
		if i == 3 {
			t.Fatal("missing durable dispute")
		}
	}
	f.restart()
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
	if b, e := f.r.loadBinding(f.get()); e != nil || b == nil || pendingMethod(b.PendingOperations, vipB) != "DELETE" {
		t.Fatal("lost cleanup evidence", e)
	}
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
			c := emptyProtection(t, f, lbapi.ReleasePolicyExplicit)
			store := &uncertainDelete{testLBStore: m, ip: vipA}
			f.r.Store = store
			if mode == "first-write" {
				store.afterSend = func() { f.r.Client = &failFirstStatus{Client: f.k} }
			} else {
				store.afterSend = func() { f.r.Client = cleanupStatusConflict{f.k} }
			}
			c = attemptClaim(t, f, c)
			f.r.Client = f.k
			if mode == "whole-pass" {
				c = attemptClaim(t, f, c)
			}
			if pendingMethod(c.Status.PendingOperations, vipA) != "DELETE" {
				t.Error("did not retry lost dispute receipt", c.Status)
			}
			f.restart()
			c = attemptClaim(t, f, c)
			if c.Status.Result != "Unknown" || c.Status.Reason != lbapi.ReasonReleaseInProgress {
				t.Fatal("premature release", c.Status)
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
	for _, policy := range []string{lbapi.ReleasePolicyExplicit, lbapi.ReleasePolicyOnDelete} {
		t.Run(policy, func(t *testing.T) {
			f, m := claimFixture(t)
			c := emptyProtection(t, f, policy)
			store := &uncertainDelete{testLBStore: m, ip: vipA}
			f.r.Store = store
			store.afterSend = func() { f.r.Client = cleanupStatusConflict{f.k} }
			c = attemptClaim(t, f, c)
			if !store.sent {
				t.Fatal("missing DELETE")
			}
			f.r.Client = f.k
			f.r.Store = failedList{store}
			c = attemptClaim(t, f, c)
			if pendingMethod(c.Status.PendingOperations, vipA) != "DELETE" {
				t.Fatal("lost dispute on inventory failure", c.Status)
			}
			f.restart()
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
	store := &uncertainDelete{testLBStore: m, ip: vipB}
	f.r.Store = store
	store.afterSend = func() { f.r.Client = failingBindingPatch{f.k} }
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
	if e != nil || b == nil || pendingMethod(b.PendingOperations, vipB) != "DELETE" {
		t.Fatal("failed to retry patch", e)
	}
	f.restart()
	m.lbs[vipB] = old
	f.r.Store = failedList{&uncertainDelete{testLBStore: f.r.Store.(*testLBStore)}}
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
	p := f.r.pendingFor(operationSubject{claim: c}, vipA)
	p.Operation = &lbapi.Operation{ID: "first", Phase: "Dispatching", Method: "POST"}
	c.Status = receipt{Result: "Unknown", Reason: "WriteUnresolved", PendingOperations: map[string]lbapi.Pending{p.VIP: p}, ObservedGeneration: 1}
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Store = &uncertainDelete{testLBStore: m, ip: vipB, sent: true}
	c = attemptClaim(t, f, c)
	if pendingMethod(c.Status.PendingOperations, vipA) != "POST" {
		t.Fatal("destroyed older evidence", c.Status)
	}
	f.r.Store = m
	f.restart()
	pass, e := f.r.view(f.ctx)
	if e != nil || !pass.unresolved(vipA) {
		t.Fatal("old address available after restart", e)
	}
}

type lostCreation struct {
	afterSend func()
	*testLBStore
	pending incus.Snapshot
	sent    bool
}

func (m *lostCreation) Commit(ctx context.Context, old, next incus.Snapshot, uid string) error {
	if !old.Exists && old.VIP == vipA {
		m.sent = true
		if m.afterSend != nil {
			m.afterSend()
		}
		m.pending = next.Clone()
		return incus.ErrUncertain
	}
	return m.testLBStore.Commit(ctx, old, next, uid)
}

func (m lostCreation) UnresolvedOperation(ip netip.Addr) string {
	if m.sent && ip == vipA {
		return "POST"
	}
	return ""
}

func (m lostCreation) Unresolved(ip netip.Addr) bool {
	return m.UnresolvedOperation(ip) != "" || m.testLBStore.Unresolved(ip)
}

func TestClaimCheckpointSurvivesAddressChange(t *testing.T) {
	f, m := claimFixture(t)
	f.request(vipC)
	c := proposal("move", nil)
	c.Finalizers = []string{f.r.marker()}
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	store := &lostCreation{testLBStore: m}
	store.afterSend = func() { f.r.Client = cleanupStatusConflict{f.k} }
	f.r.Store = store
	c = attemptClaim(t, f, c)
	if !store.sent || pendingMethod(c.Status.PendingOperations, vipA) != "POST" {
		t.Fatal("expected recorded POST")
	}
	c.Spec.VIP = vipB.String()
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Client = f.k
	c = attemptClaim(t, f, c)
	if pendingMethod(c.Status.PendingOperations, vipA) != "POST" {
		t.Fatal("lost original evidence", c.Status)
	}
	f.restart()
	pass, e := f.r.view(f.ctx)
	if e != nil || !pass.unresolved(vipA) {
		t.Fatal("old address available", e)
	}
}

func TestExtraClaimDeleteRetriesCheckpoint(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("move", f.get()))
	m.lbs[vipB] = m.lbs[vipA]
	m.marks[vipB] = []incus.Mark{{UID: string(c.UID), Generation: 1}}
	if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Store = &uncertainDelete{testLBStore: m, ip: vipB}
	f.r.Client = cleanupStatusConflict{f.k}
	_ = attemptClaim(t, f, c)
	f.r.Client = f.k
	c = attemptClaim(t, f, c)
	if pendingMethod(c.Status.PendingOperations, vipB) != "DELETE" || len(c.Finalizers) != 1 {
		t.Fatal("forgot extra VIP", c.Status)
	}
	f.restart()
	c = attemptClaim(t, f, c)
	if len(c.Finalizers) == 0 {
		t.Fatal("cleanup finished despite dispute")
	}
}

func TestRenewalRestoreDisputeSurvivesFailover(t *testing.T) {
	for _, statusUnavailable := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("protect", f.get()))
		delete(m.lbs, vipA)
		delete(m.marks, vipA)
		c = runClaim(t, f, c, 1)
		if c.Status.Result != "Invalidated" {
			t.Fatal(c.Status)
		}
		c.Spec.RequestID = "renew"
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		store := &lostCreation{testLBStore: m}
		f.r.Store = store
		if statusUnavailable {
			store.afterSend = func() { f.r.Client = cleanupStatusConflict{f.k} }
		}
		c = attemptClaim(t, f, c)
		if !store.sent {
			t.Fatal("missing POST")
		}
		if statusUnavailable {
			f.r.Client = f.k
			c = attemptClaim(t, f, c)
		}
		if pendingMethod(c.Status.PendingOperations, vipA) != "POST" || c.Status.Result != "Invalidated" || c.Status.RequestID != "one" {
			t.Fatal("lost renewal dispute or previous invalidation", c.Status)
		}
		f.restart()
		c.Spec.Intent = lbapi.IntentRelease
		c.Spec.RequestID = "release"
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			c = attemptClaim(t, f, c)
		}
		if c.Status.RequestID != c.Spec.RequestID || c.Status.ObservedGeneration != c.Generation || c.Status.Release != nil || c.Status.Result != "Unknown" || c.Status.Reason != "ReleaseUnverified" ||
			pendingMethod(c.Status.PendingOperations, vipA) != "POST" {
			t.Fatal("unverified release", c.Status)
		}
	}
}
