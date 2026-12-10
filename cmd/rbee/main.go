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
	profile, err := security.LoadProfile(cfg.Security)
	if err != nil {
		log.Fatalf("Invalid security profile: %v", err)
	}
	if err := startupPolicyError(cfg); err != nil {
		log.Fatalf("Refusing to start: %v", err)
	}
	authenticator, err := security.NewAuthenticator(profile)
	if err != nil {
		log.Fatalf("Failed to initialise authentication: %v", err)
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
		log.Fatalf("Invalid rate limits: %v", err)
	}

	backend, err := native.New()
	if err != nil {
		log.Fatalf("Failed to initialise desktop backend: %v", err)
	}

	authScheme := "Bearer"
	if profile.Mode == security.ModeMTLS {
		authScheme = ""
	}
	api, err := server.New(backend, admission, slog.Default(), legacyCleanup, authenticator, server.Config{
		DesktopID:             cfg.Desktop.ID,
		MaxBodyBytes:          cfg.Server.MaxBodyBytes,
		MaxConcurrentRequests: cfg.Server.MaxConcurrentRequests,
		MaxBatchCommands:      cfg.Execution.MaxBatchCommands,
		AuthScheme:            authScheme,
	})
	if err != nil {
		log.Fatalf("Failed to initialise API: %v", err)
	}

	tlsConfig, err := loadTLSConfig(cfg.Security)
	if err != nil {
		log.Fatalf("Failed to configure TLS: %v", err)
	}

	listener, err := net.Listen("tcp", listenAddress(cfg.Server.Host, cfg.Server.Port))
	if err != nil {
		log.Fatalf("Failed to listen on %s: %v", listenAddress(cfg.Server.Host, cfg.Server.Port), err)
	}
	if err := security.ValidateBind(profile, cfg.Server.AllowRemote, listener.Addr(), tlsConfig != nil); err != nil {
		_ = listener.Close()
		log.Fatalf("Unsafe listener: %v", err)
	}

	srv := newHTTPServer(cfg, api.Handler())
	log.Printf("Starting server on %s", listener.Addr())
	api.SetReady(true)

	if err := serve(ctx, srv, listener, tlsConfig, cfg.Execution.ShutdownTimeout.Std(), cfg.Execution.CleanupTimeout.Std(), api); err != nil {
		log.Fatalf("Server error: %v", err)
	}
}

// legacyCleanup confirms that the legacy command surface has no held inputs.
// HTTP shutdown drains in-flight handlers before this runs. Executor and native
// input cleanup replace this hook once held input tracking exists.
func legacyCleanup(context.Context) error {
	return nil
}
