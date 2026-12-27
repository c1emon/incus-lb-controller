// Package protection derives decisions from snapshots. Callers must recheck
// versions and identity before executing a decision.
package protection

type Request struct {
	UID, ID    string
	Generation int64
}

func (k Request) valid() bool { return k.UID != "" && k.ID != "" && k.Generation > 0 }

// Matches requires a persisted original generation. Deletion can advance
// observation once, but cannot supply a missing original generation.
func (k Request) Matches(observed Request, deleting bool) bool {
	return k.valid() && k.UID == observed.UID && k.ID == observed.ID &&
		(observed.Generation == k.Generation || deleting && observed.Generation-k.Generation == 1)
}

type History string

const (
	Unknown     History = "Unknown"
	First       History = "Unconfirmed"
	Confirmed   History = "Confirmed"
	Invalidated History = "Invalidated"
)

type Release string

const (
	NoRelease  Release = ""
	Checking   Release = "Checking"
	Started    Release = "Started"
	Complete   Release = "Complete"
	Unverified Release = "Unknown"
)

type Responsibility uint8

const (
	Indeterminate Responsibility = iota
	Unestablished
	Held
	Releasing
	Released
)

type RequestFacts struct {
	Observed, Reserve, ReleaseKey, Previous Request
	Deleting, Releasing, Unstarted          bool
	History                                 History
	Effective                               int64
	Release                                 Release
}

type State struct {
	History History
	Release Release
	Duty    Responsibility
}

func (f RequestFacts) Derive() State {
	bad := State{History: Unknown, Duty: Indeterminate}
	if f.Releasing {
		bad.Release = Unverified
	}
	if !f.Observed.valid() {
		return bad
	}
	h := f.History
	if old := f.Previous; old != (Request{}) {
		if !old.valid() || old.UID != f.Reserve.UID || old.ID == f.Reserve.ID || old.Generation+1 != f.Reserve.Generation ||
			h != First || f.Effective != 0 || f.Unstarted {
			return bad
		}
	}
	if f.Reserve == (Request{}) {
		initial := f.Unstarted && !f.Deleting && ((!f.Releasing && f.Observed.Generation == 1) || (f.Releasing && f.Observed.Generation == 2))
		early := f.Releasing && f.ReleaseKey.Generation == 2 && f.ReleaseKey.Matches(f.Observed, f.Deleting) && (f.Release == Started || f.Release == Complete)
		if f.Effective != 0 || h != "" || (!initial && !early) {
			return bad
		}
		h = First
	} else {
		if !f.Reserve.valid() || f.Reserve.UID != f.Observed.UID || f.Effective < 0 || f.Effective > f.Reserve.Generation {
			return bad
		}
		switch h {
		case First:
		case Confirmed, Invalidated:
			if f.Effective != f.Reserve.Generation {
				return bad
			}
		default:
			return bad
		}
		if f.Unstarted && (h != First || f.Effective != 0 || f.Reserve.Generation != 1) {
			return bad
		}
	}
	if f.Releasing {
		g := f.Observed.Generation
		if f.ReleaseKey != (Request{}) {
			g = f.ReleaseKey.Generation
		}
		// A second renewal requires a matching durable invalidation. Only one
		// unobserved renewal can precede Release of an invalidated hold.
		gap := g - f.Reserve.Generation
		adjacent := gap == 1 && f.Reserve.ID != f.Observed.ID
		skipped := gap == 2 && h == Invalidated
		if f.Reserve.valid() && !adjacent && !skipped {
			return bad
		}
		if f.ReleaseKey == (Request{}) && f.Release == NoRelease && !f.Deleting {
			return State{h, Checking, Releasing}
		}
		if !f.ReleaseKey.Matches(f.Observed, f.Deleting) {
			return bad
		}
		switch f.Release {
		case Started, Checking:
			return State{h, f.Release, Releasing}
		case Complete:
			if !f.Unstarted {
				return State{h, Complete, Released}
			}
		}
		return bad
	}
	if f.Release != NoRelease || f.ReleaseKey != (Request{}) {
		return bad
	}
	if f.Reserve.valid() && !f.Reserve.Matches(f.Observed, f.Deleting) {
		if f.Deleting || h != Invalidated || f.Reserve.ID == f.Observed.ID || f.Observed.Generation-f.Reserve.Generation != 1 {
			return bad
		}
		// Finish the old event before evaluating the new request.
		return State{First, NoRelease, Held}
	}
	duty := Held
	if h == First && f.Effective == 0 && f.Previous == (Request{}) {
		duty = Unestablished
	}
	return State{h, NoRelease, duty}
}

// Observation concerns a single reserve instance. Absence of a listener
// (e.g. no ready backends) is independent of absence of the reservation.
type Observation struct {
	Reservation, Rules, Mark, Event Evidence
	Impact                          Impact
}

func (s State) Observe(o Observation) State {
	if s.Release == NoRelease && s.History == Confirmed &&
		(o.Reservation == Absent || o.Reservation == Conflict || o.Event == Present || o.Impact == Misdirected) {
		s.History = Invalidated
	}
	return s
}

func (s State) CanConfirm(deleting bool, firstEligible Evidence, o Observation) bool {
	if s.Release != NoRelease || o.Reservation != Present || o.Rules != Present || o.Mark != Present || o.Event != Absent || o.Impact != Legal {
		return false
	}
	return s.History == First && !deleting && firstEligible == Present || s.History == Confirmed && s.Duty == Held
}
