package controller

import (
	"context"
	"slices"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
)

func TestDispatchChecksEntireMarkTransition(t *testing.T) {
	for _, mode := range []string{"renew", "release", "reappearing user"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			var c *claim
			f.steps(5)
			original := f.get()
			if mode != "renew" {
				c = emptyProtection(t, f, lbapi.ReleasePolicyExplicit)
			} else {
				c = makeClaim(t, f, explicit("x", f.get()))
				m.marks[vipA][0].InvalidationPending = "Confirmed"
				c = runClaim(t, f, c, 1)
				c.Spec.RequestID = "renew"
				c.Generation++
				if err := f.k.Update(f.ctx, c); err != nil {
					t.Fatal(err)
				}
				c = runClaim(t, f, c, 2)
			}
			injected := false
			f.r.CheckAdmission = func(context.Context) error {
				if op := runClaim(t, f, c, 0).Status.PendingOperations[vipA.String()].Operation; op != nil && op.Phase == "Dispatching" {
					injected = true
					if mode == "reappearing user" {
						original.ResourceVersion = ""
						if e := f.k.Create(f.ctx, original); e != nil {
							t.Fatal(e)
						}
						return nil
					}
					m.lbs[vipB] = storedLB{deploymentUID: f.r.DeploymentUID}
					m.marks[vipB] = slices.Clone(m.marks[vipA])
				}
				return nil
			}
			f.r.Store = observingStore{m, func(a, b incus.Snapshot) { t.Error("sent despite conflicting location") }}
			c = attemptClaim(t, f, c)
			if !injected || len(m.marks[vipA]) != 1 || m.marks[vipA][0].Generation != 1 || c.Status.Result == "Released" || c.Status.Result == "Reserved" {
				t.Fatal("failed to reject disputed mark change", injected, c.Status.Result)
			}
		})
	}
}

func TestOrdinaryDispatchRejectsNewForeignFamily(t *testing.T) {
	f, m := claimFixture(t)
	c := emptyProtection(t, f, lbapi.ReleasePolicyOnDelete)
	injected := false
	f.r.CheckAdmission = func(context.Context) error {
		if op := runClaim(t, f, c, 0).Status.PendingOperations[vipA.String()].Operation; op != nil && op.Phase == "Dispatching" {
			injected = true
			m.lbs[vip6] = storedLB{deploymentUID: f.r.DeploymentUID}
			m.marks[vip6] = slices.Clone(m.marks[vipA])
		}
		return nil
	}
	f.r.Store = observingStore{m, func(a, b incus.Snapshot) { t.Error("ordinary deletion bypassed scope recheck") }}
	c = attemptClaim(t, f, c)
	if !injected || len(c.Finalizers) != 1 || len(m.marks[vipA]) != 1 || len(m.marks[vip6]) != 1 {
		t.Fatal("cross-family conflict at dispatch changed protection")
	}
}
