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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/ratelimit"
	"github.com/pzaino/RBee/internal/security"

	"golang.org/x/time/rate"
)

func bearerIdentityAuthenticator(*http.Request) (security.Principal, error) {
	return security.Principal{
		ID:       "test-principal",
		Desktops: []string{testDesktopID},
		Scopes:   []string{security.ScopeInputMouse, security.ScopeInputKeyboard},
	}, nil
}

func serveCommandWithToken(t *testing.T, s *Server, token, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	attachTestLease(t, s, req)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func TestPreAuthLimitRejectsBeforeAuthentication(t *testing.T) {
	backend := desktopfake.New()
	admission := &fakeAdmission{}
	var authCalls atomic.Int64
	auth := security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		authCalls.Add(1)
		return security.Principal{
			ID:       "test-principal",
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeInputMouse},
		}, nil
	})
	s := newTestServerWithAuth(t, backend, admission, auth)

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"click"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:4567"
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusTooManyRequests)
	}
	if got := authCalls.Load(); got != 0 {
		t.Fatalf("authenticator calls = %d, want 0 before pre-auth admission", got)
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called after pre-auth rejection: %v", ops)
	}
	preAuthKeys, _ := admission.keys()
	if !slices.Equal(preAuthKeys, []string{"203.0.113.7"}) {
		t.Fatalf("pre-auth keys = %v, want the connection source", preAuthKeys)
	}
}

func TestAuthenticationFailureSkipsPostAuthBudgets(t *testing.T) {
	admission := permissiveAdmission()
	s := newTestServerWithAuth(t, desktopfake.New(), admission, security.AuthenticatorFunc(denyAuthenticator))

	rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusUnauthorized)
	}

	preAuth, principal, global := admission.counts()
	if preAuth != 1 {
		t.Fatalf("pre-auth calls = %d, want 1", preAuth)
	}
	if principal != 0 || global != 0 {
		t.Fatalf("post-auth calls = principal %d, global %d; want 0", principal, global)
	}
}

func TestForwardedHeadersDoNotSelectPreAuthKey(t *testing.T) {
	admission := permissiveAdmission()
	s := newTestServer(t, desktopfake.New(), admission)

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"click"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:4567"
	attachTestLease(t, s, req)
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	req.Header.Set("X-Real-IP", "198.51.100.10")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	preAuthKeys, _ := admission.keys()
	if !slices.Equal(preAuthKeys, []string{"203.0.113.7"}) {
		t.Fatalf("pre-auth keys = %v, want the connection source", preAuthKeys)
	}
}

func TestPrincipalBudgetsAreIndependentOverHTTP(t *testing.T) {
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(0.000001),
		PerPrincipalBurst:     1,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}

	auth := security.AuthenticatorFunc(func(r *http.Request) (security.Principal, error) {
		identity := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if identity == "" {
			return security.Principal{}, errors.New("missing identity")
		}
		return security.Principal{
			ID:       identity,
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeInputMouse},
		}, nil
	})
	backend := desktopfake.New()
	s := newTestServerWithAuth(t, backend, limits, auth)

	if rr := serveCommandWithToken(t, s, "engine-alpha", `{"action":"click"}`); rr.Code != http.StatusOK {
		t.Fatalf("alpha first status = %d, want %d", rr.Code, http.StatusOK)
	}
	if rr := serveCommandWithToken(t, s, "engine-alpha", `{"action":"click"}`); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("alpha second status = %d, want %d", rr.Code, http.StatusTooManyRequests)
	}
	if rr := serveCommandWithToken(t, s, "engine-beta", `{"action":"click"}`); rr.Code != http.StatusOK {
		t.Fatalf("beta first status = %d, want %d", rr.Code, http.StatusOK)
	}
	if ops := inputOperations(backend); len(ops) != 2 {
		t.Fatalf("backend operations = %d, want 2 successful commands", len(ops))
	}
}

func TestGlobalBudgetIsSharedOverHTTP(t *testing.T) {
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(1_000_000),
		PerPrincipalBurst:     1000,
		GlobalPerSecond:       rate.Limit(0.000001),
		GlobalBurst:           1,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}

	auth := security.AuthenticatorFunc(func(r *http.Request) (security.Principal, error) {
		identity := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if identity == "" {
			return security.Principal{}, errors.New("missing identity")
		}
		return security.Principal{
			ID:       identity,
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeInputMouse},
		}, nil
	})
	backend := desktopfake.New()
	s := newTestServerWithAuth(t, backend, limits, auth)

	if rr := serveCommandWithToken(t, s, "engine-alpha", `{"action":"click"}`); rr.Code != http.StatusOK {
		t.Fatalf("alpha status = %d, want %d", rr.Code, http.StatusOK)
	}
	if rr := serveCommandWithToken(t, s, "engine-beta", `{"action":"click"}`); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("beta status = %d, want %d", rr.Code, http.StatusTooManyRequests)
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("backend operations = %d, want 1", len(ops))
	}
}

func TestPrincipalRateLimitLogIsStructured(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	admission := &fakeAdmission{preAuthAllowed: true, principalAllowed: false, globalAllowed: true}

	backend := desktopfake.New()
	exec := newTestExecutor(t, backend)
	s, err := New(exec, admission, logger, security.AuthenticatorFunc(bearerIdentityAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusTooManyRequests)
	}

	_, principal, global := admission.counts()
	if principal != 1 || global != 0 {
		t.Fatalf("admission calls = principal %d, global %d; want 1 and 0", principal, global)
	}

	logged := logBuf.String()
	for _, want := range []string{`"msg":"rate limit exceeded"`, `"scope":"principal"`, `"principal":"test-principal"`} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log %q does not contain %q", logged, want)
		}
	}
	if strings.Contains(logged, "click") {
		t.Fatalf("rate-limit log contains request data: %q", logged)
	}
}

func TestRequestSourceUsesConnectionAddress(t *testing.T) {
	tests := []struct {
		remoteAddr string
		want       string
	}{
		{remoteAddr: "192.0.2.1:1234", want: "192.0.2.1"},
		{remoteAddr: "[2001:db8::1]:443", want: "2001:db8::1"},
		{remoteAddr: "not-a-host-port", want: "not-a-host-port"},
		{remoteAddr: "", want: "unknown"},
	}

	for _, tt := range tests {
		req := httptest.NewRequest(http.MethodPost, "/v1/rb", nil)
		req.RemoteAddr = tt.remoteAddr
		if got := requestSource(req); got != tt.want {
			t.Fatalf("requestSource(%q) = %q, want %q", tt.remoteAddr, got, tt.want)
		}
	}
}

func TestChargeWorkReportsDenialStage(t *testing.T) {
	admission := permissiveAdmission()
	admission.globalAllowed = false
	s := newTestServer(t, desktopfake.New(), admission)

	var stage string
	deniedWork := 0
	charger := s.chargeWork("engine-1", &stage, &deniedWork)
	if err := charger(2); !errors.Is(err, errWorkDenied) {
		t.Fatalf("charger error = %v, want errWorkDenied", err)
	}
	if stage != "global" {
		t.Fatalf("denial stage = %q, want %q", stage, "global")
	}
	if deniedWork != 2 {
		t.Fatalf("denied work = %d, want 2", deniedWork)
	}
}

func TestBatchAdmissionChargesCommandCount(t *testing.T) {
	backend := desktopfake.New()
	admission := permissiveAdmission()
	s := newTestServer(t, backend, admission)
	rr := serveBatch(t, s, `{"commands":[{"action":"moveMouse","x":1,"y":2},{"action":"click"}]}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if got := admission.work(); !slices.Equal(got, []int{2}) {
		t.Fatalf("work charges = %v, want [2]", got)
	}
}

func TestRejectedRequestDoesNotConsumeWork(t *testing.T) {
	backend := desktopfake.New()
	admission := permissiveAdmission()
	s := newTestServer(t, backend, admission)

	if rr := serveServer(t, s, http.MethodPost, `{"action":`); rr.Code != http.StatusBadRequest {
		t.Fatalf("malformed request status = %d, want 400", rr.Code)
	}
	if rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`); rr.Code != http.StatusOK {
		t.Fatalf("valid request status = %d, want 200", rr.Code)
	}
	if got := admission.work(); !slices.Equal(got, []int{1}) {
		t.Fatalf("work charges = %v, want only the valid request", got)
	}
}

func TestWeightedBatchRateLimitConsumesWork(t *testing.T) {
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(0.000001),
		PerPrincipalBurst:     2,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}
	backend := desktopfake.New()
	s := newTestServerWithExecutor(t, newTestExecutor(t, backend), limits, testLogger(), testServerConfig())

	batch := `{"commands":[{"action":"moveMouse","x":1,"y":2},{"action":"click"}]}`
	if rr := serveBatch(t, s, batch); rr.Code != http.StatusOK {
		t.Fatalf("full batch status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if rr := serveBatch(t, s, `{"commands":[{"action":"click"}]}`); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("follow-up batch status = %d, want 429", rr.Code)
	}
}

func TestRejectedExecutorSubmissionCancelsWorkReservation(t *testing.T) {
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(0.000001),
		PerPrincipalBurst:     1,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}
	backend := desktopfake.New()
	s, err := New(newTestExecutor(t, backend), limits, testLogger(), security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	if rr := serveLease(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", "unknown-lease"); rr.Code != http.StatusConflict {
		t.Fatalf("invalid lease status = %d, want 409", rr.Code)
	}
	if rr := serveLease(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID); rr.Code != http.StatusOK {
		t.Fatalf("first valid status = %d, want 200", rr.Code)
	}
	if rr := serveLease(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("second valid status = %d, want 429", rr.Code)
	}
}

func TestControlBudgetSurvivesWorkSaturation(t *testing.T) {
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(0.000001),
		PerPrincipalBurst:     1,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}
	backend := desktopfake.New()
	s, err := New(newTestExecutor(t, backend), limits, testLogger(), security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	if rr := serveLease(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID); rr.Code != http.StatusOK {
		t.Fatalf("command status = %d, want 200", rr.Code)
	}
	if rr := serveLease(t, s, http.MethodGet, "/v2/sessions/"+lease.LeaseID, "", "", ""); rr.Code != http.StatusOK {
		t.Fatalf("lease status under work saturation = %d, want 200", rr.Code)
	}
	if rr := serveLease(t, s, http.MethodDelete, "/v2/sessions/"+lease.LeaseID, `{}`, "", ""); rr.Code != http.StatusOK {
		t.Fatalf("lease release under work saturation = %d, want 200", rr.Code)
	}
}

func TestConcurrentReplayChargesWorkOnce(t *testing.T) {
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(0.000001),
		PerPrincipalBurst:     1,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}

	backend := desktopfake.New()
	s := newTestServerWithAuth(t, backend, limits, security.AuthenticatorFunc(allowAuthenticator))
	leaseID := testLeaseFor(t, s, "test-principal")
	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstDone <- serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "token", leaseID, "replay-charge")
	}()
	select {
	case <-block.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("first command did not reach the backend")
	}

	secondDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		secondDone <- serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "token", leaseID, "replay-charge")
	}()

	block.Release()
	first := <-firstDone
	second := <-secondDone
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("statuses = %d and %d, want 200 and 200", first.Code, second.Code)
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("backend operations = %d, want one execution for the replayed request", len(ops))
	}
}

func TestReplayAfterNativeBudgetExhausted(t *testing.T) {
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(0.000001),
		PerPrincipalBurst:     1,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}
	backend := desktopfake.New()
	s := newTestServerWithAuth(t, backend, limits, security.AuthenticatorFunc(allowAuthenticator))
	leaseID := testLeaseFor(t, s, "test-principal")

	first := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "token", leaseID, "replay-after-exhaustion")
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", first.Code, first.Body.String())
	}
	// The per-principal burst was one, so a new unique request would now be
	// rejected. Replaying the recorded identifier must still succeed.
	second := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "token", leaseID, "replay-after-exhaustion")
	if second.Code != http.StatusOK {
		t.Fatalf("replay status = %d, body = %s, want 200", second.Code, second.Body.String())
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("backend operations = %d, want one replay-free execution", len(ops))
	}
}
