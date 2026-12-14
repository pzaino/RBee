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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func leaseAuthenticator(r *http.Request) (security.Principal, error) {
	id := "lease-principal"
	if token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); token == "other" {
		id = "other-principal"
	}
	return security.Principal{
		ID:       id,
		Desktops: []string{testDesktopID},
		Scopes: []string{
			security.ScopeDesktopRead,
			security.ScopeLeaseManage,
			security.ScopeInputMouse,
			security.ScopeInputKeyboard,
		},
	}, nil
}

func newLeaseTestServer(t *testing.T, backend *desktopfake.Backend, auth security.Authenticator) *Server {
	t.Helper()
	return newLeaseTestServerWithConfig(t, backend, auth, testServerConfig())
}

func newLeaseTestServerWithConfig(t *testing.T, backend *desktopfake.Backend, auth security.Authenticator, cfg Config) *Server {
	t.Helper()

	backend.SetInfo(desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600},
		GeometryGeneration: 1,
	})
	exec, err := executor.New(backend, executor.Config{
		QueueCapacity:      16,
		CommandTimeout:     2 * time.Second,
		DesktopID:          testDesktopID,
		LeaseDuration:      time.Minute,
		CleanupTimeout:     time.Second,
		OutcomeRetention:   time.Minute,
		OutcomeCapacity:    64,
		MaxScrollMagnitude: cfg.MaxScrollMagnitude,
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Probe(ctx); err != nil {
		t.Fatalf("executor.Probe: %v", err)
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanupCancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})

	s, err := New(exec, permissiveAdmission(), testLogger(), auth, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func serveLease(t *testing.T, s *Server, method, path, body, bearer, leaseID string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if leaseID != "" {
		req.Header.Set(api.LeaseHeader, leaseID)
	}
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func decodeLease(t *testing.T, rr *httptest.ResponseRecorder) api.LeaseDescriptor {
	t.Helper()

	if rr.Code != http.StatusCreated && rr.Code != http.StatusOK {
		t.Fatalf("lease status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var lease api.LeaseDescriptor
	if err := json.NewDecoder(rr.Body).Decode(&lease); err != nil {
		t.Fatalf("decode lease: %v", err)
	}
	return lease
}

func TestSessionLifecycleOverHTTP(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))

	created := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	if created.LeaseID == "" || created.DesktopID != testDesktopID ||
		created.State != string(executor.LeaseStateLeased) || created.Generation != 1 {
		t.Fatalf("created lease = %#v", created)
	}
	status := decodeLease(t, serveLease(t, s, http.MethodGet, "/v2/sessions/"+created.LeaseID, "", "", created.LeaseID))
	if status.LeaseID != created.LeaseID || status.State != string(executor.LeaseStateLeased) {
		t.Fatalf("status = %#v", status)
	}
	renewed := decodeLease(t, serveLease(t, s, http.MethodPut, "/v2/sessions/"+created.LeaseID+"/lease", `{}`, "", created.LeaseID))
	if renewed.LeaseID != created.LeaseID || renewed.ExpiresAt == "" {
		t.Fatalf("renewed = %#v", renewed)
	}
	released := decodeLease(t, serveLease(t, s, http.MethodDelete, "/v2/sessions/"+created.LeaseID, `{}`, "", created.LeaseID))
	if released.State != string(executor.LeaseStateReleased) {
		t.Fatalf("released = %#v", released)
	}
	retained := decodeLease(t, serveLease(t, s, http.MethodGet, "/v2/sessions/"+created.LeaseID, "", "", ""))
	if retained.State != string(executor.LeaseStateReleased) {
		t.Fatalf("retained = %#v", retained)
	}
}

func TestSessionRequiresLeaseManageScope(t *testing.T) {
	backend := desktopfake.New()
	auth := security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return security.Principal{
			ID:       "input-only",
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeInputMouse},
		}, nil
	})
	s := newLeaseTestServer(t, backend, auth)

	rr := serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", "")
	assertErrorResponse(t, rr, http.StatusForbidden, api.ErrorForbidden)
}

func TestSessionConflictAndForeignLeaseStatus(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))

	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	rr := serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", "")
	assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseConflict)

	rr = serveLease(t, s, http.MethodGet, "/v2/sessions/"+lease.LeaseID, "", "other", "")
	assertErrorResponse(t, rr, http.StatusNotFound, api.ErrorNotFound)
}

func TestV1CommandsRequireMatchingLease(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))

	body := `{"action":"click"}`
	rr := serveLease(t, s, http.MethodPost, "/v1/rb", body, "", "")
	assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseRequired)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("backend was called without a lease: %v", ops)
	}

	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	rr = serveLease(t, s, http.MethodPost, "/v1/rb", body, "other", lease.LeaseID)
	assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseRequired)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("backend was called with a foreign lease: %v", ops)
	}

	rr = serveLease(t, s, http.MethodPost, "/v1/rb", body, "", lease.LeaseID)
	if rr.Code != http.StatusOK {
		t.Fatalf("leased command status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v, want one click", ops)
	}

	rr = serveLease(t, s, http.MethodPost, "/v1/rb", body, "", "bad lease")
	assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseRequired)
}

func TestReleaseHoldsLeaseUntilCleanupCompletes(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	block := backend.BlockNext(desktopfake.OpCleanup)
	defer block.Release()
	releaseDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		releaseDone <- serveLease(t, s, http.MethodDelete, "/v2/sessions/"+lease.LeaseID, `{}`, "", "")
	}()
	select {
	case <-block.Started():
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup did not start")
	}

	rr := serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", "")
	assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseConflict)

	block.Release()
	select {
	case released := <-releaseDone:
		if released.Code != http.StatusOK {
			t.Fatalf("release status = %d, body = %s", released.Code, released.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("release did not finish")
	}
	next := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	if next.Generation != lease.Generation+1 {
		t.Fatalf("next lease = %#v, want generation %d", next, lease.Generation+1)
	}
}

func TestCapabilitiesRequiresDesktopRead(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))

	rr := serveLease(t, s, http.MethodGet, "/v2/capabilities", "", "", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var capabilities api.Capabilities
	if err := json.NewDecoder(rr.Body).Decode(&capabilities); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if capabilities.DesktopID != testDesktopID || !capabilities.LeaseManagement ||
		!capabilities.PrintableASCII || !capabilities.Idempotency || len(capabilities.APIVersions) == 0 {
		t.Fatalf("capabilities = %#v", capabilities)
	}

	denied := newLeaseTestServer(t, desktopfake.New(), security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return security.Principal{ID: "lease-only", Desktops: []string{testDesktopID}, Scopes: []string{security.ScopeLeaseManage}}, nil
	}))
	rr = serveLease(t, denied, http.MethodGet, "/v2/capabilities", "", "", "")
	assertErrorResponse(t, rr, http.StatusForbidden, api.ErrorForbidden)
}

func TestReleaseFailureFaultsExecutor(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	backend.FailNext(desktopfake.OpCleanup, errors.New("synthetic cleanup failure"))

	rr := serveLease(t, s, http.MethodDelete, "/v2/sessions/"+lease.LeaseID, `{}`, "", "")
	assertErrorResponse(t, rr, http.StatusServiceUnavailable, api.ErrorUnavailable)
	if rr := serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("session after cleanup failure status = %d, want 503", rr.Code)
	}
}

func TestSessionMethodAndMediaRejections(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))

	rr := serveLease(t, s, http.MethodGet, "/v2/sessions", "", "", "")
	assertErrorResponse(t, rr, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed)
	if got := rr.Header().Get("Allow"); got != http.MethodPost {
		t.Fatalf("Allow = %q, want POST", got)
	}

	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	rr = serveLease(t, s, http.MethodPost, "/v2/sessions/"+lease.LeaseID, `{}`, "", "")
	assertErrorResponse(t, rr, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed)
	if got := rr.Header().Get("Allow"); got != "GET, DELETE" {
		t.Fatalf("Allow = %q, want GET, DELETE", got)
	}

	req := httptest.NewRequest(http.MethodDelete, "/v2/sessions/"+lease.LeaseID, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "text/plain")
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	assertErrorResponse(t, rr, http.StatusUnsupportedMediaType, api.ErrorUnsupportedMediaType)

	rr = serveLease(t, s, http.MethodPost, "/v2/capabilities", `{}`, "", "")
	assertErrorResponse(t, rr, http.StatusMethodNotAllowed, api.ErrorMethodNotAllowed)
	if got := rr.Header().Get("Allow"); got != http.MethodGet {
		t.Fatalf("Allow = %q, want GET", got)
	}
}

func TestSessionUnknownLeaseErrors(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))

	for _, test := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/v2/sessions/unknown", ""},
		{http.MethodPut, "/v2/sessions/unknown/lease", `{}`},
		{http.MethodDelete, "/v2/sessions/unknown", `{}`},
	} {
		rr := serveLease(t, s, test.method, test.path, test.body, "", "")
		assertErrorResponse(t, rr, http.StatusNotFound, api.ErrorNotFound)
	}
}

func TestSessionRejectsMalformedBodies(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))

	tests := []struct {
		name        string
		body        string
		contentType string
		wantStatus  int
		wantCode    api.ErrorCode
	}{
		{name: "missing media type", body: `{}`, contentType: "", wantStatus: http.StatusUnsupportedMediaType, wantCode: api.ErrorUnsupportedMediaType},
		{name: "null", body: `null`, contentType: "application/json", wantStatus: http.StatusBadRequest, wantCode: api.ErrorInvalidRequest},
		{name: "unknown field", body: `{"extra":true}`, contentType: "application/json", wantStatus: http.StatusBadRequest, wantCode: api.ErrorInvalidRequest},
		{name: "trailing value", body: `{} {}`, contentType: "application/json", wantStatus: http.StatusBadRequest, wantCode: api.ErrorInvalidRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v2/sessions", strings.NewReader(test.body))
			if test.contentType != "" {
				req.Header.Set("Content-Type", test.contentType)
			}
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, req)
			assertErrorResponse(t, rr, test.wantStatus, test.wantCode)
		})
	}
}
