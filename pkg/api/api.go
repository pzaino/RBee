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
	"bytes"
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

var (
	// ErrUnknownAction is returned for an action outside the supported set.
	ErrUnknownAction = errors.New("unknown action")
	// ErrEmptyBatch is returned when a batch contains no commands.
	ErrEmptyBatch = errors.New("batch must contain at least one command")
)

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

// BatchRequest is an ordered list of commands executed as one request.
type BatchRequest struct {
	Commands []Command `json:"commands"`
}

// Validate checks that the batch is non-empty and every command is supported.
func (b BatchRequest) Validate() error {
	if len(b.Commands) == 0 {
		return ErrEmptyBatch
	}
	for i := range b.Commands {
		if err := b.Commands[i].Validate(); err != nil {
			return fmt.Errorf("command %d: %w", i, err)
		}
	}
	return nil
}

// DecodeBatch strictly decodes exactly one batch object with one commands
// array. Each command is decoded with the same strict rules as DecodeCommand.
func DecodeBatch(r io.Reader) (BatchRequest, error) {
	if r == nil {
		return BatchRequest{}, fmt.Errorf("decode batch: nil reader")
	}

	decoder := json.NewDecoder(r)
	token, err := decoder.Token()
	if err != nil {
		return BatchRequest{}, fmt.Errorf("decode batch: %w", err)
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return BatchRequest{}, fmt.Errorf("decode batch: expected a JSON object")
	}

	var rawCommands []json.RawMessage
	seen := make(map[string]struct{}, 1)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return BatchRequest{}, fmt.Errorf("decode batch field: %w", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return BatchRequest{}, fmt.Errorf("decode batch: field name is not a string")
		}
		normalized := strings.ToLower(key)
		if _, exists := seen[normalized]; exists {
			return BatchRequest{}, fmt.Errorf("decode batch: duplicate field %q", key)
		}
		seen[normalized] = struct{}{}

		if normalized != "commands" {
			return BatchRequest{}, fmt.Errorf("decode batch: unknown field %q", key)
		}
		if err := decoder.Decode(&rawCommands); err != nil {
			return BatchRequest{}, fmt.Errorf("decode batch field %q: %w", key, err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return BatchRequest{}, fmt.Errorf("decode batch: %w", err)
	}

	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return BatchRequest{}, fmt.Errorf("decode batch: more than one JSON value")
		}
		return BatchRequest{}, fmt.Errorf("decode batch trailing data: %w", err)
	}

	batch := BatchRequest{Commands: make([]Command, 0, len(rawCommands))}
	for i, raw := range rawCommands {
		command, err := DecodeCommand(bytes.NewReader(raw))
		if err != nil {
			return BatchRequest{}, fmt.Errorf("decode batch command %d: %w", i, err)
		}
		batch.Commands = append(batch.Commands, command)
	}
	return batch, nil
}

// Status identifies a successful response.
type Status string

const (
	// StatusOK marks a successful command or batch.
	StatusOK Status = "ok"
	// StatusFailed marks a command that failed during execution.
	StatusFailed Status = "failed"
	// StatusSkipped marks a command not attempted after an earlier failure.
	StatusSkipped Status = "skipped"
)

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

// BatchCommandResult is the outcome for one command in a batch.
type BatchCommandResult struct {
	Index  int          `json:"index"`
	Status Status       `json:"status"`
	Error  *ErrorDetail `json:"error,omitempty"`
}

// BatchResult is the response body for an accepted batch. A failed or skipped
// command does not change the HTTP status; the overall Status reports whether
// every command succeeded.
type BatchResult struct {
	Status  Status               `json:"status"`
	Results []BatchCommandResult `json:"results"`
}
