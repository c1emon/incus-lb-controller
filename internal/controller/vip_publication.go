package controller

import (
	"context"
	"errors"
	"net/netip"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
)

func (r *reconcileView) checkPublication(ctx context.Context, s *corev1.Service, records map[corev1.IPFamily]netip.Addr, expected map[corev1.IPFamily]incus.Rules) error {
	if r.snapshots == nil {
		return nil
	}
	b, e := r.loadBinding(s)
	if e != nil || b == nil {
		return e
	}
	for f, fb := range b.Families {
		ip := fb.Candidate
		if !ip.IsValid() || ip != records[f] {
			continue
		}
		snap, err := r.authorize(ctx, s, ip)
		if err != nil || snap.Owner != r.serviceOwner(s) {
			return errors.Join(errors.New("candidate publication disputed"), err, r.closeVIP(ctx, r.serviceOwner(s), ip))
		}
		if rules, ok := expected[f]; ok && (!snap.RulesKnown || !incus.EqualRules(snap.Rules, rules)) {
			return errors.Join(errors.New("candidate forwarding changed before publication"), r.closeVIP(ctx, r.serviceOwner(s), ip))
		}
	}
	return nil
}

// A committed status alone cannot promote a candidate across authorization
// changes. The same test applies when part or all of the binding was lost.
func (r *reconcileView) verifyRecovered(ctx context.Context, s *corev1.Service, ip netip.Addr) error {
	if r.snapshots == nil {
		return nil
	}
	snap, e := r.snapshots.ReadVIP(ctx, r.DeploymentUID, ip)
	if r.unresolved(ip) {
		return incus.ErrUncertain
	}
	// A definitive loss belongs to the normal withdrawal path. Never
	// close a foreign listener or keep advertising it as ours.
	if errors.Is(e, incus.ErrConflict) || e == nil && (!snap.Exists || snap.Owner.UID != "" && snap.Owner != r.serviceOwner(s)) {
		// Losing the destination does not establish authorization for
		// retiring the old address. Withdraw ingress but retain both slots
		// if a transfer, release or deletion crossed the status commit.
		_, sources := readPublications(s)
		cs, err := r.listClaims(ctx)
		if err != nil {
			return errors.Join(errLostPublication, errDisputedPublication, err)
		}
		if uid := sources[ip].uid; uid != "" {
			c := cs.uid(uid)
			if c == nil || !r.scope(c) || c.DeletionTimestamp != nil || c.Spec.Intent == "Release" || !matches(c.Spec.ServiceRef, s) || address(c.Spec.VIP) != ip {
				return errors.Join(errLostPublication, errDisputedPublication)
			}
		}
		for _, c := range cs {
			if !released(c) && refers(c, ip) && (c.Spec.Intent == "Release" || c.DeletionTimestamp != nil || !matches(c.Spec.ServiceRef, s)) {
				return errors.Join(errLostPublication, errDisputedPublication)
			}
		}
		return nil
	}
	if e == nil && snap.Owner != r.serviceOwner(s) {
		return errDisputedPublication
	}
	if e != nil {
		return e
	}
	if e = r.checkRecovered(ctx, s, snap); e != nil {
		return errors.Join(errDisputedPublication, e, r.closeVIP(ctx, r.serviceOwner(s), ip))
	}
	return nil
}

var errDisputedPublication = errors.New("published candidate authorization disputed")
var errLostPublication = errors.New("published candidate lost ownership")

func (r *reconcileView) checkRecovered(ctx context.Context, s *corev1.Service, snap incus.Snapshot) error {
	cs, err := r.listClaims(ctx)
	if err != nil {
		return err
	}
	ip := snap.VIP
	_, sources := readPublications(s)
	if uid := sources[ip].uid; uid != "" {
		c := cs.uid(uid)
		if c == nil || snap.Index(uid) < 0 || !matches(c.Spec.ServiceRef, s) {
			return incus.ErrConflict
		}
	}
	return r.access(ctx, snap, cs, s, nil)
}

func (p *reconcilePass) verifyCandidates(ctx context.Context, s *corev1.Service, records map[corev1.IPFamily]netip.Addr) error {
	if p.snapshots == nil {
		return nil
	}
	candidates := map[corev1.IPFamily]netip.Addr{}
	for f, ip := range records {
		if !p.frozen[f] {
			candidates[f] = ip
		}
	}
	return p.checkPublication(ctx, s, candidates, p.candidateRules)
}
