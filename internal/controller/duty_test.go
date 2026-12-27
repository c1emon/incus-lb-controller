package controller

import (
	"slices"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
)

func TestStructuredDutySurvivesLostSlot(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	a := makeClaim(t, f, explicit("first", f.get()))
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
}
