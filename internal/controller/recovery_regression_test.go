package controller

import (
	"context"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type offlineInventory struct{ failedVIPRead }

func (offlineInventory) Reservations(context.Context, string) ([]incus.Reservation, error) {
	return nil, context.DeadlineExceeded
}

func TestInventoryFailureWithdrawsSuccess(t *testing.T) {
	f, _ := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, explicit("endpoint", f.get()))
	if c.Status.Result != "Reserved" {
		t.Fatal(c.Status)
	}
	for range 2 {
		f.r.Store = offlineInventory{failedVIPRead{f.r.Store.(*claimStore)}}
		c = attemptClaim(t, f, c)
		if c.Status.Result != "Unknown" || c.Status.Reason != previous {
			t.Fatal("stale receipt", c.Status)
		}
		f.restart()
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Reserved" {
		t.Fatal(c.Status)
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
			successor.Annotations[VIP4Annotation] = vipB.String()
			f.steps(5)
			checkpoint := f.get().Annotations[bindingKey]
			c := proposal("reserved", f.get())
			c.Spec.VIP = vipB.String()
			c = makeClaim(t, f, c)
			f.edit(func(s *core.Service) {
				s.Spec.ExternalTrafficPolicy = core.ServiceExternalTrafficPolicyLocal
				if mode == "reference" || mode == "rolled-reference" || mode == "rolled-deleted" {
					delete(s.Annotations, VIP4Annotation)
					s.Annotations[VIP4ClaimAnnotation] = c.Name
				} else {
					s.Annotations[VIP4Annotation] = vipB.String()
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
				f.edit(func(s *core.Service) { delete(s.Annotations, VIP4Annotation) })
			}
			if mode == "rolled-reference" || mode == "rolled-direct" || mode == "rolled-deleted" || mode == "rolled-blocked" {
				f.edit(func(s *core.Service) { s.Annotations[bindingKey] = checkpoint })
			}
			if err := f.k.Create(f.ctx, successor); err != nil {
				t.Fatal(err)
			}
			f.restart()
			if mode == "rolled-blocked" {
				f.edit(func(s *core.Service) {
					s.Spec.ExternalTrafficPolicy = core.ServiceExternalTrafficPolicyCluster
					s.Annotations[VIP4Annotation] = vipC.String()
				})
				peer := f.r.Store.(*claimStore)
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
			if e != nil || b == nil || b.Families[core.IPv4Protocol].Current != vipA || b.Families[core.IPv4Protocol].Candidate.IsValid() || m.lbs[vipB].uid != "" || len(m.marks[vipB]) != expectedMarks {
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
func TestUnmarkedReservationRequiresEvidence(t *testing.T) {
	f, m := claimFixture(t)
	c := makeClaim(t, f, proposal("admin", f.get()))
	delete(m.marks, vipA)
	r, e := f.r.view(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	snap, e := m.ReadVIP(f.ctx, f.r.DeploymentUID, vipA)
	if e != nil {
		t.Fatal(e)
	}
	if e = r.access(f.ctx, snap, claimSet{}, f.get(), nil); e == nil {
		t.Fatal("unmarked reservation available to new applicant")
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Result != "Reserved" || len(m.marks[vipA]) != 1 || m.marks[vipA][0].UID != string(c.UID) {
		t.Fatal("did not restore verified protection")
	}
}

func TestUnmarkedRecoveryRespectsPublishedOwner(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := makeClaim(t, f, proposal("hold", f.get()))
	c.Spec.ServiceRef.UID = "replacement"
	c.Generation++
	if e := f.k.Update(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 2)
	m.lbs[vipA] = storedLB{deploymentUID: f.r.DeploymentUID}
	delete(m.marks, vipA)
	c = attemptClaim(t, f, c)
	if len(m.marks[vipA]) != 0 || c.Status.Result == "Reserved" {
		t.Fatal("obscured loss of current owner", c.Status)
	}
}
