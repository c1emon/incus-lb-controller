package controller

import (
	"context"
	"errors"
	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"net/netip"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

type claimStore struct {
	*testLBStore
	marks   map[netip.Addr][]incus.Mark
	blocked netip.Addr
	after   func()
}

func (m *claimStore) Unresolved(a netip.Addr) bool          { return a == m.blocked }
func (m *claimStore) UnresolvedOperation(netip.Addr) string { return "" }
func (m *claimStore) ReadVIP(ctx context.Context, d string, a netip.Addr) (incus.Snapshot, error) {
	o, ok := m.lbs[a]
	if !ok {
		o.deploymentUID = d
	}
	if o.deploymentUID != d {
		return incus.Snapshot{Reservation: incus.Reservation{VIP: a, Owner: o.owner()}, Exists: ok, Claims: m.marks[a]}, incus.ErrConflict
	}
	return incus.Snapshot{Reservation: incus.Reservation{VIP: a, Owner: o.owner()}, Exists: ok, RulesKnown: ok, Rules: o.rules, Claims: m.marks[a]}, nil
}
func (m *claimStore) Reservations(ctx context.Context, d string) ([]incus.Reservation, error) {
	var out []incus.Reservation
	for a, o := range m.lbs {
		if o.deploymentUID == d {
			out = append(out, incus.Reservation{Owner: o.owner(), VIP: a})
		}
	}
	return out, nil
}
func (m *claimStore) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if !n.Exists {
		delete(m.lbs, n.VIP)
		delete(m.marks, n.VIP)
	} else {
		o := n.Owner
		m.lbs[n.VIP] = storedLB{o.UID, o.DeploymentUID, o.Namespace, o.Name, n.Rules}
		m.marks[n.VIP] = n.Claims
	}
	if m.after != nil {
		fn := m.after
		m.after = nil
		fn()
	}
	return nil
}
func claimFixture(t *testing.T) (*reconcileFixture, *claimStore) {
	f := newReconcileFixture(t)
	var nodes core.NodeList
	if e := f.k.List(f.ctx, &nodes); e != nil {
		t.Fatal(e)
	}
	if e := v.AddToScheme(f.k.Scheme()); e != nil {
		t.Fatal(e)
	}
	f.k = fake.NewClientBuilder().WithScheme(f.k.Scheme()).WithStatusSubresource(&claim{}, &core.Service{}).WithObjects(f.get(), &nodes.Items[0]).Build()
	m := &claimStore{testLBStore: f.store, marks: map[netip.Addr][]incus.Mark{}}
	f.marks = m.marks
	f.r.Client = f.k
	f.r.Reader = f.k
	f.r.Store = m
	return f, m
}
func proposal(name string, s *core.Service) *claim {
	c := &claim{ObjectMeta: meta.ObjectMeta{Name: name, UID: types.UID(name), Generation: 1}, Spec: v.VIPReservationClaimSpec{VIP: vipA.String(), ReleasePolicy: "OnDelete"}}
	if s != nil {
		c.Spec.ServiceRef = &v.ServiceReference{Namespace: s.Namespace, Name: s.Name, UID: s.UID}
	}
	return c
}
func TestNewClaimsAndServicesCompete(t *testing.T) {
	f, m := claimFixture(t)
	s := f.get()
	r, e := f.r.view(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	snap, _ := m.ReadVIP(f.ctx, "deployment", vipA)
	a, b := proposal("named", s), proposal("sealed", nil)
	cs := claimSet{a.Name: a, b.Name: b}
	for _, c := range []*claim{b, a, b} {
		if !errors.Is(r.access(f.ctx, snap, cs, nil, c), incus.ErrConflict) {
			t.Fatal("chose winner")
		}
	}
	delete(cs, b.Name)
	if e := r.access(f.ctx, snap, cs, nil, a); e != nil {
		t.Fatal(e)
	}
	if e := r.access(f.ctx, snap, cs, s, nil); e == nil {
		t.Fatal("opened before reservation")
	}
	a.Spec.RequireAllocated = true
	if e := r.access(f.ctx, snap, cs, s, nil); e != nil {
		t.Fatal(e)
	}
}
func TestOneFamilyAndStaleMapping(t *testing.T) {
	f, m := claimFixture(t)
	f.edit(func(s *core.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, core.IPv6Protocol)
		s.Annotations[VIP6ClaimAnnotation] = "missing"
	})
	f.steps(5)
	f.restart()
	m = f.r.Store.(*claimStore)
	f.steps(2)
	f.status(false, vipA)
	if len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("healthy family did not open")
	}
	m.subnetErr = context.DeadlineExceeded
	f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
	if f.step() == nil || len(m.lbs[vipA].rules.Ports) != 0 || len(m.lbs[vipA].rules.Backends) != 0 {
		t.Fatal("stale mapping")
	}
}
func TestLatePublicationCannotPromoteTransferredCandidate(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.request(vipB)
	f.steps(2)
	c := proposal("transferred", f.get())
	c.Spec.VIP = vipB.String()
	c.Spec.ServiceRef.UID = "new"
	c.Finalizers = []string{f.r.marker()}
	if err := f.k.Create(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	m.marks[vipB] = []incus.Mark{{UID: string(c.UID), Generation: c.Generation}}
	f.restart()
	if err := f.step(); err == nil {
		t.Fatal("accepted disputed status")
	}
	if len(m.lbs[vipB].rules.Ports) != 0 || m.lbs[vipA].uid == "" {
		t.Fatal("unsafe handoff")
	}
}
func runClaim(t *testing.T, f *reconcileFixture, c *claim, count int) *claim {
	t.Helper()
	for range count {
		_, e := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: c.Name}})
		if e != nil {
			t.Fatal(e)
		}
	}
	var live claim
	if e := f.k.Get(f.ctx, client.ObjectKey{Name: c.Name}, &live); e != nil {
		t.Fatal(e)
	}
	return &live
}
func makeClaim(t *testing.T, f *reconcileFixture, c *claim) *claim {
	t.Helper()
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	return runClaim(t, f, c, 3)
}
func explicit(name string, s *core.Service) *claim {
	c := proposal(name, s)
	c.Spec.ReleasePolicy = "Explicit"
	c.Spec.Requester = "consumer"
	c.Spec.Intent = "Reserve"
	c.Spec.RequestID = "one"
	c.Spec.LoadBalancerClass = LoadBalancerClass
	c.Spec.RequireAllocated = true
	c.Spec.Protocol = "TCP"
	c.Spec.ServicePort = 80
	c.Finalizers = []string{"example.org/protection"}
	return c
}
func TestClaimProtectsAfterExit(t *testing.T) {
	f, m := claimFixture(t)
	f.r.metrics = new(controllerMetrics)
	f.steps(5)
	s := f.get()
	for _, c := range []*claim{proposal("admin", s), explicit("endpoint", s)} {
		got := makeClaim(t, f, c)
		if got.Status.Result != "Reserved" {
			t.Fatal(got.Status)
		}
	}
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(3)
	if f.r.metrics.count() != 0 {
		t.Fatal("retained VIP counted as pending")
	}
	if obj, ok := m.lbs[vipA]; !ok || obj.uid != "" || len(obj.rules.Ports)+len(obj.rules.Backends) != 0 || len(m.marks[vipA]) != 2 {
		t.Fatal("unsafe exit", obj)
	}
	s.UID = "replacement"
	s.ResourceVersion = ""
	s.Finalizers = nil
	delete(s.Annotations, bindingKey)
	s.Status = core.ServiceStatus{}
	if e := f.k.Create(f.ctx, s); e != nil {
		t.Fatal(e)
	}
	f.restart()
	for range 4 {
		_ = f.step()
	}
	if m.lbs[vipA].uid != "" || hasIngress(f.get(), vipA) {
		t.Fatal("unexpected takeover")
	}
}
func TestClaimSwitchAndTransfer(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("pre", f.get()))
	if c.Status.Result != "Reserved" || m.lbs[vipA].uid != "" {
		t.Fatal(c.Status)
	}
	f.edit(func(s *core.Service) {
		delete(s.Annotations, VIP4Annotation)
		s.Annotations[VIP4ClaimAnnotation] = c.Name
	})
	f.steps(5)
	f.status(true, vipA)
	c.Spec.VIP = vipB.String()
	c.Generation += 3 // edits may coalesce before reconciliation
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	if c.Status.CurrentVIP != vipA.String() || c.Status.CandidateVIP != vipB.String() {
		t.Fatal(c.Status)
	}
	delete(m.marks, vipA)
	f.restart()
	c = runClaim(t, f, c, 1)
	if len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != string(c.UID) || m.marks[vipA][0].Generation != 1 || len(m.marks[vipB]) != 1 {
		t.Fatal("lost protection during switch", c.Status)
	}
	c.Status = receipt{}
	if err := f.k.Status().Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.restart()
	c = runClaim(t, f, c, 2)
	if c.Status.CurrentVIPGeneration != 1 || c.Status.CandidateVIP != vipB.String() {
		t.Fatal("lost switch generation", c.Status)
	}
	f.steps(6)
	f.status(true, vipB)
	c = runClaim(t, f, c, 1)
	if c.Status.RetiringVIP != vipA.String() {
		t.Fatal(c.Status)
	}
	c = runClaim(t, f, c, 3)
	if _, ok := m.lbs[vipA]; ok || c.Status.CurrentVIP != vipB.String() {
		t.Fatal("retirement", c.Status)
	}
	c.Spec.ServiceRef = nil
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	f.steps(3)
	f.status(false, vipB)
	if c.Status.Reason != "WaitingForCurrentService" {
		t.Fatal(c.Status)
	}
}
func TestFirstVerification(t *testing.T) {
	for _, mode := range []string{"no-backend", "exit", "removed", "endpoint", "candidate", "ingress"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.r.Selector = map[string]string{"missing": "yes"}
			f.steps(5)
			c := explicit("check", f.get())
			expected := "Reserved"
			switch mode {
			case "exit", "removed":
				expected = "Rejected"
				m.after = func() {
					f.edit(func(s *core.Service) {
						if mode == "exit" {
							s.Spec.Type = core.ServiceTypeClusterIP
						} else {
							s.Spec.IPFamilies = []core.IPFamily{core.IPv6Protocol}
						}
					})
				}
			case "endpoint":
				c.Spec.ServicePort++
				expected = "Rejected"
			case "candidate":
				f.request(vipB)
				f.steps(2)
				c.Spec.VIP = vipB.String()
				expected = "Pending"
			case "ingress":
				f.edit(func(s *core.Service) { s.Finalizers = nil; delete(s.Annotations, bindingKey) })
				expected = "Unknown"
			}
			if e := f.k.Create(f.ctx, c); e != nil {
				t.Fatal(e)
			}
			c = attemptClaim(t, f, c)
			if c.Status.Reason == "CheckingRequest" {
				c = attemptClaim(t, f, c)
			}
			if c.Status.Result != expected {
				t.Fatal(c.Status)
			}
		})
	}
}

func TestRestoreBeforeThirdAddress(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("moving", f.get()))
	f.edit(func(s *core.Service) {
		delete(s.Annotations, VIP4Annotation)
		s.Annotations[VIP4ClaimAnnotation] = c.Name
	})
	f.steps(5)
	c.Spec.VIP = vipB.String()
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	c.Status = receipt{}
	if e := f.k.Status().Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c.Generation++
	c.Spec.VIP = vipC.String()
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	for range 4 {
		c = runClaim(t, f, c, 1)
		if len(m.marks) > 2 {
			t.Fatal("third address acquired")
		}
	}
	if c.Status.CurrentVIP != vipA.String() || c.Status.CandidateVIP != vipC.String() {
		t.Fatal(c.Status)
	}
}
func (m *claimStore) ClaimVIPs(_ context.Context, dep, uid string) (map[netip.Addr]int64, error) {
	out := map[netip.Addr]int64{}
	for ip, marks := range m.marks {
		if m.lbs[ip].deploymentUID != dep {
			continue
		}
		for _, mark := range marks {
			if mark.UID == uid {
				out[ip] = mark.Generation
			}
		}
	}
	return out, nil
}
