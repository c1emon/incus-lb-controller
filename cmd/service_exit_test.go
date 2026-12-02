package main

import (
	"context"
	"testing"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/controller"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Exercise the apiserver's Service type-change strategy and the manager's watch.
func verifyRejectedServiceExit(t *testing.T, api client.Client) {
	t.Helper()
	ctx := t.Context()
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "lb-test", Name: "rejected"},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer, LoadBalancerClass: new(controller.LoadBalancerClass),
			Ports: []corev1.ServicePort{{Port: 80}},
		},
	}
	if err := api.Create(ctx, service); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKeyFromObject(service)
	const conditionType = "incus-lb-controller.io/IPRequestSatisfied"
	waitCondition := func(present bool) {
		t.Helper()
		err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
			if err := api.Get(ctx, key, service); err != nil {
				return false, err
			}
			condition := meta.FindStatusCondition(service.Status.Conditions, conditionType)
			if present {
				return condition != nil && condition.Reason == "RequestPending" && len(service.Finalizers) == 0, nil
			}
			return condition == nil, nil
		})
		if err != nil {
			t.Fatalf("wait for rejected Service condition present=%v: %v", present, err)
		}
	}
	waitCondition(true)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := api.Get(ctx, key, service); err != nil {
			return err
		}
		service.Spec.Type = corev1.ServiceTypeClusterIP
		service.Spec.LoadBalancerClass = nil
		return api.Update(ctx, service)
	})
	if err != nil {
		t.Fatal(err)
	}
	waitCondition(false)
}
