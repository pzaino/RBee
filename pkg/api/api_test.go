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
	"bytes"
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
			want: Command{Action: ActionMoveMouse, X: 640, Y: 480, hasX: true, hasY: true},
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
			want: Command{Action: ActionMoveMouse, X: 7, Y: 9, hasX: true, hasY: true},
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
		{name: "null action", body: `{"action":null}`, want: "null is not allowed"},
		{name: "null value", body: `{"action":"type","value":null}`, want: "null is not allowed"},
		{name: "null x", body: `{"action":"moveMouse","x":null}`, want: "null is not allowed"},
		{name: "null y", body: `{"action":"moveMouse","y":null}`, want: "null is not allowed"},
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

func TestDecodeCommandUnicodeRules(t *testing.T) {
	invalidUTF8 := append([]byte(`{"action":"type","value":"`), 0xff)
	invalidUTF8 = append(invalidUTF8, []byte(`"}`)...)
	if _, err := DecodeCommand(bytes.NewReader(invalidUTF8)); err == nil || !strings.Contains(err.Error(), "invalid UTF-8") {
		t.Fatalf("invalid UTF-8 error = %v", err)
	}

	for _, body := range []string{
		`{"action":"type","value":"\ud800"}`,
		`{"action":"type","value":"\udc00"}`,
		`{"action":"type","value":"\ud800x"}`,
	} {
		if _, err := DecodeCommand(strings.NewReader(body)); err == nil || !strings.Contains(err.Error(), "surrogate") {
			t.Fatalf("unpaired surrogate error = %v for %s", err, body)
		}
	}

	got, err := DecodeCommand(strings.NewReader(`{"action":"type","value":"\ud83d\ude00"}`))
	if err != nil {
		t.Fatalf("paired surrogate: %v", err)
	}
	if got.Value != "😀" {
		t.Fatalf("paired surrogate value = %q", got.Value)
	}

	got, err = DecodeCommand(strings.NewReader(`{"action":"type","value":"\ufffd"}`))
	if err != nil {
		t.Fatalf("literal replacement character: %v", err)
	}
	if got.Value != "\uFFFD" {
		t.Fatalf("replacement character value = %q", got.Value)
	}

	if _, err := DecodeCommand(strings.NewReader(`{"action":"type","value":"\q"}`)); err == nil {
		t.Fatal("invalid escape unexpectedly succeeded")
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
	valid := []Command{
		{Action: ActionMoveMouse},
		{Action: ActionClick},
		{Action: ActionRightClick},
		{Action: ActionType},
		{Action: ActionKeyTap, Value: "enter"},
	}
	for _, command := range valid {
		if err := command.Validate(); err != nil {
			t.Fatalf("command %#v: %v", command, err)
		}
	}

	for _, action := range []Action{"", "scroll", "not_an_action"} {
		if err := (Command{Action: action}).Validate(); !errors.Is(err, ErrUnknownAction) {
			t.Fatalf("action %q error = %v, want ErrUnknownAction", action, err)
		}
	}
}

func TestValidateWithLimits(t *testing.T) {
	if err := (Command{Action: ActionType, Value: "abcd"}).ValidateWithLimits(Limits{MaxTextBytes: 3}); !errors.Is(err, ErrInvalidParameter) {
		t.Fatalf("oversized text error = %v, want ErrInvalidParameter", err)
	}
	if err := (Command{Action: ActionType, Value: "abc"}).ValidateWithLimits(Limits{MaxTextBytes: 3}); err != nil {
		t.Fatalf("text at limit: %v", err)
	}
	if err := (Command{Action: ActionType, Value: "café"}).ValidateWithLimits(Limits{PrintableASCII: true}); !errors.Is(err, ErrInvalidParameter) {
		t.Fatalf("non-ASCII text error = %v, want ErrInvalidParameter", err)
	}
	if err := (Command{Action: ActionType, Value: "hello 123"}).ValidateWithLimits(Limits{PrintableASCII: true}); err != nil {
		t.Fatalf("printable ASCII text: %v", err)
	}
	if err := (Command{Action: ActionType, Value: string([]byte{0xff})}).Validate(); !errors.Is(err, ErrInvalidParameter) {
		t.Fatalf("invalid UTF-8 text error = %v", err)
	}
	if err := (Command{Action: ActionType, Value: "a\x00b"}).Validate(); !errors.Is(err, ErrInvalidParameter) {
		t.Fatalf("NUL text error = %v", err)
	}

	for _, key := range []string{"", "ctrl", "alt", "a b", "media_play"} {
		if err := (Command{Action: ActionKeyTap, Value: key}).Validate(); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("key %q error = %v, want ErrInvalidKey", key, err)
		}
	}
	for _, key := range []string{"a", "Z", "0", "Return", "escape", "f12"} {
		if err := (Command{Action: ActionKeyTap, Value: key}).Validate(); err != nil {
			t.Fatalf("key %q: %v", key, err)
		}
	}
	if got, ok := NormalizeKey("Return"); !ok || got != "enter" {
		t.Fatalf("NormalizeKey(Return) = %q, %v", got, ok)
	}
	if got, ok := NormalizeKey("ESC"); !ok || got != "esc" {
		t.Fatalf("NormalizeKey(ESC) = %q, %v", got, ok)
	}

	if err := (Command{Action: ActionMoveMouse, X: int(int64(maxInt32) + 1)}).Validate(); !errors.Is(err, ErrInvalidParameter) {
		t.Fatalf("overflowing x error = %v", err)
	}
	if err := (Command{Action: ActionMoveMouse, X: maxInt32, Y: minInt32}).Validate(); err != nil {
		t.Fatalf("int32 edge coordinates: %v", err)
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
		{Action: ActionMoveMouse, X: 1, Y: 2, hasX: true, hasY: true},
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

func FuzzDecodeCommand(f *testing.F) {
	for _, seed := range []string{
		`{"action":"click"}`,
		`{"action":"moveMouse","x":1,"y":2}`,
		`{"action":"type","value":"hello"}`,
		`{"action":null}`,
		`{"action":"\ud800"}`,
		`{"commands":[]}`,
		"",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = DecodeCommand(bytes.NewReader(data))
	})
}

func FuzzDecodeBatch(f *testing.F) {
	for _, seed := range []string{
		`{"commands":[{"action":"click"}]}`,
		`{"commands":[]}`,
		`{"commands":[{"action":"type","value":"hi"}]}`,
		`{"commands":[null]}`,
		"",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = DecodeBatch(bytes.NewReader(data))
	})
}

func TestV2MoveRequiresExplicitCoordinates(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "both omitted", body: `{"action":"moveMouse","expected_generation":1}`, wantErr: true},
		{name: "x only", body: `{"action":"moveMouse","x":4,"expected_generation":1}`, wantErr: true},
		{name: "y only", body: `{"action":"moveMouse","y":5,"expected_generation":1}`, wantErr: true},
		{name: "explicit origin", body: `{"action":"moveMouse","x":0,"y":0,"expected_generation":1}`},
		{name: "valid target", body: `{"action":"moveMouse","x":640,"y":480,"expected_generation":1}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			command, err := DecodeCommand(strings.NewReader(tt.body))
			if err != nil {
				t.Fatalf("DecodeCommand: %v", err)
			}
			err = command.ValidateV2()
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidParameter) {
					t.Fatalf("ValidateV2 error = %v, want ErrInvalidParameter", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateV2: %v", err)
			}
		})
	}
}

func TestV1MoveKeepsImplicitZeroCompatibility(t *testing.T) {
	command, err := DecodeCommand(strings.NewReader(`{"action":"moveMouse"}`))
	if err != nil {
		t.Fatalf("DecodeCommand: %v", err)
	}
	if err := command.Validate(); err != nil {
		t.Fatalf("v1 Validate: %v", err)
	}
	if command.HasTarget() {
		t.Fatal("v1 move unexpectedly reported explicit coordinates")
	}
}

func TestNewMoveCommandSerializesExplicitOrigin(t *testing.T) {
	command := NewMoveCommand(0, 0, 7)
	body, err := json.Marshal(command)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(body), `"x":0`) || !strings.Contains(string(body), `"y":0`) {
		t.Fatalf("serialized move = %s, want explicit zero coordinates", body)
	}
	if err := command.ValidateV2(); err != nil {
		t.Fatalf("ValidateV2: %v", err)
	}
}

func TestBatchV2RejectsMoveWithoutCoordinates(t *testing.T) {
	batch, err := DecodeBatch(strings.NewReader(`{"commands":[{"action":"moveMouse","expected_generation":1}]}`))
	if err != nil {
		t.Fatalf("DecodeBatch: %v", err)
	}
	if err := batch.ValidateV2(); !errors.Is(err, ErrInvalidParameter) {
		t.Fatalf("ValidateV2 error = %v, want ErrInvalidParameter", err)
	}
}
