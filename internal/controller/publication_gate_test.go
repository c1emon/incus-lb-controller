package controller

import (
	"context"
	"errors"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type publicationReadTimeout struct {
	client.Reader
	fail, fired bool
}

func (k *publicationReadTimeout) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*core.Service); ok && k.fail {
		k.fail, k.fired = false, true
		return context.DeadlineExceeded
	}
	return k.Reader.Get(ctx, key, obj, opts...)
}

func TestCandidatePointReadTimeoutPreservesHealthyRules(t *testing.T) {
	for _, after := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		f.request(vipB)
		k := &publicationReadTimeout{Reader: f.k}
		f.r.Reader = k
		opened := false
		f.r.Store = &candidateResponseStore{m, func(incus.Snapshot) { opened = true }}
		f.r.CheckAdmission = func(context.Context) error {
			if opened && !k.fired && confirmedPublication(f.get(), vipB) == after {
				k.fail = true
			}
			return nil
		}
		var err error
		for range 5 {
			err = f.step()
			if opened {
				break
			}
		}
		if !k.fired || !errors.Is(err, context.DeadlineExceeded) || confirmedPublication(f.get(), vipB) != after || len(m.lbs[vipB].rules.Ports) == 0 {
			t.Fatalf("after=%t fired=%t published=%t ports=%d err=%v", after, k.fired, confirmedPublication(f.get(), vipB), len(m.lbs[vipB].rules.Ports), err)
		}
		f.steps(3)
		f.status(true, vipB)
	}
}

func TestPublishedCandidateOnDegradedServiceRead(t *testing.T) {
	for _, mode := range []string{"get", "list", "admission", "transferred"} {
		t.Run(mode, func(t *testing.T) {
			f, m := claimFixture(t)
			f.steps(5)
			f.request(vipB)
			f.steps(2)
			if !confirmedPublication(f.get(), vipB) || len(m.lbs[vipB].rules.Ports) == 0 {
				t.Fatal("missing published candidate")
			}
			switch mode {
			case "list":
				f.r.Reader = unavailableServiceInventory{f.k}
			case "admission":
				f.r.CheckAdmission = func(context.Context) error { return context.DeadlineExceeded }
			case "transferred":
				c := proposal("transfer", f.get())
				c.Spec.VIP = vipB.String()
				c.Spec.ServiceRef.UID = "next"
				c.Finalizers = []string{f.r.marker()}
				if err := f.k.Create(f.ctx, c); err != nil {
					t.Fatal(err)
				}
				m.marks[vipB] = []incus.Mark{{UID: string(c.UID), Generation: c.Generation}}
				fallthrough
			case "get":
				f.r.Reader = unavailableOwnerGET{f.k}
			}
			if f.step() == nil {
				t.Fatal("missing read error")
			}
			b, err := f.r.loadBinding(f.get())
			if err != nil || b.Families[core.IPv4Protocol].Current != vipA || len(m.lbs[vipA].rules.Ports) == 0 || (len(m.lbs[vipB].rules.Ports) == 0) != (mode == "transferred") {
				t.Fatal("wrong listener or premature handoff", err)
			}
		})
	}
}

func TestPromotionRechecksClaimAfterRecovery(t *testing.T) {
	for _, transfer := range []bool{false, true} {
		f, m := claimFixture(t)
		f.steps(5)
		c := proposal("switch", f.get())
		c.Spec.VIP = vipB.String()
		c = makeClaim(t, f, c)
		f.edit(func(s *core.Service) {
			delete(s.Annotations, lbapi.VIP4Annotation)
			s.Annotations[lbapi.VIP4ClaimAnnotation] = c.Name
		})
		f.steps(2)
		s := f.get()
		b, err := f.r.loadBinding(s)
		if err != nil || !confirmedPublication(s, vipB) || b.Families[core.IPv4Protocol].Candidate != vipB {
			t.Fatal("expected published candidate", err)
		}
		v := f.view()
		if err := v.verifyRecovered(f.ctx, s, vipB); err != nil {
			t.Fatal(err)
		}
		p := newReconcilePass(v, v.storeFor(s), s, b)
		b.Families[core.IPv4Protocol].promoteCandidate()
		if transfer {
			c.Spec.ServiceRef.UID = "next"
			c.Generation++
			if e := f.k.Update(f.ctx, c); e != nil {
				t.Fatal(e)
			}
		}
		changed, err := p.saveBinding(f.ctx)
		if changed == transfer || (err != nil) != transfer {
			t.Fatalf("transfer=%t changed=%t err=%v", transfer, changed, err)
		}
		for range 3 {
			_ = f.step()
		}
		b, err = f.r.loadBinding(f.get())
		if err != nil {
			t.Fatal(err)
		}
		want := vipB
		if transfer {
			want = vipA
		}
		if b.Families[core.IPv4Protocol].Current != want || len(m.lbs[want].rules.Ports) == 0 || (len(m.lbs[vipB].rules.Ports) > 0) == transfer {
			t.Fatalf("transfer=%t wrong current or listeners", transfer)
		}
	}
}
