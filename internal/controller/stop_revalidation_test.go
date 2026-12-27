package controller

import (
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestAbortStaleStop(t *testing.T) {
	for _, stage := range []string{"authorize", "emergency"} {
		t.Run(stage, func(t *testing.T) { checkRevertedStop(t, stage) })
	}
}

func checkRevertedStop(t *testing.T, stage string) {
	f, m := claimFixture(t)
	f.steps(5)
	expected := f.get().Spec.Ports[0].NodePort
	f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort++ })
	reverted, wrote := false, false
	revert := func() {
		if !reverted {
			reverted = true
			f.edit(func(s *core.Service) { s.Spec.Ports[0].NodePort = expected })
		}
	}
	if stage == "authorize" {
		f.r.Client = checkpointBarrier{f.k, func(at string) {
			if at == stage {
				revert()
			}
		}}
	} else {
		f.r.Reader = unavailableServiceInventory{f.k}
		f.r.Client = &interleaveStopPatch{Client: f.k, before: revert}
	}
	f.r.Store = observingStore{m, func(a, b incus.Snapshot) {
		live := f.get()
		binding, _ := f.r.loadBinding(live)
		p := binding.PendingOperations[vipA.String()]
		t.Logf("before=%d after=%d liveNodePort=%d oldTargetPort=%s pending=%t emergency=%t", len(a.Rules.Ports), len(b.Rules.Ports), live.Spec.Ports[0].NodePort, a.Rules.Backends[0].TargetPort, p.Operation != nil, p.EmergencyStop != nil)
		if p.EmergencyStop != nil && !incus.EqualRules(b.Rules, a.Rules) && incus.EqualRules(retainedRules(live, a.Rules), a.Rules) {
			wrote = true
		}
	}}
	err := f.step()
	t.Logf("reverted=%t wrote=%t livePorts=%d error=%v", reverted, wrote, len(m.lbs[vipA].rules.Ports), err)
	if !reverted {
		t.Fatal("missed interleaving")
	}
	if wrote || len(m.lbs[vipA].rules.Ports) != 1 || len(f.r.terminal) > 0 {
		t.Fatal("redundant emergency stop interrupted a valid listener after the triggering change was reverted")
	}
}

func TestSwappedRevocationBeforeEmergencyStop(t *testing.T) {
	f, m := claimFixture(t)
	allowedTCP := f.get().Spec.Ports[0]
	udp := core.ServicePort{Name: "udp", Protocol: "UDP", Port: 53, NodePort: 31053}
	f.edit(func(s *core.Service) { s.Spec.Ports = append(s.Spec.Ports, udp) })
	f.steps(5)
	f.edit(func(s *core.Service) { s.Spec.Ports = []core.ServicePort{udp} })
	changed := false
	f.r.Client = checkpointBarrier{f.k, func(stage string) {
		if stage == "authorize" && !changed {
			changed = true
			f.edit(func(s *core.Service) { s.Spec.Ports = []core.ServicePort{allowedTCP} })
			rival := &core.Service{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "apps", UID: types.UID("other")}}
			rival.Spec.Type = core.ServiceTypeNodePort
			rival.Spec.IPFamilies = []core.IPFamily{core.IPv4Protocol}
			rival.Spec.Ports = []core.ServicePort{udp}
			if e := f.k.Create(f.ctx, rival); e != nil {
				t.Fatal(e)
			}
		}
	}}
	wrong := false
	f.r.Store = observingStore{m, func(a, b incus.Snapshot) {
		live := f.get()
		binding, _ := f.r.loadBinding(live)
		p := binding.PendingOperations[vipA.String()]
		keep := retainedRules(live, a.Rules)
		if len(keep.Ports) != 1 || len(b.Rules.Ports) != 1 {
			t.Fatalf("changed=%t expected=%d actual=%d", changed, len(keep.Ports), len(b.Rules.Ports))
		}
		t.Logf("live allows=%s emergency sent=%s pending=%t emergency=%t", keep.Ports[0].Protocol, b.Rules.Ports[0].Protocol, p.Operation != nil, p.EmergencyStop != nil)
		wrong = p.EmergencyStop != nil && keep.Ports[0].Protocol == "tcp" && b.Rules.Ports[0].Protocol == "udp"
	}}
	err := f.step()
	if !changed {
		t.Fatal("missed interleaving")
	}
	if wrong || len(m.lbs[vipA].rules.Ports) != 1 || m.lbs[vipA].rules.Ports[0].Protocol != "tcp" {
		t.Fatalf("stale emergency PUT retained reassigned UDP NodePort and removed authorized TCP. final ports=%v err=%v", m.lbs[vipA].rules.Ports, err)
	}
}
