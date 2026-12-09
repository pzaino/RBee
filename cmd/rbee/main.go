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
	"flag"
	"log"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/pzaino/RBee/internal/config"
	"github.com/pzaino/RBee/internal/desktop/native"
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
	if err := startupPolicyError(cfg); err != nil {
		log.Fatalf("Refusing to start: %v", err)
	}

	limiter := rate.NewLimiter(rate.Limit(cfg.RateLimit.PerClient), cfg.RateLimit.Burst)

	backend, err := native.New()
	if err != nil {
		log.Fatalf("Failed to initialise desktop backend: %v", err)
	}

	api, err := server.New(backend, limiter, slog.Default())
	if err != nil {
		log.Fatalf("Failed to initialise API: %v", err)
	}

	srv := &http.Server{
		Addr:    listenAddress(cfg.Server.Host, cfg.Server.Port),
		Handler: api.Handler(),

		// ReadHeaderTimeout is the amount of time allowed to read
		// request headers. The connection's read deadline is reset
		// after reading the headers and the Handler can decide what
		// is considered too slow for the body. If ReadHeaderTimeout
		// is zero, the value of ReadTimeout is used. If both are
		// zero, there is no timeout.
		ReadHeaderTimeout: time.Duration(45) * time.Second,

		// ReadTimeout is the maximum duration for reading the entire
		// request, including the body. A zero or negative value means
		// there will be no timeout.
		//
		// Because ReadTimeout does not let Handlers make per-request
		// decisions on each request body's acceptable deadline or
		// upload rate, most users will prefer to use
		// ReadHeaderTimeout. It is valid to use them both.
		ReadTimeout: time.Duration(60) * time.Second,

		// WriteTimeout is the maximum duration before timing out
		// writes of the response. It is reset whenever a new
		// request's header is read. Like ReadTimeout, it does not
		// let Handlers make decisions on a per-request basis.
		// A zero or negative value means there will be no timeout.
		WriteTimeout: time.Duration(45) * time.Second,

		// IdleTimeout is the maximum amount of time to wait for the
		// next request when keep-alive are enabled. If IdleTimeout
		// is zero, the value of ReadTimeout is used. If both are
		// zero, there is no timeout.
		IdleTimeout: time.Duration(45) * time.Second,
	}

	log.Printf("Starting server on %s", srv.Addr)
	switch cfg.Security.Mode {
	case "tls_token":
		log.Fatal(srv.ListenAndServeTLS(cfg.Security.CertFile, cfg.Security.KeyFile))
	case "local_token":
		log.Fatal(srv.ListenAndServe())
	default:
		log.Fatalf("Unsupported security mode %q", cfg.Security.Mode)
	}
}
