package controller

import (
	"context"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestNodePortReuseRequiresSameFamily(t *testing.T) {
	f, m := claimFixture(t)
	f.r.WatchNamespaces = nil
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP6Annotation] = vip6.String()
	})
	f.steps(5)
	a := makeClaim(t, f, explicit("v4", f.get()))
	b := explicit("v6", f.get())
	b.Spec.VIP = vip6.String()
	b = makeClaim(t, f, b)
	if a.Status.Result != "Reserved" || b.Status.Result != "Reserved" {
		t.Fatal(a.Status, b.Status)
	}
	f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort++ })
	other := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "apps", UID: "other"}}
	other.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
	other.Spec.Ports = []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 8000, NodePort: 31080}}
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

func TestScopedRemovedListenerMayHaveBeenReused(t *testing.T) {
	for _, claimFirst := range []bool{false, true} {
		f, m := claimFixture(t)
		f.edit(func(s *corev1.Service) {
			s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "udp", Protocol: lbapi.ProtocolUDP, Port: 80, NodePort: 31081})
		})
		f.steps(5)
		tcp := makeClaim(t, f, explicit("tcp", f.get()))
		udp := explicit("udp", f.get())
		udp.Spec.Protocol = lbapi.ProtocolUDP
		udp = makeClaim(t, f, udp)
		f.edit(func(s *corev1.Service) { s.Spec.Ports = s.Spec.Ports[1:] })
		other := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "outside", Name: "other", UID: "other"}}
		other.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
		other.Spec.Ports = []corev1.ServicePort{{Protocol: lbapi.ProtocolTCP, Port: 443, NodePort: 31080}}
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

func TestPendingEndpointDoesNotReportSuccess(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	_ = makeClaim(t, f, explicit("endpoint", f.get()))
	f.edit(func(s *corev1.Service) {
		s.Spec.Ports[0].NodePort++
		s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "udp", Protocol: lbapi.ProtocolUDP, Port: 80, NodePort: 31082})
	})
	_ = f.step()
	if len(m.lbs[vipA].rules.Ports) != 1 || m.lbs[vipA].rules.Ports[0].Protocol != "udp" || !hasIngress(f.get(), vipA) || m.marks[vipA][0].InvalidationPending != "Unverified" {
		t.Fatal("missing UDP or pending TCP", m.lbs[vipA], m.marks[vipA])
	}
	for _, cond := range f.get().Status.Conditions {
		if cond.Type == lbapi.ConditionReconciled && cond.Status == "False" {
			return
		}
	}
	t.Fatal("reported sync success with a blocked TCP listener")
}

func TestClaimDetectsMisrouteWithoutWaitingForResync(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("hold", f.get()))
	misroute(t, f, m)
	notified := false
	f.r.notify = func(_ context.Context, keys []string, _ client.ObjectKey) {
		notified = len(keys) == 1 && keys[0] == vipA.String()
	}
	c = attemptClaim(t, f, c)
	if !notified || c.Status.Result != "Invalidated" || len(m.lbs[vipA].rules.Ports) > 0 {
		t.Fatal("delayed misroute report", c.Status)
	}
}

type conflictOnce struct {
	*testLBStore
	failed bool
}

func (m *conflictOnce) Commit(ctx context.Context, a, b incus.Snapshot, uid string) error {
	if !m.failed {
		m.failed = true
		return incus.ErrConflict
	}
	return m.testLBStore.Commit(ctx, a, b, uid)
}

func TestMisdirectionAtConfirmationAndRepair(t *testing.T) {
	for _, mode := range []string{"first", "conflict", "terminating"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := explicit("endpoint", f.get())
			if mode == "first" {
				misroute(t, f, m)
				if e := f.k.Create(f.ctx, c); e != nil {
					t.Fatal(e)
				}
				c = attemptClaim(t, f, c)
				if c.Status.Result == "Reserved" || len(m.lbs[vipA].rules.Ports) > 0 {
					t.Fatal("unsafe first confirmation", c.Status)
				}
				return
			}
			c = makeClaim(t, f, c)
			misroute(t, f, m)
			if mode == "conflict" {
				f.r.Store = &conflictOnce{testLBStore: m}
			} else {
				if e := f.k.Delete(f.ctx, c); e != nil {
					t.Fatal(e)
				}
				c = runClaim(t, f, c, 0)
				if c.Generation == 1 {
					c.Generation++
					if e := f.k.Update(f.ctx, c); e != nil {
						t.Fatal(e)
					}
				}
				delete(m.marks, vipA)
			}
			_ = f.step()
			f.restart()
			for range 4 {
				c = attemptClaim(t, f, c)
			}
			if c.Status.Result != "Invalidated" {
				t.Fatal("interruption erased", c.Status)
			}
		})
	}
}

func TestUnrelatedEndpointSurvivesStopConflict(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	old := m.lbs[vipA]
	if e := f.k.Delete(f.ctx, f.get()); e != nil {
		t.Fatal(e)
	}
	f.steps(2)
	old.rules.Ports[0].Protocol = "udp"
	o := m.lbs[vipA]
	o.rules = old.rules
	m.lbs[vipA] = o
	f.r.Store = &conflictOnce{testLBStore: m}
	c = attemptClaim(t, f, c)
	if c.Status.Result == "Invalidated" {
		t.Fatal("412 misclassified as foreign ownership")
	}
}

func TestPublishedNodePortChange(t *testing.T) {
	for _, firstKey := range []string{"claim", "service"} {
		t.Run(firstKey, func(t *testing.T) {
			f, m := claimFixture(t)
			// All Services are visible, so the old NodePort can be checked for reuse.
			f.r.WatchNamespaces = nil
			f.steps(5)
			c := makeClaim(t, f, explicit("endpoint", f.get()))
			f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort++; s.Generation++ })
			if firstKey == "claim" {
				c = attemptClaim(t, f, c)
			}
			for range 3 {
				_ = f.step()
				c = attemptClaim(t, f, c)
			}
			if c.Status.Result != "Reserved" || len(m.lbs[vipA].rules.Backends) != 1 || m.lbs[vipA].rules.Backends[0].TargetPort != "31081" {
				t.Fatal("normal port change blocked", c.Status)
			}
		})
	}
}

func TestScopedBackendMismatchDoesNotInventRecipient(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	m.lbs[vipA].rules.Backends[0].TargetPort = "32443"
	_ = f.step()
	c = attemptClaim(t, f, c)
	if c.Status.Result != "Unknown" || len(m.lbs[vipA].rules.Ports) != 0 || m.marks[vipA][0].InvalidationPending != "Unverified" {
		t.Fatal("unattributed traffic lost", c.Status)
	}
}
