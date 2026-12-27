package controller

import (
	"slices"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
)

func TestStructuredDutySurvivesLostSlot(t *testing.T) {
	for _, policy := range []string{"Explicit", "OnDelete"} {
		t.Run(policy, func(t *testing.T) { checkLostSlot(t, policy) })
	}
}

func checkLostSlot(t *testing.T, policy string) {
	f, m := claimFixture(t)
	f.steps(5)
	a := explicit("first", f.get())
	if policy == "OnDelete" {
		a = proposal("first", f.get())
	}
	a = makeClaim(t, f, a)
	if a.Status.Protection == nil || a.Status.Protection.History != "Confirmed" {
		t.Fatal("unconfirmed fixture")
	}
	b := makeClaim(t, f, explicit("second", f.get()))
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(3)
	m.marks[vipA] = slices.DeleteFunc(m.marks[vipA], func(mark incus.Mark) bool { return mark.UID == string(a.UID) })
	a = runClaim(t, f, a, 0)
	a.Status.CurrentVIP = ""
	if e := f.k.Status().Update(f.ctx, a); e != nil {
		t.Fatal(e)
	}
	b = runClaim(t, f, b, 0)
	b.Spec.Intent = "Release"
	b.Spec.RequestID = "release"
	b.Generation++
	if e := f.k.Update(f.ctx, b); e != nil {
		t.Fatal(e)
	}
	for range 4 {
		b = attemptClaim(t, f, b)
	}
	_, ok := m.lbs[vipA]
	if !ok || b.Status.Result == "Released" {
		t.Fatal("deleted LB while sibling still owns protection", ok, b.Status.Result)
	}
	if policy == "OnDelete" {
		for range 4 {
			a = attemptClaim(t, f, a)
		}
		if a.Status.CurrentVIP != vipA.String() || len(m.marks[vipA]) != 2 {
			t.Fatal("ordinary original protection was not recovered")
		}
		b = attemptClaim(t, f, b)
		if b.Status.Result != "Released" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != string(a.UID) {
			t.Fatal("release did not preserve the recovered sibling")
		}
	}
}

func TestReleaseRechecksOtherSubjectsAfterWrite(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("release", f.get()))
	c.Spec.Intent, c.Spec.RequestID = "Release", "release"
	c.Generation++
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c = runClaim(t, f, c, 1)
	if !releaseStarted(c) {
		t.Fatal("missing release checkpoint")
	}
	// The releasing PUT has changed Incus but its caller still awaits the
	// response. The successor must stop a newly revoked endpoint.
	m.after = func() {
		f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
		next := *f.r
		next.leaderState = leaderState{}
		next.Store = uncertainCommit{m}
		_, _ = next.Reconcile(f.ctx, f.req)
	}
	c = attemptClaim(t, f, c)
	b, err := f.r.loadBinding(f.get())
	if err != nil || b == nil || b.PendingOperations[vipA.String()].EmergencyStop == nil || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("expected a competing durable emergency stop", err)
	}
	if c.Status.Result == "Released" || releaseComplete(c) {
		t.Fatal("stale view confirmed release during a new dispute")
	}
}
