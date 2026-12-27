package controller

import (
	"context"
	"testing"

	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type receiptInventory struct {
	client.Reader
	armed    bool
	observed int
	deleted  bool
	port     int32
}

func (k *receiptInventory) List(ctx context.Context, obj client.ObjectList, opts ...client.ListOption) error {
	err := k.Reader.List(ctx, obj, opts...)
	if ss, ok := obj.(*core.ServiceList); ok && k.armed && err == nil {
		for _, s := range ss.Items {
			if len(s.Spec.Ports) > 0 {
				k.observed++
				k.deleted = s.DeletionTimestamp != nil
				k.port = s.Spec.Ports[0].Port
			}
		}
	}
	return err
}

func TestFirstEligibilityAtReceipt(t *testing.T) {
	for _, mode := range []string{"control", "before-check", "after-check", "deletion"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := explicit("holder", f.get())
			if err := f.k.Create(f.ctx, c); err != nil {
				t.Fatal(err)
			}
			c = runClaim(t, f, c, 1)
			k := &receiptInventory{Reader: f.k}
			f.r.Reader = k
			marked := false
			change := func() {
				k.armed = true
				switch mode {
				case "before-check", "after-check":
					f.edit(func(s *core.Service) { s.Spec.Ports[0].Port = 81 })
				case "deletion":
					if err := f.k.Delete(f.ctx, f.get()); err != nil {
						t.Fatal(err)
					}
				}
			}
			m.after = func() {
				marked = true
				if mode == "before-check" {
					change()
				}
			}
			f.r.CheckAdmission = func(ctx context.Context) error {
				if marked && !k.armed {
					change()
				}
				return nil
			}
			c = attemptClaim(t, f, c)
			t.Logf("marked=%v finalInventoryReads=%d deletion=%t port=%d result=%s history=%s", marked, k.observed, k.deleted, k.port, c.Status.Result, c.Status.Protection.History)
			if !marked || !k.armed {
				t.Fatal("barrier not reached")
			}
			if mode != "before-check" && k.observed == 0 {
				t.Fatal("did not re-list")
			}
			if (c.Status.Result == "Reserved") != (mode == "control") {
				t.Error("first receipt disregards observed eligibility change")
			}
			if mode != "control" && c.Status.Protection.History == "Confirmed" {
				t.Fatal("confirmed despite loss of eligibility")
			}
		})
	}
}

func TestRestoreCurrentDuringStop(t *testing.T) {
	for _, ingressOnly := range []bool{false, true} {
		for _, inject := range []bool{false, true} {
			f, m := claimFixture(t)
			f.steps(5)
			c := makeClaim(t, f, proposal("hold", f.get()))
			s := f.get()
			if !ingressOnly {
				s.Status.Conditions = nil
			}
			s.Status.LoadBalancer.Ingress = nil
			if err := f.k.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			orig := m.lbs[vipA]
			orig.rules.Ports = nil
			orig.rules.Backends = nil
			m.lbs[vipA] = orig
			v := f.view()
			subject, e := v.subject(f.ctx, c, orig.owner(), vipA)
			if e != nil {
				t.Fatal(e)
			}
			fired := false
			m.after = func() {
				fired = true
				if len(m.lbs[vipA].rules.Ports) == 0 || confirmedPublication(f.get(), vipA) != ingressOnly || hasIngress(f.get(), vipA) {
					t.Fatal("bad setup")
				}
				if inject {
					if _, e := v.saveStop(f.ctx, subject, vipA, appendStop(nil), false); e != nil {
						t.Fatal(e)
					}
				}
			}
			err := f.step()
			t.Logf("inject=%t fired=%t unresolved=%t published=%t ingress=%t err=%v", inject, fired, f.view().unresolved(vipA), confirmedPublication(f.get(), vipA), hasIngress(f.get(), vipA), err)
			if !fired || f.view().unresolved(vipA) != inject || confirmedPublication(f.get(), vipA) != (ingressOnly || !inject) || hasIngress(f.get(), vipA) == inject {
				t.Error("published despite pending stop")
			}
		}
	}
}

func TestMetadataChangePreservesPublishedListener(t *testing.T) {
	for _, edit := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		f.request(vipB)
		fired := false
		f.r.CheckAdmission = func(ctx context.Context) error {
			if !fired && confirmedPublication(f.get(), vipB) {
				fired = true
				if len(m.lbs[vipB].rules.Ports) == 0 {
					t.Fatal("candidate not open")
				}
				if edit {
					f.edit(func(s *core.Service) { s.Annotations["unrelated"] = "value" })
				}
			}
			return nil
		}
		var err error
		for i := 0; i < 4 && !fired; i++ {
			err = f.step()
		}
		t.Logf("metadata edit=%t fired=%t published=%t ports=%d err=%v", edit, fired, confirmedPublication(f.get(), vipB), len(m.lbs[vipB].rules.Ports), err)
		if !fired || !confirmedPublication(f.get(), vipB) || len(m.lbs[vipB].rules.Ports) == 0 {
			t.Error("healthy publication stopped")
		}
	}
}

func TestStaleWorkerPreservesPromotedCurrent(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.request(vipB)
	fired := false
	old := f.r
	old.CheckAdmission = func(ctx context.Context) error {
		if !fired && confirmedPublication(f.get(), vipB) {
			fired = true
			f.restart()
			f.steps(4)
			b, e := f.r.loadBinding(f.get())
			if e != nil || b.Families[core.IPv4Protocol].Current != vipB || len(m.lbs[vipB].rules.Ports) == 0 || m.lbs[vipA].uid != "" {
				t.Fatal("handoff not complete")
			}
			t.Logf("successor current=%s ports=%d oldExists=%v", b.Families[core.IPv4Protocol].Current, len(m.lbs[vipB].rules.Ports), m.lbs[vipA].uid != "")
		}
		return nil
	}
	var err error
	for i := 0; i < 4 && !fired; i++ {
		_, err = old.Reconcile(f.ctx, f.req)
	}
	b, e := f.r.loadBinding(f.get())
	if e != nil || !fired {
		t.Fatal("bad setup", e)
	}
	t.Logf("after stale resume current=%s published=%t ingress=%t ports=%d oldExists=%v err=%v", b.Families[core.IPv4Protocol].Current, confirmedPublication(f.get(), vipB), hasIngress(f.get(), vipB), len(m.lbs[vipB].rules.Ports), m.lbs[vipA].uid != "", err)
	if len(m.lbs[vipB].rules.Ports) == 0 || !hasIngress(f.get(), vipB) || b.Families[core.IPv4Protocol].Current != vipB {
		t.Error("stale worker stopped promoted current")
	}
}

func TestDoNotRestoreCurrentAfterLoss(t *testing.T) {
	for _, mode := range []string{"transfer", "rules-lost"} {
		t.Run(mode, func(t *testing.T) { checkCurrentLoss(t, mode) })
	}
}

func checkCurrentLoss(t *testing.T, mode string) {
	f, m := claimFixture(t)
	f.steps(5)
	s := f.get()
	s.Status.Conditions = nil
	s.Status.LoadBalancer.Ingress = nil
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	orig := m.lbs[vipA]
	orig.rules.Ports = nil
	orig.rules.Backends = nil
	m.lbs[vipA] = orig
	fired := false
	m.after = func() {
		fired = true
		if len(m.lbs[vipA].rules.Ports) == 0 || confirmedPublication(f.get(), vipA) || hasIngress(f.get(), vipA) {
			t.Fatal("bad setup")
		}
		if mode == "transfer" {
			m.lbs[vipA] = foreignLB("next")
		} else {
			m.lbs[vipA] = orig
		}
	}
	err := f.step()
	t.Logf("fired=%t owner=%s published=%t ingress=%t err=%v", fired, m.lbs[vipA].uid, confirmedPublication(f.get(), vipA), hasIngress(f.get(), vipA), err)
	if !fired || confirmedPublication(f.get(), vipA) || hasIngress(f.get(), vipA) {
		t.Error("published despite losing ownership or verified rules")
	}
}
