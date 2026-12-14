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
	geometry, err := probeDisplay()
	if err != nil {
		return desktop.Rect{}, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loaded || b.geometry != geometry {
		b.geometry = geometry
		b.generation++
		b.loaded = true
	}
	return b.geometry, nil
}

func probeDisplay() (desktop.Rect, error) {
	conn, err := xgb.NewConn()
	if err != nil {
		return desktop.Rect{}, fmt.Errorf("%w: %v", desktop.ErrUnavailable, err)
	}
	defer conn.Close()

	if err := xtest.Init(conn); err != nil {
		return desktop.Rect{}, fmt.Errorf("%w: XTEST: %v", desktop.ErrUnavailable, err)
	}
	setup := xproto.Setup(conn)
	if setup == nil || len(setup.Roots) == 0 {
		return desktop.Rect{}, fmt.Errorf("%w: no X11 root window", desktop.ErrUnavailable)
	}
	if len(setup.Roots) != 1 {
		return desktop.Rect{}, fmt.Errorf("%w: multiple X screens are unsupported", desktop.ErrUnavailable)
	}
	root := setup.Roots[0]
	width := int(root.WidthInPixels)
	height := int(root.HeightInPixels)
	if width <= 0 || height <= 0 {
		return desktop.Rect{}, fmt.Errorf("%w: invalid display geometry", desktop.ErrUnavailable)
	}
	return desktop.Rect{X: 0, Y: 0, Width: width, Height: height}, nil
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
