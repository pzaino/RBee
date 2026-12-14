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

//go:build linux && cgo && nativex11

package native

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/pkg/api"

	"github.com/robotn/xgb"
	"github.com/robotn/xgb/xproto"
)

func TestNativeX11Fixture(t *testing.T) {
	if os.Getenv("RBEE_NATIVE_X11_TEST") != "1" {
		t.Skip("set RBEE_NATIVE_X11_TEST=1 with an isolated DISPLAY")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	backend := &Backend{}
	info, err := backend.Info(ctx)
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.DisplayBounds.Width <= 0 || info.DisplayBounds.Height <= 0 {
		t.Fatalf("geometry = %#v", info.DisplayBounds)
	}

	target := desktop.Point{X: 100, Y: 120}
	if err := backend.Move(ctx, target); err != nil {
		t.Fatalf("Move: %v", err)
	}
	position, err := backend.Position(ctx)
	if err != nil {
		t.Fatalf("Position: %v", err)
	}
	if position != target {
		t.Fatalf("position = %#v, want %#v", position, target)
	}

	outside := desktop.Point{X: info.DisplayBounds.Width, Y: 0}
	if err := backend.Move(ctx, outside); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("out-of-bounds Move error = %v, want ErrInvalidInput", err)
	}

	if err := backend.Type(ctx, "café"); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("non-ASCII Type error = %v, want ErrInvalidInput", err)
	}
	if err := backend.KeyTap(ctx, "ctrl"); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("unsupported KeyTap error = %v, want ErrInvalidInput", err)
	}

	conn, window := startKeyReceiver(t)
	if err := backend.Move(ctx, desktop.Point{X: 50, Y: 50}); err != nil {
		t.Fatalf("Move into fixture: %v", err)
	}
	if err := backend.Click(ctx, desktop.ButtonLeft); err != nil {
		t.Fatalf("Click: %v", err)
	}
	if !waitForButtonPress(t, conn, 2*time.Second) {
		t.Fatal("fixture did not receive the click")
	}

	if err := backend.Type(ctx, "hello 123"); err != nil {
		t.Fatalf("Type: %v", err)
	}
	if err := backend.KeyTap(ctx, "enter"); err != nil {
		t.Fatalf("KeyTap enter: %v", err)
	}
	text, ok := waitForKeyText(t, conn, 2*time.Second)
	if !ok {
		t.Fatal("fixture did not receive the Return key")
	}
	if text != "hello 123" {
		t.Fatalf("typed text = %q, want %q", text, "hello 123")
	}

	drainEvents(conn)
	if err := backend.Move(ctx, desktop.Point{X: 50, Y: 50}); err != nil {
		t.Fatalf("Move before scroll: %v", err)
	}
	before, err := backend.Position(ctx)
	if err != nil {
		t.Fatalf("Position before scroll: %v", err)
	}
	scrollCases := []struct {
		name string
		dx   int
		dy   int
		want []wheelEvent
	}{
		{name: "down", dy: 1, want: wheelEvents(5, 1)},
		{name: "up", dy: -1, want: wheelEvents(4, 1)},
		{name: "right", dx: 1, want: wheelEvents(7, 1)},
		{name: "left", dx: -1, want: wheelEvents(6, 1)},
		{name: "horizontal then vertical", dx: 2, dy: -3, want: append(wheelEvents(7, 2), wheelEvents(4, 3)...)},
		{name: "default deployment maximum", dy: 10, want: wheelEvents(5, 10)},
	}
	for _, tc := range scrollCases {
		if err := backend.Scroll(ctx, tc.dx, tc.dy); err != nil {
			t.Fatalf("Scroll %s: %v", tc.name, err)
		}
		if !waitForWheelEvents(conn, tc.want, 2*time.Second) {
			t.Fatalf("Scroll %s did not produce the expected wheel press/release sequence", tc.name)
		}
	}
	after, err := backend.Position(ctx)
	if err != nil {
		t.Fatalf("Position after scroll: %v", err)
	}
	if before != after {
		t.Fatalf("scroll moved pointer from %#v to %#v", before, after)
	}
	if err := backend.Scroll(ctx, 0, 0); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("Scroll(0,0) error = %v, want ErrInvalidInput", err)
	}
	if err := backend.Scroll(ctx, api.MaxScrollMagnitudeHardLimit+1, 0); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("Scroll over hard limit error = %v, want ErrInvalidInput", err)
	}
	if hasWheelEvents(conn, 100*time.Millisecond) {
		t.Fatal("invalid scroll produced wheel events")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := backend.Scroll(cancelled, 0, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Scroll error = %v, want context.Canceled", err)
	}
	if hasWheelEvents(conn, 100*time.Millisecond) {
		t.Fatal("cancelled scroll produced wheel events")
	}

	if err := backend.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	_ = window
}

type wheelEvent struct {
	press  bool
	button uint8
}

func wheelEvents(button uint8, count int) []wheelEvent {
	events := make([]wheelEvent, 0, count*2)
	for i := 0; i < count; i++ {
		events = append(events, wheelEvent{press: true, button: button}, wheelEvent{press: false, button: button})
	}
	return events
}

func waitForWheelEvents(conn *xgb.Conn, want []wheelEvent, timeout time.Duration) bool {
	got := make([]wheelEvent, 0, len(want))
	deadline := time.Now().Add(timeout)
	for len(got) < len(want) && time.Now().Before(deadline) {
		event, xerr := conn.PollForEvent()
		if xerr != nil {
			return false
		}
		if event == nil {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		switch typed := event.(type) {
		case xproto.ButtonPressEvent:
			got = append(got, wheelEvent{press: true, button: uint8(typed.Detail)})
		case xproto.ButtonReleaseEvent:
			got = append(got, wheelEvent{press: false, button: uint8(typed.Detail)})
		}
	}
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func hasWheelEvents(conn *xgb.Conn, window time.Duration) bool {
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		event, xerr := conn.PollForEvent()
		if xerr != nil {
			return false
		}
		if event == nil {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		switch event.(type) {
		case xproto.ButtonPressEvent, xproto.ButtonReleaseEvent:
			return true
		}
	}
	return false
}

func drainEvents(conn *xgb.Conn) {
	// Give asynchronous X events from the click/key phase a short quiet window
	// before starting the wheel assertions.
	deadline := time.Now().Add(500 * time.Millisecond)
	quietSince := time.Now()
	for time.Now().Before(deadline) {
		event, xerr := conn.PollForEvent()
		if xerr != nil {
			return
		}
		if event == nil {
			if time.Since(quietSince) >= 20*time.Millisecond {
				return
			}
			time.Sleep(2 * time.Millisecond)
			continue
		}
		quietSince = time.Now()
	}
}

func startKeyReceiver(t *testing.T) (*xgb.Conn, xproto.Window) {
	t.Helper()

	conn, err := xgb.NewConn()
	if err != nil {
		t.Fatalf("X connection: %v", err)
	}
	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)
	window, err := xproto.NewWindowId(conn)
	if err != nil {
		t.Fatalf("new window id: %v", err)
	}
	xproto.CreateWindow(conn, screen.RootDepth, window, screen.Root,
		0, 0, 500, 400, 0, xproto.WindowClassInputOutput, screen.RootVisual, 0, []uint32{})
	xproto.ChangeWindowAttributes(conn, window,
		xproto.CwBackPixel|xproto.CwEventMask,
		[]uint32{0xffffff, xproto.EventMaskKeyPress | xproto.EventMaskButtonPress |
			xproto.EventMaskButtonRelease | xproto.EventMaskStructureNotify | xproto.EventMaskExposure})
	if err := xproto.MapWindowChecked(conn, window).Check(); err != nil {
		conn.Close()
		t.Fatalf("map window: %v", err)
	}
	if err := xproto.SetInputFocusChecked(conn, xproto.InputFocusParent, window, xproto.TimeCurrentTime).Check(); err != nil {
		conn.Close()
		t.Fatalf("focus window: %v", err)
	}
	t.Cleanup(conn.Close)
	return conn, window
}

func waitForButtonPress(t *testing.T, conn *xgb.Conn, timeout time.Duration) bool {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		event, xerr := conn.PollForEvent()
		if xerr != nil {
			t.Fatalf("poll event: %v", xerr)
		}
		if event == nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if _, ok := event.(xproto.ButtonPressEvent); ok {
			return true
		}
	}
	return false
}

func waitForKeyText(t *testing.T, conn *xgb.Conn, timeout time.Duration) (string, bool) {
	t.Helper()

	var text strings.Builder
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		event, xerr := conn.PollForEvent()
		if xerr != nil {
			t.Fatalf("poll event: %v", xerr)
		}
		if event == nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		key, ok := event.(xproto.KeyPressEvent)
		if !ok {
			continue
		}
		sym, err := keysymFor(conn, key)
		if err != nil {
			t.Fatalf("key symbol: %v", err)
		}
		switch {
		case sym == 0xFF0D:
			return text.String(), true
		case sym >= 0x20 && sym <= 0x7E:
			text.WriteRune(rune(sym))
		}
	}
	return text.String(), false
}

func keysymFor(conn *xgb.Conn, event xproto.KeyPressEvent) (xproto.Keysym, error) {
	reply, err := xproto.GetKeyboardMapping(conn, event.Detail, 1).Reply()
	if err != nil {
		return 0, err
	}
	index := 0
	if event.State&1 != 0 {
		index = 1
	}
	if int(reply.KeysymsPerKeycode) <= index {
		index = 0
	}
	if len(reply.Keysyms) <= index {
		return 0, nil
	}
	return reply.Keysyms[index], nil
}
