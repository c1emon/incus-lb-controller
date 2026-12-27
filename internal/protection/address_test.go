package protection

import (
	"net/netip"
	"testing"
)

func TestLocations(t *testing.T) {
	a, b, v6 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("2001:db8::1")
	for _, explicit := range []bool{true, false} {
		for _, allocated := range []bool{true, false} {
			s := Scope{"own", a, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8::/64")}, !explicit && !allocated, 3, false}
			for _, tc := range []struct {
				loc             Location
				complete, valid bool
			}{
				{Location{"own", a, 3}, true, true},
				{Location{"own", b, 1}, true, !explicit && !allocated},
				{Location{"other", b, 1}, true, false},
				{Location{"own", v6, 1}, true, false},
				{Location{"own", a, 4}, true, false},
				{Location{"own", a, 2}, false, false},
				{Location{"own", netip.MustParseAddr("192.0.3.1"), 1}, true, false},
			} {
				m, ok := s.Collect([]netip.Addr{a}, []Location{tc.loc}, tc.complete)
				if ok != tc.valid || m[tc.loc.VIP] != tc.loc.Generation {
					t.Fatalf("%+v %+v", s, tc)
				}
			}
			s.Releasing = true
			if s.ValidMark(a, 3) || !s.ValidMark(a, 2) {
				t.Fatal("release generation")
			}
		}
	}
}
