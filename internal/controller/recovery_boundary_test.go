package controller

import (
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
)

func TestOwnerlessReleaseStopTimeout(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("x", f.get()))
	rules := m.lbs[vipA].rules
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.steps(3)
	c.Spec.Intent = lbapi.IntentRelease
	c.Generation++
	c.Spec.RequestID = "r"
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	o := m.lbs[vipA]
	if o.uid != "" || len(m.marks[vipA]) != 1 {
		t.Fatal("setup")
	}
	o.rules = rules
	m.lbs[vipA] = o
	f.r.Store = uncertainCommit{m}
	c = attemptClaim(t, f, c)
	if len(c.Status.PendingOperations) != 1 || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("stop not durable")
	}
	f.restart()
	c = attemptClaim(t, f, c)
	if released(c) || !f.view().unresolved(vipA) {
		t.Fatal("released across unresolved stop")
	}
}

func TestTakeoverBeforeServiceList(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *core.Service) {
		s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "udp", Protocol: "UDP", Port: 53, NodePort: 31053})
	})
	f.steps(5)
	v := f.view()
	s, e := v.subject(f.ctx, nil, v.serviceOwner(f.get()), vipA)
	if e != nil {
		t.Fatal(e)
	}
	a, _ := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
	n := a.Clone()
	n.Rules = incus.Rules{}
	op := newMutation(a, n).operation(s)
	s, e = v.prepare(f.ctx, s, vipA, op)
	if e != nil {
		t.Fatal(e)
	}
	_, e = v.advance(f.ctx, s, vipA, op.ID, "Prepared", "Dispatching", "")
	if e != nil {
		t.Fatal(e)
	}
	f.edit(func(s *core.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
	f.restart()
	f.r.Reader = unavailableServiceInventory{f.r.Reader}
	_ = f.step()
	b, _ := f.r.loadBinding(f.get())
	if len(m.lbs[vipA].rules.Ports) != 0 || b.PendingOperations[vipA.String()].Operation.Phase != "Dispatching" {
		t.Fatal("lost pending forwarding risk")
	}
}

func TestUnsentPlanPreservesUDP(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *core.Service) {
		s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "udp", Protocol: "UDP", Port: 53, NodePort: 31053})
	})
	f.steps(5)
	f.edit(func(s *core.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
	f.r.Client = checkpointBarrier{f.k, func(stage string) {
		if stage == "authorize" {
			f.edit(func(s *core.Service) { s.Labels = map[string]string{"a": "b"} })
		}
	}}
	_ = f.step()
	if ports := m.lbs[vipA].rules.Ports; len(ports) != 1 || ports[0].Protocol != "udp" {
		t.Fatal("unsent plan stopped UDP")
	}
}

func TestRetryTerminalCheckpoint(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	v := f.view()
	m.after = func() { v.Client = failingBindingPatch{f.k} }
	a, _ := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
	n := a.Clone()
	n.Rules = incus.Rules{}
	err := v.commit(f.ctx, a, n, nil)
	v.Client = f.k
	for range 3 {
		_ = f.step()
	}
	if err == nil || f.view().unresolved(vipA) || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("terminal evidence lost")
	}
}
