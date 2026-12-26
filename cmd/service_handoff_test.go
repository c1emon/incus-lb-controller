package main

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/controller"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A contender that reports a conflict acquires the VIP after its owner is deleted.
func verifyServiceHandoff(t *testing.T, api client.Client, state *sharedLB, ownerNamespace, waiterNamespace string, vip netip.Addr) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	create := func(namespace, name string) *core.Service {
		t.Helper()
		s := &core.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: map[string]string{controller.VIP4Annotation: vip.String()}},
			Spec:       core.ServiceSpec{Type: core.ServiceTypeLoadBalancer, LoadBalancerClass: new(controller.LoadBalancerClass), Ports: []core.ServicePort{{Port: 80}}},
		}
		if err := api.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	waitPublished := func(s *core.Service) {
		t.Helper()
		err := wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(ctx context.Context) (bool, error) {
			if err := api.Get(ctx, client.ObjectKeyFromObject(s), s); err != nil {
				return false, err
			}
			ingress := s.Status.LoadBalancer.Ingress
			return len(ingress) == 1 && ingress[0].IP == vip.String() &&
				meta.IsStatusConditionTrue(s.Status.Conditions, "incus-lb.clemon.icu/IPRequestSatisfied"), nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	owner := create(ownerNamespace, "handoff-owner")
	waitPublished(owner)
	waiter := create(waiterNamespace, "handoff-waiter")
	err := wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		if err := api.Get(ctx, client.ObjectKeyFromObject(waiter), waiter); err != nil {
			return false, err
		}
		c := meta.FindStatusCondition(waiter.Status.Conditions, "incus-lb.clemon.icu/Reconciled")
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == "VIPConflict", nil
	})
	if err != nil {
		t.Fatalf("waiting for contender to report VIPConflict: %v", err)
	}
	if err := api.Delete(ctx, owner); err != nil {
		t.Fatal(err)
	}
	waitPublished(waiter)
	state.Lock()
	defer state.Unlock()
	if state.objects[vip].identity.UID != string(waiter.UID) || state.creates[vip] != 2 {
		t.Fatalf("VIP %s: got owner %q and %d allocations, want owner %q and 2 allocations", vip, state.objects[vip].identity.UID, state.creates[vip], waiter.UID)
	}
}
