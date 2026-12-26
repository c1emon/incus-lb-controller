package controller

import (
	"net/netip"

	corev1 "k8s.io/api/core/v1"
)

// A status commit survives a lost ingress or a change of leader. Rotate it
// before considering a new request. The caller persists any new candidate
// before opening a listener.
func (fb familyBinding) checkpoint(s *corev1.Service, published, want netip.Addr) familyBinding {
	if published.IsValid() && published == fb.Candidate {
		fb.promoteCandidate()
	}
	if want.IsValid() && want != fb.Current && !fb.Candidate.IsValid() && !fb.Retiring.IsValid() {
		fb.reserve(s, want)
	}
	return fb
}

// At most one secondary slot exists. Decisions describe the current
// checkpoint only; a replacement after retirement needs another pass.
type slotDecision struct {
	disable netip.Addr
	retire  netip.Addr
	ensure  netip.Addr
}

func (fb familyBinding) decideSlot(want netip.Addr, blocked bool) slotDecision {
	switch {
	case fb.Retiring.IsValid():
		return slotDecision{retire: fb.Retiring}
	case !fb.Candidate.IsValid():
		return slotDecision{}
	case !want.IsValid():
		return slotDecision{disable: fb.Candidate}
	case fb.Candidate != want:
		return slotDecision{retire: fb.Candidate}
	case blocked:
		return slotDecision{}
	default:
		return slotDecision{ensure: fb.Candidate}
	}
}

func (fb *familyBinding) retired(addr, want netip.Addr, s *corev1.Service) {
	if fb.Retiring == addr {
		fb.Retiring = netip.Addr{}
		return
	}
	fb.Candidate = netip.Addr{}
	fb.CandidateSource = ""
	fb.PreexistingIngress = false
	if !fb.Current.IsValid() {
		fb.reserve(s, want)
	}
}

// A first allocation may be idle. A switch must have a usable listener.
func (fb familyBinding) canPublishCandidate(hasListeners bool) bool {
	return fb.Candidate.IsValid() && (!fb.Current.IsValid() || hasListeners)
}
