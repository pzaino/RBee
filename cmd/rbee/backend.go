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

package main

import (
	"context"
	"fmt"

	"gotests/RBee/internal/desktop"

	"github.com/go-vgo/robotgo"
)

var _ desktop.Backend = robotGoBackend{}

// robotGoBackend is the current native adapter. Operations that the legacy
// implementation cannot validate yet return desktop.ErrUnsupported rather than
// a fabricated success.
type robotGoBackend struct{}

func (robotGoBackend) Info(ctx context.Context) (desktop.Info, error) {
	if err := ctx.Err(); err != nil {
		return desktop.Info{}, err
	}
	return desktop.Info{}, desktop.ErrUnsupported
}

func (robotGoBackend) Position(ctx context.Context) (desktop.Point, error) {
	if err := ctx.Err(); err != nil {
		return desktop.Point{}, err
	}
	x, y := robotgo.Location()
	return desktop.Point{X: x, Y: y}, nil
}

func (robotGoBackend) Move(ctx context.Context, target desktop.Point) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return MouseMove(target.X, target.Y)
}

func (robotGoBackend) Click(ctx context.Context, button desktop.Button) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch button {
	case desktop.ButtonLeft:
		robotgo.Click()
	case desktop.ButtonRight:
		robotgo.Click("right")
	default:
		return fmt.Errorf("unsupported mouse button %q", button)
	}
	return nil
}

func (robotGoBackend) Scroll(ctx context.Context, dx, dy int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return desktop.ErrUnsupported
}

func (robotGoBackend) Type(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return TypeStr(text)
}

func (robotGoBackend) KeyTap(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return robotgo.KeyTap(key)
}

func (robotGoBackend) Cleanup(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return desktop.ErrUnsupported
}
