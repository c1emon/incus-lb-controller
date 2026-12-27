package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestIncompleteBindingStillBlocksLateDelete(t *testing.T) {
	f, m := claimFixture(t)
	next := f.get()
	f.steps(5)
	f.edit(func(s *corev1.Service) {
		b, e := f.r.loadBinding(s)
		if e != nil {
			t.Fatal(e)
		}
		b.PendingOperations = map[string]lbapi.Pending{vipB.String(): {VIP: vipB.String(), Endpoint: b.Endpoint, Project: b.Project, Network: b.Network, Operation: &lbapi.Operation{Method: "DELETE", Phase: "Dispatching"}}}
		raw, e := json.Marshal(b)
		if e != nil {
			t.Fatal(e)
		}
		s.Annotations[lbapi.BindingAnnotation] = string(raw)
		s.Finalizers = nil
	})
	next.Name = "next"
	next.UID = "next"
	next.ResourceVersion = ""
	next.Annotations[lbapi.VIP4Annotation] = vipB.String()
	if e := f.k.Create(f.ctx, next); e != nil {
		t.Fatal(e)
	}
	f.restart()
	f.req.Name = next.Name
	for range 5 {
		_ = f.step()
	}
	if _, ok := m.lbs[vipB]; ok || hasIngress(f.get(), vipB) {
		t.Fatal("ignored unresolved DELETE")
	}
}

func TestPartialShutdownDuringUncertainWrite(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *corev1.Service) {
		s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "dns", Protocol: corev1.ProtocolUDP, Port: 53, NodePort: 31053})
	})
	f.steps(5)
	if len(m.lbs[vipA].rules.Ports) != 2 {
		t.Fatal("expected both listeners")
	}
	m.blocked = vipA
	f.edit(func(s *corev1.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
	_ = f.step()
	if o := m.lbs[vipA]; o.uid == "" || len(o.rules.Ports)+len(o.rules.Backends) != 0 {
		t.Fatal("obsolete forwarding not closed")
	}
}

func TestStopDuringDisputeWithMissingMarker(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("missing", f.get()))
	misroute(t, f, m)
	delete(m.marks, vipA)
	m.blocked = vipA
	_ = f.step()
	c = attemptClaim(t, f, c)
	if len(m.lbs[vipA].rules.Ports) != 0 || c.Status.Result != "Invalidated" {
		t.Fatal("missing stop or receipt", c.Status)
	}
}

type uncertainCommit struct{ *testLBStore }

func (u uncertainCommit) Commit(ctx context.Context, a, b incus.Snapshot, uid string) error {
	if e := u.testLBStore.Commit(ctx, a, b, uid); e != nil {
		return e
	}
	return incus.ErrUncertain
}

func TestUncertainAcrossLeaderChange(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	s := f.get()
	f.r.Store = uncertainCommit{m}
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort++ })
	if !errors.Is(f.step(), incus.ErrUncertain) {
		t.Fatal("lost ambiguity")
	}
	f.restart()
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if f.step() == nil {
			t.Fatal("detached on temporary empty read")
		}
	}
	if f.get().UID != s.UID {
		t.Fatal("lost identity")
	}
}

func TestReleaseCannotConfirmLateDelete(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("late", f.get()))
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(2)
	c.Spec.Intent = lbapi.IntentRelease
	c.Spec.RequestID = "release"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	f.r.Store = uncertainCommit{m}
	key := client.ObjectKey{Name: c.Name}
	if _, e := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: key}); e == nil {
		t.Fatal("unconfirmed delete")
	}
	f.r.Store = m
	f.restart()
	_, _ = f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: key})
	if e := f.k.Get(f.ctx, key, c); e != nil {
		t.Fatal(e)
	}
	if c.Status.Result != "Unknown" || c.Status.Reason != lbapi.ReasonReleaseInProgress {
		t.Fatal(c.Status)
	}
}
