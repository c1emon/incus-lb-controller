package controller

import (
	"context"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
)

func TestAdmissionTimeoutPreservesConfirmationHistory(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("healthy", f.get()))
	f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	c = attemptClaim(t, f, c)
	if c.Status.Result != lbapi.ResultUnknown || c.Status.Protection.History != "Confirmed" || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("timeout changed confirmation or forwarding")
	}
	f.r.CheckAdmission = nil
	c = runClaim(t, f, c, 2)
	if c.Status.Result != lbapi.ResultReserved {
		t.Fatal("healthy protection did not recover")
	}
}

func TestAdmissionFailureWithdrawsMisroutedReceipt(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("x", f.get()))
	misroute(t, f, m)
	f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	for range 4 {
		c = attemptClaim(t, f, c)
	}
	if len(m.lbs[vipA].rules.Ports) != 0 || c.Status.Result != lbapi.ResultInvalidated {
		t.Fatalf("receipt %s", c.Status.Result)
	}
}
