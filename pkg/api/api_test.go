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

package api

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDecodeCommandAcceptsSupportedActions(t *testing.T) {
	tests := []struct {
		name string
		body string
		want Command
	}{
		{
			name: "move mouse",
			body: `{"action":"moveMouse","x":640,"y":480}`,
			want: Command{Action: ActionMoveMouse, X: 640, Y: 480},
		},
		{
			name: "click",
			body: `{"action":"click"}`,
			want: Command{Action: ActionClick},
		},
		{
			name: "right click",
			body: `{"action":"right_click"}`,
			want: Command{Action: ActionRightClick},
		},
		{
			name: "type",
			body: `{"action":"type","value":"hello"}`,
			want: Command{Action: ActionType, Value: "hello"},
		},
		{
			name: "key tap",
			body: `{"action":"keyTap","value":"Return"}`,
			want: Command{Action: ActionKeyTap, Value: "Return"},
		},
		{
			name: "client field casing",
			body: `{"Action":"moveMouse","X":7,"Y":9}`,
			want: Command{Action: ActionMoveMouse, X: 7, Y: 9},
		},
		{
			name: "trailing whitespace",
			body: "{\"action\":\"click\"}\n\t ",
			want: Command{Action: ActionClick},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeCommand(strings.NewReader(tt.body))
			if err != nil {
				t.Fatalf("DecodeCommand: %v", err)
			}
			if got != tt.want {
				t.Fatalf("command = %#v, want %#v", got, tt.want)
			}
			if err := got.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}

func TestDecodeCommandRejectsInvalidRequests(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "empty", body: "", want: "decode command"},
		{name: "array", body: `[]`, want: "expected a JSON object"},
		{name: "string", body: `"click"`, want: "expected a JSON object"},
		{name: "null", body: `null`, want: "expected a JSON object"},
		{name: "unknown field", body: `{"action":"click","button":"left"}`, want: "unknown field"},
		{name: "duplicate field", body: `{"action":"click","action":"moveMouse"}`, want: "duplicate field"},
		{name: "duplicate field casing", body: `{"Action":"click","action":"moveMouse"}`, want: "duplicate field"},
		{name: "trailing JSON", body: `{"action":"click"}{"action":"click"}`, want: "more than one JSON value"},
		{name: "trailing text", body: `{"action":"click"} trailing`, want: "trailing data"},
		{name: "unterminated object", body: `{"action":"click"`, want: "decode command"},
		{name: "unterminated value", body: `{"action":`, want: `decode command field "action"`},
		{name: "wrong action type", body: `{"action":1}`, want: `decode command field "action"`},
		{name: "wrong coordinate type", body: `{"action":"moveMouse","x":"1"}`, want: `decode command field "x"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecodeCommand(strings.NewReader(tt.body)); err == nil {
				t.Fatal("DecodeCommand unexpectedly succeeded")
			} else if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}

func TestDecodeCommandRejectsNilReader(t *testing.T) {
	if _, err := DecodeCommand(nil); err == nil {
		t.Fatal("DecodeCommand unexpectedly accepted a nil reader")
	}
}

func TestDecodeCommandPropagatesReaderErrors(t *testing.T) {
	_, err := DecodeCommand(errorReader{})
	if err == nil {
		t.Fatal("DecodeCommand unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "synthetic read failure") {
		t.Fatalf("error = %q", err)
	}
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) {
	return 0, errors.New("synthetic read failure")
}

func TestCommandValidate(t *testing.T) {
	for _, action := range []Action{
		ActionMoveMouse,
		ActionClick,
		ActionRightClick,
		ActionType,
		ActionKeyTap,
	} {
		if err := (Command{Action: action}).Validate(); err != nil {
			t.Fatalf("action %q: %v", action, err)
		}
	}

	for _, action := range []Action{"", "scroll", "not_an_action"} {
		if err := (Command{Action: action}).Validate(); !errors.Is(err, ErrUnknownAction) {
			t.Fatalf("action %q error = %v, want ErrUnknownAction", action, err)
		}
	}
}

func TestDecodeBatchAcceptsCommands(t *testing.T) {
	body := `{"Commands":[{"Action":"moveMouse","X":1,"Y":2},{"action":"type","value":"hi"}]}`
	batch, err := DecodeBatch(strings.NewReader(body))
	if err != nil {
		t.Fatalf("DecodeBatch: %v", err)
	}
	if err := batch.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	want := []Command{
		{Action: ActionMoveMouse, X: 1, Y: 2},
		{Action: ActionType, Value: "hi"},
	}
	if len(batch.Commands) != len(want) {
		t.Fatalf("commands = %#v, want %#v", batch.Commands, want)
	}
	for i := range want {
		if batch.Commands[i] != want[i] {
			t.Fatalf("command %d = %#v, want %#v", i, batch.Commands[i], want[i])
		}
	}
}

func TestDecodeBatchRejectsInvalidRequests(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "empty", body: "", want: "decode batch"},
		{name: "array", body: `[]`, want: "expected a JSON object"},
		{name: "unknown field", body: `{"commands":[],"extra":1}`, want: "unknown field"},
		{name: "duplicate field", body: `{"commands":[],"Commands":[]}`, want: "duplicate field"},
		{name: "commands not array", body: `{"commands":{}}`, want: `decode batch field "commands"`},
		{name: "trailing JSON", body: `{"commands":[]}{"commands":[]}`, want: "more than one JSON value"},
		{name: "trailing text", body: `{"commands":[]} trailing`, want: "trailing data"},
		{name: "unterminated object", body: `{"commands":[]`, want: "decode batch"},
		{name: "null command", body: `{"commands":[null]}`, want: "expected a JSON object"},
		{name: "invalid command field", body: `{"commands":[{"action":"click","foo":1}]}`, want: "decode batch command 0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecodeBatch(strings.NewReader(tt.body)); err == nil {
				t.Fatal("DecodeBatch unexpectedly succeeded")
			} else if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}

func TestDecodeBatchRejectsNilReader(t *testing.T) {
	if _, err := DecodeBatch(nil); err == nil {
		t.Fatal("DecodeBatch unexpectedly accepted a nil reader")
	}
}

func TestBatchValidate(t *testing.T) {
	if err := (BatchRequest{}).Validate(); !errors.Is(err, ErrEmptyBatch) {
		t.Fatalf("empty batch error = %v, want ErrEmptyBatch", err)
	}
	unknown := BatchRequest{Commands: []Command{{Action: "scroll"}}}
	if err := unknown.Validate(); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("unknown action error = %v, want ErrUnknownAction", err)
	}
}

func TestBatchResponseShapes(t *testing.T) {
	success, err := json.Marshal(BatchResult{
		Status: StatusOK,
		Results: []BatchCommandResult{
			{Index: 0, Status: StatusOK},
			{Index: 1, Status: StatusOK},
		},
	})
	if err != nil {
		t.Fatalf("marshal batch success: %v", err)
	}
	wantSuccess := `{"status":"ok","results":[{"index":0,"status":"ok"},{"index":1,"status":"ok"}]}`
	if got := string(success); got != wantSuccess {
		t.Fatalf("batch success = %s", got)
	}

	failure, err := json.Marshal(BatchResult{
		Status: StatusFailed,
		Results: []BatchCommandResult{
			{Index: 0, Status: StatusFailed, Error: &ErrorDetail{Code: ErrorInternal, Message: "internal error"}},
			{Index: 1, Status: StatusSkipped},
		},
	})
	if err != nil {
		t.Fatalf("marshal batch failure: %v", err)
	}
	wantFailure := `{"status":"failed","results":[{"index":0,"status":"failed","error":{"code":"internal_error","message":"internal error"}},{"index":1,"status":"skipped"}]}`
	if got := string(failure); got != wantFailure {
		t.Fatalf("batch failure = %s", got)
	}
}

func TestResponseShapes(t *testing.T) {
	success, err := json.Marshal(Result{Status: StatusOK})
	if err != nil {
		t.Fatalf("marshal success: %v", err)
	}
	if got := string(success); got != `{"status":"ok"}` {
		t.Fatalf("success = %s", got)
	}

	failure, err := json.Marshal(ErrorResponse{Error: ErrorDetail{
		Code:    ErrorInvalidAction,
		Message: "unknown action",
	}})
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	if got := string(failure); got != `{"error":{"code":"invalid_action","message":"unknown action"}}` {
		t.Fatalf("error = %s", got)
	}
}
