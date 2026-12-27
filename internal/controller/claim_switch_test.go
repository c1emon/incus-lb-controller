package controller

import (
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func TestClaimSwitchAndTransfer(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("pre", f.get()))
	if c.Status.Result != "Reserved" || m.lbs[vipA].uid != "" {
		t.Fatal(c.Status)
	}
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
	})
	f.steps(5)
	f.status(true, vipA)
	c.Spec.VIP = vipB.String()
	c.Generation += 3 // edits may coalesce before reconciliation
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	if c.Status.CurrentVIP != vipA.String() || c.Status.CandidateVIP != vipB.String() {
		t.Fatal(c.Status)
	}
	delete(m.marks, vipA)
	f.restart()
	c = runClaim(t, f, c, 1)
	if len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != string(c.UID) || m.marks[vipA][0].Generation != 1 || len(m.marks[vipB]) != 1 {
		t.Fatal("lost protection during switch", c.Status)
	}
	c.Status = receipt{}
	if err := f.k.Status().Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.restart()
	c = runClaim(t, f, c, 2)
	if c.Status.CurrentVIPGeneration != 1 || c.Status.CandidateVIP != vipB.String() {
		t.Fatal("lost switch generation", c.Status)
	}
	f.steps(6)
	f.status(true, vipB)
	c = runClaim(t, f, c, 1)
	if c.Status.RetiringVIP != vipA.String() {
		t.Fatal(c.Status)
	}
	c = runClaim(t, f, c, 3)
	if _, ok := m.lbs[vipA]; ok || c.Status.CurrentVIP != vipB.String() {
		t.Fatal("retirement", c.Status)
	}
	c.Spec.ServiceRef = nil
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	f.steps(3)
	f.status(false, vipB)
	if c.Status.Reason != "WaitingForCurrentService" {
		t.Fatal(c.Status)
	}
}

func TestRestoreBeforeThirdAddress(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("moving", f.get()))
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
	})
	f.steps(5)
	c.Spec.VIP = vipB.String()
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	c.Status = receipt{}
	if e := f.k.Status().Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c.Generation++
	c.Spec.VIP = vipC.String()
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	for range 4 {
		c = runClaim(t, f, c, 1)
		if len(m.marks) > 2 {
			t.Fatal("third address acquired")
		}
	}
	if c.Status.CurrentVIP != vipA.String() || c.Status.CandidateVIP != vipC.String() {
		t.Fatal(c.Status)
	}
}

func TestRepeatedClaimMoveAfterPublication(t *testing.T) {
	for _, claimFirst := range []bool{true, false} {
		f, m := claimFixture(t)
		c := makeClaim(t, f, proposal("move", f.get()))
		f.edit(func(s *corev1.Service) {
			delete(s.Annotations, lbapi.VIP4Annotation)
			s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
		})
		f.steps(5)
		c.Spec.VIP = vipB.String()
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		c = runClaim(t, f, c, 1)
		f.steps(2)
		f.status(true, vipB)
		c.Spec.VIP = vipC.String()
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		f.restart()
		if claimFirst {
			c = attemptClaim(t, f, c)
		}
		if len(m.lbs[vipB].rules.Ports) == 0 {
			t.Fatal("Claim closed committed B")
		}
		f.steps(1)
		if len(m.lbs[vipB].rules.Ports) == 0 {
			t.Fatal("Service closed committed B")
		}
		for range 12 {
			c = attemptClaim(t, f, c)
			_ = f.step()
		}
		f.status(true, vipC)
		if c.Status.CurrentVIP != vipC.String() || len(m.lbs) != 1 {
			t.Fatal("stalled switch", c.Status)
		}
	}
}

func TestMoveAfterInterruptedAuthorizationUpdate(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("old", f.get()))
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
	})
	f.steps(5)
	c.Generation++
	c.Spec.ServiceRef.UID = ""
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	m.after = func() {
		next := runClaim(t, f, c, 0)
		next.Generation++
		next.Spec.VIP = vipB.String()
		if err := f.k.Update(f.ctx, next); err != nil {
			t.Fatal(err)
		}
	}
	c = attemptClaim(t, f, c)
	if c.Generation != 3 || c.Status.CurrentVIPGeneration != 1 || m.marks[vipA][0].Generation != 2 {
		t.Fatal("missed interrupted update", c.Status)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Reserved" || c.Status.CurrentVIPGeneration != 2 || c.Status.CandidateVIP != vipB.String() {
		t.Fatal("lost effective generation", c.Status)
	}
	f.steps(6)
	c = runClaim(t, f, c, 3)
	if c.Status.CurrentVIP != vipB.String() || c.Status.CurrentVIPGeneration != 3 || len(m.marks[vipA]) != 0 {
		t.Fatal(c.Status)
	}
}

func TestReturnToRetiringAddressReusesObject(t *testing.T) {
	f, m := claimFixture(t)
	f.request(vipC)
	c := makeClaim(t, f, proposal("ordinary", nil))
	for _, ip := range []netip.Addr{vipB, vipA} {
		c.Generation++
		c.Spec.VIP = ip.String()
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		c = runClaim(t, f, c, 1)
		if len(m.marks[vipA]) != 1 || c.Status.CurrentVIP != ip.String() {
			t.Fatal("dropped latest target", c.Status)
		}
	}
	c = runClaim(t, f, c, 2)
	if len(m.lbs) != 1 || m.marks[vipA][0].Generation != 3 {
		t.Fatal(c.Status)
	}
}
