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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func assertSuccessResponse(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	if got := rr.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	var response api.Result
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode success response: %v", err)
	}
	if response.Status != api.StatusOK {
		t.Fatalf("status = %q, want %q", response.Status, api.StatusOK)
	}
}

func assertErrorResponse(t *testing.T, rr *httptest.ResponseRecorder, wantStatus int, wantCode api.ErrorCode) {
	t.Helper()

	if rr.Code != wantStatus {
		t.Fatalf("status = %d, want %d", rr.Code, wantStatus)
	}
	if got := rr.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	var response api.ErrorResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if response.Error.Code != wantCode {
		t.Fatalf("error code = %q, want %q", response.Error.Code, wantCode)
	}
}

func assertSecurityHeaders(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()

	want := map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'self'",
		"Cache-Control":           "no-store",
	}
	for header, value := range want {
		if got := rr.Header().Get(header); got != value {
			t.Errorf("%s = %q, want %q", header, got, value)
		}
	}
}

func TestResponseHeadersApplyToEveryRoute(t *testing.T) {
	s := newTestServer(t, desktopfake.New(), permissiveAdmission())

	tests := []struct {
		name   string
		method string
		path   string
		body   string
		want   int
	}{
		{name: "command", method: http.MethodPost, path: "/v1/rb", body: `{"action":"click"}`, want: http.StatusOK},
		{name: "command method", method: http.MethodGet, path: "/v1/rb", want: http.StatusMethodNotAllowed},
		{name: "health", method: http.MethodGet, path: "/healthz", want: http.StatusOK},
		{name: "readiness", method: http.MethodGet, path: "/readyz", want: http.StatusOK},
		{name: "not found", method: http.MethodGet, path: "/not-rbee", want: http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := serveRequest(t, s, tt.method, tt.path, tt.body)
			if rr.Code != tt.want {
				t.Fatalf("status = %d, want %d", rr.Code, tt.want)
			}
			assertSecurityHeaders(t, rr)
		})
	}
}

func TestResponseHeadersApplyToAdmissionFailures(t *testing.T) {
	t.Run("unauthorized", func(t *testing.T) {
		s := newTestServerWithAuth(t, desktopfake.New(), permissiveAdmission(), security.AuthenticatorFunc(denyAuthenticator))
		rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d", rr.Code, http.StatusUnauthorized)
		}
		assertSecurityHeaders(t, rr)
	})

	t.Run("unauthorized without bearer challenge", func(t *testing.T) {
		cfg := testServerConfig()
		cfg.AuthScheme = ""
		exec := newTestExecutor(t, desktopfake.New())
		s, err := New(exec, permissiveAdmission(), testLogger(), security.AuthenticatorFunc(denyAuthenticator), cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
		assertErrorResponse(t, rr, http.StatusUnauthorized, api.ErrorUnauthorized)
		if got := rr.Header().Get("WWW-Authenticate"); got != "" {
			t.Fatalf("WWW-Authenticate = %q, want no bearer challenge", got)
		}
	})

	t.Run("rate limited", func(t *testing.T) {
		s := newTestServer(t, desktopfake.New(), &fakeAdmission{})
		rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
		if rr.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want %d", rr.Code, http.StatusTooManyRequests)
		}
		assertSecurityHeaders(t, rr)
	})

	t.Run("oversized body", func(t *testing.T) {
		cfg := testServerConfig()
		cfg.MaxBodyBytes = 1
		s := newTestServerWithConfig(t, desktopfake.New(), permissiveAdmission(), cfg)
		rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
		if rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want %d", rr.Code, http.StatusRequestEntityTooLarge)
		}
		assertSecurityHeaders(t, rr)
	})

	t.Run("shutting down", func(t *testing.T) {
		s := newTestServer(t, desktopfake.New(), permissiveAdmission())
		s.BeginShutdown()
		rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want %d", rr.Code, http.StatusServiceUnavailable)
		}
		assertSecurityHeaders(t, rr)
	})
}

func TestBackendExecutionErrorIsLoggedAndRedacted(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	backend := desktopfake.New()
	backend.FailNext(desktopfake.OpClick, errors.New("native backend detail"))

	exec := newTestExecutor(t, backend)
	s, err := New(exec, permissiveAdmission(), logger, security.AuthenticatorFunc(allowAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
	assertErrorResponse(t, rr, http.StatusInternalServerError, api.ErrorInternal)
	if strings.Contains(rr.Body.String(), "native backend detail") {
		t.Fatalf("native error leaked: %q", rr.Body.String())
	}

	logged := logBuf.String()
	for _, want := range []string{`"msg":"command execution failed"`, `"principal":"test-principal"`, `"action":"click"`, `"error_class":"execution_failed"`} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log %q does not contain %q", logged, want)
		}
	}
	if strings.Contains(logged, "native backend detail") {
		t.Fatalf("log contains raw backend detail: %q", logged)
	}
}

func TestMalformedBodyErrorIsLoggedAndRedacted(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	exec := newTestExecutor(t, desktopfake.New())
	s, err := New(exec, permissiveAdmission(), logger, security.AuthenticatorFunc(allowAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rr := serveServer(t, s, http.MethodPost, `{"action":`)
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if strings.Contains(strings.ToLower(rr.Body.String()), "unexpected") {
		t.Fatalf("decoder error leaked: %q", rr.Body.String())
	}
	if !strings.Contains(logBuf.String(), `"msg":"invalid command body"`) {
		t.Fatalf("decoder error was not logged: %q", logBuf.String())
	}
}
