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
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	// LeaseHeader identifies the exclusive desktop lease for a management
	// request.
	LeaseHeader = "X-RBee-Lease-ID"
	// RequestIDHeader identifies one idempotent command or batch request.
	RequestIDHeader = "X-RBee-Request-ID"
	// RequestKindSingle identifies a single-command request fingerprint.
	RequestKindSingle = "single"
	// RequestKindBatch identifies a v1 batch-request fingerprint.
	RequestKindBatch = "batch"
	// RequestKindV2Single identifies a v2 single-command request fingerprint.
	RequestKindV2Single = "v2-single"
	// RequestKindV2Batch identifies a v2 batch-request fingerprint.
	RequestKindV2Batch = "v2-batch"
	// StatusInProgress reports an accepted request whose outcome is not yet
	// terminal.
	StatusInProgress = "in_progress"
)

var (
	// ErrInvalidRequestID is returned for a request identifier outside the
	// documented ASCII form.
	ErrInvalidRequestID = errors.New("invalid request id")
)

// ValidateRequestID checks the idempotency key carried by X-RBee-Request-ID.
// The identifier is bounded printable ASCII and safe as a path segment.
func ValidateRequestID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: empty", ErrInvalidRequestID)
	}
	if len(id) > 128 {
		return fmt.Errorf("%w: exceeds 128 bytes", ErrInvalidRequestID)
	}
	first := id[0]
	if !(first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z' || first >= '0' && first <= '9') {
		return fmt.Errorf("%w: must start with an alphanumeric character", ErrInvalidRequestID)
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' ||
			ch >= '0' && ch <= '9' || ch == '.' || ch == '_' || ch == '-' || ch == ':' {
			continue
		}
		return fmt.Errorf("%w: invalid character", ErrInvalidRequestID)
	}
	return nil
}

// RequestFingerprint binds a request identifier to its exact command set.
// The kind separates single-command and batch requests so the same identifier
// cannot replay a result with a different response shape.
func RequestFingerprint(kind string, commands []Command) [32]byte {
	hash := sha256.New()
	_, _ = hash.Write([]byte(kind))
	_, _ = hash.Write([]byte{0})

	var buffer [8]byte
	binary.BigEndian.PutUint64(buffer[:], uint64(len(commands)))
	_, _ = hash.Write(buffer[:])
	for _, command := range commands {
		writeBytes(hash, []byte(command.Action))
		writeBytes(hash, []byte(command.Value))
		binary.BigEndian.PutUint64(buffer[:], uint64(int64(command.X)))
		_, _ = hash.Write(buffer[:])
		binary.BigEndian.PutUint64(buffer[:], uint64(int64(command.Y)))
		_, _ = hash.Write(buffer[:])
		targetState := byte(0)
		switch {
		case command.HasTarget():
			targetState = 1
		case command.HasPartialTarget():
			targetState = 2
		}
		_, _ = hash.Write([]byte{targetState})
		generationState := byte(0)
		if command.ExpectedGeneration != nil {
			generationState = 1
			binary.BigEndian.PutUint64(buffer[:], *command.ExpectedGeneration)
			_, _ = hash.Write(buffer[:])
		}
		_, _ = hash.Write([]byte{generationState})
		// Append scroll-only state so historical non-scroll fingerprints keep
		// their existing bytes. Presence distinguishes explicit zero deltas.
		if command.Action == ActionScroll || command.hasDX || command.hasDY {
			presence := byte(0)
			if command.hasDX {
				presence |= 1
			}
			if command.hasDY {
				presence |= 2
			}
			_, _ = hash.Write([]byte{1, presence})
			binary.BigEndian.PutUint64(buffer[:], uint64(int64(command.DX)))
			_, _ = hash.Write(buffer[:])
			binary.BigEndian.PutUint64(buffer[:], uint64(int64(command.DY)))
			_, _ = hash.Write(buffer[:])
		}
		// Append expected-focus state only for guarded commands, preserving the
		// historical encoding of all unguarded commands including scroll.
		if command.HasExpectedFocus() {
			_, _ = hash.Write([]byte{2})
			writeBytes(hash, []byte(command.ExpectedFocus))
		}
	}

	var result [32]byte
	copy(result[:], hash.Sum(nil))
	return result
}

type byteWriter interface {
	Write([]byte) (int, error)
}

func writeBytes(writer byteWriter, value []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = writer.Write(length[:])
	_, _ = writer.Write(value)
}

// LeaseDescriptor is the public representation of an exclusive desktop lease.
type LeaseDescriptor struct {
	LeaseID    string `json:"lease_id"`
	DesktopID  string `json:"desktop_id"`
	InstanceID string `json:"instance_id"`
	Generation uint64 `json:"generation"`
	State      string `json:"state"`
	ExpiresAt  string `json:"expires_at"`
}

// Capabilities is the static management capability response.
type Capabilities struct {
	InstanceID         string   `json:"instance_id"`
	DesktopID          string   `json:"desktop_id"`
	APIVersions        []string `json:"api_versions"`
	Actions            []string `json:"actions"`
	PrintableASCII     bool     `json:"printable_ascii"`
	LeaseManagement    bool     `json:"lease_management"`
	Idempotency        bool     `json:"idempotency"`
	TargetedClick      bool     `json:"targeted_click"`
	LiveGeometry       bool     `json:"live_geometry"`
	ScrollUnit         string   `json:"scroll_unit,omitempty"`
	MaxScrollMagnitude int      `json:"max_scroll_magnitude,omitempty"`
	FocusObservation   bool     `json:"focus_observation,omitempty"`
	FocusGuard         bool     `json:"focus_guard,omitempty"`
}

// Rect is a screen-space rectangle.
type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// DesktopGeometry is the live display geometry for one desktop.
type DesktopGeometry struct {
	DesktopID          string `json:"desktop_id"`
	InstanceID         string `json:"instance_id"`
	DisplayBounds      Rect   `json:"display_bounds"`
	GeometryGeneration uint64 `json:"geometry_generation"`
}

const (
	// FocusStateKnown means a real viewable client window has X11 focus.
	FocusStateKnown = "known"
	// FocusStateNone means X11 explicitly reports input focus None.
	FocusStateNone = "none"
	// FocusStateUnknown means focus cannot be represented as a known client.
	FocusStateUnknown = "unknown"
	// FocusTokenLength is the fixed lowercase hexadecimal focus token length.
	FocusTokenLength = 64
)

// FocusObservation is the read-only GET /v2/focus response. FocusToken and
// FocusedWindowBounds are present only for FocusState known. Tokens are
// process-local observation preconditions, not authentication or a permanent
// window identity.
type FocusObservation struct {
	DesktopID           string  `json:"desktop_id"`
	InstanceID          string  `json:"instance_id"`
	DisplayBounds       Rect    `json:"display_bounds"`
	GeometryGeneration  uint64  `json:"geometry_generation"`
	FocusState          string  `json:"focus_state"`
	FocusToken          *string `json:"focus_token,omitempty"`
	FocusedWindowBounds *Rect   `json:"focused_window_bounds,omitempty"`
}

// UnmarshalJSON rejects explicit null for optional focus fields, which the wire
// contract requires to be omitted rather than null.
func (f *FocusObservation) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for _, key := range []string{"focus_token", "focused_window_bounds"} {
		if value, ok := raw[key]; ok && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return fmt.Errorf("%s must be omitted, not null", key)
		}
	}
	type alias FocusObservation
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*f = FocusObservation(decoded)
	return nil
}

// RequestOutcome is the authoritative recorded outcome of one accepted
// request. Status is "in_progress" until the worker publishes a terminal
// result.
type RequestOutcome struct {
	RequestID       string    `json:"request_id"`
	Status          string    `json:"status"`
	Effect          string    `json:"effect,omitempty"`
	Completed       int       `json:"completed"`
	Total           int       `json:"total"`
	FailedIndex     int       `json:"failed_index"`
	InstanceID      string    `json:"instance_id,omitempty"`
	LeaseID         string    `json:"lease_id,omitempty"`
	LeaseGeneration uint64    `json:"lease_generation,omitempty"`
	ErrorCode       ErrorCode `json:"error_code,omitempty"`
}
