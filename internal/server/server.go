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
	"net"
	"net/http"
	"sync/atomic"

	"github.com/pzaino/RBee/internal/authz"
	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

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
	MaxBatchCommands      int
	AuthScheme            string
}

// Server owns the legacy HTTP routes, the injected desktop backend, the
// admission stages and the structured logger.
type Server struct {
	backend          desktop.Backend
	admission        Admission
	logger           *slog.Logger
	cleanup          func(context.Context) error
	auth             security.Authenticator
	authScheme       string
	authorizer       *authz.Authorizer
	maxBodyBytes     int64
	maxBatchCommands int
	slots            chan struct{}
	mux              *http.ServeMux
	handler          http.Handler
	ready            atomic.Bool
	accepting        atomic.Bool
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
	if cfg.MaxBatchCommands < 1 {
		return nil, fmt.Errorf("max batch commands must be positive")
	}
	authorizer, err := authz.New(cfg.DesktopID)
	if err != nil {
		return nil, fmt.Errorf("invalid desktop id: %w", err)
	}

	s := &Server{
		backend:          backend,
		admission:        admission,
		logger:           logger,
		cleanup:          cleanup,
		auth:             auth,
		authScheme:       cfg.AuthScheme,
		authorizer:       authorizer,
		maxBodyBytes:     cfg.MaxBodyBytes,
		maxBatchCommands: cfg.MaxBatchCommands,
		slots:            make(chan struct{}, cfg.MaxConcurrentRequests),
	}
	s.accepting.Store(true)
	s.mux = http.NewServeMux()
	s.mux.Handle("/v1/rb", s.commandPipeline(http.HandlerFunc(s.commandHandler)))
	s.mux.Handle("/v1/rb/batch", s.commandPipeline(http.HandlerFunc(s.batchHandler)))
	s.mux.HandleFunc("/healthz", s.healthHandler)
	s.mux.HandleFunc("/readyz", s.readyHandler)
	s.mux.HandleFunc("/", s.notFoundHandler)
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

func (s *Server) commandPipeline(next http.Handler) http.Handler {
	return s.preAuthLimitMiddleware(s.authMiddleware(s.authenticatedLimitMiddleware(s.concurrencyLimitMiddleware(next))))
}

func (s *Server) healthHandler(w http.ResponseWriter, r *http.Request) {
	if !s.healthMethodAllowed(w, r) {
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) readyHandler(w http.ResponseWriter, r *http.Request) {
	if !s.healthMethodAllowed(w, r) {
		return
	}
	if !s.Ready() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) healthMethodAllowed(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	s.writeError(w, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed, "method not allowed")
	return false
}

func (s *Server) notFoundHandler(w http.ResponseWriter, _ *http.Request) {
	s.writeError(w, http.StatusNotFound, api.ErrorNotFound, "not found")
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, err := s.auth.Authenticate(r)
		if err != nil {
			if s.authScheme != "" {
				w.Header().Set("WWW-Authenticate", s.authScheme)
			}
			s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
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
			s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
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
			s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
		}
	})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		s.logger.Error("error writing response", "error", err)
	}
}

func (s *Server) writeError(w http.ResponseWriter, status int, code api.ErrorCode, message string) {
	s.writeJSON(w, status, api.ErrorResponse{Error: api.ErrorDetail{Code: code, Message: message}})
}

func (s *Server) rejectRateLimit(w http.ResponseWriter, scope string, attrs ...any) {
	args := make([]any, 0, 2+len(attrs))
	args = append(args, "scope", scope)
	args = append(args, attrs...)
	s.logger.Debug("rate limit exceeded", args...)
	s.writeError(w, http.StatusTooManyRequests, api.ErrorRateLimited, "too many requests")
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

func (s *Server) beginCommandRequest(w http.ResponseWriter, r *http.Request) bool {
	if !s.accepting.Load() {
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
		return false
	}
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed, "method not allowed")
		return false
	}
	if r.ContentLength > s.maxBodyBytes {
		s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	return true
}

func (s *Server) commandHandler(w http.ResponseWriter, r *http.Request) {
	if !s.beginCommandRequest(w, r) {
		return
	}

	cmd, err := api.DecodeCommand(r.Body)
	if err != nil {
		if isBodyTooLarge(err) {
			s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
			return
		}
		s.logger.Debug("invalid command body", "error", err)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return
	}
	if err := cmd.Validate(); err != nil {
		s.logger.Debug("invalid command action", "action", string(cmd.Action))
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidAction, "unknown action")
		return
	}

	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	authorizationErr := s.authorizer.AuthorizeActions(principal, cmd.Action)
	if authorizationErr != nil {
		s.logger.Warn("command forbidden", "principal", principal.ID, "action", string(cmd.Action), "error", authorizationErr)
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}

	if err := executeCommand(r.Context(), cmd, s.backend); err != nil {
		s.logger.Error("command execution failed", "principal", principal.ID, "action", string(cmd.Action), "error", err)
		s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
		return
	}

	s.writeJSON(w, http.StatusOK, api.Result{Status: api.StatusOK})
}

func (s *Server) batchHandler(w http.ResponseWriter, r *http.Request) {
	if !s.beginCommandRequest(w, r) {
		return
	}

	batch, err := api.DecodeBatch(r.Body)
	if err != nil {
		if isBodyTooLarge(err) {
			s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
			return
		}
		s.logger.Debug("invalid batch body", "error", err)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return
	}
	if len(batch.Commands) == 0 {
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "batch must contain at least one command")
		return
	}
	if len(batch.Commands) > s.maxBatchCommands {
		s.logger.Debug("batch too large", "commands", len(batch.Commands), "limit", s.maxBatchCommands)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "batch too large")
		return
	}
	if err := batch.Validate(); err != nil {
		s.logger.Debug("invalid batch action", "error", err)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidAction, "unknown action")
		return
	}

	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	actions := make([]api.Action, len(batch.Commands))
	for i := range batch.Commands {
		actions[i] = batch.Commands[i].Action
	}
	if err := s.authorizer.AuthorizeActions(principal, actions...); err != nil {
		s.logger.Warn("batch forbidden", "principal", principal.ID, "commands", len(batch.Commands), "error", err)
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}

	results := make([]api.BatchCommandResult, 0, len(batch.Commands))
	status := api.StatusOK
	for i, cmd := range batch.Commands {
		if err := executeCommand(r.Context(), cmd, s.backend); err != nil {
			s.logger.Error("batch command failed", "principal", principal.ID, "index", i, "action", string(cmd.Action), "error", err)
			results = append(results, api.BatchCommandResult{
				Index:  i,
				Status: api.StatusFailed,
				Error:  &api.ErrorDetail{Code: api.ErrorInternal, Message: "internal error"},
			})
			for skipped := i + 1; skipped < len(batch.Commands); skipped++ {
				results = append(results, api.BatchCommandResult{Index: skipped, Status: api.StatusSkipped})
			}
			status = api.StatusFailed
			break
		}
		results = append(results, api.BatchCommandResult{Index: i, Status: api.StatusOK})
	}

	s.writeJSON(w, http.StatusOK, api.BatchResult{Status: status, Results: results})
}

func isBodyTooLarge(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr)
}

func executeCommand(ctx context.Context, cmd api.Command, backend desktop.Backend) error {
	switch cmd.Action {
	case api.ActionMoveMouse:
		return backend.Move(ctx, desktop.Point{X: cmd.X, Y: cmd.Y})
	case api.ActionClick:
		return backend.Click(ctx, desktop.ButtonLeft)
	case api.ActionRightClick:
		return backend.Click(ctx, desktop.ButtonRight)
	case api.ActionType:
		return backend.Type(ctx, cmd.Value)
	case api.ActionKeyTap:
		return backend.KeyTap(ctx, cmd.Value)
	default:
		return fmt.Errorf("unknown action")
	}
}
