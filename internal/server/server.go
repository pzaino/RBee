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
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"

	"github.com/pzaino/RBee/internal/authz"
	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/internal/security"
)

type command struct {
	Action string `json:"action"`
	Value  string `json:"value"`
	X      int    `json:"x"`
	Y      int    `json:"y"`
}

// Admission bounds command traffic. The pre-authentication stage keys by
// connection source; the other stages apply only to authenticated requests.
type Admission interface {
	AllowPreAuth(source string) bool
	AllowPrincipal(principalID string) bool
	AllowGlobal() bool
}

// Config carries the fixed request-admission settings for one server.
type Config struct {
	DesktopID             string
	MaxBodyBytes          int64
	MaxConcurrentRequests int
}

// Server owns the legacy HTTP routes, the injected desktop backend, the
// admission stages and the structured logger.
type Server struct {
	backend      desktop.Backend
	admission    Admission
	logger       *slog.Logger
	cleanup      func(context.Context) error
	auth         security.Authenticator
	authorizer   *authz.Authorizer
	maxBodyBytes int64
	slots        chan struct{}
	mux          *http.ServeMux
	handler      http.Handler
	ready        atomic.Bool
	accepting    atomic.Bool
}

// New validates the injected dependencies and builds one dedicated mux.
// DesktopID is the configured desktop identity principals must be granted.
func New(backend desktop.Backend, admission Admission, logger *slog.Logger, cleanup func(context.Context) error, auth security.Authenticator, cfg Config) (*Server, error) {
	if backend == nil {
		return nil, fmt.Errorf("nil desktop backend")
	}
	if admission == nil {
		return nil, fmt.Errorf("nil admission controller")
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
	if cfg.MaxBodyBytes < 1 {
		return nil, fmt.Errorf("max body bytes must be positive")
	}
	if cfg.MaxConcurrentRequests < 1 {
		return nil, fmt.Errorf("max concurrent requests must be positive")
	}
	authorizer, err := authz.New(cfg.DesktopID)
	if err != nil {
		return nil, fmt.Errorf("invalid desktop id: %w", err)
	}

	s := &Server{
		backend:      backend,
		admission:    admission,
		logger:       logger,
		cleanup:      cleanup,
		auth:         auth,
		authorizer:   authorizer,
		maxBodyBytes: cfg.MaxBodyBytes,
		slots:        make(chan struct{}, cfg.MaxConcurrentRequests),
	}
	s.accepting.Store(true)
	s.mux = http.NewServeMux()
	s.mux.Handle("/v1/rb", s.preAuthLimitMiddleware(s.authMiddleware(s.authenticatedLimitMiddleware(s.concurrencyLimitMiddleware(http.HandlerFunc(s.commandHandler))))))
	s.mux.HandleFunc("/healthz", s.healthHandler)
	s.mux.HandleFunc("/readyz", s.readyHandler)
	s.handler = securityHeadersMiddleware(s.mux)
	return s, nil
}

// Handler returns the server handler with the common response headers applied
// to every route, including the mux's 404 path.
func (s *Server) Handler() http.Handler {
	return s.handler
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
	w.WriteHeader(http.StatusOK)
}

func (s *Server) readyHandler(w http.ResponseWriter, r *http.Request) {
	if !healthMethodAllowed(w, r) {
		return
	}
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

// preAuthLimitMiddleware bounds traffic from one connection source before any
// authentication work is performed.
func (s *Server) preAuthLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.admission.AllowPreAuth(requestSource(r)) {
			s.rejectRateLimit(w, "pre_auth")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authenticatedLimitMiddleware applies the independent per-principal budget
// before the shared global budget, so one exhausted identity does not consume
// global capacity.
func (s *Server) authenticatedLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := security.PrincipalFromContext(r.Context())
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !s.admission.AllowPrincipal(principal.ID) {
			s.rejectRateLimit(w, "principal", "principal", principal.ID)
			return
		}
		if !s.admission.AllowGlobal() {
			s.rejectRateLimit(w, "global")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// concurrencyLimitMiddleware bounds command handlers that are in flight. A
// request that cannot acquire a slot is shed immediately instead of queueing.
func (s *Server) concurrencyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
			next.ServeHTTP(w, r)
		default:
			s.logger.Debug("concurrent request limit reached")
			w.Header().Set("Retry-After", "1")
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		}
	})
}

func (s *Server) rejectRateLimit(w http.ResponseWriter, scope string, attrs ...any) {
	args := make([]any, 0, 2+len(attrs))
	args = append(args, "scope", scope)
	args = append(args, attrs...)
	s.logger.Debug("rate limit exceeded", args...)
	http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
}

// requestSource returns the connection's source host. Forwarding headers are
// deliberately not trusted.
func requestSource(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}

// securityHeadersMiddleware applies the common response policy to every
// route, including the mux's 404 path and admission failures.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		header.Set("Content-Security-Policy", "default-src 'self'")
		header.Set("Cache-Control", "no-store")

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

	if r.ContentLength > s.maxBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.maxBodyBytes)

	var cmd command
	if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
		if isBodyTooLarge(err) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		s.logger.Debug("invalid command body", "error", err)
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		if isBodyTooLarge(err) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		s.logger.Debug("command body read failed", "error", err)
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	authorizationErr := s.authorizer.AuthorizeActions(principal, cmd.Action)
	if errors.Is(authorizationErr, authz.ErrUnknownAction) {
		s.logger.Debug("unknown command action", "principal", principal.ID, "action", cmd.Action)
		http.Error(w, "unknown action", http.StatusInternalServerError)
		return
	}
	if authorizationErr != nil {
		s.logger.Warn("command forbidden", "principal", principal.ID, "action", cmd.Action, "error", authorizationErr)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	err := executeCommand(r.Context(), cmd, s.backend)
	if err != nil {
		s.logger.Error("command execution failed", "principal", principal.ID, "action", cmd.Action, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	_, err = w.Write([]byte("Command executed"))
	if err != nil {
		s.logger.Error("error writing response", "error", err)
	}
}

func isBodyTooLarge(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr)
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
