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
	cleanupMu       sync.Mutex
	targets         map[client.ObjectKey]map[incus.Reservation]cleanupClaims
	initialUnknowns map[incus.Reservation]struct{} // outstanding at a Service's first completed classification
	scanned         bool
}

type bindingClaim uint8

const (
	noClaim bindingClaim = iota
	pendingUnrecorded
	candidateSlot      // checkpointed before Incus confirms the reservation
	ownedCandidateSlot // confirmed but still wanted
	unverifiedCleanup  // candidate no longer wanted, ownership still unknown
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
	candidateCleanup
	orphanCleanup
)

func reservationKey(res incus.Reservation) client.ObjectKey {
	return client.ObjectKey{Namespace: res.Owner.Namespace, Name: res.Owner.Name}
}

// save is called under cleanupMu with the normalized reservation identity.
func (m *cleanupState) save(key client.ObjectKey, res incus.Reservation, claims cleanupClaims) {
	if claims.binding != unverifiedCleanup {
		delete(m.initialUnknowns, res)
	}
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
	case candidateCleanup:
		// A candidate checkpoint alone never proves an Incus object exists.
		owned := c.pending() || c.binding == ownedCandidateSlot
		c.orphan = false
		switch {
		case pending && owned:
			c.binding = pendingSlot
		case pending && c.binding != releasedSlot:
			c.binding = unverifiedCleanup
		case !pending && owned:
			c.binding = ownedCandidateSlot
		case !pending:
			c.binding = candidateSlot
		}
		c.allowUnmarked = legacy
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
	switch c.binding {
	case pendingSlot, releasedSlot, unverifiedCleanup:
		// Sibling failures and failed metadata writes can keep a settled
		// slot in Kubernetes. Only new ownership evidence can re-open it.
		c.binding = releasedSlot
	case candidateSlot, ownedCandidateSlot:
		c.binding = candidateSlot
	default:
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
	c := m.targets[key][res]
	switch c.binding {
	case releasedSlot, unverifiedCleanup:
		c.binding = pendingSlot
	case candidateSlot:
		c.binding = ownedCandidateSlot
	default:
		return
	}
	m.save(key, res, c)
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
		if c.binding == noClaim || c.binding == pendingUnrecorded {
			continue
		}
		if b != nil && res.Owner.UID == uid {
			if fb := b.Families[addressFamily(res.VIP)]; fb != nil && slices.Contains(fb.addresses(), res.VIP) {
				continue
			}
		}
		if c.binding == pendingSlot {
			c.binding = pendingUnrecorded
		} else {
			c.binding = noClaim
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

func (m *cleanupState) cleanupEvidenceReady() bool {
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	return m.scanned && len(m.initialUnknowns) == 0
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
			// The collector can resolve an initial unknown even if the
			// foreground DELETE and its fallback disable both timed out.
			if c.pending() || c.binding == unverifiedCleanup {
				claims[res] = c
			}
		}
	}
	return claims
}

// A committed candidate supersedes Current even before the binding rotates.
// This also records work that cannot yet reach DELETE (e.g. status conflicts).
func (s serviceStore) observeBoundCleanup(svc *corev1.Service, b *binding, leaving bool, request map[corev1.IPFamily]netip.Addr) {
	if s.metrics == nil || b == nil {
		return
	}
	for f, fb := range b.Families {
		want := request[f]
		switched := confirmedPublication(svc, fb.Candidate)
		for _, addr := range fb.addresses() {
			pending := leaving || request != nil && !want.IsValid() || addr == fb.Retiring ||
				addr == fb.Current && switched || addr == fb.Candidate && !switched && want.IsValid() && want != addr
			source := slotCleanup
			if addr == fb.Candidate && !switched {
				source = candidateCleanup
			}
			s.metrics.setCleanup(s.reservation(addr), source, pending)
		}
	}
}
