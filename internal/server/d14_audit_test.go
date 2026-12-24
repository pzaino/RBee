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
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func TestD14AuditOmitsCallerRequestID(t *testing.T) {
	const requestID = "D14AuditRequestID-Marker_20261223"
	if err := api.ValidateRequestID(requestID); err != nil {
		t.Fatalf("synthetic request ID must be valid: %v", err)
	}

	var buffer bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buffer, &slog.HandlerOptions{Level: slog.LevelDebug}))
	backend := desktopfake.New()
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	s.logger = logger
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))

	rr := serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, requestID)
	if rr.Code != http.StatusOK {
		t.Fatalf("command status = %d, body = %s", rr.Code, rr.Body.String())
	}
	logs := buffer.String()
	if !strings.Contains(logs, `"msg":"command completed"`) ||
		!strings.Contains(logs, `"principal":"lease-principal"`) {
		t.Fatalf("expected command audit event missing from logs: %s", logs)
	}
	d14AssertNoRequestIDLeak(t, "json", logs, requestID)
}

func d14CaptureLogger(format string, level slog.Level) (*slog.Logger, *bytes.Buffer) {
	var buffer bytes.Buffer
	options := &slog.HandlerOptions{Level: level}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(&buffer, options)), &buffer
	}
	return slog.New(slog.NewTextHandler(&buffer, options)), &buffer
}

func d14AssertNoRequestIDLeak(t *testing.T, format, logs string, markers ...string) {
	t.Helper()
	if format == "json" {
		for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("decode JSON audit record %q: %v", line, err)
			}
			if _, present := record["request_id"]; present {
				t.Fatalf("JSON audit record contains request_id attribute: %s", line)
			}
		}
	} else {
		if strings.Contains(logs, "request_id=") || strings.Contains(logs, `"request_id"=`) {
			t.Fatalf("text audit log contains request_id attribute: %s", logs)
		}
	}
	for _, marker := range markers {
		if marker != "" && strings.Contains(logs, marker) {
			t.Fatalf("audit log leaked synthetic marker %q: %s", marker, logs)
		}
	}
}

func d14TextKV(key, value string) string {
	if value == "" || strings.ContainsAny(value, " \t\r\n\"=") {
		return key + "=" + strconv.Quote(value)
	}
	return key + "=" + value
}

func d14RequireEvent(t *testing.T, format, logs, msg, level string, fields map[string]string) {
	t.Helper()
	level = strings.ToUpper(level)
	if format == "json" {
		for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("decode JSON audit record %q: %v", line, err)
			}
			if fmt.Sprint(record["msg"]) != msg || fmt.Sprint(record["level"]) != level {
				continue
			}
			ok := true
			for key, want := range fields {
				if fmt.Sprint(record[key]) != want {
					ok = false
					break
				}
			}
			if ok {
				return
			}
		}
		t.Fatalf("missing JSON audit event msg=%q level=%s fields=%v in logs: %s", msg, level, fields, logs)
	}
	msgFragment := "msg=" + strconv.Quote(msg)
	levelFragment := "level=" + level
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if !strings.Contains(line, msgFragment) || !strings.Contains(line, levelFragment) {
			continue
		}
		ok := true
		for key, want := range fields {
			if !strings.Contains(line, d14TextKV(key, want)) {
				ok = false
				break
			}
		}
		if ok {
			return
		}
	}
	t.Fatalf("missing text audit event msg=%q level=%s fields=%v in logs: %s", msg, level, fields, logs)
}

func TestD14AuditWriterMatrixSuppressesRequestIDs(t *testing.T) {
	const (
		baseMarker   = "D14WriterMarker_20261223"
		rawErrMarker = "D14RawBackendErrorCanary"
		payload      = "D14TypedTextCanary"
	)
	markers := []string{
		baseMarker,
		baseMarker + "-suffix",
		"prefix-" + baseMarker,
		rawErrMarker,
		payload,
	}
	singleMessages := map[executor.Status]struct {
		msg   string
		level string
	}{
		executor.StatusCompleted:   {"command completed", "DEBUG"},
		executor.StatusFailed:      {"command execution failed", "ERROR"},
		executor.StatusTimeout:     {"command execution timeout", "WARN"},
		executor.StatusCancelled:   {"command execution cancelled", "WARN"},
		executor.StatusUnavailable: {"command execution unavailable", "WARN"},
		executor.Status("bogus"):   {"command execution failed", "ERROR"},
	}
	batchMessages := map[executor.Status]struct {
		msg   string
		level string
	}{
		executor.StatusCompleted:   {"batch completed", "DEBUG"},
		executor.StatusFailed:      {"batch command failed", "ERROR"},
		executor.StatusTimeout:     {"batch execution timeout", "WARN"},
		executor.StatusCancelled:   {"batch execution cancelled", "WARN"},
		executor.StatusUnavailable: {"batch execution unavailable", "WARN"},
		executor.Status("bogus"):   {"batch execution failed", "ERROR"},
	}

	for _, format := range []string{"json", "text"} {
		t.Run(format, func(t *testing.T) {
			backend := desktopfake.New()
			logger, buffer := d14CaptureLogger(format, slog.LevelDebug)
			s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
			s.logger = logger

			for _, v2 := range []bool{false, true} {
				for _, status := range []executor.Status{
					executor.StatusCompleted,
					executor.StatusFailed,
					executor.StatusTimeout,
					executor.StatusCancelled,
					executor.StatusUnavailable,
					executor.Status("bogus"),
				} {
					for _, requestID := range markers[:3] {
						buffer.Reset()
						outcome := executor.Outcome{
							Status:      status,
							Effect:      executor.EffectDispatched,
							Completed:   1,
							Total:       1,
							FailedIndex: -1,
							RequestID:   requestID,
						}
						if status != executor.StatusCompleted {
							outcome.Effect = executor.EffectPartial
							outcome.Completed = 0
							outcome.FailedIndex = 0
							outcome.Err = errors.New(rawErrMarker)
						}
						if status == executor.Status("bogus") {
							outcome.Effect = executor.EffectUnknown
						}
						rr := httptest.NewRecorder()
						s.writeSingleOutcome(rr, "d14-principal", "click", v2, outcome)
						logs := buffer.String()
						want := singleMessages[status]
						fields := map[string]string{
							"principal": "d14-principal",
							"action":    "click",
							"replayed":  "false",
						}
						if status != executor.StatusCompleted && status != executor.Status("bogus") {
							fields["effect"] = string(outcome.Effect)
							fields["completed"] = strconv.Itoa(outcome.Completed)
							fields["total"] = strconv.Itoa(outcome.Total)
						}
						if status == executor.StatusFailed {
							wantClass := "execution_failed"
							if v2 {
								wantClass = "internal_error"
							}
							fields["error_class"] = wantClass
						}
						if status == executor.Status("bogus") {
							fields["error_class"] = "unknown_outcome"
						}
						d14RequireEvent(t, format, logs, want.msg, want.level, fields)
						d14AssertNoRequestIDLeak(t, format, logs, markers...)
						if v2 {
							if !strings.Contains(rr.Body.String(), `"request_id":"`+requestID+`"`) {
								t.Fatalf("v2 response lost request identity for status %s: %s", status, rr.Body.String())
							}
						} else if strings.Contains(rr.Body.String(), requestID) {
							t.Fatalf("v1 response unexpectedly carried request ID: %s", rr.Body.String())
						}
					}
				}

				for _, status := range []executor.Status{
					executor.StatusCompleted,
					executor.StatusFailed,
					executor.StatusTimeout,
					executor.StatusCancelled,
					executor.StatusUnavailable,
					executor.Status("bogus"),
				} {
					for _, requestID := range markers[:3] {
						buffer.Reset()
						commands := []api.Command{
							{Action: api.ActionClick},
							{Action: api.ActionType, Value: payload},
						}
						outcome := executor.Outcome{
							Status:      status,
							Effect:      executor.EffectDispatched,
							Completed:   2,
							Total:       2,
							FailedIndex: -1,
							RequestID:   requestID,
						}
						if status != executor.StatusCompleted {
							outcome.Effect = executor.EffectPartial
							outcome.Completed = 1
							outcome.FailedIndex = 0
							outcome.Err = errors.New(rawErrMarker)
						}
						if status == executor.Status("bogus") {
							outcome.Effect = executor.EffectUnknown
						}
						rr := httptest.NewRecorder()
						s.writeBatchOutcome(rr, "d14-principal", commands, v2, outcome)
						logs := buffer.String()
						want := batchMessages[status]
						fields := map[string]string{
							"principal": "d14-principal",
							"replayed":  "false",
						}
						if status == executor.StatusCompleted {
							fields["commands"] = "2"
							fields["effect"] = string(outcome.Effect)
						} else if status == executor.StatusFailed {
							fields["index"] = "0"
							fields["action"] = "click"
							fields["completed"] = strconv.Itoa(outcome.Completed)
							fields["total"] = strconv.Itoa(outcome.Total)
							fields["effect"] = string(outcome.Effect)
							fields["error_class"] = "execution_failed"
						} else if status == executor.Status("bogus") {
							fields["error_class"] = "unknown_outcome"
						} else {
							fields["effect"] = string(outcome.Effect)
							fields["completed"] = strconv.Itoa(outcome.Completed)
							fields["total"] = strconv.Itoa(outcome.Total)
						}
						d14RequireEvent(t, format, logs, want.msg, want.level, fields)
						d14AssertNoRequestIDLeak(t, format, logs, markers...)
						if v2 {
							if !strings.Contains(rr.Body.String(), `"request_id":"`+requestID+`"`) {
								t.Fatalf("v2 batch response lost request identity for status %s: %s", status, rr.Body.String())
							}
						} else if strings.Contains(rr.Body.String(), requestID) {
							t.Fatalf("v1 batch response unexpectedly carried request ID: %s", rr.Body.String())
						}
					}
				}
			}

			// The batch path has a separate event for an invalid failure index.
			buffer.Reset()
			rr := httptest.NewRecorder()
			s.writeBatchOutcome(rr, "d14-principal", []api.Command{{Action: api.ActionClick}}, true, executor.Outcome{
				Status:      executor.StatusFailed,
				Effect:      executor.EffectNotStarted,
				FailedIndex: -1,
				Total:       1,
				RequestID:   baseMarker,
			})
			d14RequireEvent(t, format, buffer.String(), "batch execution failed", "ERROR", map[string]string{
				"principal":   "d14-principal",
				"error_class": "invalid_outcome",
			})
			d14AssertNoRequestIDLeak(t, format, buffer.String(), markers...)

			// Submission errors cover the conflict warning and ordinary debug
			// rejection branches without accepting a caller identifier.
			buffer.Reset()
			rr = httptest.NewRecorder()
			s.writeSubmitError(rr, "d14-principal", executor.ErrRequestConflict)
			if rr.Code != http.StatusConflict {
				t.Fatalf("conflict response status = %d, want 409", rr.Code)
			}
			d14RequireEvent(t, format, buffer.String(), "request id conflict", "WARN", map[string]string{
				"principal":   "d14-principal",
				"error_class": "request_id_conflict",
			})
			d14AssertNoRequestIDLeak(t, format, buffer.String(), markers...)

			buffer.Reset()
			rr = httptest.NewRecorder()
			s.writeSubmitError(rr, "d14-principal", executor.ErrQueueFull)
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("queue-full response status = %d, want 503", rr.Code)
			}
			d14RequireEvent(t, format, buffer.String(), "command submission rejected", "DEBUG", map[string]string{
				"principal":   "d14-principal",
				"error_class": "queue_full",
			})
			d14AssertNoRequestIDLeak(t, format, buffer.String(), markers...)
		})
	}
}

func TestD14AuditFormatsAndLevelsSuppressRequestIDs(t *testing.T) {
	const (
		requestID    = "D14LevelMarker_20261223"
		failureID    = requestID + "-failure"
		rawErrMarker = "D14LevelRawBackendCanary"
		typedMarker  = "D14LevelTypedPayloadCanary"
	)
	markers := []string{requestID, failureID, "prefix-" + requestID, rawErrMarker, typedMarker}
	levels := []struct {
		name  string
		level slog.Level
	}{
		{"debug", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"error", slog.LevelError},
	}
	for _, format := range []string{"json", "text"} {
		for _, levelCase := range levels {
			t.Run(format+"/"+levelCase.name, func(t *testing.T) {
				backend := desktopfake.New()
				logger, buffer := d14CaptureLogger(format, levelCase.level)
				s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
				s.logger = logger

				lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
				body := `{"action":"click"}`
				if rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", body, "", lease.LeaseID, requestID); rr.Code != http.StatusOK {
					t.Fatalf("first command status = %d, body = %s", rr.Code, rr.Body.String())
				}
				if rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", body, "", lease.LeaseID, requestID); rr.Code != http.StatusOK {
					t.Fatalf("replay status = %d, body = %s", rr.Code, rr.Body.String())
				}
				conflictBody := `{"action":"type","value":"` + typedMarker + `"}`
				if rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", conflictBody, "", lease.LeaseID, requestID); rr.Code != http.StatusConflict {
					t.Fatalf("conflict status = %d, body = %s", rr.Code, rr.Body.String())
				}
				backend.FailNext(desktopfake.OpClick, errors.New(rawErrMarker))
				if rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", body, "", lease.LeaseID, failureID); rr.Code != http.StatusInternalServerError {
					t.Fatalf("failure status = %d, body = %s", rr.Code, rr.Body.String())
				}

				logs := buffer.String()
				switch levelCase.name {
				case "debug":
					d14RequireEvent(t, format, logs, "command completed", "DEBUG", map[string]string{
						"principal": "lease-principal", "action": "click", "effect": "dispatched", "replayed": "false",
					})
				case "info":
					d14RequireEvent(t, format, logs, "lease acquired", "INFO", map[string]string{
						"principal": "lease-principal", "desktop": testDesktopID, "generation": "1",
					})
				case "warn":
					d14RequireEvent(t, format, logs, "request id conflict", "WARN", map[string]string{
						"principal": "lease-principal", "error_class": "request_id_conflict",
					})
				case "error":
					d14RequireEvent(t, format, logs, "command execution failed", "ERROR", map[string]string{
						"principal": "lease-principal", "action": "click", "error_class": "internal_error",
					})
				}
				if levelCase.level > slog.LevelDebug && strings.Contains(logs, "command completed") {
					t.Fatalf("debug event was not suppressed at level %s: %s", levelCase.name, logs)
				}
				if levelCase.level > slog.LevelInfo && strings.Contains(logs, "lease acquired") {
					t.Fatalf("info event was not suppressed at level %s: %s", levelCase.name, logs)
				}
				if levelCase.level > slog.LevelWarn && strings.Contains(logs, "request id conflict") {
					t.Fatalf("warn event was not suppressed at level %s: %s", levelCase.name, logs)
				}
				d14AssertNoRequestIDLeak(t, format, logs, markers...)
			})
		}
	}
}

func TestD14AuditHTTPReplayConflictOutcomeAndWireIdentity(t *testing.T) {
	const (
		cmdID        = "D14HttpMarker_20261223"
		batchID      = "D14HttpBatchMarker_20261223"
		v1ID         = "D14HttpV1Marker_20261223"
		v1BatchID    = "D14HttpV1BatchMarker_20261223"
		inflightID   = "D14InflightMarker_20261223"
		missingID    = "D14MissingMarker_20261223"
		invalidID    = "bad request"
		duplicateOne = "D14DuplicateMarkerOne_20261223"
		duplicateTwo = "D14DuplicateMarkerTwo_20261223"
		typedCanary  = "D14HttpTypedPayloadCanary"
	)
	maxID := "D14MaxMarker_" + strings.Repeat("a", 128-len("D14MaxMarker_"))
	if len(maxID) != 128 {
		t.Fatalf("max synthetic request ID length = %d, want 128", len(maxID))
	}
	for _, id := range []string{cmdID, batchID, v1ID, v1BatchID, maxID, inflightID, missingID, duplicateOne, duplicateTwo} {
		if err := api.ValidateRequestID(id); err != nil {
			t.Fatalf("synthetic request ID %q must be valid: %v", id, err)
		}
	}

	backend := desktopfake.New()
	logger, buffer := d14CaptureLogger("json", slog.LevelDebug)
	s := newLeaseTestServerWithConfig(t, backend, security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	s.logger = logger
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	buffer.Reset()

	expectOps := func(want int) {
		t.Helper()
		if got := len(inputOperations(backend)); got != want {
			t.Fatalf("backend input operations = %d, want %d", got, want)
		}
	}
	checkNoLeak := func(markers ...string) {
		t.Helper()
		d14AssertNoRequestIDLeak(t, "json", buffer.String(), markers...)
	}

	// V2 single completion, replay and conflict.
	buffer.Reset()
	rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, cmdID)
	if rr.Code != http.StatusOK {
		t.Fatalf("v2 command status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var single api.Result
	if err := json.Unmarshal(rr.Body.Bytes(), &single); err != nil {
		t.Fatalf("decode v2 command: %v", err)
	}
	if single.Outcome == nil || single.Outcome.RequestID != cmdID || single.Outcome.Status != api.OutcomeStatusCompleted {
		t.Fatalf("v2 command outcome = %#v", single.Outcome)
	}
	d14RequireEvent(t, "json", buffer.String(), "command completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "action": "click", "effect": "dispatched", "replayed": "false",
	})
	checkNoLeak(cmdID, "prefix-"+cmdID, cmdID+"-suffix")
	expectOps(1)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, cmdID)
	if rr.Code != http.StatusOK {
		t.Fatalf("v2 replay status = %d, body = %s", rr.Code, rr.Body.String())
	}
	single = api.Result{}
	if err := json.Unmarshal(rr.Body.Bytes(), &single); err != nil {
		t.Fatalf("decode v2 replay: %v", err)
	}
	if single.Outcome == nil || single.Outcome.RequestID != cmdID {
		t.Fatalf("v2 replay outcome = %#v", single.Outcome)
	}
	d14RequireEvent(t, "json", buffer.String(), "command completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "action": "click", "effect": "dispatched", "replayed": "true",
	})
	checkNoLeak(cmdID)
	expectOps(1)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"type","value":"`+typedCanary+`"}`, "", lease.LeaseID, cmdID)
	if rr.Code != http.StatusConflict {
		t.Fatalf("v2 conflict status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var errResp api.ErrorResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode v2 conflict: %v", err)
	}
	if errResp.Error.Code != api.ErrorRequestIDConflict {
		t.Fatalf("v2 conflict code = %q, want %q", errResp.Error.Code, api.ErrorRequestIDConflict)
	}
	d14RequireEvent(t, "json", buffer.String(), "request id conflict", "WARN", map[string]string{
		"principal": "lease-principal", "error_class": "request_id_conflict",
	})
	checkNoLeak(cmdID, typedCanary)
	expectOps(1)

	// V2 batch completion, replay and conflict.
	batchBody := `{"commands":[{"action":"click"},{"action":"type","value":"` + typedCanary + `"}]}`
	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands/batch", batchBody, "", lease.LeaseID, batchID)
	if rr.Code != http.StatusOK {
		t.Fatalf("v2 batch status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var batchResp api.BatchResult
	if err := json.Unmarshal(rr.Body.Bytes(), &batchResp); err != nil {
		t.Fatalf("decode v2 batch: %v", err)
	}
	if batchResp.Outcome == nil || batchResp.Outcome.RequestID != batchID || len(batchResp.Results) != 2 {
		t.Fatalf("v2 batch outcome = %#v", batchResp)
	}
	d14RequireEvent(t, "json", buffer.String(), "batch completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "commands": "2", "effect": "dispatched", "replayed": "false",
	})
	checkNoLeak(batchID, typedCanary)
	expectOps(3)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands/batch", batchBody, "", lease.LeaseID, batchID)
	if rr.Code != http.StatusOK {
		t.Fatalf("v2 batch replay status = %d, body = %s", rr.Code, rr.Body.String())
	}
	batchResp = api.BatchResult{}
	if err := json.Unmarshal(rr.Body.Bytes(), &batchResp); err != nil {
		t.Fatalf("decode v2 batch replay: %v", err)
	}
	if batchResp.Outcome == nil || batchResp.Outcome.RequestID != batchID {
		t.Fatalf("v2 batch replay outcome = %#v", batchResp.Outcome)
	}
	d14RequireEvent(t, "json", buffer.String(), "batch completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "commands": "2", "effect": "dispatched", "replayed": "true",
	})
	checkNoLeak(batchID)
	expectOps(3)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands/batch", `{"commands":[{"action":"click"}]}`, "", lease.LeaseID, batchID)
	if rr.Code != http.StatusConflict {
		t.Fatalf("v2 batch conflict status = %d, body = %s", rr.Code, rr.Body.String())
	}
	d14RequireEvent(t, "json", buffer.String(), "request id conflict", "WARN", map[string]string{
		"principal": "lease-principal", "error_class": "request_id_conflict",
	})
	checkNoLeak(batchID)
	expectOps(3)

	// V1 single and batch completion, replay and conflict.
	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, v1ID)
	if rr.Code != http.StatusOK {
		t.Fatalf("v1 command status = %d, body = %s", rr.Code, rr.Body.String())
	}
	d14RequireEvent(t, "json", buffer.String(), "command completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "action": "click", "effect": "dispatched", "replayed": "false",
	})
	checkNoLeak(v1ID)
	expectOps(4)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"click"}`, "", lease.LeaseID, v1ID)
	if rr.Code != http.StatusOK {
		t.Fatalf("v1 replay status = %d, body = %s", rr.Code, rr.Body.String())
	}
	d14RequireEvent(t, "json", buffer.String(), "command completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "action": "click", "effect": "dispatched", "replayed": "true",
	})
	checkNoLeak(v1ID)
	expectOps(4)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v1/rb", `{"action":"type","value":"`+typedCanary+`"}`, "", lease.LeaseID, v1ID)
	if rr.Code != http.StatusConflict {
		t.Fatalf("v1 conflict status = %d, body = %s", rr.Code, rr.Body.String())
	}
	d14RequireEvent(t, "json", buffer.String(), "request id conflict", "WARN", map[string]string{
		"principal": "lease-principal", "error_class": "request_id_conflict",
	})
	checkNoLeak(v1ID, typedCanary)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v1/rb/batch", batchBody, "", lease.LeaseID, v1BatchID)
	if rr.Code != http.StatusOK {
		t.Fatalf("v1 batch status = %d, body = %s", rr.Code, rr.Body.String())
	}
	d14RequireEvent(t, "json", buffer.String(), "batch completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "commands": "2", "effect": "dispatched", "replayed": "false",
	})
	checkNoLeak(v1BatchID, typedCanary)
	expectOps(6)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v1/rb/batch", batchBody, "", lease.LeaseID, v1BatchID)
	if rr.Code != http.StatusOK {
		t.Fatalf("v1 batch replay status = %d, body = %s", rr.Code, rr.Body.String())
	}
	d14RequireEvent(t, "json", buffer.String(), "batch completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "commands": "2", "effect": "dispatched", "replayed": "true",
	})
	checkNoLeak(v1BatchID)
	expectOps(6)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v1/rb/batch", `{"commands":[{"action":"click"}]}`, "", lease.LeaseID, v1BatchID)
	if rr.Code != http.StatusConflict {
		t.Fatalf("v1 batch conflict status = %d, body = %s", rr.Code, rr.Body.String())
	}
	checkNoLeak(v1BatchID)
	expectOps(6)

	// Maximum-length valid ID in request header and lookup path.
	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, maxID)
	if rr.Code != http.StatusOK {
		t.Fatalf("max-length command status = %d, body = %s", rr.Code, rr.Body.String())
	}
	single = api.Result{}
	if err := json.Unmarshal(rr.Body.Bytes(), &single); err != nil {
		t.Fatalf("decode max-length outcome: %v", err)
	}
	if single.Outcome == nil || single.Outcome.RequestID != maxID {
		t.Fatalf("max-length outcome identity = %#v", single.Outcome)
	}
	checkNoLeak(maxID)
	expectOps(7)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodGet, "/v2/requests/"+maxID, "", "", "", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("max-length lookup status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var outcome api.RequestOutcome
	if err := json.Unmarshal(rr.Body.Bytes(), &outcome); err != nil {
		t.Fatalf("decode max-length lookup: %v", err)
	}
	if outcome.RequestID != maxID || outcome.Status != string(api.OutcomeStatusCompleted) {
		t.Fatalf("max-length lookup outcome = %#v", outcome)
	}
	d14RequireEvent(t, "json", buffer.String(), "request outcome read", "DEBUG", map[string]string{
		"principal": "lease-principal", "terminal": "true", "status": "completed",
	})
	checkNoLeak(maxID)
	expectOps(7)

	// Missing and foreign-principal outcomes retain authorization and exact 404.
	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodGet, "/v2/requests/"+missingID, "", "", "", "")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("missing outcome status = %d, body = %s", rr.Code, rr.Body.String())
	}
	d14RequireEvent(t, "json", buffer.String(), "request outcome not found", "DEBUG", map[string]string{
		"principal": "lease-principal",
	})
	checkNoLeak(missingID)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodGet, "/v2/requests/"+cmdID, "", "other", "", "")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("foreign outcome status = %d, body = %s", rr.Code, rr.Body.String())
	}
	d14RequireEvent(t, "json", buffer.String(), "request outcome not found", "DEBUG", map[string]string{
		"principal": "other-principal",
	})
	checkNoLeak(cmdID)

	rr = serveRequestID(t, s, http.MethodGet, "/v2/requests/"+cmdID, "", "", "", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("owner outcome status = %d, body = %s", rr.Code, rr.Body.String())
	}
	outcome = api.RequestOutcome{}
	if err := json.Unmarshal(rr.Body.Bytes(), &outcome); err != nil {
		t.Fatalf("decode owner outcome: %v", err)
	}
	if outcome.RequestID != cmdID || outcome.Status != string(api.OutcomeStatusCompleted) {
		t.Fatalf("owner outcome = %#v", outcome)
	}

	// In-flight and terminal reconciliation for the in-flight request.
	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()
	done := make(chan *httptest.ResponseRecorder, 1)
	buffer.Reset()
	go func() {
		done <- serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, inflightID)
	}()
	select {
	case <-block.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight command did not reach the backend")
	}

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodGet, "/v2/requests/"+inflightID, "", "", "", "")
	if rr.Code != http.StatusAccepted || rr.Header().Get("Retry-After") != "1" {
		t.Fatalf("in-flight lookup status = %d Retry-After=%q body = %s", rr.Code, rr.Header().Get("Retry-After"), rr.Body.String())
	}
	outcome = api.RequestOutcome{}
	if err := json.Unmarshal(rr.Body.Bytes(), &outcome); err != nil {
		t.Fatalf("decode in-flight outcome: %v", err)
	}
	if outcome.RequestID != inflightID || outcome.Status != api.StatusInProgress {
		t.Fatalf("in-flight outcome = %#v", outcome)
	}
	d14RequireEvent(t, "json", buffer.String(), "request outcome read", "DEBUG", map[string]string{
		"principal": "lease-principal", "terminal": "false",
	})
	checkNoLeak(inflightID)

	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodGet, "/v2/requests/"+inflightID, "", "other", "", "")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("foreign in-flight lookup status = %d, body = %s", rr.Code, rr.Body.String())
	}
	d14RequireEvent(t, "json", buffer.String(), "request outcome not found", "DEBUG", map[string]string{
		"principal": "other-principal",
	})
	checkNoLeak(inflightID)

	block.Release()
	select {
	case rr = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight command did not complete")
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("in-flight completion status = %d, body = %s", rr.Code, rr.Body.String())
	}
	expectOps(8)

	// Invalid and duplicate request-ID headers keep their existing 400
	// behavior and are not logged.
	buffer.Reset()
	rr = serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, invalidID)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid request ID status = %d, body = %s", rr.Code, rr.Body.String())
	}
	checkNoLeak(invalidID)
	expectOps(8)

	buffer.Reset()
	req := httptest.NewRequest(http.MethodPost, "/v2/commands", strings.NewReader(`{"action":"click"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(api.LeaseHeader, lease.LeaseID)
	req.Header.Add(api.RequestIDHeader, duplicateOne)
	req.Header.Add(api.RequestIDHeader, duplicateTwo)
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("duplicate request ID status = %d, body = %s", rr.Code, rr.Body.String())
	}
	checkNoLeak(duplicateOne, duplicateTwo)
	expectOps(8)
}

func TestD14AuditConcurrentReplayCoalescesWithoutIDLeak(t *testing.T) {
	const requestID = "D14CoalesceMarker_20261223"
	if err := api.ValidateRequestID(requestID); err != nil {
		t.Fatalf("synthetic request ID must be valid: %v", err)
	}
	backend := desktopfake.New()
	admission := permissiveAdmission()
	logger, buffer := d14CaptureLogger("json", slog.LevelDebug)
	s, _ := newMetricsTestServer(t, backend, admission, logger, security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
	buffer.Reset()

	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstDone <- serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, requestID)
	}()
	select {
	case <-block.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("first coalesced command did not start")
	}

	secondDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		secondDone <- serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, requestID)
	}()
	block.Release()

	var responses [2]*httptest.ResponseRecorder
	for i, ch := range []chan *httptest.ResponseRecorder{firstDone, secondDone} {
		select {
		case responses[i] = <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("coalesced response %d did not complete", i)
		}
		if responses[i].Code != http.StatusOK {
			t.Fatalf("coalesced response %d status = %d, body = %s", i, responses[i].Code, responses[i].Body.String())
		}
		var result api.Result
		if err := json.Unmarshal(responses[i].Body.Bytes(), &result); err != nil {
			t.Fatalf("decode coalesced response %d: %v", i, err)
		}
		if result.Outcome == nil || result.Outcome.RequestID != requestID {
			t.Fatalf("coalesced response %d outcome = %#v", i, result.Outcome)
		}
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("backend operations = %d, want one execution for coalesced replay", len(ops))
	}
	if work := admission.work(); len(work) != 1 || work[0] != 1 {
		t.Fatalf("work charges = %v, want one single-unit charge", work)
	}
	logs := buffer.String()
	d14RequireEvent(t, "json", logs, "command completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "action": "click", "replayed": "false",
	})
	d14RequireEvent(t, "json", logs, "command completed", "DEBUG", map[string]string{
		"principal": "lease-principal", "action": "click", "replayed": "true",
	})
	d14AssertNoRequestIDLeak(t, "json", logs, requestID, "prefix-"+requestID, requestID+"-suffix")
}
