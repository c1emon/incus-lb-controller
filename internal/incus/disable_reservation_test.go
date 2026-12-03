package incus

import (
	"errors"
	"testing"
)

func TestDisableReservationRechecksIdentity(t *testing.T) {
	c, server, vip, _ := activeLBForRetry(t)
	res := Reservation{Owner: testOwner("owner"), VIP: vip}
	puts := server.puts
	for _, key := range []string{deploymentKey, namespaceKey, nameKey, uidKey} {
		prev := server.object.Config[key]
		server.object.Config[key] = "other"
		if err := c.DisableReservation(t.Context(), res); !errors.Is(err, ErrConflict) || server.puts != puts {
			t.Fatalf("changed owner marker %s: %v", key, err)
		}
		server.object.Config[key] = prev
	}
	if err := c.DisableReservation(t.Context(), res); err != nil || server.puts != puts+1 ||
		len(server.object.Ports)+len(server.object.Backends) != 0 || reservationOwner(server.object) != res.Owner {
		t.Fatalf("disable current owner's reservation: %v", err)
	}
}

func TestOwnsReservationNeedsFullIdentity(t *testing.T) {
	c, server, vip, _ := activeLBForRetry(t)
	res := Reservation{Owner: testOwner("owner"), VIP: vip}
	if owned, err := c.OwnsReservation(t.Context(), res); !owned || err != nil {
		t.Fatalf("current reservation: owned=%v err=%v", owned, err)
	}
	server.object.Config[deploymentKey] = "another"
	if owned, err := c.OwnsReservation(t.Context(), res); owned || err != nil {
		t.Fatalf("foreign deployment: owned=%v err=%v", owned, err)
	}
	delete(server.object.Config, deploymentKey)
	if owned, err := c.OwnsReservation(t.Context(), res); owned || err == nil {
		t.Fatalf("incomplete identity: owned=%v err=%v", owned, err)
	}
}
