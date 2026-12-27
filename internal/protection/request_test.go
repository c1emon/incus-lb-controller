package protection

import "testing"

func TestRequest(t *testing.T) {
	a := Request{"uid", "A", 1}
	b := Request{"uid", "B", 2}
	next := Request{"uid", "A", 3}
	for _, tc := range []struct {
		name             string
		f                RequestFacts
		interrupted      bool
		want             State
		first, continued bool
	}{
		{"first timeout", RequestFacts{Observed: a, Unstarted: true}, false, State{First, NoRelease, Unestablished}, true, false},
		{"confirmed timeout", RequestFacts{Observed: a, Reserve: a, Effective: 1, History: Confirmed}, false, State{Confirmed, NoRelease, Held}, false, true},
		{"lost", RequestFacts{Observed: a, Reserve: a, Effective: 1, History: Confirmed}, true, State{Invalidated, NoRelease, Held}, false, false},
		{"invalidated", RequestFacts{Observed: a, Reserve: a, Effective: 1, History: Invalidated}, false, State{Invalidated, NoRelease, Held}, false, false},
		{"deletion", RequestFacts{Observed: Request{"uid", "A", 2}, Reserve: a, Effective: 1, History: Confirmed, Deleting: true}, false, State{Confirmed, NoRelease, Held}, false, true},
		{"renewal", RequestFacts{Observed: next, Reserve: b, Effective: 2, History: Invalidated}, false, State{First, NoRelease, Held}, true, false},
		{"pending renewal", RequestFacts{Observed: b, Reserve: b, Previous: a, History: First}, false, State{First, NoRelease, Held}, true, false},
		{"invalid previous", RequestFacts{Observed: b, Reserve: b, Previous: next, History: First}, false, State{Unknown, NoRelease, Indeterminate}, false, false},
		{"stale A", RequestFacts{Observed: next, Reserve: a, Effective: 1, History: Confirmed}, false, State{Unknown, NoRelease, Indeterminate}, false, false},
		{"missing", RequestFacts{Observed: a}, false, State{Unknown, NoRelease, Indeterminate}, false, false},
		{"resume early", RequestFacts{Observed: b, Releasing: true, ReleaseKey: b, Release: Started}, false, State{First, Started, Releasing}, false, false},
		{"early release", RequestFacts{Observed: b, Unstarted: true, Releasing: true}, false, State{First, Checking, Releasing}, false, false},
		{"ambiguous", RequestFacts{Observed: b, Releasing: true, Deleting: true}, false, State{Unknown, Unverified, Indeterminate}, false, false},
		{"done", RequestFacts{Observed: Request{"uid", "B", 3}, Reserve: a, History: Confirmed, Effective: 1, ReleaseKey: b, Release: Complete, Deleting: true, Releasing: true}, true, State{Confirmed, Complete, Released}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Observation{Reservation: Present, Rules: Present, Mark: Present, Event: Seen(tc.interrupted), Impact: Legal}
			s := tc.f.Derive().Observe(o)
			if s != tc.want || s.CanConfirm(tc.f.Deleting, Present, Observation{}) || s.CanConfirm(tc.f.Deleting, Present, o) != (tc.first || tc.continued) || s.CanConfirm(tc.f.Deleting, Unchecked, o) != tc.continued {
				t.Fatalf("%+v", s)
			}
		})
	}
}

func TestObservationIsIndependentOfWriteAuthority(t *testing.T) {
	s := State{Confirmed, NoRelease, Held}
	for _, o := range []Observation{{Reservation: Conflict}, {Reservation: Absent}, {Event: Present}, {Impact: Misdirected}} {
		if got := s.Observe(o); got.History != Invalidated || got.Duty != Held || got.CanConfirm(false, Present, o) {
			t.Fatal("lost interruption", o)
		}
		if (State{First, NoRelease, Unestablished}).Observe(o).History != First {
			t.Fatal("invalidated a new request", o)
		}
	}
	for _, o := range []Observation{{Reservation: Unreadable}, {Mark: Absent}, {Event: Unreadable}, {Impact: Uncertain}} {
		if s.Observe(o) != s || s.CanConfirm(false, Present, o) {
			t.Fatal("uncertainty changed history or confirmed success", o)
		}
	}
}

func TestSkippedRenewalReleaseBoundary(t *testing.T) {
	a := Request{"uid", "A", 1}
	f := RequestFacts{Observed: Request{"uid", "C", 3}, Reserve: a, Effective: 1, History: Invalidated, Releasing: true}
	if f.Derive().Release != Checking {
		t.Fatal("skipped renewal blocked")
	}
	adjacent := f
	adjacent.Observed = Request{"uid", "A", 2}
	if adjacent.Derive().Release != Unverified {
		t.Fatal("same adjacent ID")
	}
	for _, change := range []func(*RequestFacts){
		func(x *RequestFacts) { x.History = Confirmed },
		func(x *RequestFacts) { x.Deleting = true },
		func(x *RequestFacts) { x.Observed.Generation++ },
		func(x *RequestFacts) { x.Effective = 0 },
	} {
		bad := f
		change(&bad)
		if bad.Derive().Release != Unverified {
			t.Fatal("unverified release", bad)
		}
	}
}
