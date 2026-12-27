package protection

type Evidence uint8

const (
	Unchecked Evidence = iota
	Present
	Absent
	Unreadable
	Conflict
)

// Seen is used only after the corresponding observation succeeded.
func Seen(present bool) Evidence {
	if present {
		return Present
	}
	return Absent
}

type Impact uint8

const (
	Uncertain Impact = iota
	Legal
	Revoked
	Misdirected
)

// Listener is the direct observation of the original Service endpoint,
// not the completeness of the competition list.
func Endpoint(listener, backendMatch Evidence) Impact {
	switch listener {
	case Absent:
		return Revoked
	case Present:
		switch backendMatch {
		case Present:
			return Legal
		case Absent:
			return Misdirected
		}
	}
	return Uncertain
}

type Action uint8

const (
	Stop Action = iota
	AddMark
	ChangeMark
	ClearEvent
	RecordEvent
	Forward
	RemoveMark
	Detach
	Delete
	TakeOver
	Finish
)

type Facts struct {
	Owner, Rules, Subject, Inventory, Pending     Evidence
	Source, OtherDuties, Events, User, Forwarding Evidence
	TargetMark, Location, Postconditions          Evidence
	Impact                                        Impact
	Prunable                                      bool
	// Unknown risk is treated as possible forwarding impact.
	NoForwardingRisk bool
}

type Decision struct {
	Missing  string
	Observed Evidence
	WholeVIP bool
}

func (d Decision) Allowed() bool { return d.Missing == "" }

func (f Facts) Decide(a Action) Decision {
	var d Decision
	require := func(source string, got, want Evidence) {
		if d.Allowed() && got != want {
			d = Decision{Missing: source, Observed: got}
		}
	}
	if a != Finish {
		require("ownership", f.Owner, Present)
		require("rules", f.Rules, Present)
	}
	if a == Stop {
		if f.Impact != Revoked && f.Impact != Misdirected {
			require("danger", Unchecked, Present)
		}
		d.WholeVIP = d.Allowed() && (!f.Prunable || f.Pending != Absent && !f.NoForwardingRisk)
		return d
	}
	require("protected subject", f.Subject, Present)
	require("responsibility inventory", f.Inventory, Present)
	require("pending operations", f.Pending, Absent)
	switch a {
	case AddMark, ChangeMark:
		require("eligible mark", f.TargetMark, Present)
		require("position", f.Location, Present)
		require("qualification", f.Source, Present)
	case ClearEvent:
		require("acknowledged event", f.TargetMark, Present)
		require("position", f.Location, Present)
	case RecordEvent:
		require("affected mark", f.TargetMark, Present)
	case Forward:
		require("original user", f.User, Present)
		require("eligible source", f.Source, Present)
		require("pending events on forwarded endpoints", f.Events, Absent)
	case RemoveMark:
		require("eligible mark", f.TargetMark, Present)
		require("position", f.Location, Present)
	case Detach, Delete:
		require("forwarding", f.Forwarding, Absent)
		require("pending events", f.Events, Absent)
		if a == Delete {
			require("user", f.User, Absent)
			require("other duties", f.OtherDuties, Absent)
		} else {
			require("original user", f.User, Present)
		}
	case TakeOver:
		require("eligible source and compatible applicants", f.Source, Present)
		require("user", f.User, Absent)
		require("pending events", f.Events, Absent)
		require("forwarding", f.Forwarding, Absent)
	case Finish:
		require("postconditions", f.Postconditions, Present)
	default:
		return Decision{Missing: "unknown action"}
	}
	return d
}
