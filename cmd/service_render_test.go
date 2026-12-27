package main

import (
	"bytes"
	"os/exec"
	"testing"

	admission "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/yaml"
)

func TestRenderedServicePolicy(t *testing.T) {
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("requires kubectl kustomize")
	}
	guard, err := newPolicyGuard(nil, nil, "incus-lb-system")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"default", "cluster-wide"} {
		t.Run(dir, func(t *testing.T) {
			out, err := exec.Command("kubectl", "kustomize", "../config/"+dir).Output()
			if err != nil {
				t.Fatal(err)
			}
			for _, doc := range bytes.Split(out, []byte("\n---\n")) {
				var policy admission.ValidatingAdmissionPolicy
				if err := yaml.Unmarshal(doc, &policy); err != nil {
					t.Fatal(err)
				}
				if policy.Kind != "ValidatingAdmissionPolicy" || policy.Name != guard.expected.Name {
					continue
				}
				if !equality.Semantic.DeepEqual(policy.Spec, guard.expected.Spec) {
					t.Fatal("rendered Service policy differs from embedded policy")
				}
				return
			}
			t.Fatal("Service policy missing from rendered manifests")
		})
	}
}
