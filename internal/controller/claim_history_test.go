package controller

import (
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func TestWholeAddressMissingMarkAfterPartialStop(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "udp", Protocol: corev1.ProtocolUDP, Port: 80, NodePort: 31081})
	})
	f.steps(5)
	c := explicit("whole", f.get())
	c.Spec.Protocol, c.Spec.ServicePort = "", 0
	c = makeClaim(t, f, c)
	if c.Status.Result != "Reserved" || len(m.lbs[vipA].rules.Ports) != 2 {
		t.Fatal(c.Status, m.lbs[vipA].rules)
	}
	delete(m.marks, vipA)
	misroute(t, f, m)

	f.r.Reader = failedAPIList{f.k, false}
	err := f.step()
	if err == nil || len(m.lbs[vipA].rules.Ports) != 1 || m.lbs[vipA].rules.Ports[0].Protocol != "udp" {
		t.Fatal(err, m.lbs[vipA].rules)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != lbapi.ResultUnknown || len(m.marks[vipA]) != 1 || m.marks[vipA][0].InvalidationPending != "Unverified" {
		t.Error("whole VIP misleadingly certified after loss of earlier TCP stop evidence")
	}
}

func TestRenewalClearsPreviousGenerationEvent(t *testing.T) {
	for _, generation := range []int64{1, 2, 3} {
		checkRenewalEvent(t, generation)
	}
}

func checkRenewalEvent(t *testing.T, generation int64) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("renew", f.get()))
	m.marks[vipA][0].InvalidationPending = "Confirmed"
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
	c.Spec.RequestID = "B"
	c.Generation++
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c = runClaim(t, f, c, 2)
	if c.Status.Protection.Previous == nil || c.Status.Protection.Previous.Generation != 1 || m.marks[vipA][0].InvalidationPending != "" {
		t.Fatal(c.Status, m.marks[vipA])
	}
	misroute(t, f, m)
	f.r.Reader = failedAPIList{f.k, false}
	if err := f.step(); err == nil || len(m.lbs[vipA].rules.Ports) != 0 || m.marks[vipA][0].InvalidationPending != "Unverified" {
		t.Fatal(err, m.lbs[vipA].rules, m.marks[vipA])
	}
	m.marks[vipA][0].Generation = generation
	f.restart()
	for range 5 {
		c = attemptClaim(t, f, c)
	}
	if generation != 1 {
		if c.Status.Result == lbapi.ResultReserved || m.marks[vipA][0].InvalidationPending != "Unverified" {
			t.Errorf("cleared an event without a matching previous instance, generation=%d", generation)
		}
		return
	}
	if c.Status.Result != lbapi.ResultReserved || c.Status.Protection.Previous != nil || m.marks[vipA][0].Generation != 2 {
		t.Error("verified retired instance event permanently blocks fresh request")
	}
}

func TestInvalidatedReceiptConflictsWithHistory(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("confirmed", f.get()))
	m.marks[vipA][0].InvalidationPending = "Confirmed"
	c = runClaim(t, f, c, 2)
	if c.Status.Result != "Invalidated" || c.Status.Protection.History != "Invalidated" || m.marks[vipA][0].InvalidationPending != "" {
		t.Fatal(c.Status, m.marks[vipA])
	}
	c.Status.Protection.History = "Confirmed"
	if err := f.k.Status().Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.restart()
	c = attemptClaim(t, f, c)
	for range 2 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result == lbapi.ResultReserved {
		t.Errorf("invalidated round re-certified despite contradictory history: %v", c.Status)
	}
}
