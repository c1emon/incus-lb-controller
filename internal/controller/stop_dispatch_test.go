package controller

import (
	"context"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
)

func TestStopUsesListedServiceOnPointReadFailure(t *testing.T) {
	for _, key := range []string{"service", "claim-control"} {
		t.Run(key, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := makeClaim(t, f, explicit("first", f.get()))
			misroute(t, f, m)
			f.r.Reader = unavailableOwnerGET{f.k}
			if key == "service" {
				if f.step() == nil {
					t.Fatal("failed GET authorized normal reconcile")
				}
			} else {
				_ = attemptClaim(t, f, c)
			}
			if len(m.lbs[vipA].rules.Ports) != 0 {
				t.Error("misrouted listener still open with readable LIST")
			}
		})
	}
}

func TestRefusedDispatchRetainsNewClaimRisk(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *core.Service) {
		s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "udp", Protocol: "UDP", Port: 53, NodePort: 31053})
	})
	f.steps(5)
	c := makeClaim(t, f, explicit("x", f.get()))
	f.edit(func(s *core.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
	old := f.view()
	snap, _ := m.ReadVIP(f.ctx, f.r.DeploymentUID, vipA)
	holder, e := old.subject(f.ctx, c, snap.Owner, vipA)
	if e != nil {
		t.Fatal(e)
	}
	injected := false
	f.r.CheckAdmission = func(ctx context.Context) error {
		b, e := f.r.loadBinding(f.get())
		if e != nil {
			t.Fatal(e)
		}
		if op := b.PendingOperations[vipA.String()].Operation; op != nil && op.Phase == "Dispatching" && !injected {
			injected = true
			if _, e := old.saveStop(ctx, holder, vipA, appendStop(nil), false); e != nil {
				t.Fatal(e)
			}
		}
		return nil
	}
	f.r.Store = observingStore{m, func(a, b incus.Snapshot) {
		c = runClaim(t, f, c, 0)
		if len(a.Rules.Ports) != 2 || len(b.Rules.Ports) != 0 || c.Status.PendingOperations[vipA.String()].EmergencyStop == nil {
			t.Error("expected whole-address stop while Claim operation is outstanding")
		}
	}}
	e = f.step()
	if !injected || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Errorf("injected=%t remaining listeners=%d err=%v", injected, len(m.lbs[vipA].rules.Ports), e)
	}
}
