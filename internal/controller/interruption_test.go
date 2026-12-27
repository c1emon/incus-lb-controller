package controller

import (
	"context"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"

	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type missingReservations struct{ *testLBStore }

func (missingReservations) Reservations(context.Context, string) ([]incus.Reservation, error) {
	return nil, context.DeadlineExceeded
}

func TestServiceStopWhenAdmissionAndIncusInventoryFail(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
	f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	f.r.Store = missingReservations{m}
	if f.step() == nil || len(m.lbs[vipA].rules.Ports) != 0 || m.lbs[vipA].uid == "" {
		t.Fatal("did not stop revoked Service listener using its Binding")
	}
}

func TestDirectStopWhenIncusInventoryFails(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("x", f.get()))
		original := m.lbs[vipA].rules.Backends[0].TargetPort
		misroute(t, f, m)
		f.r.Store = missingReservations{m}
		if failWrite {
			m.disableFailure = vipA
		}
		c = attemptClaim(t, f, c)
		if c.Status.Result != "Invalidated" || !failWrite && len(m.lbs[vipA].rules.Ports) != 0 {
			t.Errorf("missed direct evidence, stop failure=%t result=%s", failWrite, c.Status.Result)
		}
		if len(m.lbs[vipA].rules.Ports) > 0 {
			m.lbs[vipA].rules.Backends[0].TargetPort = original
		}
		f.restart()
		for range 3 {
			c = attemptClaim(t, f, c)
		}
		if c.Status.Result != "Invalidated" {
			t.Error("misrouting forgotten after restart", c.Status.Result)
		}
	}
}

type failedSecondNamespace struct{ client.Reader }

func (k failedSecondNamespace) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := (&client.ListOptions{}).ApplyOptions(opts)
	if _, ok := list.(*core.ServiceList); ok && o.Namespace == "otherns" {
		return context.DeadlineExceeded
	}
	return k.Reader.List(ctx, list, opts...)
}

func TestPartialInventoryPreservesProvenMisroute(t *testing.T) {
	f, m := claimFixture(t)
	f.r.WatchNamespaces = []string{"apps", "otherns"}
	f.steps(5)
	c := makeClaim(t, f, explicit("x", f.get()))
	misroute(t, f, m)
	if c.Status.Result != "Reserved" {
		t.Fatal("unconfirmed fixture")
	}
	f.r.Reader = failedSecondNamespace{f.k}
	_ = f.step()
	if len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("not stopped")
	}
	f.r.Reader = f.k
	for range 5 {
		c = attemptClaim(t, f, c)
		_ = f.step()
	}
	if c.Status.Result != "Invalidated" {
		t.Fatal("lost positive evidence", c.Status.Result, m.marks[vipA])
	}
}

func TestInterruptionSurvivesAdmissionOutage(t *testing.T) {
	for _, mode := range []string{"normal", "admission", "foreign"} {
		f, m := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("x", f.get()))
		old := m.lbs[vipA]
		marks := m.marks[vipA]
		delete(m.lbs, vipA)
		delete(m.marks, vipA)
		if mode == "foreign" {
			m.lbs[vipA] = storedLB{deploymentUID: "other"}
		}
		if mode != "normal" {
			f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
		}
		c = attemptClaim(t, f, c)
		if c.Status.Result != "Invalidated" {
			t.Errorf("mode=%v result=%s", mode, c.Status.Result)
		}
		m.lbs[vipA] = old
		m.marks[vipA] = marks
		f.restart()
		for range 3 {
			c = attemptClaim(t, f, c)
		}
		if c.Status.Result != "Invalidated" {
			t.Errorf("mode=%v late result=%s", mode, c.Status.Result)
		}
	}
}

func TestMisrouteSurvivesFailedStop(t *testing.T) {
	for _, mode := range []string{"claim", "service", "admission"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := makeClaim(t, f, explicit("x", f.get()))
			orig := m.lbs[vipA].rules.Backends[0].TargetPort
			misroute(t, f, m)
			m.disableFailure = vipA
			if mode == "admission" {
				f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
			}
			if mode == "service" {
				_ = f.step()
				c = runClaim(t, f, c, 0)
			} else {
				c = attemptClaim(t, f, c)
			}
			if c.Status.Result != "Invalidated" {
				t.Error("failed to persist known misroute", c.Status.Result)
			}
			m.lbs[vipA].rules.Backends[0].TargetPort = orig
			f.restart()
			for range 3 {
				c = attemptClaim(t, f, c)
			}
			if c.Status.Result != "Invalidated" {
				t.Fatal("revived after backend correction", c.Status.Result)
			}
		})
	}
}
