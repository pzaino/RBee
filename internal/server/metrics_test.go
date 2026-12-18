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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/ratelimit"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"

	"golang.org/x/time/rate"
)

func metricsAuthenticator(scopes, desktops []string) security.Authenticator {
	principal := security.Principal{ID: "metrics-principal", Desktops: desktops, Scopes: scopes}
	return security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return principal, nil
	})
}

func metricsServerConfig() Config {
	cfg := testServerConfig()
	cfg.EnableMetrics = true
	return cfg
}

func newMetricsTestServer(t *testing.T, backend *desktopfake.Backend, admission Admission, logger *slog.Logger, auth security.Authenticator, cfg Config) (*Server, *executor.Executor) {
	t.Helper()
	if logger == nil {
		logger = testLogger()
	}
	exec := newTestExecutor(t, backend)
	s, err := New(exec, admission, logger, auth, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, exec
}

func serveMetricsRequest(t *testing.T, s *Server, method, target string, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	var req *http.Request
	if reader != nil {
		req = httptest.NewRequest(method, target, reader)
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func waitForMetricsStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked backend operation did not start")
	}
}

func TestMetricsDisabledByDefaultIsNotFound(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())
	rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", map[string]string{"Authorization": "Bearer token"})
	if rr.Code != http.StatusNotFound {
		t.Fatalf("disabled /metrics status = %d, want 404", rr.Code)
	}
	assertErrorResponse(t, rr, http.StatusNotFound, api.ErrorNotFound)
	if got := inputOperations(backend); len(got) != 0 {
		t.Fatalf("disabled /metrics touched backend: %#v", got)
	}
}

func TestMetricsRequiresAuthenticationScopeAndDesktopGrant(t *testing.T) {
	t.Run("unauthenticated", func(t *testing.T) {
		backend := desktopfake.New()
		admission := permissiveAdmission()
		s, _ := newMetricsTestServer(t, backend, admission, nil, security.AuthenticatorFunc(denyAuthenticator), metricsServerConfig())
		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rr.Code)
		}
		assertErrorResponse(t, rr, http.StatusUnauthorized, api.ErrorUnauthorized)
		if got := rr.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Fatalf("WWW-Authenticate = %q, want Bearer", got)
		}
		if admission.metricsCalls != 0 {
			t.Fatalf("unauthenticated metrics used scrape budget: %d", admission.metricsCalls)
		}
		if got := inputOperations(backend); len(got) != 0 {
			t.Fatalf("unauthenticated metrics touched input backend: %#v", got)
		}
	})

	t.Run("missing metrics.read scope", func(t *testing.T) {
		backend := desktopfake.New()
		admission := permissiveAdmission()
		auth := metricsAuthenticator([]string{security.ScopeDesktopRead}, []string{testDesktopID})
		s, _ := newMetricsTestServer(t, backend, admission, nil, auth, metricsServerConfig())
		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rr.Code)
		}
		assertErrorResponse(t, rr, http.StatusForbidden, api.ErrorForbidden)
		if admission.metricsCalls != 0 || len(admission.work()) != 0 {
			t.Fatalf("forbidden metrics consumed admission: metrics=%d work=%v", admission.metricsCalls, admission.work())
		}
	})

	t.Run("missing desktop grant", func(t *testing.T) {
		backend := desktopfake.New()
		admission := permissiveAdmission()
		auth := metricsAuthenticator([]string{security.ScopeMetricsRead}, []string{"other-desktop"})
		s, _ := newMetricsTestServer(t, backend, admission, nil, auth, metricsServerConfig())
		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rr.Code)
		}
		assertErrorResponse(t, rr, http.StatusForbidden, api.ErrorForbidden)
		if admission.metricsCalls != 0 {
			t.Fatalf("wrong-desktop metrics used scrape budget: %d", admission.metricsCalls)
		}
	})

	t.Run("authorized", func(t *testing.T) {
		backend := desktopfake.New()
		admission := permissiveAdmission()
		auth := metricsAuthenticator([]string{security.ScopeMetricsRead}, []string{testDesktopID})
		s, _ := newMetricsTestServer(t, backend, admission, nil, auth, metricsServerConfig())
		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
			t.Fatalf("Content-Type = %q", got)
		}
		if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("security header missing: %q", got)
		}
		if got := rr.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		body := rr.Body.String()
		if !strings.Contains(body, "# TYPE rbee_executor_state gauge") || !strings.Contains(body, "rbee_executor_ready 1") {
			t.Fatalf("metrics payload missing fixed schema: %s", body)
		}
		if admission.metricsCalls != 1 || len(admission.work()) != 0 {
			t.Fatalf("authorized metrics admission: metrics=%d work=%v", admission.metricsCalls, admission.work())
		}
		preAuthKeys, _ := admission.keys()
		if len(preAuthKeys) != 1 {
			t.Fatalf("pre-auth calls = %d, want 1", len(preAuthKeys))
		}
		if got := inputOperations(backend); len(got) != 0 {
			t.Fatalf("metrics called input backend: %#v", got)
		}
	})
}

func TestMetricsRejectsMethodQueryAndBody(t *testing.T) {
	backend := desktopfake.New()
	admission := permissiveAdmission()
	auth := metricsAuthenticator([]string{security.ScopeMetricsRead}, []string{testDesktopID})
	s, _ := newMetricsTestServer(t, backend, admission, nil, auth, metricsServerConfig())

	methodCases := []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead}
	for _, method := range methodCases {
		rr := serveMetricsRequest(t, s, method, "/metrics", "{}", map[string]string{"Content-Type": "application/json"})
		if rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /metrics status = %d, want 405", method, rr.Code)
		}
		if got := rr.Header().Get("Allow"); got != http.MethodGet {
			t.Fatalf("%s Allow = %q, want GET", method, got)
		}
		assertErrorResponse(t, rr, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed)
	}

	for _, target := range []string{"/metrics?x=1", "/metrics?"} {
		rr := serveMetricsRequest(t, s, http.MethodGet, target, "", nil)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status = %d, want 400", target, rr.Code)
		}
		assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	}

	rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", `{"probe":true}`, nil)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("GET body status = %d, want 400", rr.Code)
	}
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)

	req := httptest.NewRequest(http.MethodGet, "/metrics", strings.NewReader("chunked-body"))
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	chunked := httptest.NewRecorder()
	s.Handler().ServeHTTP(chunked, req)
	if chunked.Code != http.StatusBadRequest {
		t.Fatalf("chunked body status = %d, want 400", chunked.Code)
	}

	if admission.metricsCalls != 0 {
		t.Fatalf("rejected metrics requests used scrape budget: %d", admission.metricsCalls)
	}
	if len(admission.work()) != 0 {
		t.Fatalf("rejected metrics requests used work budget: %v", admission.work())
	}
	if got := inputOperations(backend); len(got) != 0 {
		t.Fatalf("rejected metrics requests touched backend: %#v", got)
	}
}

func TestMetricsPreAuthAndRateAdmission(t *testing.T) {
	t.Run("preauth rejection precedes authentication", func(t *testing.T) {
		backend := desktopfake.New()
		admission := &fakeAdmission{preAuthAllowed: false}
		authCalls := 0
		auth := security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
			authCalls++
			return security.Principal{ID: "metrics-principal", Desktops: []string{testDesktopID}, Scopes: []string{security.ScopeMetricsRead}}, nil
		})
		s, _ := newMetricsTestServer(t, backend, admission, nil, auth, metricsServerConfig())
		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil)
		if rr.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rr.Code)
		}
		assertErrorResponse(t, rr, http.StatusTooManyRequests, api.ErrorRateLimited)
		if authCalls != 0 || admission.metricsCalls != 0 {
			t.Fatalf("preauth rejection: auth=%d metrics=%d", authCalls, admission.metricsCalls)
		}
	})

	t.Run("metrics budget denial logs fixed fields", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		backend := desktopfake.New()
		admission := permissiveAdmission()
		admission.metricsAllowed = false
		auth := metricsAuthenticator([]string{security.ScopeMetricsRead}, []string{testDesktopID})
		s, _ := newMetricsTestServer(t, backend, admission, logger, auth, metricsServerConfig())
		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil)
		if rr.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rr.Code)
		}
		assertErrorResponse(t, rr, http.StatusTooManyRequests, api.ErrorRateLimited)
		logged := logBuf.String()
		for _, want := range []string{`"msg":"rate limit exceeded"`, `"scope":"metrics"`, `"principal":"metrics-principal"`} {
			if !strings.Contains(logged, want) {
				t.Fatalf("log %q missing %q", logged, want)
			}
		}
		if len(admission.work()) != 0 {
			t.Fatalf("metrics denial consumed work budget: %v", admission.work())
		}
	})
}

func TestMetricsBudgetIsIndependentOfNativeWork(t *testing.T) {
	fixedNow := time.Now()
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(0.000001),
		PerPrincipalBurst:     1,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           1000,
		Now:                   func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}
	backend := desktopfake.New()
	auth := metricsAuthenticator(
		[]string{security.ScopeMetricsRead, security.ScopeLeaseManage, security.ScopeInputMouse},
		[]string{testDesktopID},
	)
	s, exec := newMetricsTestServer(t, backend, limits, nil, auth, metricsServerConfig())
	// Acquire the lease directly so the native-work burst of one unit is reserved
	// solely for the command below.
	lease, err := exec.AcquireLease("metrics-principal")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = exec.ReleaseLease(ctx, "metrics-principal", lease.ID)
	})

	for i := 0; i < 2; i++ {
		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("metrics scrape %d status = %d, body = %s", i+1, rr.Code, rr.Body.String())
		}
	}
	if rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("third metrics scrape status = %d, want 429", rr.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/v2/commands", strings.NewReader(`{"action":"click"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(api.LeaseHeader, lease.ID)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("command after metrics scrapes status = %d, body = %s", rr.Code, rr.Body.String())
	}
	second := httptest.NewRequest(http.MethodPost, "/v2/commands", strings.NewReader(`{"action":"click"}`))
	second.Header.Set("Content-Type", "application/json")
	second.Header.Set(api.LeaseHeader, lease.ID)
	secondRR := httptest.NewRecorder()
	s.Handler().ServeHTTP(secondRR, second)
	if secondRR.Code != http.StatusTooManyRequests {
		t.Fatalf("second command status = %d, want 429 native work denial", secondRR.Code)
	}
	clickCount := 0
	for _, op := range backend.Operations() {
		if op.Name == desktopfake.OpClick {
			clickCount++
		}
	}
	if clickCount != 1 {
		t.Fatalf("native click count = %d, want 1", clickCount)
	}
}

func TestMetricsAccessibleUnderNativeSaturationAndWhenFaultedOrDraining(t *testing.T) {
	t.Run("native saturation", func(t *testing.T) {
		backend := desktopfake.New()
		admission := permissiveAdmission()
		auth := metricsAuthenticator(
			[]string{security.ScopeMetricsRead, security.ScopeLeaseManage, security.ScopeInputMouse},
			[]string{testDesktopID},
		)
		cfg := metricsServerConfig()
		cfg.MaxConcurrentRequests = 1
		s, exec := newMetricsTestServer(t, backend, admission, nil, auth, cfg)
		lease, err := exec.AcquireLease("metrics-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = exec.ReleaseLease(ctx, "metrics-principal", lease.ID)
		})
		block := backend.BlockNext(desktopfake.OpMove)
		defer block.Release()
		commandDone := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v2/commands", strings.NewReader(`{"action":"moveMouse","x":1,"y":2,"expected_generation":1}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(api.LeaseHeader, lease.ID)
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, req)
			commandDone <- rr.Code
		}()
		waitForMetricsStarted(t, block.Started())

		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("metrics during saturated native handler status = %d, body = %s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "rbee_executor_active_job 1") {
			t.Fatalf("metrics missing active job gauge during saturation: %s", rr.Body.String())
		}
		block.Release()
		if code := <-commandDone; code != http.StatusOK {
			t.Fatalf("saturated command status = %d, want 200", code)
		}
	})

	t.Run("faulted", func(t *testing.T) {
		backend := desktopfake.New()
		admission := permissiveAdmission()
		auth := metricsAuthenticator(
			[]string{security.ScopeMetricsRead, security.ScopeLeaseManage, security.ScopeInputMouse},
			[]string{testDesktopID},
		)
		s, exec := newMetricsTestServer(t, backend, admission, nil, auth, metricsServerConfig())
		lease, err := exec.AcquireLease("metrics-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		backend.FailNext(desktopfake.OpMove, desktop.ErrUnavailable)
		outcome, err := exec.SubmitLease(context.Background(), []api.Command{
			api.NewMoveCommand(1, 2, 1),
		}, "metrics-principal", lease.ID)
		if err != nil {
			t.Fatalf("SubmitLease: %v", err)
		}
		if outcome.Status != executor.StatusUnavailable {
			t.Fatalf("faulting outcome = %#v", outcome)
		}
		if rr := serveMetricsRequest(t, s, http.MethodGet, "/readyz", "", nil); rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("readyz status = %d, want 503", rr.Code)
		}
		beforeOps := len(backend.Operations())
		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", map[string]string{
			api.RequestIDHeader: "metrics-no-request-record",
		})
		if rr.Code != http.StatusOK {
			t.Fatalf("faulted metrics status = %d, body = %s", rr.Code, rr.Body.String())
		}
		body := rr.Body.String()
		if !strings.Contains(body, `rbee_executor_state{state="faulted"} 1`) ||
			!strings.Contains(body, "rbee_executor_faulted 1") {
			t.Fatalf("faulted metrics missing fault state: %s", body)
		}
		if got := len(backend.Operations()); got != beforeOps {
			t.Fatalf("metrics on faulted executor called backend: %d -> %d", beforeOps, got)
		}
		if _, found := exec.RequestOutcome("metrics-principal", "metrics-no-request-record"); found {
			t.Fatal("metrics request created a request outcome record")
		}
	})

	t.Run("draining", func(t *testing.T) {
		backend := desktopfake.New()
		admission := permissiveAdmission()
		auth := metricsAuthenticator([]string{security.ScopeMetricsRead}, []string{testDesktopID})
		s, _ := newMetricsTestServer(t, backend, admission, nil, auth, metricsServerConfig())
		cleanupBlock := backend.BlockNext(desktopfake.OpCleanup)
		defer cleanupBlock.Release()
		s.BeginShutdown()
		waitForMetricsStarted(t, cleanupBlock.Started())
		beforeOps := len(backend.Operations())
		rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("draining metrics status = %d, body = %s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), `rbee_executor_state{state="draining"} 1`) {
			t.Fatalf("draining metrics missing draining state: %s", rr.Body.String())
		}
		if got := len(backend.Operations()); got != beforeOps {
			t.Fatalf("metrics during drain called backend: %d -> %d", beforeOps, got)
		}
		cleanupBlock.Release()
	})
}

func TestMetricsNoSideEffectsRedactionAndFixedSchema(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	backend := desktopfake.New()
	admission := permissiveAdmission()
	auth := metricsAuthenticator([]string{security.ScopeMetricsRead}, []string{testDesktopID})
	cfg := metricsServerConfig()
	cfg.TCPStats = func() metrics.TCPStats {
		return metrics.TCPStats{Active: 3, Capacity: 128, Accepted: 9, Rejected: 2}
	}
	s, exec := newMetricsTestServer(t, backend, admission, logger, auth, cfg)
	lease, err := exec.AcquireLease("metrics-principal")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	beforeLease, err := exec.LeaseStatus("metrics-principal", lease.ID)
	if err != nil {
		t.Fatalf("LeaseStatus: %v", err)
	}
	headers := map[string]string{
		"Authorization":     "Bearer CANARY-BEARER-TOKEN",
		api.LeaseHeader:     lease.ID,
		api.RequestIDHeader: "metrics-side-effect-check",
		"X-RBee-Unrelated":  "canary-header",
	}
	rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", headers)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if rr.Body.Len() > metrics.MaxPayloadBytes {
		t.Fatalf("metrics payload size = %d, exceeds %d", rr.Body.Len(), metrics.MaxPayloadBytes)
	}
	for _, forbidden := range []string{
		exec.InstanceID(), exec.DesktopID(), lease.ID, "CANARY-BEARER-TOKEN", "metrics-side-effect-check",
	} {
		if forbidden != "" && strings.Contains(body, forbidden) {
			t.Fatalf("metrics payload contains forbidden dynamic value %q", forbidden)
		}
	}
	if !strings.Contains(body, "rbee_tcp_connections_active 3") ||
		!strings.Contains(body, "rbee_tcp_connections_capacity 128") ||
		!strings.Contains(body, "rbee_tcp_connections_accepted_total 9") ||
		!strings.Contains(body, "rbee_tcp_connections_rejected_total 2") {
		t.Fatalf("metrics payload missing configured TCP gauges: %s", body)
	}
	if !strings.Contains(body, "rbee_lease_active 1") {
		t.Fatalf("metrics payload missing active lease gauge: %s", body)
	}
	afterLease, err := exec.LeaseStatus("metrics-principal", lease.ID)
	if err != nil {
		t.Fatalf("LeaseStatus after metrics: %v", err)
	}
	if beforeLease != afterLease {
		t.Fatalf("metrics mutated lease: before=%#v after=%#v", beforeLease, afterLease)
	}
	if len(admission.work()) != 0 {
		t.Fatalf("metrics consumed native work budget: %v", admission.work())
	}
	if _, found := exec.RequestOutcome("metrics-principal", "metrics-side-effect-check"); found {
		t.Fatal("metrics with request ID created a request outcome record")
	}
	if got := inputOperations(backend); len(got) != 0 {
		t.Fatalf("metrics touched native input: %#v", got)
	}
	if strings.Contains(logBuf.String(), "CANARY-BEARER-TOKEN") {
		t.Fatalf("metrics request logged bearer token: %s", logBuf.String())
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = exec.ReleaseLease(ctx, "metrics-principal", lease.ID)
	})
}

func TestMetricsHasSeparateSmallConcurrencyBudget(t *testing.T) {
	backend := desktopfake.New()
	auth := metricsAuthenticator([]string{security.ScopeMetricsRead}, []string{testDesktopID})
	s, _ := newMetricsTestServer(t, backend, permissiveAdmission(), nil, auth, metricsServerConfig())
	if cap(s.metricsSlots) != metricsConcurrencyLimit || metricsConcurrencyLimit > 2 {
		t.Fatalf("metrics concurrency budget = %d, want small fixed budget", cap(s.metricsSlots))
	}
	if s.metricsSlots == s.slots || s.metricsSlots == s.controlSlots {
		t.Fatal("metrics concurrency budget reuses native or control slots")
	}
}

func TestMetricsRequiresAuthenticatedContextIfCalledDirectly(t *testing.T) {
	backend := desktopfake.New()
	s, _ := newMetricsTestServer(t, backend, permissiveAdmission(), nil,
		metricsAuthenticator([]string{security.ScopeMetricsRead}, []string{testDesktopID}), metricsServerConfig())
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rr := httptest.NewRecorder()
	s.metricsHandler(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("direct handler without principal status = %d, want 401", rr.Code)
	}
}
