package controller

import (
	"context"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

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

func TestRecreatedClaimCannotAcknowledgeOldPublication(t *testing.T) {
	for _, rollback := range []string{"intact", "previous", "lost", "lost-absent", "lost-foreign", "same-address", "foreign", "absent", "ownerless"} {
		t.Run(rollback, func(t *testing.T) {
			f, m := claimFixture(t)
			var historic string
			if rollback == "same-address" {
				f.request(vipB)
				f.steps(5)
				historic = f.get().Annotations[lbapi.BindingAnnotation]
				f.request(vipA)
				f.steps(6)
			}
			f.steps(5)
			checkpoint := f.get().Annotations[lbapi.BindingAnnotation]
			c := proposal("source", f.get())
			c.Spec.VIP = vipB.String()
			c = makeClaim(t, f, c)
			f.edit(func(s *corev1.Service) {
				delete(s.Annotations, lbapi.VIP4Annotation)
				s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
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
			f.edit(func(s *corev1.Service) {
				if lost {
					delete(s.Annotations, lbapi.BindingAnnotation)
					s.Finalizers = nil
				}
				switch rollback {
				case "previous":
					s.Annotations[lbapi.BindingAnnotation] = checkpoint
				case "same-address":
					s.Annotations[lbapi.BindingAnnotation] = historic
				case "foreign", "lost-foreign":
					m.lbs[vipB] = foreignLB("other")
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
				f.edit(func(s *corev1.Service) { s.Spec.Ports[0].NodePort++ })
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

func TestRollbackRetiringIsPublishedAgain(t *testing.T) {
	for _, clearIngress := range []bool{true, false} {
		f, m := claimFixture(t)
		f.steps(5)
		f.request(vipB)
		f.steps(3)
		checkpoint := f.get().Annotations[lbapi.BindingAnnotation]
		b, e := f.r.loadBinding(f.get())
		if e != nil || b.Families[corev1.IPv4Protocol].Retiring != vipA {
			t.Fatal("retiring fixture", checkpoint, e)
		}
		f.steps(4)
		f.request(vipA)
		f.steps(6)
		f.edit(func(s *corev1.Service) { s.Annotations[lbapi.BindingAnnotation] = checkpoint })
		if clearIngress {
			s := f.get()
			s.Status.LoadBalancer.Ingress = nil
			if e := f.k.Status().Update(f.ctx, s); e != nil {
				t.Fatal(e)
			}
		}
		f.restart()
		for range 5 {
			_ = f.step()
			if m.lbs[vipA].uid == "" || len(m.lbs[vipA].rules.Ports) == 0 || m.lbs[vipB].uid != "" {
				t.Fatal("retired a live publication", clearIngress)
			}
		}
		b, e = f.r.loadBinding(f.get())
		if e != nil || !b.Families[corev1.IPv4Protocol].confirms(f.get(), vipA) || !hasIngress(f.get(), vipA) {
			t.Fatal("failed to recover", e)
		}
	}
}

type changedRules struct {
	*testLBStore
	conflict bool
	injected bool
}

func (m *changedRules) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if !m.injected && m.conflict && n.VIP == vipA {
		m.injected = true
		return &incus.CommitError{Outcome: incus.Rejected, Err: incus.ErrConflict}
	}
	if err := m.testLBStore.Commit(ctx, old, n, uid); err != nil {
		return err
	}
	if !m.injected && !m.conflict && n.VIP == vipB && len(n.Rules.Ports) > 0 {
		m.injected = true
		lb := m.lbs[vipB]
		lb.rules = incus.Rules{}
		m.lbs[vipB] = lb
	}
	return nil
}

func TestCandidateRulesLostBeforePublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.request(vipB)
	f.steps(1)
	store := &changedRules{testLBStore: m}
	f.r.Store = store
	_ = f.step()
	if !store.injected || confirmedPublication(f.get(), vipB) || !hasIngress(f.get(), vipA) || len(m.lbs[vipA].rules.Ports) == 0 {
		t.Fatal("published a candidate without forwarding", store.injected)
	}
	f.restart()
	f.steps(6)
	f.status(true, vipB)
}

func TestCurrentConditionalWriteConflictPreservesPublication(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	f.r.Selector = map[string]string{"offline": "yes"}
	store := &changedRules{testLBStore: m, conflict: true}
	f.r.Store = store
	_ = f.step()
	if !store.injected || !confirmedPublication(f.get(), vipA) || !hasIngress(f.get(), vipA) {
		t.Fatal("lost publication after write conflict", store.injected)
	}
	f.steps(2)
	if len(m.lbs[vipA].rules.Ports) != 0 {
		t.Fatal("retry did not converge")
	}
}

func TestRestoringCurrentDoesNotInventClaimSource(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := proposal("move", f.get())
	c.Spec.VIP = vipB.String()
	c = makeClaim(t, f, c)
	c.Spec.VIP = vipA.String()
	c.Generation++
	if err := f.k.Update(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *corev1.Service) {
		delete(s.Annotations, lbapi.VIP4Annotation)
		s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
	})
	s := f.get()
	s.Status.Conditions = nil
	if err := f.k.Status().Update(f.ctx, s); err != nil {
		t.Fatal(err)
	}
	f.restart()
	f.steps(2)
	records, sources := readPublications(f.get())
	if records[corev1.IPv4Protocol] != vipA || len(m.marks[vipA]) != 0 {
		t.Fatal("current publication fixture")
	}
	if sources[vipA].uid != "" || sources[vipA].generation != 0 {
		t.Fatal("invented Claim evidence for a restored Current", sources[vipA])
	}
}
