package controller

import (
	"net/netip"
	"slices"
	"sync"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Foreground work and orphan recovery can independently identify the same VIP.
// Keep the owner with each claim so a late release cannot clear its successor.
type cleanupState struct {
	cleanupMu sync.Mutex
	targets   map[client.ObjectKey]map[incus.Reservation]cleanupClaims
	scanned   bool
}

type bindingClaim uint8

const (
	noClaim bindingClaim = iota
	pendingUnrecorded
	pendingSlot
	releasedSlot // confirmed release, still referenced by a persistent binding
)

type cleanupClaims struct {
	binding       bindingClaim
	orphan        bool
	allowUnmarked bool // legacy permission from a validated binding
}

func (c cleanupClaims) pending() bool {
	return c.orphan || c.binding == pendingUnrecorded || c.binding == pendingSlot
}

type cleanupSource uint8

const (
	bindingCleanup cleanupSource = iota
	slotCleanup
	orphanCleanup
)

func reservationKey(res incus.Reservation) client.ObjectKey {
	return client.ObjectKey{Namespace: res.Owner.Namespace, Name: res.Owner.Name}
}

// save is called under cleanupMu with the normalized reservation identity.
func (m *cleanupState) save(key client.ObjectKey, res incus.Reservation, claims cleanupClaims) {
	if claims.binding == noClaim && !claims.orphan {
		delete(m.targets[key], res)
		if len(m.targets[key]) == 0 {
			delete(m.targets, key)
		}
		return
	}
	if m.targets == nil {
		m.targets = make(map[client.ObjectKey]map[incus.Reservation]cleanupClaims)
	}
	if m.targets[key] == nil {
		m.targets[key] = make(map[incus.Reservation]cleanupClaims)
	}
	m.targets[key][res] = claims
}

func (m *controllerMetrics) setCleanup(res incus.Reservation, source cleanupSource, pending bool) {
	if m == nil {
		return
	}
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	key := reservationKey(res)
	legacy := res.AllowUnmarked
	res.AllowUnmarked = false // Only owner and VIP identify the claim.
	c := m.targets[key][res]
	switch source {
	case orphanCleanup:
		c.orphan = pending
	case slotCleanup:
		c.orphan = false // The validated binding supersedes orphan classification.
		if !pending {
			c.binding = noClaim
		} else if c.binding != releasedSlot {
			c.binding = pendingSlot
		}
		c.allowUnmarked = legacy
	case bindingCleanup:
		if !pending {
			c.binding = noClaim
		} else if c.binding == noClaim {
			c.binding = pendingUnrecorded
		}
		c.allowUnmarked = legacy
	}
	m.save(key, res, c)
}

func (m *controllerMetrics) released(res incus.Reservation) {
	if m == nil {
		return
	}
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	key := reservationKey(res)
	res.AllowUnmarked = false
	c := m.targets[key][res]
	c.orphan = false
	if c.binding == pendingSlot {
		// Sibling failures and failed metadata writes can keep a settled
		// slot in Kubernetes. Only new ownership evidence can re-open it.
		c.binding = releasedSlot
	} else if c.binding != releasedSlot {
		c.binding = noClaim
	}
	m.save(key, res, c)
}

func (m *controllerMetrics) observedOwned(res incus.Reservation) {
	if m == nil {
		return
	}
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	key := reservationKey(res)
	res.AllowUnmarked = false
	if c := m.targets[key][res]; c.binding == releasedSlot {
		c.binding = pendingSlot
		m.targets[key][res] = c
	}
}

// Dropping a slot ends its release history. Unresolved pending work still
// belongs to its original owner until deletion or reassignment is confirmed.
func (m *controllerMetrics) pruneCleanupSlots(key client.ObjectKey, uid string, b *binding) {
	if m == nil {
		return
	}
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	for res, c := range m.targets[key] {
		if c.binding != pendingSlot && c.binding != releasedSlot {
			continue
		}
		if b != nil && res.Owner.UID == uid {
			if fb := b.Families[addressFamily(res.VIP)]; fb != nil && slices.Contains(fb.addresses(), res.VIP) {
				continue
			}
		}
		if c.binding == releasedSlot {
			c.binding = noClaim
		} else {
			c.binding = pendingUnrecorded
		}
		m.save(key, res, c)
	}
}

func (m *cleanupState) count() int {
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	addresses := make(map[netip.Addr]struct{})
	for _, group := range m.targets {
		for res, claims := range group {
			if claims.pending() {
				addresses[res.VIP] = struct{}{}
			}
		}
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
	claims := make(map[incus.Reservation]cleanupClaims)
	for _, group := range m.targets {
		for res, c := range group {
			if c.pending() {
				claims[res] = c
			}
		}
	}
	return claims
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
			p.metrics.setCleanup(p.store.reservation(addr), slotCleanup, pending)
		}
	}
}
