package controller

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type failedFirstVerification struct{ failedVIPRead }

func (failedFirstVerification) ClaimVIPs(context.Context, string, string) (map[netip.Addr]int64, error) {
	return nil, context.DeadlineExceeded
}

func TestFirstReserveRetriesAfterPointAndInventoryFailure(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := explicit("first", f.get())
	if err := f.k.Create(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.r.Store = failedFirstVerification{failedVIPRead{m}}
	c = attemptClaim(t, f, c)
	if !c.Status.Equal(receipt{}) {
		t.Fatal("invented confirmation history", c.Status)
	}
	f.restart()
	if c = runClaim(t, f, c, 3); c.Status.Result != lbapi.ResultReserved {
		t.Fatal(c.Status)
	}
}

type unavailableServiceInventory struct{ client.Reader }

func (r unavailableServiceInventory) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.ServiceList); ok {
		return context.DeadlineExceeded
	}
	return r.Reader.List(ctx, list, opts...)
}

func TestServiceListFailureAfterClaimView(t *testing.T) {
	for _, disputed := range []bool{false, true} {
		for _, changed := range []bool{false, true} {
			f, m := claimFixture(t)
			f.steps(5)
			c := makeClaim(t, f, explicit("endpoint", f.get()))
			if c.Status.Result != lbapi.ResultReserved || len(m.lbs[vipA].rules.Ports) == 0 {
				t.Fatal("missing protected listener")
			}
			if changed {
				f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort++ })
			}
			if disputed {
				m.blocked = vipA
			}
			r := f.view()
			f.r.Reader = unavailableServiceInventory{f.r.Reader}
			err := r.reserve(f.ctx, c)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("lost inventory failure: %v", err)
			}
			if stopped := len(m.lbs[vipA].rules.Ports) == 0; stopped != changed {
				t.Fatalf("changed=%t, stopped=%t", changed, stopped)
			}
			if !changed {
				c = runClaim(t, f, c, 0)
				if c.Status.Reason != lbapi.ReasonPreviouslyReserved || m.marks[vipA][0].InvalidationPending != "" {
					t.Fatal("misclassified healthy listener", c.Status)
				}
				f.restart()
				if c = runClaim(t, f, c, 2); c.Status.Result != lbapi.ResultReserved {
					t.Fatal(c.Status)
				}
			}
		}
	}
}

func TestCrossFamilyMarkBlocksRecoveryAndDeletion(t *testing.T) {
	f, m := claimFixture(t)
	f.request(vipC)
	c := makeClaim(t, f, proposal("ordinary", nil))
	m.lbs[vip6] = storedLB{deploymentUID: f.r.DeploymentUID}
	m.marks[vip6] = []incus.Mark{{UID: string(c.UID), Generation: 1}}
	c.Generation++
	c.Spec.VIP = vipB.String()
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c.Status = receipt{}
	if err := f.k.Status().Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.restart()
	c = attemptClaim(t, f, c)
	if refers(c, vip6) {
		t.Error("accepted an impossible previous address", c.Status)
	}
	if err := f.k.Delete(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	c = attemptClaim(t, f, c)
	if len(c.Finalizers) != 1 || len(m.marks[vipA]) != 1 || len(m.marks[vip6]) != 1 {
		t.Fatal("modified reservations despite conflicting evidence")
	}
}

func TestProtectionHistoryOnFailover(t *testing.T) {
	for _, mode := range []string{"PreviouslyReserved", "ReserveUnverified", "ReserveHistoryUnknown"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := explicit("endpoint", f.get())
			if mode == "ReserveUnverified" {
				// Explicitly establish that this round has never been confirmed.
				f.edit(func(s *corev1.Service) { s.Spec.Ports[0].Port = 81 })
				c = makeClaim(t, f, c)
				if c.Status.Result != "Rejected" {
					t.Fatal(c.Status)
				}
				f.edit(func(s *corev1.Service) { s.Spec.Ports[0].Port = 80 })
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
			m = f.r.Store.(*testLBStore)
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

type disappearingLB struct {
	*testLBStore
	seen bool
}

func (m *disappearingLB) ReadVIP(ctx context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	snap, e := m.testLBStore.ReadVIP(ctx, dep, ip)
	if !m.seen && ip == vipA {
		m.seen = true
		delete(m.marks, ip)
		delete(m.lbs, ip)
	}
	return snap, e
}

func TestOrdinaryRepairChecksActualCreateSnapshot(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	o := makeClaim(t, f, proposal("admin", f.get()))
	ext := makeClaim(t, f, explicit("endpoint", f.get()))
	f.r.Store = &disappearingLB{testLBStore: m}
	o = attemptClaim(t, f, o)
	if _, ok := m.lbs[vipA]; ok && runClaim(t, f, ext, 0).Status.Result != "Invalidated" {
		t.Fatal("recreated before invalidation")
	}
	f.r.Client = cleanupStatusConflict{f.k}
	_ = attemptClaim(t, f, o)
	if _, ok := m.lbs[vipA]; ok && runClaim(t, f, ext, 0).Status.Result != "Invalidated" {
		t.Fatal("status conflict masked interruption")
	}
	f.restart()
	for range 3 {
		o = attemptClaim(t, f, o)
		ext = attemptClaim(t, f, ext)
	}
	if ext.Status.Result != "Invalidated" || o.Status.Result != "Reserved" {
		t.Fatal(o.Status, ext.Status)
	}
}

func TestMisdeletedProtectionRebuildsOriginalHold(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("hold", f.get()))
	original := m.marks[vipA][0]
	if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	delete(m.lbs, vipA)
	delete(m.marks, vipA)
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Invalidated" || len(m.marks[vipA]) != 1 || m.marks[vipA][0] != original || m.lbs[vipA].uid != "" {
		t.Fatal("missing previous reservation", c.Status, m.marks)
	}
}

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
			if mode == "lost-marker" && requestFacts(c).Derive().History != protection.Unknown {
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

func TestRenewalKeepsExclusionUntilRelease(t *testing.T) {
	for _, owner := range []bool{false, true} {
		t.Run(map[bool]string{false: "owner-gone", true: "owner-still-current"}[owner], func(t *testing.T) {
			f, m := claimFixture(t)
			replacement := f.get()
			f.steps(5)
			c := makeClaim(t, f, explicit("protect", f.get()))
			if !owner {
				if e := f.k.Delete(f.ctx, f.get()); e != nil {
					t.Fatal(e)
				}
				f.steps(2)
			}
			delete(m.lbs, vipA)
			delete(m.marks, vipA)
			c = runClaim(t, f, c, 1)
			if c.Status.Result != "Invalidated" {
				t.Fatal(c.Status)
			}
			c.Spec.RequestID = "renew"
			c.Generation++
			if e := f.k.Update(f.ctx, c); e != nil {
				t.Fatal(e)
			}
			c = attemptClaim(t, f, c)
			f.restart()
			for range 3 {
				c = attemptClaim(t, f, c)
				if c.Status.Result == "Reserved" {
					t.Fatal("new request confirmed without allocation")
				}
			}
			if !owner {
				replacement.ResourceVersion = ""
				replacement.UID = "new"
				if e := f.k.Create(f.ctx, replacement); e != nil {
					t.Fatal(e)
				}
			}
			for range 7 {
				_ = f.step()
				c = attemptClaim(t, f, c)
				if !owner && (m.lbs[vipA].uid != "" || hasIngress(f.get(), vipA) || c.Status.Result == "Reserved") {
					t.Fatal("renewal discarded original exclusion", c.Status)
				}
			}
			if owner {
				if c.Status.Result != "Reserved" || c.Status.RequestID != "renew" || !confirmedPublication(f.get(), vipA) {
					t.Fatal("current owner cannot recover", c.Status)
				}
				return
			}
			if c.Status.Result != "Rejected" || len(m.marks[vipA]) != 1 {
				t.Fatal("failed verification lost old hold", c.Status)
			}
			c.Spec.Intent = lbapi.IntentRelease
			c.Spec.RequestID = "done"
			c.Generation++
			if e := f.k.Update(f.ctx, c); e != nil {
				t.Fatal(e)
			}
			if !released(runClaim(t, f, c, 3)) {
				t.Fatal("release blocked")
			}
			f.steps(5)
			f.status(true, vipA)
		})
	}
}

func TestMisdeletedReserveUsesOriginalGeneration(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("misdeleted", f.get()))
	original := c.Status
	if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	if c.Status.Result != "Reserved" || c.Status.ObservedGeneration != c.Generation || c.Status.LastTransitionTime != original.LastTransitionTime || m.marks[vipA][0].Generation != original.ObservedGeneration {
		t.Fatal(c.Status)
	}
}

func TestReusedRequestIDNeedsFreshQualification(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := explicit("round", f.get())
	c.Spec.RequestID = "A"
	c = makeClaim(t, f, c)
	for _, id := range []string{"B", "A"} {
		if c.Status.Result != "Reserved" || c.Status.Protection.Generation != c.Generation {
			t.Fatal("missing confirmation", c.Status)
		}
		m.marks[vipA][0].InvalidationPending = "Confirmed"
		c = runClaim(t, f, c, 1)
		if c.Status.Result != "Invalidated" || c.Status.Protection.History != "Invalidated" {
			t.Fatal("not invalidated", c.Status)
		}
		c.Spec.RequestID = id
		c.Generation++
		if e := f.k.Update(f.ctx, c); e != nil {
			t.Fatal(e)
		}
		f.restart()
		c = runClaim(t, f, c, 2)
		if c.Status.Result != "Pending" || c.Status.Protection.Generation != c.Generation || c.Status.Protection.History != "Unconfirmed" || m.marks[vipA][0].InvalidationPending != "" {
			t.Fatal("inherited evidence", c.Status)
		}
		if id == "A" {
			f.edit(func(s *corev1.Service) { s.Spec.Ports[0].Port = 81 })
		}
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result == "Reserved" || c.Status.Protection.Effective != 0 || c.Status.Protection.Generation != 3 || m.marks[vipA][0].Generation != 2 {
		t.Fatal("reused A inherited authority", c.Status)
	}
}
