package controller

import (
	"context"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	core "k8s.io/api/core/v1"
)

func TestStopCannotDuplicateMovedMark(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("x", f.get()))
	m.lbs[vipB] = storedLB{deploymentUID: f.r.DeploymentUID}
	m.marks[vipB] = m.marks[vipA]
	delete(m.marks, vipA)
	misroute(t, f, m)
	f.restart()
	_ = f.step()
	if len(m.marks[vipA]) != 0 || len(m.marks[vipB]) != 1 || len(m.lbs[vipA].rules.Ports) != 0 || runClaim(t, f, c, 0).Status.Result != lbapi.ResultInvalidated {
		t.Fatal("stop failed to isolate moved protection")
	}
}

func TestRenewalPreservesOriginalUntilQualified(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("x", f.get()))
		m.marks[vipA][0].InvalidationPending = "Confirmed"
		c = runClaim(t, f, c, 1)
		c.Generation++
		c.Spec.RequestID = "B"
		if e := f.k.Update(f.ctx, c); e != nil {
			t.Fatal(e)
		}
		c = runClaim(t, f, c, 2)
		if c.Status.Protection.Previous == nil {
			t.Fatal("no previous")
		}
		if deleting {
			if e := f.k.Delete(f.ctx, c); e != nil {
				t.Fatal(e)
			}
			c = runClaim(t, f, c, 0)
			if c.Generation == 2 {
				c.Generation = 3
				if e := f.k.Update(f.ctx, c); e != nil {
					t.Fatal(e)
				}
			}
			delete(m.lbs, vipA)
			delete(m.marks, vipA)
		} else {
			f.r.CheckAdmission = func(context.Context) error {
				if op := runClaim(t, f, c, 0).Status.PendingOperations[vipA.String()].Operation; op != nil && op.Phase == "Dispatching" {
					f.edit(func(s *core.Service) { s.Spec.Ports[0].Port = 81 })
				}
				return nil
			}
		}
		c = attemptClaim(t, f, c)
		if marks := m.marks[vipA]; len(marks) != 1 || marks[0].Generation != 1 {
			t.Errorf("deleting=%v marks=%v", deleting, marks)
		}
	}
}
