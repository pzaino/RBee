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
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func TestD07AuditRedactionFormatsLevelsAndOpenRequestIDPolicyDeviation(t *testing.T) {
	// Historical test name retained for traceability. D14 supersedes the
	// previous open request-ID policy: caller request IDs must be omitted from
	// every audit log format, level and branch while wire identities remain.
	credentialMarker := "D07-CREDENTIAL-MARKER-SECRET"
	authErrorMarker := "D07-AUTH-ERROR-MARKER"
	typedMarker := "D07-TYPED-TEXT-MARKER"
	rawBackendMarker := "D07-RAW-BACKEND-ERROR-MARKER"
	requestID := "D07-REQUEST-ID-MARKER-OPAQUE"
	const rawWindowID = uint32(4242427)

	for _, format := range []string{"json", "text"} {
		for _, levelName := range []string{"debug", "info"} {
			t.Run(format+"/"+levelName, func(t *testing.T) {
				level := slog.LevelDebug
				if levelName == "info" {
					level = slog.LevelInfo
				}
				var logBuf bytes.Buffer
				options := &slog.HandlerOptions{Level: level}
				var handler slog.Handler
				if format == "json" {
					handler = slog.NewJSONHandler(&logBuf, options)
				} else {
					handler = slog.NewTextHandler(&logBuf, options)
				}
				logger := slog.New(handler)

				backend := desktopfake.New()
				backend.SetInfo(desktop.Info{
					DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600},
					GeometryGeneration: 1,
				})
				backend.SetFocus(desktop.FocusStateKnown, rawWindowID, desktop.Rect{X: 100, Y: 80, Width: 300, Height: 200})
				exec := newTestExecutor(t, backend)
				auth := security.AuthenticatorFunc(func(r *http.Request) (security.Principal, error) {
					token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					if token == credentialMarker {
						return security.Principal{}, errors.New(authErrorMarker)
					}
					return security.Principal{
						ID:       "d07-audit-principal",
						Desktops: []string{testDesktopID},
						Scopes: []string{
							security.ScopeDesktopRead,
							security.ScopeLeaseManage,
							security.ScopeInputMouse,
							security.ScopeInputKeyboard,
							security.ScopeMetricsRead,
						},
					}, nil
				})
				s, err := New(exec, permissiveAdmission(), logger, auth, metricsServerConfig())
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				// Credential failure: raw bearer and raw authenticator error must
				// never appear in logs or response.
				rr := serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, credentialMarker, "")
				if rr.Code != http.StatusUnauthorized {
					t.Fatalf("bad credential status = %d", rr.Code)
				}
				if strings.Contains(rr.Body.String(), credentialMarker) || strings.Contains(rr.Body.String(), authErrorMarker) {
					t.Fatalf("credential response leaked markers: %s", rr.Body.String())
				}

				lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "token", ""))
				leaseID := lease.LeaseID
				focus := decodeFocusResponse(t, serveLease(t, s, http.MethodGet, "/v2/focus", "", "token", ""))
				if focus.FocusToken == nil || *focus.FocusToken == "" {
					t.Fatalf("focus response missing token: %#v", focus)
				}
				focusToken := *focus.FocusToken

				command := api.Command{Action: api.ActionType, Value: typedMarker}
				command.SetExpectedFocus(focusToken)
				body, err := json.Marshal(command)
				if err != nil {
					t.Fatalf("marshal guarded command: %v", err)
				}
				if rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", string(body), "token", leaseID, requestID); rr.Code != http.StatusOK {
					t.Fatalf("guarded command status = %d, body = %s", rr.Code, rr.Body.String())
				}

				// Conflicting payload under the same bounded request ID writes a
				// warning audit record that classifies the conflict without
				// recording the caller-controlled identifier.
				conflictBody := `{"action":"type","value":"` + typedMarker + `-conflict"}`
				if rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", conflictBody, "token", leaseID, requestID); rr.Code != http.StatusConflict {
					t.Fatalf("conflict status = %d, body = %s", rr.Code, rr.Body.String())
				}

				// Backend failure with a synthetic error marker must be logged as
				// a fixed execution_failed class without raw error text.
				backend.FailNext(desktopfake.OpClick, errors.New(rawBackendMarker))
				failureBody := `{"action":"click"}`
				failureRR := serveRequestID(t, s, http.MethodPost, "/v2/commands", failureBody, "token", leaseID, requestID+"-failure")
				if strings.Contains(failureRR.Body.String(), rawBackendMarker) {
					t.Fatalf("backend failure response leaked raw error: %s", failureRR.Body.String())
				}

				logs := logBuf.String()
				for name, marker := range map[string]string{
					"credential":        credentialMarker,
					"auth error":        authErrorMarker,
					"typed text":        typedMarker,
					"focus token":       focusToken,
					"lease id":          leaseID,
					"raw backend error": rawBackendMarker,
				} {
					if strings.Contains(logs, marker) {
						t.Errorf("%s/%s logs leaked %s marker: %s", format, levelName, name, logs)
					}
				}
				// D14 supersedes the previous open policy: the exact request ID
				// and deliberately generated variants must be absent from logs,
				// while the conflict event and stable classification remain.
				d14AssertNoRequestIDLeak(t, format, logs, requestID, "prefix-"+requestID, requestID+"-failure")
				if !strings.Contains(logs, "request id conflict") {
					t.Fatalf("%s/%s logs missing request conflict audit event: %s", format, levelName, logs)
				}
				payload, err := metrics.Render(s.metricsSnapshot())
				if err != nil {
					t.Fatalf("metrics.Render: %v", err)
				}
				for name, marker := range map[string]string{
					"credential":        credentialMarker,
					"auth error":        authErrorMarker,
					"typed text":        typedMarker,
					"focus token":       focusToken,
					"lease id":          leaseID,
					"request id":        requestID,
					"request id prefix": "prefix-" + requestID,
					"request id suffix": requestID + "-failure",
					"raw backend error": rawBackendMarker,
				} {
					if strings.Contains(string(payload), marker) {
						t.Errorf("metrics exposition leaked %s marker", name)
					}
				}
				_ = failureRR
			})
		}
	}
}

func decodeFocusResponse(t *testing.T, rr *httptest.ResponseRecorder) api.FocusObservation {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("focus status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var focus api.FocusObservation
	if err := json.Unmarshal(rr.Body.Bytes(), &focus); err != nil {
		t.Fatalf("decode focus response: %v", err)
	}
	return focus
}
