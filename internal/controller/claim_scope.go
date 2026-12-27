package controller

import (
	"net/netip"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/c1emon/incus-lb-controller/internal/protection"
)

func (r *Reconciler) marker() string { return lbapi.ClaimFinalizerPrefix + r.DeploymentUID }

func (r *Reconciler) scope(c *claim) bool {
	s := c.Spec
	ip, e := netip.ParseAddr(s.VIP)
	if e != nil || !r.allowedAddress(ip) || s.ServiceRef != nil && !r.WatchNamespaces.Contains(s.ServiceRef.Namespace) {
		return false
	}
	if s.LoadBalancerClass != lbapi.LoadBalancerClass && (s.LoadBalancerClass != "" || s.ReleasePolicy == lbapi.ReleasePolicyExplicit) {
		return false
	}
	if s.ReleasePolicy == lbapi.ReleasePolicyExplicit {
		return s.Requester != "" && s.RequestID != "" && len(c.Finalizers) == 1
	}
	return len(c.Finalizers) == 0 && c.Status.Equal(receipt{}) || len(c.Finalizers) == 1 && c.Finalizers[0] == r.marker()
}

func (cs claimSet) uid(uid string) *claim {
	for _, c := range cs {
		if string(c.UID) == uid {
			return c
		}
	}
	return nil
}

func address(raw string) netip.Addr { a, _ := netip.ParseAddr(raw); return a }

// Only an ordinary advance reservation can have held a different VIP.
func (r *Reconciler) protectionAddress(c *claim, ip netip.Addr) bool {
	return r.claimScope(c).Allows(ip)
}

func (r *Reconciler) claimScope(c *claim) protection.Scope {
	return protection.Scope{
		Deployment: r.DeploymentUID, Target: address(c.Spec.VIP), Allowed: r.Allowed,
		Movable:    c.Spec.ReleasePolicy == lbapi.ReleasePolicyOnDelete && !c.Spec.RequireAllocated,
		Generation: c.Generation, Releasing: c.Spec.Intent == lbapi.IntentRelease,
	}
}

func (c claimSet) forScope(r *Reconciler) claimSet {
	out := claimSet{}
	for name, x := range c {
		if r.scope(x) {
			out[name] = x
		}
	}
	return out
}

func compatible(a, b *lbapi.ServiceReference) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Name == b.Name && a.Namespace == b.Namespace && (a.UID == "" || b.UID == "" || a.UID == b.UID)
}

// Slots track rotation. Missing slots cannot cancel an explicit hold or
// turn unreadable protection into proof that the address is free.
func responsible(c *claim, ip netip.Addr) bool {
	if released(c) {
		return false
	}
	if refers(c, ip) {
		return true
	}
	if c.Spec.ReleasePolicy != lbapi.ReleasePolicyExplicit {
		return false
	}
	p := c.Status.Protection
	if address(c.Spec.VIP) != ip && (p == nil || address(p.VIP) != ip) {
		return false
	}
	return requestFacts(c).Derive().Duty != protection.Unestablished
}

func refers(c *claim, ip netip.Addr) bool {
	return address(c.Status.CurrentVIP) == ip || address(c.Status.CandidateVIP) == ip || address(c.Status.RetiringVIP) == ip
}

func released(c *claim) bool {
	return releaseComplete(c) && c.Status.Result == lbapi.ResultReleased && c.Status.RequestID == c.Spec.RequestID && c.Generation == c.Status.ObservedGeneration
}

func ownerMatches(c *claim, o incus.ServiceOwner) bool {
	ref := c.Spec.ServiceRef
	return ref != nil && ref.Name == o.Name && ref.Namespace == o.Namespace && (ref.UID == "" || string(ref.UID) == o.UID)
}
