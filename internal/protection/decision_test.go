package protection

import "testing"

func TestMarkDecisionRequiresEvidence(t *testing.T) {
	f := Facts{Owner: Present, Rules: Present, Subject: Present, Inventory: Present, Pending: Absent, TargetMark: Present}
	for _, action := range []Action{AddMark, ChangeMark, ClearEvent, RemoveMark} {
		for _, location := range []Evidence{Unchecked, Absent, Unreadable, Conflict} {
			f.Location = location
			if f.Decide(action).Allowed() {
				t.Fatal("unverified location", action, location)
			}
		}
		f.Location = Present
		if f.Decide(action).Allowed() != (action == ClearEvent || action == RemoveMark) {
			t.Fatal("wrong qualification", action)
		}
	}
	f.Source = Present
	if !f.Decide(AddMark).Allowed() || !f.Decide(ChangeMark).Allowed() {
		t.Fatal("qualified writes blocked")
	}
	f.User = Present
	if f.Decide(Forward).Allowed() {
		t.Fatal("unchecked pending events")
	}
	f.Events = Absent
	if !f.Decide(Forward).Allowed() {
		t.Fatal("verified forwarding blocked")
	}
}

func TestDecision(t *testing.T) {
	f := Facts{Owner: Present, Rules: Present, Subject: Present, Inventory: Unreadable, Pending: Absent, Events: Present, Forwarding: Absent, User: Present, TargetMark: Present, Prunable: true}
	for _, tc := range []struct {
		listener, backend Evidence
		want              Impact
	}{
		{Unchecked, Present, Uncertain}, {Unreadable, Present, Uncertain}, {Conflict, Absent, Uncertain}, {Absent, Unchecked, Revoked}, {Present, Absent, Misdirected}, {Present, Present, Legal}, {Present, Unreadable, Uncertain},
	} {
		f.Impact = Endpoint(tc.listener, tc.backend)
		d := f.Decide(Stop)
		if f.Impact != tc.want || d.Allowed() != (tc.want == Revoked || tc.want == Misdirected) || d.WholeVIP {
			t.Fatal(tc, d)
		}
	}
	for _, e := range []Evidence{Unchecked, Unreadable, Absent, Conflict} {
		f.Inventory = e
		for _, a := range []Action{TakeOver, Finish, RemoveMark, Detach, Delete} {
			if d := f.Decide(a); d.Missing != "responsibility inventory" || d.Observed != e {
				t.Fatal(a, d)
			}
		}
	}
	f.Inventory = Present
	f.Location = Present
	if !f.Decide(RemoveMark).Allowed() || f.Decide(Detach).Allowed() || f.Decide(Delete).Allowed() {
		t.Fatal("sibling event")
	}
	f.Pending = Present
	if f.Decide(Stop).Allowed() || f.Decide(RemoveMark).Allowed() {
		t.Fatal("pending alone")
	}
	f.Impact = Misdirected
	if !f.Decide(Stop).WholeVIP {
		t.Fatal("forwarding risk")
	}
	f.Rules = Unreadable
	if f.Decide(Stop).Allowed() {
		t.Fatal("blind stop")
	}
}
