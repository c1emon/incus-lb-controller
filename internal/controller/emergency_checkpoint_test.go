package controller

import (
	"context"
	"testing"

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
