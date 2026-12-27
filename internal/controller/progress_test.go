package controller

import (
	"context"
	"encoding/json"
	core "k8s.io/api/core/v1"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
)

func TestProgressUpdate(t *testing.T) {
	f, _ := claimFixture(t)
	c := makeClaim(t, f, proposal("progress", nil))
	v := f.view()
	st := c.Status.DeepCopy()
	st.Protection = &lbapi.Protection{Version: "future"}
	if err := v.persistStatus(f.ctx, c, st); err == nil {
		t.Fatal("accepted unknown protection format")
	}
	st.Protection = nil
	st.PendingOperations = map[string]lbapi.Pending{}
	if err := v.persistStatus(f.ctx, c, st); err != nil {
		t.Fatal(err)
	}
	if runClaim(t, f, c, 0).ResourceVersion != c.ResourceVersion {
		t.Fatal("empty map caused write")
	}
	st.Protection = &lbapi.Protection{Version: lbapi.ProtectionVersion, DeploymentUID: f.r.DeploymentUID, ClaimUID: string(c.UID), Generation: 1, VIP: c.Spec.VIP, History: "Confirmed", Effective: 1}
	if err := v.report(f.ctx, c, st, st.Result, st.Reason, st.Message); err != nil {
		t.Fatal(err)
	}
	got := runClaim(t, f, c, 0)
	if !got.Status.Equal(st) || got.ResourceVersion == c.ResourceVersion {
		t.Fatal("internal checkpoint changed receipt or was not written")
	}
}

func TestBindingVersion(t *testing.T) {
	f, _ := claimFixture(t)
	f.steps(5)
	s := f.get()
	b, err := f.r.loadBinding(s)
	if err != nil || b == nil || b.Version != lbapi.ProtectionVersion {
		t.Fatal(err)
	}
	for _, version := range []string{"", "future"} {
		b.Version = version
		data, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		s.Annotations[lbapi.BindingAnnotation] = string(data)
		if _, err = f.r.loadBinding(s); err == nil {
			t.Fatal("accepted version", version)
		}
		blocked, e := f.r.inventory(nil, []core.Service{*s})
		if e != nil || len(blocked[vipA]) != 1 || len(blocked) != 1 {
			t.Fatal("unsupported binding not isolated", e)
		}
	}
}

func TestAdmissionOutageAllowsOnlyStop(t *testing.T) {
	f, m := claimFixture(t)
	f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	if f.step() == nil || len(m.lbs) > 0 || len(f.get().Finalizers) > 0 {
		t.Fatal("allocated without admission")
	}
	f.r.CheckAdmission = func(context.Context) error { return nil }
	f.steps(5)
	if len(m.lbs[vipA].rules.Ports) != 1 {
		t.Fatal("missing baseline")
	}
	f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	m.lbs[vipA].rules.Backends[0].TargetPort = "32443"
	if f.step() == nil || len(m.lbs[vipA].rules.Ports) != 0 || m.lbs[vipA].uid == "" || len(f.get().Finalizers) == 0 {
		t.Fatal("emergency stop lost ownership")
	}
	if f.step() == nil || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("forwarding restored during outage")
	}
}

func TestForeignProgressCannotBeAdopted(t *testing.T) {
	f, _ := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("foreign", f.get()))
	c.Status.Protection.DeploymentUID = "previous"
	if e := f.k.Status().Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.restart()
	got := attemptClaim(t, f, c)
	if got.ResourceVersion != c.ResourceVersion || got.Status.Protection.DeploymentUID != "previous" {
		t.Fatal("foreign status overwritten")
	}
}
