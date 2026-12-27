package v1alpha1_test

import (
	"os"
	"slices"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

// Exercise the same public imports a consumer uses and compare against the
// installed schema, independently of the controller's Go definitions.
func TestClaimAPIContract(t *testing.T) {
	data, err := os.ReadFile("../../config/claims/crd/claim.yaml")
	if err != nil {
		t.Fatal(err)
	}
	type field struct {
		Properties map[string]field
		Enum       []string
		Default    any
	}
	var crd struct {
		Spec struct {
			Group    string
			Names    struct{ Kind, Plural string }
			Versions []struct {
				Name   string
				Schema struct{ OpenAPIV3Schema field }
			}
		}
	}
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	spec := crd.Spec
	if spec.Group != lbapi.Group || spec.Names.Kind != lbapi.VIPReservationClaimKind || spec.Names.Plural != lbapi.VIPReservationClaimResource {
		t.Fatalf("unexpected CRD identity: %s %v", spec.Group, spec.Names)
	}
	scheme := runtime.NewScheme()
	if err := lbapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	gvk := lbapi.GroupVersion.WithKind(spec.Names.Kind)
	obj, err := scheme.New(gvk)
	if _, ok := obj.(*lbapi.VIPReservationClaim); !ok || err != nil {
		t.Fatalf("registered %s as %T: %v", gvk, obj, err)
	}
	var fields map[string]field
	for _, v := range spec.Versions {
		if v.Name == lbapi.Version {
			fields = v.Schema.OpenAPIV3Schema.Properties
		}
	}
	if fields == nil || gvk.Group != spec.Group || gvk.Version != lbapi.Version {
		t.Fatalf("CRD version does not match %s", gvk)
	}
	check := func(section, name string, want ...string) {
		t.Helper()
		got := fields[section].Properties[name].Enum
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s.%s: CRD has %v, Go has %v", section, name, got, want)
		}
	}
	check("spec", "protocol", lbapi.ProtocolTCP, lbapi.ProtocolUDP)
	check("spec", "releasePolicy", lbapi.ReleasePolicyOnDelete, lbapi.ReleasePolicyExplicit)
	check("spec", "intent", lbapi.IntentReserve, lbapi.IntentRelease)
	check("status", "result", lbapi.ResultPending, lbapi.ResultReserved, lbapi.ResultRejected,
		lbapi.ResultUnknown, lbapi.ResultInvalidated, lbapi.ResultReleased)
	if got := fields["spec"].Properties["releasePolicy"].Default; got != lbapi.ReleasePolicyOnDelete {
		t.Errorf("unexpected releasePolicy default: %v", got)
	}
}

// These values are consumed across controllers but are not enums in the CRD.
func TestConsumerProtocolStrings(t *testing.T) {
	for got, want := range map[string]string{
		lbapi.LoadBalancerClass:           "incus-lb.clemon.icu/ovn",
		lbapi.VIP4Annotation:              "incus-lb.clemon.icu/vip4",
		lbapi.VIP6Annotation:              "incus-lb.clemon.icu/vip6",
		lbapi.VIP4ClaimAnnotation:         "incus-lb.clemon.icu/vip4-claim",
		lbapi.VIP6ClaimAnnotation:         "incus-lb.clemon.icu/vip6-claim",
		lbapi.BindingAnnotation:           "incus-lb.clemon.icu/binding",
		lbapi.ServiceFinalizer:            "incus-lb.clemon.icu/cleanup",
		lbapi.ClaimFinalizerPrefix:        "incus-lb.clemon.icu/cleanup-v1-",
		lbapi.ConditionIPRequestSatisfied: "incus-lb.clemon.icu/IPRequestSatisfied",
		lbapi.ConditionReconciled:         "incus-lb.clemon.icu/Reconciled",
		lbapi.ReasonPreviouslyReserved:    "PreviouslyReserved",
		lbapi.ReasonReserveUnverified:     "ReserveUnverified",
		lbapi.ReasonReserveHistoryUnknown: "ReserveHistoryUnknown",
		lbapi.ReasonReleaseInProgress:     "ReleaseInProgress",
		lbapi.ReasonReleaseHistoryUnknown: "ReleaseHistoryUnknown",
		lbapi.ReasonReleaseUnverified:     "ReleaseUnverified",
		lbapi.ReasonProtectionInterrupted: "ProtectionInterrupted",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
