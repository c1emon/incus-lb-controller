package controller

import (
	"maps"
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Invalid VIP declarations can leave an existing listener serving traffic.
func listenerFamilies(s *corev1.Service, requested map[corev1.IPFamily]netip.Addr, b *binding) map[corev1.IPFamily]netip.Addr {
	if requested != nil && b == nil {
		return requested
	}
	if b == nil {
		records := publicationRecords(s)
		if records == nil {
			return map[corev1.IPFamily]netip.Addr{}
		}
		for f := range records {
			if removedFromSpec(s, f) {
				delete(records, f)
			}
		}
		return records
	}
	families := make(map[corev1.IPFamily]netip.Addr)
	maps.Copy(families, requested)
	for f, fb := range b.Families {
		if removedFromSpec(s, f) || families[f].IsValid() {
			continue
		}
		if fb.Current.IsValid() {
			families[f] = fb.Current
		} else if confirmedPublication(s, fb.Candidate) {
			families[f] = fb.Candidate
		}
	}
	return families
}

type listenerPort struct {
	protocol corev1.Protocol
	port     int32
}

type listenerObservation struct {
	uid     types.UID
	missing map[corev1.IPFamily][]listenerPort
}

type listenerObservations map[client.ObjectKey]listenerObservation

func (observations listenerObservations) count(family corev1.IPFamily) int {
	total := 0
	for _, service := range observations {
		total += len(service.missing[family])
	}
	return total
}

// Reconciles for a key run serially. A direct read proves the prior identity
// has exited even when reading the replacement's discovery data later fails.
func (m *controllerMetrics) listenerIdentity(key client.ObjectKey, uid types.UID) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listeners[key].uid != uid {
		delete(m.listeners, key)
	}
	if m.listenerWaiting[key] != uid {
		delete(m.listenerWaiting, key)
	}
	if m.cleanupWaiting[key] != uid {
		delete(m.cleanupWaiting, key)
	}
}

func (m *controllerMetrics) replaceListeners(s *corev1.Service, missing map[corev1.IPFamily][]listenerPort) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := client.ObjectKeyFromObject(s)
	delete(m.listenerWaiting, key)
	if len(missing) == 0 {
		delete(m.listeners, key)
		return
	}
	if m.listeners == nil {
		m.listeners = make(listenerObservations)
	}
	m.listeners[key] = listenerObservation{s.UID, missing}
}

// A nil family map means discovery failed. Only prune what the GET disproves.
func (m *controllerMetrics) pruneListeners(s *corev1.Service, families map[corev1.IPFamily]netip.Addr) {
	if m == nil {
		return
	}
	if families != nil && len(families) == 0 {
		m.replaceListeners(s, nil)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := client.ObjectKeyFromObject(s)
	observation := m.listeners[key]
	for f, missing := range observation.missing {
		if families[f].IsValid() || families == nil && !removedFromSpec(s, f) {
			missing = slices.DeleteFunc(missing, func(port listenerPort) bool {
				return !slices.ContainsFunc(s.Spec.Ports, func(sp corev1.ServicePort) bool {
					return port.protocol == sp.Protocol && port.port == sp.Port
				})
			})
		} else {
			missing = nil
		}
		if len(missing) == 0 {
			delete(observation.missing, f)
		} else {
			observation.missing[f] = missing
		}
	}
	if len(observation.missing) == 0 {
		delete(m.listeners, key)
	}
}
