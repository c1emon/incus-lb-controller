package main

import (
	"strings"
	"testing"

	coord "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCutoverLeaseRequiresNoGap(t *testing.T) {
	ctx := t.Context()
	k := fake.NewClientBuilder().Build()
	o := &coord.Lease{ObjectMeta: metav1.ObjectMeta{Name: "lb", Namespace: "ns", Annotations: map[string]string{gapAnnotation: "review-x"}}}
	key := client.ObjectKeyFromObject(o)
	if err := checkCutoverLease(ctx, k, key); err != nil {
		t.Fatal(err)
	}
	if err := k.Create(ctx, o); err != nil {
		t.Fatal(err)
	}
	if err := checkCutoverLease(ctx, k, key); err != errAdmissionGap {
		t.Fatalf("expected gap, got %v", err)
	}
}

func TestRepeatedAdmissionGapRequiresNewReview(t *testing.T) {
	ctx := t.Context()
	o := &coord.Lease{ObjectMeta: metav1.ObjectMeta{Name: "lb", Namespace: "ns"}}
	k := fake.NewClientBuilder().WithObjects(o).Build()
	key := client.ObjectKeyFromObject(o)
	g := policyGuard{reader: k, writer: k, lease: key}
	_ = g.checkLease(ctx, errAdmissionGap)
	_ = g.checkLease(ctx, nil)
	if e := k.Get(ctx, key, o); e != nil {
		t.Fatal(e)
	}
	if !strings.HasPrefix(o.Annotations[gapAnnotation], "review-") {
		t.Fatal("missing review phase")
	}
	old := o.DeepCopy()
	g = policyGuard{reader: k, writer: k, lease: key}
	_ = g.checkLease(ctx, errAdmissionGap)
	if e := k.Get(ctx, key, o); e != nil {
		t.Fatal(e)
	}
	if !strings.HasPrefix(o.Annotations[gapAnnotation], "open-") || strings.TrimPrefix(old.Annotations[gapAnnotation], "review-") == strings.TrimPrefix(o.Annotations[gapAnnotation], "open-") {
		t.Error("second gap reused old event")
	}
	delete(old.Annotations, gapAnnotation)
	if k.Update(ctx, old) == nil || g.checkLease(ctx, nil) == nil {
		t.Fatal("stale authorization cleared newer gap")
	}
}
