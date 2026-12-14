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
	"testing"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func v2OnlyConfig() Config {
	cfg := testServerConfig()
	cfg.EnableV1 = false
	return cfg
}

func TestV1IsOptIn(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	rr := serveLease(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID)
	assertErrorResponse(t, rr, http.StatusNotFound, api.ErrorNotFound)
	rr = serveLease(t, s, http.MethodPost, "/v1/rb/batch", `{"commands":[{"action":"click"}]}`, "", lease.LeaseID)
	assertErrorResponse(t, rr, http.StatusNotFound, api.ErrorNotFound)

	rr = serveLease(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID)
	if rr.Code != http.StatusOK {
		t.Fatalf("v2 command status = %d, body = %s", rr.Code, rr.Body.String())
	}

	rr = serveLease(t, s, http.MethodGet, "/v2/capabilities", "", "", "")
	var capabilities api.Capabilities
	if err := json.NewDecoder(rr.Body).Decode(&capabilities); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if len(capabilities.APIVersions) != 1 || capabilities.APIVersions[0] != "v2" {
		t.Fatalf("api versions = %#v, want v2 only", capabilities.APIVersions)
	}
	if !capabilities.TargetedClick || !capabilities.LiveGeometry {
		t.Fatalf("capabilities = %#v", capabilities)
	}

	enabled := newLeaseTestServer(t, desktopfake.New(), security.AuthenticatorFunc(leaseAuthenticator))
	enabledLease := decodeLease(t, serveLease(t, enabled, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	if rr := serveLease(t, enabled, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", enabledLease.LeaseID); rr.Code != http.StatusOK {
		t.Fatalf("opt-in v1 status = %d, body = %s", rr.Code, rr.Body.String())
	}
	rr = serveLease(t, enabled, http.MethodGet, "/v2/capabilities", "", "", "")
	if err := json.NewDecoder(rr.Body).Decode(&capabilities); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if len(capabilities.APIVersions) != 2 || capabilities.APIVersions[0] != "v2" || capabilities.APIVersions[1] != "v1" {
		t.Fatalf("api versions = %#v, want v2 and v1", capabilities.APIVersions)
	}
}

func TestV2TargetedClick(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	rr := serveLease(t, s, http.MethodPost, "/v2/commands", `{"action":"click","x":12,"y":34,"expected_generation":1}`, "", lease.LeaseID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	ops := inputOperations(backend)
	want := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 12, Y: 34}},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
	}
	if len(ops) != len(want) || ops[0] != want[0] || ops[1] != want[1] {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
}

func TestV2TargetedClickRequiresBothCoordinates(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	rr := serveLease(t, s, http.MethodPost, "/v2/commands", `{"action":"click","x":12,"expected_generation":1}`, "", lease.LeaseID)
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("backend was called with a partial target: %#v", ops)
	}
}

func TestV1ClickStillIgnoresCoordinates(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	rr := serveLease(t, s, http.MethodPost, "/v1/rb", `{"action":"click","x":12,"y":34}`, "", lease.LeaseID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	ops := inputOperations(backend)
	if len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v, want one click at the current pointer", ops)
	}
}

func TestV2BatchTargetedClick(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	body := `{"commands":[{"action":"moveMouse","x":1,"y":2,"expected_generation":1},{"action":"click","x":5,"y":6,"expected_generation":1}]}`
	rr := serveLease(t, s, http.MethodPost, "/v2/commands/batch", body, "", lease.LeaseID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	ops := inputOperations(backend)
	want := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 1, Y: 2}},
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 5, Y: 6}},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
	}
	if len(ops) != len(want) {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
	for i := range want {
		if ops[i] != want[i] {
			t.Fatalf("operation %d = %#v, want %#v", i, ops[i], want[i])
		}
	}
}

func TestGeometryEndpoint(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())

	rr := serveLease(t, s, http.MethodGet, "/v2/geometry", "", "", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var geometry api.DesktopGeometry
	if err := json.NewDecoder(rr.Body).Decode(&geometry); err != nil {
		t.Fatalf("decode geometry: %v", err)
	}
	if geometry.DesktopID != testDesktopID || geometry.DisplayBounds.Width != 800 ||
		geometry.DisplayBounds.Height != 600 || geometry.GeometryGeneration == 0 {
		t.Fatalf("geometry = %#v", geometry)
	}

	backend.SetInfo(desktop.Info{
		DisplayBounds:      desktop.Rect{Width: 1024, Height: 768},
		GeometryGeneration: 2,
	})
	rr = serveLease(t, s, http.MethodGet, "/v2/geometry", "", "", "")
	if err := json.NewDecoder(rr.Body).Decode(&geometry); err != nil {
		t.Fatalf("decode updated geometry: %v", err)
	}
	if geometry.DisplayBounds.Width != 1024 || geometry.DisplayBounds.Height != 768 || geometry.GeometryGeneration != 2 {
		t.Fatalf("updated geometry = %#v", geometry)
	}
}

func TestGeometryRequiresDesktopRead(t *testing.T) {
	backend := desktopfake.New()
	auth := security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return security.Principal{
			ID:       "input-only",
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeInputMouse},
		}, nil
	})
	s := newLeaseTestServerWithConfig(t, backend, auth, v2OnlyConfig())
	rr := serveLease(t, s, http.MethodGet, "/v2/geometry", "", "", "")
	assertErrorResponse(t, rr, http.StatusForbidden, api.ErrorForbidden)
}

func TestV2CommandsRequireLease(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	rr := serveLease(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", "")
	assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseRequired)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("backend was called without a lease: %#v", ops)
	}
}

func TestGeometryUnavailableFaultsReadiness(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	backend.FailNext(desktopfake.OpInfo, desktop.ErrUnavailable)
	rr := serveLease(t, s, http.MethodGet, "/v2/geometry", "", "", "")
	assertErrorResponse(t, rr, http.StatusServiceUnavailable, api.ErrorUnavailable)
	if s.Ready() {
		t.Fatal("executor remained ready after an unavailable geometry read")
	}
}

func TestV1ClickRequestIDIgnoresCoordinateDifferences(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	requestID := "v1-click-request"
	if rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click","x":12,"y":34}`, "", lease.LeaseID, requestID); rr.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, requestID); rr.Code != http.StatusOK {
		t.Fatalf("replay status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v, want one click", ops)
	}
}

func TestV2TargetedClickReturnsTypedOutcome(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	requestID := "typed-outcome-request"
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands",
		`{"action":"click","x":12,"y":34,"expected_generation":1}`, "", lease.LeaseID, requestID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var result api.Result
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if result.Status != api.StatusOK || result.Outcome == nil {
		t.Fatalf("result = %#v", result)
	}
	outcome := result.Outcome
	if outcome.Status != api.OutcomeStatusCompleted || outcome.Effect != api.OutcomeEffectDispatched ||
		outcome.Completed != 1 || outcome.Total != 1 || outcome.FailedIndex != -1 ||
		outcome.RequestID != requestID || outcome.InstanceID == "" ||
		outcome.LeaseID != lease.LeaseID || outcome.LeaseGeneration != lease.Generation {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestV2StaleGeometryIsStableRejection(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	rr := serveLease(t, s, http.MethodPost, "/v2/commands",
		`{"action":"moveMouse","x":10,"y":20,"expected_generation":2}`, "", lease.LeaseID)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var envelope api.ErrorResponse
	if err := json.NewDecoder(rr.Body).Decode(&envelope); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if envelope.Error.Code != api.ErrorStaleGeometry || envelope.Outcome == nil ||
		envelope.Outcome.Effect != api.OutcomeEffectNotStarted {
		t.Fatalf("envelope = %#v", envelope)
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("operations = %#v, want no input", ops)
	}
}

func TestV2BatchFailureReturnsTypedOutcome(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	backend.FailNext(desktopfake.OpClick, desktop.ErrUnavailable)
	requestID := "typed-batch-failure"
	body := `{"commands":[{"action":"click"},{"action":"click"}]}`
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands/batch", body, "", lease.LeaseID, requestID)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var envelope api.ErrorResponse
	if err := json.NewDecoder(rr.Body).Decode(&envelope); err != nil {
		t.Fatalf("decode batch error: %v", err)
	}
	if envelope.Outcome == nil ||
		envelope.Outcome.Status != api.OutcomeStatusUnavailable || envelope.Outcome.FailedIndex != 0 ||
		envelope.Outcome.RequestID != requestID || envelope.Outcome.LeaseID != lease.LeaseID {
		t.Fatalf("envelope = %#v", envelope)
	}
}

func TestV2CoordinateCommandRequiresGeneration(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	rr := serveLease(t, s, http.MethodPost, "/v2/commands", `{"action":"moveMouse","x":1,"y":2}`, "", lease.LeaseID)
	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorGeometryRequired)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("backend was called without generation: %#v", ops)
	}
}

func TestV2OriginTargetedClick(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	rr := serveLease(t, s, http.MethodPost, "/v2/commands",
		`{"action":"click","x":0,"y":0,"expected_generation":1}`, "", lease.LeaseID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	ops := inputOperations(backend)
	if len(ops) != 2 || ops[0].Name != desktopfake.OpMove || ops[0].Point != (desktop.Point{}) {
		t.Fatalf("operations = %#v, want move to origin then click", ops)
	}
}

func TestV2BatchStaleGeometryCarriesTypedCode(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), v2OnlyConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	body := `{"commands":[{"action":"moveMouse","x":10,"y":20,"expected_generation":2},{"action":"click"}]}`
	rr := serveLease(t, s, http.MethodPost, "/v2/commands/batch", body, "", lease.LeaseID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, want 200 accepted batch", rr.Code, rr.Body.String())
	}
	var result api.BatchResult
	if err := json.NewDecoder(rr.Body).Decode(&result); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	if result.Status != api.StatusFailed || len(result.Results) != 2 {
		t.Fatalf("result = %#v", result)
	}
	if result.Results[0].Status != api.StatusFailed || result.Results[0].Error == nil ||
		result.Results[0].Error.Code != api.ErrorStaleGeometry {
		t.Fatalf("failed result = %#v, want stale_geometry", result.Results[0])
	}
	if result.Results[1].Status != api.StatusSkipped {
		t.Fatalf("second result = %#v, want skipped", result.Results[1])
	}
	if result.Outcome == nil || result.Outcome.ErrorCode != api.ErrorStaleGeometry ||
		result.Outcome.FailedIndex != 0 || result.Outcome.Completed != 0 {
		t.Fatalf("outcome = %#v, want stale_geometry at index 0", result.Outcome)
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("operations = %#v, want no input", ops)
	}
}
