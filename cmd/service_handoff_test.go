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

// Two Services contend for a single VIP with the manager's real rate limiter.
// A successful release must wake the contender before its next backed-off retry.
func verifyServiceHandoff(t *testing.T, api client.Client, state *sharedLB, ns string, vip netip.Addr) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	conflicts := make(chan time.Time, 32)
	releases := make(chan time.Time, 1)
	state.Lock()
	state.onConflict = func(addr netip.Addr) {
		if addr == vip {
			select {
			case conflicts <- time.Now():
			default:
			}
		}
	}
	state.onRelease = func(addr netip.Addr) {
		if addr == vip {
			select {
			case releases <- time.Now():
			default:
			}
		}
	}
	state.Unlock()
	defer func() {
		state.Lock()
		state.onConflict, state.onRelease = nil, nil
		state.Unlock()
	}()

	create := func(name string) *core.Service {
		t.Helper()
		s := &core.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: map[string]string{controller.VIPsAnnotation: vip.String()}},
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
				meta.IsStatusConditionTrue(s.Status.Conditions, "incus-lb-controller.io/IPRequestSatisfied"), nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	owner := create("handoff-owner")
	waitPublished(owner)
	waiter := create("handoff-waiter")
	var lastConflict time.Time
	var retryGap time.Duration
	for retryGap < time.Second {
		select {
		case at := <-conflicts:
			if !lastConflict.IsZero() {
				retryGap = at.Sub(lastConflict)
			}
			lastConflict = at
		case <-ctx.Done():
			t.Fatal("waiter did not enter conflict backoff")
		}
	}
	if err := api.Delete(ctx, owner); err != nil {
		t.Fatal(err)
	}
	var released time.Time
	select {
	case released = <-releases:
	case <-ctx.Done():
		t.Fatal("old VIP was not released")
	}
	waitPublished(waiter)
	elapsed := time.Since(released)
	// Exponential backoff would double the observed gap on the next failure.
	if elapsed >= retryGap {
		t.Fatalf("VIP handoff took %s after release, previous retry gap %s", elapsed, retryGap)
	}
	state.Lock()
	defer state.Unlock()
	if state.objects[vip].owner != string(waiter.UID) || state.creates[vip] != 2 {
		t.Fatal("expected exactly one allocation per owner")
	}
}
