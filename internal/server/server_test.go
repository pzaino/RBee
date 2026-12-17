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

package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

const testDesktopID = "test-desktop"

func testServerConfig() Config {
	return Config{
		DesktopID:             testDesktopID,
		MaxBodyBytes:          64 << 10,
		MaxConcurrentRequests: 64,
		MaxBatchCommands:      32,
		MaxTextBytes:          8192,
		MaxScrollMagnitude:    10,
		CommandTimeout:        2 * time.Second,
		AuthScheme:            "Bearer",
		EnableV1:              true,
	}
}

func allowAuthenticator(*http.Request) (security.Principal, error) {
	return security.Principal{ID: "test-principal", Desktops: []string{testDesktopID}, Scopes: []string{security.ScopeInputMouse, security.ScopeInputKeyboard}}, nil
}

func denyAuthenticator(*http.Request) (security.Principal, error) {
	return security.Principal{}, errors.New("synthetic credential failure")
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type fakeAdmission struct {
	mu               sync.Mutex
	preAuthAllowed   bool
	principalAllowed bool
	globalAllowed    bool
	controlAllowed   bool
	metricsAllowed   bool
	preAuthKeys      []string
	principalKeys    []string
	preAuthCalls     int
	principalCalls   int
	globalCalls      int
	workCalls        []int
	metricsCalls     int
	metricsKeys      []string
}

func permissiveAdmission() *fakeAdmission {
	return &fakeAdmission{preAuthAllowed: true, principalAllowed: true, globalAllowed: true, controlAllowed: true, metricsAllowed: true}
}

func (f *fakeAdmission) AllowPreAuth(source string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.preAuthCalls++
	f.preAuthKeys = append(f.preAuthKeys, source)
	return f.preAuthAllowed
}

func (f *fakeAdmission) ReserveWork(principalID string, work int) (func(), func(), bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principalCalls++
	f.principalKeys = append(f.principalKeys, principalID)
	if !f.principalAllowed {
		return nil, nil, false, "principal"
	}
	f.globalCalls++
	f.workCalls = append(f.workCalls, work)
	if !f.globalAllowed {
		return nil, nil, false, "global"
	}
	return func() {}, func() {}, true, ""
}

func (f *fakeAdmission) AllowControl(string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.controlAllowed
}

func (f *fakeAdmission) AllowMetrics(principalID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metricsCalls++
	f.metricsKeys = append(f.metricsKeys, principalID)
	return f.metricsAllowed
}

func (f *fakeAdmission) counts() (preAuth, principal, global int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.preAuthCalls, f.principalCalls, f.globalCalls
}

func (f *fakeAdmission) keys() (preAuth []string, principal []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.preAuthKeys...), append([]string(nil), f.principalKeys...)
}

func (f *fakeAdmission) work() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.workCalls...)
}

func newTestExecutor(t *testing.T, backend *desktopfake.Backend) *executor.Executor {
	t.Helper()
	return newTestExecutorWithConfig(t, backend, 16, 2*time.Second)
}

func newTestExecutorWithConfig(t *testing.T, backend *desktopfake.Backend, queueCapacity int, commandTimeout time.Duration) *executor.Executor {
	t.Helper()

	backend.SetInfo(desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600},
		GeometryGeneration: 1,
	})
	exec, err := executor.New(backend, executor.Config{
		QueueCapacity:      queueCapacity,
		CommandTimeout:     commandTimeout,
		DesktopID:          testDesktopID,
		LeaseDuration:      time.Minute,
		CleanupTimeout:     time.Second,
		OutcomeRetention:   time.Minute,
		OutcomeCapacity:    64,
		MaxScrollMagnitude: 10,
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Probe(ctx); err != nil {
		t.Fatalf("executor.Probe: %v", err)
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanupCancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})
	return exec
}

func newUnprobedExecutor(t *testing.T, backend *desktopfake.Backend) *executor.Executor {
	t.Helper()

	backend.SetInfo(desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600},
		GeometryGeneration: 1,
	})
	exec, err := executor.New(backend, executor.Config{
		QueueCapacity:      16,
		CommandTimeout:     2 * time.Second,
		DesktopID:          testDesktopID,
		LeaseDuration:      time.Minute,
		CleanupTimeout:     time.Second,
		OutcomeRetention:   time.Minute,
		OutcomeCapacity:    64,
		MaxScrollMagnitude: 10,
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanupCancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})
	return exec
}

func inputOperations(backend *desktopfake.Backend) []desktopfake.Operation {
	operations := backend.Operations()
	filtered := make([]desktopfake.Operation, 0, len(operations))
	for _, operation := range operations {
		if operation.Name != desktopfake.OpInfo && operation.Name != desktopfake.OpCleanup {
			filtered = append(filtered, operation)
		}
	}
	return filtered
}

func newTestServer(t *testing.T, backend *desktopfake.Backend, admission Admission) *Server {
	t.Helper()
	return newTestServerWithLoggerAndConfig(t, backend, admission, testLogger(), testServerConfig())
}

func newTestServerWithLogger(t *testing.T, backend *desktopfake.Backend, admission Admission, logger *slog.Logger) *Server {
	t.Helper()
	return newTestServerWithLoggerAndConfig(t, backend, admission, logger, testServerConfig())
}

func newTestServerWithAuth(t *testing.T, backend *desktopfake.Backend, admission Admission, auth security.Authenticator) *Server {
	t.Helper()

	exec := newTestExecutor(t, backend)
	s, err := New(exec, admission, testLogger(), auth, testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func newTestServerWithConfig(t *testing.T, backend *desktopfake.Backend, admission Admission, cfg Config) *Server {
	t.Helper()
	return newTestServerWithLoggerAndConfig(t, backend, admission, testLogger(), cfg)
}

func newTestServerWithLoggerAndConfig(t *testing.T, backend *desktopfake.Backend, admission Admission, logger *slog.Logger, cfg Config) *Server {
	t.Helper()
	return newTestServerWithExecutor(t, newTestExecutor(t, backend), admission, logger, cfg)
}

func newTestServerWithExecutor(t *testing.T, exec Execution, admission Admission, logger *slog.Logger, cfg Config) *Server {
	t.Helper()

	s, err := New(exec, admission, logger, security.AuthenticatorFunc(allowAuthenticator), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

type testLease struct {
	mu      sync.Mutex
	owner   string
	leaseID string
}

var testLeases sync.Map

func testLeaseFor(t *testing.T, s *Server, principalID string) string {
	t.Helper()

	value, _ := testLeases.LoadOrStore(s, &testLease{})
	state := value.(*testLease)
	state.mu.Lock()
	defer state.mu.Unlock()

	if state.owner == principalID && state.leaseID != "" {
		lease, err := s.exec.LeaseStatus(principalID, state.leaseID)
		if err == nil && lease.State == executor.LeaseStateLeased {
			return state.leaseID
		}
	}
	if state.owner != "" && state.leaseID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, _ = s.exec.ReleaseLease(ctx, state.owner, state.leaseID)
		cancel()
	}
	lease, err := s.exec.AcquireLease(principalID)
	if err != nil {
		state.owner = ""
		state.leaseID = ""
		return ""
	}
	state.owner = principalID
	state.leaseID = lease.ID
	return lease.ID
}

func attachTestLease(t *testing.T, s *Server, req *http.Request) {
	t.Helper()

	if req.URL.Path != "/v1/rb" && req.URL.Path != "/v1/rb/batch" {
		return
	}
	if req.Header.Get(api.LeaseHeader) != "" {
		return
	}
	principal, err := s.auth.Authenticate(req)
	if err != nil {
		return
	}
	if leaseID := testLeaseFor(t, s, principal.ID); leaseID != "" {
		req.Header.Set(api.LeaseHeader, leaseID)
	}
}

func serveRequest(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	attachTestLease(t, s, req)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func serveServer(t *testing.T, s *Server, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	return serveRequest(t, s, method, "/v1/rb", body)
}

func serveLegacy(t *testing.T, backend *desktopfake.Backend, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	return serveServer(t, newTestServer(t, backend, permissiveAdmission()), method, body)
}

func TestNewRejectsNilDependencies(t *testing.T) {
	backend := desktopfake.New()
	exec := newTestExecutor(t, backend)
	auth := security.AuthenticatorFunc(allowAuthenticator)

	if _, err := New(nil, permissiveAdmission(), testLogger(), auth, testServerConfig()); err == nil {
		t.Fatal("New accepted a nil execution backend")
	}
	if _, err := New(exec, nil, testLogger(), auth, testServerConfig()); err == nil {
		t.Fatal("New accepted a nil admission controller")
	}
	if _, err := New(exec, permissiveAdmission(), nil, auth, testServerConfig()); err == nil {
		t.Fatal("New accepted a nil logger")
	}
	if _, err := New(exec, permissiveAdmission(), testLogger(), nil, testServerConfig()); err == nil {
		t.Fatal("New accepted a nil authenticator")
	}

	invalid := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "blank desktop", mutate: func(c *Config) { c.DesktopID = "  " }},
		{name: "zero body", mutate: func(c *Config) { c.MaxBodyBytes = 0 }},
		{name: "zero concurrency", mutate: func(c *Config) { c.MaxConcurrentRequests = 0 }},
		{name: "zero batch", mutate: func(c *Config) { c.MaxBatchCommands = 0 }},
		{name: "zero text", mutate: func(c *Config) { c.MaxTextBytes = 0 }},
		{name: "zero timeout", mutate: func(c *Config) { c.CommandTimeout = 0 }},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testServerConfig()
			tt.mutate(&cfg)
			if _, err := New(exec, permissiveAdmission(), testLogger(), auth, cfg); err == nil {
				t.Fatal("New accepted an invalid config")
			}
		})
	}
}

func TestServerUsesDedicatedMux(t *testing.T) {
	s := newTestServer(t, desktopfake.New(), permissiveAdmission())
	if s.Handler() == http.DefaultServeMux {
		t.Fatal("server reused http.DefaultServeMux")
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", nil)
	if _, pattern := http.DefaultServeMux.Handler(req); pattern != "" {
		t.Fatalf("http.DefaultServeMux unexpectedly handles /v1/rb via %q", pattern)
	}

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/not-rbee", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want %d", rr.Code, http.StatusNotFound)
	}
}

func TestUnauthenticatedCommandRejected(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServerWithAuth(t, backend, permissiveAdmission(), security.AuthenticatorFunc(denyAuthenticator))

	rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusUnauthorized)
	}
	if got := rr.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Fatalf("WWW-Authenticate = %q", got)
	}
	if strings.Contains(rr.Body.String(), "synthetic credential failure") {
		t.Fatalf("authentication error leaked: %q", rr.Body.String())
	}
	if got := inputOperations(backend); len(got) != 0 {
		t.Fatalf("backend operations = %#v, want none", got)
	}
	if rr := serveRequest(t, s, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want %d", rr.Code, http.StatusOK)
	}
}

func TestHealthEndpoints(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	rr := serveRequest(t, s, http.MethodGet, "/healthz", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want %d", rr.Code, http.StatusOK)
	}
	if rr.Body.Len() != 0 {
		t.Fatalf("healthz body = %q, want empty", rr.Body.String())
	}
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("healthz Cache-Control = %q", got)
	}

	if !s.Ready() {
		t.Fatal("probed server did not report ready")
	}
	rr = serveRequest(t, s, http.MethodGet, "/readyz", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("ready readyz status = %d, want %d", rr.Code, http.StatusOK)
	}
	rr = serveRequest(t, s, http.MethodHead, "/healthz", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("HEAD healthz status = %d, want %d", rr.Code, http.StatusOK)
	}
	if got := inputOperations(backend); len(got) != 0 {
		t.Fatalf("health probes called the native input backend: %#v", got)
	}
}

func TestUnreadyExecutorRejectsCommands(t *testing.T) {
	backend := desktopfake.New()
	exec := newUnprobedExecutor(t, backend)
	s := newTestServerWithExecutor(t, exec, permissiveAdmission(), testLogger(), testServerConfig())

	if rr := serveRequest(t, s, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want %d", rr.Code, http.StatusOK)
	}
	if rr := serveRequest(t, s, http.MethodGet, "/readyz", ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz status = %d, want %d", rr.Code, http.StatusServiceUnavailable)
	}
	if rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("command status = %d, want %d", rr.Code, http.StatusServiceUnavailable)
	}
	if got := inputOperations(backend); len(got) != 0 {
		t.Fatalf("unready executor received input: %#v", got)
	}
}

func TestBeginShutdownRejectsNewCommands(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	if rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`); rr.Code != http.StatusOK {
		t.Fatalf("pre-shutdown status = %d, want %d", rr.Code, http.StatusOK)
	}
	before := len(inputOperations(backend))

	s.BeginShutdown()

	if s.Ready() {
		t.Fatal("server reported ready after BeginShutdown")
	}
	if rr := serveRequest(t, s, http.MethodGet, "/readyz", ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz status = %d, want %d", rr.Code, http.StatusServiceUnavailable)
	}
	if rr := serveRequest(t, s, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want %d", rr.Code, http.StatusOK)
	}

	if rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("post-shutdown status = %d, want %d", rr.Code, http.StatusServiceUnavailable)
	}
	if got := len(inputOperations(backend)); got != before {
		t.Fatalf("input operations after shutdown = %d, want %d", got, before)
	}
}

func TestCleanupDelegatesAfterNativeDrain(t *testing.T) {
	backend := desktopfake.New()
	exec := newTestExecutor(t, backend)
	s := newTestServerWithExecutor(t, exec, permissiveAdmission(), testLogger(), testServerConfig())

	s.BeginShutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if err := s.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}

	operations := backend.Operations()
	if len(operations) == 0 || operations[len(operations)-1].Name != desktopfake.OpCleanup {
		t.Fatalf("cleanup was not the last native operation: %#v", operations)
	}
}

func TestCleanupErrorIsSurfaced(t *testing.T) {
	backend := desktopfake.New()
	exec := newTestExecutor(t, backend)
	backend.FailNext(desktopfake.OpCleanup, errors.New("synthetic cleanup failure"))
	s := newTestServerWithExecutor(t, exec, permissiveAdmission(), testLogger(), testServerConfig())

	s.BeginShutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if err := s.Cleanup(ctx); err == nil {
		t.Fatal("Cleanup did not surface the backend error")
	}
}

func TestHealthMethods(t *testing.T) {
	s := newTestServer(t, desktopfake.New(), permissiveAdmission())

	for _, path := range []string{"/healthz", "/readyz"} {
		rr := serveRequest(t, s, http.MethodPost, path, "")
		if rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d, want %d", path, rr.Code, http.StatusMethodNotAllowed)
		}
		if got := rr.Header().Get("Allow"); got != "GET, HEAD" {
			t.Fatalf("%s Allow = %q", path, got)
		}
	}
}

func TestHealthEndpointsBypassAdmission(t *testing.T) {
	s := newTestServer(t, desktopfake.New(), &fakeAdmission{})

	if rr := serveRequest(t, s, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want %d", rr.Code, http.StatusOK)
	}
	if rr := serveRequest(t, s, http.MethodGet, "/readyz", ""); rr.Code != http.StatusOK {
		t.Fatalf("readyz status = %d, want %d", rr.Code, http.StatusOK)
	}
}

func TestServerAdmissionIsPerInstance(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	blockedBackend := desktopfake.New()
	blocked := newTestServerWithLogger(t, blockedBackend, &fakeAdmission{
		preAuthAllowed:   true,
		principalAllowed: true,
		globalAllowed:    false,
	}, logger)

	rr := serveServer(t, blocked, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("blocked admission status = %d, want %d", rr.Code, http.StatusTooManyRequests)
	}
	if got := inputOperations(blockedBackend); len(got) != 0 {
		t.Fatalf("backend operations after rate rejection = %#v, want none", got)
	}

	logged := logBuf.String()
	if !strings.Contains(logged, `"level":"WARN"`) || !strings.Contains(logged, `"msg":"rate limit exceeded"`) {
		t.Fatalf("rate-limit log = %q, want a structured warning event", logged)
	}
	if strings.Contains(logged, "click") {
		t.Fatalf("rate-limit log contains request data: %q", logged)
	}

	allowedBackend := desktopfake.New()
	allowed := newTestServer(t, allowedBackend, permissiveAdmission())

	rr = serveServer(t, allowed, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("allowed admission status = %d, want %d", rr.Code, http.StatusOK)
	}
	want := []desktopfake.Operation{{Name: desktopfake.OpClick, Button: desktop.ButtonLeft}}
	if got := inputOperations(allowedBackend); !slices.Equal(got, want) {
		t.Fatalf("backend operations = %#v, want %#v", got, want)
	}
}

func TestServerDispatchesToInjectedBackends(t *testing.T) {
	firstBackend := desktopfake.New()
	secondBackend := desktopfake.New()
	firstServer := newTestServer(t, firstBackend, permissiveAdmission())
	secondServer := newTestServer(t, secondBackend, permissiveAdmission())

	if rr := serveServer(t, firstServer, http.MethodPost, `{"action":"click"}`); rr.Code != http.StatusOK {
		t.Fatalf("first server status = %d, want %d", rr.Code, http.StatusOK)
	}
	if rr := serveServer(t, secondServer, http.MethodPost, `{"action":"moveMouse","x":7,"y":9}`); rr.Code != http.StatusOK {
		t.Fatalf("second server status = %d, want %d", rr.Code, http.StatusOK)
	}

	firstWant := []desktopfake.Operation{{Name: desktopfake.OpClick, Button: desktop.ButtonLeft}}
	if got := inputOperations(firstBackend); !slices.Equal(got, firstWant) {
		t.Fatalf("first backend operations = %#v, want %#v", got, firstWant)
	}
	secondWant := []desktopfake.Operation{{
		Name:  desktopfake.OpMove,
		Point: desktop.Point{X: 7, Y: 9},
	}}
	if got := inputOperations(secondBackend); !slices.Equal(got, secondWant) {
		t.Fatalf("second backend operations = %#v, want %#v", got, secondWant)
	}
}

func TestLegacyCommandHandlerRecognisedActions(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []desktopfake.Operation
	}{
		{
			name: "moveMouse with lower-case fields",
			body: `{"action":"moveMouse","x":100,"y":200}`,
			want: []desktopfake.Operation{{
				Name:  desktopfake.OpMove,
				Point: desktop.Point{X: 100, Y: 200},
			}},
		},
		{
			name: "moveMouse with CROWler field casing",
			body: `{"Action":"moveMouse","X":300,"Y":400}`,
			want: []desktopfake.Operation{{
				Name:  desktopfake.OpMove,
				Point: desktop.Point{X: 300, Y: 400},
			}},
		},
		{
			name: "click",
			body: `{"action":"click"}`,
			want: []desktopfake.Operation{{
				Name:   desktopfake.OpClick,
				Button: desktop.ButtonLeft,
			}},
		},
		{
			name: "right_click",
			body: `{"action":"right_click"}`,
			want: []desktopfake.Operation{{
				Name:   desktopfake.OpClick,
				Button: desktop.ButtonRight,
			}},
		},
		{
			name: "type",
			body: `{"action":"type","value":"Hello, world!"}`,
			want: []desktopfake.Operation{{
				Name: desktopfake.OpType,
				Text: "Hello, world!",
			}},
		},
		{
			name: "type with CROWler field casing",
			body: `{"Action":"type","Value":"Hello, world!"}`,
			want: []desktopfake.Operation{{
				Name: desktopfake.OpType,
				Text: "Hello, world!",
			}},
		},
		{
			name: "keyTap",
			body: `{"action":"keyTap","value":"Return"}`,
			want: []desktopfake.Operation{{
				Name: desktopfake.OpKeyTap,
				Key:  "Return",
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := desktopfake.New()
			rr := serveLegacy(t, backend, http.MethodPost, tt.body)

			assertSuccessResponse(t, rr)
			if got := inputOperations(backend); !slices.Equal(got, tt.want) {
				t.Errorf("backend operations = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestLegacyCommandHandlerRejectsNonPost(t *testing.T) {
	backend := desktopfake.New()
	rr := serveLegacy(t, backend, http.MethodGet, "")

	assertErrorResponse(t, rr, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed)
	if got := inputOperations(backend); len(got) != 0 {
		t.Fatalf("backend operations = %#v, want none", got)
	}
}

func TestLegacyCommandHandlerRejectsMalformedJSONWithoutNativeCall(t *testing.T) {
	backend := desktopfake.New()
	rr := serveLegacy(t, backend, http.MethodPost, `{"action":`)

	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if strings.Contains(rr.Body.String(), "unexpected") {
		t.Fatalf("decoder error leaked: %q", rr.Body.String())
	}
	if got := inputOperations(backend); len(got) != 0 {
		t.Fatalf("backend operations = %#v, want none", got)
	}
}

func TestLegacyCommandHandlerRejectsUnknownActionWithoutNativeCall(t *testing.T) {
	backend := desktopfake.New()
	rr := serveLegacy(t, backend, http.MethodPost, `{"action":"not_an_action"}`)

	if rr.Code == http.StatusOK {
		t.Fatal("unknown action unexpectedly succeeded")
	}
	if got := inputOperations(backend); len(got) != 0 {
		t.Fatalf("backend operations = %#v, want none", got)
	}

	// The exact status/body pairing is legacy behaviour; the secured API
	// replaces it with stable error codes and redacted messages.
	t.Logf("legacy unknown-action response: status=%d body=%q", rr.Code, rr.Body.String())
}

func TestLegacyCommandHandlerPropagatesBackendErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
		op   desktopfake.OperationName
		want desktopfake.Operation
	}{
		{
			name: "moveMouse",
			body: `{"action":"moveMouse","x":1,"y":2}`,
			op:   desktopfake.OpMove,
			want: desktopfake.Operation{
				Name:  desktopfake.OpMove,
				Point: desktop.Point{X: 1, Y: 2},
			},
		},
		{
			name: "type",
			body: `{"action":"type","value":"text"}`,
			op:   desktopfake.OpType,
			want: desktopfake.Operation{
				Name: desktopfake.OpType,
				Text: "text",
			},
		},
		{
			name: "keyTap",
			body: `{"action":"keyTap","value":"Return"}`,
			op:   desktopfake.OpKeyTap,
			want: desktopfake.Operation{
				Name: desktopfake.OpKeyTap,
				Key:  "Return",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := desktopfake.New()
			backend.FailNext(tt.op, errors.New("injected operation failure"))
			rr := serveLegacy(t, backend, http.MethodPost, tt.body)

			assertErrorResponse(t, rr, http.StatusInternalServerError, api.ErrorInternal)
			if strings.Contains(rr.Body.String(), "injected operation failure") {
				t.Fatalf("native error leaked: %q", rr.Body.String())
			}
			if got := inputOperations(backend); !slices.Equal(got, []desktopfake.Operation{tt.want}) {
				t.Fatalf("backend operations = %#v, want %#v", got, []desktopfake.Operation{tt.want})
			}
		})
	}
}
