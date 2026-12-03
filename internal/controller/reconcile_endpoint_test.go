package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestBindingEndpointOnRestart(t *testing.T) {
	const endpoint = "https://incus.example:8443"
	for _, tc := range []struct {
		name, original, current string
		same                    bool
	}{
		{"add root slash", endpoint, endpoint + "/", true},
		{"remove root slash", endpoint + "/", endpoint, true},
		{"different host", endpoint, "https://other.example:8443/", false},
		{"different port", endpoint + "/", "https://incus.example:9443", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.r.Endpoint = tc.original
			f.steps(3)
			f.restart()
			f.r.Endpoint = tc.current
			if !tc.same {
				// The new endpoint has its own inventory. Keep f.store as
				// the original endpoint so its listener can be checked below.
				f.r.Store = newReconcileFixture(t).store
			}
			f.edit(func(s *corev1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"198.51.100.0/24"} })
			err := f.step()
			lb, exists := f.store.lbs[vipA]
			if !exists || (err == nil) != tc.same || (len(lb.rules.Ports) == 0) != tc.same {
				t.Fatalf("endpoint change: exists=%v ports=%d error=%v", exists, len(lb.rules.Ports), err)
			}
		})
	}
}
