package main

import (
	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/config/examples"
	admission "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"net/netip"
	"os"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
	"testing"
	"time"
)

func TestClaimAdmission(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires envtest")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	deny := func(err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
			t.Fatalf("expected validation or authorization denial, got %v", err)
		}
	}
	env := envtest.Environment{UseExistingCluster: new(false), CRDDirectoryPaths: []string{"../config/claims/crd"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	must(err)
	defer env.Stop()
	as := func(cfg *rest.Config) client.Client { c, e := client.New(cfg, client.Options{}); must(e); return c }
	admin := as(cfg)
	lb := as(controllerCredentials(cfg))
	installRBAC(t, admin, "../config/claims/rbac.yaml", "")
	installRBAC(t, admin, "../config/claims/admission.yaml", "")
	ordinary := &v.VIPReservationClaim{ObjectMeta: metav1.ObjectMeta{Name: "admin"}, Spec: v.VIPReservationClaimSpec{VIP: "192.0.2.1"}}
	bad := ordinary.DeepCopy()
	bad.Name = "ext-test"
	deadline := time.Now().Add(10 * time.Second)
	for admin.Create(ctx, bad.DeepCopy(), client.DryRunAll) == nil {
		if time.Now().After(deadline) {
			t.Fatal("binding not active")
		}
		time.Sleep(100 * time.Millisecond)
	}
	must(admin.Create(ctx, ordinary))
	if ordinary.UID == "" || ordinary.Generation != 1 || ordinary.Spec.RequireAllocated || ordinary.Spec.ReleasePolicy != "OnDelete" {
		t.Fatal("defaults")
	}
	x := ordinary.DeepCopy()
	x.Spec.VIP = "2001:db8::1"
	deny(admin.Update(ctx, x))
	x = ordinary.DeepCopy()
	x.Spec.Protocol = "TCP"
	deny(admin.Update(ctx, x))
	x = ordinary.DeepCopy()
	x.Spec.Requester = "spoof"
	deny(admin.Update(ctx, x))
	marker := "incus-lb.clemon.icu/cleanup-test"
	x = ordinary.DeepCopy()
	x.Finalizers = []string{marker}
	deny(admin.Update(ctx, x))
	must(lb.Patch(ctx, x, client.MergeFrom(ordinary)))
	y := x.DeepCopy()
	y.Spec.VIP = "192.0.2.4"
	deny(lb.Patch(ctx, y, client.MergeFrom(x)))
	y = x.DeepCopy()
	y.Finalizers = []string{marker + "2"}
	deny(lb.Patch(ctx, y, client.MergeFrom(x)))
	ref := &v.ServiceReference{Namespace: "git", Name: "git-server", UID: "test"}
	allocated := &v.VIPReservationClaim{ObjectMeta: metav1.ObjectMeta{Name: "allocated"}, Spec: v.VIPReservationClaimSpec{VIP: "192.0.2.1", RequireAllocated: true, ServiceRef: ref}}
	must(admin.Create(ctx, allocated))
	allocated.Spec.ServiceRef = nil
	deny(admin.Update(ctx, allocated))
	patch, err := os.ReadFile("../config/examples/consumer-patch.yaml")
	must(err)
	raw, err := yaml.YAMLToJSON(patch)
	must(err)
	must(admin.Patch(ctx, &admission.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: "claims.incus-lb.clemon.icu"}}, client.RawPatch(types.JSONPatchType, raw)))
	installRBAC(t, admin, "../config/examples/consumer-rbac.yaml", "")
	natUser := "system:serviceaccount:external-nat-system:external-nat-controller"
	otherUser := "system:serviceaccount:example:consumer"
	external := func(user string) client.Client {
		cc := rest.CopyConfig(cfg)
		cc.Impersonate.UserName = user
		return as(cc)
	}
	nat, other := external(natUser), external(otherUser)
	c := &v.VIPReservationClaim{ObjectMeta: metav1.ObjectMeta{Name: "ext-nat-test", Finalizers: []string{"external-nat.clemon.icu/protection"}}, Spec: v.VIPReservationClaimSpec{VIP: "192.0.2.1", ServiceRef: ref, LoadBalancerClass: v.Group + "/ovn", Requester: natUser, RequireAllocated: true, Protocol: "TCP", ServicePort: 443, ReleasePolicy: "Explicit", Intent: "Reserve", RequestID: "a"}}
	second := c.DeepCopy()
	second.Name = "ext-example-test"
	second.Spec.Requester = otherUser
	second.Finalizers = []string{"example.org/protection"}
	second.Spec.RequireAllocated = false
	deadline = time.Now().Add(10 * time.Second)
	for {
		err = nat.Create(ctx, c)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	must(other.Create(ctx, second))
	deny(other.Delete(ctx, c))
	deny(nat.Delete(ctx, second))
	deny(other.Update(ctx, c.DeepCopy()))
	deny(nat.Status().Update(ctx, c.DeepCopy()))
	for _, change := range []func(*v.VIPReservationClaim){
		func(a *v.VIPReservationClaim) { a.Spec.Requester = otherUser },
		func(a *v.VIPReservationClaim) { a.Name = "ext-example-spoof" },
		func(a *v.VIPReservationClaim) { a.Spec.LoadBalancerClass = "other" },
		func(a *v.VIPReservationClaim) { a.Finalizers = nil },
		func(a *v.VIPReservationClaim) { a.Spec.Intent = "Release" },
		func(a *v.VIPReservationClaim) { a.Spec.ServiceRef.UID = "" },
	} {
		a := c.DeepCopy()
		a.ObjectMeta = metav1.ObjectMeta{Name: "ext-nat-new", Finalizers: a.Finalizers}
		change(a)
		deny(nat.Create(ctx, a))
	}
	attempt := func() { a := c.DeepCopy(); a.Spec.RequestID = "b"; deny(nat.Update(ctx, a)) }
	attempt()
	a := c.DeepCopy()
	a.Finalizers = nil
	deny(nat.Update(ctx, a))
	receipt := func(result, id string, g int64) {
		c.Status = v.VIPReservationClaimStatus{Result: result, RequestID: id, ObservedGeneration: g, LastTransitionTime: metav1.Now()}
		must(lb.Status().Update(ctx, c))
	}
	receipt("Invalidated", "bad", 1)
	attempt()
	receipt("Invalidated", "a", 2)
	attempt()
	receipt("Invalidated", "a", 1)
	c.Spec.RequestID = "b"
	must(nat.Update(ctx, c))
	deny(nat.Delete(ctx, c, client.PropagationPolicy(metav1.DeletePropagationForeground)))
	must(nat.Delete(ctx, c))
	must(nat.Get(ctx, client.ObjectKeyFromObject(c), c))
	receipt("Invalidated", "b", c.Generation)
	a = c.DeepCopy()
	a.Spec.RequestID = "c"
	deny(nat.Update(ctx, a))
	c.Spec.Intent = "Release"
	c.Spec.RequestID = "r"
	must(nat.Update(ctx, c))
	a = c.DeepCopy()
	a.Spec.Intent = "Reserve"
	deny(nat.Update(ctx, a))
	a = c.DeepCopy()
	a.Spec.RequestID = "s"
	deny(nat.Update(ctx, a))
	receipt("Released", "r", c.Generation-1)
	a = c.DeepCopy()
	a.Finalizers = nil
	deny(nat.Update(ctx, a))
	receipt("Released", "r", c.Generation)
	c.Finalizers = nil
	must(nat.Update(ctx, c))
	second.Spec.Intent = "Release"
	second.Spec.RequestID = "early"
	must(other.Update(ctx, second))
}
func TestConsumerPreflight(t *testing.T) {
	deployment := examples.Deployment{Class: v.Group + "/ovn", CIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, Namespaces: []string{"git"}}
	for _, tt := range []struct {
		class, ip, ns string
		count         int
		ok            bool
	}{
		{deployment.Class, "192.0.2.1", "git", 1, true}, {"other", "192.0.2.1", "git", 1, false}, {deployment.Class, "192.0.3.1", "git", 1, false}, {deployment.Class, "192.0.2.1", "other", 1, false}, {deployment.Class, "192.0.2.1", "git", 2, false},
	} {
		owners := []examples.Deployment{deployment, deployment}
		called := false
		err := examples.CreateClaim(owners[:tt.count], &v.VIPReservationClaim{Spec: v.VIPReservationClaimSpec{VIP: tt.ip, LoadBalancerClass: tt.class, ServiceRef: &v.ServiceReference{Namespace: tt.ns}}}, func(*v.VIPReservationClaim) error { called = true; return nil })
		if (err == nil) != tt.ok || called != tt.ok {
			t.Fatal(tt)
		}
	}
}
