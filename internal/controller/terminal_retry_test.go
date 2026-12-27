package controller

import (
	"context"
	"encoding/json"
	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"testing"
)

type lostDispatchResponse struct {
	client.Client
	failed bool
}

func (k *lostDispatchResponse) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	if k.failed {
		return context.DeadlineExceeded
	}
	err := k.Client.Patch(ctx, obj, p, opts...)
	var b binding
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(obj.GetAnnotations()[lbapi.BindingAnnotation]), &b); err != nil {
		return err
	}
	if op := b.PendingOperations[vipA.String()].Operation; op != nil && op.Phase == "Dispatching" {
		k.failed = true
		return context.DeadlineExceeded
	}
	return err
}

func TestRetryLostDispatchCancellation(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	v := f.view()
	before, _ := m.ReadVIP(f.ctx, v.DeploymentUID, vipA)
	n := before.Clone()
	n.Rules = incus.Rules{}
	v.Store = observingStore{m, func(incus.Snapshot, incus.Snapshot) { t.Fatal("unexpected Incus dispatch") }}
	v.Client = &lostDispatchResponse{Client: f.k}
	e := v.commit(f.ctx, before, n, "", nil)
	if e == nil || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("expected unsent operation")
	}
	v.Client = f.k
	if !f.view().unresolved(vipA) {
		t.Fatal("expected outstanding dispatch")
	}
	for range 4 {
		_ = f.step()
	}
	b, _ := v.loadBinding(f.get())
	if b.PendingOperations[vipA.String()].Operation != nil || f.view().unresolved(vipA) {
		t.Fatal("lost local Unsent proof")
	}
}

func TestRetryVerifiedStopCheckpoint(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
	f.r.Reader = unavailableServiceInventory{f.r.Reader}
	m.after = func() { f.r.Client = failingBindingPatch{f.k} }
	_ = f.step()
	f.r.Client = f.k
	f.r.Reader = f.k
	if !f.view().unresolved(vipA) || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("expected stop before failed acknowledgement")
	}
	for range 4 {
		_ = f.step()
	}
	b, _ := f.r.loadBinding(f.get())
	if b.PendingOperations[vipA.String()].EmergencyStop != nil || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("lost stop acknowledgement")
	}
}
