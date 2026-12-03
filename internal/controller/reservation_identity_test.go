package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/incus"
)

type incompleteInventory struct {
	*unboundReservationStore
	uncertain netip.Addr
}

func (m *incompleteInventory) OwnsReservation(ctx context.Context, res incus.Reservation) (bool, error) {
	if res.VIP == m.uncertain {
		return false, errors.New("incomplete reservation identity")
	}
	return m.unboundReservationStore.OwnsReservation(ctx, res)
}

func TestRecoveredInventoryBeforeFinalizerRelease(t *testing.T) {
	f := newReconcileFixture(t)
	owner := incus.ServiceOwner{UID: "test-uid", Name: "test", Namespace: "app", DeploymentUID: "test-deployment"}
	foreign := owner
	foreign.DeploymentUID = "another-deployment"
	store := &incompleteInventory{unboundReservationStore: &unboundReservationStore{testLBStore: f.store, listed: []incus.Reservation{
		{Owner: owner, VIP: vipA}, {Owner: foreign, VIP: vipB},
	}}, uncertain: vipC}
	for _, addr := range []netip.Addr{vipA, vipB, vipC} {
		store.lbs[addr] = storedLB{uid: owner.UID}
	}
	scoped := serviceStore{raw: store, owner: owner}
	if addresses, err := scoped.observed(t.Context()); err != nil || !slices.Equal(addresses, []netip.Addr{vipA}) {
		t.Fatalf("reconcile inventory: %v, %v", addresses, err)
	}
	if _, err := scoped.exitInventory(t.Context()); err == nil {
		t.Fatal("finalizer inventory ignored unknown identity")
	}
	delete(store.lbs, vipC)
	if addresses, err := scoped.exitInventory(t.Context()); err != nil || !slices.Equal(addresses, []netip.Addr{vipA}) {
		t.Fatalf("cleanup inventory: %v, %v", addresses, err)
	}
}
