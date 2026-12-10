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

// Package api defines the request and response contract shared by RBee
// clients and the management server. It is independent of HTTP, the desktop
// backend and the internal authorization policy.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Action identifies one supported desktop command.
type Action string

const (
	ActionMoveMouse  Action = "moveMouse"
	ActionClick      Action = "click"
	ActionRightClick Action = "right_click"
	ActionType       Action = "type"
	ActionKeyTap     Action = "keyTap"
)

// ErrUnknownAction is returned for an action outside the supported set.
var ErrUnknownAction = errors.New("unknown action")

// Command is one desktop command request.
type Command struct {
	Action Action `json:"action"`
	Value  string `json:"value,omitempty"`
	X      int    `json:"x,omitempty"`
	Y      int    `json:"y,omitempty"`
}

// Validate checks that the command names a supported action.
func (c Command) Validate() error {
	switch c.Action {
	case ActionMoveMouse, ActionClick, ActionRightClick, ActionType, ActionKeyTap:
		return nil
	default:
		return ErrUnknownAction
	}
}

// DecodeCommand strictly decodes exactly one command object. Field names are
// matched case-insensitively for compatibility with the original client, but
// duplicate fields, unknown fields, multiple JSON values and trailing data are
// rejected. It reads from r until the command is complete or an error occurs,
// so callers should bound r when the input is untrusted.
func DecodeCommand(r io.Reader) (Command, error) {
	if r == nil {
		return Command{}, fmt.Errorf("decode command: nil reader")
	}

	decoder := json.NewDecoder(r)
	token, err := decoder.Token()
	if err != nil {
		return Command{}, fmt.Errorf("decode command: %w", err)
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return Command{}, fmt.Errorf("decode command: expected a JSON object")
	}

	var command Command
	seen := make(map[string]struct{}, 4)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return Command{}, fmt.Errorf("decode command field: %w", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return Command{}, fmt.Errorf("decode command: field name is not a string")
		}
		normalized := strings.ToLower(key)
		if _, exists := seen[normalized]; exists {
			return Command{}, fmt.Errorf("decode command: duplicate field %q", key)
		}
		seen[normalized] = struct{}{}

		switch normalized {
		case "action":
			err = decoder.Decode(&command.Action)
		case "value":
			err = decoder.Decode(&command.Value)
		case "x":
			err = decoder.Decode(&command.X)
		case "y":
			err = decoder.Decode(&command.Y)
		default:
			return Command{}, fmt.Errorf("decode command: unknown field %q", key)
		}
		if err != nil {
			return Command{}, fmt.Errorf("decode command field %q: %w", key, err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return Command{}, fmt.Errorf("decode command: %w", err)
	}

	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return Command{}, fmt.Errorf("decode command: more than one JSON value")
		}
		return Command{}, fmt.Errorf("decode command trailing data: %w", err)
	}
	return command, nil
}

// Status identifies a successful response.
type Status string

// StatusOK is the successful command status.
const StatusOK Status = "ok"

// Result is the successful command response body.
type Result struct {
	Status Status `json:"status"`
}

// ErrorCode is a stable, machine-readable error identifier.
type ErrorCode string

const (
	ErrorInvalidRequest   ErrorCode = "invalid_request"
	ErrorInvalidAction    ErrorCode = "invalid_action"
	ErrorUnauthorized     ErrorCode = "unauthorized"
	ErrorForbidden        ErrorCode = "forbidden"
	ErrorNotFound         ErrorCode = "not_found"
	ErrorMethodNotAllowed ErrorCode = "method_not_allowed"
	ErrorRequestTooLarge  ErrorCode = "request_too_large"
	ErrorRateLimited      ErrorCode = "rate_limited"
	ErrorInternal         ErrorCode = "internal_error"
	ErrorUnavailable      ErrorCode = "unavailable"
)

// ErrorDetail describes one error response.
type ErrorDetail struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message,omitempty"`
}

// ErrorResponse is the error response body. The HTTP status conveys the class;
// Code is stable across releases.
type ErrorResponse struct {
	Error ErrorDetail `json:"error"`
}
