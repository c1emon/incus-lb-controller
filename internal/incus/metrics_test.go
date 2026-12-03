package incus

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRequestErrorCounter(t *testing.T) {
	f, srv, cert := testAPI(t)
	f.extensions = append(f.extensions, "network_forward")
	c, err := New(t.Context(), srv.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	res := Reservation{Owner: testOwner("owner"), VIP: netip.MustParseAddr("192.0.2.17")}
	before := testutil.ToFloat64(apiErrors)
	wantDelta := func(want float64) {
		t.Helper()
		if got := testutil.ToFloat64(apiErrors) - before; got != want {
			t.Fatalf("API error counter increased by %v, want %v", got, want)
		}
	}

	// The create and its diagnostic forward lookup fail independently.
	f.createFailure, f.forwardStatus = http.StatusInternalServerError, http.StatusGatewayTimeout
	for attempt := 1; attempt <= 2; attempt++ {
		if err := c.EnsureReservation(t.Context(), res, Rules{}); err == nil {
			t.Fatal("expected create failure")
		}
		wantDelta(float64(attempt * 2))
	}
	f.forwardStatus = http.StatusNotFound
	if err := c.EnsureReservation(t.Context(), res, Rules{}); err == nil {
		t.Fatal("expected create failure with absent forward")
	}
	wantDelta(5)
	if err := c.DeleteReservation(t.Context(), res); err != nil {
		t.Fatal(err)
	}
	if err := c.DisableReservation(t.Context(), Reservation{}); err == nil {
		t.Fatal("expected local scope rejection")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Subnets(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled API request: %v", err)
	}
	wantDelta(5)

	// Background scans and cached foreground observations share the client.
	f.networkHidden = true
	if _, err := c.Reservations(t.Context(), res.Owner.DeploymentUID); err == nil {
		t.Fatal("expected inventory failure")
	}
	for range 2 {
		if _, err := c.ObservedReservations(t.Context(), res.Owner); err == nil {
			t.Fatal("expected observation failure")
		}
	}
	wantDelta(7)
}

func TestNotFoundCounterUsesOperationOutcome(t *testing.T) {
	f, server, cert := testAPI(t)
	ctx := t.Context()
	c, err := New(ctx, server.URL, "test-project", "ovn-test", cert)
	if err != nil {
		t.Fatal(err)
	}
	res := Reservation{Owner: testOwner("owner"), VIP: netip.MustParseAddr("192.0.2.17")}
	before := testutil.ToFloat64(apiErrors)
	checkDelta := func(want float64) {
		t.Helper()
		current := testutil.ToFloat64(apiErrors)
		if got := current - before; got != want {
			t.Fatalf("API error counter increased by %v, want %v", got, want)
		}
		before = current
	}

	if owned, err := c.OwnsReservation(ctx, res); owned || err != nil {
		t.Fatalf("absent reservation: owned=%v err=%v", owned, err)
	}
	if err := c.DisableReservation(ctx, res); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disable absent reservation: %v", err)
	}
	if err := c.DeleteReservation(ctx, res); err != nil {
		t.Fatal(err)
	}
	checkDelta(0)

	if err := c.UpdateReservation(ctx, res, Rules{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update absent reservation: %v", err)
	}
	checkDelta(1)

	f.readAfterCreateFailure = http.StatusNotFound
	if err := c.EnsureReservation(ctx, res, Rules{}); !errors.Is(err, ErrNotFound) || f.posts != 1 {
		t.Fatalf("post-create verification: posts=%d err=%v", f.posts, err)
	}
	checkDelta(1)

	f.readAfterCreateFailure = 0
	f.deleteFailure = http.StatusNotFound
	if err := c.DeleteReservation(ctx, res); err == nil {
		t.Fatal("expected deletion failure while the owned reservation still exists")
	}
	checkDelta(1)

	f.hideNetworkOnVIPRead = true
	if owned, err := c.OwnsReservation(ctx, res); owned || err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("inaccessible network: owned=%v err=%v", owned, err)
	}
	checkDelta(2)
}
