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
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/pzaino/RBee/internal/config"
	"github.com/pzaino/RBee/internal/security"
)

func newHTTPServer(cfg config.Config, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout.Std(),
		ReadTimeout:       cfg.Server.ReadTimeout.Std(),
		WriteTimeout:      cfg.Server.WriteTimeout.Std(),
		IdleTimeout:       cfg.Server.IdleTimeout.Std(),
		MaxHeaderBytes:    cfg.Server.MaxHeaderBytes,
	}
}

type shutdownCoordinator interface {
	BeginShutdown()
	Wait(context.Context) error
	Cleanup(context.Context) error
}

func loadTLSConfig(cfg config.SecurityConfig) (*tls.Config, error) {
	switch cfg.Mode {
	case "local_token":
		return nil, nil
	case "tls_token":
		certificate, err := security.LoadTLSCertificate(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, err
		}
		return tlsConfigForCertificate(certificate), nil
	case "mtls":
		certificate, err := security.LoadTLSCertificate(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, err
		}
		pool, err := security.LoadCertPool(cfg.CAFile, "client CA")
		if err != nil {
			return nil, err
		}
		return mtlsConfigForCertificate(certificate, pool), nil
	default:
		return nil, fmt.Errorf("unsupported TLS mode %q", cfg.Mode)
	}
}

func tlsConfigForCertificate(certificate tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
	}
}

func mtlsConfigForCertificate(certificate tls.Certificate, clientCAs *x509.CertPool) *tls.Config {
	cfg := tlsConfigForCertificate(certificate)
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	cfg.ClientCAs = clientCAs
	return cfg
}

type connStateTracker struct {
	mu      sync.Mutex
	closing bool
	states  map[net.Conn]http.ConnState
}

func newConnStateTracker() *connStateTracker {
	return &connStateTracker{states: make(map[net.Conn]http.ConnState)}
}

func (t *connStateTracker) onState(conn net.Conn, state http.ConnState) {
	t.mu.Lock()
	switch state {
	case http.StateClosed, http.StateHijacked:
		delete(t.states, conn)
		t.mu.Unlock()
		return
	case http.StateNew, http.StateIdle:
		if t.closing {
			t.mu.Unlock()
			_ = conn.Close()
			return
		}
		t.states[conn] = state
	case http.StateActive:
		t.states[conn] = state
	}
	t.mu.Unlock()
}

func (t *connStateTracker) closeNewAndIdle() {
	t.mu.Lock()
	t.closing = true
	toClose := make([]net.Conn, 0)
	for conn, state := range t.states {
		if state == http.StateNew || state == http.StateIdle {
			toClose = append(toClose, conn)
		}
	}
	t.mu.Unlock()
	for _, conn := range toClose {
		_ = conn.Close()
	}
}

func serve(ctx context.Context, srv *http.Server, listener net.Listener, tlsConfig *tls.Config, shutdownTimeout, cleanupTimeout time.Duration, coordinator shutdownCoordinator, logger *slog.Logger) error {
	if tlsConfig != nil {
		listener = tls.NewListener(listener, tlsConfig)
	}
	tracker := newConnStateTracker()
	previousConnState := srv.ConnState
	srv.ConnState = func(conn net.Conn, state http.ConnState) {
		tracker.onState(conn, state)
		if previousConnState != nil {
			previousConnState(conn, state)
		}
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(listener)
	}()

	select {
	case err := <-serveErr:
		if coordinator != nil {
			coordinator.BeginShutdown()
		}
		tracker.closeNewAndIdle()
		_ = srv.Close()
		waitErr := waitCoordinator(coordinator, shutdownTimeout)
		cleanupErr := waitErr
		if waitErr == nil {
			cleanupErr = cleanupCoordinator(coordinator, cleanupTimeout)
		}
		if errors.Is(err, http.ErrServerClosed) {
			return cleanupErr
		}
		return errors.Join(err, cleanupErr)
	case <-ctx.Done():
		if coordinator != nil {
			coordinator.BeginShutdown()
		}
		tracker.closeNewAndIdle()
		logger.Info("Shutting down server")

		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		shutdownErr := srv.Shutdown(shutdownCtx)
		if shutdownErr != nil {
			_ = srv.Close()
			shutdownErr = fmt.Errorf("shutdown server: %w", shutdownErr)
		}

		waitErr := waitCoordinatorContext(shutdownCtx, coordinator)
		cancel()
		var cleanupErr error
		if waitErr == nil {
			cleanupErr = cleanupCoordinator(coordinator, cleanupTimeout)
		} else {
			cleanupErr = waitErr
		}

		var serveErrAfterShutdown error
		if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrAfterShutdown = fmt.Errorf("serve after shutdown: %w", err)
		}

		return errors.Join(shutdownErr, cleanupErr, serveErrAfterShutdown)
	}
}

func waitCoordinator(coordinator shutdownCoordinator, timeout time.Duration) error {
	if coordinator == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return waitCoordinatorContext(ctx, coordinator)
}

func waitCoordinatorContext(ctx context.Context, coordinator shutdownCoordinator) error {
	if coordinator == nil {
		return nil
	}
	if err := coordinator.Wait(ctx); err != nil {
		return fmt.Errorf("native drain: %w", err)
	}
	return nil
}

func cleanupCoordinator(coordinator shutdownCoordinator, timeout time.Duration) error {
	if coordinator == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := coordinator.Cleanup(cleanupCtx); err != nil {
		return fmt.Errorf("cleanup: %w", err)
	}
	return nil
}
