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
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/config"
)

func TestNewHTTPServerUsesConfigBounds(t *testing.T) {
	cfg := config.Default()
	cfg.Server.ReadHeaderTimeout = config.Duration(3 * time.Second)
	cfg.Server.ReadTimeout = config.Duration(4 * time.Second)
	cfg.Server.WriteTimeout = config.Duration(5 * time.Second)
	cfg.Server.IdleTimeout = config.Duration(6 * time.Second)
	cfg.Server.MaxHeaderBytes = 2048

	srv := newHTTPServer(cfg, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	if srv.ReadHeaderTimeout != 3*time.Second ||
		srv.ReadTimeout != 4*time.Second ||
		srv.WriteTimeout != 5*time.Second ||
		srv.IdleTimeout != 6*time.Second {
		t.Fatalf("server timeouts do not match config: %#v", srv)
	}
	if srv.MaxHeaderBytes != 2048 {
		t.Fatalf("MaxHeaderBytes = %d", srv.MaxHeaderBytes)
	}
}

func TestLoadTLSConfigLocalToken(t *testing.T) {
	security := config.Default().Security
	security.Mode = "local_token"

	tlsConfig, err := loadTLSConfig(security)
	if err != nil {
		t.Fatalf("loadTLSConfig: %v", err)
	}
	if tlsConfig != nil {
		t.Fatalf("local_token TLS config = %#v, want nil", tlsConfig)
	}
}

func TestLoadTLSConfigRejectsMissingFiles(t *testing.T) {
	security := config.Default().Security
	security.Mode = "tls_token"
	security.CertFile = "/does/not/exist/server.crt"
	security.KeyFile = "/does/not/exist/server.key"

	if _, err := loadTLSConfig(security); err == nil {
		t.Fatal("loadTLSConfig unexpectedly accepted missing certificate files")
	}
}

func TestLoadTLSConfigRejectsUnsupportedMode(t *testing.T) {
	security := config.Default().Security
	security.Mode = "mtls"

	if _, err := loadTLSConfig(security); err == nil {
		t.Fatal("loadTLSConfig unexpectedly accepted mtls")
	}
}

func TestServeShutsDownOnContextCancel(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	srv := newHTTPServer(config.Default(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- serve(ctx, srv, listener, nil, 2*time.Second)
	}()

	client := &http.Client{
		Timeout:   500 * time.Millisecond,
		Transport: &http.Transport{Proxy: nil},
	}
	url := "http://" + listener.Addr().String() + "/"
	served := false
	for i := 0; i < 50; i++ {
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			served = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !served {
		t.Fatal("server did not start serving")
	}

	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down after context cancellation")
	}
}

func TestServeReturnsServeError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}

	srv := newHTTPServer(config.Default(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	if err := serve(context.Background(), srv, listener, nil, time.Second); err == nil {
		t.Fatal("serve unexpectedly succeeded on a closed listener")
	}
}

func TestShutdownSignals(t *testing.T) {
	if len(shutdownSignals()) == 0 {
		t.Fatal("shutdownSignals returned no signals")
	}
}
