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
		len(server.object.Ports)+len(server.object.Backends) != 0 || reservationOwner(server.object.Config) != res.Owner {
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

func TestRecoveredReservationWritesCheckFullIdentity(t *testing.T) {
	c, server, vip, rules := activeLBForRetry(t)
	res := Reservation{Owner: testOwner("owner"), VIP: vip}
	operations := []struct {
		name string
		run  func() error
	}{
		{"ensure", func() error { return c.EnsureReservation(t.Context(), res, Rules{}) }},
		{"update", func() error { return c.UpdateReservation(t.Context(), res, Rules{}) }},
		{"disable", func() error { return c.DisableReservation(t.Context(), res) }},
		{"delete", func() error { return c.DeleteReservation(t.Context(), res) }},
	}
	for _, marker := range []string{"foreign-deployment", ""} {
		server.object.Config[deploymentKey] = marker
		before := server.puts
		for _, op := range operations {
			err := op.run()
			switch {
			case marker == "" && (err == nil || errors.Is(err, ErrConflict)):
				t.Errorf("%s treated incomplete identity as resolved: %v", op.name, err)
			case marker != "" && op.name != "delete" && !errors.Is(err, ErrConflict):
				t.Errorf("%s did not reject another deployment: %v", op.name, err)
			}
			if server.puts != before || server.deletes != 0 {
				t.Fatalf("%s modified reservation with marker %q", op.name, marker)
			}
		}
	}
	server.object = nil
	if err := c.EnsureReservation(t.Context(), res, rules); err != nil || server.object == nil || reservationOwner(server.object.Config) != res.Owner || len(server.object.Ports) == 0 {
		t.Fatalf("create strictly owned reservation: %v", err)
	}
}

func TestLegacyReservationRequiresAbsentOrMatchingScope(t *testing.T) {
	c, server, vip, rules := activeLBForRetry(t)
	res := Reservation{Owner: testOwner("owner"), VIP: vip, AllowUnmarked: true}
	for _, key := range []string{deploymentKey, namespaceKey, nameKey} {
		delete(server.object.Config, key)
	}
	if owned, err := c.OwnsReservation(t.Context(), res); err != nil || !owned {
		t.Fatalf("recorded markerless owner: owned=%v err=%v", owned, err)
	}
	if err := c.DisableReservation(t.Context(), res); err != nil || len(server.object.Ports) != 0 {
		t.Fatalf("close markerless listener: %v", err)
	}
	if err := c.UpdateReservation(t.Context(), res, rules); err != nil || len(server.object.Ports) == 0 {
		t.Fatalf("maintain markerless listener: %v", err)
	}
	for _, value := range []string{"", res.Owner.Name} {
		server.object.Config[nameKey] = value
		puts := server.puts
		if err := c.EnsureReservation(t.Context(), res, Rules{}); err == nil || errors.Is(err, ErrConflict) || server.puts != puts {
			t.Fatalf("updated partial identity: %v", err)
		}
		if err := c.DeleteReservation(t.Context(), res); err == nil || server.deletes != 0 {
			t.Fatalf("deleted partial identity: %v", err)
		}
	}
	server.object.Config[namespaceKey] = res.Owner.Namespace
	server.object.Config[deploymentKey] = "other"
	if err := c.DisableReservation(t.Context(), res); !errors.Is(err, ErrConflict) || len(server.object.Ports) == 0 {
		t.Fatalf("disabled foreign listener: %v", err)
	}
	if err := c.DeleteReservation(t.Context(), res); err != nil || server.deletes != 0 {
		t.Fatalf("deleted foreign listener: %v", err)
	}
	for _, key := range []string{deploymentKey, namespaceKey, nameKey} {
		delete(server.object.Config, key)
	}
	if err := c.DeleteReservation(t.Context(), res); err != nil || server.deletes != 1 {
		t.Fatalf("release markerless listener: %v", err)
	}
}
