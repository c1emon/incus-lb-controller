package controller

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	core "k8s.io/api/core/v1"
)

type claim = lbapi.VIPReservationClaim
type claimSet map[string]*claim

func directKey(f core.IPFamily) string {
	if f == core.IPv4Protocol {
		return lbapi.VIP4Annotation
	}
	return lbapi.VIP6Annotation
}

func claimKey(f core.IPFamily) string {
	if f == core.IPv4Protocol {
		return lbapi.VIP4ClaimAnnotation
	}
	return lbapi.VIP6ClaimAnnotation
}

func matches(ref *lbapi.ServiceReference, s *core.Service) bool {
	return ref != nil && ref.Namespace == s.Namespace && ref.Name == s.Name && (ref.UID == "" || ref.UID == s.UID)
}
func RequestedVIPs(s *core.Service, allowed []netip.Prefix) (map[core.IPFamily]netip.Addr, error) {
	return claimSet(nil).resolve(s, allowed)
}
func (cs claimSet) resolve(s *core.Service, allowed []netip.Prefix) (map[core.IPFamily]netip.Addr, error) {
	out := map[core.IPFamily]netip.Addr{}
	var problem error
	for _, f := range []core.IPFamily{core.IPv4Protocol, core.IPv6Protocol} {
		key := directKey(f)
		raw, direct := s.Annotations[key]
		name, ref := s.Annotations[claimKey(f)]
		if direct == ref {
			key += " or " + claimKey(f)
		} else if ref {
			key = claimKey(f)
		}
		actual := slices.Contains(s.Spec.IPFamilies, f)
		if !actual && !direct && !ref {
			continue
		}
		fail := func(reason string) { problem = errors.Join(problem, fmt.Errorf("%s %s: %s", f, key, reason)) }
		if !actual || direct == ref {
			fail("expected one source per actual family")
			continue
		}
		if ref {
			c := cs[name]
			if c == nil || c.Spec.RequireAllocated || c.Spec.Intent == lbapi.IntentRelease || c.DeletionTimestamp != nil || !matches(c.Spec.ServiceRef, s) {
				fail("missing or unauthorized Claim " + name)
				continue
			}
			raw = c.Spec.VIP
		}
		ip, err := netip.ParseAddr(raw)
		if err != nil || ip.Zone() != "" || ip.Is4In6() || addressFamily(ip) != f || !slices.ContainsFunc(allowed, func(p netip.Prefix) bool { return p.Contains(ip) }) {
			fail("invalid address, wrong address family or outside allowedVIPCIDRs")
			continue
		}
		out[f] = ip
	}
	if len(out) != len(s.Spec.IPFamilies) && problem == nil {
		problem = errors.New("invalid spec.ipFamilies")
	}
	if len(out) == 0 {
		out = nil
	}
	return out, problem
}

func (r *reconcileView) classify(s *core.Service) serviceInput {
	in := classifyService(s, r.WatchNamespaces, r.Allowed)
	if r.claims != nil {
		in.request, in.requestErr = r.claims.resolve(s, r.Allowed)
	}
	return in
}
