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
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func serveBatch(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/v1/rb/batch", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	attachTestLease(t, s, req)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func decodeBatchResult(t *testing.T, rr *httptest.ResponseRecorder) api.BatchResult {
	t.Helper()

	var result api.BatchResult
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode batch response: %v", err)
	}
	return result
}

func TestBatchExecutesCommandsInOrder(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	rr := serveBatch(t, s, `{"commands":[{"action":"moveMouse","x":1,"y":2},{"action":"type","value":"hi"}]}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	assertSecurityHeaders(t, rr)

	result := decodeBatchResult(t, rr)
	if result.Status != api.StatusOK {
		t.Fatalf("batch status = %q, want %q", result.Status, api.StatusOK)
	}
	wantResults := []api.BatchCommandResult{
		{Index: 0, Status: api.StatusOK},
		{Index: 1, Status: api.StatusOK},
	}
	if !slices.Equal(result.Results, wantResults) {
		t.Fatalf("results = %#v, want %#v", result.Results, wantResults)
	}

	wantOps := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 1, Y: 2}},
		{Name: desktopfake.OpType, Text: "hi"},
	}
	if ops := inputOperations(backend); !slices.Equal(ops, wantOps) {
		t.Fatalf("backend operations = %#v, want %#v", ops, wantOps)
	}
}

func TestBatchRejectsWhenAnyScopeIsMissing(t *testing.T) {
	backend := desktopfake.New()
	auth := principalAuthenticator("engine-1", []string{testDesktopID}, []string{security.ScopeInputKeyboard})
	s := newTestServerWithAuth(t, backend, permissiveAdmission(), auth)

	rr := serveBatch(t, s, `{"commands":[{"action":"moveMouse","x":1,"y":2},{"action":"type","value":"hi"}]}`)
	assertErrorResponse(t, rr, http.StatusForbidden, api.ErrorForbidden)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called before whole-batch authorization: %v", ops)
	}
}

func TestBatchRejectsUnknownActionBeforeExecution(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	rr := serveBatch(t, s, `{"commands":[{"action":"click"},{"action":"scroll"}]}`)
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidAction)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an invalid batch: %v", ops)
	}
}

func TestBatchRejectsEmptyBatch(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	rr := serveBatch(t, s, `{"commands":[]}`)
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an empty batch: %v", ops)
	}
}

func TestBatchRejectsTooManyCommands(t *testing.T) {
	backend := desktopfake.New()
	cfg := testServerConfig()
	cfg.MaxBatchCommands = 2
	s := newTestServerWithConfig(t, backend, permissiveAdmission(), cfg)

	rr := serveBatch(t, s, `{"commands":[{"action":"click"},{"action":"click"},{"action":"click"}]}`)
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an oversized batch: %v", ops)
	}
}

func TestBatchStopsAfterExecutionFailure(t *testing.T) {
	backend := desktopfake.New()
	backend.FailNext(desktopfake.OpMove, errors.New("synthetic move failure"))
	s := newTestServer(t, backend, permissiveAdmission())

	rr := serveBatch(t, s, `{"commands":[{"action":"moveMouse","x":1,"y":2},{"action":"type","value":"hi"},{"action":"click"}]}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}

	result := decodeBatchResult(t, rr)
	if result.Status != api.StatusFailed {
		t.Fatalf("batch status = %q, want %q", result.Status, api.StatusFailed)
	}
	if len(result.Results) != 3 {
		t.Fatalf("results = %#v, want three entries", result.Results)
	}
	if result.Results[0].Status != api.StatusFailed || result.Results[0].Error == nil || result.Results[0].Error.Code != api.ErrorInternal {
		t.Fatalf("first result = %#v, want failed internal error", result.Results[0])
	}
	if result.Results[1].Status != api.StatusSkipped || result.Results[2].Status != api.StatusSkipped {
		t.Fatalf("remaining results = %#v, want skipped", result.Results[1:])
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpMove {
		t.Fatalf("backend operations = %#v, want only the failed move", ops)
	}
}

func TestBatchRequiresAuthentication(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServerWithAuth(t, backend, permissiveAdmission(), security.AuthenticatorFunc(denyAuthenticator))

	rr := serveBatch(t, s, `{"commands":[{"action":"click"}]}`)
	assertErrorResponse(t, rr, http.StatusUnauthorized, api.ErrorUnauthorized)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called without authentication: %v", ops)
	}
}

func TestBatchRejectsOversizedBody(t *testing.T) {
	backend := desktopfake.New()
	cfg := testServerConfig()
	cfg.MaxBodyBytes = 16
	s := newTestServerWithConfig(t, backend, permissiveAdmission(), cfg)

	rr := serveBatch(t, s, `{"commands":[{"action":"click"}]}`)
	assertErrorResponse(t, rr, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an oversized body: %v", ops)
	}
}

func TestBatchRejectsStreamedOversizedBody(t *testing.T) {
	backend := desktopfake.New()
	cfg := testServerConfig()
	cfg.MaxBodyBytes = 16
	s := newTestServerWithConfig(t, backend, permissiveAdmission(), cfg)

	body := `{"commands":[{"action":"click"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/rb/batch", hiddenLengthReader{strings.NewReader(body)})
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = -1
	attachTestLease(t, s, req)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	assertErrorResponse(t, rr, http.StatusRequestEntityTooLarge, api.ErrorRequestTooLarge)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an oversized stream: %v", ops)
	}
}

func TestBatchRequiresAuthenticatedPrincipalInContext(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	req := httptest.NewRequest(http.MethodPost, "/v1/rb/batch", strings.NewReader(`{"commands":[{"action":"click"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.batchHandler(rr, req)

	assertErrorResponse(t, rr, http.StatusUnauthorized, api.ErrorUnauthorized)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called without a principal: %v", ops)
	}
}

func TestBatchRejectsDuplicateCommandFields(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	rr := serveBatch(t, s, `{"commands":[{"action":"type","value":"first","value":"second"}]}`)
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for duplicate fields: %v", ops)
	}
}

func TestV1BatchTimeoutErrorHasNoTypedOutcome(t *testing.T) {
	backend := desktopfake.New()
	cfg := testServerConfig()
	cfg.CommandTimeout = 100 * time.Millisecond
	s := newTestServerWithConfig(t, backend, permissiveAdmission(), cfg)

	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()

	rr := serveBatch(t, s, `{"commands":[{"action":"click"},{"action":"click"}]}`)
	if rr.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, body = %s, want 504", rr.Code, rr.Body.String())
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if _, ok := envelope["outcome"]; ok {
		t.Fatalf("v1 batch error carries a typed outcome: %s", rr.Body.String())
	}
	var failure api.ErrorResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &failure); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if failure.Error.Code != api.ErrorExecutionTimeout {
		t.Fatalf("error code = %q, want %q", failure.Error.Code, api.ErrorExecutionTimeout)
	}
}
