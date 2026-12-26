package controller

import (
	"errors"
	"net/netip"
	"reflect"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Establish a holder before introducing a same-name Service in another namespace.
func sharedNetworkServices(t *testing.T, secondVIP netip.Addr) (*reconcileFixture, *reconcileFixture) {
	t.Helper()
	first := newReconcileFixture(t)
	first.r.WatchNamespaces = []string{"apps", "team-b"}
	first.steps(4)
	first.status(true, vipA)
	return first, secondNamespace(t, first, secondVIP)
}

func secondNamespace(t *testing.T, first *reconcileFixture, secondVIP netip.Addr) *reconcileFixture {
	t.Helper()
	s := first.get()
	s.Status = corev1.ServiceStatus{}
	s.DeletionTimestamp = nil
	s.DeletionGracePeriodSeconds = nil
	s.Finalizers = nil
	delete(s.Annotations, lbapi.BindingAnnotation)
	s.Namespace, s.UID, s.ResourceVersion = "team-b", "second-uid", ""
	s.Annotations[lbapi.VIP4Annotation] = secondVIP.String()
	s.Spec.Ports[0].NodePort = 32080
	if err := first.k.Create(first.ctx, s); err != nil {
		t.Fatal(err)
	}
	second := *first
	second.req.NamespacedName = client.ObjectKeyFromObject(s)
	return &second
}

func deleteSharedService(t *testing.T, f *reconcileFixture) {
	t.Helper()
	if err := f.k.Delete(f.ctx, f.get()); err != nil {
		t.Fatal(err)
	}
	f.steps(1)
	if err := f.k.Get(f.ctx, f.req.NamespacedName, new(corev1.Service)); !apierrors.IsNotFound(err) {
		t.Fatalf("deleting %s: %v", f.req, err)
	}
}

func TestSameNameServicesKeepIndependentListeners(t *testing.T) {
	first, second := sharedNetworkServices(t, vipB)
	second.steps(4)
	second.status(true, vipB)
	before := second.store.lbs[vipB]
	if before.owner() != second.r.serviceOwner(second.get()) || len(before.rules.Backends) != 1 || before.rules.Backends[0].TargetPort != "32080" {
		t.Fatalf("unexpected second listener: %+v", before)
	}
	deleteSharedService(t, first)
	second.status(true, vipB)
	if len(first.store.lbs) != 1 || !reflect.DeepEqual(second.store.lbs[vipB], before) {
		t.Fatal("deletion changed the other namespace's listener")
	}
}

func TestCrossNamespaceSimultaneousRequestsWait(t *testing.T) {
	first := newReconcileFixture(t)
	first.r.WatchNamespaces = []string{"apps", "team-b"}
	second := secondNamespace(t, first, vipA)
	first.steps(1)
	second.steps(1)
	for _, f := range []*reconcileFixture{second, first, first, second} {
		if err := f.step(); !errors.Is(err, incus.ErrConflict) {
			t.Fatalf("expected symmetric conflict for %s: %v", f.req, err)
		}
		f.status(false)
		if len(f.store.lbs) != 0 || f.store.created[vipA] != 0 {
			t.Fatal("new request won by queue order")
		}
	}
	deleteSharedService(t, second)
	first.steps(4)
	first.status(true, vipA)
}

func TestCrossNamespaceVIPConflictDeletion(t *testing.T) {
	for _, deleted := range []string{"waiter", "holder"} {
		t.Run(deleted, func(t *testing.T) {
			holder, waiter := sharedNetworkServices(t, vipA)
			waiter.steps(1)
			if err := waiter.step(); !errors.Is(err, incus.ErrConflict) {
				t.Fatalf("waiting for VIP: %v", err)
			}
			waiter.status(false)
			waiter.assertEvent("VIPConflict")
			holder.status(true, vipA)
			if deleted == "waiter" {
				before := holder.store.lbs[vipA]
				deleteSharedService(t, waiter)
				holder.status(true, vipA)
				if !reflect.DeepEqual(holder.store.lbs[vipA], before) {
					t.Fatal("deleting the waiter changed the holder's listener")
				}
				return
			}
			deleteSharedService(t, holder)
			waiter.steps(3)
			waiter.status(true, vipA)
			if waiter.store.lbs[vipA].owner() != waiter.r.serviceOwner(waiter.get()) || waiter.store.created[vipA] != 2 {
				t.Fatal("waiter did not acquire the released listener")
			}
		})
	}
}

func TestRestartCollectsAcrossWatchedNamespacesWithoutServices(t *testing.T) {
	for _, tc := range []struct {
		name        string
		scope       []string
		wantOutside bool
	}{
		{"selected", []string{"apps", "team-b"}, true},
		{"all", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReconcileFixture(t)
			f.r.WatchNamespaces = tc.scope
			if err := f.k.Delete(f.ctx, f.get()); err != nil {
				t.Fatal(err)
			}
			orphan := storedLB{uid: "gone", deploymentUID: f.r.DeploymentUID, namespace: "apps", name: "web"}
			f.store.lbs[vipA] = orphan
			orphan.namespace = "team-b"
			f.store.lbs[vipB] = orphan
			orphan.namespace = "outside"
			f.store.lbs[vipC] = orphan
			f.restart()
			result, err := f.r.Reconcile(f.ctx, ctrl.Request{})
			if err != nil || result.RequeueAfter <= 0 {
				t.Fatalf("expected periodic collection, got %+v, %v", result, err)
			}
			_, first := f.store.lbs[vipA]
			_, second := f.store.lbs[vipB]
			_, outside := f.store.lbs[vipC]
			if first || second || outside != tc.wantOutside {
				t.Fatalf("unexpected surviving reservations: %+v", f.store.lbs)
			}
		})
	}
}
