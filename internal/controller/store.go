package controller

import (
	"context"
	"net/netip"

	"github.com/c1emon/incus-lb-controller/internal/incus"
)

// LBStore uses the same conditional writes for Services, Claims and collection.
type LBStore interface {
	SnapshotStore
	Reservations(context.Context, string) ([]incus.Reservation, error)
	OwnsReservation(context.Context, incus.Reservation) (bool, error)
	OwnedVIPs(context.Context, string) ([]netip.Addr, error)
	ObservedReservations(context.Context, incus.ServiceOwner) ([]netip.Addr, error)
	Subnets(context.Context) (map[bool]netip.Prefix, error)
}

type SnapshotStore interface {
	ReadVIP(context.Context, string, netip.Addr) (incus.Snapshot, error)
	Commit(context.Context, incus.Snapshot, incus.Snapshot, string) error
	Unresolved(netip.Addr) bool
	UnresolvedOperation(netip.Addr) string
}

var _ LBStore = (*incus.Client)(nil)
