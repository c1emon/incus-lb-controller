package controller

import (
	"context"
	"testing"

	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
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

func TestOwnerlessStopDuringClaimOutage(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("missing", f.get()))
	rules := m.lbs[vipA].rules
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(2)
	empty := m.lbs[vipA]
	if empty.uid != "" || len(empty.rules.Ports) != 0 || len(m.marks[vipA]) != 1 {
		t.Fatal("expected empty protected LB")
	}
	delete(m.marks, vipA)
	empty.rules = rules
	m.lbs[vipA] = empty
	misroute(t, f, m)
	f.restart()
	f.r.Reader = failedAPIList{f.k, false}
	if _, err := f.r.Reconcile(f.ctx, ctrl.Request{}); err == nil || len(m.lbs[vipA].rules.Ports) > 0 {
		t.Fatal("missed ownerless stop", err)
	}
	f.restart()
	for range 3 {
		c = attemptClaim(t, f, c)
	}
	if c.Status.Result != "Unknown" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].InvalidationPending != "Unverified" {
		t.Fatal("unverified hold reported continuous", c.Status)
	}
}

func TestServiceFirstWithClaimListUnavailable(t *testing.T) {
	for _, indexed := range []bool{true, false} {
		f, m := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("missing", f.get()))
		delete(m.marks, vipA)
		misroute(t, f, m)
		f.r.Reader = failedAPIList{f.k, false}
		if indexed {
			f.r.watch = cache.NewSharedIndexInformer(nil, &unstructured.Unstructured{}, 0, cache.Indexers{interestIndex: claimKeys})
			u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"vip": vipA.String()}}}
			u.SetName(c.Name)
			u.SetUID(c.UID)
			if err := f.r.watch.GetIndexer().Add(u); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.step(); err == nil || len(m.lbs[vipA].rules.Ports) != 0 {
			t.Fatal("missed stop", err)
		}
		f.restart()
		for range 3 {
			c = attemptClaim(t, f, c)
		}
		if indexed && c.Status.Result != "Invalidated" || !indexed && (c.Status.Result != "Unknown" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].InvalidationPending != "Unverified") {
			t.Fatal("lost stop during outage", indexed, c.Status, m.marks)
		}
	}
}

func TestStopWithoutMarkerAndClaimList(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("missing", f.get()))
	delete(m.marks, vipA)
	misroute(t, f, m)
	f.r.Reader = failedAPIList{f.k, false}
	c = attemptClaim(t, f, c)
	if len(m.lbs[vipA].rules.Ports) != 0 || len(m.marks[vipA]) != 1 || m.marks[vipA][0].InvalidationPending != "Confirmed" {
		t.Fatal("missing stop evidence", m.marks[vipA])
	}
	f.restart()
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Invalidated" {
		t.Fatal(c.Status)
	}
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
	testCandidateDuringOutage(t, false)
}

func TestCandidateDuringServiceOutage(t *testing.T) {
	testCandidateDuringOutage(t, true)
}

func testCandidateDuringOutage(t *testing.T, services bool) {
	t.Helper()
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
				f.r.Reader = failedAPIList{f.k, services}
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
	for _, rollback := range []string{"intact", "previous", "lost", "lost-absent", "lost-foreign", "same-address", "foreign", "absent", "ownerless"} {
		t.Run(rollback, func(t *testing.T) {
			f, m := claimFixture(t)
			var historic string
			if rollback == "same-address" {
				f.request(vipB)
				f.steps(5)
				historic = f.get().Annotations[bindingKey]
				f.request(vipA)
				f.steps(6)
			}
			f.steps(5)
			checkpoint := f.get().Annotations[bindingKey]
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
			lost := rollback == "lost" || rollback == "lost-absent" || rollback == "lost-foreign"
			f.edit(func(s *core.Service) {
				if lost {
					delete(s.Annotations, bindingKey)
					s.Finalizers = nil
				}
				switch rollback {
				case "previous":
					s.Annotations[bindingKey] = checkpoint
				case "same-address":
					s.Annotations[bindingKey] = historic
				case "foreign", "lost-foreign":
					m.lbs[vipB] = storedLB{deploymentUID: "foreign", uid: "other"}
				case "absent", "lost-absent":
					delete(m.lbs, vipB)
					delete(m.marks, vipB)
				case "ownerless":
					m.lbs[vipB] = storedLB{deploymentUID: f.r.DeploymentUID}
				}
			})
			f.restart()
			if f.step() == nil || len(m.lbs[vipB].rules.Ports) > 0 || len(m.lbs[vipA].rules.Ports) == 0 {
				t.Fatal("promoted with a different claim UID")
			}
			for range 2 {
				_, _ = f.r.Reconcile(f.ctx, ctrl.Request{})
				_ = f.step()
			}
			if len(m.lbs[vipA].rules.Ports) == 0 {
				t.Fatal("collector retired the last legitimate user")
			}
			if rollback == "same-address" {
				ext := explicit("check", f.get())
				ext.Spec.VIP = vipB.String()
				if err := f.k.Create(f.ctx, ext); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					ext = attemptClaim(t, f, ext)
				}
				if ext.Status.Result == "Reserved" {
					t.Fatal("confirmed a disputed allocation")
				}
			}
			if lost && rollback != "lost" && hasIngress(f.get(), vipB) {
				t.Fatal("lost publication still advertised")
			}
			if !lost && rollback != "same-address" {
				f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
				for range 3 {
					_ = f.step()
				}
				if rules := m.lbs[vipA].rules; len(rules.Backends) != 1 || rules.Backends[0].TargetPort != "31081" || len(m.lbs[vipB].rules.Ports) > 0 {
					t.Fatal("dispute blocked maintenance of current", rules)
				}
				if (rollback == "absent" || rollback == "foreign") && hasIngress(f.get(), vipB) {
					t.Fatal("lost candidate remains advertised")
				}
			}
		})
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

func TestRepeatedClaimMoveAfterPublication(t *testing.T) {
	for _, claimFirst := range []bool{true, false} {
		f, m := claimFixture(t)
		c := makeClaim(t, f, proposal("move", f.get()))
		f.edit(func(s *core.Service) {
			delete(s.Annotations, VIP4Annotation)
			s.Annotations[VIP4ClaimAnnotation] = c.Name
		})
		f.steps(5)
		c.Spec.VIP = vipB.String()
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		c = runClaim(t, f, c, 1)
		f.steps(2)
		f.status(true, vipB)
		c.Spec.VIP = vipC.String()
		c.Generation++
		if err := f.k.Update(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		f.restart()
		if claimFirst {
			c = attemptClaim(t, f, c)
		}
		if len(m.lbs[vipB].rules.Ports) == 0 {
			t.Fatal("Claim closed committed B")
		}
		f.steps(1)
		if len(m.lbs[vipB].rules.Ports) == 0 {
			t.Fatal("Service closed committed B")
		}
		for range 12 {
			c = attemptClaim(t, f, c)
			_ = f.step()
		}
		f.status(true, vipC)
		if c.Status.CurrentVIP != vipC.String() || len(m.lbs) != 1 {
			t.Fatal("stalled switch", c.Status)
		}
	}
}

func TestLostCandidateWithSnapshotRecovery(t *testing.T) {
	for _, mode := range []string{"absent", "foreign", "different-user"} {
		f, m := claimFixture(t)
		f.steps(5)
		f.request(vipB)
		f.steps(2)
		f.status(true, vipB)
		f.request(vipC)
		o := m.lbs[vipB]
		o.uid = "another"
		if mode == "foreign" {
			o.deploymentUID = "other"
		}
		m.lbs[vipB] = o
		if mode == "absent" {
			delete(m.lbs, vipB)
		}
		f.restart()
		for range 10 {
			_ = f.step()
		}
		f.status(true, vipC)
		if mode != "absent" && (m.lbs[vipB].uid != "another" || len(m.lbs[vipB].rules.Ports) == 0) {
			t.Fatal("changed new owner")
		}
	}
}

func TestLastClaimCannotDeleteVIPWithMissingOwner(t *testing.T) {
	for _, policy := range []string{"OnDelete", "Explicit"} {
		f, m := claimFixture(t)
		f.steps(5)
		c := proposal("hold", f.get())
		if policy == "Explicit" {
			c = explicit("hold", f.get())
		}
		c = makeClaim(t, f, c)
		o := m.lbs[vipA]
		o.uid, o.name, o.namespace = "", "", ""
		m.lbs[vipA] = o
		if policy == "Explicit" {
			c.Generation++
			c.Spec.Intent = "Release"
			c.Spec.RequestID = "release"
			if err := f.k.Update(f.ctx, c); err != nil {
				t.Fatal(err)
			}
		} else if err := f.k.Delete(f.ctx, c); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			f.restart()
			_, _ = f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: c.Name}})
		}
		if o, ok := m.lbs[vipA]; !ok || !incus.EqualRules(o.rules, incus.Rules{}) || len(m.marks[vipA]) != 1 {
			t.Fatal("lost occupied address", policy)
		}
	}
}

func TestScopedRemovedListenerMayHaveBeenReused(t *testing.T) {
	for _, claimFirst := range []bool{false, true} {
		f, m := claimFixture(t)
		f.edit(func(s *core.Service) {
			s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "udp", Protocol: "UDP", Port: 80, NodePort: 31081})
		})
		f.steps(5)
		tcp := makeClaim(t, f, explicit("tcp", f.get()))
		udp := explicit("udp", f.get())
		udp.Spec.Protocol = "UDP"
		udp = makeClaim(t, f, udp)
		f.edit(func(s *core.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
		other := &core.Service{ObjectMeta: meta.ObjectMeta{Namespace: "outside", Name: "other", UID: "other"}}
		other.Spec.IPFamilies = []core.IPFamily{core.IPv4Protocol}
		other.Spec.Ports = []core.ServicePort{{Protocol: "TCP", Port: 443, NodePort: 31080}}
		if err := f.k.Create(f.ctx, other); err != nil {
			t.Fatal(err)
		}
		if claimFirst {
			tcp = attemptClaim(t, f, tcp)
		}
		_ = f.step()
		if len(m.lbs[vipA].rules.Ports) != 1 || m.lbs[vipA].rules.Ports[0].Protocol != "udp" {
			t.Fatal("did not isolate TCP")
		}
		if !claimFirst {
			if !hasIngress(f.get(), vipA) || !confirmedPublication(f.get(), vipA) {
				t.Fatal("TCP uncertainty withdrew UDP publication")
			}
			f.r.Selector = map[string]string{"offline": "true"}
			_ = f.step()
			if len(m.lbs[vipA].rules.Ports) != 0 {
				t.Fatal("UDP update blocked by TCP")
			}
		}
		f.restart()
		tcp = attemptClaim(t, f, tcp)
		udp = attemptClaim(t, f, udp)
		if tcp.Status.Result != "Unknown" || udp.Status.Result != "Reserved" {
			t.Fatal(tcp.Status, udp.Status)
		}
	}
}
