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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/config"
)

type testCoordinator struct {
	events     []string
	waitErr    error
	cleanupErr error
	cleanupCtx error
}

func (c *testCoordinator) BeginShutdown() {
	c.events = append(c.events, "begin")
}

func (c *testCoordinator) Wait(context.Context) error {
	c.events = append(c.events, "wait")
	return c.waitErr
}

func (c *testCoordinator) Cleanup(ctx context.Context) error {
	c.events = append(c.events, "cleanup")
	c.cleanupCtx = ctx.Err()
	return c.cleanupErr
}

func testLifecycleLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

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

func TestTLSVersionPolicy(t *testing.T) {
	cfg := tlsConfigForCertificate(tls.Certificate{})
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %d, want TLS 1.2", cfg.MinVersion)
	}
	if cfg.MaxVersion != 0 {
		t.Fatalf("MaxVersion = %d, want highest supported (TLS 1.3 preferred)", cfg.MaxVersion)
	}
}

func TestMTLSConfigRequiresClientCertificate(t *testing.T) {
	clientCAs := x509.NewCertPool()
	cfg := mtlsConfigForCertificate(tls.Certificate{}, clientCAs)
	if cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatalf("ClientAuth = %d, want RequireAndVerifyClientCert", cfg.ClientAuth)
	}
	if cfg.ClientCAs != clientCAs {
		t.Fatal("ClientCAs was not applied")
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %d, want TLS 1.2", cfg.MinVersion)
	}
}

func TestLoadTLSConfigRejectsUnsupportedMode(t *testing.T) {
	security := config.Default().Security
	security.Mode = "bogus"

	if _, err := loadTLSConfig(security); err == nil {
		t.Fatal("loadTLSConfig unexpectedly accepted an unsupported mode")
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

	coordinator := &testCoordinator{}
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve(ctx, srv, listener, nil, 2*time.Second, 2*time.Second, coordinator, testLifecycleLogger())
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

	if len(coordinator.events) != 3 || coordinator.events[0] != "begin" || coordinator.events[1] != "wait" || coordinator.events[2] != "cleanup" {
		t.Fatalf("shutdown events = %#v, want begin, wait then cleanup", coordinator.events)
	}
	if coordinator.cleanupCtx != nil {
		t.Fatalf("cleanup context error = %v", coordinator.cleanupCtx)
	}
}

func TestServeReturnsCleanupError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cleanupErr := errors.New("cleanup failed")
	coordinator := &testCoordinator{cleanupErr: cleanupErr}
	srv := newHTTPServer(config.Default(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	err = serve(ctx, srv, listener, nil, time.Second, time.Second, coordinator, testLifecycleLogger())
	if !errors.Is(err, cleanupErr) {
		t.Fatalf("serve error = %v, want %v", err, cleanupErr)
	}
}

func TestServeSkipsCleanupWhenNativeDrainFails(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	waitErr := errors.New("native drain failed")
	coordinator := &testCoordinator{waitErr: waitErr}
	srv := newHTTPServer(config.Default(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	err = serve(ctx, srv, listener, nil, time.Second, time.Second, coordinator, testLifecycleLogger())
	if !errors.Is(err, waitErr) {
		t.Fatalf("serve error = %v, want %v", err, waitErr)
	}
	if len(coordinator.events) != 2 || coordinator.events[0] != "begin" || coordinator.events[1] != "wait" {
		t.Fatalf("shutdown events = %#v, want begin then wait without cleanup", coordinator.events)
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

	coordinator := &testCoordinator{}
	srv := newHTTPServer(config.Default(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	if err := serve(context.Background(), srv, listener, nil, time.Second, time.Second, coordinator, testLifecycleLogger()); err == nil {
		t.Fatal("serve unexpectedly succeeded on a closed listener")
	}
	if len(coordinator.events) != 3 || coordinator.events[0] != "begin" || coordinator.events[1] != "wait" || coordinator.events[2] != "cleanup" {
		t.Fatalf("shutdown events = %#v, want begin, wait then cleanup", coordinator.events)
	}
}

func TestShutdownSignals(t *testing.T) {
	if len(shutdownSignals()) == 0 {
		t.Fatal("shutdownSignals returned no signals")
	}
}
