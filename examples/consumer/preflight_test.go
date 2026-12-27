package consumer_test

import (
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/examples/consumer"
)

func TestConsumerPreflight(t *testing.T) {
	deployment := consumer.Deployment{Class: lbapi.LoadBalancerClass, CIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("::/0")}, Namespaces: []string{"git"}}
	for _, tt := range []struct {
		class, ip, ns string
		count         int
		ok            bool
	}{
		{deployment.Class, "192.0.2.1", "git", 1, true},
		{deployment.Class, "2001:db8::1", "git", 1, true},
		{deployment.Class, "::ffff:192.0.2.1", "git", 1, false},
		{deployment.Class, "fe80::1%eth0", "git", 1, false},
		{"other", "192.0.2.1", "git", 1, false},
		{deployment.Class, "192.0.3.1", "git", 1, false},
		{deployment.Class, "192.0.2.1", "other", 1, false},
		{deployment.Class, "192.0.2.1", "git", 2, false},
	} {
		owners := []consumer.Deployment{deployment, deployment}
		called := false
		err := consumer.CreateClaim(owners[:tt.count], &lbapi.VIPReservationClaim{Spec: lbapi.VIPReservationClaimSpec{VIP: tt.ip, LoadBalancerClass: tt.class, ServiceRef: &lbapi.ServiceReference{Namespace: tt.ns}}}, func(*lbapi.VIPReservationClaim) error { called = true; return nil })
		if (err == nil) != tt.ok || called != tt.ok {
			t.Fatal(tt)
		}
	}
}
