/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Command router runs Hafen's shared OpenAI-compatible proxy.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/logging"
	"github.com/sahidhossen/hafen/internal/router"
)

const (
	// shutdownTimeout lets in-flight requests, often long streams, finish.
	shutdownTimeout   = 30 * time.Second
	readHeaderTimeout = 10 * time.Second
	// idleTimeout closes keep-alive connections that send nothing. There is
	// no WriteTimeout: held requests and streams may run for minutes.
	idleTimeout = 120 * time.Second
)

func main() {
	var listenAddr, metricsAddr string
	var maxBodyBytes, maxHeldBytes int64
	var bodyReadTimeout time.Duration
	var maxPending int
	flag.StringVar(&listenAddr, "listen-address", ":8080", "The address the OpenAI-compatible proxy listens on.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":9090",
		"The address the metrics endpoint binds to. Set 0 to disable it.")
	flag.Int64Var(&maxBodyBytes, "max-body-bytes", router.DefaultMaxBodyBytes,
		"The largest request body the proxy accepts, in bytes.")
	flag.DurationVar(&bodyReadTimeout, "body-read-timeout", router.DefaultBodyReadTimeout,
		"How long a client may take to send its request body. Slower requests get 408.")
	flag.IntVar(&maxPending, "max-pending-per-model", router.DefaultMaxPendingPerModel,
		"The most requests held for one model while it scales up from zero. Further requests get 503.")
	flag.Int64Var(&maxHeldBytes, "max-held-bytes", router.DefaultMaxHeldBytes,
		"The most request body bytes held for all models together while they scale up from zero. "+
			"Requests that do not fit get 503.")
	opts := logging.Options()
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("router")

	if err := run(listenAddr, metricsAddr, maxBodyBytes, bodyReadTimeout, maxPending, maxHeldBytes); err != nil {
		log.Error(err, "Router failed")
		os.Exit(1)
	}
}

func run(
	listenAddr, metricsAddr string, maxBodyBytes int64, bodyReadTimeout time.Duration, maxPending int, maxHeldBytes int64,
) error {
	log := ctrl.Log.WithName("router")

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(servingv1alpha1.AddToScheme(scheme))

	cacheOpts, err := router.CacheOptions()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		// The router serves its own metrics endpoint below.
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		LeaderElection:          false,
		GracefulShutdownTimeout: new(shutdownTimeout + 5*time.Second),
		Cache:                   cacheOpts,
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}

	ctx := ctrl.SetupSignalHandler()
	if err := router.SetupCache(ctx, mgr.GetCache()); err != nil {
		return err
	}

	reg := prometheus.NewRegistry()
	metrics, err := router.NewMetrics(reg)
	if err != nil {
		return err
	}

	var ready atomic.Bool
	rt, err := router.New(router.Config{
		Directory:          &router.CacheDirectory{Reader: mgr.GetCache()},
		PickVersion:        router.WeightedPicker(nil),
		Observer:           metrics,
		MaxBodyBytes:       maxBodyBytes,
		BodyReadTimeout:    bodyReadTimeout,
		MaxPendingPerModel: maxPending,
		MaxHeldBytes:       maxHeldBytes,
		Ready:              ready.Load,
		Log:                log,
	})
	if err != nil {
		return err
	}
	if err := router.WatchModels(ctx, mgr.GetCache(), router.ModelEvents{
		Changed:        rt.ModelChanged,
		ModelDeleted:   metrics.ForgetModel,
		VersionDeleted: metrics.ForgetVersion,
	}); err != nil {
		return err
	}

	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		if !mgr.GetCache().WaitForCacheSync(ctx) {
			return nil
		}
		ready.Store(true)
		log.Info("Caches synced, router is ready")
		return nil
	})); err != nil {
		return fmt.Errorf("add readiness runnable: %w", err)
	}

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           rt,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}
	if err := mgr.Add(&httpServer{name: "proxy", srv: srv, drain: rt.Drain, log: log}); err != nil {
		return fmt.Errorf("add proxy server: %w", err)
	}
	if metricsAddr != "0" {
		mux := http.NewServeMux()
		// The controller-runtime registry adds Go runtime, process and client
		// metrics next to the router's own.
		mux.Handle("GET /metrics", promhttp.HandlerFor(prometheus.Gatherers{reg, ctrlmetrics.Registry}, promhttp.HandlerOpts{}))
		msrv := &http.Server{Addr: metricsAddr, Handler: mux, ReadHeaderTimeout: readHeaderTimeout}
		if err := mgr.Add(&httpServer{name: "metrics", srv: msrv, log: log}); err != nil {
			return fmt.Errorf("add metrics server: %w", err)
		}
	}

	log.Info("Starting router", "listenAddress", listenAddr, "metricsAddress", metricsAddr, "maxBodyBytes", maxBodyBytes,
		"bodyReadTimeout", bodyReadTimeout)
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("run manager: %w", err)
	}
	return nil
}

// httpServer runs an HTTP server as a manager runnable on every replica.
type httpServer struct {
	name string
	srv  *http.Server
	// drain, if set, runs before the graceful shutdown, which waits for
	// every open request and so would wait on held ones.
	drain func()
	log   logr.Logger
}

// Start serves until ctx is done, then stops accepting connections and waits
// up to shutdownTimeout for in-flight requests.
func (p *httpServer) Start(ctx context.Context) error {
	srv := p.srv
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s for %s: %w", srv.Addr, p.name, err)
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		return fmt.Errorf("serve %s: %w", p.name, err)
	case <-ctx.Done():
	}
	p.log.Info("Shutting down HTTP server", "server", p.name, "timeout", shutdownTimeout)
	if p.drain != nil {
		p.drain()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down %s: %w", p.name, err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve %s: %w", p.name, err)
	}
	return nil
}
