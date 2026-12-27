package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/c1emon/incus-lb-controller/config/claims"
	"github.com/c1emon/incus-lb-controller/internal/controller"
	admission "k8s.io/api/admissionregistration/v1"
	auth "k8s.io/api/authentication/v1"
	coord "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

type policyGuard struct {
	reader     client.Reader
	writer     client.Writer
	expected   admission.ValidatingAdmissionPolicy
	username   string
	verified   bool
	lease      client.ObjectKey
	gapMu      sync.Mutex // startup reporter and the elected worker share one observation
	pendingGap string
}

func newPolicyGuard(reader client.Reader, writer client.Writer, namespace string) (*policyGuard, error) {
	g := &policyGuard{lease: client.ObjectKey{Name: controller.LeaseName, Namespace: namespace}, reader: reader, writer: writer, username: "system:serviceaccount:" + namespace + ":incus-lb-controller"}
	raw, _, _ := strings.Cut(claims.ServicePolicy, "\n---")
	if e := yaml.UnmarshalStrict([]byte(raw), &g.expected); e != nil {
		return nil, e
	}
	return g, nil
}

// Called before starting the manager, then by its single worker on takeover
// and on every new view. Do not cache service policy or binding results.
func (g *policyGuard) inspect(ctx context.Context) error {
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
		if apierrors.IsNotFound(err) {
			return errors.Join(errAdmissionGap, err)
		}
		return fmt.Errorf("read Service policy: %w", err)
	}
	if err := g.reader.Get(ctx, key, &b); err != nil {
		if apierrors.IsNotFound(err) {
			return errors.Join(errAdmissionGap, err)
		}
		return fmt.Errorf("read Service policy binding: %w", err)
	}
	if err := g.validate(&p, &b); err != nil {
		if errors.Is(err, errAwaitingTypeCheck) {
			return err
		}
		return errors.Join(errAdmissionGap, err)
	}
	return nil
}
func (g *policyGuard) validate(p *admission.ValidatingAdmissionPolicy, b *admission.ValidatingAdmissionPolicyBinding) error {
	if p.DeletionTimestamp != nil || b.DeletionTimestamp != nil || b.Spec.PolicyName != g.expected.Name || b.Spec.MatchResources != nil || b.Spec.ParamRef != nil || !slices.Contains(b.Spec.ValidationActions, admission.Deny) {
		return errors.New("Service admission Deny binding inactive or restricted")
	}
	if p.Status.TypeChecking != nil && len(p.Status.TypeChecking.ExpressionWarnings) > 0 {
		return errors.New("Service policy type checking failed")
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
	if p.Generation < 1 || p.Status.ObservedGeneration != p.Generation || p.Status.TypeChecking == nil {
		return errAwaitingTypeCheck
	}
	return nil
}

const gapAnnotation = "incus-lb.clemon.icu/admission-gap"

var errAdmissionGap = errors.New("Service admission gap requires manual verification")
var errAwaitingTypeCheck = errors.New("awaiting Service policy type checking")

func (g *policyGuard) check(ctx context.Context) error {
	return g.checkLease(ctx, g.inspect(ctx))
}

func checkCutoverLease(ctx context.Context, reader client.Reader, key client.ObjectKey) error {
	var lease coord.Lease
	if err := reader.Get(ctx, key, &lease); err != nil {
		return client.IgnoreNotFound(err)
	}
	if _, ok := lease.Annotations[gapAnnotation]; ok {
		return errAdmissionGap
	}
	return nil
}

// A known gap always fences the observer, even if the Lease is temporarily
// unavailable. Only a later healthy inspection may mark the event for review.
func (g *policyGuard) checkLease(ctx context.Context, inspection error) error {
	if observed, err := g.publishGap(ctx, errors.Is(inspection, errAdmissionGap)); observed {
		return errors.Join(inspection, errAdmissionGap, err)
	}
	if inspection != nil {
		return inspection
	}
	var lease coord.Lease
	if err := g.reader.Get(ctx, g.lease, &lease); err != nil {
		return fmt.Errorf("check admission gap on election Lease: %w", err)
	}
	event, exists := lease.Annotations[gapAnnotation]
	if !exists {
		return nil
	}
	if id, open := strings.CutPrefix(event, "open-"); open {
		lease.Annotations[gapAnnotation] = "review-" + id
		if err := g.writer.Update(ctx, &lease); err != nil {
			return errors.Join(errAdmissionGap, err)
		}
	}
	return fmt.Errorf("%w on Lease %s event %s", errAdmissionGap, g.lease, lease.Annotations[gapAnnotation])
}

// Re-read the full Lease after each renewal conflict. Retry the same event
// after an ambiguous response, but never reopen a review of that exact ID.
func (g *policyGuard) publishGap(ctx context.Context, observed bool) (bool, error) {
	g.gapMu.Lock()
	defer g.gapMu.Unlock()
	if observed {
		g.pendingGap = string(uuid.NewUUID())
	}
	if g.pendingGap == "" {
		return false, nil
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var lease coord.Lease
		if err := g.reader.Get(ctx, g.lease, &lease); err != nil {
			return err
		}
		event := lease.Annotations[gapAnnotation]
		if strings.HasPrefix(event, "open-") || event == "review-"+g.pendingGap {
			return nil
		}
		if lease.Annotations == nil {
			lease.Annotations = map[string]string{}
		}
		lease.Annotations[gapAnnotation] = "open-" + g.pendingGap
		return g.writer.Update(ctx, &lease)
	})
	if err == nil {
		g.pendingGap = ""
	}
	return true, err
}

// The Lease may not exist until manager startup. A standby cannot rely
// on the controller queue to finish recording its startup observation.
func (*policyGuard) NeedLeaderElection() bool { return false }

func (g *policyGuard) Start(ctx context.Context) error {
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := g.publishGap(attempt, false)
		cancel()
		if err == nil {
			return nil
		}
		ctrl.LoggerFrom(ctx).Error(err, "waiting to record Service admission gap on election Lease")
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	return nil
}
