package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/c1emon/incus-lb-controller/config/claims"
	admission "k8s.io/api/admissionregistration/v1"
	auth "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

type policyGuard struct {
	reader   client.Reader
	writer   client.Writer
	expected admission.ValidatingAdmissionPolicy
	username string
	verified bool
}

func newPolicyGuard(reader client.Reader, writer client.Writer, namespace string) (*policyGuard, error) {
	g := &policyGuard{reader: reader, writer: writer, username: "system:serviceaccount:" + namespace + ":incus-lb-controller"}
	raw, _, _ := strings.Cut(claims.ServicePolicy, "\n---")
	if e := yaml.UnmarshalStrict([]byte(raw), &g.expected); e != nil {
		return nil, e
	}
	return g, nil
}

// Called before starting the manager, then by its single worker on takeover
// and on every new view. Do not cache service policy or binding results.
func (g *policyGuard) check(ctx context.Context) error {
	if !g.verified {
		var review auth.SelfSubjectReview
		if err := g.writer.Create(ctx, &review); err != nil {
			return fmt.Errorf("verify controller identity: %w", err)
		}
		if review.Status.UserInfo.Username != g.username {
			return errors.New("unexpected controller identity")
		}
		g.verified = true
	}
	var p admission.ValidatingAdmissionPolicy
	var b admission.ValidatingAdmissionPolicyBinding
	key := client.ObjectKey{Name: g.expected.Name}
	if err := g.reader.Get(ctx, key, &p); err != nil {
		return fmt.Errorf("read Service policy: %w", err)
	}
	if err := g.reader.Get(ctx, key, &b); err != nil {
		return fmt.Errorf("read Service policy binding: %w", err)
	}
	return g.validate(&p, &b)
}
func (g *policyGuard) validate(p *admission.ValidatingAdmissionPolicy, b *admission.ValidatingAdmissionPolicyBinding) error {
	if p.DeletionTimestamp != nil || b.DeletionTimestamp != nil || b.Spec.PolicyName != g.expected.Name || b.Spec.MatchResources != nil || b.Spec.ParamRef != nil || !slices.Contains(b.Spec.ValidationActions, admission.Deny) {
		return errors.New("Service admission Deny binding inactive or restricted")
	}
	if p.Generation < 1 || p.Status.ObservedGeneration != p.Generation || p.Status.TypeChecking == nil || len(p.Status.TypeChecking.ExpressionWarnings) != 0 {
		return errors.New("Service policy type checking incomplete or failed")
	}
	spec := p.Spec.DeepCopy()
	if len(spec.Variables) == 0 || spec.MatchConstraints == nil {
		return errors.New("incomplete Service policy")
	}
	var identities []string
	if json.Unmarshal([]byte(spec.Variables[0].Expression), &identities) != nil || !slices.Contains(identities, g.username) {
		return errors.New("Service policy does not trust this controller")
	}
	for _, id := range identities {
		fields := strings.Split(id, ":")
		if len(fields) != 4 || fields[0] != "system" || fields[1] != "serviceaccount" || len(validation.IsDNS1123Label(fields[2])) != 0 || fields[3] != "incus-lb-controller" {
			return errors.New("invalid Service controller allowlist")
		}
	}
	spec.Variables[0].Expression = g.expected.Spec.Variables[0].Expression
	// Normalize API server defaults only. Selectors must not exclude any object.
	m := spec.MatchConstraints
	if m.MatchPolicy != nil && *m.MatchPolicy == admission.Equivalent {
		m.MatchPolicy = nil
	}
	if m.NamespaceSelector != nil && len(m.NamespaceSelector.MatchLabels)+len(m.NamespaceSelector.MatchExpressions) == 0 {
		m.NamespaceSelector = nil
	}
	if m.ObjectSelector != nil && len(m.ObjectSelector.MatchLabels)+len(m.ObjectSelector.MatchExpressions) == 0 {
		m.ObjectSelector = nil
	}
	if !equality.Semantic.DeepEqual(*spec, g.expected.Spec) {
		return errors.New("unexpected Service admission scope or validation")
	}
	return nil
}
