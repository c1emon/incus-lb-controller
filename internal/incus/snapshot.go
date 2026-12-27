package incus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
)

const claimsKey = "user.incus-lb.clemon.icu.claims"

var ErrUncertain = errors.New("Incus write outcome unresolved")

type Mark struct {
	UID                 string `json:"uid"`
	Generation          int64  `json:"generation"`
	InvalidationPending string `json:"invalidationPending,omitempty"`
}
type Snapshot struct {
	Reservation
	Exists, RulesKnown bool
	Rules              Rules
	Claims             []Mark
	tag, description   string
	config             api.ConfigMap
}

func (s Snapshot) Clone() Snapshot { s.Claims = slices.Clone(s.Claims); return s }

// Unmarked is a deployment-owned object with no remaining allocation
// evidence. It may be inspected for repair, never taken as a free VIP.
func (s Snapshot) Unmarked() bool {
	return s.Exists && s.Owner.UID == "" && len(s.Claims) == 0
}
func (s Snapshot) Index(uid string) int {
	return slices.IndexFunc(s.Claims, func(m Mark) bool { return m.UID == uid })
}
func decodeMarks(cfg api.ConfigMap) ([]Mark, error) {
	raw, ok := cfg[claimsKey]
	if !ok {
		return nil, nil
	}
	var marks []Mark
	if json.Unmarshal([]byte(raw), &marks) != nil || marks == nil {
		return nil, errors.New("invalid Claim inventory")
	}
	slices.SortFunc(marks, func(a, b Mark) int { return cmp.Compare(a.UID, b.UID) })
	for i, m := range marks {
		if strings.TrimSpace(m.UID) == "" || m.Generation < 1 || i > 0 && marks[i-1].UID == m.UID || !slices.Contains([]string{"", "Confirmed", "Unverified"}, m.InvalidationPending) {
			return nil, errors.New("invalid Claim identity or pending event")
		}
	}
	return marks, nil
}
func readableIdentity(cfg api.ConfigMap) bool {
	o := reservationOwner(cfg)
	_, err := decodeMarks(cfg)
	if err != nil || o.DeploymentUID == "" {
		return false
	}
	_, u := cfg[uidKey]
	_, n := cfg[nameKey]
	_, ns := cfg[namespaceKey]
	return o.UID != "" && o.Namespace != "" && o.Name != "" || !u && !n && !ns
}

// ReadVIP verifies the network even on absence. Rule evidence is independent
// of ownership so that a final deletion needs no invented empty rule set.
func (c *Client) ReadVIP(ctx context.Context, deployment string, vip netip.Addr) (Snapshot, error) {
	s := Snapshot{Reservation: Reservation{Owner: ServiceOwner{DeploymentUID: deployment}, VIP: vip}}
	if deployment == "" || !vip.IsValid() || vip.Is4In6() || vip.Zone() != "" {
		return s, errors.New("invalid deployment or VIP")
	}
	server := c.server.WithContext(ctx)
	if _, err := c.target(server); err != nil {
		return s, err
	}
	obj, tag, err := c.readVIP(server, vip)
	if errors.Is(err, ErrNotFound) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	o := reservationOwner(obj.Config)
	if o.DeploymentUID != "" && o.DeploymentUID != deployment {
		// Allow read-only completion checks against a verified successor.
		// Never return a writable snapshot (ETag/config) for another owner.
		if readableIdentity(obj.Config) && obj.Config[familyKey] == family(vip) {
			s.Exists = true
			s.Owner = o
			s.Claims, _ = decodeMarks(obj.Config)
		}
		return s, ErrConflict
	}
	if !readableIdentity(obj.Config) || obj.Config[familyKey] != family(vip) {
		return s, errors.New("unverified VIP ownership")
	}
	s.Owner = o
	s.Exists = true
	s.config = obj.Config
	s.tag = tag
	s.description = obj.Description
	s.Claims, _ = decodeMarks(obj.Config)
	s.RulesKnown = json.Unmarshal(obj.Ports, &s.Rules.Ports) == nil && json.Unmarshal(obj.Backends, &s.Rules.Backends) == nil
	return s, nil
}
func EqualRules(a, b Rules) bool {
	return slices.Equal(a.Backends, b.Backends) && slices.EqualFunc(a.Ports, b.Ports, func(x, y api.NetworkLoadBalancerPort) bool {
		return x.Protocol == y.Protocol && x.ListenPort == y.ListenPort && x.Description == y.Description && slices.Equal(x.TargetBackend, y.TargetBackend)
	})
}
func sameSnapshot(a, b Snapshot) bool {
	return a.Exists == b.Exists && a.Owner == b.Owner && slices.Equal(a.Claims, b.Claims) && (!a.Exists || a.RulesKnown == b.RulesKnown && EqualRules(a.Rules, b.Rules))
}

// Commit changes only managed fields. resolvedUID is set only after a
// durable receipt or verified release of that specific protection.
func (c *Client) Commit(ctx context.Context, old, next Snapshot, resolvedUID string) (failureErr error) {
	outcome := Unsent
	defer func() {
		if failureErr != nil {
			failureErr = &CommitError{Outcome: outcome, Err: failureErr}
		}
	}()
	if old.Unmarked() && (!next.Exists || next.Owner != old.Owner) {
		return errors.New("cannot transfer or delete an unmarked VIP")
	}
	if old.VIP != next.VIP || old.Owner.DeploymentUID != next.Owner.DeploymentUID {
		return ErrConflict
	}
	for _, m := range old.Claims {
		if next.Index(m.UID) < 0 && m.UID != resolvedUID {
			return errors.New("refusing to drop unrelated Claim")
		}
		if m.InvalidationPending == "" || m.UID == resolvedUID {
			continue
		}
		i := next.Index(m.UID)
		if i < 0 || next.Claims[i].Generation != m.Generation || next.Claims[i].InvalidationPending == "" || m.InvalidationPending == "Confirmed" && next.Claims[i].InvalidationPending != "Confirmed" {
			return errors.New("pending event not acknowledged")
		}
	}
	vip := old.VIP
	if op, blocked := c.unresolved.Load(vip); blocked && (!next.Exists || !old.Exists || next.Owner != old.Owner || !EqualRules(next.Rules, Rules{}) || !sameProtection(old.Claims, next.Claims)) {
		return fmt.Errorf("%w: %s %s", ErrUncertain, op, vip)
	}
	dep := old.Owner.DeploymentUID
	current, err := c.ReadVIP(ctx, dep, vip)
	if err != nil {
		return err
	}
	if !sameSnapshot(current, old) || old.tag != current.tag {
		return ErrConflict
	}
	server := c.server.WithContext(ctx)
	var deleteNotFound error
	op := "DELETE"
	if !next.Exists {
		if !old.Exists || len(next.Claims) != 0 || next.Owner.UID != "" {
			return ErrConflict
		}
		outcome = Indeterminate
		err = server.DeleteNetworkLoadBalancer(c.network, vip.String())
		if api.StatusErrorCheck(err, 404) {
			deleteNotFound = err
			err = nil
		}
	} else {
		if old.Exists && !old.RulesKnown {
			return errors.New("unknown forwarding rules")
		}
		if (!old.Exists || next.Owner.UID == "") && !EqualRules(next.Rules, Rules{}) {
			return errors.New("expected empty reservation")
		}
		cfg := maps.Clone(current.config)
		if cfg == nil {
			cfg = api.ConfigMap{}
		}
		for _, k := range []string{uidKey, nameKey, namespaceKey, claimsKey} {
			delete(cfg, k)
		}
		cfg[deploymentKey] = dep
		cfg[familyKey] = family(vip)
		if next.Owner.UID != "" {
			cfg[uidKey] = next.Owner.UID
			cfg[nameKey] = next.Owner.Name
			cfg[namespaceKey] = next.Owner.Namespace
		}
		if len(next.Claims) > 0 {
			slices.SortFunc(next.Claims, func(a, b Mark) int { return cmp.Compare(a.UID, b.UID) })
			raw, e := json.Marshal(next.Claims)
			if e != nil {
				return e
			}
			cfg[claimsKey] = string(raw)
		}
		if !readableIdentity(cfg) || next.Unmarked() && !old.Unmarked() {
			return errors.New("incomplete target identity")
		}
		next.RulesKnown = true
		if sameSnapshot(old, next) {
			return nil
		}
		put := api.NetworkLoadBalancerPut{Description: current.description, Config: cfg, Ports: next.Rules.Ports, Backends: next.Rules.Backends}
		if old.Exists {
			if current.tag == "" {
				return errors.New("missing VIP ETag")
			}
			op = "PUT"
			outcome = Indeterminate
			err = server.UpdateNetworkLoadBalancer(c.network, vip.String(), put, current.tag)
		} else {
			// OVN can report a forward overlap as HTTP 500. Check before
			// issuing POST so an actual ambiguous write stays fenced.
			if c.forwardAt(server, vip) {
				return ErrConflict
			}
			op = "POST"
			outcome = Indeterminate
			err = server.CreateNetworkLoadBalancer(c.network, api.NetworkLoadBalancersPost{ListenAddress: vip.String(), NetworkLoadBalancerPut: put})
		}
	}
	if err != nil {
		if api.StatusErrorCheck(err, 409, 412) {
			outcome = Rejected
			// The failed write and its diagnostic read are separate requests.
			recordRequestFailure(err)
			_, readErr := c.ReadVIP(ctx, dep, vip)
			return errors.Join(ErrConflict, readErr)
		}
		failure := requestError(op, err)
		if api.StatusErrorCheck(err, 400, 401, 403, 404, 405, 422) {
			outcome = Rejected
			return failure
		}
		c.unresolved.Store(vip, op)
		return fmt.Errorf("%w: %s %s: %w", ErrUncertain, op, vip, failure)
	}
	outcome = Succeeded
	if deleteNotFound != nil {
		outcome = Rejected
	}
	got, err := c.ReadVIP(ctx, dep, vip)
	// A DELETE 404 is expected only when a fresh read confirms absence.
	if deleteNotFound != nil && (err != nil || got.Exists) {
		recordRequestFailure(deleteNotFound)
	}
	if err != nil {
		return err
	}
	// An absence probe normally succeeds on 404. POST and PUT require the object.
	if next.Exists && !got.Exists {
		recordRequestFailure(ErrNotFound)
	}
	if !sameSnapshot(got, next) {
		return fmt.Errorf("VIP %s read-back mismatch", vip)
	}
	return nil
}

func sameProtection(a, b []Mark) bool {
	return slices.EqualFunc(a, b, func(x, y Mark) bool { return x.UID == y.UID && x.Generation == y.Generation })
}
func (c *Client) Unresolved(vip netip.Addr) bool { _, ok := c.unresolved.Load(vip); return ok }

// UnresolvedOperation lets the controller retry a failed dispute checkpoint
// while this process still knows which request may arrive late.
func (c *Client) UnresolvedOperation(vip netip.Addr) string {
	value, _ := c.unresolved.Load(vip)
	op, _ := value.(string)
	return op
}

// ClaimVIPs locates a Claim even if a status write never reached Kubernetes.
// Only the point read and conditional commit can authorize a change.
func (c *Client) ClaimVIPs(ctx context.Context, dep, uid string) (map[netip.Addr]int64, error) {
	list, e := c.listLoadBalancers(ctx)
	if e != nil {
		return nil, e
	}
	out := map[netip.Addr]int64{}
	for _, lb := range list {
		marks, e := decodeMarks(lb.Config)
		if e != nil {
			if strings.Contains(lb.Config[claimsKey], uid) {
				return nil, e
			}
			continue
		}
		for _, m := range marks {
			if m.UID == uid {
				// A move can leave this address discoverable only by UID.
				// Foreign evidence blocks cleanup but never authorizes recovery.
				if lb.Config[deploymentKey] != dep {
					return nil, ErrConflict
				}
				out[netip.MustParseAddr(lb.ListenAddress)] = m.Generation
			}
		}
	}
	return out, nil
}
