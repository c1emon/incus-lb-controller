package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/c1emon/incus-lb-controller/internal/controller"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Real Pods have separate process registries. The envtest managers share a
// process, so give each replica its own registry and scrape it over HTTP.
func replicaMetrics(t *testing.T, r *controller.Reconciler) func() string {
	t.Helper()
	reg := prometheus.NewRegistry()
	if err := r.RegisterMetrics(reg); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return func() string {
		t.Helper()
		resp, err := server.Client().Get(server.URL + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("scrape failed: %s, %v", resp.Status, err)
		}
		return string(body)
	}
}

func hasGauges(body, ipv4, pending string) bool {
	return strings.Contains(body, "incus_lb_controller_listeners_without_backends{family=\"IPv4\"} "+ipv4+"\n") &&
		strings.Contains(body, "incus_lb_controller_listeners_without_backends{family=\"IPv6\"} 0\n") &&
		strings.Contains(body, "incus_lb_controller_pending_cleanup_vips "+pending+"\n")
}
