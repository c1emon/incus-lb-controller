package controller

import (
	"context"
	"net/netip"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type failedVIPRead struct{ *claimStore }

func (m failedVIPRead) ReadVIP(context.Context, string, netip.Addr) (incus.Snapshot, error) {
	return incus.Snapshot{}, context.DeadlineExceeded
}
func attemptClaim(t *testing.T, f *reconcileFixture, c *claim) *claim {
	t.Helper()
	_, _ = f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: c.Name}})
	return runClaim(t, f, c, 0)
}

func TestProtectionHistoryOnFailover(t *testing.T) {
	for _, mode := range []string{"PreviouslyReserved", "ReserveUnverified", "ReserveHistoryUnknown"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := explicit("endpoint", f.get())
			if mode == "ReserveUnverified" {
				// Explicitly establish that this round has never been confirmed.
				f.edit(func(s *core.Service) { s.Spec.Ports[0].Port = 81 })
				c = makeClaim(t, f, c)
				if c.Status.Result != "Rejected" {
					t.Fatal(c.Status)
				}
				f.edit(func(s *core.Service) { s.Spec.Ports[0].Port = 80 })
			} else {
				c = makeClaim(t, f, c)
				if c.Status.Result != "Reserved" {
					t.Fatal(c.Status)
				}
				if mode == "ReserveHistoryUnknown" {
					// The protection was interrupted and rebuilt. The identical marker
					// alone does not show that the original request may succeed.
					delete(m.lbs, vipA)
					delete(m.marks, vipA)
					c = runClaim(t, f, c, 3)
					if c.Status.Result != "Invalidated" || len(m.marks[vipA]) != 1 {
						t.Fatal(c.Status)
					}
					c.Status = receipt{}
					if e := f.k.Status().Update(f.ctx, c); e != nil {
						t.Fatal(e)
					}
				}
			}
			f.r.Store = failedVIPRead{m}
			c = attemptClaim(t, f, c)
			if c.Status.Result != "Unknown" || c.Status.Reason != mode {
				t.Errorf("outage: %v", c.Status)
			}
			f.restart()
			m = f.r.Store.(*claimStore)
			if mode == "PreviouslyReserved" {
				if e := f.k.Delete(f.ctx, f.get()); e != nil {
					t.Fatal(e)
				}
				f.steps(4)
			}
			for range 3 {
				c = attemptClaim(t, f, c)
			}
			if mode == "ReserveHistoryUnknown" {
				if c.Status.Result != "Unknown" || c.Status.Reason != mode {
					t.Fatal("lost history was re-confirmed", c.Status)
				}
			} else if c.Status.Result != "Reserved" {
				t.Fatal(c.Status)
			}
		})
	}
}

func TestOrdinaryRepairDoesNotMaskInterruption(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	ordinary := makeClaim(t, f, proposal("admin", f.get()))
	ext := makeClaim(t, f, explicit("endpoint", f.get()))
	if ext.Status.Result != "Reserved" || ordinary.Status.Result != "Reserved" {
		t.Fatal(ext.Status, ordinary.Status)
	}
	delete(m.lbs, vipA)
	delete(m.marks, vipA)
	f.restart()
	ordinary = attemptClaim(t, f, ordinary)
	ext = runClaim(t, f, ext, 0)
	if _, exists := m.lbs[vipA]; exists && ext.Status.Result != "Invalidated" {
		t.Fatal("ordinary repair erased interruption", ordinary.Status, ext.Status)
	}
	for range 4 {
		ext = attemptClaim(t, f, ext)
		ordinary = attemptClaim(t, f, ordinary)
	}
	if ext.Status.Result != "Invalidated" || ordinary.Status.Result != "Reserved" {
		t.Fatal(ext.Status, ordinary.Status)
	}
}

type lostClaimResponse struct{ client.Client }

func (c lostClaimResponse) Status() client.SubResourceWriter { return missingAck{c.Client.Status()} }

type missingAck struct{ client.SubResourceWriter }

func (w missingAck) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if e := w.SubResourceWriter.Update(ctx, obj, opts...); e != nil {
		return e
	}
	return context.DeadlineExceeded
}

func TestReleaseCheckpointsAndLostResponses(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	other := makeClaim(t, f, explicit("sibling", f.get()))
	if c.Status.Result != "Reserved" || other.Status.Result != "Reserved" {
		t.Fatal(c.Status, other.Status)
	}
	c.Spec.Intent = "Release"
	c.Spec.RequestID = "release"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Client = cleanupStatusConflict{f.k}
	c = attemptClaim(t, f, c)
	if len(m.marks[vipA]) != 2 || c.Status.Reason == "ReleaseInProgress" {
		t.Fatal("cleanup without progress")
	}
	f.r.Client = lostClaimResponse{f.k}
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Pending" || c.Status.Reason != "ReleaseInProgress" || len(m.marks[vipA]) != 2 {
		t.Fatal("progress", c.Status)
	}
	f.restart()
	m = f.r.Store.(*claimStore)
	m.blocked = vipA
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" || c.Status.Reason != "ReleaseInProgress" || len(m.marks[vipA]) != 2 {
		t.Fatal(c.Status)
	}
	m.blocked = netip.Addr{}
	f.r.Client = cleanupStatusConflict{f.k}
	c = attemptClaim(t, f, c)
	if c.Status.Result == "Released" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != string(other.UID) {
		t.Fatal("partial cleanup", c.Status)
	}
	f.restart()
	m = f.r.Store.(*claimStore)
	f.r.Client = lostClaimResponse{f.k}
	m.after = func() { t.Fatal("repeated cleanup after durable removal") }
	c = runClaim(t, f, c, 3)
	if !released(c) || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal(c.Status)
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
			f.edit(func(s *core.Service) {
				s.Spec.Ports = []core.ServicePort{
					{Name: "tcp", Protocol: core.ProtocolTCP, Port: 443, NodePort: 31443},
					{Name: "udp", Protocol: core.ProtocolUDP, Port: 443, NodePort: 31444},
				}
			})
			f.steps(5)
			claims := make([]*claim, 3)
			for i, n := range []string{"first", "second", "udp"} {
				c := explicit(n, f.get())
				c.Spec.ServicePort = 443
				if i == 2 {
					c.Spec.Protocol = "UDP"
				}
				claims[i] = makeClaim(t, f, c)
				if claims[i].Status.Result != "Reserved" {
					t.Fatal(claims[i].Status)
				}
			}
			replacement := &core.Service{}
			replacement.Name = "other"
			replacement.Namespace = f.get().Namespace
			replacement.UID = "other-uid"
			replacement.Spec.IPFamilies = []core.IPFamily{core.IPv4Protocol}
			replacement.Spec.Ports = []core.ServicePort{{Protocol: core.ProtocolTCP, Port: 8443, NodePort: 32443}}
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

func TestEarlyReleaseAndStatusLoss(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := explicit("waiting", f.get())
	c.Spec.ServicePort = 443
	c = makeClaim(t, f, c)
	if c.Status.Result != "Rejected" {
		t.Fatal(c.Status)
	}
	c.Spec.Intent = "Release"
	c.Spec.RequestID = "cancel"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Pending" || c.Status.RequestID != "cancel" {
		t.Fatal(c.Status)
	}
	f.restart()
	c = runClaim(t, f, c, 2)
	if !released(c) || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal(c.Status)
	}
	c.Status = receipt{}
	if e := f.k.Status().Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Unknown" {
		t.Fatal("invented release progress", c.Status)
	}
}
