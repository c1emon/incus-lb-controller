package controller

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type lostCheckpoint struct{ client.Client }

func (w lostCheckpoint) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	if e := w.Client.Patch(ctx, obj, p, opts...); e != nil {
		return e
	}
	return context.DeadlineExceeded
}
func TestCheckpointCAS(t *testing.T) {
	for _, lost := range []bool{false, true} {
		f, _ := claimFixture(t)
		f.steps(5)
		r := f.view()
		owner := r.serviceOwner(f.get())
		s, err := r.subject(f.ctx, nil, owner, vipA)
		if err != nil {
			t.Fatal(err)
		}
		if lost {
			r.Client = lostCheckpoint{f.k}
		}
		prepared, err := r.prepare(f.ctx, s, vipA, lbapi.Operation{ID: "first", Phase: "Prepared", SourceVersion: s.object().GetResourceVersion()})
		if err != nil {
			t.Fatal(err)
		}
		send, err := r.advance(f.ctx, prepared, vipA, "first", "Prepared", "Dispatching", "")
		if (err != nil) != lost {
			t.Fatal("send right", err)
		}
		if _, err = r.advance(f.ctx, prepared, vipA, "first", "Prepared", "Dispatching", ""); err == nil {
			t.Fatal("second send right")
		}
		if lost {
			send, err = s.reload(f.ctx, r)
			if err != nil || send.records()[vipA.String()].Operation.Outcome != "Unsent" {
				t.Fatal("lost response did not cancel", err)
			}
		} else {
			if _, err = r.advance(f.ctx, send, vipA, "first", "Dispatching", "Settled", incus.Indeterminate); err == nil {
				t.Fatal("false settlement")
			}
			send, err = r.advance(f.ctx, send, vipA, "first", "Dispatching", "Settled", incus.Succeeded)
			if err != nil {
				t.Fatal(err)
			}
		}
		clean, err := r.advance(f.ctx, send, vipA, "first", "Settled", "", "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.prepare(f.ctx, clean, vipA, lbapi.Operation{ID: "second", Phase: "Prepared", SourceVersion: clean.object().GetResourceVersion()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = r.advance(f.ctx, prepared, vipA, "first", "Prepared", "", ""); err == nil {
			t.Fatal("stale cancellation")
		}
	}
}

type observingStore struct {
	*testLBStore
	check func(incus.Snapshot, incus.Snapshot)
}

func (o observingStore) Commit(ctx context.Context, a, b incus.Snapshot, id string) error {
	o.check(a, b)
	return o.testLBStore.Commit(ctx, a, b, id)
}
func TestWriteAheadMethods(t *testing.T) {
	f, m := claimFixture(t)
	seen := map[string]int{}
	f.r.Store = observingStore{m, func(a, b incus.Snapshot) {
		s := f.get()
		binding, e := f.r.loadBinding(s)
		if e != nil || binding == nil {
			t.Fatal("unprotected write", e)
		}
		p := binding.PendingOperations[a.VIP.String()]
		if p.UID != string(s.UID) || p.Operation == nil || p.Operation.Phase != "Dispatching" {
			t.Fatal("send without durable evidence", p)
		}
		seen[p.Operation.Method]++
	}}
	f.steps(6)
	if seen["POST"] != 1 || seen["PUT"] != 1 {
		t.Fatal(seen)
	}
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(3)
	if seen["DELETE"] != 1 {
		t.Fatal(seen)
	}
	v := f.view()
	a, e := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
	if e != nil {
		t.Fatal(e)
	}
	b := a.Clone()
	b.Exists = true
	b.Owner = incus.ServiceOwner{DeploymentUID: v.DeploymentUID, UID: "gone", Name: "web", Namespace: "apps"}
	if v.commit(f.ctx, a, b, "", nil) == nil || seen["POST"] != 1 {
		t.Fatal("wrote without subject")
	}
}

func TestResumeCheckpoint(t *testing.T) {
	for _, phase := range []string{"Prepared", "Dispatching", "Settled"} {
		t.Run(phase, func(t *testing.T) {
			f, _ := claimFixture(t)
			f.steps(5)
			r := f.view()
			s, e := r.subject(f.ctx, nil, r.serviceOwner(f.get()), vipB)
			if e != nil {
				t.Fatal(e)
			}
			op := lbapi.Operation{ID: "unique", Phase: "Prepared", Method: "DELETE", Action: "Delete", Postcondition: "Absent", SourceVersion: s.object().GetResourceVersion()}
			s, e = r.prepare(f.ctx, s, vipB, op)
			if e != nil {
				t.Fatal(e)
			}
			if phase != "Prepared" {
				s, e = r.advance(f.ctx, s, vipB, op.ID, "Prepared", "Dispatching", "")
				if e != nil {
					t.Fatal(e)
				}
			}
			if phase == "Settled" {
				_, e = r.advance(f.ctx, s, vipB, op.ID, "Dispatching", "Settled", incus.Succeeded)
				if e != nil {
					t.Fatal(e)
				}
			}
			f.restart()
			if phase == "Settled" {
				f.r.Store = failedVIPRead{f.store}
				if f.view().resume(f.ctx) {
					t.Fatal("cleared without verification")
				}
				f.r.Store = f.store
			}
			if !f.view().unresolved(vipB) {
				t.Fatal("lost record")
			}
			if f.view().resume(f.ctx) != (phase != "Dispatching") {
				t.Fatal("incorrect recovery")
			}
			if f.view().unresolved(vipB) != (phase == "Dispatching") {
				t.Fatal("incorrect blocking")
			}
		})
	}
}

func TestManualResolutionDiagnostic(t *testing.T) {
	f, _ := claimFixture(t)
	v := f.view()
	var log bytes.Buffer
	ctx := ctrl.LoggerInto(f.ctx, logr.FromSlogHandler(slog.NewJSONHandler(&log, nil)))
	p := lbapi.Pending{DeploymentUID: v.DeploymentUID, UID: "original-uid", Operation: &lbapi.Operation{ID: "specific-op", Phase: "Dispatching"}}
	v.operations = operationSet{vipA: {{record: p}}}
	if v.resume(ctx) {
		t.Fatal("automatically cleared")
	}
	for _, field := range []string{"original-uid", "specific-op", vipA.String(), "Dispatching", "termination and rollback"} {
		if !strings.Contains(log.String(), field) {
			t.Fatal("missing diagnostic", field)
		}
	}
}
