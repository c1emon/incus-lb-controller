// Package consumer illustrates consumer-side checks before Claim creation.
package consumer

import (
	"fmt"
	"net/netip"
	"slices"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
)

type Deployment struct {
	Class      string
	CIDRs      []netip.Prefix
	Namespaces []string
}

func CreateClaim(owners []Deployment, c *lbapi.VIPReservationClaim, create func(*lbapi.VIPReservationClaim) error) error {
	proof, present := c.Annotations[lbapi.UnstartedAnnotation]
	if c.Spec.ReleasePolicy == lbapi.ReleasePolicyExplicit {
		if proof != "v1" || c.Spec.Intent != lbapi.IntentReserve || c.Spec.RequestID == "" || c.UID != "" || c.ResourceVersion != "" {
			return fmt.Errorf("expected a new Explicit Reserve with request ID and initial evidence")
		}
	} else if present {
		return fmt.Errorf("initial evidence only applies to Explicit requests")
	}
	ip, err := netip.ParseAddr(c.Spec.VIP)
	if err != nil {
		return err
	}
	if ip.Is4In6() || ip.Zone() != "" {
		return fmt.Errorf("VIP must be a plain IPv4 or IPv6 address")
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
