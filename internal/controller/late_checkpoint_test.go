package controller

import (
	"context"
	"encoding/json"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Let the original CAS land after the next inventory, but before resume.
// Cancellation of the old Prepared snapshot must then conflict.
type delayedCheckpoint struct {
	client.Client
	apply func() error
}

func (k *delayedCheckpoint) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	if k.apply != nil {
		return context.DeadlineExceeded
	}
	var b binding
	if err := json.Unmarshal([]byte(obj.GetAnnotations()[lbapi.BindingAnnotation]), &b); err != nil {
		return err
	}
	rec := b.PendingOperations[vipA.String()]
	if rec.EmergencyStop != nil || rec.Operation != nil && rec.Operation.Phase == "Dispatching" {
		saved := obj.DeepCopyObject().(client.Object)
		k.apply = func() error { return k.Client.Patch(ctx, saved, p, opts...) }
		return context.DeadlineExceeded
	}
	return k.Client.Patch(ctx, obj, p, opts...)
}

func TestLateCheckpointKeepsTerminalProof(t *testing.T) {
	for _, mode := range []string{"unsent", "stopped"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			if mode == "stopped" {
				f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
			}
			v := f.view()
			before, err := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
			if err != nil {
				t.Fatal(err)
			}
			n := before.Clone()
			n.Rules = incus.Rules{}
			k := &delayedCheckpoint{Client: f.k}
			v.Client = k
			if mode == "stopped" {
				if err := v.emergency(f.ctx, before, n, nil); err != nil || len(m.lbs[vipA].rules.Ports) != 0 {
					t.Fatal("stop failed", err)
				}
			} else {
				v.Store = observingStore{m, func(incus.Snapshot, incus.Snapshot) { t.Fatal("unexpected Incus dispatch") }}
				if err := v.commit(f.ctx, before, n, nil); err == nil {
					t.Fatal("missing timeout")
				}
			}
			if k.apply == nil || len(f.r.terminal) != 1 {
				t.Fatal("missing delayed patch or terminal proof")
			}
			f.r.Client = f.k
			f.r.Store = m
			next := f.view()
			if mode == "unsent" {
				if op := next.operations[vipA][0].record.Operation; op == nil || op.Phase != "Prepared" {
					t.Fatal("missing Prepared")
				}
			} else if len(next.operations[vipA]) != 0 {
				t.Fatal("stop already visible")
			}
			if err := k.apply(); err != nil {
				t.Fatal(err)
			}
			if next.resume(f.ctx) {
				t.Fatal("stale inventory acknowledged a late checkpoint")
			}
			for range 4 {
				_ = f.step()
			}
			if f.view().unresolved(vipA) || len(f.r.terminal) != 0 || len(m.lbs[vipA].rules.Ports) != 1 {
				t.Fatal("did not settle exact attempt and restore forwarding")
			}
		})
	}
}
