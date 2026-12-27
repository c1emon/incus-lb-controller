package controller

import (
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestLegacyOrdinaryClaimBlocked(t *testing.T) {
	f, m := claimFixture(t)
	f.request(vipB)
	c := makeClaim(t, f, proposal("old", nil))
	c.Finalizers = []string{lbapi.ServiceFinalizer + "-" + f.r.DeploymentUID}
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c.Status.Protection = nil
	if e := f.k.Status().Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.restart()
	_, e := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: c.Name}})
	_, ok := m.lbs[vipA]
	if e == nil || !ok || len(m.marks[vipA]) != 1 {
		t.Fatal("old protocol reclaimed", e)
	}
}

func TestExplicitContinuationRejectsSecondMark(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("x", f.get()))
	m.lbs[vipB] = storedLB{deploymentUID: f.r.DeploymentUID}
	m.marks[vipB] = []incus.Mark{{UID: string(c.UID), Generation: 1}}
	f.restart()
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" {
		t.Fatal("confirmed conflicting marks")
	}
}

func TestReleaseSkipsUnobservedRenewal(t *testing.T) {
	for _, id := range []string{"C", "one"} {
		t.Run(id, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := makeClaim(t, f, explicit("x", f.get()))
			m.marks[vipA][0].InvalidationPending = "Confirmed"
			c = runClaim(t, f, c, 1)
			if c.Status.Result != "Invalidated" {
				t.Fatal("setup")
			}
			c.Spec.RequestID = "B"
			c.Generation++
			if e := f.k.Update(f.ctx, c); e != nil {
				t.Fatal(e)
			}
			c.Spec.Intent = lbapi.IntentRelease
			c.Generation++
			c.Spec.RequestID = id
			if e := f.k.Update(f.ctx, c); e != nil {
				t.Fatal(e)
			}
			f.restart()
			c = runClaim(t, f, c, 4)
			if !released(c) || c.Status.Release.Generation != 3 || c.Status.Release.Original.Generation != 1 {
				t.Fatal("lost original hold", c.Status)
			}
		})
	}
}

func TestDeletionCannotAdvanceMarker(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("x", f.get()))
	if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 0)
	if c.Generation == 1 {
		c.Generation = 2
		if e := f.k.Update(f.ctx, c); e != nil {
			t.Fatal(e)
		}
	}
	m.marks[vipA][0].Generation = 2
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" || c.Status.Protection.Generation != 1 {
		t.Fatal("deletion generation accepted")
	}
}

func TestForeignProgressDuringOutage(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("foreign", f.get()))
	c.Status.Protection.DeploymentUID = "previous"
	if e := f.k.Status().Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.restart()
	f.r.Reader = unavailableServiceInventory{f.r.Reader}
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Reserved" {
		t.Error("foreign receipt changed")
	}
	f.restart()
	m = f.store
	delete(m.marks, vipA)
	misroute(t, f, m)
	_ = f.step()
	if len(m.marks[vipA]) != 0 {
		t.Error("foreign marker added")
	}
}

func TestEarlyReleaseAfterDispute(t *testing.T) {
	f, m := claimFixture(t)
	c := cancellationEvents(t, f)
	m.blocked = vipA
	c = attemptClaim(t, f, c)
	f.restart()
	c = runClaim(t, f, c, 4)
	if !released(c) || len(m.lbs) > 0 {
		t.Fatal("release stuck")
	}
}

func TestInitialReserveAfterDispute(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := explicit("x", f.get())
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	m.blocked = vipA
	c = attemptClaim(t, f, c)
	f.restart()
	c = runClaim(t, f, c, 4)
	if c.Status.Result != "Reserved" {
		t.Fatal("reserve stuck")
	}
}
