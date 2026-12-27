package main

import (
	"context"
	"errors"
	"testing"
	"time"

	coord "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type conflictOnce struct {
	client.Client
	renewed bool
}

func (k *conflictOnce) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if !k.renewed {
		var live coord.Lease
		if err := k.Get(ctx, client.ObjectKeyFromObject(obj), &live); err != nil {
			return err
		}
		live.Spec.HolderIdentity = new("primary")
		if err := k.Client.Update(ctx, &live); err != nil {
			return err
		}
		k.renewed = true
	}
	return k.Client.Update(ctx, obj, opts...)
}

func TestStandbyPersistsGapAcrossRenewal(t *testing.T) {
	ctx := t.Context()
	lease := &coord.Lease{ObjectMeta: metav1.ObjectMeta{Name: "lb", Namespace: "ns"}}
	k := &conflictOnce{Client: fake.NewClientBuilder().WithObjects(lease).Build()}
	key := client.ObjectKeyFromObject(lease)
	standby := policyGuard{reader: k, writer: k, lease: key}
	if standby.checkLease(ctx, errAdmissionGap) == nil || !k.renewed {
		t.Fatal("missing concurrent renewal")
	}
	primary := policyGuard{reader: k, writer: k, lease: key}
	if primary.checkLease(ctx, nil) == nil {
		t.Fatal("primary missed gap")
	}
	if err := k.Get(ctx, key, lease); err != nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "primary" || lease.Annotations[gapAnnotation] == "" {
		t.Fatal("expected renewed Lease with marker", err)
	}
}

func TestStandbyPersistsGapWhenLeaseAppears(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	k := fake.NewClientBuilder().Build()
	lease := &coord.Lease{ObjectMeta: metav1.ObjectMeta{Name: "lb", Namespace: "ns"}}
	g := &policyGuard{reader: k, writer: k, lease: client.ObjectKeyFromObject(lease)}
	if g.NeedLeaderElection() || !errors.Is(g.checkLease(ctx, errAdmissionGap), errAdmissionGap) || g.pendingGap == "" {
		t.Fatal("startup cannot depend on an existing election Lease")
	}
	id := g.pendingGap
	if err := k.Create(ctx, lease); err != nil {
		t.Fatal(err)
	}
	if err := g.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(ctx, g.lease, lease); err != nil || g.pendingGap != "" || lease.Annotations[gapAnnotation] != "open-"+id {
		t.Fatal("standby failed to persist its original observation", err)
	}
}

type lostLeaseReply struct{ client.Client }

func (k lostLeaseReply) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := k.Client.Update(ctx, obj, opts...); err != nil {
		return err
	}
	return context.DeadlineExceeded
}

func TestStandbyRetryPreservesReviewAfterLostResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lease := &coord.Lease{ObjectMeta: metav1.ObjectMeta{Name: "lb", Namespace: "ns"}}
	k := fake.NewClientBuilder().WithObjects(lease).Build()
	key := client.ObjectKeyFromObject(lease)
	g := &policyGuard{reader: k, writer: lostLeaseReply{k}, lease: key}
	if !errors.Is(g.checkLease(ctx, errAdmissionGap), context.DeadlineExceeded) || g.pendingGap == "" {
		t.Fatal("expected an unacknowledged event")
	}
	id := g.pendingGap
	primary := &policyGuard{reader: k, writer: k, lease: key}
	if !errors.Is(primary.checkLease(ctx, nil), errAdmissionGap) {
		t.Fatal("restored admission cleared the gap")
	}
	g.writer = k
	if err := g.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := k.Get(ctx, key, lease); err != nil || g.pendingGap != "" || lease.Annotations[gapAnnotation] != "review-"+id {
		t.Fatal("retry must not reopen its own review", err)
	}
}
