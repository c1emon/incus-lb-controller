package controller

import (
	"context"
	"net/netip"
	"sync"
	"testing"

	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type claimStore struct {
	*testLBStore
	marks   map[netip.Addr][]incus.Mark
	blocked netip.Addr
	after   func()
}

func (m *claimStore) Unresolved(a netip.Addr) bool { return a == m.blocked }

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
	var nodes corev1.NodeList
	if e := f.k.List(f.ctx, &nodes); e != nil {
		t.Fatal(e)
	}
	if e := v.AddToScheme(f.k.Scheme()); e != nil {
		t.Fatal(e)
	}
	f.k = fake.NewClientBuilder().WithScheme(f.k.Scheme()).WithStatusSubresource(&claim{}, &corev1.Service{}).WithObjects(f.get(), &nodes.Items[0]).Build()
	m := &claimStore{testLBStore: f.store, marks: map[netip.Addr][]incus.Mark{}}
	f.marks = m.marks
	f.r.Client = f.k
	f.r.Reader = f.k
	f.r.Store = m
	return f, m
}

func proposal(name string, s *corev1.Service) *claim {
	c := &claim{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Generation: 1}, Spec: v.VIPReservationClaimSpec{VIP: vipA.String(), ReleasePolicy: "OnDelete"}}
	if s != nil {
		c.Spec.ServiceRef = &v.ServiceReference{Namespace: s.Namespace, Name: s.Name, UID: s.UID}
	}
	return c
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

func explicit(name string, s *corev1.Service) *claim {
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

type failedVIPRead struct{ *claimStore }

func (m failedVIPRead) ReadVIP(context.Context, string, netip.Addr) (incus.Snapshot, error) {
	return incus.Snapshot{}, context.DeadlineExceeded
}

func attemptClaim(t *testing.T, f *reconcileFixture, c *claim) *claim {
	t.Helper()
	_, _ = f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: c.Name}})
	return runClaim(t, f, c, 0)
}

func misroute(t *testing.T, f *reconcileFixture, m *claimStore) {
	t.Helper()
	other := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "apps", UID: "other"}}
	other.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
	other.Spec.Ports = []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 8443, NodePort: 32443}}
	if e := f.k.Create(f.ctx, other); e != nil {
		t.Fatal(e)
	}
	m.lbs[vipA].rules.Backends[0].TargetPort = "32443"
}

func emptyProtection(t *testing.T, f *reconcileFixture, policy string) *claim {
	t.Helper()
	f.steps(5)
	c := proposal("hold", f.get())
	if policy == "Explicit" {
		c = explicit("hold", f.get())
	}
	c = makeClaim(t, f, c)
	if c.Status.Result != "Reserved" {
		t.Fatal(c.Status)
	}
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(2)
	if policy == "Explicit" {
		c.Spec.Intent = "Release"
		c.Spec.RequestID = "remove"
		c.Generation++
		if e := f.k.Update(f.ctx, c); e != nil {
			t.Fatal(e)
		}
		c = runClaim(t, f, c, 1)
		if c.Status.Reason != releasing {
			t.Fatal(c.Status)
		}
	} else if e := f.k.Delete(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	return c
}

func TestRestartOnlySharesServerState(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	old := f.r
	old.pendingBindings[incus.Reservation{VIP: vipB}] = "DELETE"
	old.earlyReleases = new(sync.Map)
	old.earlyReleases.Store(c.UID, "early")
	old.metrics = new(controllerMetrics)
	m.blocked = vipC
	m.after = func() { t.Fatal("inherited callback") }
	f.restart()
	r, e := f.r.view(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	if r.Client == old.Client || r.Store == old.Store || r.metrics == old.metrics || r.earlyReleases != nil || r.unresolved(vipB) || r.unresolved(vipC) {
		t.Fatal("inherited process-local evidence")
	}
	if !confirmedPublication(f.get(), vipA) || len(r.claims) != 1 {
		t.Fatal("lost Kubernetes state")
	}
	snap, e := r.snapshots.ReadVIP(f.ctx, r.DeploymentUID, vipA)
	if e != nil || snap.Index(string(c.UID)) < 0 || snap.Owner != r.serviceOwner(f.get()) {
		t.Fatal("lost Incus state", e)
	}
}
