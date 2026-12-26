package controller

import (
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
)

func TestFamilyActionPrecedence(t *testing.T) {
	f := newReconcileFixture(t)
	for _, tc := range []struct {
		name                         string
		invalid, restricted, leaving bool
		v4, v6                       familyAction
	}{
		{"valid", false, false, false, reconcileFamily, releaseFamily},
		{"inconsistent", true, false, false, reconcileFamily, parkFamily},
		{"restriction and mismatch", true, true, false, closeFamily, parkFamily},
		{"restriction and removal", false, true, false, closeFamily, releaseFamily},
		{"exit", true, true, true, exitService, exitService},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := f.get()
			if tc.invalid {
				s.Annotations[lbapi.VIP6Annotation] = vip6.String()
			}
			if tc.restricted {
				s.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey] = "invalid"
			}
			if tc.leaving {
				s.Spec.Type = corev1.ServiceTypeClusterIP
			}
			input := classifyService(s, f.r.WatchNamespaces, f.r.Allowed)
			if input.action(corev1.IPv4Protocol) != tc.v4 || input.action(corev1.IPv6Protocol) != tc.v6 {
				t.Fatalf("wrong actions %v %v", input.action(corev1.IPv4Protocol), input.action(corev1.IPv6Protocol))
			}
		})
	}
}

func TestSlotDecisionCheckpoints(t *testing.T) {
	s := new(corev1.Service)
	empty := netip.Addr{}
	first := familyBinding{}.checkpoint(s, empty, vipA)
	if !first.canPublishCandidate(false) {
		t.Fatal("idle first allocation blocked")
	}
	next := first.checkpoint(s, vipA, vipB)
	if next.canPublishCandidate(false) || !next.canPublishCandidate(true) {
		t.Fatal("switch readiness")
	}
	for _, tc := range []struct {
		want     netip.Addr
		blocked  bool
		decision slotDecision
	}{
		{empty, false, slotDecision{disable: vipB}},
		{vipB, false, slotDecision{ensure: vipB}},
		{vipB, true, slotDecision{}},
		{vipC, false, slotDecision{retire: vipB}},
	} {
		if got := next.decideSlot(tc.want, tc.blocked); got != tc.decision {
			t.Fatal("unexpected slot outcome", got)
		}
	}
	committed := next.checkpoint(s, vipB, vipC)
	if committed.Current != vipB || committed.Retiring != vipA || committed.Candidate.IsValid() || committed.decideSlot(vipC, false).retire != vipA {
		t.Fatal("skipped retirement")
	}
	committed.retired(vipA, vipC, s)
	if committed.Candidate.IsValid() || committed.checkpoint(s, vipB, vipC).Candidate != vipC {
		t.Fatal("replacement checkpoint")
	}
}

func TestPublicationWireFormat(t *testing.T) {
	for _, tc := range []struct {
		ok      bool
		v4      netip.Addr
		message string
	}{
		{true, vipA, "All requested VIPs are published\nPublished IPv6 VIP: 2001:db8::40\nPublished IPv4 VIP: 192.0.2.40"},
		{false, netip.Addr{}, "Requested VIPs are not all published\nPublished IPv6 VIP: 2001:db8::40"},
	} {
		s := new(corev1.Service)
		s.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}
		setRequestCondition(s, publicationOrder(s), map[corev1.IPFamily]netip.Addr{corev1.IPv6Protocol: vip6, corev1.IPv4Protocol: tc.v4}, tc.ok)
		c := meta.FindStatusCondition(s.Status.Conditions, lbapi.ConditionIPRequestSatisfied)
		if c == nil || c.Message != tc.message || !confirmedPublication(s, vip6) || confirmedPublication(s, vipA) != tc.ok {
			t.Fatal("incompatible status", c)
		}
		c.Message += "\nPublished IPv6 VIP: 2001:db8::40"
		if confirmedPublication(s, vip6) {
			t.Fatal("duplicate family accepted")
		}
	}
}
