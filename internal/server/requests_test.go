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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func serveRequestID(t *testing.T, s *Server, method, path, body, bearer, leaseID, requestID string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if leaseID != "" {
		req.Header.Set(api.LeaseHeader, leaseID)
	}
	if requestID != "" {
		req.Header.Set(api.RequestIDHeader, requestID)
	}
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func decodeRequestOutcome(t *testing.T, rr *httptest.ResponseRecorder) api.RequestOutcome {
	t.Helper()

	if rr.Code != http.StatusOK && rr.Code != http.StatusAccepted {
		t.Fatalf("outcome status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var outcome api.RequestOutcome
	if err := json.NewDecoder(rr.Body).Decode(&outcome); err != nil {
		t.Fatalf("decode outcome: %v", err)
	}
	return outcome
}

func TestCommandRequestReplayIsIdempotent(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	body := `{"action":"click"}`
	requestID := "command-request-1"

	for i := 0; i < 2; i++ {
		rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", body, "", lease.LeaseID, requestID)
		if rr.Code != http.StatusOK {
			t.Fatalf("attempt %d status = %d, body = %s", i, rr.Code, rr.Body.String())
		}
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v, want one click", ops)
	}

	rr := serveRequestID(t, s, http.MethodGet, "/v2/requests/"+requestID, "", "", "", "")
	outcome := decodeRequestOutcome(t, rr)
	if outcome.Status != "completed" || outcome.Effect != "dispatched" ||
		outcome.Completed != 1 || outcome.Total != 1 || outcome.FailedIndex != -1 {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestBatchRequestReplayIsIdempotent(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	body := `{"commands":[{"action":"moveMouse","x":1,"y":2},{"action":"type","value":"hello"}]}`
	requestID := "batch-request-1"

	var first string
	for i := 0; i < 2; i++ {
		rr := serveRequestID(t, s, http.MethodPost, "/v1/rb/batch", body, "", lease.LeaseID, requestID)
		if rr.Code != http.StatusOK {
			t.Fatalf("attempt %d status = %d, body = %s", i, rr.Code, rr.Body.String())
		}
		if i == 0 {
			first = rr.Body.String()
		} else if rr.Body.String() != first {
			t.Fatalf("replay body = %s, want %s", rr.Body.String(), first)
		}
	}
	if ops := inputOperations(backend); len(ops) != 2 {
		t.Fatalf("operations = %#v, want two input calls", ops)
	}
	rr := serveRequestID(t, s, http.MethodGet, "/v2/requests/"+requestID, "", "", "", "")
	outcome := decodeRequestOutcome(t, rr)
	if outcome.Status != "completed" || outcome.Completed != 2 || outcome.Total != 2 {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestRequestIDConflictOverHTTP(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	requestID := "conflicting-request"

	if rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, requestID); rr.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", rr.Code, rr.Body.String())
	}
	rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"type","value":"hello"}`, "", lease.LeaseID, requestID)
	assertErrorResponse(t, rr, http.StatusConflict, api.ErrorRequestIDConflict)
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("conflicting request executed: %#v", ops)
	}
}

func TestInvalidRequestIDOverHTTP(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, "bad request")
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequestID)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("invalid request executed: %#v", ops)
	}
}

func TestRequestOutcomeInFlightAndOwnership(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	requestID := "in-flight-request"
	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, requestID)
	}()
	select {
	case <-block.Started():
	case <-time.After(2 * time.Second):
		t.Fatal("command did not start")
	}

	rr := serveRequestID(t, s, http.MethodGet, "/v2/requests/"+requestID, "", "", "", "")
	if rr.Code != http.StatusAccepted {
		t.Fatalf("in-flight outcome status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	outcome := decodeRequestOutcome(t, rr)
	if outcome.Status != api.StatusInProgress {
		t.Fatalf("in-flight outcome = %#v", outcome)
	}

	rr = serveRequestID(t, s, http.MethodGet, "/v2/requests/"+requestID, "", "other", "", "")
	assertErrorResponse(t, rr, http.StatusNotFound, api.ErrorNotFound)

	block.Release()
	if rr := <-done; rr.Code != http.StatusOK {
		t.Fatalf("command status = %d, body = %s", rr.Code, rr.Body.String())
	}
}

func TestRequestOutcomeRequiresDesktopRead(t *testing.T) {
	backend := desktopfake.New()
	auth := security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return security.Principal{
			ID:       "input-only",
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeLeaseManage, security.ScopeInputMouse},
		}, nil
	})
	s := newLeaseTestServer(t, backend, auth)
	rr := serveRequestID(t, s, http.MethodGet, "/v2/requests/any-request", "", "", "", "")
	assertErrorResponse(t, rr, http.StatusForbidden, api.ErrorForbidden)
}

func TestReplayAfterLeaseRelease(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	requestID := "released-lease-request"
	if rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, requestID); rr.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if rr := serveLease(t, s, http.MethodDelete, "/v2/sessions/"+lease.LeaseID, `{}`, "", ""); rr.Code != http.StatusOK {
		t.Fatalf("release status = %d, body = %s", rr.Code, rr.Body.String())
	}

	rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, requestID)
	if rr.Code != http.StatusOK {
		t.Fatalf("replay after release status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("operations = %#v, want one click", ops)
	}
}

func TestReplayAfterExecutorFault(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	completedID := "completed-before-fault"
	if rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, completedID); rr.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", rr.Code, rr.Body.String())
	}

	backend.FailNext(desktopfake.OpClick, desktop.ErrUnavailable)
	rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, "faulting-request")
	assertErrorResponse(t, rr, http.StatusServiceUnavailable, api.ErrorUnavailable)
	if s.Ready() {
		t.Fatal("executor remained ready after a display-unavailable result")
	}

	rr = serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, completedID)
	if rr.Code != http.StatusOK {
		t.Fatalf("replay after fault status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if ops := inputOperations(backend); len(ops) != 2 {
		t.Fatalf("operations = %#v, want two actual executions", ops)
	}
}

func TestOutcomeUnknownRequest(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	rr := serveRequestID(t, s, http.MethodGet, "/v2/requests/unknown-request", "", "", "", "")
	assertErrorResponse(t, rr, http.StatusNotFound, api.ErrorNotFound)
}
