package controller

import (
	"net/netip"
	"strings"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPublicationRecordCompatibility(t *testing.T) {
	// Literal persisted values must remain readable across upgrades.
	const header = "Requested VIPs are not all published"
	const entry = "Published IPv4 VIP: 192.0.2.40"
	for _, tc := range []struct {
		name, message string
		confirmed     bool
	}{
		{"partial dual stack", header + "\n" + entry, true},
		{"IPv6 first", header + "\nPublished IPv6 VIP: 2001:db8::40\n" + entry, true},
		{"legacy", header, false},
		{"unknown format", "v2\n" + entry, false},
		{"contradictory records", header + "\n" + entry + "\nPublished IPv4 VIP: 192.0.2.41", false},
		{"unknown record", header + "\n" + entry + "\nunknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := new(corev1.Service)
			s.Status.Conditions = []metav1.Condition{{Type: lbapi.ConditionIPRequestSatisfied, Status: metav1.ConditionFalse, Reason: "RequestPending", Message: tc.message}}
			if got := confirmedPublication(s, vipA); got != tc.confirmed {
				t.Fatalf("confirmed %v, want %v", got, tc.confirmed)
			}
		})
	}
}

func TestSyncConditionIndependentOfPublication(t *testing.T) {
	f := newReconcileFixture(t)
	f.steps(4)
	f.request(vipB)
	foreign := f.store.lbs[vipA]
	foreign.uid = "other"
	f.store.lbs[vipB] = foreign
	f.steps(1)
	check := func(reason string, status metav1.ConditionStatus, detail string) {
		t.Helper()
		c := meta.FindStatusCondition(f.get().Status.Conditions, lbapi.ConditionReconciled)
		if c == nil || c.Status != status || c.Reason != reason || !strings.Contains(c.Message, detail) {
			t.Fatalf("expected %s with %q, got %+v", reason, detail, c)
		}
	}
	if err := f.step(); err == nil {
		t.Fatal("expected conflict")
	}
	check("VIPConflict", metav1.ConditionFalse, vipB.String())
	delete(f.store.lbs, vipB)
	f.steps(2)
	f.store.deleteFailure = vipA
	if err := f.step(); err == nil {
		t.Fatal("expected retirement failure")
	}
	f.status(true, vipB)
	check("CleanupPending", metav1.ConditionFalse, vipA.String())
	f.store.deleteFailure = netip.Addr{}
	f.steps(3)
	check("Succeeded", metav1.ConditionTrue, "")
	f.r.Store = inventoryReadFailure{f.store}
	f.edit(func(s *corev1.Service) { s.Spec.Type = corev1.ServiceTypeClusterIP })
	if err := f.step(); err == nil {
		t.Fatal("expected unknown inventory")
	}
	check("OwnershipUnknown", metav1.ConditionFalse, "list owned VIPs")
	f.r.Store = f.store
	f.steps(1)
	if meta.FindStatusCondition(f.get().Status.Conditions, lbapi.ConditionReconciled) != nil {
		t.Fatal("stale sync condition on exit")
	}
}

func TestSatisfiedPublicationRecordCompatibility(t *testing.T) {
	s := new(corev1.Service)
	s.Status.Conditions = []metav1.Condition{{
		Type: lbapi.ConditionIPRequestSatisfied, Status: metav1.ConditionTrue,
		Reason: "Satisfied", Message: "All requested VIPs are published\nPublished IPv4 VIP: 192.0.2.40",
	}}
	if !confirmedPublication(s, vipA) {
		t.Fatal("lost historical satisfied publication record")
	}
}
