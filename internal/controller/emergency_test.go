package controller

import (
	"context"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
)

// Low-level checkpoint tests supply an explicit full shutdown.
func (r *reconcileView) emergency(ctx context.Context, old, n incus.Snapshot, c *claim) error {
	return r.executeEmergency(ctx, old, &stopPlan{next: n}, c)
}

func TestIndependentEmergencyBatch(t *testing.T) {
	f, _ := claimFixture(t)
	f.steps(5)
	r := f.view()
	s, err := r.subject(f.ctx, nil, r.serviceOwner(f.get()), vipA)
	if err != nil {
		t.Fatal(err)
	}
	s, err = r.prepare(f.ctx, s, vipA, lbapi.Operation{ID: "regular", Phase: "Prepared", SourceVersion: s.object().GetResourceVersion()})
	if err != nil {
		t.Fatal(err)
	}
	s, err = r.advance(f.ctx, s, vipA, "regular", "Prepared", "Dispatching", "")
	if err != nil {
		t.Fatal(err)
	}
	first := appendStop(nil)
	one, err := r.saveStop(f.ctx, s, vipA, first, false)
	if err != nil {
		t.Fatal(err)
	}
	second := appendStop(&first)
	two, err := r.saveStop(f.ctx, one, vipA, second, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.saveStop(f.ctx, one, vipA, first, true); err == nil {
		t.Fatal("stale version cleared new batch")
	}
	if _, err = r.saveStop(f.ctx, two, vipA, second, true); err == nil {
		t.Fatal("one response cleared multiple attempts")
	}
	two, err = r.advance(f.ctx, two, vipA, "regular", "Dispatching", "Settled", incus.Succeeded)
	if err != nil {
		t.Fatal(err)
	}
	clean, err := r.advance(f.ctx, two, vipA, "regular", "Settled", "", "")
	if err != nil {
		t.Fatal(err)
	}
	p := clean.records()[vipA.String()]
	if p.Operation != nil || p.EmergencyStop == nil || !p.EmergencyStop.Prior || p.EmergencyStop.Batch != first.Batch || p.EmergencyStop.Revision == first.Revision || len(clean.records()) != 1 {
		t.Fatal(p)
	}
	f.restart()
	if !f.view().unresolved(vipA) {
		t.Fatal("batch lost after restart")
	}
}

func TestRetryEmergencyCheckpoint(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	v := f.view()
	snap, e := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
	if e != nil {
		t.Fatal(e)
	}
	stopped := snap.Clone()
	stopped.Rules = incus.Rules{}
	f.r.Client = failingBindingPatch{f.k}
	f.r.Store = uncertainCommit{m}
	if v.emergency(f.ctx, snap, stopped, nil) == nil || len(v.pendingStops) != 1 || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("missing fallback")
	}
	f.r.Client = f.k
	f.r.Store = m
	if !v.flushStops(f.ctx) || len(v.pendingStops) != 0 {
		t.Fatal("not checkpointed")
	}
	f.restart()
	if !f.view().unresolved(vipA) {
		t.Fatal("not durable")
	}
}
