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

//go:build linux && cgo

// Package native provides the Linux X11 RobotGo implementation of the desktop
// boundary. Unsupported platforms must use the explicit error constructor in
// the companion build-tagged file.
package native

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"unicode/utf8"

	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/pkg/api"

	"github.com/go-vgo/robotgo"
	"github.com/robotn/xgb"
	"github.com/robotn/xgb/xproto"
	"github.com/robotn/xgb/xtest"
)

// Backend is the Linux X11 native desktop adapter.
type Backend struct {
	mu         sync.Mutex
	geometry   desktop.Rect
	generation uint64
	loaded     bool
}

var _ desktop.Backend = (*Backend)(nil)
var _ desktop.FocusObserver = (*Backend)(nil)

// errFocusWindowRace marks a focused window that disappeared, changed class,
// or was not viewable/on the observed root. It is an ordinary focus unknown,
// not a desktop/transport failure.
var errFocusWindowRace = errors.New("focus window race")

// New returns the Linux X11 backend. The display is probed separately before
// readiness is claimed.
func New() (desktop.Backend, error) {
	return &Backend{}, nil
}

func (b *Backend) Info(ctx context.Context) (desktop.Info, error) {
	geometry, err := b.refresh(ctx)
	if err != nil {
		return desktop.Info{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return desktop.Info{DisplayBounds: geometry, GeometryGeneration: b.generation}, nil
}

func (b *Backend) Position(ctx context.Context) (desktop.Point, error) {
	geometry, err := b.refresh(ctx)
	if err != nil {
		return desktop.Point{}, err
	}
	if err := ctx.Err(); err != nil {
		return desktop.Point{}, err
	}
	x, y := robotgo.Location()
	point := desktop.Point{X: x, Y: y}
	if err := validatePoint(geometry, point); err != nil {
		return desktop.Point{}, err
	}
	return point, nil
}

func (b *Backend) Move(ctx context.Context, target desktop.Point) error {
	geometry, err := b.refresh(ctx)
	if err != nil {
		return err
	}
	if err := validatePoint(geometry, target); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	robotgo.Move(target.X, target.Y)
	x, y := robotgo.Location()
	if x != target.X || y != target.Y {
		return fmt.Errorf("%w: final pointer position %d,%d", desktop.ErrUncertain, x, y)
	}
	return nil
}

func (b *Backend) Click(ctx context.Context, button desktop.Button) error {
	switch button {
	case desktop.ButtonLeft, desktop.ButtonRight:
	default:
		return fmt.Errorf("%w: unsupported mouse button %q", desktop.ErrInvalidInput, button)
	}
	if _, err := b.refresh(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if button == desktop.ButtonRight {
		robotgo.Click("right")
	} else {
		robotgo.Click()
	}
	return nil
}

// Scroll sends signed wheel detents. API units are discrete wheel detents:
// positive dx right, negative dx left, positive dy down, negative dy up.
// RobotGo's X11 implementation uses the opposite sign for both axes.
func (b *Backend) Scroll(ctx context.Context, dx, dy int) error {
	if err := api.ValidateScrollMagnitude(dx, dy, api.MaxScrollMagnitudeHardLimit); err != nil {
		return fmt.Errorf("%w: %v", desktop.ErrInvalidInput, err)
	}
	if _, err := b.refresh(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for dx != 0 || dy != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch {
		case dx > 0:
			robotgo.Scroll(-1, 0)
			dx--
		case dx < 0:
			robotgo.Scroll(1, 0)
			dx++
		case dy > 0:
			robotgo.Scroll(0, -1)
			dy--
		case dy < 0:
			robotgo.Scroll(0, 1)
			dy++
		}
	}
	return nil
}

func (b *Backend) Type(ctx context.Context, text string) error {
	if !utf8.ValidString(text) {
		return fmt.Errorf("%w: text is not valid UTF-8", desktop.ErrInvalidInput)
	}
	for _, r := range text {
		if r < 0x20 || r > 0x7e {
			return fmt.Errorf("%w: unsupported text character", desktop.ErrInvalidInput)
		}
	}
	if _, err := b.refresh(ctx); err != nil {
		return err
	}
	for _, r := range text {
		if err := ctx.Err(); err != nil {
			return err
		}
		robotgo.TypeStr(string(r))
	}
	return nil
}

func (b *Backend) KeyTap(ctx context.Context, key string) error {
	normalized, ok := api.NormalizeKey(key)
	if !ok {
		return fmt.Errorf("%w: unsupported key", desktop.ErrInvalidInput)
	}
	if _, err := b.refresh(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := robotgo.KeyTap(normalized); err != nil {
		return fmt.Errorf("key tap: %w", err)
	}
	return nil
}

func (b *Backend) Cleanup(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func (b *Backend) refresh(ctx context.Context) (desktop.Rect, error) {
	if err := ctx.Err(); err != nil {
		return desktop.Rect{}, err
	}
	conn, setup, err := connectDisplay(ctx)
	if err != nil {
		return desktop.Rect{}, err
	}
	defer conn.Close()
	geometry, err := queryRootGeometry(ctx, conn, setup)
	if err != nil {
		return desktop.Rect{}, err
	}
	geometry, _ = b.updateGeometry(geometry)
	return geometry, nil
}

func (b *Backend) updateGeometry(geometry desktop.Rect) (desktop.Rect, uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loaded || b.geometry != geometry {
		b.geometry = geometry
		b.generation++
		b.loaded = true
	}
	return b.geometry, b.generation
}

func connectDisplay(ctx context.Context) (*xgb.Conn, *xproto.SetupInfo, error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("display connection: nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	conn, err := xgb.NewConn()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", desktop.ErrUnavailable, err)
	}
	if err := xtest.Init(conn); err != nil {
		conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		return nil, nil, fmt.Errorf("%w: XTEST: %v", desktop.ErrUnavailable, err)
	}
	setup := xproto.Setup(conn)
	if setup == nil || len(setup.Roots) == 0 {
		conn.Close()
		return nil, nil, fmt.Errorf("%w: no X11 root window", desktop.ErrUnavailable)
	}
	if len(setup.Roots) != 1 {
		conn.Close()
		return nil, nil, fmt.Errorf("%w: multiple X screens are unsupported", desktop.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, setup, nil
}

func queryRootGeometry(ctx context.Context, conn *xgb.Conn, setup *xproto.SetupInfo) (desktop.Rect, error) {
	if err := ctx.Err(); err != nil {
		return desktop.Rect{}, err
	}
	root := setup.Roots[0].Root
	reply, err := xproto.GetGeometry(conn, xproto.Drawable(root)).Reply()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return desktop.Rect{}, ctxErr
		}
		return desktop.Rect{}, fmt.Errorf("%w: root geometry: %v", desktop.ErrUnavailable, err)
	}
	if reply == nil {
		return desktop.Rect{}, fmt.Errorf("%w: nil root geometry reply", desktop.ErrUnavailable)
	}
	if reply.Root != root {
		return desktop.Rect{}, fmt.Errorf("%w: root geometry returned a different root", desktop.ErrUnavailable)
	}
	if reply.X != 0 || reply.Y != 0 {
		return desktop.Rect{}, fmt.Errorf("%w: non-zero root origin %d,%d is unsupported", desktop.ErrUnavailable, reply.X, reply.Y)
	}
	width, height := int(reply.Width), int(reply.Height)
	if width <= 0 || height <= 0 {
		return desktop.Rect{}, fmt.Errorf("%w: invalid display geometry %dx%d", desktop.ErrUnavailable, width, height)
	}
	if err := ctx.Err(); err != nil {
		return desktop.Rect{}, err
	}
	return desktop.Rect{X: 0, Y: 0, Width: width, Height: height}, nil
}

// ObserveFocus performs one bounded focus observation on a single short-lived
// authenticated XGB connection. Known focus is a viewable InputOutput window
// on the observed root; its content rectangle is translated to root pixels.
func (b *Backend) ObserveFocus(ctx context.Context) (desktop.FocusObservation, error) {
	if ctx == nil {
		return desktop.FocusObservation{}, fmt.Errorf("focus observation: nil context")
	}
	if err := ctx.Err(); err != nil {
		return desktop.FocusObservation{}, err
	}
	conn, setup, err := connectDisplay(ctx)
	if err != nil {
		return desktop.FocusObservation{}, err
	}
	defer conn.Close()
	root := setup.Roots[0].Root
	root1, err := queryRootGeometry(ctx, conn, setup)
	if err != nil {
		return desktop.FocusObservation{}, err
	}
	finish := func(state desktop.FocusState, windowID uint32, bounds desktop.Rect, geometry desktop.Rect) (desktop.FocusObservation, error) {
		if err := ctx.Err(); err != nil {
			return desktop.FocusObservation{}, err
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if !b.loaded || b.geometry != geometry {
			b.geometry = geometry
			b.generation++
			b.loaded = true
		}
		return desktop.FocusObservation{
			State:    state,
			Info:     desktop.Info{DisplayBounds: b.geometry, GeometryGeneration: b.generation},
			WindowID: windowID,
			Bounds:   bounds,
		}, nil
	}

	focus1, err := queryInputFocus(ctx, conn)
	if err != nil {
		return desktop.FocusObservation{}, err
	}
	switch focus1 {
	case xproto.Window(xproto.InputFocusNone):
		return finish(desktop.FocusStateNone, 0, desktop.Rect{}, root1)
	case xproto.Window(xproto.InputFocusPointerRoot), root:
		return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root1)
	}

	attrs, err := queryWindowAttributes(ctx, conn, focus1)
	if err != nil {
		if errors.Is(err, errFocusWindowRace) {
			return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root1)
		}
		return desktop.FocusObservation{}, err
	}
	if attrs.MapState != byte(xproto.MapStateViewable) ||
		attrs.Class != uint16(xproto.WindowClassInputOutput) {
		return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root1)
	}

	geom1, err := queryWindowGeometry(ctx, conn, root, focus1)
	if err != nil {
		if errors.Is(err, errFocusWindowRace) {
			return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root1)
		}
		return desktop.FocusObservation{}, err
	}
	trans1, err := queryTranslateCoordinates(ctx, conn, root, focus1)
	if err != nil {
		if errors.Is(err, errFocusWindowRace) {
			return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root1)
		}
		return desktop.FocusObservation{}, err
	}
	if !trans1.SameScreen {
		return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root1)
	}
	bounds1, ok := focusBounds(trans1, geom1)
	if !ok {
		return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root1)
	}

	// One bounded confirmation rejects a focus/window/root snapshot that
	// changed while the observation was in flight. This is not a retry loop.
	focus2, err := queryInputFocus(ctx, conn)
	if err != nil {
		return desktop.FocusObservation{}, err
	}
	root2, err := queryRootGeometry(ctx, conn, setup)
	if err != nil {
		return desktop.FocusObservation{}, err
	}
	if focus2 != focus1 || root2 != root1 {
		return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root2)
	}
	attrs2, err := queryWindowAttributes(ctx, conn, focus1)
	if err != nil {
		if errors.Is(err, errFocusWindowRace) {
			return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root2)
		}
		return desktop.FocusObservation{}, err
	}
	if attrs2.MapState != byte(xproto.MapStateViewable) ||
		attrs2.Class != uint16(xproto.WindowClassInputOutput) {
		return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root2)
	}
	geom2, err := queryWindowGeometry(ctx, conn, root, focus1)
	if err != nil {
		if errors.Is(err, errFocusWindowRace) {
			return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root2)
		}
		return desktop.FocusObservation{}, err
	}
	trans2, err := queryTranslateCoordinates(ctx, conn, root, focus1)
	if err != nil {
		if errors.Is(err, errFocusWindowRace) {
			return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root2)
		}
		return desktop.FocusObservation{}, err
	}
	if !trans2.SameScreen || geom2 != geom1 || trans2.DstX != trans1.DstX || trans2.DstY != trans1.DstY {
		return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root2)
	}
	bounds2, ok := focusBounds(trans2, geom2)
	if !ok || bounds2 != bounds1 {
		return finish(desktop.FocusStateUnknown, 0, desktop.Rect{}, root2)
	}
	return finish(desktop.FocusStateKnown, uint32(focus1), bounds2, root2)
}

func queryInputFocus(ctx context.Context, conn *xgb.Conn) (xproto.Window, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	reply, err := xproto.GetInputFocus(conn).Reply()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		return 0, fmt.Errorf("%w: input focus: %v", desktop.ErrUnavailable, err)
	}
	if reply == nil {
		return 0, fmt.Errorf("%w: nil input focus reply", desktop.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return reply.Focus, nil
}

func queryWindowAttributes(ctx context.Context, conn *xgb.Conn, window xproto.Window) (*xproto.GetWindowAttributesReply, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reply, err := xproto.GetWindowAttributes(conn, window).Reply()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if isXProtocolError(err) {
			return nil, errFocusWindowRace
		}
		return nil, fmt.Errorf("%w: window attributes: %v", desktop.ErrUnavailable, err)
	}
	if reply == nil {
		return nil, fmt.Errorf("%w: nil window attributes reply", desktop.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return reply, nil
}

func queryWindowGeometry(ctx context.Context, conn *xgb.Conn, root, window xproto.Window) (desktop.Rect, error) {
	if err := ctx.Err(); err != nil {
		return desktop.Rect{}, err
	}
	reply, err := xproto.GetGeometry(conn, xproto.Drawable(window)).Reply()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return desktop.Rect{}, ctxErr
		}
		if isXProtocolError(err) {
			return desktop.Rect{}, errFocusWindowRace
		}
		return desktop.Rect{}, fmt.Errorf("%w: focused window geometry: %v", desktop.ErrUnavailable, err)
	}
	if reply == nil {
		return desktop.Rect{}, fmt.Errorf("%w: nil focused window geometry reply", desktop.ErrUnavailable)
	}
	if reply.Root != root || reply.Width == 0 || reply.Height == 0 {
		return desktop.Rect{}, errFocusWindowRace
	}
	if err := ctx.Err(); err != nil {
		return desktop.Rect{}, err
	}
	return desktop.Rect{
		X:      int(reply.X),
		Y:      int(reply.Y),
		Width:  int(reply.Width),
		Height: int(reply.Height),
	}, nil
}

func queryTranslateCoordinates(ctx context.Context, conn *xgb.Conn, root, window xproto.Window) (*xproto.TranslateCoordinatesReply, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reply, err := xproto.TranslateCoordinates(conn, window, root, 0, 0).Reply()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if isXProtocolError(err) {
			return nil, errFocusWindowRace
		}
		return nil, fmt.Errorf("%w: focused window coordinates: %v", desktop.ErrUnavailable, err)
	}
	if reply == nil {
		return nil, fmt.Errorf("%w: nil focused window coordinates reply", desktop.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return reply, nil
}

func focusBounds(translated *xproto.TranslateCoordinatesReply, geometry desktop.Rect) (desktop.Rect, bool) {
	if translated == nil || geometry.Width <= 0 || geometry.Height <= 0 {
		return desktop.Rect{}, false
	}
	x, y := int(translated.DstX), int(translated.DstY)
	maxInt := int(^uint(0) >> 1)
	minInt := -maxInt - 1
	if x > maxInt-geometry.Width || y > maxInt-geometry.Height || x < minInt || y < minInt {
		return desktop.Rect{}, false
	}
	return desktop.Rect{X: x, Y: y, Width: geometry.Width, Height: geometry.Height}, true
}

func isXProtocolError(err error) bool {
	var xerr xgb.Error
	return errors.As(err, &xerr)
}

func validatePoint(geometry desktop.Rect, point desktop.Point) error {
	if point.X < geometry.X || point.Y < geometry.Y ||
		point.X >= geometry.X+geometry.Width || point.Y >= geometry.Y+geometry.Height {
		return fmt.Errorf("%w: point %d,%d outside display %d,%d %dx%d",
			desktop.ErrInvalidInput, point.X, point.Y,
			geometry.X, geometry.Y, geometry.Width, geometry.Height)
	}
	return nil
}
