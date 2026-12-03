package controller

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/c1emon/incus-lb-controller/internal/incus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Invalid VIP declarations can leave an existing listener serving traffic.
func listenerFamilies(s *corev1.Service, requested map[corev1.IPFamily]netip.Addr, b *binding) map[corev1.IPFamily]netip.Addr {
	if requested != nil {
		return requested
	}
	if b == nil {
		return publicationRecords(s)
	}
	families := make(map[corev1.IPFamily]netip.Addr)
	for f, fb := range b.Families {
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

// DesiredRules emits exactly the listeners with an eligible backend.
func unservedPorts(configured []corev1.ServicePort, rules incus.Rules) []listenerPort {
	seen := make(map[listenerPort]bool)
	for _, rule := range rules.Ports {
		port, _ := strconv.Atoi(rule.ListenPort)
		seen[listenerPort{corev1.Protocol(strings.ToUpper(rule.Protocol)), int32(port)}] = true
	}
	var missing []listenerPort
	for _, sp := range configured {
		port := listenerPort{sp.Protocol, sp.Port}
		if !seen[port] {
			missing = append(missing, port)
			seen[port] = true
		}
	}
	return missing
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

// Removing a configured listener is conclusive even when discovery fails.
func (m *controllerMetrics) pruneListeners(s *corev1.Service, families map[corev1.IPFamily]netip.Addr) {
	if m == nil {
		return
	}
	if len(families) == 0 {
		m.replaceListeners(s, nil)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := client.ObjectKeyFromObject(s)
	observation := m.listeners[key]
	for f, missing := range observation.missing {
		if families[f].IsValid() {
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
