package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/c1emon/incus-lb-controller/internal/config"
	"github.com/c1emon/incus-lb-controller/internal/controller"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func main() {
	path := flag.String("config", "/etc/incus-lb-controller/config.yaml", "deployment configuration file")
	flag.Parse()
	ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil)))
	if err := run(ctrl.SetupSignalHandler(), *path, os.Getenv("POD_NAMESPACE")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, path, podNamespace string) error {
	c, allowed, transport, err := config.Load(path, config.TLSDirectory)
	if err != nil {
		return err
	}
	if len(validation.IsDNS1123Label(podNamespace)) != 0 {
		return errors.New("invalid POD_NAMESPACE for leader election")
	}
	store, err := incus.New(ctx, c.Incus.Endpoint, c.Incus.Project, c.Incus.Network, transport)
	if err != nil {
		return fmt.Errorf("initialize Incus client: %w", err)
	}
	kube, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load Kubernetes config: %w", err)
	}
	mgr, err := ctrl.NewManager(kube, managerOptions(c.Services.WatchNamespace, podNamespace))
	if err != nil {
		return err
	}
	r := &controller.Reconciler{
		Client:    mgr.GetClient(),
		Reader:    mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorder(controller.LeaseName),
		Namespace: c.Services.WatchNamespace,
		Allowed:   allowed,
		Selector:  c.Nodes.Selector,
		Endpoint:  c.Incus.Endpoint,
		Project:   c.Incus.Project,
		Network:   c.Incus.Network,
		Store:     store,
	}

	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("cache", cacheReadiness(mgr.GetCache())); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

func cacheReadiness(c cache.Cache) healthz.Checker {
	// Incus discovery has already succeeded when the manager is constructed.
	// Standbys can report readiness as soon as their Kubernetes cache is synced.
	return func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), time.Second)
		defer cancel()
		if !c.WaitForCacheSync(ctx) {
			return errors.New("waiting for Kubernetes cache sync")
		}
		return nil
	}
}

func managerOptions(watchNamespace, podNamespace string) ctrl.Options {
	return ctrl.Options{
		LeaderElection:          true,
		LeaderElectionID:        controller.LeaseName,
		LeaderElectionNamespace: podNamespace,
		Cache:                   cache.Options{DefaultNamespaces: map[string]cache.Config{watchNamespace: {}}},
		Metrics:                 metrics.Options{BindAddress: "0"},
		HealthProbeBindAddress:  ":8081",
	}
}
