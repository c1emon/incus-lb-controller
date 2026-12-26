package controller

import (
	"context"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestServiceBeforeHistoryRecovery(t *testing.T) {
	for _, mode := range []string{"lost-marker", "rebuilt"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			s := f.get()
			f.steps(5)
			c := explicit("endpoint", s)
			if mode == "rebuilt" {
				c.Spec.RequireAllocated = false
				c.Spec.ServiceRef.UID = ""
			}
			c = makeClaim(t, f, c)
			if mode == "lost-marker" {
				// A second Reserve leaves durable evidence even when the
				// API does not return managedFields for the lost status.
				original := m.lbs[vipA]
				delete(m.lbs, vipA)
				delete(m.marks, vipA)
				c = runClaim(t, f, c, 1)
				if c.Status.Result != "Invalidated" {
					t.Fatal(c.Status)
				}
				m.lbs[vipA] = original
				c.Spec.RequestID = "second"
				c.Generation++
				if err := f.k.Update(f.ctx, c); err != nil {
					t.Fatal(err)
				}
				c = runClaim(t, f, c, 3)
			}
			if c.Status.Result != "Reserved" {
				t.Fatal(c.Status)
			}
			if err := f.k.Delete(f.ctx, f.get()); err != nil {
				t.Fatal(err)
			}
			f.steps(2)
			delete(m.lbs, vipA)
			delete(m.marks, vipA)
			if mode == "rebuilt" {
				c = runClaim(t, f, c, 3)
				if c.Status.Result != "Invalidated" {
					t.Fatal(c.Status)
				}
			}
			c.Status = receipt{}
			if err := f.k.Status().Update(f.ctx, c); err != nil {
				t.Fatal(err)
			}
			c = runClaim(t, f, c, 0)
			if mode == "lost-marker" && history(c) != lost {
				t.Fatal("missing history fixture")
			}
			s.UID = "replacement"
			s.ResourceVersion = ""
			if err := f.k.Create(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			f.restart()
			for range 5 {
				_ = f.step()
			}
			if m.lbs[vipA].uid != "" || hasIngress(f.get(), vipA) {
				t.Fatal("service took disputed address")
			}
		})
	}
}

func misroute(t *testing.T, f *reconcileFixture, m *claimStore) {
	t.Helper()
	other := &core.Service{ObjectMeta: meta.ObjectMeta{Name: "other", Namespace: "apps", UID: "other"}}
	other.Spec.IPFamilies = []core.IPFamily{core.IPv4Protocol}
	other.Spec.Ports = []core.ServicePort{{Protocol: core.ProtocolTCP, Port: 8443, NodePort: 32443}}
	if e := f.k.Create(f.ctx, other); e != nil {
		t.Fatal(e)
	}
	m.lbs[vipA].rules.Backends[0].TargetPort = "32443"
}

type conflictOnce struct {
	*claimStore
	failed bool
}

func (m *conflictOnce) Commit(ctx context.Context, a, b incus.Snapshot, uid string) error {
	if !m.failed {
		m.failed = true
		return incus.ErrConflict
	}
	return m.claimStore.Commit(ctx, a, b, uid)
}
func TestMisdirectionAtConfirmationAndRepair(t *testing.T) {
	for _, mode := range []string{"first", "conflict", "terminating"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := explicit("endpoint", f.get())
			if mode == "first" {
				misroute(t, f, m)
				if e := f.k.Create(f.ctx, c); e != nil {
					t.Fatal(e)
				}
				c = attemptClaim(t, f, c)
				if c.Status.Result == "Reserved" || len(m.lbs[vipA].rules.Ports) > 0 {
					t.Fatal("unsafe first confirmation", c.Status)
				}
				return
			}
			c = makeClaim(t, f, c)
			misroute(t, f, m)
			if mode == "conflict" {
				f.r.Store = &conflictOnce{claimStore: m}
			} else {
				if e := f.k.Delete(f.ctx, c); e != nil {
					t.Fatal(e)
				}
				c = runClaim(t, f, c, 0)
				if c.Generation == 1 {
					c.Generation++
					if e := f.k.Update(f.ctx, c); e != nil {
						t.Fatal(e)
					}
				}
				delete(m.marks, vipA)
			}
			_ = f.step()
			f.restart()
			for range 4 {
				c = attemptClaim(t, f, c)
			}
			if c.Status.Result != "Invalidated" {
				t.Fatal("interruption erased", c.Status)
			}
		})
	}
}
func TestPartialShutdownDuringUncertainWrite(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *core.Service) {
		s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "dns", Protocol: core.ProtocolUDP, Port: 53, NodePort: 31053})
	})
	f.steps(5)
	if len(m.lbs[vipA].rules.Ports) != 2 {
		t.Fatal("expected both listeners")
	}
	m.blocked = vipA
	f.edit(func(s *core.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
	_ = f.step()
	if o := m.lbs[vipA]; o.uid == "" || len(o.rules.Ports)+len(o.rules.Backends) != 0 {
		t.Fatal("obsolete forwarding not closed")
	}
}

func TestStopDuringDisputeWithMissingMarker(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("missing", f.get()))
	misroute(t, f, m)
	delete(m.marks, vipA)
	m.blocked = vipA
	_ = f.step()
	c = attemptClaim(t, f, c)
	if len(m.lbs[vipA].rules.Ports) != 0 || c.Status.Result != "Invalidated" {
		t.Fatal("missing stop or receipt", c.Status)
	}
}
func TestFirstReserveRejectsUnexpectedTarget(t *testing.T) {
	for _, mode := range []string{"outside", "preassigned"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := explicit("first", f.get())
			if mode == "outside" {
				m.lbs[vipA].rules.Backends[0].TargetPort = "32443"
			} else {
				c.Spec.RequireAllocated = false
				misroute(t, f, m)
			}
			if err := f.k.Create(f.ctx, c); err != nil {
				t.Fatal(err)
			}
			c = attemptClaim(t, f, c)
			if c.Status.Result == "Reserved" || len(m.lbs[vipA].rules.Ports) != 0 {
				t.Fatal("confirmed unexpected backend", c.Status)
			}
		})
	}
}
func TestUnrelatedEndpointSurvivesStopConflict(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	old := m.lbs[vipA]
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(2)
	old.rules.Ports[0].Protocol = "udp"
	o := m.lbs[vipA]
	o.rules = old.rules
	m.lbs[vipA] = o
	f.r.Store = &conflictOnce{claimStore: m}
	c = attemptClaim(t, f, c)
	if c.Status.Result == "Invalidated" {
		t.Fatal("412 misclassified as foreign ownership")
	}
}

func TestPublishedNodePortChange(t *testing.T) {
	for _, firstKey := range []string{"claim", "service"} {
		t.Run(firstKey, func(t *testing.T) {
			f, m := claimFixture(t)
			// All Services are visible, so the old NodePort can be checked for reuse.
			f.r.WatchNamespaces = nil
			f.steps(5)
			c := makeClaim(t, f, explicit("endpoint", f.get()))
			f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++; s.Generation++ })
			if firstKey == "claim" {
				c = attemptClaim(t, f, c)
			}
			for range 3 {
				_ = f.step()
				c = attemptClaim(t, f, c)
			}
			if c.Status.Result != "Reserved" || len(m.lbs[vipA].rules.Backends) != 1 || m.lbs[vipA].rules.Backends[0].TargetPort != "31081" {
				t.Fatal("normal port change blocked", c.Status)
			}
		})
	}
}

func TestScopedBackendMismatchDoesNotInventRecipient(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	m.lbs[vipA].rules.Backends[0].TargetPort = "32443"
	_ = f.step()
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" || len(m.lbs[vipA].rules.Ports) != 0 || m.marks[vipA][0].InvalidationPending != "Unverified" {
		t.Fatal("unattributed traffic lost", c.Status)
	}
}
