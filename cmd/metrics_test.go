package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestMetricsBindAddress(t *testing.T) {
	for input, want := range map[string]string{
		"": "127.0.0.1:8080", "0": "0", ":9090": ":9090",
	} {
		if got := managerOptions(nil, "default", input).Metrics.BindAddress; got != want {
			t.Errorf("bind address for %q = %q, want %q", input, got, want)
		}
	}
}

func TestMetricsListenerAndProbes(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run local API server and etcd")
	}
	env := &envtest.Environment{UseExistingCluster: new(false)}
	kube, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	api, err := client.New(kube, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "metrics"}, Spec: core.ServiceSpec{
		Ports: []core.ServicePort{{Port: 80}},
	}}
	if err := api.Create(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	controllerName := "metrics_test_" + string(svc.UID)
	for _, address := range []string{defaultMetricsAddress, "0"} {
		t.Run(address, func(t *testing.T) {
			opts := managerOptions([]string{"default"}, "default", address)
			opts.LeaderElection = false
			mgr, err := ctrl.NewManager(kube, opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := setupCacheReadiness(mgr); err != nil {
				t.Fatal(err)
			}
			if address != "0" {
				var calls atomic.Int32
				err = ctrl.NewControllerManagedBy(mgr).Named(controllerName).For(&core.Service{}).
					Complete(reconcile.Func(func(_ context.Context, req ctrl.Request) (ctrl.Result, error) {
						if req.Name == svc.Name && calls.Add(1) == 1 {
							return ctrl.Result{}, errors.New("test reconcile failure")
						}
						return ctrl.Result{}, nil
					}))
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- mgr.Start(ctx) }()
			t.Cleanup(func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			})
			waitForText := func(url string, required ...string) {
				t.Helper()
				c := &http.Client{Timeout: time.Second}
				defer c.CloseIdleConnections()
				deadline := time.Now().Add(10 * time.Second)
				for time.Now().Before(deadline) {
					resp, err := c.Get(url)
					if err == nil {
						body, err := io.ReadAll(resp.Body)
						resp.Body.Close()
						matches := err == nil && resp.StatusCode == http.StatusOK
						for _, s := range required {
							matches = matches && strings.Contains(string(body), s)
						}
						if matches {
							return
						}
					}
					time.Sleep(50 * time.Millisecond)
				}
				t.Fatalf("timed out waiting for %v at %s", required, url)
			}
			waitForText("http://127.0.0.1:8081/readyz", "ok")
			if address != "0" {
				waitForText("http://127.0.0.1:8080/metrics",
					"\nincus_lb_controller_incus_api_errors_total 0\n",
					fmt.Sprintf("\ncontroller_runtime_reconcile_errors_total{controller=%q} 1\n", controllerName))
			} else if conn, err := net.DialTimeout("tcp", defaultMetricsAddress, time.Second); err == nil {
				conn.Close()
				t.Fatal("metrics listener still accepts connections with bind address 0")
			}
		})
	}
}
