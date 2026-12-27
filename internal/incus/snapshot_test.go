package incus

import (
	"encoding/json"
	"errors"
	"github.com/lxc/incus/v7/shared/api"
	"testing"
)

func TestForeignSuccessorEvidence(t *testing.T) {
	c, f, vip, _ := activeLBForRetry(t)
	f.object.Config[deploymentKey] = "successor"
	f.object.Config[claimsKey] = `[{"uid":"other","generation":1}]`
	s, err := c.ReadVIP(t.Context(), "deployment", vip)
	if !errors.Is(err, ErrConflict) || !s.Exists || s.Owner.DeploymentUID != "successor" || s.Index("other") < 0 || s.tag != "" || s.config != nil {
		t.Fatal("expected read-only successor evidence")
	}
	f.object.Config[claimsKey] = "broken"
	s, err = c.ReadVIP(t.Context(), "deployment", vip)
	if !errors.Is(err, ErrConflict) || s.Exists {
		t.Fatal("accepted incomplete successor evidence")
	}
}

func TestClaimInventoryDetectsForeignMark(t *testing.T) {
	c, f, vip, _ := activeLBForRetry(t)
	f.object.Config[claimsKey] = `[{"uid":"hold","generation":1}]`
	refresh := func() {
		b, err := json.Marshal([]*api.NetworkLoadBalancer{f.object})
		if err != nil {
			t.Fatal(err)
		}
		f.listResponse = `{"type":"sync","status_code":200,"metadata":` + string(b) + "}"
	}
	refresh()
	if got, err := c.ClaimVIPs(t.Context(), "deployment", "hold"); err != nil || got[vip] != 1 {
		t.Fatal(got, err)
	}
	f.object.Config[deploymentKey] = "other"
	for _, familyValue := range []string{family(vip), "broken"} {
		f.object.Config[familyKey] = familyValue
		refresh()
		if _, err := c.ClaimVIPs(t.Context(), "deployment", "hold"); !errors.Is(err, ErrConflict) {
			t.Errorf("missed foreign Claim mark with family %q: %v", familyValue, err)
		}
		if got, err := c.ClaimVIPs(t.Context(), "deployment", "old"); err != nil || len(got) != 0 {
			t.Fatal("unrelated foreign Claim blocked lookup", got, err)
		}
	}
}

func TestConditionalProtection(t *testing.T) {
	c, f, vip, _ := activeLBForRetry(t)
	ctx := t.Context()
	f.object.Description = "custom"
	f.object.Config["user.extra"] = "keep"
	read := func() Snapshot {
		s, e := c.ReadVIP(ctx, "deployment", vip)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	check := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	inventory := func() {
		b, e := json.Marshal([]*api.NetworkLoadBalancer{f.object})
		check(e)
		f.listResponse = `{"type":"sync","status_code":200,"metadata":` + string(b) + "}"
		list, e := c.Reservations(ctx, "deployment")
		check(e)
		if len(list) != 1 {
			t.Fatal(list)
		}
	}
	inventory()
	s := read()
	n := s.Clone()
	n.Claims = []Mark{{UID: "z", Generation: 2}, {UID: "a", Generation: 1}}
	f.staleTag = true
	if !errors.Is(c.Commit(ctx, s, n, ""), ErrConflict) {
		t.Fatal("accepted stale ETag")
	}
	check(c.Commit(ctx, read(), n, ""))
	inventory()
	s = read()
	if s.Claims[0].UID != "a" || f.object.Description != "custom" || f.object.Config["user.extra"] != "keep" {
		t.Fatal("metadata")
	}
	n = s.Clone()
	n.Rules = Rules{}
	n.Owner = ServiceOwner{DeploymentUID: "deployment"}
	n.Claims[0].InvalidationPending = "Confirmed"
	n.Claims[1].InvalidationPending = "Unverified"
	check(c.Commit(ctx, s, n, ""))
	inventory()
	s = read()
	n = s.Clone()
	n.Claims[0].InvalidationPending = "Unverified"
	if c.Commit(ctx, s, n, "") == nil {
		t.Fatal("downgrade")
	}
	n.Claims[0].InvalidationPending = ""
	check(c.Commit(ctx, s, n, "a"))
	s = read()
	n = s.Clone()
	n.Claims = nil
	if c.Commit(ctx, s, n, "z") == nil {
		t.Fatal("dropped multiple claims")
	}
	n.Claims = []Mark{s.Claims[0]}
	check(c.Commit(ctx, s, n, "z"))
	s = read()
	n = s.Clone()
	n.Claims = nil
	n.Owner = testOwner("new")
	check(c.Commit(ctx, s, n, "a"))
	if f.deletes != 0 || read().Owner.UID != "new" {
		t.Fatal("not in place")
	}
	for _, raw := range []string{`[{"uid":"a","generation":1},{"uid":"a","generation":2}]`, `[{"uid":"a","generation":0}]`, "null"} {
		f.object.Config[claimsKey] = raw
		inventory()
		if _, err := c.ReadVIP(ctx, "deployment", vip); err == nil {
			t.Fatal("accepted broken protection")
		}
	}
}
func TestUnknownOperationBlocksHandoff(t *testing.T) {
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			c, f, vip, _ := activeLBForRetry(t)
			ctx := t.Context()
			if method == "POST" {
				f.object = nil
			}
			s, e := c.ReadVIP(ctx, "deployment", vip)
			if e != nil {
				t.Fatal(e)
			}
			n := s.Clone()
			n.Exists = method != "DELETE"
			n.Rules = Rules{}
			if method != "PUT" {
				n.Owner = ServiceOwner{DeploymentUID: "deployment"}
			}
			if method == "POST" {
				n.Claims = []Mark{{UID: "a", Generation: 1}}
			}
			f.loseResponseFor = method
			if !errors.Is(c.Commit(ctx, s, n, ""), ErrUncertain) || !c.Unresolved(vip) || c.UnresolvedOperation(vip) != method || c.Unresolved(vip.Next()) {
				t.Fatal("missing ambiguity")
			}
			f.loseResponseFor = ""
			cur, e := c.ReadVIP(ctx, "deployment", vip)
			if e != nil {
				t.Fatal(e)
			}
			next := cur.Clone()
			next.Exists = true
			next.Owner = testOwner("replacement")
			if !errors.Is(c.Commit(ctx, cur, next, ""), ErrUncertain) {
				t.Fatal("handoff despite ambiguity")
			}
			if method == "PUT" {
				f.object.Ports = s.Rules.Ports
				f.object.Backends = s.Rules.Backends
				f.tag++
				cur, e = c.ReadVIP(ctx, "deployment", vip)
				if e != nil {
					t.Fatal(e)
				}
				next = cur.Clone()
				next.Rules = Rules{}
				if e = c.Commit(ctx, cur, next, ""); e != nil || !c.Unresolved(vip) {
					t.Fatal("unsafe rollback handling", e)
				}
			}
		})
	}
}

func TestStopEvidenceAfterETagConflict(t *testing.T) {
	c, f, vip, _ := activeLBForRetry(t)
	ctx := t.Context()
	f.object.Config[claimsKey] = `[{"uid":"a","generation":1}]`
	f.staleTag = true
	for attempt := 0; attempt < 2; attempt++ {
		s, e := c.ReadVIP(ctx, "deployment", vip)
		if e != nil || len(s.Rules.Ports) != 1 || s.Claims[0].InvalidationPending != "" {
			t.Fatal("unexpected stop before commit", e)
		}
		n := s.Clone()
		n.Rules = Rules{}
		n.Claims[0].InvalidationPending = "Confirmed"
		e = c.Commit(ctx, s, n, "")
		if attempt == 0 && !errors.Is(e, ErrConflict) || attempt == 1 && e != nil {
			t.Fatalf("attempt %d: %v", attempt, e)
		}
	}
	got, e := c.ReadVIP(ctx, "deployment", vip)
	if e != nil || !EqualRules(got.Rules, Rules{}) || got.Claims[0].InvalidationPending != "Confirmed" {
		t.Fatal("lost stop evidence", e)
	}
}

func TestUnmarkedEmptyReservationRepair(t *testing.T) {
	c, f, vip, _ := activeLBForRetry(t)
	ctx := t.Context()
	f.object.Ports = nil
	f.object.Backends = nil
	for _, k := range []string{uidKey, nameKey, namespaceKey, claimsKey} {
		delete(f.object.Config, k)
	}
	s, e := c.ReadVIP(ctx, "deployment", vip)
	if e != nil || !s.Exists || s.Owner.UID != "" || len(s.Claims) != 0 {
		t.Fatal("cannot inspect marker loss", e)
	}
	n := s.Clone()
	n.Owner = testOwner("new")
	if c.Commit(ctx, s, n, "") == nil {
		t.Fatal("unverified takeover")
	}
	n = s.Clone()
	n.Exists = false
	if c.Commit(ctx, s, n, "") == nil {
		t.Fatal("unverified deletion")
	}
	n = s.Clone()
	n.Claims = []Mark{{UID: "admin", Generation: 1}}
	if e := c.Commit(ctx, s, n, ""); e != nil {
		t.Fatal(e)
	}
	if f.deletes != 0 || f.object.Config[claimsKey] == "" {
		t.Fatal("did not repair in place")
	}
}
func TestOfflineInventoryAndPointRead(t *testing.T) {
	c, f, vip, _ := activeLBForRetry(t)
	f.proxyMethod = "GET"
	f.proxyStatus = 503
	if _, e := c.Reservations(t.Context(), "deployment"); e == nil {
		t.Fatal("inventory outage interpreted as empty")
	}
	if _, e := c.ReadVIP(t.Context(), "deployment", vip); e == nil || errors.Is(e, ErrNotFound) {
		t.Fatal("offline VIP treated as absent", e)
	}
}

func TestMutationOutcome(t *testing.T) {
	for _, want := range []Outcome{Unsent, Rejected, Succeeded, Indeterminate} {
		t.Run(string(want), func(t *testing.T) {
			c, f, vip, _ := activeLBForRetry(t)
			old, err := c.ReadVIP(t.Context(), "deployment", vip)
			if err != nil {
				t.Fatal(err)
			}
			next := old.Clone()
			next.Rules = Rules{}
			before := f.puts + f.posts
			switch want {
			case Unsent:
				old.tag = "wrong"
			case Rejected:
				f.staleTag = true
			case Succeeded:
				f.object = nil
				f.posts = 0
				before = f.puts
				old, err = c.ReadVIP(t.Context(), "deployment", vip)
				if err != nil {
					t.Fatal(err)
				}
				f.readAfterCreateFailure = 503
			case Indeterminate:
				f.loseResponseFor = "PUT"
			}
			err = c.Commit(t.Context(), old, next, "")
			if err == nil || MutationOutcome(err) != want {
				t.Fatalf("expected %s, got %s: %v", want, MutationOutcome(err), err)
			}
			writes := f.puts + f.posts - before
			if (want == Succeeded || want == Indeterminate) && writes != 1 || (want == Unsent || want == Rejected) && writes != 0 {
				t.Fatal("unexpected replay", writes)
			}
		})
	}
	if MutationOutcome(errors.New("unknown")) != Indeterminate {
		t.Fatal("assumed termination")
	}
}
