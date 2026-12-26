// Package consumer illustrates consumer-side checks before Claim creation.
package consumer

import (
	"fmt"
	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"net/netip"
	"slices"
)

type Deployment struct {
	Class      string
	CIDRs      []netip.Prefix
	Namespaces []string
}

func CreateClaim(owners []Deployment, c *v.VIPReservationClaim, create func(*v.VIPReservationClaim) error) error {
	ip, err := netip.ParseAddr(c.Spec.VIP)
	if err != nil {
		return err
	}
	matches := 0
	for _, o := range owners {
		if o.Class != c.Spec.LoadBalancerClass || !slices.ContainsFunc(o.CIDRs, func(p netip.Prefix) bool { return p.Contains(ip) }) {
			continue
		}
		if ref := c.Spec.ServiceRef; ref != nil && len(o.Namespaces) > 0 && !slices.Contains(o.Namespaces, ref.Namespace) {
			continue
		}
		matches++
	}
	if matches != 1 {
		return fmt.Errorf("expected one responsible deployment, found %d", matches)
	}
	return create(c)
}
