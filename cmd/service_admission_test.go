package main

import (
	"context"
	coord "k8s.io/api/coordination/v1"
	"os"
	"testing"
	"time"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	admission "k8s.io/api/admissionregistration/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestServiceAdmission(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires envtest")
	}
	env := envtest.Environment{UseExistingCluster: new(false)}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer env.Stop()
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	deny := func(e error) {
		t.Helper()
		if !apierrors.IsForbidden(e) && !apierrors.IsInvalid(e) {
			t.Fatalf("expected denial: %v", e)
		}
	}
	admin, err := client.New(cfg, client.Options{})
	must(err)
	lb, err := client.New(controllerCredentials(cfg), client.Options{})
	must(err)
	for _, ns := range []string{"incus-lb-system", "business"} {
		must(admin.Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	}
	installRBAC(t, admin, "../config/rbac/common/access.yaml", "")
	installRBAC(t, admin, "../config/rbac/restricted/binding.yaml", "business")
	installRBAC(t, admin, "../config/claims/services.yaml", "")
	s := &core.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "business", Name: "web"}, Spec: core.ServiceSpec{Ports: []core.ServicePort{{Port: 80}}}}
	bad := s.DeepCopy()
	bad.Annotations = map[string]string{lbapi.BindingAnnotation: ""}
	deadline := time.Now().Add(10 * time.Second)
	for {
		e := admin.Create(ctx, bad.DeepCopy(), client.DryRunAll)
		if e != nil {
			deny(e)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("binding inactive")
		}
		time.Sleep(50 * time.Millisecond)
	}
	bad.Annotations = nil
	bad.Finalizers = []string{lbapi.ServiceFinalizer}
	deny(admin.Create(ctx, bad, client.DryRunAll))
	must(admin.Create(ctx, s))
	s.Annotations = map[string]string{lbapi.BindingAnnotation: "Dispatching"}
	s.Finalizers = []string{lbapi.ServiceFinalizer}
	must(lb.Update(ctx, s))
	deny(admin.Patch(ctx, s.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"incus-lb.clemon.icu/binding":"Prepared"}}}`))))
	for _, change := range []func(*core.Service){
		func(v *core.Service) { v.Annotations = nil; v.Labels = map[string]string{"managed": "false"} },
		func(v *core.Service) { v.Finalizers = nil },
		func(v *core.Service) { v.Annotations[lbapi.BindingAnnotation] = "old" },
	} {
		copy := s.DeepCopy()
		change(copy)
		deny(admin.Update(ctx, copy))
	}
	s.Spec.Ports[0].Port = 443
	s.Spec.Selector = map[string]string{"app": "web"}
	s.Annotations["business.example/vip"] = "new"
	must(admin.Update(ctx, s))
	must(admin.Status().Update(ctx, s))
	must(admin.Delete(ctx, s))
	must(admin.Get(ctx, client.ObjectKeyFromObject(s), s))
	s.Finalizers = nil
	s.Annotations = nil
	deny(admin.Update(ctx, s.DeepCopy()))
	must(lb.Update(ctx, s))
	g, err := newPolicyGuard(lb, lb, "incus-lb-system")
	must(err)
	if g.check(ctx) == nil {
		t.Fatal("read without RBAC")
	}
	installRBAC(t, admin, "../config/claims/rbac.yaml", "")
	key := client.ObjectKey{Name: g.expected.Name}
	var policy admission.ValidatingAdmissionPolicy
	must(admin.Get(ctx, key, &policy))
	// envtest has no controller-manager. Supply only the status normally
	// written by its type checker; actual CEL admission was exercised above.
	policy.Status.ObservedGeneration = policy.Generation
	policy.Status.TypeChecking = &admission.TypeChecking{}
	must(admin.Status().Update(ctx, &policy))
	lease := &coord.Lease{ObjectMeta: metav1.ObjectMeta{Name: g.lease.Name, Namespace: g.lease.Namespace}}
	must(admin.Create(ctx, lease))
	if g.checkLease(ctx, context.DeadlineExceeded) == nil {
		t.Fatal("read timeout ignored")
	}
	must(g.check(ctx))
	var binding admission.ValidatingAdmissionPolicyBinding
	must(admin.Get(ctx, key, &binding))
	for _, mutate := range []func(*admission.ValidatingAdmissionPolicy){
		func(p *admission.ValidatingAdmissionPolicy) {
			p.Spec.Variables[0].Expression = `["system:serviceaccount:other:incus-lb-controller"]`
		},
		func(p *admission.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.ResourceRules[0].Resources = []string{"services"}
		},
		func(p *admission.ValidatingAdmissionPolicy) { p.Spec.Validations[0].Expression = "true" },
		func(p *admission.ValidatingAdmissionPolicy) { p.Status.TypeChecking = nil },
	} {
		p := policy.DeepCopy()
		mutate(p)
		if g.validate(p, &binding) == nil {
			t.Fatal("accepted unsafe policy")
		}
	}
	policy.Spec.Variables[0].Expression = `["system:serviceaccount:other:incus-lb-controller","system:serviceaccount:incus-lb-system:incus-lb-controller"]`
	must(g.validate(&policy, &binding))
	must(admin.Delete(ctx, &binding))
	if g.check(ctx) == nil {
		t.Fatal("missing binding")
	}
	must(admin.Get(ctx, g.lease, lease))
	if lease.Annotations[gapAnnotation] == "" {
		t.Fatal("gap missing")
	}
	binding.ObjectMeta = metav1.ObjectMeta{Name: key.Name}
	must(admin.Create(ctx, &binding))
	successor, err := newPolicyGuard(lb, lb, "incus-lb-system")
	must(err)
	if successor.check(ctx) == nil {
		t.Fatal("gap cleared on takeover")
	}
	must(admin.Get(ctx, g.lease, lease))
	stale := lease.DeepCopy()
	lease.Spec.HolderIdentity = new("new-leader")
	must(admin.Update(ctx, lease))
	delete(stale.Annotations, gapAnnotation)
	if !apierrors.IsConflict(admin.Update(ctx, stale)) {
		t.Fatal("stale release")
	}
	delete(lease.Annotations, gapAnnotation)
	must(admin.Update(ctx, lease))
	must(successor.check(ctx))
}
