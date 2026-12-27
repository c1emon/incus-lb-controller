package controller

import (
	"context"
	"errors"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
)

type candidateResponseStore struct {
	*testLBStore
	afterRules func(incus.Snapshot)
}

func (m *candidateResponseStore) Commit(ctx context.Context, old, n incus.Snapshot, uid string) error {
	if e := m.testLBStore.Commit(ctx, old, n, uid); e != nil {
		return e
	}
	if n.VIP == vipB && len(n.Rules.Ports) > 0 && m.afterRules != nil {
		fn := m.afterRules
		m.afterRules = nil
		fn(n)
	}
	return nil
}

func TestPublicationRechecksProgressAfterForwarding(t *testing.T) {
	for _, mode := range []string{"claim-stop", "admission-lost", "control"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			c := proposal("switch", f.get())
			c.Spec.VIP = vipB.String()
			c = makeClaim(t, f, c)
			f.edit(func(s *core.Service) {
				delete(s.Annotations, lbapi.VIP4Annotation)
				s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
			})
			v := f.view()
			injected := false
			checks := 0
			f.r.CheckAdmission = func(context.Context) error {
				if injected {
					checks++
					if mode == "admission-lost" {
						return errors.New("gap")
					}
				}
				return nil
			}
			f.r.Store = &candidateResponseStore{m, func(n incus.Snapshot) {
				if confirmedPublication(f.get(), vipB) {
					t.Fatal("expected unpublished candidate")
				}
				if mode == "claim-stop" {
					orig, e := v.subject(f.ctx, c, n.Owner, vipB)
					if e != nil {
						t.Fatal(e)
					}
					if _, e = v.saveStop(f.ctx, orig, vipB, appendStop(nil), false); e != nil {
						t.Fatal(e)
					}
				}
				injected = true
			}}
			var err error
			for range 4 {
				err = f.step()
				if injected {
					break
				}
			}
			want := mode == "control"
			if !injected || checks == 0 || confirmedPublication(f.get(), vipB) != want || hasIngress(f.get(), vipB) != want || len(m.lbs[vipB].rules.Ports) == 0 {
				t.Errorf("injected=%t rechecks=%d published=%t ingress=%t err=%v", injected, checks, confirmedPublication(f.get(), vipB), hasIngress(f.get(), vipB), err)
			}
		})
	}
}

func TestContinuationDoesNotConfirmAcrossNewStop(t *testing.T) {
	for _, inject := range []bool{false, true} {
		f, _ := claimFixture(t)
		f.steps(5)
		c := makeClaim(t, f, explicit("continuation", f.get()))
		v := f.view()
		owner, err := v.subject(f.ctx, nil, v.serviceOwner(f.get()), vipA)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		f.r.CheckAdmission = func(ctx context.Context) error {
			calls++
			// The first call opens the queue item. The next one guards
			// the continuation receipt after observing the live endpoint.
			if inject && calls == 2 {
				if _, err := v.saveStop(ctx, owner, vipA, appendStop(nil), false); err != nil {
					t.Fatal(err)
				}
			}
			return nil
		}
		live := attemptClaim(t, f, c)
		want := lbapi.ResultReserved
		if inject {
			want = lbapi.ResultUnknown
		}
		if calls < 2 || f.view().unresolved(vipA) != inject || live.Status.Result != want || live.Status.Protection.History != "Confirmed" {
			t.Fatalf("inject=%t checks=%d result=%s history=%s", inject, calls, live.Status.Result, live.Status.Protection.History)
		}
	}
}

func TestBindingPromotionRechecksAdmissionAfterPublication(t *testing.T) {
	f, _ := claimFixture(t)
	f.steps(5)
	f.request(vipB)
	for range 4 {
		if confirmedPublication(f.get(), vipB) {
			break
		}
		f.steps(1)
	}
	s := f.get()
	b, err := f.r.loadBinding(s)
	if err != nil || !confirmedPublication(s, vipB) || b.Families[core.IPv4Protocol].Candidate != vipB {
		t.Fatal("expected status before binding promotion", err)
	}
	v := f.view()
	if err = v.verifyRecovered(f.ctx, s, vipB); err != nil {
		t.Fatal(err)
	}
	p := newReconcilePass(v, v.storeFor(s), s, b)
	b.Families[core.IPv4Protocol].promoteCandidate()
	f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
	if _, err = p.saveBinding(f.ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("promotion missing fresh check", err)
	}
	b, err = f.r.loadBinding(f.get())
	if err != nil || b.Families[core.IPv4Protocol].Current != vipA {
		t.Fatal("lost previous binding", err)
	}
}

func TestFirstReceiptRechecksServiceStopAfterMark(t *testing.T) {
	f, m := claimFixture(t)
	f.steps(5)
	c := explicit("first", f.get())
	if e := f.k.Create(f.ctx, c); e != nil {
		t.Fatal(e)
	}
	c = runClaim(t, f, c, 1)
	if c.Status.Protection == nil || c.Status.Protection.History != "Unconfirmed" {
		t.Fatal("setup")
	}
	m.after = func() {
		f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
		next := *f.r
		next.leaderState = leaderState{}
		next.Store = uncertainCommit{m}
		_, _ = next.Reconcile(f.ctx, f.req)
	}
	c = attemptClaim(t, f, c)
	b, e := f.r.loadBinding(f.get())
	if e != nil || b == nil || b.PendingOperations[vipA.String()].EmergencyStop == nil {
		t.Fatal("stop not injected")
	}
	if c.Status.Result == "Reserved" || c.Status.Protection.History == "Confirmed" {
		t.Errorf("first receipt %s/%s while stop unresolved=%v", c.Status.Result, c.Status.Protection.History, f.view().unresolved(vipA))
	}
}
