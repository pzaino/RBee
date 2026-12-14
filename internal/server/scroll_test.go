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
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/ratelimit"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"

	"golang.org/x/time/rate"
)

func TestScrollCapabilities(t *testing.T) {
	s := newLeaseTestServer(t, desktopfake.New(), security.AuthenticatorFunc(leaseAuthenticator))
	rr := serveLease(t, s, http.MethodGet, "/v2/capabilities", "", "", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var capabilities api.Capabilities
	if err := json.NewDecoder(rr.Body).Decode(&capabilities); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if !slices.Contains(capabilities.Actions, "scroll") {
		t.Fatalf("actions = %#v, want scroll", capabilities.Actions)
	}
	if capabilities.ScrollUnit != api.ScrollUnitWheelDetent || capabilities.MaxScrollMagnitude != 10 {
		t.Fatalf("scroll capabilities = %#v", capabilities)
	}
	if !capabilities.TargetedClick || !capabilities.LiveGeometry || !capabilities.Idempotency {
		t.Fatalf("existing capabilities lost: %#v", capabilities)
	}
}

func TestScrollSingleEnforcesConfiguredLimit(t *testing.T) {
	backend := desktopfake.New()
	cfg := testServerConfig()
	cfg.MaxScrollMagnitude = 3
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), cfg)
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	accepted := serveLease(t, s, http.MethodPost, "/v2/commands",
		`{"action":"scroll","dx":0,"dy":3}`, "", lease.LeaseID)
	if accepted.Code != http.StatusOK {
		t.Fatalf("accepted status = %d, body = %s", accepted.Code, accepted.Body.String())
	}
	var result api.Result
	if err := json.NewDecoder(accepted.Body).Decode(&result); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusCompleted ||
		result.Outcome.Total != 1 || result.Outcome.Completed != 1 {
		t.Fatalf("outcome = %#v", result.Outcome)
	}
	if ops := inputOperations(backend); len(ops) != 3 {
		t.Fatalf("operations = %#v, want three detents", ops)
	}

	rejected := serveRequestID(t, s, http.MethodPost, "/v2/commands",
		`{"action":"scroll","dx":0,"dy":4}`, "token", lease.LeaseID, "scroll-over")
	assertErrorResponse(t, rejected, http.StatusBadRequest, api.ErrorInvalidRequest)
	if ops := inputOperations(backend); len(ops) != 3 {
		t.Fatalf("operations after rejection = %#v", ops)
	}
	if outcome := serveLease(t, s, http.MethodGet, "/v2/requests/scroll-over", "", "", ""); outcome.Code != http.StatusNotFound {
		t.Fatalf("rejected request outcome status = %d, want 404", outcome.Code)
	}
}

func TestScrollMalformedRequestsRejectedBeforeInput(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	lease := testLeaseFor(t, s, "lease-principal")
	bodies := []string{
		`{"action":"scroll"}`,
		`{"action":"scroll","dx":1}`,
		`{"action":"scroll","dy":1}`,
		`{"action":"scroll","dx":0,"dy":0}`,
		`{"action":"scroll","dx":1,"dy":1,"x":0}`,
		`{"action":"scroll","dx":1,"dy":1,"value":""}`,
		`{"action":"scroll","dx":1,"dy":1,"expected_generation":0}`,
	}
	for i, body := range bodies {
		requestID := "scroll-malformed-" + string(rune('a'+i))
		rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", body, "token", lease, requestID)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("body %s status = %d, want 400", body, rr.Code)
		}
		if outcome := serveLease(t, s, http.MethodGet, "/v2/requests/"+requestID, "", "", ""); outcome.Code != http.StatusNotFound {
			t.Fatalf("body %s created an outcome record", body)
		}
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("operations = %#v, want none", ops)
	}
}

func TestScrollBatchChargesDetentCost(t *testing.T) {
	backend := desktopfake.New()
	admission := permissiveAdmission()
	cfg := testServerConfig()
	cfg.MaxScrollMagnitude = 5
	s := newTestServerWithConfig(t, backend, admission, cfg)
	lease := testLeaseFor(t, s, "test-principal")
	body := `{"commands":[{"action":"click"},{"action":"scroll","dx":0,"dy":3},{"action":"click"}]}`
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands/batch", body, "token", lease, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	result := decodeBatchResult(t, rr)
	if result.Status != api.StatusOK || result.Outcome == nil ||
		result.Outcome.Total != 3 || result.Outcome.Completed != 3 {
		t.Fatalf("result = %#v", result)
	}
	if got := admission.work(); !slices.Equal(got, []int{5}) {
		t.Fatalf("charged work = %v, want [5]", got)
	}
	if ops := inputOperations(backend); len(ops) != 5 {
		t.Fatalf("operations = %d, want click + three detents + click", len(ops))
	}
}

func TestScrollBatchOverLimitCreatesNoRecordOrCharge(t *testing.T) {
	backend := desktopfake.New()
	admission := permissiveAdmission()
	cfg := testServerConfig()
	cfg.MaxScrollMagnitude = 5
	s, err := New(newTestExecutor(t, backend), admission, testLogger(), security.AuthenticatorFunc(leaseAuthenticator), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	lease := testLeaseFor(t, s, "lease-principal")
	body := `{"commands":[{"action":"scroll","dx":0,"dy":6}]}`
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands/batch", body, "token", lease, "scroll-batch-over")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if got := admission.work(); len(got) != 0 {
		t.Fatalf("charged work = %v, want none", got)
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("operations = %#v, want none", ops)
	}
	if outcome := serveLease(t, s, http.MethodGet, "/v2/requests/scroll-batch-over", "", "", ""); outcome.Code != http.StatusNotFound {
		t.Fatalf("invalid batch created an outcome record")
	}
}

func TestScrollV1Rejected(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())
	lease := testLeaseFor(t, s, "test-principal")
	rr := serveRequestID(t, s, http.MethodPost, "/v1/rb",
		`{"action":"scroll","dx":0,"dy":1}`, "token", lease, "")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidAction)
	rr = serveRequestID(t, s, http.MethodPost, "/v1/rb/batch",
		`{"commands":[{"action":"scroll","dx":0,"dy":1}]}`, "token", lease, "")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidAction)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("v1 scroll reached the backend: %#v", ops)
	}
}

func TestScrollRequiresLeaseAndMouseScope(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands",
		`{"action":"scroll","dx":0,"dy":1}`, "token", "", "")
	assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseRequired)

	keyboardAuth := security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return security.Principal{
			ID:       "keyboard-only",
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeInputKeyboard},
		}, nil
	})
	keyboard := newTestServerWithAuth(t, desktopfake.New(), permissiveAdmission(), keyboardAuth)
	keyboardLease := testLeaseFor(t, keyboard, "keyboard-only")
	rr = serveRequestID(t, keyboard, http.MethodPost, "/v2/commands",
		`{"action":"scroll","dx":0,"dy":1}`, "token", keyboardLease, "")
	assertErrorResponse(t, rr, http.StatusForbidden, api.ErrorForbidden)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("unauthorised scroll reached the backend: %#v", ops)
	}
}

func TestScrollReplayDoesNotChargeOrDispatchAgain(t *testing.T) {
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(0.000001),
		PerPrincipalBurst:     3,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}
	backend := desktopfake.New()
	s := newTestServerWithAuth(t, backend, limits, security.AuthenticatorFunc(allowAuthenticator))
	lease := testLeaseFor(t, s, "test-principal")
	body := `{"action":"scroll","dx":0,"dy":3}`
	first := serveRequestID(t, s, http.MethodPost, "/v2/commands", body, "token", lease, "scroll-replay")
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", first.Code, first.Body.String())
	}
	replay := serveRequestID(t, s, http.MethodPost, "/v2/commands", body, "token", lease, "scroll-replay")
	if replay.Code != http.StatusOK {
		t.Fatalf("replay status = %d, body = %s, want 200", replay.Code, replay.Body.String())
	}
	changed := serveRequestID(t, s, http.MethodPost, "/v2/commands",
		`{"action":"scroll","dx":0,"dy":4}`, "token", lease, "scroll-replay")
	assertErrorResponse(t, changed, http.StatusConflict, api.ErrorRequestIDConflict)
	if ops := inputOperations(backend); len(ops) != 3 {
		t.Fatalf("operations = %d, want exactly three detents", len(ops))
	}
}

func TestScrollWorkDenialReportsDetentCost(t *testing.T) {
	backend := desktopfake.New()
	admission := permissiveAdmission()
	admission.globalAllowed = false
	s, err := New(newTestExecutor(t, backend), admission, testLogger(), security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	lease := testLeaseFor(t, s, "lease-principal")
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands",
		`{"action":"scroll","dx":0,"dy":4}`, "token", lease, "scroll-denied")
	assertErrorResponse(t, rr, http.StatusTooManyRequests, api.ErrorRateLimited)
	if got := admission.work(); !slices.Equal(got, []int{4}) {
		t.Fatalf("denied work = %v, want [4]", got)
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("denied scroll reached the backend: %#v", ops)
	}
	if outcome := serveLease(t, s, http.MethodGet, "/v2/requests/scroll-denied", "", "", ""); outcome.Code != http.StatusNotFound {
		t.Fatalf("denied scroll created an outcome record")
	}
}

func TestScrollLogsDoNotContainPayload(t *testing.T) {
	var logged bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := newTestServerWithLogger(t, desktopfake.New(), permissiveAdmission(), logger)
	lease := testLeaseFor(t, s, "test-principal")
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands",
		`{"action":"scroll","dx":2,"dy":3}`, "token", lease, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(logged.String(), `"dx"`) || strings.Contains(logged.String(), `"dy"`) {
		t.Fatalf("log contains scroll payload: %s", logged.String())
	}
}

func TestScrollMixedBatchDeniedAsWhole(t *testing.T) {
	keyboardAuth := security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return security.Principal{
			ID:       "keyboard-only",
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeInputKeyboard},
		}, nil
	})
	backend := desktopfake.New()
	s := newTestServerWithAuth(t, backend, permissiveAdmission(), keyboardAuth)
	lease := testLeaseFor(t, s, "keyboard-only")
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands/batch",
		`{"commands":[{"action":"click"},{"action":"scroll","dx":0,"dy":1}]}`,
		"token", lease, "")
	assertErrorResponse(t, rr, http.StatusForbidden, api.ErrorForbidden)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("partially denied batch executed a prefix: %#v", ops)
	}
}
