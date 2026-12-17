// Copyright 2023 Paolo Fabio Zaino
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"flag"
	"log"
	"log/slog"
	"net"
	"os"
	"os/signal"

	"github.com/pzaino/RBee/internal/config"
	"github.com/pzaino/RBee/internal/desktop/native"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/ratelimit"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/internal/server"

	"golang.org/x/time/rate"
)

func main() {
	fs := flag.NewFlagSet("rbee", flag.ExitOnError)
	cli := newCLIOptions(fs)
	if err := fs.Parse(os.Args[1:]); err != nil {
		log.Fatalf("Failed to parse command line: %v", err)
	}

	loadOptions, err := cli.loadOptions(fs)
	if err != nil {
		log.Fatalf("Invalid command line: %v", err)
	}
	cfg, err := config.Load(loadOptions)
	if err != nil {
		log.Fatalf("Invalid configuration: %v", err)
	}
	logger, err := newLogger(cfg.Logging)
	if err != nil {
		log.Fatalf("Invalid logging configuration: %v", err)
	}
	fatal := func(message string, err error) {
		logger.Error(message, "error_class", "startup_failed", "error", err)
		os.Exit(1)
	}

	if err := startupPolicyError(cfg); err != nil {
		fatal("Refusing to start", err)
	}
	profile, err := security.LoadProfile(cfg.Security)
	if err != nil {
		fatal("Invalid security profile", err)
	}
	authenticator, err := security.NewAuthenticator(profile)
	if err != nil {
		fatal("Failed to initialise authentication", err)
	}
	tlsConfig, err := loadTLSConfig(cfg.Security)
	if err != nil {
		fatal("Failed to configure TLS", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals()...)
	defer stop()

	admission, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(cfg.RateLimit.PreAuthPerSecond),
		PreAuthBurst:          cfg.RateLimit.PreAuthBurst,
		PerPrincipalPerSecond: rate.Limit(cfg.RateLimit.PerClient),
		PerPrincipalBurst:     cfg.RateLimit.Burst,
		GlobalPerSecond:       rate.Limit(cfg.RateLimit.GlobalPerSecond),
		GlobalBurst:           cfg.RateLimit.GlobalBurst,
	})
	if err != nil {
		fatal("Invalid rate limits", err)
	}

	backend, err := native.New()
	if err != nil {
		fatal("Failed to initialise desktop backend", err)
	}
	exec, err := executor.New(backend, executor.Config{
		QueueCapacity:      cfg.Execution.QueueCapacity,
		CommandTimeout:     cfg.Execution.CommandTimeout.Std(),
		DesktopID:          cfg.Desktop.ID,
		LeaseDuration:      cfg.Execution.LeaseDuration.Std(),
		CleanupTimeout:     cfg.Execution.CleanupTimeout.Std(),
		OutcomeRetention:   cfg.Execution.OutcomeRetention.Std(),
		OutcomeCapacity:    cfg.Execution.OutcomeCapacity,
		MaxScrollMagnitude: cfg.Execution.MaxScrollMagnitude,
		ProbeInterval:      cfg.Desktop.ProbeInterval.Std(),
		Logger:             logger,
	})
	if err != nil {
		fatal("Failed to initialise executor", err)
	}

	probeCtx, cancelProbe := context.WithTimeout(ctx, cfg.Execution.CommandTimeout.Std())
	probeErr := exec.Probe(probeCtx)
	cancelProbe()
	if probeErr != nil {
		shutdownExecutor(exec, cfg, logger)
		fatal("Desktop probe failed", probeErr)
	}

	authScheme := "Bearer"
	if profile.Mode == security.ModeMTLS {
		authScheme = ""
	}
	var listener net.Listener
	api, err := server.New(exec, admission, logger, authenticator, server.Config{
		DesktopID:             cfg.Desktop.ID,
		MaxBodyBytes:          cfg.Server.MaxBodyBytes,
		MaxConcurrentRequests: cfg.Server.MaxConcurrentRequests,
		MaxBatchCommands:      cfg.Execution.MaxBatchCommands,
		MaxTextBytes:          cfg.Execution.MaxTextBytes,
		MaxScrollMagnitude:    cfg.Execution.MaxScrollMagnitude,
		CommandTimeout:        cfg.Execution.CommandTimeout.Std(),
		AuthScheme:            authScheme,
		EnableV1:              cfg.API.EnableV1,
		EnableMetrics:         cfg.Observability.EnableMetrics,
		TCPStats: func() metrics.TCPStats {
			if bounded, ok := listener.(*boundedListener); ok {
				return bounded.MetricsSnapshot()
			}
			return metrics.TCPStats{}
		},
	})
	if err != nil {
		shutdownExecutor(exec, cfg, logger)
		fatal("Failed to initialise API", err)
	}

	listener, err = openListener(cfg, profile, tlsConfig != nil)
	if err != nil {
		shutdownExecutor(exec, cfg, logger)
		fatal("Unsafe listener", err)
	}

	srv := newHTTPServer(cfg, api.Handler())
	logger.Info("Starting server", "address", listener.Addr().String())

	if err := serve(ctx, srv, listener, tlsConfig, cfg.Execution.ShutdownTimeout.Std(), cfg.Execution.CleanupTimeout.Std(), api, logger); err != nil {
		logger.Error("Server error", "error_class", "lifecycle_failed", "error", err)
		os.Exit(1)
	}
}

func shutdownExecutor(exec *executor.Executor, cfg config.Config, logger *slog.Logger) {
	exec.BeginShutdown()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), cfg.Execution.ShutdownTimeout.Std())
	defer cancelWait()
	if err := exec.Wait(waitCtx); err != nil {
		logger.Error("Executor did not stop", "error_class", "native_drain_failed")
		return
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), cfg.Execution.CleanupTimeout.Std())
	defer cancelCleanup()
	if err := exec.Cleanup(cleanupCtx); err != nil {
		logger.Error("Executor cleanup failed", "error_class", "cleanup_failed")
	}
}
