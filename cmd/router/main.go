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
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
	"github.com/sahidhossen/hafen/internal/router"
)

const (
	// shutdownTimeout lets in-flight requests, often long streams, finish.
	shutdownTimeout   = 30 * time.Second
	readHeaderTimeout = 10 * time.Second
)

func main() {
	var listenAddr, metricsAddr string
	var maxBodyBytes int64
	flag.StringVar(&listenAddr, "listen-address", ":8080", "The address the OpenAI-compatible proxy listens on.")
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":9090",
		"The address the metrics endpoint binds to. Set 0 to disable it.")
	flag.Int64Var(&maxBodyBytes, "max-body-bytes", router.DefaultMaxBodyBytes,
		"The largest request body the proxy accepts, in bytes.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("router")

	if err := run(listenAddr, metricsAddr, maxBodyBytes); err != nil {
		log.Error(err, "Router failed")
		os.Exit(1)
	}
}

func run(listenAddr, metricsAddr string, maxBodyBytes int64) error {
	log := ctrl.Log.WithName("router")

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(servingv1alpha1.AddToScheme(scheme))

	cacheOpts, err := router.CacheOptions()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: metricsAddr},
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

	var ready atomic.Bool
	rt, err := router.New(router.Config{
		Directory:    &router.CacheDirectory{Reader: mgr.GetCache()},
		MaxBodyBytes: maxBodyBytes,
		Ready:        ready.Load,
		Log:          log,
	})
	if err != nil {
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
	}
	if err := mgr.Add(&proxyServer{srv: srv, log: log}); err != nil {
		return fmt.Errorf("add proxy server: %w", err)
	}

	log.Info("Starting router", "listenAddress", listenAddr, "metricsAddress", metricsAddr, "maxBodyBytes", maxBodyBytes)
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("run manager: %w", err)
	}
	return nil
}

// proxyServer runs the proxy as a manager runnable on every replica.
type proxyServer struct {
	srv *http.Server
	log logr.Logger
}

// Start serves until ctx is done, then stops accepting connections and waits
// up to shutdownTimeout for in-flight requests.
func (p *proxyServer) Start(ctx context.Context) error {
	srv := p.srv
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", srv.Addr, err)
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		return fmt.Errorf("serve proxy: %w", err)
	case <-ctx.Done():
	}
	p.log.Info("Shutting down proxy", "timeout", shutdownTimeout)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down proxy: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve proxy: %w", err)
	}
	return nil
}
