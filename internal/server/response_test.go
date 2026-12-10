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
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/security"
)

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
		{name: "readiness", method: http.MethodGet, path: "/readyz", want: http.StatusServiceUnavailable},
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

	s, err := New(backend, permissiveAdmission(), logger, testCleanup, security.AuthenticatorFunc(allowAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusInternalServerError)
	}
	if body := strings.TrimSpace(rr.Body.String()); body != "internal error" {
		t.Fatalf("body = %q, want generic error", body)
	}
	if strings.Contains(rr.Body.String(), "native backend detail") {
		t.Fatalf("native error leaked: %q", rr.Body.String())
	}

	logged := logBuf.String()
	for _, want := range []string{`"msg":"command execution failed"`, `"principal":"test-principal"`, `"action":"click"`, "native backend detail"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log %q does not contain %q", logged, want)
		}
	}
}

func TestMalformedBodyErrorIsLoggedAndRedacted(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	s, err := New(desktopfake.New(), permissiveAdmission(), logger, testCleanup, security.AuthenticatorFunc(allowAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rr := serveServer(t, s, http.MethodPost, `{"action":`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
	if body := strings.TrimSpace(rr.Body.String()); body != "invalid request body" {
		t.Fatalf("body = %q, want generic error", body)
	}
	if strings.Contains(strings.ToLower(rr.Body.String()), "unexpected") {
		t.Fatalf("decoder error leaked: %q", rr.Body.String())
	}
	if !strings.Contains(logBuf.String(), `"msg":"invalid command body"`) {
		t.Fatalf("decoder error was not logged: %q", logBuf.String())
	}
}
