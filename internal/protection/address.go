package protection

import (
	"net/netip"
	"slices"
)

type Scope struct {
	Deployment string
	Target     netip.Addr
	Allowed    []netip.Prefix
	Movable    bool // OnDelete without requireAllocated
	Generation int64
	Releasing  bool
}

func (s Scope) contains(a netip.Addr) bool {
	return a.IsValid() && !a.Is4In6() && a.Zone() == "" && slices.ContainsFunc(s.Allowed, func(p netip.Prefix) bool { return p.Contains(a) })
}

func (s Scope) Allows(ip netip.Addr) bool {
	return s.contains(s.Target) && s.contains(ip) && (ip == s.Target || s.Movable && ip.Is4() == s.Target.Is4())
}

func (s Scope) ValidMark(ip netip.Addr, g int64) bool {
	return s.Allows(ip) && g > 0 && g <= s.Generation && (!s.Releasing || g < s.Generation)
}

type Location struct {
	Deployment string
	VIP        netip.Addr
	Generation int64
}

// Collect retains evidence even on conflict. Input is scoped to one network
// and Claim UID, never prefiltered by deployment. Slots may no longer be marked.
func (s Scope) Collect(slots []netip.Addr, marks []Location, complete bool) (map[netip.Addr]int64, bool) {
	found := map[netip.Addr]int64{}
	ok := complete && s.Deployment != "" && s.Generation > 0 && s.contains(s.Target)
	for _, ip := range slots {
		ok = ok && s.Allows(ip)
		found[ip] = 0
	}
	for _, m := range marks {
		ok = ok && m.Deployment == s.Deployment && s.ValidMark(m.VIP, m.Generation) && found[m.VIP] == 0
		found[m.VIP] = m.Generation
	}
	return found, ok && len(found) <= 2
}
