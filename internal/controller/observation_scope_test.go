package controller

import (
	"context"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/protection"
	core "k8s.io/api/core/v1"
)

func TestAddressLossInvalidatesConfirmedSiblings(t *testing.T) {
	for _, key := range []string{"service", "claim", "foreign-deployment", "different-owner", "different-owner-admission"} {
		t.Run(key, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			a := makeClaim(t, f, explicit("first", f.get()))
			b := makeClaim(t, f, explicit("second", f.get()))
			if a.Status.Result != "Reserved" || b.Status.Result != "Reserved" {
				t.Fatal("setup")
			}
			orig := m.lbs[vipA]
			marks := m.marks[vipA]
			delete(m.lbs, vipA)
			delete(m.marks, vipA)
			switch key {
			case "foreign-deployment":
				m.lbs[vipA] = storedLB{deploymentUID: "foreign"}
				_ = f.step()
			case "different-owner", "different-owner-admission":
				if key == "different-owner-admission" {
					f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
				}
				other := orig
				other.uid = "successor"
				other.name = "another"
				m.lbs[vipA] = other
				_ = f.step()
				if after := m.lbs[vipA]; after.uid != other.uid || len(after.rules.Ports) != 0 {
					t.Fatal("competing user kept forwarding or lost ownership")
				}
				f.r.CheckAdmission = nil
			case "service":
				_ = f.step()
			case "claim":
				a = attemptClaim(t, f, a)
			}
			a = runClaim(t, f, a, 0)
			b = runClaim(t, f, b, 0)
			if a.Status.Result != "Invalidated" || b.Status.Result != "Invalidated" {
				t.Fatal("not invalidated when first observed", a.Status.Result, b.Status.Result)
			}
			m.lbs[vipA] = orig
			m.marks[vipA] = marks
			f.restart()
			for range 3 {
				a = attemptClaim(t, f, a)
				b = attemptClaim(t, f, b)
			}
			if a.Status.Result != "Invalidated" || b.Status.Result != "Invalidated" {
				t.Errorf("after restart with original snapshot: A=%s B=%s", a.Status.Result, b.Status.Result)
			}
		})
	}
}

func TestStaleMarkDoesNotHideCurrentMisdelivery(t *testing.T) {
	for _, key := range []string{"service", "degraded", "claim-control"} {
		t.Run(key, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := makeClaim(t, f, explicit("first", f.get()))
			m.marks[vipA][0].InvalidationPending = "Confirmed"
			c = runClaim(t, f, c, 1)
			if c.Status.Result != "Invalidated" {
				t.Fatal("first request not invalidated")
			}
			c.Generation++
			c.Spec.RequestID = "second"
			if e := f.k.Update(f.ctx, c); e != nil {
				t.Fatal(e)
			}
			c = runClaim(t, f, c, 3)
			if c.Status.Result != "Reserved" || m.marks[vipA][0].Generation != 2 {
				t.Fatal("second not confirmed")
			}
			correct := m.marks[vipA][0]
			m.marks[vipA][0].Generation = 1
			misroute(t, f, m)
			if key == "service" {
				_ = f.step()
			} else {
				if key == "degraded" {
					f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
				}
				c = attemptClaim(t, f, c)
			}
			if len(m.lbs[vipA].rules.Ports) != 0 {
				t.Fatal("listener not stopped")
			}
			f.r.CheckAdmission = nil
			c = attemptClaim(t, f, c)
			if c.Status.Result != "Invalidated" {
				t.Fatal("lost independent misdelivery evidence", c.Status.Result)
			}
			m.marks[vipA][0] = correct
			f.restart()
			for range 3 {
				c = attemptClaim(t, f, c)
			}
			if c.Status.Result != "Invalidated" {
				t.Errorf("after mark correction: %s/%s", c.Status.Result, c.Status.Protection.History)
			}
		})
	}
}

func TestKnownLegalSiblingSurvivesPartialInventory(t *testing.T) {
	for _, name := range []string{"partial-control", "whole", "failed-first", "owner-get-only"} {
		t.Run(name, func(t *testing.T) {
			whole := name != "partial-control"
			f, m := claimFixture(t)
			f.r.WatchNamespaces = []string{"apps", "otherns"}
			if name == "failed-first" {
				f.r.WatchNamespaces = []string{"otherns", "apps"}
			}
			f.edit(func(s *core.Service) {
				s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "udp", Protocol: "UDP", Port: 53, NodePort: 31053})
			})
			f.steps(5)
			tcp, udp := explicit("tcp", f.get()), explicit("udp", f.get())
			udp.Spec.Protocol = "UDP"
			udp.Spec.ServicePort = 53
			tcp = makeClaim(t, f, tcp)
			udp = makeClaim(t, f, udp)
			if tcp.Status.Result != "Reserved" || udp.Status.Result != "Reserved" {
				t.Fatal("fixture unavailable")
			}
			misroute(t, f, m)
			if whole {
				f.edit(func(s *core.Service) { s.Spec.LoadBalancerSourceRanges = []string{"192.0.2.0/24"} })
			}
			f.r.Reader = failedSecondNamespace{f.k}
			if name == "owner-get-only" {
				f.r.Reader = unavailableServiceInventory{f.k}
			}
			v, _ := f.r.view(f.ctx)
			inv, err := v.serviceInventory(f.ctx)
			snap, snapErr := m.ReadVIP(f.ctx, f.r.DeploymentUID, vipA)
			wantTCP := protection.Misdirected
			if name == "owner-get-only" {
				inv = []core.Service{*f.get()}
				wantTCP = protection.Uncertain
			}
			if err == nil || snapErr != nil || endpointImpact(udp, snap, inv) != protection.Legal || endpointImpact(tcp, snap, inv) != wantTCP {
				t.Fatal("expected legal UDP and misrouted TCP before stop")
			}
			_ = f.step()
			if whole != (len(m.lbs[vipA].rules.Ports) == 0) {
				t.Fatal("unexpected stop scope")
			}
			f.restart()
			if whole {
				f.edit(func(s *core.Service) { s.Spec.LoadBalancerSourceRanges = nil })
			}
			for range 5 {
				tcp = attemptClaim(t, f, tcp)
				udp = attemptClaim(t, f, udp)
				_ = f.step()
			}
			expected := "Invalidated"
			if name == "owner-get-only" {
				expected = "Unknown"
			}
			if tcp.Status.Result != expected || udp.Status.Result != "Reserved" || !hasEndpoint(udp, m.lbs[vipA].rules) {
				t.Errorf("after five healthy passes tcp=%s udp=%s marks=%v", tcp.Status.Result, udp.Status.Result, m.marks[vipA])
			}
		})
	}
}
