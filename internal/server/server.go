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

// Package server implements the legacy v1 HTTP surface and minimal health
// endpoints. It depends on the desktop interface, not on a native backend, so
// it can be tested without CGO or a graphical display.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"

	"github.com/pzaino/RBee/internal/authz"
	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/internal/security"

	"golang.org/x/time/rate"
)

type command struct {
	Action string `json:"action"`
	Value  string `json:"value"`
	X      int    `json:"x"`
	Y      int    `json:"y"`
}

// Server owns the legacy HTTP routes, the injected desktop backend, the
// per-instance request limiter and the structured logger.
type Server struct {
	backend    desktop.Backend
	limiter    *rate.Limiter
	logger     *slog.Logger
	cleanup    func(context.Context) error
	auth       security.Authenticator
	authorizer *authz.Authorizer
	mux        *http.ServeMux
	ready      atomic.Bool
	accepting  atomic.Bool
}

// New validates the injected dependencies and builds one dedicated mux.
// desktopID is the configured desktop identity that principals must be
// granted to use the command route.
func New(backend desktop.Backend, limiter *rate.Limiter, logger *slog.Logger, cleanup func(context.Context) error, auth security.Authenticator, desktopID string) (*Server, error) {
	if backend == nil {
		return nil, fmt.Errorf("nil desktop backend")
	}
	if limiter == nil {
		return nil, fmt.Errorf("nil rate limiter")
	}
	if logger == nil {
		return nil, fmt.Errorf("nil logger")
	}
	if cleanup == nil {
		return nil, fmt.Errorf("nil cleanup hook")
	}
	if auth == nil {
		return nil, fmt.Errorf("nil authenticator")
	}
	authorizer, err := authz.New(desktopID)
	if err != nil {
		return nil, fmt.Errorf("invalid desktop id: %w", err)
	}

	s := &Server{backend: backend, limiter: limiter, logger: logger, cleanup: cleanup, auth: auth, authorizer: authorizer}
	s.accepting.Store(true)
	s.mux = http.NewServeMux()
	s.mux.Handle("/v1/rb", securityHeadersMiddleware(s.authMiddleware(s.rateLimitMiddleware(http.HandlerFunc(s.commandHandler)))))
	s.mux.HandleFunc("/healthz", s.healthHandler)
	s.mux.HandleFunc("/readyz", s.readyHandler)
	return s, nil
}

// Handler returns the server's dedicated mux.
func (s *Server) Handler() *http.ServeMux {
	return s.mux
}

// SetReady changes the readiness state. It does not imply that a lease exists
// or that the desktop is currently healthy beyond the last startup check.
func (s *Server) SetReady(ready bool) {
	s.ready.Store(ready)
}

// Ready reports the current readiness state.
func (s *Server) Ready() bool {
	return s.ready.Load()
}

// BeginShutdown makes the service unready and rejects new commands. In-flight
// work is drained by the HTTP server before Cleanup is called.
func (s *Server) BeginShutdown() {
	s.ready.Store(false)
	s.accepting.Store(false)
}

// Cleanup invokes the injected cleanup hook. A nil hook is rejected at
// construction, so every shutdown has an explicit cleanup outcome.
func (s *Server) Cleanup(ctx context.Context) error {
	return s.cleanup(ctx)
}

func (s *Server) healthHandler(w http.ResponseWriter, r *http.Request) {
	if !healthMethodAllowed(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) readyHandler(w http.ResponseWriter, r *http.Request) {
	if !healthMethodAllowed(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !s.Ready() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func healthMethodAllowed(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, err := s.auth.Authenticate(r)
		if err != nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ctx := security.WithPrincipal(r.Context(), principal)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// rateLimitMiddleware is a middleware for rate limiting.
func (s *Server) rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.limiter.Allow() {
			s.logger.Debug("rate limit exceeded")
			http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeadersMiddleware adds security-related headers to responses.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")

		next.ServeHTTP(w, r)
	})
}

func (s *Server) commandHandler(w http.ResponseWriter, r *http.Request) {
	if !s.accepting.Load() {
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	if r.Method != "POST" {
		http.Error(w, "Only POST method is accepted", http.StatusMethodNotAllowed)
		return
	}

	var cmd command
	err := json.NewDecoder(r.Body).Decode(&cmd)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	authorizationErr := s.authorizer.AuthorizeActions(principal, cmd.Action)
	if errors.Is(authorizationErr, authz.ErrUnknownAction) {
		http.Error(w, authorizationErr.Error(), http.StatusInternalServerError)
		return
	}
	if authorizationErr != nil {
		s.logger.Warn("command forbidden", "principal", principal.ID, "action", cmd.Action, "error", authorizationErr)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	err = executeCommand(r.Context(), cmd, s.backend)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	_, err = w.Write([]byte("Command executed"))
	if err != nil {
		s.logger.Error("error writing response", "error", err)
	}
}

func executeCommand(ctx context.Context, cmd command, backend desktop.Backend) error {
	switch cmd.Action {
	case "moveMouse":
		return backend.Move(ctx, desktop.Point{X: cmd.X, Y: cmd.Y})
	case "click":
		return backend.Click(ctx, desktop.ButtonLeft)
	case "right_click":
		return backend.Click(ctx, desktop.ButtonRight)
	case "type":
		return backend.Type(ctx, cmd.Value)
	case "keyTap":
		return backend.KeyTap(ctx, cmd.Value)
	default:
		return fmt.Errorf("unknown action: %s", cmd.Action)
	}
}
