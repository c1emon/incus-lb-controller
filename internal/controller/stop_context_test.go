package controller

import (
	"context"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
)

func TestOwnerlessStopKeepsInitiatingClaim(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	a := makeClaim(t, f, explicit("first", f.get()))
	b := makeClaim(t, f, explicit("second", f.get()))
	rules := m.lbs[vipA].rules
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(3)
	o := m.lbs[vipA]
	if o.uid != "" || len(m.marks[vipA]) != 2 {
		t.Fatal("setup")
	}
	o.rules = rules
	m.lbs[vipA] = o
	f.r.Store = uncertainCommit{m}
	a = attemptClaim(t, f, a)
	b = runClaim(t, f, b, 0)
	if len(a.Status.PendingOperations) != 1 || len(b.Status.PendingOperations) != 0 {
		t.Error("missing dispute on initiating Claim")
	}
	f.restart()
	for _, c := range []*claim{a, b} {
		c.Spec.Intent = lbapi.IntentRelease
		c.Generation++
		c.Spec.RequestID = "r"
		if e := f.k.Update(f.ctx, c); e != nil {
			t.Fatal(e)
		}
		for range 4 {
			c = attemptClaim(t, f, c)
		}
		if c.Status.Result == lbapi.ResultReleased {
			t.Error("released during dispute")
		}
	}
	_, ok := m.lbs[vipA]
	if !ok {
		t.Error("deleted disputed LB")
	}
}

func TestPreparedAllowsPartialStop(t *testing.T) {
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
	_, e = v.prepare(f.ctx, s, vipA, op)
	if e != nil {
		t.Fatal(e)
	}
	f.edit(func(s *core.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
	f.restart()
	f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	_ = f.step()
	if p := m.lbs[vipA].rules.Ports; len(p) != 1 || p[0].Protocol != "udp" {
		t.Fatalf("expected UDP only, got %v", p)
	}
}

func TestClaimHintCarriesDispatchRisk(t *testing.T) {
	for _, outage := range []bool{false, true} {
		f, m := claimFixture(t)
		f.edit(func(s *core.Service) {
			s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "udp", Protocol: "UDP", Port: 53, NodePort: 31053})
		})
		f.steps(5)
		c := makeClaim(t, f, explicit("x", f.get()))
		v := f.view()
		a, _ := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
		s, e := v.subject(f.ctx, c, a.Owner, vipA)
		if e != nil {
			t.Fatal(e)
		}
		n := a.Clone()
		n.Claims[0].InvalidationPending = "Unverified"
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
		if outage {
			f.r.Reader = failedAPIList{f.r.Reader, false}
		}
		c = attemptClaim(t, f, c)
		if op := c.Status.PendingOperations[vipA.String()].Operation; len(m.lbs[vipA].rules.Ports) != 0 || op == nil || op.Phase != "Dispatching" {
			t.Fatal("missed direct Claim operation")
		}
	}
}
