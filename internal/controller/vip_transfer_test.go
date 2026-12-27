package controller

import (
	"context"
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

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

func TestTransferUnpublishedCandidate(t *testing.T) {
	for _, mode := range []string{"reference", "direct", "removed", "rolled-reference", "rolled-direct", "rolled-deleted", "rolled-blocked"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			successor := f.get()
			successor.UID = "new"
			successor.Name = "successor"
			successor.ResourceVersion = ""
			successor.Spec.Ports[0].NodePort++
			successor.Annotations[lbapi.VIP4Annotation] = vipB.String()
			f.steps(5)
			checkpoint := f.get().Annotations[lbapi.BindingAnnotation]
			c := proposal("reserved", f.get())
			c.Spec.VIP = vipB.String()
			c = makeClaim(t, f, c)
			f.edit(func(s *corev1.Service) {
				s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
				if mode == "reference" || mode == "rolled-reference" || mode == "rolled-deleted" {
					delete(s.Annotations, lbapi.VIP4Annotation)
					s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
				} else {
					s.Annotations[lbapi.VIP4Annotation] = vipB.String()
				}
			})
			f.steps(4)
			if m.lbs[vipB].uid != string(f.get().UID) || confirmedPublication(f.get(), vipB) {
				t.Fatal("missing unpublished candidate")
			}
			expectedMarks := 1
			if mode == "rolled-deleted" {
				expectedMarks = 0
				if err := f.k.Delete(f.ctx, c); err != nil {
					t.Fatal(err)
				}
				if _, err := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c)}); err != nil {
					t.Fatal(err)
				}
			} else {
				c.Spec.ServiceRef = proposal("new", successor).Spec.ServiceRef
				c.Generation++
				if err := f.k.Update(f.ctx, c); err != nil {
					t.Fatal(err)
				}
				c = runClaim(t, f, c, 2)
			}
			if mode == "removed" {
				f.edit(func(s *corev1.Service) { delete(s.Annotations, lbapi.VIP4Annotation) })
			}
			if mode == "rolled-reference" || mode == "rolled-direct" || mode == "rolled-deleted" || mode == "rolled-blocked" {
				f.edit(func(s *corev1.Service) { s.Annotations[lbapi.BindingAnnotation] = checkpoint })
			}
			if err := f.k.Create(f.ctx, successor); err != nil {
				t.Fatal(err)
			}
			f.restart()
			if mode == "rolled-blocked" {
				f.edit(func(s *corev1.Service) {
					s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
					s.Annotations[lbapi.VIP4Annotation] = vipC.String()
				})
				peer := f.r.Store.(*testLBStore)
				f.r.Store = blockedDetach{peer}
				for range 4 {
					_ = f.step()
					if _, exists := m.lbs[vipC]; exists || !confirmedPublication(f.get(), vipA) || m.lbs[vipB].uid == "" {
						t.Fatal("acquired third address before cleanup")
					}
				}
				f.restart()
				f.steps(6)
				f.status(true, vipC)
				return
			}
			for range 3 {
				_ = f.step()
			}
			b, e := f.r.loadBinding(f.get())
			if e != nil || b == nil || b.Families[corev1.IPv4Protocol].Current != vipA || b.Families[corev1.IPv4Protocol].Candidate.IsValid() || m.lbs[vipB].uid != "" || len(m.marks[vipB]) != expectedMarks {
				t.Fatal("old candidate retained", e, m.lbs[vipB])
			}
			f.req.NamespacedName = client.ObjectKeyFromObject(successor)
			f.steps(5)
			if !confirmedPublication(f.get(), vipB) || m.lbs[vipB].uid != "new" {
				t.Fatal("successor cannot acquire")
			}
		})
	}
}

func TestRolledBackCurrentCannotReopenTransferredCandidate(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	old := f.get().Annotations[lbapi.BindingAnnotation]
	x := proposal("source", f.get())
	x.Spec.VIP = vipB.String()
	x = makeClaim(t, f, x)
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = x.Name
	})
	f.steps(6)
	if err := f.k.Delete(f.ctx, x); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(x)}); err != nil {
		t.Fatal(err)
	}
	y := makeClaim(t, f, proposal("destination", f.get()))
	f.edit(func(s *corev1.Service) {
		s.Annotations[lbapi.VIP4ClaimAnnotation] = y.Name
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	})
	f.steps(4)
	if !confirmedPublication(f.get(), vipB) || m.lbs[vipA].uid == "" || len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("candidate fixture")
	}
	y.Spec.ServiceRef.UID = "other"
	y.Generation++
	if err := f.k.Update(f.ctx, y); err != nil {
		t.Fatal(err)
	}
	y = runClaim(t, f, y, 2)
	if y.Status.Reason != "WaitingForCurrentService" {
		t.Fatal(y.Status)
	}
	f.edit(func(s *corev1.Service) {
		s.Annotations[lbapi.BindingAnnotation] = old
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
	})
	f.restart()
	for range 4 {
		_ = f.step()
		if len(m.lbs[vipA].rules.Ports) != 0 {
			t.Fatal("reopened a transferred candidate")
		}
	}
}

type blockedDetach struct{ *testLBStore }

func (s blockedDetach) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if n.VIP == vipB {
		return &incus.CommitError{Outcome: incus.Unsent, Err: context.DeadlineExceeded}
	}
	return s.testLBStore.Commit(ctx, old, n, uid)
}

func TestTransferWhileSwitchAwaitingCheckpoint(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("move", f.get()))
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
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
	c.Spec.ServiceRef.UID = "next"
	c.Generation++
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.restart()
	_ = f.step()
	if len(m.lbs[vipA].rules.Ports) == 0 || len(m.lbs[vipB].rules.Ports) != 0 {
		t.Fatal("lost confirmed old listener during transfer")
	}
}

func TestRepeatedMoveCannotReusePreviousClaimPublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	historical := f.get().Annotations[lbapi.BindingAnnotation]
	x := proposal("source", f.get())
	x.Spec.VIP = vipB.String()
	x = makeClaim(t, f, x)
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = x.Name
	})
	f.steps(6)
	f.status(true, vipB)
	move := func(ip netip.Addr, rounds int) {
		x.Generation++
		x.Spec.VIP = ip.String()
		if err := f.k.Update(f.ctx, x); err != nil {
			t.Fatal(err)
		}
		x = runClaim(t, f, x, rounds)
	}
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.VIP4ClaimAnnotation)
		s.Annotations[lbapi.VIP4Annotation] = vipA.String()
		s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	})
	move(vipA, 3)
	f.steps(4)
	if !confirmedPublication(f.get(), vipB) || m.lbs[vipA].uid == "" || len(m.lbs[vipA].rules.Ports) > 0 {
		t.Fatal("expected unpublished candidate A", x.Status)
	}
	f.edit(func(s *corev1.Service) {
		s.Annotations[lbapi.BindingAnnotation] = historical
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = x.Name
	})
	move(vipB, 1)
	if x.Status.CurrentVIP != vipA.String() || x.Status.CandidateVIP != vipB.String() {
		t.Fatal("unexpected move", x.Status)
	}
	x.Spec.ServiceRef.UID = "next"
	x.Generation++
	if err := f.k.Update(f.ctx, x); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *corev1.Service) { s.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster })
	f.restart()
	for range 3 {
		_ = f.step()
		if len(m.lbs[vipA].rules.Ports) > 0 {
			t.Fatal("old B publication authorized a new A allocation")
		}
	}
}
