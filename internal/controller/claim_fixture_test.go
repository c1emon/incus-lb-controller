package controller

import (
	"context"
	"net/netip"
	"sync"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func claimFixture(t *testing.T) (*reconcileFixture, *testLBStore) {
	t.Helper()
	f := newReconcileFixture(t)
	return f, f.store
}

func proposal(name string, s *corev1.Service) *claim {
	c := &claim{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Generation: 1}, Spec: lbapi.VIPReservationClaimSpec{VIP: vipA.String(), ReleasePolicy: lbapi.ReleasePolicyOnDelete}}
	if s != nil {
		c.Spec.ServiceRef = &lbapi.ServiceReference{Namespace: s.Namespace, Name: s.Name, UID: s.UID}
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
	c.Spec.ReleasePolicy = lbapi.ReleasePolicyExplicit
	c.Spec.Requester = "consumer"
	c.Spec.Intent = lbapi.IntentReserve
	c.Spec.RequestID = "one"
	c.Spec.LoadBalancerClass = lbapi.LoadBalancerClass
	c.Spec.RequireAllocated = true
	c.Spec.Protocol = lbapi.ProtocolTCP
	c.Spec.ServicePort = 80
	c.Finalizers = []string{"example.org/protection"}
	return c
}

func (m *testLBStore) ClaimVIPs(_ context.Context, dep, uid string) (map[netip.Addr]int64, error) {
	out := map[netip.Addr]int64{}
	for ip, marks := range m.marks {
		for _, mark := range marks {
			if mark.UID == uid {
				if m.lbs[ip].deploymentUID != dep {
					return nil, incus.ErrConflict
				}
				out[ip] = mark.Generation
			}
		}
	}
	return out, nil
}

type failedVIPRead struct{ *testLBStore }

func (m failedVIPRead) ReadVIP(context.Context, string, netip.Addr) (incus.Snapshot, error) {
	return incus.Snapshot{}, context.DeadlineExceeded
}

func attemptClaim(t *testing.T, f *reconcileFixture, c *claim) *claim {
	t.Helper()
	_, _ = f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: c.Name}})
	return runClaim(t, f, c, 0)
}

func misroute(t *testing.T, f *reconcileFixture, m *testLBStore) {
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
	if policy == lbapi.ReleasePolicyExplicit {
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
	if policy == lbapi.ReleasePolicyExplicit {
		c.Spec.Intent = lbapi.IntentRelease
		c.Spec.RequestID = "remove"
		c.Generation++
		if e := f.k.Update(f.ctx, c); e != nil {
			t.Fatal(e)
		}
		c = runClaim(t, f, c, 1)
		if c.Status.Reason != lbapi.ReasonReleaseInProgress {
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
	snap, e := r.Store.ReadVIP(f.ctx, r.DeploymentUID, vipA)
	if e != nil || snap.Index(string(c.UID)) < 0 || snap.Owner != r.serviceOwner(f.get()) {
		t.Fatal("lost Incus state", e)
	}
}
