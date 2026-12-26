package controller

import (
	"context"
	"encoding/json"
	"net/netip"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
)

func TestIncompleteBindingStillBlocksLateDelete(t *testing.T) {
	f, m := claimFixture(t)
	next := f.get()
	f.steps(5)
	f.edit(func(s *core.Service) {
		b, e := f.r.loadBinding(s)
		if e != nil {
			t.Fatal(e)
		}
		b.UnresolvedWrites = map[netip.Addr]string{vipB: "DELETE"}
		raw, e := json.Marshal(b)
		if e != nil {
			t.Fatal(e)
		}
		s.Annotations[bindingKey] = string(raw)
		s.Finalizers = nil
	})
	next.Name = "next"
	next.UID = "next"
	next.ResourceVersion = ""
	next.Annotations[VIP4Annotation] = vipB.String()
	if e := f.k.Create(f.ctx, next); e != nil {
		t.Fatal(e)
	}
	f.restart()
	f.req.Name = next.Name
	for range 5 {
		_ = f.step()
	}
	if _, ok := m.lbs[vipB]; ok || hasIngress(f.get(), vipB) {
		t.Fatal("ignored unresolved DELETE")
	}
}

func TestReleaseCannotEraseUnreportedPost(t *testing.T) {
	f, m := claimFixture(t)
	c := explicit("hold", f.get())
	c.Spec.RequireAllocated = false
	c.Spec.ServiceRef = nil
	c.Spec.Protocol = ""
	c.Spec.ServicePort = 0
	c = makeClaim(t, f, c)
	if c.Status.Result != "Pending" {
		t.Fatal(c.Status)
	}
	f.request(vipC)
	store := &lostCreation{claimStore: m}
	f.r.Store = store
	f.r.Client = cleanupStatusConflict{f.k}
	c = attemptClaim(t, f, c)
	if !store.sent || c.Status.Result != "Pending" {
		t.Fatal("expected unrecorded POST", c.Status)
	}
	c.Generation++
	c.Spec.Intent = "Release"
	c.Spec.RequestID = "release"
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Client = f.k
	c = attemptClaim(t, f, c)
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Unknown" || c.Status.Reason != "ReleaseUnverified" || c.Status.Message != unresolvedPrefix+vipA.String()+" POST" {
		t.Fatal(c.Status)
	}
}

type disappearingLB struct {
	*claimStore
	seen bool
}

func (m *disappearingLB) ReadVIP(ctx context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	snap, e := m.claimStore.ReadVIP(ctx, dep, ip)
	if !m.seen && ip == vipA {
		m.seen = true
		delete(m.marks, ip)
		delete(m.lbs, ip)
	}
	return snap, e
}
func TestOrdinaryRepairChecksActualCreateSnapshot(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	o := makeClaim(t, f, proposal("admin", f.get()))
	ext := makeClaim(t, f, explicit("endpoint", f.get()))
	f.r.Store = &disappearingLB{claimStore: m}
	o = attemptClaim(t, f, o)
	if _, ok := m.lbs[vipA]; ok && runClaim(t, f, ext, 0).Status.Result != "Invalidated" {
		t.Fatal("recreated before invalidation")
	}
	f.r.Client = cleanupStatusConflict{f.k}
	_ = attemptClaim(t, f, o)
	if _, ok := m.lbs[vipA]; ok && runClaim(t, f, ext, 0).Status.Result != "Invalidated" {
		t.Fatal("status conflict masked interruption")
	}
	f.restart()
	for range 3 {
		o = attemptClaim(t, f, o)
		ext = attemptClaim(t, f, ext)
	}
	if ext.Status.Result != "Invalidated" || o.Status.Result != "Reserved" {
		t.Fatal(o.Status, ext.Status)
	}
}

func TestClaimListFailureWithdrawsReadableSuccess(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("protect", f.get()))
	delete(m.lbs, vipA)
	delete(m.marks, vipA)
	f.r.Reader = failedAPIList{f.k, false}
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" || c.Status.Reason != previous {
		t.Fatal(c.Status)
	}
	f.restart()
	if c = attemptClaim(t, f, c); c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
}

func TestMisdeletedProtectionRebuildsOriginalHold(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("hold", f.get()))
	original := m.marks[vipA][0]
	if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	delete(m.lbs, vipA)
	delete(m.marks, vipA)
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Invalidated" || len(m.marks[vipA]) != 1 || m.marks[vipA][0] != original || m.lbs[vipA].uid != "" {
		t.Fatal("missing previous reservation", c.Status, m.marks)
	}
}

func TestMissingClaimDeploymentCannotBeReadopted(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("hold", f.get()))
	c.Finalizers = nil
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.restart()
	f.r.DeploymentUID = "replacement"
	old := c.Status
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if len(c.Finalizers) > 0 || c.Status != old || m.lbs[vipA].deploymentUID == "replacement" {
		t.Fatal("readopted damaged claim", c.Status)
	}
}

func TestOutagePrunesRemovedListenerMetrics(t *testing.T) {
	f, _ := claimFixture(t)
	f.r.metrics = new(controllerMetrics)
	f.r.Selector = map[string]string{"absent": "yes"}
	f.steps(5)
	if f.r.metrics.listeners.count(core.IPv4Protocol) != 1 {
		t.Fatal("missing initial metric")
	}
	f.r.Reader = failedAPIList{f.k, false}
	f.edit(func(s *core.Service) { s.Spec.Ports[0].Port++ })
	_ = f.step()
	if f.r.metrics.listeners.count(core.IPv4Protocol) != 0 {
		t.Fatal("still counted deleted port")
	}
}

func TestRollbackRetiringIsPublishedAgain(t *testing.T) {
	for _, clearIngress := range []bool{true, false} {
		f, m := claimFixture(t)
		f.steps(5)
		f.request(vipB)
		f.steps(3)
		checkpoint := f.get().Annotations[bindingKey]
		b, e := f.r.loadBinding(f.get())
		if e != nil || b.Families[core.IPv4Protocol].Retiring != vipA {
			t.Fatal("retiring fixture", checkpoint, e)
		}
		f.steps(4)
		f.request(vipA)
		f.steps(6)
		f.edit(func(s *core.Service) { s.Annotations[bindingKey] = checkpoint })
		if clearIngress {
			s := f.get()
			s.Status.LoadBalancer.Ingress = nil
			if e := f.k.Status().Update(f.ctx, s); e != nil {
				t.Fatal(e)
			}
		}
		f.restart()
		for range 5 {
			_ = f.step()
			if m.lbs[vipA].uid == "" || len(m.lbs[vipA].rules.Ports) == 0 || m.lbs[vipB].uid != "" {
				t.Fatal("retired a live publication", clearIngress)
			}
		}
		b, e = f.r.loadBinding(f.get())
		if e != nil || !b.Families[core.IPv4Protocol].confirms(f.get(), vipA) || !hasIngress(f.get(), vipA) {
			t.Fatal("failed to recover", e)
		}
	}
}

type changedRules struct {
	*claimStore
	conflict bool
	injected bool
}

func (m *changedRules) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if !m.injected && m.conflict && n.VIP == vipA {
		m.injected = true
		return incus.ErrConflict
	}
	if err := m.claimStore.Commit(ctx, old, n, uid); err != nil {
		return err
	}
	if !m.injected && !m.conflict && n.VIP == vipB && len(n.Rules.Ports) > 0 {
		m.injected = true
		lb := m.lbs[vipB]
		lb.rules = incus.Rules{}
		m.lbs[vipB] = lb
	}
	return nil
}

func TestCandidateRulesLostBeforePublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.request(vipB)
	f.steps(1)
	store := &changedRules{claimStore: m}
	f.r.Store = store
	_ = f.step()
	if !store.injected || confirmedPublication(f.get(), vipB) || !hasIngress(f.get(), vipA) || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("published a candidate without forwarding", store.injected)
	}
	f.restart()
	f.steps(6)
	f.status(true, vipB)
}

func TestCurrentConditionalWriteConflictPreservesPublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.r.Selector = map[string]string{"offline": "yes"}
	store := &changedRules{claimStore: m, conflict: true}
	f.r.Store = store
	_ = f.step()
	if !store.injected || !confirmedPublication(f.get(), vipA) || !hasIngress(f.get(), vipA) {
		t.Fatal("lost publication after write conflict", store.injected)
	}
	f.steps(2)
	if len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("retry did not converge")
	}
}
