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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func obsAllScopesAuthenticator(*http.Request) (security.Principal, error) {
	return security.Principal{
		ID:       "obs-principal",
		Desktops: []string{testDesktopID},
		Scopes: []string{
			security.ScopeDesktopRead,
			security.ScopeLeaseManage,
			security.ScopeInputMouse,
			security.ScopeInputKeyboard,
			security.ScopeMetricsRead,
		},
	}, nil
}

func newObsServer(t *testing.T, backend desktop.Backend, admission Admission, auth security.Authenticator, serverCfg Config, queueCapacity, outcomeCapacity int) (*Server, *executor.Executor) {
	t.Helper()
	if auth == nil {
		auth = security.AuthenticatorFunc(obsAllScopesAuthenticator)
	}
	if admission == nil {
		admission = permissiveAdmission()
	}
	if queueCapacity < 1 {
		queueCapacity = 16
	}
	if outcomeCapacity < 1 {
		outcomeCapacity = 64
	}
	exec, err := executor.New(backend, executor.Config{
		QueueCapacity:      queueCapacity,
		CommandTimeout:     2 * time.Second,
		DesktopID:          testDesktopID,
		LeaseDuration:      time.Minute,
		CleanupTimeout:     time.Second,
		OutcomeRetention:   time.Minute,
		OutcomeCapacity:    outcomeCapacity,
		MaxScrollMagnitude: 10,
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	if err := exec.Probe(ctx); err != nil {
		cancel()
		t.Fatalf("executor.Probe: %v", err)
	}
	cancel()
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanupCancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})
	s, err := New(exec, admission, testLogger(), auth, serverCfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, exec
}

func newObsFakeServer(t *testing.T, admission Admission, auth security.Authenticator, cfg Config) (*Server, *desktopfake.Backend, *executor.Executor) {
	t.Helper()
	backend := desktopfake.New()
	backend.SetInfo(desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600},
		GeometryGeneration: 1,
	})
	s, exec := newObsServer(t, backend, admission, auth, cfg, 16, 64)
	return s, backend, exec
}

func renderObsMetrics(t *testing.T, s *Server) string {
	t.Helper()
	payload, err := metrics.Render(s.metricsSnapshot())
	if err != nil {
		t.Fatalf("metrics.Render: %v", err)
	}
	return string(payload)
}

func obsSample(t *testing.T, payload, sample string) string {
	t.Helper()
	prefix := sample + " "
	for _, line := range strings.Split(payload, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	t.Fatalf("sample %q not found", sample)
	return ""
}

func obsDenialTotal(t *testing.T, payload string) (uint64, map[string]uint64) {
	t.Helper()
	var total uint64
	values := make(map[string]uint64)
	for _, line := range strings.Split(payload, "\n") {
		if !strings.HasPrefix(line, "rbee_admission_denials_total{") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("malformed denial sample %q", line)
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			t.Fatalf("parse denial sample %q: %v", line, err)
		}
		values[fields[0]] = value
		total += value
	}
	return total, values
}

func TestHTTPRequestMetricsByRouteStatusAndDuration(t *testing.T) {
	s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())

	if rr := serveMetricsRequest(t, s, http.MethodGet, "/healthz", "", nil); rr.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", rr.Code)
	}
	if rr := serveMetricsRequest(t, s, http.MethodPost, "/healthz", "", nil); rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST healthz status = %d", rr.Code)
	}
	if rr := serveMetricsRequest(t, s, http.MethodGet, "/not-a-route", "", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown status = %d", rr.Code)
	}
	admission := permissiveAdmission()
	admission.preAuthAllowed = false
	preauthServer, _, _ := newObsFakeServer(t, admission, nil, metricsServerConfig())
	if rr := serveMetricsRequest(t, preauthServer, http.MethodPost, "/v2/commands", `{"action":"click"}`, map[string]string{"Content-Type": "application/json"}); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("preauth status = %d", rr.Code)
	}
	if rr := serveMetricsRequest(t, s, http.MethodPost, "/v2/geometry", "", map[string]string{"Content-Type": "application/json"}); rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST geometry status = %d", rr.Code)
	}
	if rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("disabled metrics status = %d", rr.Code)
	}

	payload := renderObsMetrics(t, s)
	checks := map[string]string{
		`rbee_http_requests_total{route="health",status="200"}`:         "1",
		`rbee_http_requests_total{route="health",status="405"}`:         "1",
		`rbee_http_requests_total{route="unknown",status="404"}`:        "1",
		`rbee_http_requests_total{route="v2_geometry",status="405"}`:    "1",
		`rbee_http_requests_total{route="metrics",status="404"}`:        "1",
		`rbee_http_request_duration_seconds_count{route="health"}`:      "2",
		`rbee_http_request_duration_seconds_count{route="unknown"}`:     "1",
		`rbee_http_request_duration_seconds_count{route="v2_geometry"}`: "1",
		`rbee_http_request_duration_seconds_count{route="metrics"}`:     "1",
	}
	for sample, want := range checks {
		if got := obsSample(t, payload, sample); got != want {
			t.Fatalf("sample %s = %s, want %s", sample, got, want)
		}
	}
	if got := obsSample(t, renderObsMetrics(t, preauthServer), `rbee_http_requests_total{route="v2_commands",status="429"}`); got != "1" {
		t.Fatalf("preauth HTTP request count = %s, want 1", got)
	}
}

func TestAdmissionDenialsCountedOnceByFixedStageAndReason(t *testing.T) {
	jsonHeaders := map[string]string{"Content-Type": "application/json"}
	command := func(s *Server, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var req *http.Request
		if body == "" {
			req = httptest.NewRequest(method, path, nil)
		} else {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		return rr
	}
	assertOneDenial := func(t *testing.T, s *Server, stage, reason string) {
		t.Helper()
		payload := renderObsMetrics(t, s)
		total, values := obsDenialTotal(t, payload)
		wantSample := `rbee_admission_denials_total{stage="` + stage + `",reason="` + reason + `"}`
		if got := values[wantSample]; got != 1 {
			t.Fatalf("denial %s = %d, want 1; values=%v", wantSample, got, values)
		}
		if total != 1 {
			t.Fatalf("total denials = %d, want exactly one decisive denial; values=%v", total, values)
		}
	}

	t.Run("pre_auth_rate", func(t *testing.T) {
		admission := permissiveAdmission()
		admission.preAuthAllowed = false
		s, _, _ := newObsFakeServer(t, admission, nil, testServerConfig())
		if rr := command(s, http.MethodGet, "/v2/capabilities", "", nil); rr.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "pre_auth", "rate")
	})
	t.Run("auth_duplicate_authorization", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		req := httptest.NewRequest(http.MethodGet, "/v2/capabilities", nil)
		req.Header.Add("Authorization", "Bearer one")
		req.Header.Add("Authorization", "Bearer two")
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "auth", "duplicate_authorization")
	})
	t.Run("auth_unauthenticated", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, security.AuthenticatorFunc(denyAuthenticator), testServerConfig())
		if rr := command(s, http.MethodGet, "/v2/capabilities", "", nil); rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "auth", "unauthenticated")
	})
	t.Run("authz_forbidden", func(t *testing.T) {
		auth := principalAuthenticator("obs-principal", []string{testDesktopID}, []string{security.ScopeInputMouse})
		s, _, _ := newObsFakeServer(t, nil, auth, testServerConfig())
		if rr := command(s, http.MethodGet, "/v2/capabilities", "", nil); rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "authz", "forbidden")
	})
	t.Run("request_method", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		if rr := command(s, http.MethodPost, "/healthz", "", nil); rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "method")
	})
	t.Run("request_media_type", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"click"}`, map[string]string{"Content-Type": "text/plain"}); rr.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "media_type")
	})
	t.Run("request_body_too_large", func(t *testing.T) {
		cfg := testServerConfig()
		cfg.MaxBodyBytes = 4
		s, _, _ := newObsFakeServer(t, nil, nil, cfg)
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"click"}`, jsonHeaders); rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "body_too_large")
	})
	t.Run("request_invalid_request", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		if rr := command(s, http.MethodPost, "/v2/commands", `{`, jsonHeaders); rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "invalid_request")
	})
	t.Run("request_invalid_action", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"bogus"}`, jsonHeaders); rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "invalid_action")
	})
	t.Run("request_geometry_generation_required", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"moveMouse","x":1,"y":2}`, jsonHeaders); rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "geometry_generation_required")
	})
	t.Run("request_invalid_request_id", func(t *testing.T) {
		s, _, exec := newObsFakeServer(t, nil, nil, testServerConfig())
		lease, err := exec.AcquireLease("obs-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		headers := map[string]string{"Content-Type": "application/json", api.LeaseHeader: lease.ID, api.RequestIDHeader: "bad request"}
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"click"}`, headers); rr.Code != http.StatusBadRequest {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "invalid_request_id")
	})
	t.Run("request_not_found", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		if rr := command(s, http.MethodGet, "/v2/requests/missing-request", "", nil); rr.Code != http.StatusNotFound {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "not_found")
	})
	t.Run("request_unsupported", func(t *testing.T) {
		raw := desktopfake.New()
		raw.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{Width: 800, Height: 600}, GeometryGeneration: 1})
		bare := struct{ desktop.Backend }{Backend: raw}
		s, _ := newObsServer(t, bare, nil, nil, testServerConfig(), 16, 64)
		if rr := command(s, http.MethodGet, "/v2/focus", "", nil); rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "unsupported")
	})
	t.Run("request_cancelled_before_admission", func(t *testing.T) {
		s, _, exec := newObsFakeServer(t, nil, nil, testServerConfig())
		lease, err := exec.AcquireLease("obs-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodPost, "/v2/commands", strings.NewReader(`{"action":"click"}`)).WithContext(canceledCtx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(api.LeaseHeader, lease.ID)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
		}
		assertOneDenial(t, s, "request", "cancelled_before_admission")
	})
	t.Run("request_request_id_conflict", func(t *testing.T) {
		s, _, exec := newObsFakeServer(t, nil, nil, testServerConfig())
		lease, err := exec.AcquireLease("obs-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		headers := map[string]string{"Content-Type": "application/json", api.LeaseHeader: lease.ID, api.RequestIDHeader: "same-request"}
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"click"}`, headers); rr.Code != http.StatusOK {
			t.Fatalf("first status = %d, body = %s", rr.Code, rr.Body.String())
		}
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"type","value":"x"}`, headers); rr.Code != http.StatusConflict {
			t.Fatalf("conflict status = %d", rr.Code)
		}
		assertOneDenial(t, s, "request", "request_id_conflict")
	})
	t.Run("lease_required", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		if rr := command(s, http.MethodPost, "/v1/rb", `{"action":"click"}`, jsonHeaders); rr.Code != http.StatusConflict {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "lease", "required")
	})
	t.Run("lease_not_found", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		headers := map[string]string{"Content-Type": "application/json", api.LeaseHeader: "missing-lease"}
		if rr := command(s, http.MethodPost, "/v1/rb", `{"action":"click"}`, headers); rr.Code != http.StatusConflict {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "lease", "not_found")
	})
	t.Run("lease_conflict", func(t *testing.T) {
		s, _, exec := newObsFakeServer(t, nil, nil, testServerConfig())
		if _, err := exec.AcquireLease("obs-principal"); err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		if rr := command(s, http.MethodPost, "/v2/sessions", `{}`, jsonHeaders); rr.Code != http.StatusConflict {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "lease", "conflict")
	})
	t.Run("concurrency_native", func(t *testing.T) {
		cfg := testServerConfig()
		cfg.MaxConcurrentRequests = 1
		s, backend, exec := newObsFakeServer(t, nil, nil, cfg)
		lease, err := exec.AcquireLease("obs-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		block := backend.BlockNext(desktopfake.OpMove)
		defer block.Release()
		done := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"moveMouse","x":1,"y":2}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(api.LeaseHeader, lease.ID)
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, req)
			done <- rr.Code
		}()
		select {
		case <-block.Started():
		case <-time.After(2 * time.Second):
			t.Fatal("blocked native request did not start")
		}
		payloadDuring := renderObsMetrics(t, s)
		if got := obsSample(t, payloadDuring, `rbee_handler_slots_in_use{scope="native"}`); got != "1" {
			t.Fatalf("native slots in use during handler = %s, want 1", got)
		}
		if got := obsSample(t, payloadDuring, `rbee_handler_slots_capacity{scope="native"}`); got != "1" {
			t.Fatalf("native slots capacity = %s, want 1", got)
		}
		rr := command(s, http.MethodPost, "/v2/commands", `{"action":"click"}`, map[string]string{"Content-Type": "application/json", api.LeaseHeader: lease.ID})
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("saturated status = %d", rr.Code)
		}
		assertOneDenial(t, s, "concurrency", "native")
		if got := obsSample(t, renderObsMetrics(t, s), `rbee_handler_slots_in_use{scope="native"}`); got != "1" {
			t.Fatalf("denied request changed in-use slots: %s", got)
		}
		block.Release()
		if code := <-done; code != http.StatusOK {
			t.Fatalf("blocked request status = %d", code)
		}
		if got := obsSample(t, renderObsMetrics(t, s), `rbee_handler_slots_in_use{scope="native"}`); got != "0" {
			t.Fatalf("native slots in use after release = %s, want 0", got)
		}
	})
	t.Run("concurrency_control", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		for i := 0; i < cap(s.controlSlots); i++ {
			s.controlSlots <- struct{}{}
		}
		defer func() {
			for i := 0; i < cap(s.controlSlots); i++ {
				<-s.controlSlots
			}
		}()
		if rr := command(s, http.MethodGet, "/v2/capabilities", "", nil); rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "concurrency", "control")
	})
	t.Run("concurrency_metrics", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, metricsServerConfig())
		for i := 0; i < cap(s.metricsSlots); i++ {
			s.metricsSlots <- struct{}{}
		}
		defer func() {
			for i := 0; i < cap(s.metricsSlots); i++ {
				<-s.metricsSlots
			}
		}()
		if rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil); rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "concurrency", "metrics")
	})
	t.Run("rate_native_principal", func(t *testing.T) {
		admission := permissiveAdmission()
		admission.principalAllowed = false
		s, _, exec := newObsFakeServer(t, admission, nil, testServerConfig())
		lease, err := exec.AcquireLease("obs-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		headers := map[string]string{"Content-Type": "application/json", api.LeaseHeader: lease.ID}
		if rr := command(s, http.MethodPost, "/v1/rb", `{"action":"click"}`, headers); rr.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "rate", "native_principal")
	})
	t.Run("rate_native_global", func(t *testing.T) {
		admission := permissiveAdmission()
		admission.globalAllowed = false
		s, _, exec := newObsFakeServer(t, admission, nil, testServerConfig())
		lease, err := exec.AcquireLease("obs-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		headers := map[string]string{"Content-Type": "application/json", api.LeaseHeader: lease.ID}
		if rr := command(s, http.MethodPost, "/v1/rb", `{"action":"click"}`, headers); rr.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "rate", "native_global")
	})
	t.Run("rate_control", func(t *testing.T) {
		admission := permissiveAdmission()
		admission.controlAllowed = false
		s, _, _ := newObsFakeServer(t, admission, nil, testServerConfig())
		if rr := command(s, http.MethodGet, "/v2/capabilities", "", nil); rr.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "rate", "control")
	})
	t.Run("rate_metrics", func(t *testing.T) {
		admission := permissiveAdmission()
		admission.metricsAllowed = false
		s, _, _ := newObsFakeServer(t, admission, nil, metricsServerConfig())
		if rr := serveMetricsRequest(t, s, http.MethodGet, "/metrics", "", nil); rr.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "rate", "metrics")
	})
	t.Run("queue_full", func(t *testing.T) {
		fakeBackend := desktopfake.New()
		fakeBackend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{Width: 800, Height: 600}, GeometryGeneration: 1})
		s, exec := newObsServer(t, fakeBackend, nil, nil, testServerConfig(), 1, 64)
		lease, err := exec.AcquireLease("obs-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		block := fakeBackend.BlockNext(desktopfake.OpMove)
		defer block.Release()
		activeDone := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"moveMouse","x":1,"y":2}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(api.LeaseHeader, lease.ID)
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, req)
			activeDone <- rr.Code
		}()
		select {
		case <-block.Started():
		case <-time.After(2 * time.Second):
			t.Fatal("active request did not start")
		}
		queuedDone := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"click"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(api.LeaseHeader, lease.ID)
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, req)
			queuedDone <- rr.Code
		}()
		deadline := time.Now().Add(2 * time.Second)
		for exec.Snapshot().QueueLen != 1 {
			if time.Now().After(deadline) {
				t.Fatal("queued request did not reach queue")
			}
			time.Sleep(time.Millisecond)
		}
		headers := map[string]string{"Content-Type": "application/json", api.LeaseHeader: lease.ID}
		if rr := command(s, http.MethodPost, "/v1/rb", `{"action":"click"}`, headers); rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "queue", "full")
		block.Release()
		if code := <-activeDone; code != http.StatusOK {
			t.Fatalf("active status = %d", code)
		}
		if code := <-queuedDone; code != http.StatusOK {
			t.Fatalf("queued status = %d", code)
		}
	})
	t.Run("outcome_registry_capacity", func(t *testing.T) {
		fakeBackend := desktopfake.New()
		fakeBackend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{Width: 800, Height: 600}, GeometryGeneration: 1})
		s, exec := newObsServer(t, fakeBackend, nil, nil, testServerConfig(), 16, 1)
		lease, err := exec.AcquireLease("obs-principal")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		firstHeaders := map[string]string{"Content-Type": "application/json", api.LeaseHeader: lease.ID, api.RequestIDHeader: "first-record"}
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"click"}`, firstHeaders); rr.Code != http.StatusOK {
			t.Fatalf("first record status = %d, body = %s", rr.Code, rr.Body.String())
		}
		secondHeaders := map[string]string{"Content-Type": "application/json", api.LeaseHeader: lease.ID, api.RequestIDHeader: "second-record"}
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"click"}`, secondHeaders); rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("capacity status = %d", rr.Code)
		}
		assertOneDenial(t, s, "outcome_registry", "capacity")
	})
	t.Run("state_shutdown_or_fault", func(t *testing.T) {
		s, _, _ := newObsFakeServer(t, nil, nil, testServerConfig())
		s.BeginShutdown()
		if rr := command(s, http.MethodPost, "/v2/commands", `{"action":"click"}`, jsonHeaders); rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d", rr.Code)
		}
		assertOneDenial(t, s, "state", "shutdown_or_fault")
	})
}

func TestServerMetricsReplayActualKindAndTimingBreakdown(t *testing.T) {
	s, _, exec := newObsFakeServer(t, nil, nil, testServerConfig())
	lease, err := exec.AcquireLease("obs-principal")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	headers := map[string]string{
		"Content-Type":      "application/json",
		api.LeaseHeader:     lease.ID,
		api.RequestIDHeader: "one-command-batch",
	}
	body := `{"commands":[{"action":"click"}]}`
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v2/commands/batch", strings.NewReader(body))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("batch attempt %d status = %d, body = %s", i, rr.Code, rr.Body.String())
		}
	}
	payload := renderObsMetrics(t, s)
	checks := map[string]string{
		`rbee_executor_jobs_admitted_total{kind="command_single"}`:                                               "1",
		`rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`:                            "1",
		`rbee_executor_terminal_correlations_total{kind="command_batch",status="completed",effect="dispatched"}`: "1",
		`rbee_executor_completed_logical_commands_total{kind="command_batch"}`:                                   "1",
		`rbee_executor_job_queue_wait_seconds_count{kind="command_batch"}`:                                       "1",
		`rbee_executor_job_admission_to_terminal_seconds_count{kind="command_batch"}`:                            "1",
		`rbee_executor_job_worker_duration_seconds_count{kind="command_batch"}`:                                  "1",
		`rbee_executor_job_duration_seconds_count{kind="command_single"}`:                                        "1",
		"rbee_request_replays_total":                                            "1",
		"rbee_request_replay_terminal_total":                                    "1",
		"rbee_request_replay_coalescing_total":                                  "0",
		"rbee_request_conflicts_total":                                          "0",
		"rbee_outcome_registry_records":                                         "1",
		"rbee_outcome_registry_capacity":                                        "64",
		`rbee_lease_ownership_state{state="leased"}`:                            "1",
		`rbee_lease_operations_total{operation="acquire_success"}`:              "1",
		`rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_success"}`: "0",
		`rbee_handler_slots_in_use{scope="native"}`:                             "0",
		`rbee_handler_slots_capacity{scope="native"}`:                           "64",
	}
	for sample, want := range checks {
		if got := obsSample(t, payload, sample); got != want {
			t.Fatalf("sample %s = %s, want %s", sample, got, want)
		}
	}
	if _, found := exec.RequestOutcome("obs-principal", "one-command-batch"); !found {
		t.Fatal("authoritative request outcome was not retained")
	}
}

func TestServerMetricsSlotsCapacityAndReleaseAllScopes(t *testing.T) {
	cfg := testServerConfig()
	cfg.MaxConcurrentRequests = 3
	s, _, _ := newObsFakeServer(t, nil, nil, cfg)
	payload := renderObsMetrics(t, s)
	checks := map[string]string{
		`rbee_handler_slots_in_use{scope="native"}`:    "0",
		`rbee_handler_slots_in_use{scope="control"}`:   "0",
		`rbee_handler_slots_in_use{scope="metrics"}`:   "0",
		`rbee_handler_slots_capacity{scope="native"}`:  "3",
		`rbee_handler_slots_capacity{scope="control"}`: "3",
		`rbee_handler_slots_capacity{scope="metrics"}`: "2",
	}
	for sample, want := range checks {
		if got := obsSample(t, payload, sample); got != want {
			t.Fatalf("sample %s = %s, want %s", sample, got, want)
		}
	}
	// Verify the slot gauge transitions through a blocked native pipeline
	// request and returns to zero after release.
	backend := desktopfake.New()
	backend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600}, GeometryGeneration: 1})
	s2, _ := newObsServer(t, backend, nil, nil, cfg, 16, 64)
	block := backend.BlockNext(desktopfake.OpInfo)
	done := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/v2/geometry", nil)
		rr := httptest.NewRecorder()
		s2.Handler().ServeHTTP(rr, req)
		done <- rr.Code
	}()
	select {
	case <-block.Started():
	case <-time.After(2 * time.Second):
		t.Fatal("blocked geometry request did not start")
	}
	during := renderObsMetrics(t, s2)
	if got := obsSample(t, during, `rbee_handler_slots_in_use{scope="native"}`); got != "1" {
		t.Fatalf("native in-use during blocked geometry = %s, want 1", got)
	}
	if got := obsSample(t, during, `rbee_handler_slots_in_use{scope="control"}`); got != "0" {
		t.Fatalf("control in-use during blocked geometry = %s, want 0", got)
	}
	block.Release()
	if code := <-done; code != http.StatusOK {
		t.Fatalf("geometry status = %d", code)
	}
	if got := obsSample(t, renderObsMetrics(t, s2), `rbee_handler_slots_in_use{scope="native"}`); got != "0" {
		t.Fatalf("native in-use after geometry = %s, want 0", got)
	}
}

func TestServerMetricsJSONResponseStillValidWithMetricsMiddleware(t *testing.T) {
	s, _, _ := newObsFakeServer(t, nil, nil, metricsServerConfig())
	rr := serveMetricsRequest(t, s, http.MethodGet, "/healthz", "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("health status = %d", rr.Code)
	}
	if strings.TrimSpace(rr.Body.String()) != "" {
		t.Fatalf("health body = %q, want empty", rr.Body.String())
	}
	rr = serveMetricsRequest(t, s, http.MethodGet, "/not-a-route", "", nil)
	var envelope api.ErrorResponse
	if err := json.NewDecoder(rr.Body).Decode(&envelope); err != nil {
		t.Fatalf("decode not found body: %v", err)
	}
	if envelope.Error.Code != api.ErrorNotFound {
		t.Fatalf("error code = %q, want %q", envelope.Error.Code, api.ErrorNotFound)
	}
}
