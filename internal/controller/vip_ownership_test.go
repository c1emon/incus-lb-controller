package controller

import (
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestOwnerlessExitMustStopBeforeFinalizing(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("protect", f.get()))
		if reuse {
			misroute(t, f, m)
		}
		old := m.lbs[vipA]
		old.uid, old.name, old.namespace = "", "", ""
		m.lbs[vipA] = old
		if err := f.k.Delete(f.ctx, f.get()); err != nil {
			t.Fatal(err)
		}
		f.restart()
		f.r.Store = failedStop{f.r.Store.(*testLBStore)}
		if f.step() == nil || f.get().DeletionTimestamp == nil {
			t.Fatal("finalized without verifying stop")
		}
		f.restart()
		_ = f.step()
		if !incus.EqualRules(m.lbs[vipA].rules, incus.Rules{}) {
			t.Fatal("old rules survived exit")
		}
		expected := "Unverified"
		result := "Unknown"
		if reuse {
			expected = "Confirmed"
			result = "Invalidated"
		}
		if len(m.marks[vipA]) != 1 || m.marks[vipA][0].InvalidationPending != expected {
			t.Fatal(m.marks)
		}
		f.restart()
		c = attemptClaim(t, f, c)
		if c.Status.Result != result {
			t.Fatal(c.Status)
		}
	}
}

func TestLastClaimCannotDeleteVIPWithMissingOwner(t *testing.T) {
	for _, policy := range []string{lbapi.ReleasePolicyOnDelete, lbapi.ReleasePolicyExplicit} {
		f, m := claimFixture(t)
		f.steps(5)
		c := proposal("hold", f.get())
		if policy == lbapi.ReleasePolicyExplicit {
			c = explicit("hold", f.get())
		}
		c = makeClaim(t, f, c)
		o := m.lbs[vipA]
		o.uid, o.name, o.namespace = "", "", ""
		m.lbs[vipA] = o
		if policy == lbapi.ReleasePolicyExplicit {
			c.Generation++
			c.Spec.Intent = lbapi.IntentRelease
			c.Spec.RequestID = "release"
			if err := f.k.Update(f.ctx, c); err != nil {
				t.Fatal(err)
			}
		} else if err := f.k.Delete(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			f.restart()
			_, _ = f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: c.Name}})
		}
		if o, ok := m.lbs[vipA]; !ok || !incus.EqualRules(o.rules, incus.Rules{}) || len(m.marks[vipA]) != 1 {
			t.Fatal("lost occupied address", policy)
		}
	}
}

func TestUnmarkedReservationRequiresEvidence(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("admin", f.get()))
	delete(m.marks, vipA)
	r, e := f.r.view(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	snap, e := m.ReadVIP(f.ctx, f.r.DeploymentUID, vipA)
	if e != nil {
		t.Fatal(e)
	}
	if e = r.access(f.ctx, snap, claimSet{}, f.get(), nil); e == nil {
		t.Fatal("unmarked reservation available to new applicant")
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Reserved" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != string(c.UID) {
		t.Fatal("did not restore verified protection")
	}
}

func TestUnmarkedRecoveryRespectsPublishedOwner(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, proposal("hold", f.get()))
	c.Spec.ServiceRef.UID = "replacement"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	m.lbs[vipA] = storedLB{deploymentUID: f.r.DeploymentUID}
	delete(m.marks, vipA)
	c = attemptClaim(t, f, c)
	if len(m.marks[vipA]) != 0 || c.Status.Result == "Reserved" {
		t.Fatal("obscured loss of current owner", c.Status)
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
	if len(c.Finalizers) > 0 || !c.Status.Equal(old) || m.lbs[vipA].deploymentUID == "replacement" {
		t.Fatal("readopted damaged claim", c.Status)
	}
}

func TestOwnerLossWithMarkerBlocksTransfer(t *testing.T) {
	f, m := claimFixture(t)
	b := f.get()
	b.Name = "next"
	b.UID = "next"
	b.ResourceVersion = ""
	b.Spec.Ports[0].NodePort++
	f.steps(5)
	c := makeClaim(t, f, proposal("hold", f.get()))
	c.Spec.ServiceRef = proposal("next", b).Spec.ServiceRef
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	if c.Status.Reason != "WaitingForCurrentService" {
		t.Fatal(c.Status)
	}
	m.lbs[vipA] = storedLB{deploymentUID: f.r.DeploymentUID}
	if e := f.k.Create(f.ctx, b); e != nil {
		t.Fatal(e)
	}
	f.restart()
	f.req.Name = b.Name
	for range 5 {
		_ = f.step()
	}
	if m.lbs[vipA].uid != "" || hasIngress(f.get(), vipA) {
		t.Fatal("took over published VIP with missing owner")
	}
}

func TestMismatchedOwnerInvalidatesEvenWhenIdle(t *testing.T) {
	for _, mode := range []string{"idle", "other-protocol"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := makeClaim(t, f, explicit("protect", f.get()))
			o := m.lbs[vipA]
			o.uid = "other"
			if mode == "idle" {
				o.rules = incus.Rules{}
			} else {
				o.rules.Ports[0].Protocol = "udp"
			}
			m.lbs[vipA] = o
			f.restart()
			c = attemptClaim(t, f, c)
			if c.Status.Result != "Invalidated" {
				t.Fatal(c.Status)
			}
		})
	}
}
