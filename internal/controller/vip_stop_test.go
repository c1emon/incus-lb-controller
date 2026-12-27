package controller

import (
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestPartialStopDuringServiceListFailure(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.Ports = []corev1.ServicePort{
			{Name: "tcp", Protocol: corev1.ProtocolTCP, Port: 443, NodePort: 31443},
			{Name: "udp", Protocol: corev1.ProtocolUDP, Port: 443, NodePort: 31444},
		}
	})
	f.steps(5)
	tcp, udp := explicit("tcp", f.get()), explicit("udp", f.get())
	tcp.Spec.ServicePort, udp.Spec.ServicePort = 443, 443
	udp.Spec.Protocol = lbapi.ProtocolUDP
	tcp, udp = makeClaim(t, f, tcp), makeClaim(t, f, udp)
	if tcp.Status.Result != lbapi.ResultReserved || udp.Status.Result != lbapi.ResultReserved {
		t.Fatal(tcp.Status, udp.Status)
	}
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort++ })
	r := f.view()
	f.r.Reader = unavailableServiceInventory{f.r.Reader}
	for pass := range 2 {
		// The second pass handles the pending TCP event while LIST is still down.
		_ = r.reserve(f.ctx, tcp)
		tcp = runClaim(t, f, tcp, 0)
		if ports := m.lbs[vipA].rules.Ports; len(ports) != 1 || ports[0].Protocol != "udp" {
			t.Fatalf("pass %d: expected only UDP, got %v", pass, ports)
		}
		if len(m.marks[vipA]) != 2 {
			t.Fatal("lost protection")
		}
		for _, mark := range m.marks[vipA] {
			if mark.UID == "tcp" && mark.InvalidationPending != "Unverified" || mark.UID == "udp" && mark.InvalidationPending != "" {
				t.Errorf("pass %d: wrong stop attribution %+v", pass, mark)
			}
		}
	}
	f.restart()
	if udp = runClaim(t, f, udp, 2); udp.Status.Result != lbapi.ResultReserved {
		t.Fatal(udp.Status)
	}
}

func TestStopEvidenceSurvivesFailover(t *testing.T) {
	for _, offline := range []bool{true, false} {
		name := "confirmed"
		if offline {
			name = "unattributed"
		}
		t.Run(name, func(t *testing.T) {
			f, m := claimFixture(t)
			f.edit(func(s *corev1.Service) {
				s.Spec.Ports = []corev1.ServicePort{
					{Name: "tcp", Protocol: corev1.ProtocolTCP, Port: 443, NodePort: 31443},
					{Name: "udp", Protocol: corev1.ProtocolUDP, Port: 443, NodePort: 31444},
				}
			})
			f.steps(5)
			claims := make([]*claim, 3)
			for i, n := range []string{"first", "second", "udp"} {
				c := explicit(n, f.get())
				c.Spec.ServicePort = 443
				if i == 2 {
					c.Spec.Protocol = lbapi.ProtocolUDP
				}
				claims[i] = makeClaim(t, f, c)
				if claims[i].Status.Result != "Reserved" {
					t.Fatal(claims[i].Status)
				}
			}
			replacement := &corev1.Service{}
			replacement.Name = "other"
			replacement.Namespace = f.get().Namespace
			replacement.UID = "other-uid"
			replacement.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
			replacement.Spec.Ports = []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 8443, NodePort: 32443}}
			if e := f.k.Create(f.ctx, replacement); e != nil {
				t.Fatal(e)
			}
			obj := m.lbs[vipA]
			for i, b := range obj.rules.Backends {
				if b.TargetPort == "31443" {
					obj.rules.Backends[i].TargetPort = "32443"
				}
			}
			m.lbs[vipA] = obj
			r, e := f.r.view(f.ctx)
			if e != nil {
				t.Fatal(e)
			}
			if offline {
				r.claims = nil
			}
			if e := r.prune(f.ctx, f.get()); e != nil {
				t.Fatal(e)
			}
			if len(m.lbs[vipA].rules.Ports) != 1 || m.lbs[vipA].rules.Ports[0].Protocol != "udp" {
				t.Fatal("failed to retire TCP only")
			}
			for _, mark := range m.marks[vipA] {
				want := "Confirmed"
				if mark.UID == "udp" {
					want = ""
				}
				if offline {
					want = "Unverified"
				}
				if mark.InvalidationPending != want {
					t.Fatal("lost stop evidence", mark)
				}
			}
			f.restart()
			if offline {
				for _, c := range claims {
					for range 2 {
						c = attemptClaim(t, f, c)
					}
					if c.Status.Result != "Unknown" {
						t.Fatal(c.Status)
					}
				}
				return
			}
			f.r.Client = lostClaimResponse{f.k}
			a := runClaim(t, f, claims[0], 1)
			if a.Status.Result != "Invalidated" {
				t.Fatal(a.Status)
			}
			a.Spec.RequestID = "retry"
			a.Generation++
			if e := f.k.Update(f.ctx, a); e != nil {
				t.Fatal(e)
			}
			// An outage before cleanup must not erase the receipt needed
			// to acknowledge the old generation.
			f.r.Store = failedVIPRead{m}
			a = attemptClaim(t, f, a)
			if a.Status.Result != "Invalidated" || a.Status.RequestID != "one" {
				t.Errorf("lost old invalidation before acknowledgment: %v", a.Status)
			}
			f.r.Store = m
			f.r.Client = cleanupStatusConflict{f.k}
			b := attemptClaim(t, f, claims[1])
			if b.Status.Result != "Reserved" {
				t.Fatal("failed status persisted")
			}
			f.restart()
			f.r.Client = f.k
			a = attemptClaim(t, f, a)
			if a.Status.RequestID == "retry" && a.Status.Result == "Invalidated" {
				t.Fatal("old event reached new request")
			}
			b = runClaim(t, f, b, 2)
			udp := runClaim(t, f, claims[2], 2)
			if b.Status.Result != "Invalidated" || udp.Status.Result != "Reserved" {
				t.Fatal(b.Status, udp.Status)
			}
			for _, mark := range m.marks[vipA] {
				if mark.InvalidationPending != "" {
					t.Fatal("unacknowledged event", mark)
				}
			}
		})
	}
}

func TestOrphanForwardingOnReservedAddress(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("orphan", f.get()))
	rules := m.lbs[vipA].rules
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(3)
	obj := m.lbs[vipA]
	obj.rules = rules
	m.lbs[vipA] = obj
	misroute(t, f, m)
	f.restart()
	_, _ = f.r.Reconcile(f.ctx, ctrl.Request{})
	if !incus.EqualRules(m.lbs[vipA].rules, incus.Rules{}) || m.marks[vipA][0].InvalidationPending != "Confirmed" {
		t.Fatal("unexpected forwarding left on unbound VIP")
	}
	c = runClaim(t, f, c, 2)
	if c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
}

func TestSameEndpointEvidenceAcrossEntries(t *testing.T) {
	for _, entry := range []string{"foreground", "sweep", "restart"} {
		t.Run(entry, func(t *testing.T) {
			f, m := claimFixture(t)
			f.edit(func(s *corev1.Service) {
				s.Spec.Ports = []corev1.ServicePort{
					{Name: "tcp", Protocol: corev1.ProtocolTCP, Port: 443, NodePort: 31443},
					{Name: "udp", Protocol: corev1.ProtocolUDP, Port: 443, NodePort: 31444},
				}
			})
			f.steps(5)
			if len(m.lbs[vipA].rules.Ports) != 2 {
				t.Fatal("missing baseline listeners")
			}
			f.edit(func(s *corev1.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
			if entry == "restart" {
				f.restart()
			}
			v := f.view()
			f.r.Reader = unavailableServiceInventory{f.r.Reader}
			var err error
			if entry == "foreground" {
				err = v.prune(f.ctx, f.get())
			} else {
				err = v.shrink(f.ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			ports := m.lbs[vipA].rules.Ports
			if len(ports) != 1 || ports[0].Protocol != "udp" {
				t.Fatalf("ports: %v", ports)
			}
		})
	}
}

func TestWholeStopDoesNotInvalidateLegalSibling(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.Ports = []corev1.ServicePort{
			{Name: "tcp", Protocol: corev1.ProtocolTCP, Port: 443, NodePort: 31443},
			{Name: "udp", Protocol: corev1.ProtocolUDP, Port: 443, NodePort: 31444},
		}
	})
	f.steps(5)
	tcp, udp := explicit("tcp", f.get()), explicit("udp", f.get())
	tcp.Spec.ServicePort, udp.Spec.ServicePort, udp.Spec.Protocol = 443, 443, "UDP"
	tcp = makeClaim(t, f, tcp)
	udp = makeClaim(t, f, udp)
	m.blocked = vipA
	v := f.view()
	if err := v.prune(f.ctx, f.get()); err != nil || len(m.lbs[vipA].rules.Ports) != 2 {
		t.Fatal("dispute alone stopped listeners", err)
	}
	misroute(t, f, m)
	v = f.view()
	if err := v.prune(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	if len(m.lbs[vipA].rules.Ports) != 0 || len(m.lbs[vipA].rules.Backends) != 0 || len(m.marks[vipA]) != 2 {
		t.Fatal("incomplete stop")
	}
	for _, mark := range m.marks[vipA] {
		if mark.UID == "tcp" && mark.InvalidationPending != "Confirmed" || mark.UID == "udp" && mark.InvalidationPending != "" {
			t.Fatal("incorrect attribution", mark)
		}
	}
	f.restart()
	tcp = attemptClaim(t, f, tcp)
	udp = attemptClaim(t, f, udp)
	if tcp.Status.Result != "Invalidated" || udp.Status.Result != "Reserved" {
		t.Fatal(tcp.Status, udp.Status)
	}
}
