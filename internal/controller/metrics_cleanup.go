package controller

import (
	"maps"
	"net/netip"
	"sync"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
)

// Foreground work and orphan recovery can independently identify the same VIP.
// Keep the owner with each claim so a late release cannot clear its successor.
type cleanupState struct {
	cleanupMu sync.Mutex
	targets   map[incus.Reservation]cleanupClaims
	scanned   bool
}

type cleanupClaims struct {
	binding, orphan bool
	allowUnmarked   bool // legacy permission from a validated binding
}

type cleanupSource bool

const (
	bindingCleanup cleanupSource = false
	orphanCleanup  cleanupSource = true
)

func (m *controllerMetrics) setCleanup(res incus.Reservation, source cleanupSource, pending bool) {
	if m == nil {
		return
	}
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	legacy := res.AllowUnmarked
	res.AllowUnmarked = false // Only owner and VIP identify the claim.
	claims := m.targets[res]
	if source == bindingCleanup {
		claims.binding, claims.allowUnmarked = pending, pending && legacy
	} else {
		claims.orphan = pending
	}
	if claims.binding || claims.orphan {
		if m.targets == nil {
			m.targets = make(map[incus.Reservation]cleanupClaims)
		}
		m.targets[res] = claims
	} else {
		delete(m.targets, res)
	}
}

func (m *controllerMetrics) released(res incus.Reservation) {
	if m != nil {
		m.cleanupMu.Lock()
		defer m.cleanupMu.Unlock()
		res.AllowUnmarked = false
		delete(m.targets, res)
	}
}

func (m *cleanupState) count() int {
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	addresses := make(map[netip.Addr]struct{})
	for res := range m.targets {
		addresses[res.VIP] = struct{}{}
	}
	return len(addresses)
}

func (m *cleanupState) scanObserved() bool {
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	return m.scanned
}

func (m *controllerMetrics) completeScan() {
	if m != nil {
		m.cleanupMu.Lock()
		m.scanned = true
		m.cleanupMu.Unlock()
	}
}

func (m *controllerMetrics) pendingClaims() map[incus.Reservation]cleanupClaims {
	if m == nil {
		return nil
	}
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	return maps.Clone(m.targets)
}

// A committed candidate supersedes Current even before the binding rotates.
// This also records work that cannot yet reach DELETE (e.g. status conflicts).
func (p *reconcilePass) observeBoundCleanup(leaving bool, request map[corev1.IPFamily]netip.Addr) {
	if p.metrics == nil || p.b == nil {
		return
	}
	for f, fb := range p.b.Families {
		want := request[f]
		switched := confirmedPublication(p.s, fb.Candidate)
		for _, addr := range fb.addresses() {
			pending := leaving || request != nil && !want.IsValid() || addr == fb.Retiring ||
				addr == fb.Current && switched || addr == fb.Candidate && !switched && want.IsValid() && want != addr
			p.metrics.setCleanup(p.store.reservation(addr), bindingCleanup, pending)
		}
	}
}
