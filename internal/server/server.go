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

// Package server implements the v1 HTTP surface, minimal health endpoints and
// request admission. Native work is submitted to a serial executor, so the
// package remains independent of CGO and the graphical display.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/pzaino/RBee/internal/authz"
	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/internal/executor"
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

// Execution is the serial native execution boundary.
type Execution interface {
	Ready() bool
	InstanceID() string
	DesktopID() string
	AcquireLease(string) (executor.Lease, error)
	RenewLease(string, string) (executor.Lease, error)
	ReleaseLease(context.Context, string, string) (executor.Lease, error)
	LeaseStatus(string, string) (executor.Lease, error)
	Geometry(context.Context) (desktop.Info, error)
	SubmitLeaseRequest(context.Context, []api.Command, string, string, executor.RequestMeta) (executor.Outcome, error)
	RequestOutcome(string, string) (executor.RequestOutcome, bool)
	BeginShutdown()
	Wait(context.Context) error
	Cleanup(context.Context) error
}

// Config carries the fixed request-admission settings for one server.
type Config struct {
	DesktopID             string
	MaxBodyBytes          int64
	MaxConcurrentRequests int
	MaxBatchCommands      int
	MaxTextBytes          int
	CommandTimeout        time.Duration
	AuthScheme            string
	EnableV1              bool
}

// Server owns the legacy HTTP routes, the injected desktop backend, the
// admission stages and the structured logger.
type Server struct {
	exec             Execution
	admission        Admission
	logger           *slog.Logger
	auth             security.Authenticator
	authScheme       string
	authorizer       *authz.Authorizer
	maxBodyBytes     int64
	maxBatchCommands int
	maxTextBytes     int
	commandTimeout   time.Duration
	enableV1         bool
	slots            chan struct{}
	mux              *http.ServeMux
	handler          http.Handler
}

// New validates the injected dependencies and builds one dedicated mux.
// DesktopID is the configured desktop identity principals must be granted.
func New(exec Execution, admission Admission, logger *slog.Logger, auth security.Authenticator, cfg Config) (*Server, error) {
	if exec == nil {
		return nil, fmt.Errorf("nil execution backend")
	}
	if admission == nil {
		return nil, fmt.Errorf("nil admission controller")
	}
	if logger == nil {
		return nil, fmt.Errorf("nil logger")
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
	if cfg.MaxTextBytes < 1 {
		return nil, fmt.Errorf("max text bytes must be positive")
	}
	if cfg.CommandTimeout <= 0 {
		return nil, fmt.Errorf("command timeout must be positive")
	}
	authorizer, err := authz.New(cfg.DesktopID)
	if err != nil {
		return nil, fmt.Errorf("invalid desktop id: %w", err)
	}

	s := &Server{
		exec:             exec,
		admission:        admission,
		logger:           logger,
		auth:             auth,
		authScheme:       cfg.AuthScheme,
		authorizer:       authorizer,
		maxBodyBytes:     cfg.MaxBodyBytes,
		maxBatchCommands: cfg.MaxBatchCommands,
		maxTextBytes:     cfg.MaxTextBytes,
		commandTimeout:   cfg.CommandTimeout,
		enableV1:         cfg.EnableV1,
		slots:            make(chan struct{}, cfg.MaxConcurrentRequests),
	}
	s.mux = http.NewServeMux()
	if cfg.EnableV1 {
		s.mux.Handle("/v1/rb", s.commandPipeline(http.HandlerFunc(s.commandHandler)))
		s.mux.Handle("/v1/rb/batch", s.commandPipeline(http.HandlerFunc(s.batchHandler)))
	}
	s.mux.Handle("/v2/commands", s.commandPipeline(http.HandlerFunc(s.v2CommandHandler)))
	s.mux.Handle("/v2/commands/batch", s.commandPipeline(http.HandlerFunc(s.v2BatchHandler)))
	s.mux.Handle("/v2/geometry", s.commandPipeline(http.HandlerFunc(s.geometryHandler)))
	s.mux.Handle("/v2/sessions", s.commandPipeline(http.HandlerFunc(s.createSessionHandler)))
	s.mux.Handle("/v2/sessions/{lease_id}", s.commandPipeline(http.HandlerFunc(s.sessionHandler)))
	s.mux.Handle("/v2/sessions/{lease_id}/lease", s.commandPipeline(http.HandlerFunc(s.renewSessionHandler)))
	s.mux.Handle("/v2/capabilities", s.commandPipeline(http.HandlerFunc(s.capabilitiesHandler)))
	s.mux.Handle("/v2/requests/{request_id}", s.commandPipeline(http.HandlerFunc(s.requestOutcomeHandler)))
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

// Ready reports the executor's readiness state.
func (s *Server) Ready() bool {
	return s.exec.Ready()
}

// BeginShutdown stops executor admission and cancels waiting jobs.
func (s *Server) BeginShutdown() {
	s.exec.BeginShutdown()
}

// Wait waits for native execution to quiesce.
func (s *Server) Wait(ctx context.Context) error {
	return s.exec.Wait(ctx)
}

// Cleanup delegates to the executor after native quiescence.
func (s *Server) Cleanup(ctx context.Context) error {
	return s.exec.Cleanup(ctx)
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
	if !s.exec.Ready() && strings.TrimSpace(r.Header.Get(api.RequestIDHeader)) == "" {
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
		return false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.writeError(w, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed, "method not allowed")
		return false
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		s.writeError(w, http.StatusUnsupportedMediaType, api.ErrorUnsupportedMediaType, "unsupported media type")
		return false
	}
	if r.ContentLength > s.maxBodyBytes {
		s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	return true
}

func isJSONContentType(value string) bool {
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		return false
	}
	if charset, ok := params["charset"]; ok && !strings.EqualFold(charset, "utf-8") {
		return false
	}
	return true
}

func (s *Server) commandHandler(w http.ResponseWriter, r *http.Request) {
	s.handleCommand(w, r, false)
}

func (s *Server) v2CommandHandler(w http.ResponseWriter, r *http.Request) {
	s.handleCommand(w, r, true)
}

func (s *Server) handleCommand(w http.ResponseWriter, r *http.Request, v2 bool) {
	if !s.beginCommandRequest(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.commandTimeout)
	defer cancel()

	cmd, err := api.DecodeCommand(r.Body)
	if err != nil {
		if isBodyTooLarge(err) {
			s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
			return
		}
		s.logger.Debug("invalid command body", "error_class", "invalid_json")
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return
	}
	if !v2 {
		cmd.ClearTarget()
		if cmd.Action == api.ActionClick || cmd.Action == api.ActionRightClick {
			cmd.X = 0
			cmd.Y = 0
		}
	}
	if err := cmd.ValidateWithLimits(api.Limits{MaxTextBytes: s.maxTextBytes, PrintableASCII: true}); err != nil {
		if errors.Is(err, api.ErrUnknownAction) {
			s.logger.Debug("invalid command action", "error_class", "invalid_action")
			s.writeError(w, http.StatusBadRequest, api.ErrorInvalidAction, "unknown action")
			return
		}
		s.logger.Debug("invalid command parameter", "error_class", "invalid_parameter")
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return
	}

	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	authorizationErr := s.authorizer.AuthorizeActions(principal, cmd.Action)
	if authorizationErr != nil {
		s.logger.Warn("command forbidden", "principal", principal.ID, "action", string(cmd.Action), "error_class", "forbidden")
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}

	leaseID, ok := s.requireLease(w, r)
	if !ok {
		return
	}
	kind := api.RequestKindSingle
	if v2 {
		kind = api.RequestKindV2Single
	}
	meta, ok := s.requestMeta(w, r, kind)
	if !ok {
		return
	}
	outcome, err := s.exec.SubmitLeaseRequest(ctx, []api.Command{cmd}, principal.ID, leaseID, meta)
	if err != nil {
		s.writeSubmitError(w, err)
		return
	}
	s.writeSingleOutcome(w, principal.ID, string(cmd.Action), outcome)
}

func (s *Server) writeSingleOutcome(w http.ResponseWriter, principalID, action string, outcome executor.Outcome) {
	switch outcome.Status {
	case executor.StatusCompleted:
		s.writeJSON(w, http.StatusOK, api.Result{Status: api.StatusOK})
	case executor.StatusFailed:
		s.logger.Error("command execution failed", "principal", principalID, "action", action, "error_class", "execution_failed")
		s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
	case executor.StatusTimeout:
		s.logger.Warn("command execution timeout", "principal", principalID, "action", action, "effect", string(outcome.Effect))
		s.writeError(w, http.StatusGatewayTimeout, api.ErrorExecutionTimeout, "execution timeout")
	case executor.StatusCancelled:
		s.logger.Warn("command execution cancelled", "principal", principalID, "action", action, "effect", string(outcome.Effect))
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "command cancelled")
	case executor.StatusUnavailable:
		s.logger.Warn("command execution unavailable", "principal", principalID, "action", action)
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	default:
		s.logger.Error("command execution failed", "principal", principalID, "action", action, "error_class", "unknown_outcome")
		s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
	}
}

func (s *Server) writeSubmitError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, executor.ErrQueueFull):
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	case errors.Is(err, executor.ErrShuttingDown), errors.Is(err, executor.ErrUnavailable):
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	case errors.Is(err, executor.ErrLeaseRequired), errors.Is(err, executor.ErrLeaseNotFound):
		s.writeError(w, http.StatusConflict, api.ErrorLeaseRequired, "lease required")
	case errors.Is(err, executor.ErrLeaseExpired):
		s.writeError(w, http.StatusConflict, api.ErrorLeaseExpired, "lease expired")
	case errors.Is(err, executor.ErrRequestConflict):
		s.writeError(w, http.StatusConflict, api.ErrorRequestIDConflict, "request id already used for a different request")
	case errors.Is(err, api.ErrInvalidRequestID):
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequestID, "invalid request id")
	case errors.Is(err, executor.ErrOutcomeCapacity):
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		s.writeError(w, http.StatusGatewayTimeout, api.ErrorExecutionTimeout, "execution timeout")
	default:
		s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
	}
}

func (s *Server) batchHandler(w http.ResponseWriter, r *http.Request) {
	s.handleBatch(w, r, false)
}

func (s *Server) v2BatchHandler(w http.ResponseWriter, r *http.Request) {
	s.handleBatch(w, r, true)
}

func (s *Server) handleBatch(w http.ResponseWriter, r *http.Request, v2 bool) {
	if !s.beginCommandRequest(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.commandTimeout)
	defer cancel()

	batch, err := api.DecodeBatch(r.Body)
	if err != nil {
		if isBodyTooLarge(err) {
			s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
			return
		}
		s.logger.Debug("invalid batch body", "error_class", "invalid_json")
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
	if !v2 {
		for i := range batch.Commands {
			batch.Commands[i].ClearTarget()
			if batch.Commands[i].Action == api.ActionClick || batch.Commands[i].Action == api.ActionRightClick {
				batch.Commands[i].X = 0
				batch.Commands[i].Y = 0
			}
		}
	}
	if err := batch.ValidateWithLimits(api.Limits{MaxTextBytes: s.maxTextBytes, PrintableASCII: true}); err != nil {
		if errors.Is(err, api.ErrUnknownAction) {
			s.logger.Debug("invalid batch action", "error_class", "invalid_action")
			s.writeError(w, http.StatusBadRequest, api.ErrorInvalidAction, "unknown action")
			return
		}
		s.logger.Debug("invalid batch parameter", "error_class", "invalid_parameter")
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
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
		s.logger.Warn("batch forbidden", "principal", principal.ID, "commands", len(batch.Commands), "error_class", "forbidden")
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}

	leaseID, ok := s.requireLease(w, r)
	if !ok {
		return
	}
	kind := api.RequestKindBatch
	if v2 {
		kind = api.RequestKindV2Batch
	}
	meta, ok := s.requestMeta(w, r, kind)
	if !ok {
		return
	}
	outcome, err := s.exec.SubmitLeaseRequest(ctx, batch.Commands, principal.ID, leaseID, meta)
	if err != nil {
		s.writeSubmitError(w, err)
		return
	}
	s.writeBatchOutcome(w, principal.ID, batch.Commands, outcome)
}

func (s *Server) writeBatchOutcome(w http.ResponseWriter, principalID string, commands []api.Command, outcome executor.Outcome) {
	switch outcome.Status {
	case executor.StatusCompleted:
		results := make([]api.BatchCommandResult, len(commands))
		for i := range commands {
			results[i] = api.BatchCommandResult{Index: i, Status: api.StatusOK}
		}
		s.writeJSON(w, http.StatusOK, api.BatchResult{Status: api.StatusOK, Results: results})
	case executor.StatusFailed:
		failedIndex := outcome.FailedIndex
		if failedIndex < 0 || failedIndex >= len(commands) {
			s.logger.Error("batch execution failed", "principal", principalID, "error_class", "invalid_outcome")
			s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
			return
		}
		s.logger.Error("batch command failed", "principal", principalID, "index", failedIndex, "action", string(commands[failedIndex].Action), "error_class", "execution_failed")
		results := make([]api.BatchCommandResult, 0, len(commands))
		for i := range commands {
			switch {
			case i < failedIndex:
				results = append(results, api.BatchCommandResult{Index: i, Status: api.StatusOK})
			case i == failedIndex:
				results = append(results, api.BatchCommandResult{
					Index:  i,
					Status: api.StatusFailed,
					Error:  &api.ErrorDetail{Code: api.ErrorInternal, Message: "internal error"},
				})
			default:
				results = append(results, api.BatchCommandResult{Index: i, Status: api.StatusSkipped})
			}
		}
		s.writeJSON(w, http.StatusOK, api.BatchResult{Status: api.StatusFailed, Results: results})
	case executor.StatusTimeout:
		s.logger.Warn("batch execution timeout", "principal", principalID, "effect", string(outcome.Effect))
		s.writeError(w, http.StatusGatewayTimeout, api.ErrorExecutionTimeout, "execution timeout")
	case executor.StatusCancelled:
		s.logger.Warn("batch execution cancelled", "principal", principalID, "effect", string(outcome.Effect))
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "command cancelled")
	case executor.StatusUnavailable:
		s.logger.Warn("batch execution unavailable", "principal", principalID)
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	default:
		s.logger.Error("batch execution failed", "principal", principalID, "error_class", "unknown_outcome")
		s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
	}
}

func (s *Server) requireLease(w http.ResponseWriter, r *http.Request) (string, bool) {
	leaseID := strings.TrimSpace(r.Header.Get(api.LeaseHeader))
	if leaseID == "" {
		s.writeError(w, http.StatusConflict, api.ErrorLeaseRequired, "lease required")
		return "", false
	}
	if len(leaseID) > 128 {
		s.writeError(w, http.StatusConflict, api.ErrorLeaseRequired, "lease required")
		return "", false
	}
	for _, ch := range leaseID {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '.' || ch == '_' || ch == '-') {
			s.writeError(w, http.StatusConflict, api.ErrorLeaseRequired, "lease required")
			return "", false
		}
	}
	return leaseID, true
}

func (s *Server) requireLeaseManage(w http.ResponseWriter, r *http.Request) (security.Principal, bool) {
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return security.Principal{}, false
	}
	if err := s.authorizer.Authorize(principal, security.ScopeLeaseManage); err != nil {
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return security.Principal{}, false
	}
	return principal, true
}

func (s *Server) createSessionHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodPost) {
		return
	}
	principal, ok := s.requireLeaseManage(w, r)
	if !ok {
		return
	}
	if !s.requireEmptyJSON(w, r) {
		return
	}

	lease, err := s.exec.AcquireLease(principal.ID)
	if err != nil {
		s.writeLeaseError(w, err)
		return
	}
	s.writeLease(w, http.StatusCreated, lease)
}

func (s *Server) renewSessionHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodPut) {
		return
	}
	principal, ok := s.requireLeaseManage(w, r)
	if !ok {
		return
	}
	if !s.requireEmptyJSON(w, r) {
		return
	}
	lease, err := s.exec.RenewLease(principal.ID, r.PathValue("lease_id"))
	if err != nil {
		s.writeLeaseError(w, err)
		return
	}
	s.writeLease(w, http.StatusOK, lease)
}

func (s *Server) releaseSessionHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodDelete) {
		return
	}
	principal, ok := s.requireLeaseManage(w, r)
	if !ok {
		return
	}
	if !s.requireEmptyJSON(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.commandTimeout)
	defer cancel()
	lease, err := s.exec.ReleaseLease(ctx, principal.ID, r.PathValue("lease_id"))
	if err != nil {
		s.writeLeaseError(w, err)
		return
	}
	s.writeLease(w, http.StatusOK, lease)
}

func (s *Server) sessionHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.sessionStatusHandler(w, r)
	case http.MethodDelete:
		s.releaseSessionHandler(w, r)
	default:
		w.Header().Set("Allow", "GET, DELETE")
		s.writeError(w, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) sessionStatusHandler(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireLeaseManage(w, r)
	if !ok {
		return
	}
	lease, err := s.exec.LeaseStatus(principal.ID, r.PathValue("lease_id"))
	if err != nil {
		s.writeLeaseError(w, err)
		return
	}
	s.writeLease(w, http.StatusOK, lease)
}

func (s *Server) capabilitiesHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	if err := s.authorizer.Authorize(principal, security.ScopeDesktopRead); err != nil {
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}
	versions := []string{"v2"}
	if s.enableV1 {
		versions = append(versions, "v1")
	}
	s.writeJSON(w, http.StatusOK, api.Capabilities{
		InstanceID:      s.exec.InstanceID(),
		DesktopID:       s.exec.DesktopID(),
		APIVersions:     versions,
		Actions:         []string{"moveMouse", "click", "right_click", "type", "keyTap"},
		PrintableASCII:  true,
		LeaseManagement: true,
		Idempotency:     true,
		TargetedClick:   true,
		LiveGeometry:    true,
	})
}

func (s *Server) requestMeta(w http.ResponseWriter, r *http.Request, kind string) (executor.RequestMeta, bool) {
	requestID := strings.TrimSpace(r.Header.Get(api.RequestIDHeader))
	if requestID == "" {
		return executor.RequestMeta{}, true
	}
	if err := api.ValidateRequestID(requestID); err != nil {
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequestID, "invalid request id")
		return executor.RequestMeta{}, false
	}
	return executor.RequestMeta{ID: requestID, Kind: kind}, true
}

func (s *Server) requestOutcomeHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	if err := s.authorizer.Authorize(principal, security.ScopeDesktopRead); err != nil {
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}
	requestID := r.PathValue("request_id")
	if err := api.ValidateRequestID(requestID); err != nil {
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequestID, "invalid request id")
		return
	}
	record, found := s.exec.RequestOutcome(principal.ID, requestID)
	if !found {
		s.writeError(w, http.StatusNotFound, api.ErrorNotFound, "not found")
		return
	}
	if !record.Terminal {
		w.Header().Set("Retry-After", "1")
		s.writeJSON(w, http.StatusAccepted, api.RequestOutcome{
			RequestID:   requestID,
			Status:      api.StatusInProgress,
			FailedIndex: -1,
		})
		return
	}
	s.writeJSON(w, http.StatusOK, api.RequestOutcome{
		RequestID:   requestID,
		Status:      string(record.Outcome.Status),
		Effect:      string(record.Outcome.Effect),
		Completed:   record.Outcome.Completed,
		Total:       record.Outcome.Total,
		FailedIndex: record.Outcome.FailedIndex,
	})
}

func (s *Server) geometryHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	if err := s.authorizer.Authorize(principal, security.ScopeDesktopRead); err != nil {
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}
	info, err := s.exec.Geometry(r.Context())
	if err != nil {
		s.writeGeometryError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, api.DesktopGeometry{
		DesktopID:  s.exec.DesktopID(),
		InstanceID: s.exec.InstanceID(),
		DisplayBounds: api.Rect{
			X:      info.DisplayBounds.X,
			Y:      info.DisplayBounds.Y,
			Width:  info.DisplayBounds.Width,
			Height: info.DisplayBounds.Height,
		},
		GeometryGeneration: info.GeometryGeneration,
	})
}

func (s *Server) writeGeometryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, executor.ErrQueueFull):
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	case errors.Is(err, executor.ErrExecutionTimeout), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		s.writeError(w, http.StatusGatewayTimeout, api.ErrorExecutionTimeout, "execution timeout")
	case errors.Is(err, executor.ErrUnavailable), errors.Is(err, executor.ErrShuttingDown):
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	default:
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	}
}

func (s *Server) requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	s.writeError(w, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed, "method not allowed")
	return false
}

func (s *Server) requireEmptyJSON(w http.ResponseWriter, r *http.Request) bool {
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		s.writeError(w, http.StatusUnsupportedMediaType, api.ErrorUnsupportedMediaType, "unsupported media type")
		return false
	}
	if r.ContentLength > s.maxBodyBytes {
		s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
		return false
	}
	body := http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	var empty *struct{}
	if err := decoder.Decode(&empty); err != nil {
		if isBodyTooLarge(err) {
			s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
			return false
		}
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return false
	}
	if empty == nil {
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return false
	}
	return true
}

func (s *Server) writeLease(w http.ResponseWriter, status int, lease executor.Lease) {
	s.writeJSON(w, status, api.LeaseDescriptor{
		LeaseID:    lease.ID,
		DesktopID:  lease.DesktopID,
		InstanceID: lease.InstanceID,
		Generation: lease.Generation,
		State:      string(lease.State),
		ExpiresAt:  lease.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

func (s *Server) writeLeaseError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, executor.ErrLeaseRequired):
		s.writeError(w, http.StatusConflict, api.ErrorLeaseRequired, "lease required")
	case errors.Is(err, executor.ErrLeaseConflict):
		s.writeError(w, http.StatusConflict, api.ErrorLeaseConflict, "lease conflict")
	case errors.Is(err, executor.ErrLeaseExpired):
		s.writeError(w, http.StatusConflict, api.ErrorLeaseExpired, "lease expired")
	case errors.Is(err, executor.ErrLeaseNotFound):
		s.writeError(w, http.StatusNotFound, api.ErrorNotFound, "not found")
	case errors.Is(err, executor.ErrLeaseReleaseUnconfirmed):
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "release not confirmed")
	case errors.Is(err, executor.ErrUnavailable), errors.Is(err, executor.ErrShuttingDown):
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	default:
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	}
}

func isBodyTooLarge(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr)
}
