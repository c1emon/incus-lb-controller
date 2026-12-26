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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"
)

type claimStore struct {
	*testLBStore
	marks   map[netip.Addr][]incus.Mark
	blocked netip.Addr
	after   func()
}

func (m *claimStore) Unresolved(a netip.Addr) bool { return a == m.blocked }
func (m *claimStore) ReadVIP(ctx context.Context, d string, a netip.Addr) (incus.Snapshot, error) {
	o, ok := m.lbs[a]
	if !ok {
		o.deploymentUID = d
	}
	if o.deploymentUID != d {
		return incus.Snapshot{}, incus.ErrConflict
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
