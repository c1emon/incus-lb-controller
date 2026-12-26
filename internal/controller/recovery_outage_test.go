package controller

import (
	"context"
	"testing"

	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type failedAPIList struct {
	client.Reader
	services bool
}

func (r failedAPIList) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	_, service := list.(*core.ServiceList)
	_, claims := list.(*v.VIPReservationClaimList)
	if service && r.services || claims && !r.services {
		return context.DeadlineExceeded
	}
	return r.Reader.List(ctx, list, opts...)
}

func TestStopWithoutMarkerAndServiceList(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("missing", f.get()))
	delete(m.marks, vipA)
	misroute(t, f, m)
	f.r.Reader = failedAPIList{f.k, true}
	if f.step() == nil || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("failed to stop stale listener during outage")
	}
	if marks := m.marks[vipA]; len(marks) != 1 || marks[0].UID != string(c.UID) || marks[0].Generation != c.Generation || marks[0].InvalidationPending != "Unverified" {
		t.Fatal("lost stop evidence", marks)
	}
	f.restart()
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" || c.Status.Reason != previous {
		t.Fatal(c.Status)
	}
}

func TestNodePortReuseRequiresSameFamily(t *testing.T) {
	f, m := claimFixture(t)
	f.r.WatchNamespaces = nil
	f.edit(func(s *core.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, core.IPv6Protocol)
		s.Annotations[VIP6Annotation] = vip6.String()
	})
	f.steps(5)
	a := makeClaim(t, f, explicit("v4", f.get()))
	b := explicit("v6", f.get())
	b.Spec.VIP = vip6.String()
	b = makeClaim(t, f, b)
	if a.Status.Result != "Reserved" || b.Status.Result != "Reserved" {
		t.Fatal(a.Status, b.Status)
	}
	f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
	other := &core.Service{ObjectMeta: meta.ObjectMeta{Name: "other", Namespace: "apps", UID: "other"}}
	other.Spec.IPFamilies = []core.IPFamily{core.IPv4Protocol}
	other.Spec.Ports = []core.ServicePort{{Protocol: core.ProtocolTCP, Port: 8000, NodePort: 31080}}
	if e := f.k.Create(f.ctx, other); e != nil {
		t.Fatal(e)
	}
	_ = f.step()
	if m.marks[vipA][0].InvalidationPending != "Confirmed" || m.marks[vip6][0].InvalidationPending != "" {
		t.Fatal(m.marks)
	}
	f.restart()
	a = attemptClaim(t, f, a)
	b = attemptClaim(t, f, b)
	if a.Status.Result != "Invalidated" || b.Status.Result != "Reserved" {
		t.Fatal(a.Status, b.Status)
	}
}

func TestCandidateDuringClaimOutage(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		for _, global := range []bool{false, true} {
			for _, published := range []bool{false, true} {
				f, m := claimFixture(t)
				f.steps(5)
				checkpoint := f.get().Annotations[bindingKey]
				f.request(vipB)
				f.steps(1)
				if !published {
					f.r.Client = cleanupStatusConflict{f.k}
				}
				_ = f.step()
				if confirmedPublication(f.get(), vipB) != published || len(m.lbs[vipB].rules.Ports) == 0 {
					t.Fatal("candidate fixture")
				}
				if published {
					c := proposal("transfer", f.get())
					c.Spec.VIP = vipB.String()
					c.Spec.ServiceRef.UID = "another"
					c.Finalizers = []string{f.r.marker()}
					if err := f.k.Create(f.ctx, c); err != nil {
						t.Fatal(err)
					}
					m.marks[vipB] = []incus.Mark{{UID: string(c.UID), Generation: c.Generation}}
				} else {
					f.request(vipC)
				}
				if rollback {
					f.edit(func(s *core.Service) { s.Annotations[bindingKey] = checkpoint })
				}
				f.restart()
				f.r.Reader = failedAPIList{f.k, false}
				req := f.req
				if global {
					req = ctrl.Request{}
				}
				if _, err := f.r.Reconcile(f.ctx, req); err == nil {
					t.Fatal("missing outage error")
				}
				if len(m.lbs[vipA].rules.Ports) == 0 || len(m.lbs[vipB].rules.Ports) > 0 || m.lbs[vipB].uid == "" || m.lbs[vipC].uid != "" {
					t.Fatalf("unsafe candidate during outage global=%v published=%v", global, published)
				}
			}
		}
	}
}

func TestNewRequestAfterDirectPublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.request(vipB)
	f.steps(2)
	if !confirmedPublication(f.get(), vipB) {
		t.Fatal("publication fixture")
	}
	f.request(vipC)
	f.restart()
	f.steps(1)
	if len(m.lbs[vipB].rules.Ports) == 0 {
		t.Fatal("dropped published literal")
	}
	f.steps(7)
	f.status(true, vipC)
	if len(m.lbs) != 1 || len(m.lbs[vipC].rules.Ports) == 0 {
		t.Fatal("failed to retire older addresses")
	}
}

type failedStop struct{ *claimStore }

func (m failedStop) Commit(context.Context, incus.Snapshot, incus.Snapshot, string) error {
	return context.DeadlineExceeded
}

func TestExitCountDuringClaimOutage(t *testing.T) {
	f, m := claimFixture(t)
	f.r.metrics = new(controllerMetrics)
	f.steps(5)
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.r.Reader = failedAPIList{f.k, false}
	f.r.Store = failedStop{m}
	if f.step() == nil || f.r.metrics.count() != 1 || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("failed stop not counted", f.r.metrics.count())
	}
	f.r.Store = m
	if f.step() == nil || f.r.metrics.count() != 1 || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("pending detach not counted")
	}
	f.r.Reader = f.k
	f.steps(1)
	if f.r.metrics.count() != 0 {
		t.Fatal("cleanup still pending")
	}
}

func TestRecreatedClaimCannotAcknowledgeOldPublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := proposal("source", f.get())
	c.Spec.VIP = vipB.String()
	c = makeClaim(t, f, c)
	f.edit(func(s *core.Service) {
		delete(s.Annotations, VIP4Annotation)
		s.Annotations[VIP4ClaimAnnotation] = c.Name
	})
	f.steps(2)
	if !confirmedPublication(f.get(), vipB) {
		t.Fatal("publication fixture")
	}
	if err := f.k.Delete(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: c.Name}}); err != nil {
		t.Fatal(err)
	}
	c = proposal("source", f.get())
	c.UID = "recreated"
	c.Spec.VIP = vipB.String()
	c = makeClaim(t, f, c)
	if c.Status.Result != "Reserved" {
		t.Fatal(c.Status)
	}
	f.restart()
	if f.step() == nil || len(m.lbs[vipB].rules.Ports) > 0 || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("promoted with a different claim UID")
	}
}

func TestOwnerlessExitMustStopBeforeFinalizing(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("protect", f.get()))
		if reuse {
			misroute(t, f, m)
		}
		old := m.lbs[vipA]
		old.uid, old.name, old.namespace = "", "", ""
		m.lbs[vipA] = old
		if err := f.k.Delete(f.ctx, f.get()); err != nil {
			t.Fatal(err)
		}
		f.restart()
		f.r.Store = failedStop{f.r.Store.(*claimStore)}
		if f.step() == nil || f.get().DeletionTimestamp == nil {
			t.Fatal("finalized without verifying stop")
		}
		f.restart()
		_ = f.step()
		if !incus.EqualRules(m.lbs[vipA].rules, incus.Rules{}) {
			t.Fatal("old rules survived exit")
		}
		expected := "Unverified"
		result := "Unknown"
		if reuse {
			expected = "Confirmed"
			result = "Invalidated"
		}
		if len(m.marks[vipA]) != 1 || m.marks[vipA][0].InvalidationPending != expected {
			t.Fatal(m.marks)
		}
		f.restart()
		c = attemptClaim(t, f, c)
		if c.Status.Result != result {
			t.Fatal(c.Status)
		}
	}
}
