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
	"crypto/rand"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/pzaino/RBee/internal/desktop"

	"github.com/go-vgo/robotgo"
)

// Backend is the Linux X11 native desktop adapter.
type Backend struct{}

var _ desktop.Backend = Backend{}

// New returns the Linux X11 backend.
func New() (desktop.Backend, error) {
	return Backend{}, nil
}

func (Backend) Info(ctx context.Context) (desktop.Info, error) {
	if err := ctx.Err(); err != nil {
		return desktop.Info{}, err
	}
	return desktop.Info{}, desktop.ErrUnsupported
}

func (Backend) Position(ctx context.Context) (desktop.Point, error) {
	if err := ctx.Err(); err != nil {
		return desktop.Point{}, err
	}
	x, y := robotgo.Location()
	return desktop.Point{X: x, Y: y}, nil
}

func (Backend) Move(ctx context.Context, target desktop.Point) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return mouseMove(target.X, target.Y)
}

func (Backend) Click(ctx context.Context, button desktop.Button) error {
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

func (Backend) Scroll(ctx context.Context, dx, dy int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return desktop.ErrUnsupported
}

func (Backend) Type(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return typeString(text)
}

func (Backend) KeyTap(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return robotgo.KeyTap(key)
}

func (Backend) Cleanup(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return desktop.ErrUnsupported
}

func smoothMove(x, y int, speed, velocity float64) error {
	if !robotgo.MoveSmooth(x, y, speed, velocity) {
		return fmt.Errorf("smooth mouse move failed")
	}
	return nil
}

func pseudoCircularMovement(x, y, steps int, s, v float64) error {
	r := float64(getRandInt(16, 50))   // radius between 16 and 66
	p := getRandInt(5, 50)             // micro-pauses between steps
	pi := math.Pi                      // Pi constant for calculation
	clockwise := getRandInt(0, 1) == 0 // Direction of the circle

	startX, startY := robotgo.Location()

	if err := smoothMove(x, y, s, v); err != nil {
		return err
	}
	time.Sleep(time.Duration(p) * time.Millisecond)

	centerX, centerY := x-int(r*math.Cos(pi/2)), y-int(r*math.Sin(pi/2))

	for i := 0; i <= steps; i++ {
		angle := 2 * pi * float64(i) / float64(steps)

		if !clockwise {
			angle = -angle
		}

		newX := centerX + int(r*math.Cos(angle))
		newY := centerY + int(r*math.Sin(angle))

		if err := smoothMove(newX, newY, s, v); err != nil {
			return err
		}
		time.Sleep(time.Duration(p) * time.Millisecond)
	}

	return smoothMove(startX, startY, s, v)
}

// mouseMove introduces small jittery movements during pointer movement.
func mouseMove(x, y int) error {
	currentX, currentY := robotgo.Location()
	s := getRandFloat(0.5, 1.5) // speed
	v := getRandFloat(0.5, 1.5) // end velocity
	fmt.Printf("Moving mouse to %d, %d with speed %f and end velocity %f\n", x, y, s, v)

	return moveToWithJitter(currentX, currentY, x, y, s, v)
}

func moveToWithJitter(startX, startY, endX, endY int, speed, velocity float64) error {
	steps := 10
	for i := 0; i < steps; i++ {
		t := float64(i) / float64(steps)
		curX := int(float64(startX) + t*float64(endX-startX))
		curY := int(float64(startY) + t*float64(endY-startY))
		curX += getRandInt(-2, 2)
		curY += getRandInt(-2, 2)
		if err := smoothMove(curX, curY, speed, velocity); err != nil {
			return err
		}
		time.Sleep(time.Duration(getRandInt(10, 50)) * time.Millisecond)
	}
	if getRandInt(0, 1) > 0 {
		if err := pseudoCircularMovement(endX, endY, 10, speed, velocity); err != nil {
			return err
		}
	}
	return smoothMove(endX, endY, speed, velocity)
}

// typeString provides the legacy typing routine with simulated corrections.
func typeString(str string) error {
	for _, c := range str {
		if getRandInt(0, 100) < 5 {
			typo := getRandInt(0, len(str)-1)
			robotgo.TypeStr(string(str[typo]))
			time.Sleep(time.Duration(getRandInt(100, 300)) * time.Millisecond)
			if err := robotgo.KeyTap("Backspace"); err != nil {
				return err
			}
		}

		robotgo.TypeStr(string(c))
		time.Sleep(time.Duration(getRandInt(50, 300)) * time.Millisecond)
	}
	return nil
}

func getRandInt(min, max int) int {
	rangeInt := big.NewInt(int64(max - min + 1))
	n, err := rand.Int(rand.Reader, rangeInt)
	if err != nil {
		return 0
	}
	return min + int(n.Int64())
}

func getRandFloat(min, max float64) float64 {
	rangeInt := big.NewInt(int64((max * 100) - (min * 100) + 1))
	n, err := rand.Int(rand.Reader, rangeInt)
	if err != nil {
		return 0
	}
	return min + float64(n.Int64())/100
}
