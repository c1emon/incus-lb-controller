package controller

import (
	"net/netip"
	"slices"

	"github.com/c1emon/incus-lb-controller/internal/config"
	corev1 "k8s.io/api/core/v1"
)

// The collector and Service worker must apply identical precedence to the
// same authoritative Service snapshot. A bad declaration never implies exit.
type serviceInput struct {
	leaving     bool
	families    []corev1.IPFamily
	restriction string
	portErr     error
	request     map[corev1.IPFamily]netip.Addr
	requestErr  error
}

func classifyService(s *corev1.Service, scope config.NamespaceScope, allowed []netip.Prefix) serviceInput {
	requested, err := RequestedVIPs(s, allowed)
	return serviceInput{
		leaving:     !s.DeletionTimestamp.IsZero() || !Managed(s, scope),
		families:    s.Spec.IPFamilies,
		restriction: sourceRestriction(s),
		portErr:     ValidatePorts(s),
		request:     requested,
		requestErr:  err,
	}
}

func (in serviceInput) shutdown() bool { return in.restriction != "" || in.portErr != nil }

func (in serviceInput) hasParkedFamily() bool {
	return in.action(corev1.IPv4Protocol) == parkFamily || in.action(corev1.IPv6Protocol) == parkFamily
}

type familyAction uint8

const (
	reconcileFamily familyAction = iota
	maintainCurrent
	parkFamily
	closeFamily
	releaseFamily
	exitService
)

func (in serviceInput) action(f corev1.IPFamily) familyAction {
	switch {
	case in.leaving:
		return exitService
	case !slices.Contains(in.families, f):
		if in.requestErr != nil || in.request == nil {
			return parkFamily
		}
		return releaseFamily
	case in.shutdown():
		return closeFamily
	case !in.request[f].IsValid():
		return maintainCurrent
	default:
		return reconcileFamily
	}
}
