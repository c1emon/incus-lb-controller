package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type checkpointBarrier struct {
	client.Client
	pause func(string)
}

func (b checkpointBarrier) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	var binding binding
	if err := json.Unmarshal([]byte(obj.GetAnnotations()[lbapi.BindingAnnotation]), &binding); err != nil {
		return err
	}
	op := binding.PendingOperations[vipA.String()].Operation
	switch {
	case op == nil:
		b.pause("clear")
	case op.Phase == "Dispatching":
		b.pause("authorize")
	case op.Phase == "Settled":
		b.pause("settle")
	}
	return b.Client.Patch(ctx, obj, patch, opts...)
}

type mutationBarrier struct {
	*testLBStore
	pause    func(string)
	calls    int
	failRead bool
}

func (b *mutationBarrier) Commit(ctx context.Context, a, n incus.Snapshot, uid string) error {
	b.pause("send")
	b.calls++
	if e := b.testLBStore.Commit(ctx, a, n, uid); e != nil {
		return e
	}
	b.pause("response")
	b.pause("readback")
	if b.failRead {
		return &incus.CommitError{Outcome: incus.Succeeded, Err: context.DeadlineExceeded}
	}
	_, e := b.ReadVIP(ctx, a.Owner.DeploymentUID, a.VIP)
	return e
}

func TestCheckpointTakeoverBarriers(t *testing.T) {
	for _, point := range []string{"authorize", "send", "response", "readback", "settle", "clear"} {
		t.Run(point, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			v := f.view()
			a, e := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
			if e != nil || len(a.Rules.Ports) == 0 {
				t.Fatal("missing initial forwarding", e)
			}
			n := a.Clone()
			n.Rules = incus.Rules{}
			reached, proceed := make(chan struct{}), make(chan struct{})
			pause := func(stage string) {
				if stage == point {
					close(reached)
					select {
					case <-proceed:
					case <-f.ctx.Done():
					}
				}
			}
			store := &mutationBarrier{testLBStore: m, pause: pause, failRead: point == "readback"}
			v.Store = store
			v.Client = checkpointBarrier{f.k, pause}
			done := make(chan error, 1)
			go func() { done <- v.commit(f.ctx, a, n, "", nil) }()
			select {
			case <-reached:
			case err := <-done:
				t.Fatal("missed barrier", err)
			case <-time.After(5 * time.Second):
				t.Fatal("barrier timeout")
			}
			f.restart()
			pass := f.view()
			mayResolve := point == "authorize" || point == "clear"
			if !pass.unresolved(vipA) || pass.unresolved(vipB) || pass.resume(f.ctx) != mayResolve {
				t.Fatal("wrong recovery boundary")
			}
			if f.view().unresolved(vipA) == mayResolve {
				t.Fatal("wrong scope after recovery")
			}
			if !mayResolve && !errors.Is(f.view().commit(f.ctx, a, n, "", nil), incus.ErrUncertain) {
				t.Fatal("standby could dispatch")
			}
			if (len(m.lbs[vipA].rules.Ports) == 0) != (point != "authorize" && point != "send") {
				t.Fatal("incorrect mutation timing")
			}
			close(proceed)
			err := <-done
			if point == "readback" {
				if !errors.Is(err, context.DeadlineExceeded) || !f.view().resume(f.ctx) {
					t.Fatal("missing terminal evidence", err)
				}
			} else if (err != nil) != mayResolve {
				t.Fatal("stale checkpoint CAS", err)
			}
			if point == "authorize" && store.calls != 0 || point != "authorize" && store.calls != 1 || f.view().unresolved(vipA) {
				t.Fatal("unexpected replay or lost settlement", store.calls)
			}
		})
	}
}

func TestIndependentTimeoutsOnTakeover(t *testing.T) {
	for _, first := range []string{"operation", "emergency"} {
		t.Run(first, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			f.r.Store = uncertainCommit{m}
			v := f.view()
			old, e := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
			if e != nil {
				t.Fatal(e)
			}
			n := old.Clone()
			n.Rules.Backends = append(n.Rules.Backends[:0:0], old.Rules.Backends...)
			n.Rules.Backends[0].TargetAddress = "10.42.0.99"
			if !errors.Is(v.commit(f.ctx, old, n, "", nil), incus.ErrUncertain) {
				t.Fatal("expected PUT timeout")
			}
			f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
			if err := f.view().reduce(f.ctx, n, f.get()); !errors.Is(err, incus.ErrUncertain) || len(m.lbs[vipA].rules.Ports) != 0 {
				t.Fatal("expected stop timeout", err)
			}
			f.restart()
			view := f.view()
			s, e := view.subject(f.ctx, nil, n.Owner, vipA)
			if e != nil {
				t.Fatal(e)
			}
			p := s.records()[vipA.String()]
			if p.Operation == nil || p.Operation.Phase != "Dispatching" || p.EmergencyStop == nil || view.resume(f.ctx) {
				t.Fatal("lost dispute")
			}
			// The test supplies independent terminal evidence from the two mock
			// calls. Neither response is available to the restarted worker.
			for i := 0; i < 2; i++ {
				if (first == "operation") == (i == 0) {
					s, e = view.advance(f.ctx, s, vipA, p.Operation.ID, "Dispatching", "Settled", incus.Succeeded)
					if e != nil || !f.view().resume(f.ctx) {
						t.Fatal("operation verification", e)
					}
					s, e = s.reload(f.ctx, view)
				} else {
					s, e = view.saveStop(f.ctx, s, vipA, *p.EmergencyStop, true)
				}
				if e != nil || f.view().unresolved(vipA) != (i == 0) || f.view().unresolved(vipB) {
					t.Fatal("wrong remaining scope", e)
				}
			}
		})
	}
}

func TestConcurrentApplicantBeforeDispatch(t *testing.T) {
	for _, kind := range []string{"Service", "Claim"} {
		t.Run(kind, func(t *testing.T) {
			f, m := claimFixture(t)
			applicant := f.get()
			f.steps(5)
			v := f.view()
			owner := v.serviceOwner(f.get())
			// An empty address and a protected subject are sufficient to exercise
			// the last check between Dispatching and the Incus POST.
			delete(m.lbs, vipA)
			old, err := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
			if err != nil {
				t.Fatal(err)
			}
			n := old.Clone()
			n.Exists, n.Owner = true, owner
			v.Client = checkpointBarrier{f.k, func(stage string) {
				if stage != "authorize" {
					return
				}
				if kind == "Claim" {
					if e := f.k.Create(f.ctx, proposal("rival", nil)); e != nil {
						t.Fatal(e)
					}
				} else {
					applicant.Name = "rival"
					applicant.UID = "rival"
					applicant.ResourceVersion = ""
					if e := f.k.Create(f.ctx, applicant); e != nil {
						t.Fatal(e)
					}
				}
			}}
			if !errors.Is(v.commit(f.ctx, old, n, "", nil), incus.ErrConflict) {
				t.Fatal("accepted stale allocation")
			}
			if _, exists := m.lbs[vipA]; exists || f.view().unresolved(vipA) {
				t.Fatal("wrote or retained unsent operation")
			}
		})
	}
}

func TestServiceArrivesBeforeClaimDispatch(t *testing.T) {
	f, m := claimFixture(t)
	f.request(vipB)
	c := proposal("pure", nil)
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	injected := false
	f.r.CheckAdmission = func(context.Context) error {
		live := runClaim(t, f, c, 0)
		if op := live.Status.PendingOperations[vipA.String()].Operation; op != nil && op.Phase == "Dispatching" {
			injected = true
			f.request(vipA)
		}
		return nil
	}
	c = attemptClaim(t, f, c)
	if !injected || c.Status.Result == "Reserved" || m.created[vipA] != 0 || len(m.marks[vipA]) != 0 || len(c.Status.PendingOperations) > 0 {
		t.Fatal("stale claim allocation", injected, c.Status.Result, m.created[vipA])
	}
	f.r.CheckAdmission = nil
	f.request(vipB)
	c = runClaim(t, f, c, 2)
	if c.Status.Result != "Reserved" || m.created[vipA] != 1 {
		t.Fatal("did not resume after withdrawal")
	}
}
