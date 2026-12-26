package incus

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRuleEvidence(t *testing.T) {
	c, s, vip, rules := activeLBForRetry(t)
	res := Reservation{Owner: testOwner("owner"), VIP: vip}
	ctx := t.Context()
	for _, fields := range []string{"", `,"ports":[]`, `,"backends":null`, `,"ports":{},"backends":[]`, `,"ports":[],"backends":"wrong"`} {
		t.Run(fields, func(t *testing.T) {
			cfg, err := json.Marshal(s.object.Config)
			if err != nil {
				t.Fatal(err)
			}
			s.objectResponse = json.RawMessage(fmt.Sprintf(`{"listen_address":%q,"config":%s%s}`, vip.String(), cfg, fields))
			s.listResponse = fmt.Sprintf(`{"type":"sync","status_code":200,"metadata":[%s]}`, s.objectResponse)
			before := s.puts
			failed := testutil.ToFloat64(apiErrors)
			if err := c.stopRules(ctx, res); err == nil || s.puts != before || len(s.object.Ports) == 0 {
				t.Fatal("disable accepted incomplete rules")
			}
			snap, err := c.ReadVIP(ctx, res.Owner.DeploymentUID, vip)
			if err != nil || !snap.Exists || snap.RulesKnown || snap.Owner != res.Owner || testutil.ToFloat64(apiErrors) != failed {
				t.Fatal("unverified rules must preserve identity and successful HTTP read", err)
			}
			if err := c.ensureRules(ctx, res, rules); err == nil || s.puts != before {
				t.Fatal("ensure accepted incomplete rules")
			}
			if ok, err := c.OwnsReservation(ctx, res); err != nil || !ok {
				t.Fatal("identity lost", err)
			}
			if got, err := c.OwnedVIPs(ctx, res.Owner.UID); err != nil || len(got) != 1 || got[0] != vip {
				t.Fatal("inventory lost identity", err)
			}
		})
	}
	s.objectResponse = nil
	if err := c.stopRules(ctx, res); err != nil || len(s.object.Ports)+len(s.object.Backends) != 0 {
		t.Fatal("did not recover", err)
	}
	// v7.7.0 serializes nil slices as null and non-nil empty slices as [].
	for _, ports := range [][]api.NetworkLoadBalancerPort{nil, {}} {
		for _, backends := range [][]api.NetworkLoadBalancerBackend{nil, {}} {
			s.object.Ports, s.object.Backends = ports, backends
			before := s.puts
			if err := c.stopRules(ctx, res); err != nil || s.puts != before {
				t.Fatal("non-idempotent disable", err)
			}
			if err := c.ensureRules(ctx, res, rules); err != nil || s.puts != before+1 {
				t.Fatal("cannot configure empty reservation", err)
			}
		}
	}
	for _, partial := range []Rules{{Ports: rules.Ports}, {Backends: rules.Backends}} {
		s.object.Ports, s.object.Backends = partial.Ports, partial.Backends
		before := s.puts
		if err := c.stopRules(ctx, res); err != nil || s.puts != before+1 {
			t.Fatal("partial rules left in place", err)
		}
	}
}

func TestDeleteWithDamagedRules(t *testing.T) {
	c, s, vip, _ := activeLBForRetry(t)
	cfg, err := json.Marshal(s.object.Config)
	if err != nil {
		t.Fatal(err)
	}
	s.objectResponse = json.RawMessage(fmt.Sprintf(`{"listen_address":%q,"config":%s,"ports":false}`, vip.String(), cfg))
	if err := c.deleteOwned(t.Context(), Reservation{Owner: testOwner("owner"), VIP: vip}); err != nil || s.object != nil || s.deletes != 1 {
		t.Fatal("deletion blocked by damaged rules", err)
	}
}
