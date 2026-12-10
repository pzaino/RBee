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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/security"
)

func principalAuthenticator(id string, desktops, scopes []string) security.Authenticator {
	principal := security.Principal{ID: id, Desktops: desktops, Scopes: scopes}
	return security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return principal, nil
	})
}

func TestCommandRequiresDesktopGrant(t *testing.T) {
	backend := desktopfake.New()
	auth := principalAuthenticator("engine-1", []string{"other-desktop"}, []string{security.ScopeInputMouse, security.ScopeInputKeyboard})
	s := newTestServerWithAuth(t, backend, permissiveAdmission(), auth)

	rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusForbidden)
	}
	if body := strings.TrimSpace(rr.Body.String()); body != "forbidden" {
		t.Fatalf("body = %q, want %q", body, "forbidden")
	}
	if ops := backend.Operations(); len(ops) != 0 {
		t.Fatalf("desktop backend was called without a desktop grant: %v", ops)
	}
}

func TestCommandRequiresActionScope(t *testing.T) {
	tests := []struct {
		name   string
		action string
		scopes []string
	}{
		{name: "move without mouse scope", action: "moveMouse", scopes: []string{security.ScopeInputKeyboard}},
		{name: "click without mouse scope", action: "click", scopes: []string{security.ScopeInputKeyboard}},
		{name: "right click without mouse scope", action: "right_click", scopes: []string{security.ScopeInputKeyboard}},
		{name: "type without keyboard scope", action: "type", scopes: []string{security.ScopeInputMouse}},
		{name: "key tap without keyboard scope", action: "keyTap", scopes: []string{security.ScopeInputMouse}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := desktopfake.New()
			auth := principalAuthenticator("engine-1", []string{testDesktopID}, tt.scopes)
			s := newTestServerWithAuth(t, backend, permissiveAdmission(), auth)

			rr := serveServer(t, s, http.MethodPost, `{"action":"`+tt.action+`"}`)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want %d", rr.Code, http.StatusForbidden)
			}
			if ops := backend.Operations(); len(ops) != 0 {
				t.Fatalf("desktop backend was called without the %s scope: %v", tt.action, ops)
			}
		})
	}
}

func TestCommandWithGrantedScopeReachesBackend(t *testing.T) {
	backend := desktopfake.New()
	auth := principalAuthenticator("engine-1", []string{testDesktopID}, []string{security.ScopeInputMouse})
	s := newTestServerWithAuth(t, backend, permissiveAdmission(), auth)

	rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	if body := rr.Body.String(); body != "Command executed" {
		t.Fatalf("body = %q, want %q", body, "Command executed")
	}
	ops := backend.Operations()
	if len(ops) != 1 || ops[0].Name != desktopfake.OpClick || ops[0].Button != desktop.ButtonLeft {
		t.Fatalf("backend operations = %v, want one left click", ops)
	}
}

func TestUnknownActionIsRejectedWithoutExecution(t *testing.T) {
	backend := desktopfake.New()
	auth := principalAuthenticator("engine-1", []string{testDesktopID}, []string{security.ScopeInputMouse, security.ScopeInputKeyboard})
	s := newTestServerWithAuth(t, backend, permissiveAdmission(), auth)

	rr := serveServer(t, s, http.MethodPost, `{"action":"not_an_action"}`)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusInternalServerError)
	}
	if body := strings.TrimSpace(rr.Body.String()); body != "unknown action: not_an_action" {
		t.Fatalf("body = %q", body)
	}
	if ops := backend.Operations(); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an unknown action: %v", ops)
	}
}

func TestExecuteCommandRejectsUnknownAction(t *testing.T) {
	backend := desktopfake.New()
	err := executeCommand(context.Background(), command{Action: "not_an_action"}, backend)
	if err == nil || err.Error() != "unknown action: not_an_action" {
		t.Fatalf("error = %v, want unknown action", err)
	}
	if ops := backend.Operations(); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an unknown action: %v", ops)
	}
}

func TestCommandRequiresAuthenticatedPrincipalInContext(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"click"}`))
	rr := httptest.NewRecorder()
	s.commandHandler(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusUnauthorized)
	}
	if ops := backend.Operations(); len(ops) != 0 {
		t.Fatalf("desktop backend was called without a principal: %v", ops)
	}
}

func TestForbiddenCommandIsLoggedWithoutCredentialData(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	backend := desktopfake.New()
	auth := principalAuthenticator("engine-denied", []string{"other-desktop"}, []string{security.ScopeInputMouse})

	s, err := New(backend, permissiveAdmission(), logger, testCleanup, auth, testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusForbidden)
	}

	logged := logBuf.String()
	for _, want := range []string{`"msg":"command forbidden"`, `"principal":"engine-denied"`, `"action":"click"`} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log %q does not contain %q", logged, want)
		}
	}
	if strings.Contains(logged, "Bearer") {
		t.Fatalf("log contains authorization material: %q", logged)
	}
}
