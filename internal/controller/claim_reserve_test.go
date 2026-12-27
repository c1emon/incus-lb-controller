package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
)

func TestNewClaimsAndServicesCompete(t *testing.T) {
	f, m := claimFixture(t)
	s := f.get()
	r, e := f.r.view(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	snap, _ := m.ReadVIP(f.ctx, "deployment", vipA)
	a, b := proposal("named", s), proposal("sealed", nil)
	cs := claimSet{a.Name: a, b.Name: b}
	for _, c := range []*claim{b, a, b} {
		if !errors.Is(r.access(f.ctx, snap, cs, nil, c), incus.ErrConflict) {
			t.Fatal("chose winner")
		}
	}
	delete(cs, b.Name)
	if e := r.access(f.ctx, snap, cs, nil, a); e != nil {
		t.Fatal(e)
	}
	if e := r.access(f.ctx, snap, cs, s, nil); e == nil {
		t.Fatal("opened before reservation")
	}
	a.Spec.RequireAllocated = true
	if e := r.access(f.ctx, snap, cs, s, nil); e != nil {
		t.Fatal(e)
	}
}

func TestDeletingRejectedReserveDoesNotCompete(t *testing.T) {
	f, m := claimFixture(t)
	c := explicit("endpoint", f.get())
	c.Spec.ServiceRef.Name = "absent"
	c = makeClaim(t, f, c)
	if c.Status.Result != lbapi.ResultRejected {
		t.Fatal(c.Status)
	}
	if err := f.k.Delete(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Reason != lbapi.ReasonDeleting || len(m.marks[vipA]) != 0 {
		t.Fatal(c.Status)
	}
	r := f.view()
	snap, err := m.ReadVIP(f.ctx, f.r.DeploymentUID, vipA)
	if err != nil {
		t.Fatal(err)
	}
	unknown := c.DeepCopy()
	unknown.Status.Result, unknown.Status.Reason = lbapi.ResultUnknown, lbapi.ReasonReserveHistoryUnknown
	if err := r.access(f.ctx, snap, claimSet{c.Name: unknown}, f.get(), nil); !errors.Is(err, incus.ErrConflict) {
		t.Fatal("deletion with unknown history must still block allocation", err)
	}
	f.steps(5)
	f.status(true, vipA)
}

func TestSourceErrorNamesActualAnnotation(t *testing.T) {
	f, _ := claimFixture(t)
	s := f.get()
	key, ref := lbapi.VIP4Annotation, lbapi.VIP4ClaimAnnotation
	s.Annotations[ref] = "entry"
	_, err := RequestedVIPs(s, f.r.Allowed)
	if err == nil || !strings.Contains(err.Error(), key+" ") || !strings.Contains(err.Error(), ref) {
		t.Fatal("expected both source keys", err)
	}
	delete(s.Annotations, key)
	for _, cs := range []claimSet{nil, {"entry": proposal("entry", s)}} {
		if cs != nil {
			cs["entry"].Spec.VIP = vip6.String()
		}
		_, err := cs.resolve(s, f.r.Allowed)
		if err == nil || !strings.Contains(err.Error(), ref) || strings.Contains(err.Error(), key+":") {
			t.Fatal("expected Claim annotation", err)
		}
	}
	s.Annotations[ref] = strings.Repeat("a", 40*1024)
	if _, err := RequestedVIPs(s, f.r.Allowed); err == nil || len(err.Error()) > 1024 || !strings.Contains(err.Error(), ref) {
		t.Fatal("invalid reference must produce a bounded diagnostic")
	}
}

func TestOneFamilyAndStaleMapping(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6ClaimAnnotation] = "missing"
	})
	f.steps(5)
	f.restart()
	m = f.r.Store.(*testLBStore)
	f.steps(2)
	f.status(false, vipA)
	if len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("healthy family did not open")
	}
	m.subnetErr = context.DeadlineExceeded
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort++ })
	if f.step() == nil || len(m.lbs[vipA].rules.Ports) != 0 || len(m.lbs[vipA].rules.Backends) != 0 {
		t.Fatal("stale mapping")
	}
}

func TestFirstVerification(t *testing.T) {
	for _, mode := range []string{"no-backend", "exit", "removed", "endpoint", "candidate", "ingress"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.r.Selector = map[string]string{"missing": "yes"}
			f.steps(5)
			c := explicit("check", f.get())
			expected := "Reserved"
			switch mode {
			case "exit", "removed":
				expected = "Rejected"
				m.after = func() {
					f.edit(func(s *corev1.Service) {
						if mode == "exit" {
							s.Spec.Type = corev1.ServiceTypeClusterIP
						} else {
							s.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv6Protocol}
						}
					})
				}
			case "endpoint":
				c.Spec.ServicePort++
				expected = "Rejected"
			case "candidate":
				f.request(vipB)
				f.steps(2)
				c.Spec.VIP = vipB.String()
				expected = "Pending"
			case "ingress":
				f.edit(func(s *corev1.Service) { s.Finalizers = nil; delete(s.Annotations, lbapi.BindingAnnotation) })
				expected = "Unknown"
			}
			if e := f.k.Create(f.ctx, c); e != nil {
				t.Fatal(e)
			}
			c = attemptClaim(t, f, c)
			if c.Status.Reason == "CheckingRequest" {
				c = attemptClaim(t, f, c)
			}
			if c.Status.Result != expected {
				t.Fatal(c.Status)
			}
		})
	}
}

func TestFirstReserveStatusConflictAfterCommit(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := explicit("receipt", f.get())
	if err := f.k.Create(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Reason != "CheckingRequest" || len(m.marks[vipA]) != 0 {
		t.Fatal(c.Status)
	}
	m.after = func() {
		other := runClaim(t, f, c, 0)
		other.Labels = map[string]string{"label": "new"}
		if e := f.k.Update(f.ctx, other); e != nil {
			t.Fatal(e)
		}
	}
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Pending" || len(m.marks[vipA]) != 1 {
		t.Fatal("missed conflict", c.Status)
	}
	f.restart()
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Reserved" {
		t.Fatal(c.Status)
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
