package controller

import (
	"context"
	"net/netip"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
)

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
			c.Spec.Intent = "Release"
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

func TestOwnerLossWithMarkerBlocksTransfer(t *testing.T) {
	f, m := claimFixture(t)
	b := f.get()
	b.Name = "next"
	b.UID = "next"
	b.ResourceVersion = ""
	b.Spec.Ports[0].NodePort++
	f.steps(5)
	c := makeClaim(t, f, proposal("hold", f.get()))
	c.Spec.ServiceRef = proposal("next", b).Spec.ServiceRef
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	if c.Status.Reason != "WaitingForCurrentService" {
		t.Fatal(c.Status)
	}
	m.lbs[vipA] = storedLB{deploymentUID: f.r.DeploymentUID}
	if e := f.k.Create(f.ctx, b); e != nil {
		t.Fatal(e)
	}
	f.restart()
	f.req.Name = b.Name
	for range 5 {
		_ = f.step()
	}
	if m.lbs[vipA].uid != "" || hasIngress(f.get(), vipA) {
		t.Fatal("took over published VIP with missing owner")
	}
}

func TestMismatchedOwnerInvalidatesEvenWhenIdle(t *testing.T) {
	for _, mode := range []string{"idle", "other-protocol"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := makeClaim(t, f, explicit("protect", f.get()))
			o := m.lbs[vipA]
			o.uid = "other"
			if mode == "idle" {
				o.rules = incus.Rules{}
			} else {
				o.rules.Ports[0].Protocol = "udp"
			}
			m.lbs[vipA] = o
			f.restart()
			c = attemptClaim(t, f, c)
			if c.Status.Result != "Invalidated" {
				t.Fatal(c.Status)
			}
		})
	}
}

func TestReleasePendingSiblings(t *testing.T) {
	for _, event := range []string{"Confirmed", "Unverified"} {
		t.Run(event, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			claims := []*claim{makeClaim(t, f, explicit("one", f.get())), makeClaim(t, f, explicit("two", f.get()))}
			if e := f.k.Delete(f.ctx, f.get()); e != nil {
				t.Fatal(e)
			}
			f.steps(2)
			for i, c := range claims {
				m.marks[vipA][i].InvalidationPending = event
				c.Spec.Intent = "Release"
				c.Spec.RequestID = "release"
				c.Generation++
				if e := f.k.Update(f.ctx, c); e != nil {
					t.Fatal(e)
				}
				claims[i] = runClaim(t, f, c, 1)
			}
			f.restart()
			for i, c := range claims {
				c = attemptClaim(t, f, c)
				if !released(c) {
					t.Fatal("blocked by sibling", c.Status)
				}
				if i == 0 && (len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != "two" || m.marks[vipA][0].InvalidationPending != event) {
					t.Fatal("changed sibling")
				}
				f.restart()
			}
			if _, exists := m.lbs[vipA]; exists {
				t.Fatal("not retired")
			}
		})
	}
}

type lostCreation struct {
	*claimStore
	sent bool
}

func (m *lostCreation) Commit(ctx context.Context, old, next incus.Snapshot, uid string) error {
	if !old.Exists && old.VIP == vipA {
		m.sent = true
		return incus.ErrUncertain
	}
	return m.claimStore.Commit(ctx, old, next, uid)
}
func (m lostCreation) UnresolvedOperation(ip netip.Addr) string {
	if m.sent && ip == vipA {
		return "POST"
	}
	return ""
}

func (m lostCreation) Unresolved(ip netip.Addr) bool {
	return m.UnresolvedOperation(ip) != "" || m.claimStore.Unresolved(ip)
}

func TestClaimCheckpointSurvivesAddressChange(t *testing.T) {
	f, m := claimFixture(t)
	f.request(vipC)
	c := proposal("move", nil)
	c.Finalizers = []string{f.r.marker()}
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Client = cleanupStatusConflict{f.k}
	store := &lostCreation{claimStore: m}
	f.r.Store = store
	c = attemptClaim(t, f, c)
	if !store.sent || c.Status.Result != "" {
		t.Fatal("expected unrecorded POST")
	}
	c.Spec.VIP = vipB.String()
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Client = f.k
	c = attemptClaim(t, f, c)
	if c.Status.Message != unresolvedPrefix+vipA.String()+" POST" {
		t.Fatal("lost original evidence", c.Status)
	}
	f.restart()
	pass, e := f.r.view(f.ctx)
	if e != nil || !pass.unresolved(vipA) {
		t.Fatal("old address available", e)
	}
}

func TestExtraClaimDeleteRetriesCheckpoint(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("move", f.get()))
	m.lbs[vipB] = m.lbs[vipA]
	m.marks[vipB] = []incus.Mark{{UID: string(c.UID), Generation: 1}}
	if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	f.r.Store = &uncertainDelete{claimStore: m, ip: vipB}
	f.r.Client = cleanupStatusConflict{f.k}
	_ = attemptClaim(t, f, c)
	f.r.Client = f.k
	c = attemptClaim(t, f, c)
	if c.Status.Message != unresolvedPrefix+vipB.String()+" DELETE" || len(c.Finalizers) != 1 {
		t.Fatal("forgot extra VIP", c.Status)
	}
	f.restart()
	c = attemptClaim(t, f, c)
	if len(c.Finalizers) == 0 {
		t.Fatal("cleanup finished despite dispute")
	}
}

func TestRenewalRestoreDisputeSurvivesFailover(t *testing.T) {
	for _, statusUnavailable := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("protect", f.get()))
		delete(m.lbs, vipA)
		delete(m.marks, vipA)
		c = runClaim(t, f, c, 1)
		if c.Status.Result != "Invalidated" {
			t.Fatal(c.Status)
		}
		c.Spec.RequestID = "renew"
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		store := &lostCreation{claimStore: m}
		f.r.Store = store
		if statusUnavailable {
			f.r.Client = cleanupStatusConflict{f.k}
		}
		c = attemptClaim(t, f, c)
		if !store.sent {
			t.Fatal("missing POST")
		}
		if statusUnavailable {
			f.r.Client = f.k
			c = attemptClaim(t, f, c)
		}
		if c.Status.Message != unresolvedPrefix+vipA.String()+" POST" || c.Status.Result != "Invalidated" || c.Status.RequestID != "one" {
			t.Fatal("lost renewal dispute or previous invalidation", c.Status)
		}
		f.restart()
		c.Spec.Intent = "Release"
		c.Spec.RequestID = "release"
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			c = attemptClaim(t, f, c)
		}
		if !sameRound(c) || c.Status.Result != "Unknown" || c.Status.Reason != "ReleaseUnverified" ||
			c.Status.Message != unresolvedPrefix+vipA.String()+" POST" {
			t.Fatal("unverified release", c.Status)
		}
	}
}
