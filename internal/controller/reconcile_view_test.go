package controller

import (
	"net/netip"
	"testing"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
)

func TestReconcileViewLifetime(t *testing.T) {
	f, _ := claimFixture(t)
	a := f.view()
	a.incompleteView = true
	a.stopHints = func(netip.Addr) claimSet { return nil }
	a.claims["local"] = proposal("local", nil)
	a.disputed[vipA] = true
	a.pendingStops = map[incus.Reservation]lbapi.EmergencyStop{{VIP: vipB}: {}, {VIP: vipC}: {}}
	b := f.view()
	if b.incompleteView || b.stopHints != nil || len(b.claims) != 0 || b.unresolved(vipA) {
		t.Fatal("new item inherited previous view")
	}
	if !b.unresolved(vipB) || !b.unresolved(vipC) {
		t.Fatal("pending writes lost between queue items")
	}
	f.restart()
	c := f.view()
	if c.unresolved(vipB) || c.unresolved(vipC) {
		t.Fatal("new leader inherited volatile pending writes")
	}
}
