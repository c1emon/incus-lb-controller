package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"

	lbapi "github.com/c1emon/incus-lb-controller/api/v1alpha1"
	"github.com/c1emon/incus-lb-controller/internal/config"
	"github.com/c1emon/incus-lb-controller/internal/controller"
	"github.com/c1emon/incus-lb-controller/internal/incus"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const defaultMetricsAddress = "127.0.0.1:8080"

func init() {
	if err := lbapi.AddToScheme(scheme.Scheme); err != nil {
		panic(err)
	}
}

func main() {
	path := flag.String("config", "/etc/incus-lb-controller/config.yaml", "deployment configuration file")
	metricsAddress := flag.String("metrics-bind-address", defaultMetricsAddress, "metrics listener address (0 to disable)")
	check := flag.Bool("check-cutover", false, "read-only shared protocol cutover check, do not start controller")
	settled := flag.Bool("writers-settled", false, "operator verified all prior writes and rollbacks ended")
	flag.Parse()
	ctrl.SetLogger(logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil)))
	if err := run(ctrl.SetupSignalHandler(), *path, os.Getenv("POD_NAMESPACE"), *metricsAddress, *check, *settled); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, path, podNamespace, metricsAddress string, check, settled bool) error {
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
	mgr, err := ctrl.NewManager(kube, managerOptions(c.Services.WatchNamespaces, podNamespace, metricsAddress))
	if err != nil {
		return err
	}
	var deploymentNamespace corev1.Namespace
	if err := mgr.GetAPIReader().Get(ctx, client.ObjectKey{Name: podNamespace}, &deploymentNamespace); err != nil {
		return fmt.Errorf("read deployment namespace identity: %w", err)
	}
	if deploymentNamespace.UID == "" {
		return errors.New("missing deployment namespace UID")
	}
	r := &controller.Reconciler{
		DeploymentUID:   string(deploymentNamespace.UID),
		Client:          mgr.GetClient(),
		Reader:          mgr.GetAPIReader(),
		Recorder:        mgr.GetEventRecorder(controller.LeaseName),
		WatchNamespaces: c.Services.WatchNamespaces,
		Allowed:         allowed,
		Selector:        c.Nodes.Selector,
		Endpoint:        c.Incus.Endpoint,
		Project:         c.Incus.Project,
		Network:         c.Incus.Network,
		Store:           store,
	}

	if check {
		if err := checkCutoverLease(ctx, r.Reader, client.ObjectKey{Name: controller.LeaseName, Namespace: podNamespace}); err != nil {
			return err
		}
		return r.CheckCutover(ctx, settled, store.CheckCutover)
	}
	if settled {
		return errors.New("--writers-settled requires --check-cutover")
	}
	guard, err := newPolicyGuard(r.Reader, r.Client, podNamespace)
	if err != nil {
		return err
	}
	r.CheckAdmission = guard.check
	if err := guard.inspect(ctx); err != nil {
		err = guard.checkLease(ctx, err)
		ctrl.Log.Error(err, "Service admission unverified, only emergency stops permitted")
		if guard.pendingGap != "" {
			if err := mgr.Add(guard); err != nil {
				return err
			}
		}
	}
	if err := r.RegisterMetrics(metrics.Registry); err != nil {
		return err
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := setupCacheReadiness(mgr); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

type cacheReadiness struct {
	cache cache.Cache
	ready atomic.Bool
}

func setupCacheReadiness(mgr ctrl.Manager) error {
	r := &cacheReadiness{cache: mgr.GetCache()}
	if err := mgr.Add(r); err != nil {
		return err
	}
	return mgr.AddReadyzCheck("cache", r.check)
}

func (*cacheReadiness) NeedLeaderElection() bool { return false }

func (r *cacheReadiness) Start(ctx context.Context) error {
	// The manager cache is running here, including on standby replicas whose
	// controller watches only start after election. Start all three lists
	// before waiting so one slow resource does not delay the others.
	for _, obj := range []client.Object{&corev1.Service{}, &corev1.Node{}, &discoveryv1.EndpointSlice{}} {
		if _, err := r.cache.GetInformer(ctx, obj, cache.BlockUntilSynced(false)); err != nil {
			return fmt.Errorf("register %T informer: %w", obj, err)
		}
	}
	r.ready.Store(r.cache.WaitForCacheSync(ctx))
	return nil
}

func (r *cacheReadiness) check(*http.Request) error {
	if !r.ready.Load() {
		return errors.New("waiting for Kubernetes cache sync")
	}
	return nil
}

func managerOptions(watchNamespaces config.NamespaceScope, podNamespace, metricsAddress string) ctrl.Options {
	// controller-runtime treats an empty bind address as a wildcard listener.
	if metricsAddress == "" {
		metricsAddress = defaultMetricsAddress
	}
	namespaces := make(map[string]cache.Config, len(watchNamespaces))
	for _, namespace := range watchNamespaces {
		namespaces[namespace] = cache.Config{}
	}
	return ctrl.Options{
		LeaderElection:          true,
		LeaderElectionID:        controller.LeaseName,
		LeaderElectionNamespace: podNamespace,
		Cache:                   cache.Options{DefaultNamespaces: namespaces},
		Metrics:                 metricsserver.Options{BindAddress: metricsAddress},
		HealthProbeBindAddress:  ":8081",
	}
}
