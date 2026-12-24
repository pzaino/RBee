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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func auditLogger(buffer *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buffer, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestAuthenticationFailureAuditIsBounded(t *testing.T) {
	var buffer bytes.Buffer
	backend := desktopfake.New()
	exec := newTestExecutor(t, backend)
	s, err := New(exec, permissiveAdmission(), auditLogger(&buffer), security.AuthenticatorFunc(denyAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"click"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer canary-secret")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rr.Code)
	}
	logged := buffer.String()
	for _, want := range []string{`"msg":"authentication failed"`, `"error_class":"unauthenticated"`} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log %q does not contain %q", logged, want)
		}
	}
	if strings.Contains(logged, "canary-secret") {
		t.Fatalf("authentication log contains credential material: %q", logged)
	}
}

func TestLeaseLifecycleAudit(t *testing.T) {
	var buffer bytes.Buffer
	backend := desktopfake.New()
	exec := newTestExecutor(t, backend)
	s, err := New(exec, permissiveAdmission(), auditLogger(&buffer), security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	if rr := serveLease(t, s, http.MethodDelete, "/v2/sessions/"+lease.LeaseID, `{}`, "", ""); rr.Code != http.StatusOK {
		t.Fatalf("release status = %d, body = %s", rr.Code, rr.Body.String())
	}
	logged := buffer.String()
	for _, want := range []string{
		`"msg":"lease acquired"`,
		`"msg":"lease released"`,
		`"principal":"lease-principal"`,
		`"generation":1`,
		`"state":"released"`,
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log %q does not contain %q", logged, want)
		}
	}
	if strings.Contains(logged, lease.LeaseID) {
		t.Fatalf("lease log contains the raw lease identifier: %q", logged)
	}
}

func TestRequestReplayAndConflictAudit(t *testing.T) {
	var buffer bytes.Buffer
	backend := desktopfake.New()
	exec := newTestExecutor(t, backend)
	s, err := New(exec, permissiveAdmission(), auditLogger(&buffer), security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	requestID := "audit-request"

	if rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, requestID); rr.Code != http.StatusOK {
		t.Fatalf("first status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, requestID); rr.Code != http.StatusOK {
		t.Fatalf("replay status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"type","value":"canary-action-value"}`, "", lease.LeaseID, requestID); rr.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, body = %s", rr.Code, rr.Body.String())
	}

	logged := buffer.String()
	for _, want := range []string{
		`"msg":"command completed"`,
		`"replayed":false`,
		`"replayed":true`,
		`"msg":"request id conflict"`,
		`"error_class":"request_id_conflict"`,
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log %q does not contain %q", logged, want)
		}
	}
	// D14 audit privacy policy: caller request IDs stay out of audit logs
	// while outcome/registry behavior and stable conflict classification remain.
	d14AssertNoRequestIDLeak(t, "json", logged, requestID, "prefix-"+requestID, requestID+"-suffix")
	if strings.Contains(logged, "canary-action-value") {
		t.Fatalf("audit log contains command payload: %q", logged)
	}
}

func TestDuplicateSecurityHeadersAreRejected(t *testing.T) {
	backend := desktopfake.New()
	s := newLeaseTestServer(t, backend, security.AuthenticatorFunc(leaseAuthenticator))
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"click"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Add("Authorization", "Bearer first")
	req.Header.Add("Authorization", "Bearer second")
	req.Header.Add(api.LeaseHeader, lease.LeaseID)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("duplicate Authorization status = %d, want 401", rr.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"click"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Add(api.LeaseHeader, lease.LeaseID)
	req.Header.Add(api.LeaseHeader, "another-lease")
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate lease status = %d, want 409", rr.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"click"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(api.LeaseHeader, lease.LeaseID)
	req.Header.Add(api.RequestIDHeader, "first-request")
	req.Header.Add(api.RequestIDHeader, "second-request")
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("duplicate request id status = %d, want 400", rr.Code)
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("duplicate headers executed input: %#v", ops)
	}
}
