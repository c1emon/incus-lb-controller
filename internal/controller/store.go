package controller

import (
	"context"
	"net/netip"

	"github.com/c1emon/incus-lb-controller/internal/incus"
)

type LBStore interface {
	Reservations(context.Context, string) ([]incus.Reservation, error)
	OwnsReservation(context.Context, incus.Reservation) (bool, error)
	EnsureReservation(context.Context, incus.Reservation, incus.Rules) error
	UpdateReservation(context.Context, incus.Reservation, incus.Rules) error
	DisableReservation(context.Context, incus.Reservation) error
	DeleteReservation(context.Context, incus.Reservation) error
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

var _ SnapshotStore = (*incus.Client)(nil)
