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
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func focusTestAuthenticator(*http.Request) (security.Principal, error) {
	return security.Principal{
		ID:       "test-principal",
		Desktops: []string{testDesktopID},
		Scopes: []string{
			security.ScopeDesktopRead,
			security.ScopeLeaseManage,
			security.ScopeInputMouse,
			security.ScopeInputKeyboard,
		},
	}, nil
}

func focusToken(t *testing.T, s *Server) string {
	t.Helper()
	rr := serveLease(t, s, http.MethodGet, "/v2/focus", "", "token", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("focus status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var obs api.FocusObservation
	if err := json.NewDecoder(rr.Body).Decode(&obs); err != nil {
		t.Fatalf("decode focus: %v", err)
	}
	if obs.FocusState != api.FocusStateKnown || obs.FocusToken == nil {
		t.Fatalf("focus observation = %#v", obs)
	}
	return *obs.FocusToken
}

func TestFocusRouteCapabilitiesAndObservation(t *testing.T) {
	backend := desktopfake.New()
	backend.SetFocus(desktop.FocusStateKnown, 1234, desktop.Rect{X: -5, Y: -10, Width: 300, Height: 200})
	admission := permissiveAdmission()
	s := newTestServerWithExecutor(t, newTestExecutor(t, backend), admission, testLogger(), testServerConfig())
	s.auth = security.AuthenticatorFunc(focusTestAuthenticator)
	lease := testLeaseFor(t, s, "test-principal")
	if lease == "" {
		t.Fatal("failed to acquire test lease")
	}

	rr := serveLease(t, s, http.MethodGet, "/v2/capabilities", "", "token", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d", rr.Code)
	}
	var capabilities api.Capabilities
	if err := json.NewDecoder(rr.Body).Decode(&capabilities); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if !capabilities.FocusObservation || !capabilities.FocusGuard {
		t.Fatalf("capabilities = %#v", capabilities)
	}
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}

	beforeOps := len(backend.Operations())
	rr = serveLease(t, s, http.MethodGet, "/v2/focus", "", "token", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("focus status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var observation api.FocusObservation
	if err := json.NewDecoder(rr.Body).Decode(&observation); err != nil {
		t.Fatalf("decode focus: %v", err)
	}
	if observation.DesktopID != testDesktopID || observation.InstanceID == "" ||
		observation.GeometryGeneration != 1 ||
		observation.DisplayBounds != (api.Rect{X: 0, Y: 0, Width: 800, Height: 600}) ||
		observation.FocusState != api.FocusStateKnown ||
		observation.FocusToken == nil || len(*observation.FocusToken) != api.FocusTokenLength ||
		observation.FocusedWindowBounds == nil ||
		*observation.FocusedWindowBounds != (api.Rect{X: -5, Y: -10, Width: 300, Height: 200}) {
		t.Fatalf("focus observation = %#v", observation)
	}
	if strings.Contains(rr.Body.String(), "window_id") || strings.Contains(rr.Body.String(), "1234") {
		t.Fatalf("focus response exposed internal window id: %s", rr.Body.String())
	}
	ops := backend.Operations()[beforeOps:]
	if len(ops) != 1 || ops[0].Name != desktopfake.OpFocus {
		t.Fatalf("focus read operations = %#v, want one focus observation", ops)
	}
	if got := admission.work(); !slices.Equal(got, []int{1}) {
		t.Fatalf("focus work charges = %v, want [1]", got)
	}
}

func TestFocusRouteAuthMethodQueryBodyAndNoCharge(t *testing.T) {
	backend := desktopfake.New()
	backend.SetFocus(desktop.FocusStateKnown, 1, desktop.Rect{X: 0, Y: 0, Width: 100, Height: 100})
	admission := permissiveAdmission()
	exec := newTestExecutor(t, backend)

	// No credentials -> 401.
	denied := newTestServerWithExecutor(t, exec, admission, testLogger(), testServerConfig())
	denied.auth = security.AuthenticatorFunc(denyAuthenticator)
	req := httptest.NewRequest(http.MethodGet, "/v2/focus", nil)
	rr := httptest.NewRecorder()
	denied.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated focus status = %d, want 401", rr.Code)
	}

	// Missing desktop.read -> 403.
	allowed := newTestServerWithExecutor(t, exec, admission, testLogger(), testServerConfig())
	req = httptest.NewRequest(http.MethodGet, "/v2/focus", nil)
	req.Header.Set("Authorization", "Bearer token")
	rr = httptest.NewRecorder()
	allowed.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("missing desktop.read focus status = %d, body = %s", rr.Code, rr.Body.String())
	}

	// Full principal: no lease required, method/query/body rejected, no work charge.
	allScopes := newTestServerWithExecutor(t, newTestExecutor(t, backend), admission, testLogger(), testServerConfig())
	allScopes.auth = security.AuthenticatorFunc(leaseAuthenticator)
	rr = serveLease(t, allScopes, http.MethodGet, "/v2/focus", "", "", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("focus without lease status = %d, body = %s", rr.Code, rr.Body.String())
	}
	// Remove the one accepted observation's charge record before rejected cases.
	admission.mu.Lock()
	admission.workCalls = nil
	admission.mu.Unlock()

	rr = serveLease(t, allScopes, http.MethodPost, "/v2/focus", "{}", "", "")
	assertErrorResponse(t, rr, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed)
	if got := rr.Header().Get("Allow"); got != http.MethodGet {
		t.Fatalf("Allow = %q, want GET", got)
	}
	rr = serveLease(t, allScopes, http.MethodGet, "/v2/focus?window=1", "", "", "")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	rr = serveLease(t, allScopes, http.MethodGet, "/v2/focus?", "", "", "")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	req = httptest.NewRequest(http.MethodGet, "/v2/focus", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer token")
	rr = httptest.NewRecorder()
	allScopes.Handler().ServeHTTP(rr, req)
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if got := admission.work(); len(got) != 0 {
		t.Fatalf("rejected focus requests consumed work: %v", got)
	}
}

func TestFocusResponseNoneUnknownAndOmittedOptionalFields(t *testing.T) {
	backend := desktopfake.New()
	backend.SetFocus(desktop.FocusStateNone, 0, desktop.Rect{})
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	rr := serveLease(t, s, http.MethodGet, "/v2/focus", "", "token", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("none status = %d", rr.Code)
	}
	var obs api.FocusObservation
	if err := json.NewDecoder(rr.Body).Decode(&obs); err != nil {
		t.Fatalf("decode none: %v", err)
	}
	if obs.FocusState != api.FocusStateNone || obs.FocusToken != nil || obs.FocusedWindowBounds != nil {
		t.Fatalf("none observation = %#v", obs)
	}
	if strings.Contains(rr.Body.String(), "focus_token") || strings.Contains(rr.Body.String(), "focused_window_bounds") {
		t.Fatalf("none response included optional fields: %s", rr.Body.String())
	}

	backend.SetFocus(desktop.FocusStateUnknown, 0, desktop.Rect{})
	rr = serveLease(t, s, http.MethodGet, "/v2/focus", "", "token", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("unknown status = %d", rr.Code)
	}
	if err := json.NewDecoder(rr.Body).Decode(&obs); err != nil {
		t.Fatalf("decode unknown: %v", err)
	}
	if obs.FocusState != api.FocusStateUnknown || obs.FocusToken != nil || obs.FocusedWindowBounds != nil {
		t.Fatalf("unknown observation = %#v", obs)
	}
}

func TestFocusGuardSingleStaleOutcomeAndReplay(t *testing.T) {
	backend := desktopfake.New()
	backend.SetFocus(desktop.FocusStateKnown, 100, desktop.Rect{X: 10, Y: 20, Width: 300, Height: 200})
	admission := permissiveAdmission()
	s := newTestServerWithExecutor(t, newTestExecutor(t, backend), admission, testLogger(), testServerConfig())
	s.auth = security.AuthenticatorFunc(focusTestAuthenticator)
	lease := testLeaseFor(t, s, "test-principal")
	token := focusToken(t, s)

	command := api.Command{Action: api.ActionType, Value: "a"}
	command.SetExpectedFocus(token)
	body, err := json.Marshal(command)
	if err != nil {
		t.Fatalf("marshal guard: %v", err)
	}
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", string(body), "token", lease, "guard-ok")
	if rr.Code != http.StatusOK {
		t.Fatalf("guarded type status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var okResult api.Result
	if err := json.NewDecoder(rr.Body).Decode(&okResult); err != nil {
		t.Fatalf("decode guarded result: %v", err)
	}
	if okResult.Outcome == nil || okResult.Outcome.Status != api.OutcomeStatusCompleted {
		t.Fatalf("guarded outcome = %#v", okResult.Outcome)
	}
	if got := admission.work(); !slices.Contains(got, 2) {
		t.Fatalf("guarded type work charges = %v, want a 2-unit charge", got)
	}

	// Change focus, then submit a guarded command with the stale token.
	backend.SetFocus(desktop.FocusStateKnown, 101, desktop.Rect{X: 50, Y: 60, Width: 120, Height: 80})
	beforeOps := len(backend.Operations())
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands", string(body), "token", lease, "guard-stale")
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale guard status = %d, body = %s, want 409", rr.Code, rr.Body.String())
	}
	var failure api.ErrorResponse
	if err := json.NewDecoder(rr.Body).Decode(&failure); err != nil {
		t.Fatalf("decode stale error: %v", err)
	}
	if failure.Error.Code != api.ErrorStaleFocus || failure.Outcome == nil ||
		failure.Outcome.Status != api.OutcomeStatusFailed ||
		failure.Outcome.Effect != api.OutcomeEffectNotStarted ||
		failure.Outcome.Completed != 0 || failure.Outcome.Total != 1 ||
		failure.Outcome.FailedIndex != 0 || failure.Outcome.ErrorCode != api.ErrorStaleFocus ||
		failure.Outcome.LeaseID != lease {
		t.Fatalf("stale failure = %#v", failure)
	}
	if strings.Contains(rr.Body.String(), token) || strings.Contains(rr.Body.String(), "101") {
		t.Fatalf("stale response leaked token or window id: %s", rr.Body.String())
	}
	for _, op := range backend.Operations()[beforeOps:] {
		if op.Name == desktopfake.OpType {
			t.Fatalf("stale guard dispatched input: %#v", backend.Operations()[beforeOps:])
		}
	}

	// Authoritative outcome lookup returns the same stale_focus terminal record.
	outcomeRR := serveLease(t, s, http.MethodGet, "/v2/requests/guard-stale", "", "token", "")
	if outcomeRR.Code != http.StatusOK {
		t.Fatalf("outcome lookup status = %d, body = %s", outcomeRR.Code, outcomeRR.Body.String())
	}
	outcome := decodeRequestOutcome(t, outcomeRR)
	if outcome.Status != string(api.OutcomeStatusFailed) || outcome.ErrorCode != api.ErrorStaleFocus ||
		outcome.Completed != 0 || outcome.Total != 1 || outcome.FailedIndex != 0 {
		t.Fatalf("outcome = %#v", outcome)
	}

	// Replay after another focus change must not recheck current focus or input.
	backend.SetFocus(desktop.FocusStateKnown, 102, desktop.Rect{X: 1, Y: 2, Width: 30, Height: 40})
	beforeReplay := len(backend.Operations())
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands", string(body), "token", lease, "guard-stale")
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale replay status = %d, want 409 recorded outcome", rr.Code)
	}
	if len(backend.Operations()) != beforeReplay {
		t.Fatalf("stale replay performed native operations: %#v", backend.Operations()[beforeReplay:])
	}
}

func TestFocusGuardBatchPrefixAndCharges(t *testing.T) {
	backend := desktopfake.New()
	backend.SetFocus(desktop.FocusStateKnown, 200, desktop.Rect{X: 10, Y: 20, Width: 300, Height: 200})
	admission := permissiveAdmission()
	s := newTestServerWithExecutor(t, newTestExecutor(t, backend), admission, testLogger(), testServerConfig())
	s.auth = security.AuthenticatorFunc(focusTestAuthenticator)
	lease := testLeaseFor(t, s, "test-principal")
	token := focusToken(t, s)

	// Stale token for the guarded middle command; first click executes, third is skipped.
	backend.SetFocus(desktop.FocusStateKnown, 201, desktop.Rect{X: 50, Y: 60, Width: 120, Height: 80})
	guarded := api.Command{Action: api.ActionKeyTap, Value: "a"}
	guarded.SetExpectedFocus(token)
	batch := []api.Command{{Action: api.ActionClick}, guarded, {Action: api.ActionClick}}
	body, err := json.Marshal(api.BatchRequest{Commands: batch})
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}
	beforeCharge := len(admission.work())
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands/batch", string(body), "token", lease, "guard-batch")
	if rr.Code != http.StatusOK {
		t.Fatalf("batch status = %d, body = %s, want 200", rr.Code, rr.Body.String())
	}
	result := decodeBatchResult(t, rr)
	if result.Status != api.StatusFailed || len(result.Results) != 3 ||
		result.Results[0].Status != api.StatusOK ||
		result.Results[1].Status != api.StatusFailed || result.Results[1].Error == nil ||
		result.Results[1].Error.Code != api.ErrorStaleFocus ||
		result.Results[2].Status != api.StatusSkipped {
		t.Fatalf("batch result = %#v", result)
	}
	if result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusFailed ||
		result.Outcome.Effect != api.OutcomeEffectPartial ||
		result.Outcome.Completed != 1 || result.Outcome.Total != 3 ||
		result.Outcome.FailedIndex != 1 || result.Outcome.ErrorCode != api.ErrorStaleFocus {
		t.Fatalf("batch outcome = %#v", result.Outcome)
	}
	charges := admission.work()[beforeCharge:]
	if len(charges) != 1 || charges[0] != 4 {
		t.Fatalf("batch charges = %v, want [4] (1+2+1)", charges)
	}

	// Unsupported guard action is rejected before admission/input.
	move := api.NewMoveCommand(1, 2, 1)
	move.SetExpectedFocus(token)
	badBody, _ := json.Marshal(move)
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands", string(badBody), "token", lease, "guard-move")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
}

func TestFocusGuardV1AndUnsupportedBackend(t *testing.T) {
	backend := desktopfake.New()
	backend.SetFocus(desktop.FocusStateKnown, 300, desktop.Rect{X: 1, Y: 2, Width: 30, Height: 40})
	admission := permissiveAdmission()
	s := newTestServerWithExecutor(t, newTestExecutor(t, backend), admission, testLogger(), testServerConfig())
	s.auth = security.AuthenticatorFunc(focusTestAuthenticator)
	lease := testLeaseFor(t, s, "test-principal")
	token := focusToken(t, s)
	admission.mu.Lock()
	admission.workCalls = nil
	admission.mu.Unlock()
	command := api.Command{Action: api.ActionType, Value: "a"}
	command.SetExpectedFocus(token)
	body, _ := json.Marshal(command)
	rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", string(body), "token", lease, "v1-guard")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	batchBody, _ := json.Marshal(api.BatchRequest{Commands: []api.Command{command}})
	rr = serveRequestID(t, s, http.MethodPost, "/v1/rb/batch", string(batchBody), "token", lease, "v1-guard-batch")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if got := admission.work(); len(got) != 0 {
		t.Fatalf("v1 guarded requests consumed work: %v", got)
	}

	// Backend without FocusObserver: capabilities false, focus read 503, guard 400.
	fake := desktopfake.New()
	fake.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600}, GeometryGeneration: 1})
	bare := struct{ desktop.Backend }{Backend: fake}
	exec, err := executor.New(bare, executor.Config{
		QueueCapacity: 4, CommandTimeout: time.Second, DesktopID: testDesktopID,
		LeaseDuration: time.Minute, CleanupTimeout: time.Second, OutcomeRetention: time.Minute, OutcomeCapacity: 16,
		MaxScrollMagnitude: 10,
	})
	if err != nil {
		t.Fatalf("executor.New bare: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	if err := exec.Probe(ctx); err != nil {
		t.Fatalf("bare Probe: %v", err)
	}
	cancel()
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Second)
		defer cleanupCancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})
	unsupported, err := New(exec, admission, testLogger(), security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New unsupported: %v", err)
	}
	rr = serveLease(t, unsupported, http.MethodGet, "/v2/capabilities", "", "token", "")
	var caps api.Capabilities
	if err := json.NewDecoder(rr.Body).Decode(&caps); err != nil {
		t.Fatalf("decode caps: %v", err)
	}
	if caps.FocusObservation || caps.FocusGuard {
		t.Fatalf("unsupported capabilities = %#v", caps)
	}
	rr = serveLease(t, unsupported, http.MethodGet, "/v2/focus", "", "token", "")
	assertErrorResponse(t, rr, http.StatusServiceUnavailable, api.ErrorUnavailable)
	unsupportedLease := testLeaseFor(t, unsupported, "lease-principal")
	guardBody, _ := json.Marshal(functionalGuardedType(token))
	rr = serveRequestID(t, unsupported, http.MethodPost, "/v2/commands", string(guardBody), "token", unsupportedLease, "unsupported-guard")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
}

func functionalGuardedType(token string) api.Command {
	command := api.Command{Action: api.ActionType, Value: "a"}
	command.SetExpectedFocus(token)
	return command
}

func TestFocusRouteDrainingAndDisplayLossFault(t *testing.T) {
	backend := desktopfake.New()
	backend.SetFocus(desktop.FocusStateKnown, 10, desktop.Rect{X: 1, Y: 2, Width: 30, Height: 40})
	exec := newTestExecutor(t, backend)
	s := newTestServerWithExecutor(t, exec, permissiveAdmission(), testLogger(), testServerConfig())
	s.auth = security.AuthenticatorFunc(focusTestAuthenticator)
	if rr := serveLease(t, s, http.MethodGet, "/v2/focus", "", "token", ""); rr.Code != http.StatusOK {
		t.Fatalf("initial focus = %d", rr.Code)
	}
	s.BeginShutdown()
	if rr := serveLease(t, s, http.MethodGet, "/v2/focus", "", "token", ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("draining focus status = %d, want 503", rr.Code)
	}

	// Separate executor: display loss while observing focus faults the executor.
	backend2 := desktopfake.New()
	backend2.SetFocus(desktop.FocusStateKnown, 11, desktop.Rect{X: 1, Y: 2, Width: 30, Height: 40})
	exec2 := newTestExecutor(t, backend2)
	s2 := newTestServerWithExecutor(t, exec2, permissiveAdmission(), testLogger(), testServerConfig())
	s2.auth = security.AuthenticatorFunc(focusTestAuthenticator)
	backend2.FailNext(desktopfake.OpFocus, desktop.ErrUnavailable)
	if rr := serveLease(t, s2, http.MethodGet, "/v2/focus", "", "token", ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("display-loss focus status = %d, want 503", rr.Code)
	}
	if rr := serveRequest(t, s2, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("health after fault = %d, want 200", rr.Code)
	}
	if rr := serveRequest(t, s2, http.MethodGet, "/readyz", ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("ready after fault = %d, want 503", rr.Code)
	}
}

func TestFocusLogsRedactTokenAndWindowID(t *testing.T) {
	backend := desktopfake.New()
	backend.SetFocus(desktop.FocusStateKnown, 7777, desktop.Rect{X: 1, Y: 2, Width: 30, Height: 40})
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s, err := New(newTestExecutor(t, backend), permissiveAdmission(), logger, security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	logWithoutTime := func() string {
		t.Helper()
		var normalized bytes.Buffer
		for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("decode focus log record: %v", err)
			}
			// The wall-clock timestamp is not a log attribute controlled by
			// RBee and can coincidentally contain a numeric window ID marker.
			delete(record, "time")
			encoded, err := json.Marshal(record)
			if err != nil {
				t.Fatalf("encode focus log record: %v", err)
			}
			normalized.Write(encoded)
		}
		return normalized.String()
	}
	token := focusToken(t, s)
	if strings.Contains(logWithoutTime(), token) || strings.Contains(logWithoutTime(), "7777") {
		t.Fatalf("logs contain token or window id: %s", logBuf.String())
	}
	command := api.Command{Action: api.ActionType, Value: "a"}
	command.SetExpectedFocus(token)
	body, _ := json.Marshal(command)
	lease := testLeaseFor(t, s, "lease-principal")
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", string(body), "token", lease, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("guarded command status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(logWithoutTime(), token) || strings.Contains(logWithoutTime(), "7777") {
		t.Fatalf("logs contain token or window id: %s", logBuf.String())
	}
}

func TestFocusRateDenialDoesNotObserveOrChargeNativeWork(t *testing.T) {
	backend := desktopfake.New()
	backend.SetFocus(desktop.FocusStateKnown, 55, desktop.Rect{X: 1, Y: 2, Width: 30, Height: 40})
	admission := permissiveAdmission()
	admission.principalAllowed = false
	s := newTestServerWithExecutor(t, newTestExecutor(t, backend), admission, testLogger(), testServerConfig())
	s.auth = security.AuthenticatorFunc(focusTestAuthenticator)
	beforeOps := len(backend.Operations())
	rr := serveLease(t, s, http.MethodGet, "/v2/focus", "", "token", "")
	assertErrorResponse(t, rr, http.StatusTooManyRequests, api.ErrorRateLimited)
	if len(backend.Operations()) != beforeOps {
		t.Fatalf("rate-denied focus performed native operations: %#v", backend.Operations()[beforeOps:])
	}
	if got := admission.work(); len(got) != 0 {
		t.Fatalf("rate-denied focus consumed work: %v", got)
	}
}
