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

// Package desktop defines the narrow native-desktop interface used by RBee.
// Implementations own the platform-specific input calls; callers must not
// assume that a nil error proves the target application received an input.
package desktop

import (
	"context"
	"errors"
)

var (
	// ErrUnsupported reports that a backend does not implement an operation.
	ErrUnsupported = errors.New("desktop operation unsupported")
	// ErrUnavailable reports that the native desktop cannot be used.
	ErrUnavailable = errors.New("desktop unavailable")
	// ErrInvalidInput reports an input rejected before dispatch.
	ErrInvalidInput = errors.New("desktop input rejected")
	// ErrUncertain reports that a native call failed with an unknown effect.
	ErrUncertain = errors.New("desktop input outcome uncertain")
	// ErrStaleGeometry reports that a caller's expected geometry generation no
	// longer matches the live display.
	ErrStaleGeometry = errors.New("desktop geometry changed")
	// ErrStaleFocus reports that a guarded command's expected focus observation
	// no longer matches the current observed focus state.
	ErrStaleFocus = errors.New("desktop focus changed")
)

// Point is a native screen-space coordinate.
type Point struct {
	X int
	Y int
}

// Rect describes a native screen-space rectangle.
type Rect struct {
	X      int
	Y      int
	Width  int
	Height int
}

// Info describes the desktop geometry visible to the backend.
type Info struct {
	DisplayBounds      Rect
	GeometryGeneration uint64
}

// FocusState describes the result of one native focus observation.
type FocusState string

const (
	// FocusStateKnown means a real viewable InputOutput window has X11 input
	// focus and its content rectangle was observed consistently.
	FocusStateKnown FocusState = "known"
	// FocusStateNone means X11 explicitly reports input focus None.
	FocusStateNone FocusState = "none"
	// FocusStateUnknown means focus cannot be represented as a known client
	// window (PointerRoot, root, unviewable/non-client, or a changing window).
	FocusStateUnknown FocusState = "unknown"
)

// FocusObservation is one bounded native observation of the root geometry and
// X11 input focus. WindowID is internal comparison data and must never be
// serialized to HTTP or logs. Bounds is the focused window's inner content
// rectangle in root pixels and is meaningful only when State is known.
type FocusObservation struct {
	State    FocusState
	Info     Info
	WindowID uint32
	Bounds   Rect
}

// FocusObserver is an optional backend capability for observing live focus.
// Implementations must be explicit: a backend that does not implement this
// interface is unsupported, never a no-op success.
type FocusObserver interface {
	ObserveFocus(ctx context.Context) (FocusObservation, error)
}

// Button identifies a mouse button.
type Button string

const (
	ButtonLeft  Button = "left"
	ButtonRight Button = "right"
)

// Backend is the narrow native-desktop boundary. Methods return errors when the
// backend can observe a failure. A nil error means the call returned without a
// reported error; it does not prove that the target application received the
// input.
type Backend interface {
	// Info returns the current desktop geometry.
	Info(ctx context.Context) (Info, error)

	// Position returns the current pointer position.
	Position(ctx context.Context) (Point, error)

	// Move moves the pointer to target.
	Move(ctx context.Context, target Point) error

	// Click sends a click with button.
	Click(ctx context.Context, button Button) error

	// Scroll sends signed wheel deltas in backend-documented units.
	Scroll(ctx context.Context, dx, dy int) error

	// Type sends text to the current focus.
	Type(ctx context.Context, text string) error

	// KeyTap sends one allow-listed key press.
	KeyTap(ctx context.Context, key string) error

	// Cleanup releases inputs tracked by this backend. Callers must use an
	// independent cleanup deadline and must not assume success after an error.
	Cleanup(ctx context.Context) error
}
