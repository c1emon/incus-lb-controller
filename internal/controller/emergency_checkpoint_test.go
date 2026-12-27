package controller

import (
	"context"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestStopAppendWhileServiceListFails(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
	f.r.Reader = unavailableServiceInventory{f.k}
	f.r.Client = failingBindingPatch{f.k}
	f.r.Store = uncertainCommit{m}
	if f.step() == nil || len(f.r.pendingStops) != 1 || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("missing uncheckpointed stop")
	}
	f.r.Client = f.k
	f.r.Store = m
	for range 4 {
		_ = f.step()
	}
	b, _ := f.r.loadBinding(f.get())
	if len(f.r.pendingStops) != 0 || b.PendingOperations[vipA.String()].EmergencyStop == nil {
		t.Fatal("stop was not checkpointed after recovery of PATCH")
	}
	f.restart()
	for range 4 {
		_ = f.step()
	}
	if !f.view().unresolved(vipA) || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Errorf("unresolved stop lost after restart, ports=%d", len(m.lbs[vipA].rules.Ports))
	}
}

func TestStopAppendWhileClaimListFails(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("holder", f.get()))
	v := f.view()
	snap, err := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
	if err != nil {
		t.Fatal(err)
	}
	stopped := snap.Clone()
	stopped.Rules = incus.Rules{}
	f.r.Client = &failFirstStatus{Client: f.k}
	f.r.Store = uncertainCommit{m}
	if v.emergency(f.ctx, snap, stopped, c) == nil || len(v.pendingStops) != 1 {
		t.Fatal("missing stop retry")
	}
	f.r.Client = f.k
	f.r.Store = m
	f.r.Reader = failedAPIList{f.k, false}
	if f.step() == nil {
		t.Fatal("incomplete inventory authorized normal processing")
	}
	live := runClaim(t, f, c, 0)
	if len(v.pendingStops) != 0 || live.Status.PendingOperations[vipA.String()].EmergencyStop == nil {
		t.Fatal("original Claim did not record stop")
	}
	b, err := f.r.loadBinding(f.get())
	if err != nil || len(b.PendingOperations) != 0 {
		t.Fatal("borrowed Service for Claim stop", err)
	}
}

func TestStopRetryFollowsOriginalClaimAcrossScopeChange(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("pre", f.get()))
	f.edit(func(s *core.Service) {
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
	})
	f.steps(5)
	misroute(t, f, m)
	f.r.Client = &failFirstStatus{Client: f.k}
	f.r.Store = uncertainCommit{m}
	f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	c = attemptClaim(t, f, c)
	if len(m.lbs[vipA].rules.Ports) != 0 || len(f.r.pendingStops) != 1 || len(c.Status.PendingOperations) != 0 {
		t.Fatal("expected stopped listener and failed Claim checkpoint")
	}
	f.r.Client = f.k
	f.r.Store = m
	f.r.CheckAdmission = nil
	c.Spec.VIP = "198.51.100.42"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if len(f.r.pendingStops) != 0 || c.Status.PendingOperations[vipA.String()].EmergencyStop == nil || c.Status.Reason != lbapi.ReasonOutsideDeployment {
		t.Fatal("target change lost old VIP stop evidence", c.Status)
	}
	f.restart()
	c.Spec.VIP = vipA.String()
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	for range 5 {
		c = attemptClaim(t, f, c)
		_ = f.step()
	}
	if len(m.lbs[vipA].rules.Ports) != 0 || c.Status.Result == "Reserved" || !f.view().unresolved(vipA) {
		t.Fatal("uncertain old VIP was reopened")
	}
}

type unreadablePatchResult struct {
	client.Client
	applied bool
}

func (k *unreadablePatchResult) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	if e := k.Client.Patch(ctx, obj, p, opts...); e != nil {
		return e
	}
	k.applied = true
	return context.DeadlineExceeded
}
func (k *unreadablePatchResult) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if k.applied {
		return context.DeadlineExceeded
	}
	return k.Client.Get(ctx, key, obj, opts...)
}

func TestStopAppendLosesResponseAndReadback(t *testing.T) {
	for _, restart := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
		k := &unreadablePatchResult{Client: f.k}
		f.r.Reader = unavailableServiceInventory{k}
		f.r.Client = k
		_ = f.step()
		b, err := f.r.loadBinding(f.get())
		if !k.applied || err != nil || b.PendingOperations[vipA.String()].EmergencyStop == nil || len(m.lbs[vipA].rules.Ports) != 0 {
			t.Fatal("expected a durable unacknowledged stop", err)
		}
		f.r.Reader = f.k
		f.r.Client = f.k
		if restart {
			f.restart()
		}
		for range 5 {
			_ = f.step()
		}
		if f.view().unresolved(vipA) != restart || (len(m.lbs[vipA].rules.Ports) == 0) != restart {
			t.Fatalf("stop proof did not match leadership term, restart=%t", restart)
		}
	}
}

type interleaveStopPatch struct {
	client.Client
	before func()
}

func (k *interleaveStopPatch) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	if k.before != nil {
		fn := k.before
		k.before = nil
		fn()
	}
	return k.Client.Patch(ctx, obj, p, opts...)
}
func TestConcurrentStopAppendSurvivesEarlierResponse(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
	old := f.view()
	snap, _ := m.ReadVIP(f.ctx, old.DeploymentUID, vipA)
	stopped := snap.Clone()
	stopped.Rules = incus.Rules{}
	saved := make(chan struct{})
	released := make(chan struct{})
	out := make(chan error)
	old.Store = observingStore{m, func(a, b incus.Snapshot) { close(saved); <-released }}
	f.restart()
	f.r.Client = &interleaveStopPatch{Client: f.k, before: func() {
		go func() { out <- old.emergency(f.ctx, snap, stopped, nil) }()
		<-saved
	}}
	f.r.Reader = unavailableServiceInventory{f.k}
	f.r.Store = uncertainCommit{f.store}
	err := f.step()
	b, _ := f.r.loadBinding(f.get())
	p := b.PendingOperations[vipA.String()].EmergencyStop
	close(released)
	oldErr := <-out
	if err == nil || oldErr == nil || p == nil || !p.Prior {
		t.Fatalf("missing concurrent revision, first=%v second=%v", oldErr, err)
	}
	b, _ = f.r.loadBinding(f.get())
	if e := b.PendingOperations[vipA.String()].EmergencyStop; e == nil || e.Revision != p.Revision {
		t.Fatal("old response cleared concurrent stop")
	}
	f.restart()
	for range 4 {
		_ = f.step()
	}
	if !f.view().unresolved(vipA) || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Errorf("unresolved stop lost after restart, ports=%d", len(m.lbs[vipA].rules.Ports))
	}
}
