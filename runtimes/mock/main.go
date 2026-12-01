// Command mock runs a fake model server with vLLM's OpenAI-compatible API,
// used to test Hafen without a GPU or a real model.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/sahidhossen/hafen/runtimes/mock/server"
)

// shutdownTimeout matches the default Kubernetes termination grace period
// minus a margin, so in-flight streams can finish before the pod is killed.
const shutdownTimeout = 25 * time.Second

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("mock server failed", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := server.ConfigFromEnv(os.Getenv)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv, err := server.New(cfg, log)
	if err != nil {
		return err
	}
	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort("", strconv.Itoa(cfg.Port)))
	if err != nil {
		return fmt.Errorf("listen on port %d: %w", cfg.Port, err)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(ln) }()

	srv.SetReady(true)
	log.Info("mock server listening",
		"port", cfg.Port, "model", cfg.ModelName,
		"outputTokens", cfg.OutputTokens, "tokensPerSecond", cfg.TokensPerSecond,
		"ttft", cfg.TTFT, "errorRate", cfg.ErrorRate, "maxConcurrency", cfg.MaxConcurrency,
		"kvCachePerRequest", cfg.KVCachePerRequest, "startupDelay", cfg.StartupDelay)

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	log.Info("shutting down")
	srv.SetReady(false)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		// A slow stream must not turn a normal SIGTERM into a failed exit.
		log.Warn("graceful shutdown timed out, closing open connections", "timeout", shutdownTimeout, "err", err)
		if err := httpServer.Close(); err != nil {
			log.Warn("close server", "err", err)
		}
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}
