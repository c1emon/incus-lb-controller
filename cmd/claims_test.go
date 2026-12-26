package main

import (
	"context"
	"net/netip"
	"os"
	"reflect"
	"testing"
	"time"

	v "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/config/examples"
	"github.com/c1emon/incus-lb-controller/internal/controller"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	admission "k8s.io/api/admissionregistration/v1"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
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
	grantClaimReads(t, admin, "git", "incus-lb-system")
	t.Run("interrupted consumer deletion", func(t *testing.T) {
		verifyConsumerDeletion(t, lb, other, second)
	})
	t.Run("shared admission after uninstall", func(t *testing.T) {
		verifySharedClaimPolicy(t, admin, lb, external("system:serviceaccount:incus-lb-b:incus-lb-controller"), nat, other)
	})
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

// The access tests run reconciles synchronously against an isolated API.
// Persist only the snapshots needed by these Claim-only scenarios.
type admissionLB struct {
	replicaLB
	objects map[netip.Addr]incus.Snapshot
}

func (m admissionLB) ReadVIP(_ context.Context, dep string, ip netip.Addr) (incus.Snapshot, error) {
	s, ok := m.objects[ip]
	if !ok {
		return incus.Snapshot{Reservation: incus.Reservation{VIP: ip, Owner: incus.ServiceOwner{DeploymentUID: dep}}}, nil
	}
	if s.Owner.DeploymentUID != dep {
		return incus.Snapshot{}, incus.ErrConflict
	}
	return s.Clone(), nil
}
func (m admissionLB) Commit(_ context.Context, old, next incus.Snapshot, _ string) error {
	if next.Exists {
		next.RulesKnown = true
		m.objects[next.VIP] = next.Clone()
	} else {
		delete(m.objects, old.VIP)
	}
	return nil
}
func (m admissionLB) Reservations(_ context.Context, dep string) ([]incus.Reservation, error) {
	var out []incus.Reservation
	for _, s := range m.objects {
		if s.Owner.DeploymentUID == dep {
			out = append(out, s.Reservation)
		}
	}
	return out, nil
}

var _ controller.SnapshotStore = admissionLB{}

func (m admissionLB) Unresolved(netip.Addr) bool            { return false }
func (m admissionLB) UnresolvedOperation(netip.Addr) string { return "" }
func (m admissionLB) reconcile(t *testing.T, api client.Client, dep, cidr, name string) {
	t.Helper()
	r := controller.Reconciler{Client: api, Reader: api, DeploymentUID: dep, WatchNamespaces: []string{"git"}, Allowed: []netip.Prefix{netip.MustParsePrefix(cidr)}, Store: m}
	_, e := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	if e != nil {
		t.Fatal(e)
	}
}
func verifyConsumerDeletion(t *testing.T, lb, consumer client.Client, c *v.VIPReservationClaim) {
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	store := admissionLB{objects: map[netip.Addr]incus.Snapshot{}}
	c = &v.VIPReservationClaim{ObjectMeta: metav1.ObjectMeta{Name: "ext-example-normal", Finalizers: c.Finalizers}, Spec: c.Spec}
	c.Spec.VIP = "192.0.2.50"
	c.Spec.Intent = "Reserve"
	c.Spec.RequestID = "normal"
	must(consumer.Create(ctx, c))
	key := client.ObjectKeyFromObject(c)
	store.reconcile(t, lb, "first", "192.0.2.0/24", c.Name)
	store.reconcile(t, lb, "first", "192.0.2.0/24", c.Name)
	must(consumer.Get(ctx, key, c))
	if c.Status.Result != "Reserved" || c.Status.ObservedGeneration != c.Generation || c.Status.RequestID != c.Spec.RequestID {
		t.Fatalf("missing current Reserve receipt: %+v", c.Status)
	}
	c.Spec.RequestID = "release-normal"
	c.Spec.Intent = "Release"
	must(consumer.Update(ctx, c))
	uid, id := c.UID, c.Spec.RequestID
	// Recreate the reconciler after the durable Release checkpoint.
	for _, result := range []string{"Pending", "Released"} {
		store.reconcile(t, lb, "first", "192.0.2.0/24", c.Name)
		must(consumer.Get(ctx, key, c))
		if c.UID != uid || c.Spec.Intent != "Release" || c.Status.RequestID != id || c.Status.ObservedGeneration != c.Generation || c.Status.Result != result {
			t.Fatalf("unexpected %s receipt: %+v", result, c.Status)
		}
	}
	if len(store.objects) != 0 {
		t.Fatal("release left a protection")
	}
	before := c.ResourceVersion
	original := c.DeepCopy()
	c.Finalizers = nil
	must(consumer.Update(ctx, c))
	// Simulate crashing before DELETE. The fresh reader must not filter
	// released objects by Finalizer presence.
	var list v.VIPReservationClaimList
	must(consumer.List(ctx, &list))
	var pending *v.VIPReservationClaim
	for i := range list.Items {
		if list.Items[i].UID == uid {
			pending = &list.Items[i]
		}
	}
	if pending == nil || len(pending.Finalizers) != 0 || !reflect.DeepEqual(pending.Spec, original.Spec) || pending.Status.Result != "Released" || pending.Status.ObservedGeneration != pending.Generation || pending.Status.RequestID != id {
		t.Fatal("could not recover original completed release")
	}
	if e := consumer.Delete(ctx, pending, client.Preconditions{UID: &uid, ResourceVersion: &before}); !apierrors.IsConflict(e) {
		t.Fatalf("stale resourceVersion accepted: %v", e)
	}
	must(consumer.Delete(ctx, pending, client.Preconditions{UID: &uid, ResourceVersion: &pending.ResourceVersion}))
	replacement := &v.VIPReservationClaim{ObjectMeta: metav1.ObjectMeta{Name: c.Name, Finalizers: original.Finalizers}, Spec: original.Spec}
	replacement.Spec.Intent = "Reserve"
	replacement.Spec.RequestID = "next"
	must(consumer.Create(ctx, replacement))
	if e := consumer.Delete(ctx, pending, client.Preconditions{UID: &uid}); !apierrors.IsConflict(e) {
		t.Fatalf("stale UID accepted: %v", e)
	}
	var got v.VIPReservationClaim
	must(consumer.Get(ctx, key, &got))
	if got.UID == uid || got.UID != replacement.UID || got.DeletionTimestamp != nil || got.Status.Result != "" || got.Spec.RequestID != "next" || len(got.Finalizers) != 1 {
		t.Fatal("successor affected by delayed delete")
	}
	// Unlike the fake client, the API server advances generation on delete.
	store.reconcile(t, lb, "first", "192.0.2.0/24", got.Name)
	store.reconcile(t, lb, "first", "192.0.2.0/24", got.Name)
	must(consumer.Get(ctx, key, &got))
	ip := netip.MustParseAddr(got.Spec.VIP)
	if got.Status.Result != "Reserved" || len(store.objects[ip].Claims) != 1 {
		t.Fatal("replacement was not protected")
	}
	originalMark := store.objects[ip].Claims[0]
	must(consumer.Delete(ctx, &got))
	store.reconcile(t, lb, "first", "192.0.2.0/24", got.Name)
	must(consumer.Get(ctx, key, &got))
	if got.DeletionTimestamp == nil || got.Generation != originalMark.Generation+1 || got.Status.ObservedGeneration != got.Generation {
		t.Fatal("missing deletion checkpoint", got.Generation, got.Status)
	}
	delete(store.objects, ip)
	for range 3 {
		store.reconcile(t, lb, "first", "192.0.2.0/24", got.Name)
	}
	must(consumer.Get(ctx, key, &got))
	if got.Status.Result != "Invalidated" || len(store.objects[ip].Claims) != 1 || store.objects[ip].Claims[0] != originalMark {
		t.Fatal("failed to restore protection after deletion", got.Status)
	}
}
func verifySharedClaimPolicy(t *testing.T, admin, first, second, nat, other client.Client) {
	ctx := t.Context()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	const nsA, nsB = "incus-lb-system", "incus-lb-b"
	createNS := func(name string) *core.Namespace {
		ns := &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		must(admin.Create(ctx, ns))
		return ns
	}
	a, b := createNS(nsA), createNS(nsB)
	var binding rbac.ClusterRoleBinding
	must(admin.Get(ctx, client.ObjectKey{Name: "incus-lb-claims"}, &binding))
	extra := binding.Subjects[0]
	extra.Namespace = nsB
	binding.Subjects = append(binding.Subjects, extra)
	must(admin.Update(ctx, &binding))
	var policy admission.ValidatingAdmissionPolicy
	must(admin.Get(ctx, client.ObjectKey{Name: "claims.incus-lb.clemon.icu"}, &policy))
	policy.Spec.Variables[1].Expression = "variables.user in ['system:serviceaccount:incus-lb-system:incus-lb-controller','system:serviceaccount:incus-lb-b:incus-lb-controller']"
	must(admin.Update(ctx, &policy))
	// The second controller can list Services only in its business Namespace.
	grantClaimReads(t, admin, "app-b", nsB)
	store := admissionLB{objects: map[netip.Addr]incus.Snapshot{}}
	c := &v.VIPReservationClaim{ObjectMeta: metav1.ObjectMeta{Name: "owner-a"}, Spec: v.VIPReservationClaimSpec{VIP: "192.0.2.10"}}
	must(admin.Create(ctx, c))
	store.reconcile(t, first, string(a.UID), "192.0.2.0/24", c.Name)
	must(admin.Get(ctx, client.ObjectKeyFromObject(c), c))
	if len(c.Finalizers) != 1 || c.Finalizers[0] != controller.Finalizer+"-"+string(a.UID) {
		t.Fatal("missing original deployment marker")
	}
	// An empty test namespace has no namespace controller in envtest.
	// Simulate an accidental rebuild before cleanup and verify fail-closed.
	must(admin.Delete(ctx, a))
	must(admin.Get(ctx, client.ObjectKey{Name: nsA}, a))
	a.Spec.Finalizers = nil
	must(admin.SubResource("finalize").Update(ctx, a))
	replacement := createNS(nsA)
	if replacement.UID == a.UID {
		t.Fatal("namespace UID did not change")
	}
	prior := c.ResourceVersion
	store.reconcile(t, first, string(replacement.UID), "192.0.2.0/24", c.Name)
	must(admin.Get(ctx, client.ObjectKeyFromObject(c), c))
	if c.ResourceVersion != prior || len(store.objects) != 0 {
		t.Fatal("rebuilt namespace inherited responsibility")
	}
	// Recover the original identity in the harness before uninstalling it.
	must(admin.Delete(ctx, c))
	store.reconcile(t, first, string(a.UID), "192.0.2.0/24", c.Name)
	if e := admin.Get(ctx, client.ObjectKeyFromObject(c), c); !apierrors.IsNotFound(e) {
		t.Fatalf("original cleanup failed: %v", e)
	}
	binding.Subjects = []rbac.Subject{extra}
	must(admin.Update(ctx, &binding))
	policy.Spec.Variables[1].Expression = "variables.user in ['system:serviceaccount:incus-lb-b:incus-lb-controller']"
	must(admin.Update(ctx, &policy))
	deadline := time.Now().Add(10 * time.Second)
	for !apierrors.IsForbidden(first.List(ctx, &v.VIPReservationClaimList{})) {
		if time.Now().After(deadline) {
			t.Fatal("retired role binding still active")
		}
		time.Sleep(50 * time.Millisecond)
	}
	next := &v.VIPReservationClaim{ObjectMeta: metav1.ObjectMeta{Name: "owner-b"}, Spec: v.VIPReservationClaimSpec{VIP: "192.0.3.10"}}
	must(admin.Create(ctx, next))
	r := controller.Reconciler{Client: second, Reader: second, DeploymentUID: string(b.UID), Allowed: []netip.Prefix{netip.MustParsePrefix("192.0.3.0/24")}, WatchNamespaces: []string{"app-b"}, Store: store}
	// Wait for the updated policy and role binding to reach admission.
	for {
		probe := next.DeepCopy()
		probe.Finalizers = []string{controller.Finalizer + "-" + string(b.UID)}
		e := second.Patch(ctx, probe, client.MergeFrom(next), client.DryRunAll)
		if e == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(e)
		}
		time.Sleep(50 * time.Millisecond)
	}
	for range 2 {
		_, e := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(next)})
		must(e)
	}
	must(admin.Get(ctx, client.ObjectKeyFromObject(next), next))
	if next.Status.Result != "Reserved" || next.Status.ObservedGeneration != next.Generation || len(next.Finalizers) != 1 || next.Finalizers[0] != controller.Finalizer+"-"+string(b.UID) {
		t.Fatalf("remaining controller unavailable: %+v", next.Status)
	}
	var external v.VIPReservationClaim
	must(other.Get(ctx, client.ObjectKey{Name: "ext-example-test"}, &external))
	if e := nat.Delete(ctx, &external); !apierrors.IsForbidden(e) && !apierrors.IsInvalid(e) {
		t.Fatalf("shared consumer isolation removed: %v", e)
	}
}

func grantClaimReads(t *testing.T, admin client.Client, app, system string) {
	t.Helper()
	ctx := t.Context()
	ns := &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: app}}
	role := &rbac.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: app, Name: "reader"},
		Rules:      []rbac.PolicyRule{{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"list", "get"}}},
	}
	binding := &rbac.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: app, Name: "reader"},
		Subjects:   []rbac.Subject{{Kind: "ServiceAccount", Name: "incus-lb-controller", Namespace: system}},
		RoleRef:    rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: "reader"},
	}
	for _, resource := range []client.Object{ns, role, binding} {
		if e := admin.Create(ctx, resource); e != nil {
			t.Fatal(e)
		}
	}
}
