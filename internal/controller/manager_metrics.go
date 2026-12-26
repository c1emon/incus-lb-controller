package controller

import (
	"context"
	"maps"
	"slices"
	"sync"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	missingListeners = prometheus.NewDesc("incus_lb_controller_listeners_without_backends", "Configured listeners without eligible backends by IP family.", []string{"family"}, nil)
	pendingVIPs      = prometheus.NewDesc("incus_lb_controller_pending_cleanup_vips", "Distinct VIPs confirmed pending cleanup.", nil, nil)
)

type controllerMetrics struct {
	mu                              sync.Mutex
	leader                          context.Context
	listenerWaiting, cleanupWaiting map[client.ObjectKey]types.UID
	listeners                       listenerObservations
	cleanupState
}

// RegisterMetrics attaches the Service gauges to the manager process's registry.
func (r *Reconciler) RegisterMetrics(reg prometheus.Registerer) error {
	m := new(controllerMetrics)
	if err := reg.Register(m); err != nil {
		return err
	}
	r.metrics = m
	return nil
}

func (m *controllerMetrics) Describe(ch chan<- *prometheus.Desc) {
	ch <- missingListeners
	ch <- pendingVIPs
}

func (m *controllerMetrics) Collect(ch chan<- prometheus.Metric) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leader == nil || m.leader.Err() != nil {
		return
	}
	if len(m.listenerWaiting) == 0 {
		for _, family := range []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol} {
			ch <- prometheus.MustNewConstMetric(missingListeners, prometheus.GaugeValue, float64(m.listeners.count(family)), string(family))
		}
	}
	if len(m.cleanupWaiting) == 0 && m.cleanupEvidenceReady() {
		ch <- prometheus.MustNewConstMetric(pendingVIPs, prometheus.GaugeValue, float64(m.count()))
	}
}

// Called by the leader's watch source before the first worker starts. Cache
// additions can race watch registration, so explicitly enqueue every initial key.
func (r *Reconciler) startMetrics(ctx context.Context, enqueue func(client.ObjectKey)) error {
	m := r.metrics
	if m == nil {
		return nil
	}
	var services corev1.ServiceList
	if err := r.Client.List(ctx, &services); err != nil {
		return err
	}
	waiting := make(map[client.ObjectKey]types.UID)
	for i := range services.Items {
		s := &services.Items[i]
		_, bound := s.Annotations[lbapi.BindingAnnotation]
		if Managed(s, r.WatchNamespaces) || bound || slices.Contains(s.Finalizers, lbapi.ServiceFinalizer) {
			key := client.ObjectKeyFromObject(s)
			waiting[key] = s.UID
			enqueue(key)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listenerWaiting = waiting
	m.cleanupWaiting = maps.Clone(waiting)
	m.leader = ctx
	return nil
}

func (m *controllerMetrics) observedCleanup(s *corev1.Service) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := client.ObjectKeyFromObject(s)
	if _, waiting := m.cleanupWaiting[key]; !waiting {
		return
	}
	m.cleanupMu.Lock()
	defer m.cleanupMu.Unlock()
	// The collector can settle any outstanding candidate independently.
	// Only the first classification contributes to the startup gate.
	for res, claim := range m.targets[key] {
		if claim.binding == unverifiedCleanup {
			if m.initialUnknowns == nil {
				m.initialUnknowns = make(map[incus.Reservation]struct{})
			}
			m.initialUnknowns[res] = struct{}{}
		}
	}
	delete(m.cleanupWaiting, key)
}
