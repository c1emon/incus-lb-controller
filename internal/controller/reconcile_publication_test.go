package controller

import (
	"net/netip"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
)

func TestExternalReplacementCannotCommitCandidate(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "current status"
		if legacy {
			name = "legacy status"
		}
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			f.request(vipB)
			f.steps(1)
			foreign := f.store.lbs[vipA]
			foreign.uid = "another-service"
			f.store.lbs[vipB] = foreign
			s := f.get()
			s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: vipB.String()}}
			if legacy {
				c := meta.FindStatusCondition(s.Status.Conditions, requestCondition)
				c.Message, _, _ = strings.Cut(c.Message, "\n")
			}
			if err := f.k.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort = 31081 })
			f.restart()
			for range 4 {
				_ = f.step() // The external LB continues to occupy B.
			}
			s = f.get()
			current := f.store.lbs[vipA]
			if len(current.rules.Backends) != 1 || current.rules.Backends[0].TargetPort != "31081" ||
				!hasIngress(s, vipA) || !hasIngress(s, vipB) || confirmedPublication(s, vipB) ||
				f.store.lbs[vipB].uid != foreign.uid || len(f.store.lbs[vipB].rules.Ports) != 1 {
				t.Fatal("foreign status replacement disrupted A or acknowledged foreign B")
			}
			delete(f.store.lbs, vipB)
			f.steps(4)
			f.status(true, vipB)
		})
	}
}

func TestUncommittedOwnedCandidateRequiresReadyBackends(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.request(vipB)
	f.steps(1)
	f.store.afterEnsure = func(ip netip.Addr) {
		if ip == vipB {
			f.edit(func(s *corev1.Service) { s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal })
		}
	}
	if err := f.step(); !apierrors.IsConflict(err) {
		t.Fatalf("expected candidate publication conflict, got %v", err)
	}
	f.store.afterEnsure = nil
	s := f.get()
	s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: vipB.String()}}
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.restart()
	f.steps(4)
	if f.store.lbs[vipA].uid == "" || !hasIngress(f.get(), vipA) || confirmedPublication(f.get(), vipB) {
		t.Fatal("candidate with no local endpoints replaced A")
	}
	f.edit(func(s *corev1.Service) { s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster })
	f.steps(4)
	f.status(true, vipB)
}

func TestPartialPublicationSurvivesMetadataConflict(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	foreign := storedLB{uid: "another-service"}
	f.store.lbs[vip6] = foreign
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[VIPsAnnotation] = vipB.String() + "," + vip6.String()
	})
	f.steps(1)
	if err := f.step(); err == nil {
		t.Fatal("expected IPv6 ownership conflict")
	}
	f.status(false, vipB)
	f.r.Client = recoveryWriteConflict{f.k}
	if err := f.step(); !apierrors.IsConflict(err) {
		t.Fatalf("expected metadata conflict after publication, got %v", err)
	}
	f.r.Client = f.k
	f.store.lbs[vipB] = foreign
	f.restart()
	f.steps(1)
	if err := f.step(); err == nil {
		t.Fatal("expected lost IPv4 ownership")
	}
	if _, exists := f.store.lbs[vipA]; exists || hasIngress(f.get(), vipB) || f.store.lbs[vipB].uid != foreign.uid {
		t.Fatal("lost the completed IPv4 publication after checkpoint conflict")
	}
}

func TestCommittedCandidateSurvivesClearedIngress(t *testing.T) {
	for _, reassigned := range []bool{false, true} {
		name := "still owned"
		if reassigned {
			name = "reassigned"
		}
		t.Run(name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			f.request(vipB)
			f.steps(2)
			f.status(true, vipB)
			s := f.get()
			s.Status.LoadBalancer.Ingress = nil
			if err := f.k.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			if reassigned {
				f.store.lbs[vipB] = storedLB{uid: "another-service"}
			}
			f.request(vipC)
			f.restart()
			f.steps(1)
			b, err := f.r.loadBinding(f.get())
			if err != nil {
				t.Fatal(err)
			}
			fb := b.Families[corev1.IPv4Protocol]
			if fb.Current != vipB || fb.Retiring != vipA || fb.Candidate.IsValid() {
				t.Fatalf("lost committed rotation: %+v", fb)
			}
			if reassigned {
				if err := f.step(); err == nil || f.store.lbs[vipB].uid != "another-service" {
					t.Fatal("expected conflict with reassigned B")
				}
				f.status(false)
			} else {
				f.steps(1)
				f.status(false, vipB)
				if f.store.created[vipB] != 1 {
					t.Fatal("recreated committed B")
				}
			}
			if _, exists := f.store.lbs[vipA]; exists {
				t.Fatal("previously retired A was restored")
			}
			// A reassigned B can still report a conflict on the pass that
			// configures and publishes C. Its foreign LB must survive retirement.
			f.steps(1)
			if err := f.step(); (err != nil) != reassigned {
				t.Fatalf("unexpected switch result: %v", err)
			}
			f.steps(3)
			f.status(true, vipC)
			if reassigned && f.store.lbs[vipB].uid != "another-service" {
				t.Fatal("retired another Service's LB")
			}
		})
	}
}
