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
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

// Admission bounds command traffic. The pre-authentication stage keys by
// connection source; the other stages apply only to authenticated requests.
type Admission interface {
	AllowPreAuth(source string) bool
	ReserveWork(principalID string, work int) (commit func(), cancel func(), allowed bool, stage string)
	AllowControl(principalID string) bool
	AllowMetrics(principalID string) bool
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
	GeometryWithCharge(context.Context, executor.WorkCharger) (desktop.Info, error)
	FocusObservationSupported() bool
	FocusGuardSupported() bool
	ObserveFocus(context.Context) (executor.FocusSnapshot, error)
	ObserveFocusWithCharge(context.Context, executor.WorkCharger) (executor.FocusSnapshot, error)
	SubmitLeaseRequest(context.Context, []api.Command, string, string, executor.RequestMeta) (executor.Outcome, error)
	SubmitLeaseRequestWithCharge(context.Context, []api.Command, string, string, executor.RequestMeta, executor.WorkCharger) (executor.Outcome, error)
	RequestOutcome(string, string) (executor.RequestOutcome, bool)
	MetricsSnapshot() metrics.Snapshot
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
	MaxScrollMagnitude    int
	CommandTimeout        time.Duration
	AuthScheme            string
	EnableV1              bool
	EnableMetrics         bool
	TCPStats              func() metrics.TCPStats
}

const metricsConcurrencyLimit = 2

// Server owns the legacy HTTP routes, the injected desktop backend, the
// admission stages and the structured logger.
type Server struct {
	exec               Execution
	admission          Admission
	logger             *slog.Logger
	auth               security.Authenticator
	authScheme         string
	authorizer         *authz.Authorizer
	maxBodyBytes       int64
	maxBatchCommands   int
	maxTextBytes       int
	maxScrollMagnitude int
	commandTimeout     time.Duration
	enableV1           bool
	enableMetrics      bool
	tcpStats           func() metrics.TCPStats
	httpMetrics        *metrics.ServerCollector
	slots              chan struct{}
	controlSlots       chan struct{}
	metricsSlots       chan struct{}
	mux                *http.ServeMux
	handler            http.Handler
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
	if cfg.MaxScrollMagnitude < 1 || cfg.MaxScrollMagnitude > api.MaxScrollMagnitudeHardLimit {
		return nil, fmt.Errorf("max scroll magnitude must be between 1 and %d", api.MaxScrollMagnitudeHardLimit)
	}
	if cfg.CommandTimeout <= 0 {
		return nil, fmt.Errorf("command timeout must be positive")
	}
	authorizer, err := authz.New(cfg.DesktopID)
	if err != nil {
		return nil, fmt.Errorf("invalid desktop id: %w", err)
	}

	s := &Server{
		exec:               exec,
		admission:          admission,
		logger:             logger,
		auth:               auth,
		authScheme:         cfg.AuthScheme,
		authorizer:         authorizer,
		maxBodyBytes:       cfg.MaxBodyBytes,
		maxBatchCommands:   cfg.MaxBatchCommands,
		maxTextBytes:       cfg.MaxTextBytes,
		maxScrollMagnitude: cfg.MaxScrollMagnitude,
		commandTimeout:     cfg.CommandTimeout,
		enableV1:           cfg.EnableV1,
		enableMetrics:      cfg.EnableMetrics,
		tcpStats:           cfg.TCPStats,
		httpMetrics:        metrics.NewServerCollector(cfg.MaxConcurrentRequests, cfg.MaxConcurrentRequests, metricsConcurrencyLimit),
		slots:              make(chan struct{}, cfg.MaxConcurrentRequests),
		controlSlots:       make(chan struct{}, cfg.MaxConcurrentRequests),
		metricsSlots:       make(chan struct{}, metricsConcurrencyLimit),
	}
	s.mux = http.NewServeMux()
	if cfg.EnableV1 {
		s.mux.Handle("/v1/rb", s.commandPipeline(http.HandlerFunc(s.commandHandler)))
		s.mux.Handle("/v1/rb/batch", s.commandPipeline(http.HandlerFunc(s.batchHandler)))
	}
	s.mux.Handle("/v2/commands", s.commandPipeline(http.HandlerFunc(s.v2CommandHandler)))
	s.mux.Handle("/v2/commands/batch", s.commandPipeline(http.HandlerFunc(s.v2BatchHandler)))
	s.mux.Handle("/v2/geometry", s.commandPipeline(http.HandlerFunc(s.geometryHandler)))
	s.mux.Handle("/v2/focus", s.commandPipeline(http.HandlerFunc(s.focusHandler)))
	s.mux.Handle("/v2/sessions", s.controlPipeline(http.HandlerFunc(s.createSessionHandler)))
	s.mux.Handle("/v2/sessions/{lease_id}", s.controlPipeline(http.HandlerFunc(s.sessionHandler)))
	s.mux.Handle("/v2/sessions/{lease_id}/lease", s.controlPipeline(http.HandlerFunc(s.renewSessionHandler)))
	s.mux.Handle("/v2/capabilities", s.controlPipeline(http.HandlerFunc(s.capabilitiesHandler)))
	s.mux.Handle("/v2/requests/{request_id}", s.controlPipeline(http.HandlerFunc(s.requestOutcomeHandler)))
	if cfg.EnableMetrics {
		s.mux.Handle("/metrics", s.metricsPipeline(http.HandlerFunc(s.metricsHandler)))
	}
	s.mux.HandleFunc("/healthz", s.healthHandler)
	s.mux.HandleFunc("/readyz", s.readyHandler)
	s.mux.HandleFunc("/", s.notFoundHandler)
	s.handler = securityHeadersMiddleware(s.httpMetricsMiddleware(s.mux))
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
	return s.preAuthLimitMiddleware(s.authMiddleware(s.concurrencyLimitMiddleware(s.slots, metrics.SlotNative, next)))
}

// controlPipeline bounds lease, capability and outcome reconciliation handlers
// independently from native command slots, so recovery remains reachable while
// command concurrency is saturated.
func (s *Server) controlPipeline(next http.Handler) http.Handler {
	return s.preAuthLimitMiddleware(s.authMiddleware(s.concurrencyLimitMiddleware(s.controlSlots, metrics.SlotControl, next)))
}

// metricsPipeline keeps the shared pre-auth and TCP admission stages while
// giving optional scrapes their own small handler-concurrency budget. It does
// not consume native command slots, a lease or a request outcome record.
func (s *Server) metricsPipeline(next http.Handler) http.Handler {
	return s.preAuthLimitMiddleware(s.authMiddleware(s.concurrencyLimitMiddleware(s.metricsSlots, metrics.SlotMetrics, next)))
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
	s.deny(metrics.DenialRequestMethod)
	s.writeError(w, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed, "method not allowed")
	return false
}

func (s *Server) notFoundHandler(w http.ResponseWriter, _ *http.Request) {
	s.deny(metrics.DenialRequestNotFound)
	s.writeError(w, http.StatusNotFound, api.ErrorNotFound, "not found")
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Authorization")) > 1 {
			s.logger.Warn("authentication failed", "source", requestSource(r), "scheme", s.authScheme, "error_class", "duplicate_authorization")
			s.deny(metrics.DenialAuthDuplicateAuthorization)
			if s.authScheme != "" {
				w.Header().Set("WWW-Authenticate", s.authScheme)
			}
			s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
			return
		}
		principal, err := s.auth.Authenticate(r)
		if err != nil {
			s.logger.Warn("authentication failed",
				"source", requestSource(r),
				"scheme", s.authScheme,
				"error_class", "unauthenticated")
			s.deny(metrics.DenialAuthUnauthenticated)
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
		source := requestSource(r)
		if !s.admission.AllowPreAuth(source) {
			s.deny(metrics.DenialPreAuthRate)
			s.rejectRateLimit(w, "pre_auth", "source", source)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// errWorkDenied marks a native-work admission denial raised from inside the
// executor's admission critical section.
var errWorkDenied = errors.New("work admission denied")

// chargeWork returns an executor charger that reserves the authenticated
// principal and global budgets once the executor has accepted the job shape,
// deduplication state, lease and queue capacity. Nothing after the charge can
// reject the job, so an accepted charge is never leaked.
func (s *Server) chargeWork(principalID string, denialStage *string, deniedWork *int) executor.WorkCharger {
	return func(work int) error {
		if work < 1 {
			work = 1
		}
		commit, _, allowed, stage := s.admission.ReserveWork(principalID, work)
		if !allowed {
			*denialStage = stage
			*deniedWork = work
			return errWorkDenied
		}
		commit()
		return nil
	}
}

// admitControl applies the independent bounded control budget used for lease
// release/renewal/status and outcome reconciliation.
func (s *Server) admitControl(w http.ResponseWriter, r *http.Request) bool {
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return false
	}
	if !s.admission.AllowControl(principal.ID) {
		s.deny(metrics.DenialRateControl)
		s.rejectRateLimit(w, "control", "principal", principal.ID)
		return false
	}
	return true
}

func (s *Server) admitMetrics(w http.ResponseWriter, r *http.Request) bool {
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return false
	}
	if !s.admission.AllowMetrics(principal.ID) {
		s.deny(metrics.DenialRateMetrics)
		s.rejectRateLimit(w, "metrics", "principal", principal.ID)
		return false
	}
	return true
}

// concurrencyLimitMiddleware bounds handlers that are in flight on one budget.
// A request that cannot acquire a slot is shed immediately instead of queueing.
func (s *Server) concurrencyLimitMiddleware(slots chan struct{}, scope metrics.SlotScope, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			s.httpMetrics.SlotAcquired(scope)
			defer func() {
				s.httpMetrics.SlotReleased(scope)
				<-slots
			}()
			next.ServeHTTP(w, r)
		default:
			scopeName := "native"
			denial := metrics.DenialConcurrencyNative
			switch scope {
			case metrics.SlotControl:
				scopeName = "control"
				denial = metrics.DenialConcurrencyControl
			case metrics.SlotMetrics:
				scopeName = "metrics"
				denial = metrics.DenialConcurrencyMetrics
			}
			s.logger.Debug("concurrent request limit reached", "scope", scopeName)
			s.deny(denial)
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

func (s *Server) writeErrorWithOutcome(w http.ResponseWriter, status int, code api.ErrorCode, message string, outcome *api.ExecutionOutcome) {
	s.writeJSON(w, status, api.ErrorResponse{Error: api.ErrorDetail{Code: code, Message: message}, Outcome: outcome})
}

func (s *Server) rejectRateLimit(w http.ResponseWriter, scope string, attrs ...any) {
	args := make([]any, 0, 2+len(attrs))
	args = append(args, "scope", scope)
	args = append(args, attrs...)
	if scope == "pre_auth" {
		s.logger.Debug("rate limit exceeded", args...)
	} else {
		s.logger.Warn("rate limit exceeded", args...)
	}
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
		s.deny(metrics.DenialStateShutdownOrFault)
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
		return false
	}
	if r.Method != http.MethodPost {
		s.deny(metrics.DenialRequestMethod)
		w.Header().Set("Allow", http.MethodPost)
		s.writeError(w, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed, "method not allowed")
		return false
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		s.deny(metrics.DenialRequestMediaType)
		s.writeError(w, http.StatusUnsupportedMediaType, api.ErrorUnsupportedMediaType, "unsupported media type")
		return false
	}
	if r.ContentLength > s.maxBodyBytes {
		s.deny(metrics.DenialRequestBodyTooLarge)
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
			s.deny(metrics.DenialRequestBodyTooLarge)
			s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
			return
		}
		s.deny(metrics.DenialRequestInvalidRequest)
		s.logger.Debug("invalid command body", "error_class", "invalid_json")
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return
	}
	if !v2 && (cmd.ExpectedGeneration != nil || cmd.HasExpectedFocus()) {
		s.deny(metrics.DenialRequestInvalidRequest)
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
	var validationErr error
	limits := api.Limits{MaxTextBytes: s.maxTextBytes, PrintableASCII: true, MaxScrollMagnitude: s.maxScrollMagnitude}
	if v2 {
		validationErr = cmd.ValidateV2WithLimits(limits)
	} else {
		validationErr = cmd.ValidateWithLimits(limits)
	}
	if err := validationErr; err != nil {
		if errors.Is(err, api.ErrUnknownAction) {
			s.deny(metrics.DenialRequestInvalidAction)
			s.logger.Debug("invalid command action", "error_class", "invalid_action")
			s.writeError(w, http.StatusBadRequest, api.ErrorInvalidAction, "unknown action")
			return
		}
		if errors.Is(err, api.ErrGeometryRequired) {
			s.deny(metrics.DenialRequestGeometryGenerationRequired)
			s.writeError(w, http.StatusBadRequest, api.ErrorGeometryRequired, "expected geometry generation required")
			return
		}
		s.deny(metrics.DenialRequestInvalidRequest)
		s.logger.Debug("invalid command parameter", "error_class", "invalid_parameter")
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return
	}
	if v2 && cmd.HasExpectedFocus() && !s.exec.FocusGuardSupported() {
		s.deny(metrics.DenialRequestUnsupported)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "focus guard unsupported")
		return
	}

	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	authorizationErr := s.authorizer.AuthorizeActions(principal, cmd.Action)
	if authorizationErr != nil {
		s.deny(metrics.DenialAuthzForbidden)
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
	var deniedStage string
	deniedWork := 0
	outcome, err := s.exec.SubmitLeaseRequestWithCharge(ctx, []api.Command{cmd}, principal.ID, leaseID, meta, s.chargeWork(principal.ID, &deniedStage, &deniedWork))
	if err != nil {
		if errors.Is(err, errWorkDenied) {
			s.recordWorkRateDenial(deniedStage)
			s.rejectRateLimit(w, deniedStage, "principal", principal.ID, "work", deniedWork)
			return
		}
		s.writeSubmitError(w, principal.ID, meta.ID, err)
		return
	}
	s.writeSingleOutcome(w, principal.ID, string(cmd.Action), meta.ID, v2, outcome)
}

func (s *Server) writeSingleOutcome(w http.ResponseWriter, principalID, action, requestID string, v2 bool, outcome executor.Outcome) {
	if v2 {
		typed := apiOutcome(outcome)
		switch outcome.Status {
		case executor.StatusCompleted:
			s.logger.Debug("command completed", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "replayed", outcome.Replayed)
			s.writeJSON(w, http.StatusOK, api.Result{Status: api.StatusOK, Outcome: typed})
		case executor.StatusFailed:
			code := outcomeErrorCode(outcome)
			status := http.StatusInternalServerError
			switch code {
			case api.ErrorStaleGeometry, api.ErrorStaleFocus, api.ErrorLeaseExpired:
				status = http.StatusConflict
			case api.ErrorInvalidRequest:
				status = http.StatusBadRequest
			case api.ErrorUnavailable:
				status = http.StatusServiceUnavailable
			}
			s.logger.Error("command execution failed", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed, "error_class", string(code))
			s.writeErrorWithOutcome(w, status, code, "internal error", typed)
		case executor.StatusTimeout:
			s.logger.Warn("command execution timeout", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed)
			s.writeErrorWithOutcome(w, http.StatusGatewayTimeout, api.ErrorExecutionTimeout, "execution timeout", typed)
		case executor.StatusCancelled:
			s.logger.Warn("command execution cancelled", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed)
			s.writeErrorWithOutcome(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "command cancelled", typed)
		case executor.StatusUnavailable:
			s.logger.Warn("command execution unavailable", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed)
			s.writeErrorWithOutcome(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable", typed)
		default:
			s.logger.Error("command execution failed", "principal", principalID, "action", action, "request_id", requestID, "replayed", outcome.Replayed, "error_class", "unknown_outcome")
			s.writeErrorWithOutcome(w, http.StatusInternalServerError, api.ErrorInternal, "internal error", typed)
		}
		return
	}
	switch outcome.Status {
	case executor.StatusCompleted:
		s.logger.Debug("command completed", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "replayed", outcome.Replayed)
		s.writeJSON(w, http.StatusOK, api.Result{Status: api.StatusOK})
	case executor.StatusFailed:
		s.logger.Error("command execution failed", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed, "error_class", "execution_failed")
		s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
	case executor.StatusTimeout:
		s.logger.Warn("command execution timeout", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed)
		s.writeError(w, http.StatusGatewayTimeout, api.ErrorExecutionTimeout, "execution timeout")
	case executor.StatusCancelled:
		s.logger.Warn("command execution cancelled", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed)
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "command cancelled")
	case executor.StatusUnavailable:
		s.logger.Warn("command execution unavailable", "principal", principalID, "action", action, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed)
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	default:
		s.logger.Error("command execution failed", "principal", principalID, "action", action, "request_id", requestID, "replayed", outcome.Replayed, "error_class", "unknown_outcome")
		s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
	}
}

func (s *Server) writeSubmitError(w http.ResponseWriter, principalID, requestID string, err error) {
	s.recordSubmissionDenial(err)
	if errors.Is(err, executor.ErrRequestConflict) {
		s.logger.Warn("request id conflict", "principal", principalID, "request_id", requestID, "error_class", "request_id_conflict")
	} else {
		s.logger.Debug("command submission rejected", "principal", principalID, "request_id", requestID, "error_class", submissionErrorClass(err))
	}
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

func submissionErrorClass(err error) string {
	switch {
	case errors.Is(err, executor.ErrQueueFull):
		return "queue_full"
	case errors.Is(err, executor.ErrShuttingDown):
		return "shutting_down"
	case errors.Is(err, executor.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, executor.ErrLeaseRequired), errors.Is(err, executor.ErrLeaseNotFound):
		return "lease_required"
	case errors.Is(err, executor.ErrLeaseExpired):
		return "lease_expired"
	case errors.Is(err, executor.ErrOutcomeCapacity):
		return "outcome_capacity"
	case errors.Is(err, api.ErrInvalidRequestID):
		return "invalid_request_id"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	default:
		return "internal"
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
			s.deny(metrics.DenialRequestBodyTooLarge)
			s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
			return
		}
		s.deny(metrics.DenialRequestInvalidRequest)
		s.logger.Debug("invalid batch body", "error_class", "invalid_json")
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return
	}
	if len(batch.Commands) == 0 {
		s.deny(metrics.DenialRequestInvalidRequest)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "batch must contain at least one command")
		return
	}
	if len(batch.Commands) > s.maxBatchCommands {
		s.deny(metrics.DenialRequestInvalidRequest)
		s.logger.Debug("batch too large", "commands", len(batch.Commands), "limit", s.maxBatchCommands)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "batch too large")
		return
	}
	if !v2 {
		for i := range batch.Commands {
			if batch.Commands[i].ExpectedGeneration != nil || batch.Commands[i].HasExpectedFocus() {
				s.deny(metrics.DenialRequestInvalidRequest)
				s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
				return
			}
			batch.Commands[i].ClearTarget()
			if batch.Commands[i].Action == api.ActionClick || batch.Commands[i].Action == api.ActionRightClick {
				batch.Commands[i].X = 0
				batch.Commands[i].Y = 0
			}
		}
	}
	var validationErr error
	limits := api.Limits{MaxTextBytes: s.maxTextBytes, PrintableASCII: true, MaxScrollMagnitude: s.maxScrollMagnitude}
	if v2 {
		validationErr = batch.ValidateV2WithLimits(limits)
	} else {
		validationErr = batch.ValidateWithLimits(limits)
	}
	if err := validationErr; err != nil {
		if errors.Is(err, api.ErrUnknownAction) {
			s.deny(metrics.DenialRequestInvalidAction)
			s.logger.Debug("invalid batch action", "error_class", "invalid_action")
			s.writeError(w, http.StatusBadRequest, api.ErrorInvalidAction, "unknown action")
			return
		}
		if errors.Is(err, api.ErrGeometryRequired) {
			s.deny(metrics.DenialRequestGeometryGenerationRequired)
			s.writeError(w, http.StatusBadRequest, api.ErrorGeometryRequired, "expected geometry generation required")
			return
		}
		s.deny(metrics.DenialRequestInvalidRequest)
		s.logger.Debug("invalid batch parameter", "error_class", "invalid_parameter")
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return
	}
	if v2 && !s.exec.FocusGuardSupported() {
		for i := range batch.Commands {
			if batch.Commands[i].HasExpectedFocus() {
				s.deny(metrics.DenialRequestUnsupported)
				s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "focus guard unsupported")
				return
			}
		}
	}

	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	actions := make([]api.Action, len(batch.Commands))
	for i := range batch.Commands {
		actions[i] = batch.Commands[i].Action
	}
	if err := s.authorizer.AuthorizeActions(principal, actions...); err != nil {
		s.deny(metrics.DenialAuthzForbidden)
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
	var deniedStage string
	deniedWork := 0
	outcome, err := s.exec.SubmitLeaseRequestWithCharge(ctx, batch.Commands, principal.ID, leaseID, meta, s.chargeWork(principal.ID, &deniedStage, &deniedWork))
	if err != nil {
		if errors.Is(err, errWorkDenied) {
			s.recordWorkRateDenial(deniedStage)
			s.rejectRateLimit(w, deniedStage, "principal", principal.ID, "work", deniedWork)
			return
		}
		s.writeSubmitError(w, principal.ID, meta.ID, err)
		return
	}
	s.writeBatchOutcome(w, principal.ID, batch.Commands, meta.ID, v2, outcome)
}

func (s *Server) writeBatchOutcome(w http.ResponseWriter, principalID string, commands []api.Command, requestID string, v2 bool, outcome executor.Outcome) {
	typed := apiOutcome(outcome)
	errorStatus := func() {
		if !v2 {
			// V1 keeps its historical error envelope and never exposes the
			// typed execution outcome.
			switch outcome.Status {
			case executor.StatusTimeout:
				s.writeError(w, http.StatusGatewayTimeout, api.ErrorExecutionTimeout, "execution timeout")
			case executor.StatusCancelled:
				s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "command cancelled")
			case executor.StatusUnavailable:
				s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
			default:
				s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
			}
			return
		}
		switch outcome.Status {
		case executor.StatusTimeout:
			s.writeErrorWithOutcome(w, http.StatusGatewayTimeout, api.ErrorExecutionTimeout, "execution timeout", typed)
		case executor.StatusCancelled:
			s.writeErrorWithOutcome(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "command cancelled", typed)
		case executor.StatusUnavailable:
			s.writeErrorWithOutcome(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable", typed)
		default:
			s.writeErrorWithOutcome(w, http.StatusInternalServerError, api.ErrorInternal, "internal error", typed)
		}
	}
	switch outcome.Status {
	case executor.StatusCompleted:
		s.logger.Debug("batch completed", "principal", principalID, "commands", len(commands), "request_id", requestID, "effect", string(outcome.Effect), "replayed", outcome.Replayed)
		results := make([]api.BatchCommandResult, len(commands))
		for i := range commands {
			results[i] = api.BatchCommandResult{Index: i, Status: api.StatusOK}
		}
		s.writeJSON(w, http.StatusOK, api.BatchResult{Status: api.StatusOK, Results: results, Outcome: optionalOutcome(v2, typed)})
	case executor.StatusFailed:
		failedIndex := outcome.FailedIndex
		if failedIndex < 0 || failedIndex >= len(commands) {
			s.logger.Error("batch execution failed", "principal", principalID, "error_class", "invalid_outcome")
			if v2 {
				errorStatus()
				return
			}
			s.writeError(w, http.StatusInternalServerError, api.ErrorInternal, "internal error")
			return
		}
		s.logger.Error("batch command failed", "principal", principalID, "index", failedIndex, "action", string(commands[failedIndex].Action), "request_id", requestID, "completed", outcome.Completed, "total", outcome.Total, "effect", string(outcome.Effect), "replayed", outcome.Replayed, "error_class", "execution_failed")
		code := api.ErrorInternal
		message := "internal error"
		if v2 {
			code = outcomeErrorCode(outcome)
			message = "execution failed"
		}
		results := make([]api.BatchCommandResult, 0, len(commands))
		for i := range commands {
			switch {
			case i < failedIndex:
				results = append(results, api.BatchCommandResult{Index: i, Status: api.StatusOK})
			case i == failedIndex:
				results = append(results, api.BatchCommandResult{
					Index:  i,
					Status: api.StatusFailed,
					Error:  &api.ErrorDetail{Code: code, Message: message},
				})
			default:
				results = append(results, api.BatchCommandResult{Index: i, Status: api.StatusSkipped})
			}
		}
		s.writeJSON(w, http.StatusOK, api.BatchResult{Status: api.StatusFailed, Results: results, Outcome: optionalOutcome(v2, typed)})
	case executor.StatusTimeout:
		s.logger.Warn("batch execution timeout", "principal", principalID, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed)
		errorStatus()
	case executor.StatusCancelled:
		s.logger.Warn("batch execution cancelled", "principal", principalID, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed)
		errorStatus()
	case executor.StatusUnavailable:
		s.logger.Warn("batch execution unavailable", "principal", principalID, "request_id", requestID, "effect", string(outcome.Effect), "completed", outcome.Completed, "total", outcome.Total, "replayed", outcome.Replayed)
		errorStatus()
	default:
		s.logger.Error("batch execution failed", "principal", principalID, "request_id", requestID, "replayed", outcome.Replayed, "error_class", "unknown_outcome")
		errorStatus()
	}
}

func optionalOutcome(v2 bool, outcome *api.ExecutionOutcome) *api.ExecutionOutcome {
	if !v2 {
		return nil
	}
	return outcome
}

func apiOutcome(outcome executor.Outcome) *api.ExecutionOutcome {
	status := api.OutcomeStatus(outcome.Status)
	effect := api.OutcomeEffect(outcome.Effect)
	typed := &api.ExecutionOutcome{
		Status:          status,
		Effect:          effect,
		Completed:       outcome.Completed,
		Total:           outcome.Total,
		FailedIndex:     outcome.FailedIndex,
		RequestID:       outcome.RequestID,
		InstanceID:      outcome.InstanceID,
		LeaseID:         outcome.LeaseID,
		LeaseGeneration: outcome.LeaseGeneration,
	}
	if outcome.Status != executor.StatusCompleted {
		typed.ErrorCode = outcomeErrorCode(outcome)
	}
	return typed
}

func outcomeErrorCode(outcome executor.Outcome) api.ErrorCode {
	switch outcome.Status {
	case executor.StatusTimeout:
		return api.ErrorExecutionTimeout
	case executor.StatusCancelled, executor.StatusUnavailable:
		return api.ErrorUnavailable
	}
	switch {
	case errors.Is(outcome.Err, desktop.ErrStaleGeometry):
		return api.ErrorStaleGeometry
	case errors.Is(outcome.Err, desktop.ErrStaleFocus):
		return api.ErrorStaleFocus
	case errors.Is(outcome.Err, desktop.ErrInvalidInput), errors.Is(outcome.Err, desktop.ErrUnsupported), errors.Is(outcome.Err, api.ErrInvalidParameter):
		return api.ErrorInvalidRequest
	case errors.Is(outcome.Err, executor.ErrLeaseExpired):
		return api.ErrorLeaseExpired
	case errors.Is(outcome.Err, executor.ErrUnavailable):
		return api.ErrorUnavailable
	default:
		return api.ErrorInternal
	}
}

func (s *Server) requireLease(w http.ResponseWriter, r *http.Request) (string, bool) {
	if len(r.Header.Values(api.LeaseHeader)) > 1 {
		s.deny(metrics.DenialLeaseConflict)
		s.writeError(w, http.StatusConflict, api.ErrorLeaseRequired, "lease required")
		return "", false
	}
	leaseID := strings.TrimSpace(r.Header.Get(api.LeaseHeader))
	if leaseID == "" {
		s.deny(metrics.DenialLeaseRequired)
		s.writeError(w, http.StatusConflict, api.ErrorLeaseRequired, "lease required")
		return "", false
	}
	if len(leaseID) > 128 {
		s.deny(metrics.DenialLeaseRequired)
		s.writeError(w, http.StatusConflict, api.ErrorLeaseRequired, "lease required")
		return "", false
	}
	for _, ch := range leaseID {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '.' || ch == '_' || ch == '-') {
			s.deny(metrics.DenialLeaseRequired)
			s.writeError(w, http.StatusConflict, api.ErrorLeaseRequired, "lease required")
			return "", false
		}
	}
	return leaseID, true
}

func (s *Server) requireLeaseManage(w http.ResponseWriter, r *http.Request) (security.Principal, bool) {
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return security.Principal{}, false
	}
	if err := s.authorizer.Authorize(principal, security.ScopeLeaseManage); err != nil {
		s.deny(metrics.DenialAuthzForbidden)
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
	if !s.admitControl(w, r) {
		return
	}

	lease, err := s.exec.AcquireLease(principal.ID)
	if err != nil {
		s.logger.Warn("lease acquisition failed", "principal", principal.ID, "error_class", leaseErrorClass(err))
		s.writeLeaseError(w, err)
		return
	}
	s.logger.Info("lease acquired", "principal", principal.ID, "desktop", lease.DesktopID, "generation", lease.Generation)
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
	if !s.admitControl(w, r) {
		return
	}
	lease, err := s.exec.RenewLease(principal.ID, r.PathValue("lease_id"))
	if err != nil {
		s.logger.Warn("lease renewal failed", "principal", principal.ID, "error_class", leaseErrorClass(err))
		s.writeLeaseError(w, err)
		return
	}
	s.logger.Info("lease renewed", "principal", principal.ID, "desktop", lease.DesktopID, "generation", lease.Generation)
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
	if !s.admitControl(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.commandTimeout)
	defer cancel()
	lease, err := s.exec.ReleaseLease(ctx, principal.ID, r.PathValue("lease_id"))
	if err != nil {
		s.logger.Warn("lease release failed", "principal", principal.ID, "error_class", leaseErrorClass(err))
		s.writeLeaseError(w, err)
		return
	}
	s.logger.Info("lease released", "principal", principal.ID, "desktop", lease.DesktopID, "generation", lease.Generation, "state", string(lease.State))
	s.writeLease(w, http.StatusOK, lease)
}

func (s *Server) sessionHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.sessionStatusHandler(w, r)
	case http.MethodDelete:
		s.releaseSessionHandler(w, r)
	default:
		s.deny(metrics.DenialRequestMethod)
		w.Header().Set("Allow", "GET, DELETE")
		s.writeError(w, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) sessionStatusHandler(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireLeaseManage(w, r)
	if !ok {
		return
	}
	if !s.admitControl(w, r) {
		return
	}
	lease, err := s.exec.LeaseStatus(principal.ID, r.PathValue("lease_id"))
	if err != nil {
		s.logger.Debug("lease status denied", "principal", principal.ID, "error_class", leaseErrorClass(err))
		s.writeLeaseError(w, err)
		return
	}
	s.writeLease(w, http.StatusOK, lease)
}

func (s *Server) metricsHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		s.deny(metrics.DenialRequestInvalidRequest)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request")
		return
	}
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	if err := s.authorizer.Authorize(principal, security.ScopeMetricsRead); err != nil {
		s.deny(metrics.DenialAuthzForbidden)
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}
	if !s.admitMetrics(w, r) {
		return
	}
	snapshot := s.metricsSnapshot()
	payload, err := metrics.Render(snapshot)
	if err != nil {
		s.logger.Error("metrics render failed", "error_class", "render_failed")
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(payload); err != nil {
		s.logger.Debug("metrics write failed", "error_class", "write_failed")
	}
}

func (s *Server) capabilitiesHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	if err := s.authorizer.Authorize(principal, security.ScopeDesktopRead); err != nil {
		s.deny(metrics.DenialAuthzForbidden)
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}
	if !s.admitControl(w, r) {
		return
	}
	versions := []string{"v2"}
	if s.enableV1 {
		versions = append(versions, "v1")
	}
	s.logger.Debug("capabilities read", "principal", principal.ID, "versions", len(versions))
	s.writeJSON(w, http.StatusOK, api.Capabilities{
		InstanceID:         s.exec.InstanceID(),
		DesktopID:          s.exec.DesktopID(),
		APIVersions:        versions,
		Actions:            []string{"moveMouse", "click", "right_click", "scroll", "type", "keyTap"},
		PrintableASCII:     true,
		LeaseManagement:    true,
		Idempotency:        true,
		TargetedClick:      true,
		LiveGeometry:       true,
		ScrollUnit:         api.ScrollUnitWheelDetent,
		MaxScrollMagnitude: s.maxScrollMagnitude,
		FocusObservation:   s.exec.FocusObservationSupported(),
		FocusGuard:         s.exec.FocusGuardSupported(),
	})
}

func (s *Server) requestMeta(w http.ResponseWriter, r *http.Request, kind string) (executor.RequestMeta, bool) {
	if len(r.Header.Values(api.RequestIDHeader)) > 1 {
		s.deny(metrics.DenialRequestInvalidRequestID)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequestID, "invalid request id")
		return executor.RequestMeta{}, false
	}
	requestID := strings.TrimSpace(r.Header.Get(api.RequestIDHeader))
	if requestID == "" {
		return executor.RequestMeta{Kind: kind}, true
	}
	if err := api.ValidateRequestID(requestID); err != nil {
		s.deny(metrics.DenialRequestInvalidRequestID)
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
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	if err := s.authorizer.Authorize(principal, security.ScopeDesktopRead); err != nil {
		s.deny(metrics.DenialAuthzForbidden)
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}
	requestID := r.PathValue("request_id")
	if err := api.ValidateRequestID(requestID); err != nil {
		s.deny(metrics.DenialRequestInvalidRequestID)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequestID, "invalid request id")
		return
	}
	if !s.admitControl(w, r) {
		return
	}
	record, found := s.exec.RequestOutcome(principal.ID, requestID)
	if !found {
		s.deny(metrics.DenialRequestNotFound)
		s.logger.Debug("request outcome not found", "principal", principal.ID, "request_id", requestID)
		s.writeError(w, http.StatusNotFound, api.ErrorNotFound, "not found")
		return
	}
	s.logger.Debug("request outcome read", "principal", principal.ID, "request_id", requestID, "terminal", record.Terminal, "status", string(record.Outcome.Status))
	if !record.Terminal {
		w.Header().Set("Retry-After", "1")
		s.writeJSON(w, http.StatusAccepted, api.RequestOutcome{
			RequestID:       requestID,
			Status:          api.StatusInProgress,
			FailedIndex:     -1,
			InstanceID:      record.InstanceID,
			LeaseID:         record.LeaseID,
			LeaseGeneration: record.LeaseGeneration,
		})
		return
	}
	errorCode := api.ErrorCode("")
	if record.Outcome.Status != executor.StatusCompleted {
		errorCode = outcomeErrorCode(record.Outcome)
	}
	s.writeJSON(w, http.StatusOK, api.RequestOutcome{
		RequestID:       requestID,
		Status:          string(record.Outcome.Status),
		Effect:          string(record.Outcome.Effect),
		Completed:       record.Outcome.Completed,
		Total:           record.Outcome.Total,
		FailedIndex:     record.Outcome.FailedIndex,
		InstanceID:      record.InstanceID,
		LeaseID:         record.LeaseID,
		LeaseGeneration: record.LeaseGeneration,
		ErrorCode:       errorCode,
	})
}

func (s *Server) geometryHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	if err := s.authorizer.Authorize(principal, security.ScopeDesktopRead); err != nil {
		s.deny(metrics.DenialAuthzForbidden)
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}
	var deniedStage string
	deniedWork := 0
	info, err := s.exec.GeometryWithCharge(r.Context(), s.chargeWork(principal.ID, &deniedStage, &deniedWork))
	if errors.Is(err, errWorkDenied) {
		s.recordWorkRateDenial(deniedStage)
		s.rejectRateLimit(w, deniedStage, "principal", principal.ID, "work", deniedWork)
		return
	}
	if err != nil {
		s.writeGeometryError(w, principal.ID, err)
		return
	}
	s.logger.Debug("geometry read", "principal", principal.ID, "width", info.DisplayBounds.Width, "height", info.DisplayBounds.Height, "generation", info.GeometryGeneration)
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

func (s *Server) focusHandler(w http.ResponseWriter, r *http.Request) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		s.deny(metrics.DenialRequestInvalidRequest)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request")
		return
	}
	principal, ok := security.PrincipalFromContext(r.Context())
	if !ok {
		s.deny(metrics.DenialAuthUnauthenticated)
		s.writeError(w, http.StatusUnauthorized, api.ErrorUnauthorized, "unauthorized")
		return
	}
	if err := s.authorizer.Authorize(principal, security.ScopeDesktopRead); err != nil {
		s.deny(metrics.DenialAuthzForbidden)
		s.writeError(w, http.StatusForbidden, api.ErrorForbidden, "forbidden")
		return
	}
	if !s.exec.FocusObservationSupported() {
		s.deny(metrics.DenialRequestUnsupported)
		s.logger.Warn("focus read failed", "principal", principal.ID, "error_class", "unsupported")
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
		return
	}
	var deniedStage string
	deniedWork := 0
	snapshot, err := s.exec.ObserveFocusWithCharge(r.Context(), s.chargeWork(principal.ID, &deniedStage, &deniedWork))
	if errors.Is(err, errWorkDenied) {
		s.recordWorkRateDenial(deniedStage)
		s.rejectRateLimit(w, deniedStage, "principal", principal.ID, "work", deniedWork)
		return
	}
	if err != nil {
		s.writeFocusError(w, principal.ID, err)
		return
	}
	response := api.FocusObservation{
		DesktopID:          s.exec.DesktopID(),
		InstanceID:         s.exec.InstanceID(),
		DisplayBounds:      api.Rect{X: snapshot.Info.DisplayBounds.X, Y: snapshot.Info.DisplayBounds.Y, Width: snapshot.Info.DisplayBounds.Width, Height: snapshot.Info.DisplayBounds.Height},
		GeometryGeneration: snapshot.Info.GeometryGeneration,
		FocusState:         string(snapshot.State),
	}
	switch snapshot.State {
	case desktop.FocusStateKnown:
		if snapshot.Token == "" || snapshot.Bounds.Width <= 0 || snapshot.Bounds.Height <= 0 {
			s.logger.Error("focus read failed", "principal", principal.ID, "error_class", "invalid_observation")
			s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
			return
		}
		token := snapshot.Token
		bounds := api.Rect{X: snapshot.Bounds.X, Y: snapshot.Bounds.Y, Width: snapshot.Bounds.Width, Height: snapshot.Bounds.Height}
		response.FocusToken = &token
		response.FocusedWindowBounds = &bounds
	case desktop.FocusStateNone, desktop.FocusStateUnknown:
	default:
		s.logger.Error("focus read failed", "principal", principal.ID, "error_class", "invalid_observation")
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
		return
	}
	s.logger.Debug("focus read", "principal", principal.ID, "state", string(snapshot.State), "generation", snapshot.Info.GeometryGeneration, "width", snapshot.Bounds.Width, "height", snapshot.Bounds.Height)
	s.writeJSON(w, http.StatusOK, response)
}

func (s *Server) writeFocusError(w http.ResponseWriter, principalID string, err error) {
	s.recordExecutorAdmissionDenial(err)
	s.logger.Warn("focus read failed", "principal", principalID, "error_class", geometryErrorClass(err))
	switch {
	case errors.Is(err, executor.ErrQueueFull):
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	case errors.Is(err, executor.ErrExecutionTimeout), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		s.writeError(w, http.StatusGatewayTimeout, api.ErrorExecutionTimeout, "execution timeout")
	default:
		s.writeError(w, http.StatusServiceUnavailable, api.ErrorUnavailable, "service unavailable")
	}
}

func (s *Server) writeGeometryError(w http.ResponseWriter, principalID string, err error) {
	s.recordExecutorAdmissionDenial(err)
	s.logger.Warn("geometry read failed", "principal", principalID, "error_class", geometryErrorClass(err))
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
	s.deny(metrics.DenialRequestMethod)
	w.Header().Set("Allow", method)
	s.writeError(w, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed, "method not allowed")
	return false
}

func (s *Server) requireEmptyJSON(w http.ResponseWriter, r *http.Request) bool {
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		s.deny(metrics.DenialRequestMediaType)
		s.writeError(w, http.StatusUnsupportedMediaType, api.ErrorUnsupportedMediaType, "unsupported media type")
		return false
	}
	if r.ContentLength > s.maxBodyBytes {
		s.deny(metrics.DenialRequestBodyTooLarge)
		s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
		return false
	}
	body := http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	var empty *struct{}
	if err := decoder.Decode(&empty); err != nil {
		if isBodyTooLarge(err) {
			s.deny(metrics.DenialRequestBodyTooLarge)
			s.writeError(w, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge, "request body too large")
			return false
		}
		s.deny(metrics.DenialRequestInvalidRequest)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return false
	}
	if empty == nil {
		s.deny(metrics.DenialRequestInvalidRequest)
		s.writeError(w, http.StatusBadRequest, api.ErrorInvalidRequest, "invalid request body")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		s.deny(metrics.DenialRequestInvalidRequest)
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

func leaseErrorClass(err error) string {
	switch {
	case errors.Is(err, executor.ErrLeaseRequired):
		return "lease_required"
	case errors.Is(err, executor.ErrLeaseConflict):
		return "lease_conflict"
	case errors.Is(err, executor.ErrLeaseExpired):
		return "lease_expired"
	case errors.Is(err, executor.ErrLeaseNotFound):
		return "not_found"
	case errors.Is(err, executor.ErrLeaseReleaseUnconfirmed):
		return "release_unconfirmed"
	case errors.Is(err, executor.ErrUnavailable), errors.Is(err, executor.ErrShuttingDown):
		return "unavailable"
	default:
		return "internal"
	}
}

func geometryErrorClass(err error) string {
	switch {
	case errors.Is(err, executor.ErrQueueFull):
		return "queue_full"
	case errors.Is(err, executor.ErrExecutionTimeout), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	case errors.Is(err, executor.ErrUnavailable), errors.Is(err, executor.ErrShuttingDown):
		return "unavailable"
	default:
		return "internal"
	}
}

func (s *Server) writeLeaseError(w http.ResponseWriter, err error) {
	s.recordLeaseDenial(err)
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
