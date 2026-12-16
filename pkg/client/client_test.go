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

package client

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pzaino/RBee/pkg/api"
)

func okCommandHandler(t *testing.T, wantPath string, wantAuth string) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != wantPath {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if wantAuth != "" && r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "unexpected authorization", http.StatusUnauthorized)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			http.Error(w, "unexpected content type", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			http.Error(w, "unexpected accept header", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("User-Agent"); got != userAgent {
			http.Error(w, "unexpected user agent", http.StatusBadRequest)
			return
		}
		var command api.Command
		if err := json.NewDecoder(r.Body).Decode(&command); err != nil || command.Action != api.ActionClick {
			http.Error(w, "unexpected command", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}
}

func TestExecuteSendsLeaseHeader(t *testing.T) {
	handler := okCommandHandler(t, commandPath, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(api.LeaseHeader); got != "lease-123" {
			http.Error(w, "unexpected lease header", http.StatusBadRequest)
			return
		}
		handler(w, r)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-123"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestNewRejectsInvalidLeaseID(t *testing.T) {
	for _, leaseID := range []string{
		"lease id",
		"lease/id",
		strings.Repeat("a", 129),
	} {
		if _, err := New(Config{BaseURL: "http://127.0.0.1:3000", LeaseID: leaseID}); err == nil {
			t.Fatalf("New accepted lease id %q", leaseID)
		}
	}
}

func TestExecuteWithRequestIDSendsHeader(t *testing.T) {
	handler := okCommandHandler(t, commandPath, "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(api.RequestIDHeader); got != "request-123" {
			http.Error(w, "unexpected request id header", http.StatusBadRequest)
			return
		}
		handler(w, r)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.ExecuteWithRequestID(context.Background(), api.Command{Action: api.ActionClick}, "request-123"); err != nil {
		t.Fatalf("ExecuteWithRequestID: %v", err)
	}
	if _, err := c.ExecuteWithRequestID(context.Background(), api.Command{Action: api.ActionClick}, "bad request"); err == nil {
		t.Fatal("invalid request id was accepted locally")
	}
}

func TestOutcome(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v2/requests/request-123" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get(api.RequestIDHeader); got != "" {
			http.Error(w, "outcome request carried an idempotency header", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"request_id":"request-123","status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"instance_id":"i-1","lease_id":"lease-1","lease_generation":1}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	outcome, err := c.Outcome(context.Background(), "request-123")
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.Status != "completed" || outcome.Effect != "dispatched" ||
		outcome.Completed != 1 || outcome.Total != 1 || outcome.FailedIndex != -1 {
		t.Fatalf("outcome = %#v", outcome)
	}
	if _, err := c.Outcome(context.Background(), "bad request"); err == nil {
		t.Fatal("invalid request id was accepted locally")
	}
}

func TestOutcomeInProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"request_id":"request-123","status":"in_progress","completed":0,"total":0,"failed_index":-1,"instance_id":"i-1","lease_id":"lease-1","lease_generation":1}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	outcome, err := c.Outcome(context.Background(), "request-123")
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.Status != api.StatusInProgress {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestOutcomeNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"not found"}}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Outcome(context.Background(), "missing")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Code != api.ErrorNotFound {
		t.Fatalf("Outcome error = %v", err)
	}
}

func TestAcquireLease(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/sessions" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			http.Error(w, "unexpected content type", http.StatusBadRequest)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 0 {
			http.Error(w, "unexpected body", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"lease_id":"lease-1","desktop_id":"vdi-1","instance_id":"i-1","generation":1,"state":"leased","expires_at":"2026-12-11T15:04:05Z"}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	lease, err := c.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	if lease.LeaseID != "lease-1" || lease.DesktopID != "vdi-1" || lease.State != "leased" {
		t.Fatalf("lease = %#v", lease)
	}
}

func TestLeaseLifecycleRequests(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			http.Error(w, "unexpected authorization", http.StatusUnauthorized)
			return
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v2/sessions/lease-1/lease":
			_, _ = io.WriteString(w, `{"lease_id":"lease-1","desktop_id":"vdi-1","instance_id":"i-1","generation":1,"state":"leased","expires_at":"2026-12-11T15:05:05Z"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v2/sessions/lease-1":
			_, _ = io.WriteString(w, `{"lease_id":"lease-1","desktop_id":"vdi-1","instance_id":"i-1","generation":1,"state":"leased","expires_at":"2026-12-11T15:05:05Z"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/v2/sessions/lease-1":
			_, _ = io.WriteString(w, `{"lease_id":"lease-1","desktop_id":"vdi-1","instance_id":"i-1","generation":1,"state":"released","expires_at":"2026-12-11T15:05:05Z"}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL, BearerToken: "token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.RenewLease(context.Background(), "lease-1"); err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	if _, err := c.LeaseStatus(context.Background(), "lease-1"); err != nil {
		t.Fatalf("LeaseStatus: %v", err)
	}
	released, err := c.ReleaseLease(context.Background(), "lease-1")
	if err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if released.State != "released" {
		t.Fatalf("released = %#v", released)
	}
	want := []string{
		"PUT /v2/sessions/lease-1/lease",
		"GET /v2/sessions/lease-1",
		"DELETE /v2/sessions/lease-1",
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %#v, want %#v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("call %d = %q, want %q", i, calls[i], want[i])
		}
	}
}

func TestWithLeaseAndExecuteV2(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/commands" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get(api.LeaseHeader); got != "lease-1" {
			http.Error(w, "unexpected lease header", http.StatusBadRequest)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if body["action"] != "click" || body["x"] != float64(0) || body["y"] != float64(0) {
			http.Error(w, "targeted click was not encoded at 0,0", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","outcome":{"status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`)
	}))
	defer server.Close()

	base, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if base.LeaseID() != "" {
		t.Fatalf("base lease id = %q", base.LeaseID())
	}
	leased, err := base.WithLease("lease-1")
	if err != nil {
		t.Fatalf("WithLease: %v", err)
	}
	if base.LeaseID() != "" || leased.LeaseID() != "lease-1" {
		t.Fatalf("lease ids = %q, %q", base.LeaseID(), leased.LeaseID())
	}
	command := api.Command{Action: api.ActionClick}
	command.SetTarget(0, 0)
	command.SetExpectedGeneration(1)
	if _, err := leased.ExecuteV2(context.Background(), command); err != nil {
		t.Fatalf("ExecuteV2: %v", err)
	}
	if _, err := base.ExecuteV2(context.Background(), command); !errors.Is(err, ErrLeaseRequired) {
		t.Fatalf("ExecuteV2 without lease error = %v", err)
	}
	if _, err := base.WithLease(""); !errors.Is(err, ErrLeaseRequired) {
		t.Fatalf("WithLease empty error = %v", err)
	}
	if _, err := base.WithLease("bad lease"); err == nil {
		t.Fatal("WithLease accepted an invalid lease id")
	}
}

func TestExecuteBatchV2(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/commands/batch" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","results":[{"index":0,"status":"ok"},{"index":1,"status":"ok"}],"outcome":{"status":"completed","effect":"dispatched","completed":2,"total":2,"failed_index":-1,"instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	move := api.Command{Action: api.ActionMoveMouse}
	move.SetTarget(1, 2)
	move.SetExpectedGeneration(1)
	result, err := c.ExecuteBatchV2(context.Background(), []api.Command{
		move,
		{Action: api.ActionClick},
	})
	if err != nil {
		t.Fatalf("ExecuteBatchV2: %v", err)
	}
	if result.Status != api.StatusOK || len(result.Results) != 2 {
		t.Fatalf("result = %#v", result)
	}
}

func TestGeometryAndCapabilities(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/geometry":
			_, _ = io.WriteString(w, `{"desktop_id":"vdi-1","instance_id":"i-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":2}`)
		case "/v2/capabilities":
			_, _ = io.WriteString(w, `{"instance_id":"i-1","desktop_id":"vdi-1","api_versions":["v2"],"actions":["click"],"printable_ascii":true,"lease_management":true,"idempotency":true,"targeted_click":true,"live_geometry":true}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	geometry, err := c.Geometry(context.Background())
	if err != nil {
		t.Fatalf("Geometry: %v", err)
	}
	if geometry.DisplayBounds.Width != 800 || geometry.GeometryGeneration != 2 {
		t.Fatalf("geometry = %#v", geometry)
	}
	capabilities, err := c.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if len(capabilities.APIVersions) != 1 || capabilities.APIVersions[0] != "v2" || !capabilities.TargetedClick {
		t.Fatalf("capabilities = %#v", capabilities)
	}
}

func TestLeaseConflictAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"lease_conflict","message":"lease conflict"}}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.AcquireLease(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != api.ErrorLeaseConflict {
		t.Fatalf("AcquireLease error = %v", err)
	}
}

func TestExecute(t *testing.T) {
	server := httptest.NewServer(okCommandHandler(t, commandPath, "Bearer token-value"))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL, BearerToken: "token-value"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	result, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != api.StatusOK {
		t.Fatalf("status = %q, want %q", result.Status, api.StatusOK)
	}
}

func TestExecuteWithPathPrefix(t *testing.T) {
	server := httptest.NewServer(okCommandHandler(t, "/prefix/v1/rb", ""))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL + "/prefix/"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestExecuteRejectsUnknownActionLocally(t *testing.T) {
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: "scroll"}); !errors.Is(err, api.ErrUnknownAction) {
		t.Fatalf("error = %v, want ErrUnknownAction", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("server hits = %d, want 0", got)
	}
}

func TestExecuteAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"forbidden"}}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusForbidden || apiErr.Code != api.ErrorForbidden || apiErr.Message != "forbidden" {
		t.Fatalf("APIError = %#v", apiErr)
	}
}

func TestAPIErrorRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"rate_limited","message":"too many requests"}}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.RetryAfter != 2*time.Second {
		t.Fatalf("RetryAfter = %v, want 2s", apiErr.RetryAfter)
	}
}

func TestAPIErrorMessages(t *testing.T) {
	tests := []struct {
		name string
		err  *APIError
		want string
	}{
		{name: "nil", err: nil, want: "rbee api: <nil>"},
		{name: "code and message", err: &APIError{StatusCode: 403, Code: api.ErrorForbidden, Message: "forbidden"}, want: "rbee api: status 403 forbidden: forbidden"},
		{name: "code only", err: &APIError{StatusCode: 403, Code: api.ErrorForbidden}, want: "rbee api: status 403 forbidden"},
		{name: "message only", err: &APIError{StatusCode: 500, Message: "boom"}, want: "rbee api: status 500: boom"},
		{name: "status only", err: &APIError{StatusCode: 500}, want: "rbee api: status 500"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.want {
				t.Fatalf("Error() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExecuteRejectsUnexpectedSuccessStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"failed"}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("error = %v, want ErrProtocol", err)
	}
}

func TestAPIErrorFallbackForNonJSONBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "server exploded")
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusInternalServerError || apiErr.Message != http.StatusText(http.StatusInternalServerError) {
		t.Fatalf("APIError = %#v", apiErr)
	}
	if strings.Contains(err.Error(), "server exploded") {
		t.Fatalf("raw response body leaked into error: %v", err)
	}
}

func TestExecuteRejectsNonJSONSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "not json")
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("error = %v, want ErrProtocol", err)
	}
}

func TestExecuteRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, strings.Repeat("a", maxResponseBytes+1))
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("error = %v, want ErrProtocol", err)
	}
}

func TestExecuteRejectsRedirectWithoutFollowing(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetHits.Add(1)
	}))
	defer target.Close()

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer source.Close()

	c, err := New(Config{BaseURL: source.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusFound {
		t.Fatalf("error = %v, want an APIError with status 302", err)
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("redirect target hits = %d, want 0", got)
	}
}

func TestExecuteBatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != batchPath {
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		var request api.BatchRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Commands) != 2 {
			http.Error(w, "unexpected batch", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","results":[{"index":0,"status":"ok"},{"index":1,"status":"ok"}],"outcome":{"status":"completed","effect":"dispatched","completed":2,"total":2,"failed_index":-1,"instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	result, err := c.ExecuteBatch(context.Background(), []api.Command{
		{Action: api.ActionMoveMouse, X: 1, Y: 2},
		{Action: api.ActionClick},
	})
	if err != nil {
		t.Fatalf("ExecuteBatch: %v", err)
	}
	if result.Status != api.StatusOK || len(result.Results) != 2 {
		t.Fatalf("batch result = %#v", result)
	}
}

func TestExecuteBatchReturnsFailedResultWithoutError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"failed","results":[{"index":0,"status":"failed","error":{"code":"internal_error","message":"internal error"}},{"index":1,"status":"skipped"}]}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	result, err := c.ExecuteBatch(context.Background(), []api.Command{
		{Action: api.ActionClick},
		{Action: api.ActionClick},
	})
	if err != nil {
		t.Fatalf("ExecuteBatch: %v", err)
	}
	if result.Status != api.StatusFailed || result.Results[1].Status != api.StatusSkipped {
		t.Fatalf("batch result = %#v", result)
	}
}

func TestExecuteBatchRejectsInvalidResults(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "missing results",
			body: `{"status":"ok","results":[]}`,
		},
		{
			name: "wrong index",
			body: `{"status":"ok","results":[{"index":1,"status":"ok"}]}`,
		},
		{
			name: "failed without error",
			body: `{"status":"failed","results":[{"index":0,"status":"failed"}]}`,
		},
		{
			name: "failed without code",
			body: `{"status":"failed","results":[{"index":0,"status":"failed","error":{}}]}`,
		},
		{
			name: "skipped without failure",
			body: `{"status":"failed","results":[{"index":0,"status":"skipped"}]}`,
		},
		{
			name: "ok batch with failed command",
			body: `{"status":"ok","results":[{"index":0,"status":"failed","error":{"code":"internal_error"}}]}`,
		},
		{
			name: "failed batch with only success",
			body: `{"status":"failed","results":[{"index":0,"status":"ok"}]}`,
		},
		{
			name: "invalid overall status",
			body: `{"status":"weird","results":[{"index":0,"status":"ok"}]}`,
		},
		{
			name: "successful result with error",
			body: `{"status":"ok","results":[{"index":0,"status":"ok","error":{"code":"internal_error"}}]}`,
		},
		{
			name: "skipped result with error",
			body: `{"status":"failed","results":[{"index":0,"status":"skipped","error":{"code":"internal_error"}}]}`,
		},
		{
			name: "invalid command status",
			body: `{"status":"ok","results":[{"index":0,"status":"weird"}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			c, err := New(Config{BaseURL: server.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if _, err := c.ExecuteBatch(context.Background(), []api.Command{{Action: api.ActionClick}}); !errors.Is(err, ErrProtocol) {
				t.Fatalf("error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestExecuteBatchRejectsEmptyBatchLocally(t *testing.T) {
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.ExecuteBatch(context.Background(), nil); !errors.Is(err, api.ErrEmptyBatch) {
		t.Fatalf("error = %v, want ErrEmptyBatch", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("server hits = %d, want 0", got)
	}
}

func TestNewRejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{name: "empty base URL", cfg: Config{}},
		{name: "malformed URL", cfg: Config{BaseURL: "http://[::1"}},
		{name: "missing host", cfg: Config{BaseURL: "http:///path"}},
		{name: "unsupported scheme", cfg: Config{BaseURL: "ftp://example.com"}},
		{name: "credentials in URL", cfg: Config{BaseURL: "http://user:pass@example.com"}},
		{name: "query in URL", cfg: Config{BaseURL: "http://example.com?x=1"}},
		{name: "fragment in URL", cfg: Config{BaseURL: "http://example.com#fragment"}},
		{name: "remote HTTP without token", cfg: Config{BaseURL: "http://example.com"}},
		{name: "bearer over remote HTTP", cfg: Config{BaseURL: "http://example.com", BearerToken: "token"}},
		{name: "insecure TLS verification", cfg: Config{BaseURL: "https://example.com", TLSConfig: &tls.Config{InsecureSkipVerify: true}}},
		{name: "bearer with space", cfg: Config{BaseURL: "http://127.0.0.1:3000", BearerToken: "two words"}},
		{name: "bearer with newline", cfg: Config{BaseURL: "http://127.0.0.1:3000", BearerToken: "token\nvalue"}},
		{name: "negative timeout", cfg: Config{BaseURL: "http://127.0.0.1:3000", Timeout: -time.Second}},
		{
			name: "HTTP client and TLS config",
			cfg: Config{
				BaseURL:    "https://example.com",
				HTTPClient: &http.Client{},
				TLSConfig:  &tls.Config{},
			},
		},
		{
			name: "HTTP client and timeout",
			cfg: Config{
				BaseURL:    "http://127.0.0.1:3000",
				HTTPClient: &http.Client{},
				Timeout:    time.Second,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := New(tt.cfg); err == nil {
				t.Fatal("New unexpectedly succeeded")
			}
		})
	}
}

func TestNewAllowsLoopbackBearerAndHTTPS(t *testing.T) {
	for _, baseURL := range []string{
		"http://127.0.0.1:3000",
		"http://localhost:3000",
		"http://[::1]:3000",
		"https://example.com",
	} {
		if _, err := New(Config{BaseURL: baseURL, BearerToken: "token"}); err != nil {
			t.Fatalf("New(%q): %v", baseURL, err)
		}
	}
}

func TestNewTimeoutAndCloseIdleConnections(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:3000"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.httpClient.Timeout != defaultTimeout {
		t.Fatalf("default timeout = %v, want %v", c.httpClient.Timeout, defaultTimeout)
	}

	c, err = New(Config{BaseURL: "http://127.0.0.1:3000", Timeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.httpClient.Timeout != 3*time.Second {
		t.Fatalf("timeout = %v, want 3s", c.httpClient.Timeout)
	}
	c.CloseIdleConnections()
}

func TestInternalTransportDisablesProxy(t *testing.T) {
	for _, cfg := range []Config{
		{BaseURL: "http://127.0.0.1:3000"},
		{BaseURL: "https://example.com", TLSConfig: &tls.Config{}},
	} {
		c, err := New(cfg)
		if err != nil {
			t.Fatalf("New(%+v): %v", cfg, err)
		}
		transport, ok := c.httpClient.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("transport = %T", c.httpClient.Transport)
		}
		if transport.Proxy != nil {
			t.Fatal("transport proxy is configured, want nil")
		}
	}
}

func TestProvidedHTTPClientRedirectsAreDisabled(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetHits.Add(1)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer source.Close()

	provided := &http.Client{}
	c, err := New(Config{BaseURL: source.URL, HTTPClient: provided})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusFound {
		t.Fatalf("error = %v, want APIError 302", err)
	}
	if targetHits.Load() != 0 {
		t.Fatal("provided client followed a redirect")
	}
	if provided.CheckRedirect != nil {
		t.Fatal("New mutated the caller's HTTP client")
	}
}

func TestExecuteBatchRejectsFailureOrdering(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "success after failure",
			body: `{"status":"failed","results":[{"index":0,"status":"failed","error":{"code":"internal_error"}},{"index":1,"status":"ok"}]}`,
		},
		{
			name: "skipped before failure",
			body: `{"status":"failed","results":[{"index":0,"status":"skipped"},{"index":1,"status":"failed","error":{"code":"internal_error"}}]}`,
		},
		{
			name: "multiple failures",
			body: `{"status":"failed","results":[{"index":0,"status":"failed","error":{"code":"internal_error"}},{"index":1,"status":"failed","error":{"code":"internal_error"}}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()

			c, err := New(Config{BaseURL: server.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if _, err := c.ExecuteBatch(context.Background(), []api.Command{{Action: api.ActionClick}, {Action: api.ActionClick}}); !errors.Is(err, ErrProtocol) {
				t.Fatalf("error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestExecuteWithTLSConfig(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer server.Close()

	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	c, err := New(Config{
		BaseURL:   server.URL,
		TLSConfig: &tls.Config{RootCAs: pool},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestExecuteWithProvidedHTTPClient(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestMTLSClientPresentsCertificate(t *testing.T) {
	clientCert, _, _ := generateClientCertificate(t)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "client certificate required", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	server.StartTLS()
	defer server.Close()

	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	c, err := New(Config{
		BaseURL: server.URL,
		TLSConfig: &tls.Config{
			RootCAs:      pool,
			Certificates: []tls.Certificate{clientCert},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
}

func TestNewTLSConfig(t *testing.T) {
	_, certPEM, keyPEM := generateClientCertificate(t)
	dir := t.TempDir()
	caFile := writeTestFile(t, dir, "ca.pem", certPEM)
	certFile := writeTestFile(t, dir, "client.crt", certPEM)
	keyFile := writeTestFile(t, dir, "client.key", keyPEM)

	cfg, err := NewTLSConfig(caFile, certFile, keyFile)
	if err != nil {
		t.Fatalf("NewTLSConfig: %v", err)
	}
	if cfg.RootCAs == nil || len(cfg.Certificates) != 1 || cfg.MinVersion < tls.VersionTLS12 {
		t.Fatalf("unexpected TLS config: %#v", cfg)
	}

	if _, err := NewTLSConfig("", certFile, ""); err == nil {
		t.Fatal("NewTLSConfig accepted a certificate without a key")
	}

	badCA := writeTestFile(t, dir, "bad-ca.pem", []byte("not a certificate"))
	if _, err := NewTLSConfig(badCA, "", ""); err == nil {
		t.Fatal("NewTLSConfig accepted a CA file without certificates")
	}

	if _, err := NewTLSConfig(filepath.Join(dir, "missing-ca.pem"), "", ""); err == nil {
		t.Fatal("NewTLSConfig accepted a missing CA file")
	}

	badKey := writeTestFile(t, dir, "bad.key", []byte("not a key"))
	if _, err := NewTLSConfig("", certFile, badKey); err == nil {
		t.Fatal("NewTLSConfig accepted an invalid key pair")
	}
}

func TestExecuteNilContext(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:3000"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	//lint:ignore SA1012 explicit nil context is the behaviour under test.
	if _, err := c.Execute(nil, api.Command{Action: api.ActionClick}); err == nil {
		t.Fatal("Execute accepted a nil context")
	}
}

func TestExecuteCanceledContext(t *testing.T) {
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Execute(ctx, api.Command{Action: api.ActionClick}); err == nil {
		t.Fatal("Execute succeeded with a canceled context")
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("server hits = %d, want 0", got)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type errorReadCloser struct{}

func (errorReadCloser) Read([]byte) (int, error) {
	return 0, errors.New("synthetic read failure")
}

func (errorReadCloser) Close() error { return nil }

func TestExecuteResponseReadError(t *testing.T) {
	httpClient := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       errorReadCloser{},
		}, nil
	})}

	c, err := New(Config{BaseURL: "http://127.0.0.1:3000", HTTPClient: httpClient})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); err == nil || !strings.Contains(err.Error(), "synthetic read failure") {
		t.Fatalf("error = %v, want the read failure", err)
	}
}

func generateClientCertificate(t *testing.T) (tls.Certificate, []byte, []byte) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "rbee-client-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("load key pair: %v", err)
	}
	return certificate, certPEM, keyPEM
}

func writeTestFile(t *testing.T, dir, name string, contents []byte) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestLeaseMethodsRejectInvalidIDs(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:3000"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	if _, err := c.RenewLease(ctx, ""); !errors.Is(err, ErrLeaseRequired) {
		t.Fatalf("RenewLease empty error = %v", err)
	}
	if _, err := c.ReleaseLease(ctx, ""); !errors.Is(err, ErrLeaseRequired) {
		t.Fatalf("ReleaseLease empty error = %v", err)
	}
	if _, err := c.LeaseStatus(ctx, ""); !errors.Is(err, ErrLeaseRequired) {
		t.Fatalf("LeaseStatus empty error = %v", err)
	}
	if _, err := c.RenewLease(ctx, "bad lease"); err == nil {
		t.Fatal("RenewLease accepted an invalid id")
	}
}

func TestV2ClientProtocolErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/sessions":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{}`)
		case "/v2/geometry":
			_, _ = io.WriteString(w, `{}`)
		case "/v2/capabilities":
			_, _ = io.WriteString(w, `{}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.AcquireLease(context.Background()); !errors.Is(err, ErrProtocol) {
		t.Fatalf("AcquireLease error = %v, want ErrProtocol", err)
	}
	if _, err := c.Geometry(context.Background()); !errors.Is(err, ErrProtocol) {
		t.Fatalf("Geometry error = %v, want ErrProtocol", err)
	}
	if _, err := c.Capabilities(context.Background()); !errors.Is(err, ErrProtocol) {
		t.Fatalf("Capabilities error = %v, want ErrProtocol", err)
	}
}

func TestV2BatchRequiresLease(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:3000"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.ExecuteBatchV2(context.Background(), []api.Command{{Action: api.ActionClick}}); !errors.Is(err, ErrLeaseRequired) {
		t.Fatalf("ExecuteBatchV2 error = %v", err)
	}
	leased, err := c.WithLease("lease-1")
	if err != nil {
		t.Fatalf("WithLease: %v", err)
	}
	if _, err := leased.ExecuteV2WithRequestID(context.Background(), api.Command{Action: api.ActionClick}, "bad request"); err == nil {
		t.Fatal("invalid request id was accepted")
	}
}

func TestRetryAfterOverflowIsClamped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "999999999999999999999999")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"rate_limited","message":"too many requests"}}`)
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.RetryAfter != 24*time.Hour {
		t.Fatalf("RetryAfter = %v, want 24h", apiErr.RetryAfter)
	}
}

func TestLeaseDescriptorValidation(t *testing.T) {
	tests := []struct {
		name     string
		lease    api.LeaseDescriptor
		expected string
		state    api.OutcomeStatus
	}{
		{name: "valid", lease: api.LeaseDescriptor{LeaseID: "lease-1", DesktopID: "vdi-1", InstanceID: "i-1", Generation: 1, State: "leased", ExpiresAt: "2026-12-11T15:04:05Z"}, expected: "lease-1", state: "leased"},
		{name: "wrong id", lease: api.LeaseDescriptor{LeaseID: "lease-2", DesktopID: "vdi-1", InstanceID: "i-1", Generation: 1, State: "leased", ExpiresAt: "2026-12-11T15:04:05Z"}, expected: "lease-1", state: "leased"},
		{name: "wrong state", lease: api.LeaseDescriptor{LeaseID: "lease-1", DesktopID: "vdi-1", InstanceID: "i-1", Generation: 1, State: "released", ExpiresAt: "2026-12-11T15:04:05Z"}, expected: "lease-1", state: "leased"},
		{name: "bad expiry", lease: api.LeaseDescriptor{LeaseID: "lease-1", DesktopID: "vdi-1", InstanceID: "i-1", Generation: 1, State: "leased", ExpiresAt: "soon"}, expected: "lease-1", state: "leased"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateLeaseDescriptor(test.lease, test.expected, test.state)
			if test.name == "valid" {
				if err != nil {
					t.Fatalf("valid lease rejected: %v", err)
				}
			} else if !errors.Is(err, ErrProtocol) {
				t.Fatalf("validation error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestOutcomeValidationRejectsInconsistentFields(t *testing.T) {
	tests := []api.ExecutionOutcome{
		{Status: api.OutcomeStatusCompleted, Effect: api.OutcomeEffectDispatched, Completed: 1, Total: 1, FailedIndex: -1, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1},
		{Status: api.OutcomeStatusFailed, Effect: api.OutcomeEffectUnknown, Completed: 2, Total: 1, FailedIndex: 0, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1, ErrorCode: api.ErrorInternal},
		{Status: api.OutcomeStatusFailed, Effect: api.OutcomeEffectUnknown, Completed: 1, Total: 2, FailedIndex: 3, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1, ErrorCode: api.ErrorInternal},
		{Status: api.OutcomeStatusFailed, Effect: api.OutcomeEffectUnknown, Completed: 1, Total: 2, FailedIndex: 0, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1},
		{Status: api.OutcomeStatusCompleted, Effect: api.OutcomeEffectDispatched, Completed: 1, Total: 2, FailedIndex: -1, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1},
		{Status: api.OutcomeStatusFailed, Effect: api.OutcomeEffectDispatched, Completed: 1, Total: 2, FailedIndex: 1, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1, ErrorCode: api.ErrorInternal},
		{Status: api.OutcomeStatusFailed, Effect: api.OutcomeEffectNotStarted, Completed: 1, Total: 2, FailedIndex: 1, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1, ErrorCode: api.ErrorInternal},
		{Status: api.OutcomeStatusFailed, Effect: api.OutcomeEffectPartial, Completed: 0, Total: 2, FailedIndex: 1, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1, ErrorCode: api.ErrorInternal},
		{Status: api.OutcomeStatusCompleted, Effect: api.OutcomeEffectDispatched, Completed: 1, Total: 1, FailedIndex: -1, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1, ErrorCode: api.ErrorInternal},
		{Status: api.OutcomeStatusCompleted, Effect: api.OutcomeEffectDispatched, Completed: 0, Total: 0, FailedIndex: -1, InstanceID: "i-1", LeaseID: "lease-1", LeaseGeneration: 1},
	}
	for i, outcome := range tests {
		if i == 0 {
			if err := validateOutcomeFields(outcome); err != nil {
				t.Fatalf("valid outcome rejected: %v", err)
			}
			continue
		}
		if err := validateOutcomeFields(outcome); !errors.Is(err, ErrProtocol) {
			t.Fatalf("outcome %d error = %v, want ErrProtocol", i, err)
		}
	}
}

func TestOutcomeFailedCarriesErrorCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"request_id":"request-123","status":"failed","effect":"unknown","completed":1,"total":2,"failed_index":1,"error_code":"internal_error","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}`)
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	outcome, err := c.Outcome(context.Background(), "request-123")
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.ErrorCode != api.ErrorInternal || outcome.Status != string(api.OutcomeStatusFailed) {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestExecuteV2TypedFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"stale_geometry","message":"stale"},"outcome":{"status":"failed","effect":"not_started","completed":0,"total":1,"failed_index":0,"error_code":"stale_geometry","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`)
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	command := api.Command{Action: api.ActionMoveMouse}
	command.SetTarget(1, 2)
	command.SetExpectedGeneration(1)
	_, err = c.ExecuteV2(context.Background(), command)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != api.ErrorStaleGeometry || apiErr.Outcome == nil || apiErr.Outcome.ErrorCode != api.ErrorStaleGeometry {
		t.Fatalf("ExecuteV2 error = %v", err)
	}
}

func TestExecuteV2RejectsOutcomeIdentityMismatch(t *testing.T) {
	tests := []struct {
		name     string
		outcome  string
		request  string
		commands []api.Command
	}{
		{
			name:    "lease",
			outcome: `{"status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"instance_id":"i-1","lease_id":"other-lease","lease_generation":1}`,
		},
		{
			name:    "total",
			outcome: `{"status":"completed","effect":"dispatched","completed":2,"total":2,"failed_index":-1,"instance_id":"i-1","lease_id":"lease-1","lease_generation":1}`,
		},
		{
			name:    "request id",
			outcome: `{"status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"request_id":"other","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}`,
			request: "request-1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"ok","outcome":`+tt.outcome+`}`)
			}))
			defer server.Close()
			c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.ExecuteV2WithRequestID(context.Background(), api.Command{Action: api.ActionClick}, tt.request)
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("ExecuteV2 error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestExecuteV2ErrorOutcomeIdentityMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"stale_geometry","message":"stale"},"outcome":{"status":"failed","effect":"not_started","completed":0,"total":1,"failed_index":0,"error_code":"stale_geometry","instance_id":"i-1","lease_id":"other-lease","lease_generation":1}}`)
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick})
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("ExecuteV2 error = %v, want ErrProtocol", err)
	}
}

func TestExecuteBatchV2RejectsInconsistentOutcome(t *testing.T) {
	tests := []struct {
		name   string
		result string
	}{
		{
			name:   "ok results with failed outcome",
			result: `{"status":"ok","results":[{"index":0,"status":"ok"},{"index":1,"status":"ok"}],"outcome":{"status":"failed","effect":"partial","completed":1,"total":2,"failed_index":1,"error_code":"internal_error","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`,
		},
		{
			name:   "failed index disagrees",
			result: `{"status":"failed","results":[{"index":0,"status":"failed","error":{"code":"internal_error","message":"internal error"}},{"index":1,"status":"skipped"}],"outcome":{"status":"failed","effect":"not_started","completed":0,"total":2,"failed_index":1,"error_code":"internal_error","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.result)
			}))
			defer server.Close()
			c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.ExecuteBatchV2(context.Background(), []api.Command{
				{Action: api.ActionClick},
				{Action: api.ActionClick},
			})
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("ExecuteBatchV2 error = %v, want ErrProtocol", err)
			}
		})
	}
}

func testLeaseDescriptor() api.LeaseDescriptor {
	return api.LeaseDescriptor{
		LeaseID:    "lease-1",
		DesktopID:  "desktop-1",
		InstanceID: "instance-1",
		Generation: 3,
		State:      "leased",
		ExpiresAt:  "2026-12-14T12:00:00Z",
	}
}

func TestWithLeaseBindingValidatesDescriptor(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:3000"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	bound, err := c.WithLeaseBinding(testLeaseDescriptor())
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}
	if bound.LeaseID() != "lease-1" {
		t.Fatalf("lease id = %q", bound.LeaseID())
	}
	bad := testLeaseDescriptor()
	bad.State = "released"
	if _, err := c.WithLeaseBinding(bad); !errors.Is(err, ErrProtocol) {
		t.Fatalf("released descriptor error = %v, want ErrProtocol", err)
	}
}

func TestBoundClientRejectsOutcomeIdentityMismatch(t *testing.T) {
	tests := []struct {
		name    string
		outcome string
	}{
		{
			name:    "instance",
			outcome: `{"status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"instance_id":"other-instance","lease_id":"lease-1","lease_generation":3}`,
		},
		{
			name:    "generation",
			outcome: `{"status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"instance_id":"instance-1","lease_id":"lease-1","lease_generation":4}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"ok","outcome":`+tt.outcome+`}`)
			}))
			defer server.Close()
			c, err := New(Config{BaseURL: server.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			bound, err := c.WithLeaseBinding(testLeaseDescriptor())
			if err != nil {
				t.Fatalf("WithLeaseBinding: %v", err)
			}
			if _, err := bound.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick}); !errors.Is(err, ErrProtocol) {
				t.Fatalf("ExecuteV2 error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestBoundClientGeometryIdentity(t *testing.T) {
	tests := []struct {
		name     string
		geometry string
		wantErr  bool
	}{
		{
			name:     "matching",
			geometry: `{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":2}`,
		},
		{
			name:     "instance",
			geometry: `{"desktop_id":"desktop-1","instance_id":"other","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":2}`,
			wantErr:  true,
		},
		{
			name:     "desktop",
			geometry: `{"desktop_id":"other","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":2}`,
			wantErr:  true,
		},
		{
			name:     "generation",
			geometry: `{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":0}`,
			wantErr:  true,
		},
		{
			name:     "bounds",
			geometry: `{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":0,"height":600},"geometry_generation":2}`,
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.geometry)
			}))
			defer server.Close()
			c, err := New(Config{BaseURL: server.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			bound, err := c.WithLeaseBinding(testLeaseDescriptor())
			if err != nil {
				t.Fatalf("WithLeaseBinding: %v", err)
			}
			_, err = bound.Geometry(context.Background())
			if tt.wantErr {
				if !errors.Is(err, ErrProtocol) {
					t.Fatalf("Geometry error = %v, want ErrProtocol", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Geometry: %v", err)
			}
		})
	}
}

func TestBoundClientCapabilitiesIdentity(t *testing.T) {
	tests := []struct {
		name         string
		capabilities string
		wantErr      bool
	}{
		{
			name:         "matching",
			capabilities: `{"instance_id":"instance-1","desktop_id":"desktop-1","api_versions":["v2"]}`,
		},
		{
			name:         "instance",
			capabilities: `{"instance_id":"other","desktop_id":"desktop-1","api_versions":["v2"]}`,
			wantErr:      true,
		},
		{
			name:         "desktop",
			capabilities: `{"instance_id":"instance-1","desktop_id":"other","api_versions":["v2"]}`,
			wantErr:      true,
		},
		{
			name:         "no v2",
			capabilities: `{"instance_id":"instance-1","desktop_id":"desktop-1","api_versions":["v1"]}`,
			wantErr:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.capabilities)
			}))
			defer server.Close()
			c, err := New(Config{BaseURL: server.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			bound, err := c.WithLeaseBinding(testLeaseDescriptor())
			if err != nil {
				t.Fatalf("WithLeaseBinding: %v", err)
			}
			_, err = bound.Capabilities(context.Background())
			if tt.wantErr {
				if !errors.Is(err, ErrProtocol) {
					t.Fatalf("Capabilities error = %v, want ErrProtocol", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Capabilities: %v", err)
			}
		})
	}
}

func TestOutcomeRejectsUnsolicitedRequestID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","outcome":{"status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"request_id":"unexpected","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`)
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("ExecuteV2 error = %v, want ErrProtocol", err)
	}
}

func TestErrorEnvelopeRejectsInconsistentOutcome(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "code mismatch",
			status: http.StatusConflict,
			body:   `{"error":{"code":"stale_geometry","message":"stale"},"outcome":{"status":"failed","effect":"not_started","completed":0,"total":1,"failed_index":0,"error_code":"internal_error","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`,
		},
		{
			name:   "status mismatch",
			status: http.StatusInternalServerError,
			body:   `{"error":{"code":"stale_geometry","message":"stale"},"outcome":{"status":"failed","effect":"not_started","completed":0,"total":1,"failed_index":0,"error_code":"stale_geometry","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`,
		},
		{
			name:   "completed in error",
			status: http.StatusConflict,
			body:   `{"error":{"code":"stale_geometry","message":"stale"},"outcome":{"status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer server.Close()
			c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick})
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("ExecuteV2 error = %v, want ErrProtocol", err)
			}
		})
	}
}

func TestBatchFailedResultCodeMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"failed","results":[{"index":0,"status":"failed","error":{"code":"internal_error","message":"internal error"}},{"index":1,"status":"skipped"}],"outcome":{"status":"failed","effect":"not_started","completed":0,"total":2,"failed_index":0,"error_code":"stale_geometry","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`)
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.ExecuteBatchV2(context.Background(), []api.Command{{Action: api.ActionClick}, {Action: api.ActionClick}}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("ExecuteBatchV2 error = %v, want ErrProtocol", err)
	}
}

func TestOutcomeRemainsPrincipalWideForBoundClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"request_id":"request-old","status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"instance_id":"instance-old","lease_id":"lease-old","lease_generation":9}`)
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	bound, err := c.WithLeaseBinding(testLeaseDescriptor())
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}
	outcome, err := bound.Outcome(context.Background(), "request-old")
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.LeaseID != "lease-old" || outcome.LeaseGeneration != 9 {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestExecuteV2Scroll(t *testing.T) {
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/commands" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","outcome":{"status":"completed","effect":"dispatched","completed":1,"total":1,"failed_index":-1,"instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`)
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := c.ExecuteV2(context.Background(), api.NewScrollCommand(0, 3))
	if err != nil {
		t.Fatalf("ExecuteV2: %v", err)
	}
	if result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusCompleted {
		t.Fatalf("result = %#v", result)
	}
	if received["action"] != "scroll" || received["dx"] != float64(0) || received["dy"] != float64(3) {
		t.Fatalf("wire body = %#v", received)
	}
}

func TestLegacyClientRejectsScroll(t *testing.T) {
	c, err := New(Config{BaseURL: "http://127.0.0.1:3000"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Execute(context.Background(), api.NewScrollCommand(0, 1)); !errors.Is(err, api.ErrUnknownAction) {
		t.Fatalf("v1 Execute error = %v, want ErrUnknownAction", err)
	}
	if _, err := c.ExecuteBatch(context.Background(), []api.Command{api.NewScrollCommand(0, 1)}); !errors.Is(err, api.ErrUnknownAction) {
		t.Fatalf("v1 ExecuteBatch error = %v, want ErrUnknownAction", err)
	}
}

func TestScrollCapabilitiesMetadata(t *testing.T) {
	tests := []struct {
		name         string
		capabilities string
		wantErr      bool
	}{
		{
			name:         "old server without scroll",
			capabilities: `{"instance_id":"i-1","desktop_id":"d-1","api_versions":["v2"],"actions":["moveMouse","click","right_click","type","keyTap"]}`,
		},
		{
			name:         "new server with scroll",
			capabilities: `{"instance_id":"i-1","desktop_id":"d-1","api_versions":["v2"],"actions":["moveMouse","click","right_click","scroll","type","keyTap"],"scroll_unit":"wheel_detent","max_scroll_magnitude":10}`,
		},
		{
			name:         "action without metadata",
			capabilities: `{"instance_id":"i-1","desktop_id":"d-1","api_versions":["v2"],"actions":["scroll"]}`,
			wantErr:      true,
		},
		{
			name:         "metadata without action",
			capabilities: `{"instance_id":"i-1","desktop_id":"d-1","api_versions":["v2"],"actions":["click"],"scroll_unit":"wheel_detent","max_scroll_magnitude":10}`,
			wantErr:      true,
		},
		{
			name:         "wrong unit",
			capabilities: `{"instance_id":"i-1","desktop_id":"d-1","api_versions":["v2"],"actions":["scroll"],"scroll_unit":"pixels","max_scroll_magnitude":10}`,
			wantErr:      true,
		},
		{
			name:         "zero maximum",
			capabilities: `{"instance_id":"i-1","desktop_id":"d-1","api_versions":["v2"],"actions":["scroll"],"scroll_unit":"wheel_detent","max_scroll_magnitude":0}`,
			wantErr:      true,
		},
		{
			name:         "over hard maximum",
			capabilities: `{"instance_id":"i-1","desktop_id":"d-1","api_versions":["v2"],"actions":["scroll"],"scroll_unit":"wheel_detent","max_scroll_magnitude":10001}`,
			wantErr:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.capabilities)
			}))
			defer server.Close()
			c, err := New(Config{BaseURL: server.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.Capabilities(context.Background())
			if tt.wantErr {
				if !errors.Is(err, ErrProtocol) {
					t.Fatalf("Capabilities error = %v, want ErrProtocol", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Capabilities: %v", err)
			}
		})
	}
}

func validFocusJSON(state string) string {
	if state == api.FocusStateKnown {
		return `{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":2,"focus_state":"known","focus_token":"` + strings.Repeat("ab", 32) + `","focused_window_bounds":{"x":-10,"y":20,"width":300,"height":200}}`
	}
	return `{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":2,"focus_state":"` + state + `"}`
}

func TestFocusValidStatesAndBinding(t *testing.T) {
	for _, state := range []string{api.FocusStateKnown, api.FocusStateNone, api.FocusStateUnknown} {
		t.Run(state, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v2/focus" {
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, validFocusJSON(state))
			}))
			defer server.Close()
			c, err := New(Config{BaseURL: server.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			obs, err := c.Focus(context.Background())
			if err != nil {
				t.Fatalf("Focus: %v", err)
			}
			if obs.FocusState != state || obs.GeometryGeneration != 2 {
				t.Fatalf("obs = %#v", obs)
			}
			if state == api.FocusStateKnown {
				if obs.FocusToken == nil || obs.FocusedWindowBounds == nil ||
					obs.FocusedWindowBounds.X != -10 {
					t.Fatalf("known obs = %#v", obs)
				}
			} else if obs.FocusToken != nil || obs.FocusedWindowBounds != nil {
				t.Fatalf("optional fields present for %s: %#v", state, obs)
			}
		})
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, validFocusJSON(api.FocusStateKnown))
	}))
	defer server.Close()
	base, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	bound, err := base.WithLeaseBinding(testLeaseDescriptor())
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}
	if _, err := bound.Focus(context.Background()); err != nil {
		t.Fatalf("bound Focus: %v", err)
	}
}

func TestFocusRejectsMalformedResponses(t *testing.T) {
	goodToken := strings.Repeat("ab", 32)
	cases := []string{
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":0,"focus_state":"known","focus_token":"` + goodToken + `","focused_window_bounds":{"x":0,"y":0,"width":10,"height":10}}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":-1,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"none"}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":0,"height":600},"geometry_generation":1,"focus_state":"none"}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"known","focus_token":"` + goodToken + `"}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"known","focused_window_bounds":{"x":0,"y":0,"width":10,"height":10}}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"known","focus_token":"` + strings.ToUpper(goodToken) + `","focused_window_bounds":{"x":0,"y":0,"width":10,"height":10}}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"known","focus_token":"` + goodToken + `","focused_window_bounds":{"x":0,"y":0,"width":0,"height":10}}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"known","focus_token":null,"focused_window_bounds":{"x":0,"y":0,"width":10,"height":10}}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"known","focus_token":"` + goodToken + `","focused_window_bounds":null}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"none","focus_token":"` + goodToken + `"}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"unknown","focused_window_bounds":{"x":0,"y":0,"width":10,"height":10}}`,
		`{"desktop_id":"desktop-1","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"bogus"}`,
		`{"desktop_id":"","instance_id":"instance-1","display_bounds":{"x":0,"y":0,"width":800,"height":600},"geometry_generation":1,"focus_state":"none"}`,
	}
	for i, body := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}))
		c, err := New(Config{BaseURL: server.URL})
		if err != nil {
			server.Close()
			t.Fatalf("case %d New: %v", i, err)
		}
		if _, err := c.Focus(context.Background()); !errors.Is(err, ErrProtocol) {
			server.Close()
			t.Fatalf("case %d error = %v, want ErrProtocol", i, err)
		}
		server.Close()
	}

	// Bound identity mismatch is rejected.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, strings.Replace(validFocusJSON(api.FocusStateKnown), "instance-1", "other-instance", 1))
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	bound, err := c.WithLeaseBinding(testLeaseDescriptor())
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}
	if _, err := bound.Focus(context.Background()); !errors.Is(err, ErrProtocol) {
		t.Fatalf("bound mismatch error = %v, want ErrProtocol", err)
	}
}

func TestFocusCapabilitiesCoherence(t *testing.T) {
	tests := []struct {
		name string
		cap  string
		err  bool
	}{
		{name: "old server", cap: `{"instance_id":"i","desktop_id":"d","api_versions":["v2"],"actions":["click"]}`},
		{name: "observation without guard", cap: `{"instance_id":"i","desktop_id":"d","api_versions":["v2"],"actions":["click"],"focus_observation":true}`},
		{name: "observation and guard", cap: `{"instance_id":"i","desktop_id":"d","api_versions":["v2"],"actions":["click"],"focus_observation":true,"focus_guard":true}`},
		{name: "guard without observation", cap: `{"instance_id":"i","desktop_id":"d","api_versions":["v2"],"actions":["click"],"focus_guard":true}`, err: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tt.cap)
			}))
			defer server.Close()
			c, _ := New(Config{BaseURL: server.URL})
			_, err := c.Capabilities(context.Background())
			if tt.err && !errors.Is(err, ErrProtocol) {
				t.Fatalf("error = %v, want ErrProtocol", err)
			}
			if !tt.err && err != nil {
				t.Fatalf("Capabilities: %v", err)
			}
		})
	}
}

func TestBoundLeaseDescriptorMismatch(t *testing.T) {
	baseDescriptor := testLeaseDescriptor()
	tests := []struct {
		name   string
		mutate func(*api.LeaseDescriptor)
		err    bool
		call   func(*Client) error
	}{
		{name: "renew matching", call: func(c *Client) error {
			_, err := c.RenewLease(context.Background(), baseDescriptor.LeaseID)
			return err
		}},
		{name: "renew instance", mutate: func(l *api.LeaseDescriptor) { l.InstanceID = "other" }, err: true, call: func(c *Client) error {
			_, err := c.RenewLease(context.Background(), baseDescriptor.LeaseID)
			return err
		}},
		{name: "status desktop", mutate: func(l *api.LeaseDescriptor) { l.DesktopID = "other" }, err: true, call: func(c *Client) error {
			_, err := c.LeaseStatus(context.Background(), baseDescriptor.LeaseID)
			return err
		}},
		{name: "release generation", mutate: func(l *api.LeaseDescriptor) { l.Generation++ }, err: true, call: func(c *Client) error {
			_, err := c.ReleaseLease(context.Background(), baseDescriptor.LeaseID)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			descriptor := baseDescriptor
			if tt.mutate != nil {
				tt.mutate(&descriptor)
			}
			if tt.name == "release matching" || tt.name == "release generation" {
				descriptor.State = "released"
			}
			raw, err := json.Marshal(descriptor)
			if err != nil {
				t.Fatalf("marshal descriptor: %v", err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v2/sessions/"+baseDescriptor.LeaseID &&
					r.URL.Path != "/v2/sessions/"+baseDescriptor.LeaseID+"/lease" {
					http.Error(w, "unexpected path", http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(raw)
			}))
			defer server.Close()
			c, err := New(Config{BaseURL: server.URL})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			bound, err := c.WithLeaseBinding(baseDescriptor)
			if err != nil {
				t.Fatalf("WithLeaseBinding: %v", err)
			}
			err = tt.call(bound)
			if tt.err {
				if !errors.Is(err, ErrProtocol) {
					t.Fatalf("error = %v, want ErrProtocol", err)
				}
			} else if err != nil {
				t.Fatalf("call: %v", err)
			}
		})
	}
}

func TestStaleFocusOutcomeHTTPAndBatchValidation(t *testing.T) {
	body := `{"error":{"code":"stale_focus","message":"stale"},"outcome":{"status":"failed","effect":"not_started","completed":0,"total":1,"failed_index":0,"error_code":"stale_focus","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	c, err := New(Config{BaseURL: server.URL, LeaseID: "lease-1"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	command := api.Command{Action: api.ActionType, Value: "a"}
	command.SetExpectedFocus(strings.Repeat("ab", 32))
	_, err = c.ExecuteV2(context.Background(), command)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict ||
		apiErr.Code != api.ErrorStaleFocus || apiErr.Outcome == nil ||
		apiErr.Outcome.ErrorCode != api.ErrorStaleFocus {
		t.Fatalf("stale focus error = %#v / %v", apiErr, err)
	}

	// Wrong HTTP status for stale_focus outcome is a protocol violation.
	badStatus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, body)
	}))
	defer badStatus.Close()
	c2, _ := New(Config{BaseURL: badStatus.URL, LeaseID: "lease-1"})
	if _, err := c2.ExecuteV2(context.Background(), command); !errors.Is(err, ErrProtocol) {
		t.Fatalf("bad status error = %v, want ErrProtocol", err)
	}

	// Consistent failed batch with stale_focus is accepted.
	batchServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"failed","results":[{"index":0,"status":"failed","error":{"code":"stale_focus","message":"stale"}},{"index":1,"status":"skipped"}],"outcome":{"status":"failed","effect":"not_started","completed":0,"total":2,"failed_index":0,"error_code":"stale_focus","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}}`)
	}))
	defer batchServer.Close()
	c3, _ := New(Config{BaseURL: batchServer.URL, LeaseID: "lease-1"})
	if _, err := c3.ExecuteBatchV2(context.Background(), []api.Command{{Action: api.ActionClick}, {Action: api.ActionClick}}); err != nil {
		t.Fatalf("consistent failed batch: %v", err)
	}
}

func TestFocusValidationDoesNotLeakToken(t *testing.T) {
	badToken := "BADTOKENSHOULDNOTLEAK"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"desktop_id":"d","instance_id":"i","display_bounds":{"x":0,"y":0,"width":10,"height":10},"geometry_generation":1,"focus_state":"known","focus_token":"`+badToken+`","focused_window_bounds":{"x":0,"y":0,"width":5,"height":5}}`)
	}))
	defer server.Close()
	c, _ := New(Config{BaseURL: server.URL})
	_, err := c.Focus(context.Background())
	if !errors.Is(err, ErrProtocol) || strings.Contains(err.Error(), badToken) {
		t.Fatalf("error = %v, want ErrProtocol without token", err)
	}
}

func TestOutcomeLookupAcceptsStaleFocusCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"request_id":"request-stale","status":"failed","effect":"not_started","completed":0,"total":1,"failed_index":0,"error_code":"stale_focus","instance_id":"i-1","lease_id":"lease-1","lease_generation":1}`)
	}))
	defer server.Close()
	c, _ := New(Config{BaseURL: server.URL})
	outcome, err := c.Outcome(context.Background(), "request-stale")
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.ErrorCode != api.ErrorStaleFocus || outcome.Status != string(api.OutcomeStatusFailed) {
		t.Fatalf("outcome = %#v", outcome)
	}
}
