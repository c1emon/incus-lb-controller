package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type unavailableNodeList struct{ client.Client }

func (c unavailableNodeList) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, nodes := list.(*corev1.NodeList); nodes {
		return context.DeadlineExceeded
	}
	return c.Client.List(ctx, list, opts...)
}

func TestWithdrawnCurrentPreservesNewSharedIngress(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	stale := f.get().Annotations[lbapi.BindingAnnotation]
	f.request(vipB)
	f.steps(2)
	f.status(true, vipB)
	f.edit(func(s *corev1.Service) { s.Annotations[lbapi.BindingAnnotation] = stale })
	owned := f.store.lbs[vipB]
	foreign := owned
	foreign.uid = "new-owner"
	f.store.lbs[vipB] = foreign
	f.steps(1)
	f.status(false)

	s := f.get()
	shared := corev1.LoadBalancerIngress{IP: vipB.String(), Hostname: "shared.example"}
	s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{shared}
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	checkShared := func(wantErr error) {
		t.Helper()
		if err := f.step(); !errors.Is(err, wantErr) {
			t.Fatalf("expected %v, got %v", wantErr, err)
		}
		s := f.get()
		entries := s.Status.LoadBalancer.Ingress
		if len(entries) != 1 || entries[0].IP != shared.IP || entries[0].Hostname != shared.Hostname || entries[0].IPMode != nil ||
			confirmedPublication(s, vipB) || meta.IsStatusConditionTrue(s.Status.Conditions, lbapi.ConditionIPRequestSatisfied) {
			t.Fatalf("claimed or changed shared ingress: %+v", s.Status)
		}
	}
	f.store.subnetErr = context.DeadlineExceeded
	checkShared(context.DeadlineExceeded)
	f.store.subnetErr = nil
	f.r.Client = unavailableNodeList{f.k}
	checkShared(context.DeadlineExceeded)
	f.r.Client = f.k
	checkShared(incus.ErrConflict)
	if f.store.lbs[vipB].uid != foreign.uid {
		t.Fatal("changed the foreign Incus owner")
	}
	f.store.lbs[vipB] = owned
	f.steps(1)
	f.status(true, vipB)
}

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
				c := meta.FindStatusCondition(s.Status.Conditions, lbapi.ConditionIPRequestSatisfied)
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
	for _, tc := range []struct {
		name            string
		restored, keepA bool
	}{
		{"reserved candidate", false, false},
		{"restored current only", true, false},
		{"restored current with overlapping ingress", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			old := f.get().Annotations[lbapi.BindingAnnotation]
			f.request(vipB)
			f.steps(1)
			f.beforePublication(vipB, func() {
				f.edit(func(s *corev1.Service) { s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal })
			})
			if err := f.step(); !apierrors.IsConflict(err) {
				t.Fatalf("expected candidate publication conflict, got %v", err)
			}
			s := f.get()
			s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: vipB.String()}}
			if tc.keepA {
				s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: vipA.String()})
			}
			if err := f.k.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			if tc.restored {
				f.edit(func(s *corev1.Service) { s.Annotations[lbapi.BindingAnnotation] = old })
			}
			f.restart()
			f.steps(4)
			if f.store.lbs[vipA].uid == "" || !hasIngress(f.get(), vipA) || !hasIngress(f.get(), vipB) || !confirmedPublication(f.get(), vipA) || len(f.store.lbs[vipB].rules.Ports) != 0 {
				t.Fatal("candidate with no local endpoints replaced A")
			}
			f.edit(func(s *corev1.Service) { s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster })
			f.steps(4)
			f.status(true, vipB)
		})
	}
}

func TestPartialPublicationSurvivesMetadataConflict(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	foreign := foreignLB("another-service")
	f.store.lbs[vip6] = foreign
	f.edit(func(s *corev1.Service) {
		s.Spec.IPFamilies = append(s.Spec.IPFamilies, corev1.IPv6Protocol)
		s.Annotations[lbapi.VIP4Annotation], s.Annotations[lbapi.VIP6Annotation] = vipB.String(), vip6.String()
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

func TestClearedIngressRetainsPublicationDuringDiscoveryFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed netip.Addr
	}{
		{"stable current", vipA},
		{"published candidate before rotation", vipB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			if tc.committed == vipB {
				f.request(vipB)
				f.steps(2)
			}
			f.status(true, tc.committed)
			s := f.get()
			s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: "shared.example"}}
			if err := f.k.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			f.restart()
			f.store.subnetErr = context.DeadlineExceeded
			if tc.committed == vipB {
				f.steps(1) // Checkpoint the already acknowledged switch.
			}
			if err := f.step(); err == nil {
				t.Fatal("expected discovery failure")
			}
			s = f.get()
			if !confirmedPublication(s, tc.committed) || len(s.Status.LoadBalancer.Ingress) != 1 || s.Status.LoadBalancer.Ingress[0].Hostname != "shared.example" {
				t.Fatalf("lost publication evidence or changed shared ingress: %+v", s.Status)
			}
			// The next authoritative read proves the address belongs elsewhere.
			f.store.subnetErr = nil
			f.store.lbs[tc.committed] = foreignLB("another-service")
			if err := f.step(); err == nil {
				t.Fatal("expected ownership conflict")
			}
			s = f.get()
			if confirmedPublication(s, tc.committed) || len(s.Status.LoadBalancer.Ingress) != 1 || s.Status.LoadBalancer.Ingress[0].Hostname != "shared.example" {
				t.Fatalf("retained a lost publication or changed shared ingress: %+v", s.Status)
			}
		})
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
				f.store.lbs[vipB] = foreignLB("another-service")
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

func TestCommittedCandidateSurvivesRestoredOldIngress(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		keepB, reassignA, restoreBinding bool
	}{
		{"old address only", false, false, false},
		{"both addresses", true, false, false},
		{"reassigned old address", true, true, false},
		{"old binding and old address", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			oldBinding := f.get().Annotations[lbapi.BindingAnnotation]
			f.request(vipB)
			f.steps(2)
			f.status(true, vipB)
			s := f.get()
			if !tc.keepB {
				s.Status.LoadBalancer.Ingress = nil
			}
			s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: vipA.String()})
			if err := f.k.Status().Update(f.ctx, s); err != nil {
				t.Fatal(err)
			}
			if tc.reassignA {
				f.store.lbs[vipA] = foreignLB("another-service")
			}
			if tc.restoreBinding {
				f.edit(func(s *corev1.Service) { s.Annotations[lbapi.BindingAnnotation] = oldBinding })
			}
			f.restart()
			f.steps(4)
			s = f.get()
			if !confirmedPublication(s, vipB) || !hasIngress(s, vipB) || hasIngress(s, vipA) != tc.reassignA {
				t.Fatalf("unexpected restored ingress %v", s.Status.LoadBalancer.Ingress)
			}
			if old, found := f.store.lbs[vipA]; found != tc.reassignA || found && old.uid != "another-service" {
				t.Fatal("retirement did not respect current ownership")
			}
		})
	}
}

func TestRecoveredBindingWithdrawsReassignedPublication(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	old := f.get().Annotations[lbapi.BindingAnnotation]
	f.request(vipB)
	f.steps(5)
	f.status(true, vipB)
	foreign := f.store.lbs[vipB]
	foreign.uid = "another-service"
	f.store.lbs[vipB] = foreign
	f.edit(func(s *corev1.Service) { s.Annotations[lbapi.BindingAnnotation] = old })
	f.store.lbs[vipC] = foreign
	f.request(vipC)
	f.restart()
	for range 5 {
		_ = f.step() // C is occupied.
		if f.store.created[vipA] != 1 || hasIngress(f.get(), vipA) {
			t.Fatal("recreated or published the retired VIP during recovery")
		}
	}
	if hasIngress(f.get(), vipB) {
		t.Fatal("continued advertising reassigned B while C was pending")
	}
	delete(f.store.lbs, vipC)
	for range 7 {
		_ = f.step()
	}
	f.steps(1)
	f.status(true, vipC)
	if f.store.lbs[vipB].uid != foreign.uid || len(f.store.lbs[vipB].rules.Ports) == 0 {
		t.Fatal("withdrawing stale publication modified the other owner's LB")
	}
}

func appendIngress(t *testing.T, f *reconcileFixture, ip netip.Addr) {
	t.Helper()
	s := f.get()
	s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: ip.String()})
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
}

func TestForeignCandidateIngress(t *testing.T) {
	for _, action := range []string{"delete", "release", "withdraw request"} {
		t.Run(action, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.steps(3)
			foreign := f.store.lbs[vipA]
			foreign.uid = "other"
			f.store.lbs[vipB] = foreign
			appendIngress(t, f, vipB)
			f.request(vipB)
			f.steps(1)
			f.restart()
			if err := f.step(); err == nil || !hasIngress(f.get(), vipA) || !hasIngress(f.get(), vipB) {
				t.Fatal("expected candidate conflict with both status entries retained")
			}
			f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
			f.steps(2)
			if len(f.store.lbs[vipA].rules.Ports) != 0 || len(f.store.lbs[vipB].rules.Ports) == 0 || !hasIngress(f.get(), vipB) {
				t.Fatal("restriction changed foreign ingress or left current open")
			}
			switch action {
			case "delete":
				f.edit(func(s *corev1.Service) {
					s.Spec.Type = corev1.ServiceTypeClusterIP
					s.Spec.LoadBalancerClass = nil
				})
				f.steps(1)
				s := f.get()
				if hasIngress(s, vipA) || !hasIngress(s, vipB) || slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) || len(f.store.lbs) != 1 {
					t.Fatal("class exit lost foreign ingress or left cleanup pending")
				}
			case "release":
				delete(f.store.lbs, vipB)
				f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = nil })
				f.steps(5)
				f.status(true, vipB)
			case "withdraw request":
				f.request(vipA)
				f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = nil })
				f.steps(4)
				if !hasIngress(f.get(), vipA) || !hasIngress(f.get(), vipB) || f.store.lbs[vipB].uid != "other" {
					t.Fatal("withdrawing candidate modified foreign ingress or object")
				}
			}
		})
	}
}

func TestReassignedRetiringIngressDoesNotBlockExit(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(3)
	f.request(vipB)
	f.steps(3)
	foreign := f.store.lbs[vipA]
	foreign.uid = "other"
	f.store.lbs[vipA] = foreign
	appendIngress(t, f, vipA)
	f.edit(func(s *corev1.Service) {
		s.Spec.Type = corev1.ServiceTypeClusterIP
		s.Spec.LoadBalancerClass = nil
	})
	f.steps(1)
	s := f.get()
	if slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) || !hasIngress(s, vipA) || hasIngress(s, vipB) || len(f.store.lbs) != 1 || f.store.lbs[vipA].uid != "other" {
		t.Fatal("reassigned retiring address blocked exit or changed foreign state")
	}
}
