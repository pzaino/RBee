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

// connEventSource adapts xgb.Conn's xgb.Error result to the standard error
// interface used by the fixture event helpers.
type connEventSource struct {
	conn *xgb.Conn
}

func (s connEventSource) PollForEvent() (xgb.Event, error) {
	event, xerr := s.conn.PollForEvent()
	if xerr != nil {
		return event, xerr
	}
	return event, nil
}

func TestNativeX11Fixture(t *testing.T) {
	if os.Getenv("RBEE_NATIVE_X11_TEST") != "1" {
		t.Skip("set RBEE_NATIVE_X11_TEST=1 with an isolated DISPLAY")
	}

	// Hold one authenticated test connection for the whole fixture. Xvfb
	// without -noreset resets when its last client disconnects; production
	// desktops keep their own clients, and CI also passes -noreset. This
	// keeper is test-only and makes the fixture deterministic under either
	// server mode without hiding a genuinely dead display.
	keeper, err := xgb.NewConn()
	if err != nil {
		t.Fatalf("keeper X connection: %v", err)
	}
	if xproto.Setup(keeper) == nil {
		keeper.Close()
		t.Fatal("keeper X connection has no setup")
	}
	if _, err := xproto.GetInputFocus(keeper).Reply(); err != nil {
		keeper.Close()
		t.Fatalf("keeper X round trip: %v", err)
	}
	t.Cleanup(keeper.Close)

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
	source := connEventSource{conn: conn}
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

	requireDrain(t, source, 20*time.Millisecond, 500*time.Millisecond)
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
		if err := verifyWheelSequence(source, tc.want, 2*time.Second, 100*time.Millisecond); err != nil {
			t.Fatalf("Scroll %s: %v", tc.name, err)
		}
	}
	after, err := backend.Position(ctx)
	if err != nil {
		t.Fatalf("Position after scroll: %v", err)
	}
	if before != after {
		t.Fatalf("scroll moved pointer from %#v to %#v", before, after)
	}
	focus, err := xproto.GetInputFocus(conn).Reply()
	if err != nil {
		t.Fatalf("focus after scroll: %v", err)
	}
	if focus.Focus != window {
		t.Fatalf("scroll changed focus from %#v to %#v", window, focus.Focus)
	}
	if err := backend.Scroll(ctx, 0, 0); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("Scroll(0,0) error = %v, want ErrInvalidInput", err)
	}
	if err := backend.Scroll(ctx, api.MaxScrollMagnitudeHardLimit+1, 0); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("Scroll over hard limit error = %v, want ErrInvalidInput", err)
	}
	assertReceiverAlive(t, conn, window)
	if err := expectNoButtonEvents(source, 100*time.Millisecond); err != nil {
		t.Fatalf("invalid scroll: %v", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := backend.Scroll(cancelled, 0, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Scroll error = %v, want context.Canceled", err)
	}
	assertReceiverAlive(t, conn, window)
	if err := expectNoButtonEvents(source, 100*time.Millisecond); err != nil {
		t.Fatalf("cancelled scroll: %v", err)
	}

	if err := backend.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
}

func startKeyReceiver(t *testing.T) (*xgb.Conn, xproto.Window) {
	t.Helper()

	conn, err := xgb.NewConn()
	if err != nil {
		t.Fatalf("X connection: %v", err)
	}
	setup := xproto.Setup(conn)
	if setup == nil {
		conn.Close()
		t.Fatal("X connection has no setup")
	}
	screen := setup.DefaultScreen(conn)
	window, err := xproto.NewWindowId(conn)
	if err != nil {
		conn.Close()
		t.Fatalf("new window id: %v", err)
	}
	if err := xproto.CreateWindowChecked(conn, screen.RootDepth, window, screen.Root,
		0, 0, 500, 400, 0, xproto.WindowClassInputOutput, screen.RootVisual, 0, []uint32{}).Check(); err != nil {
		conn.Close()
		t.Fatalf("create fixture window: %v", err)
	}
	mask := uint32(xproto.EventMaskKeyPress | xproto.EventMaskButtonPress |
		xproto.EventMaskButtonRelease | xproto.EventMaskStructureNotify | xproto.EventMaskExposure)
	if err := xproto.ChangeWindowAttributesChecked(conn, window,
		xproto.CwBackPixel|xproto.CwEventMask, []uint32{0xffffff, mask}).Check(); err != nil {
		conn.Close()
		t.Fatalf("configure fixture window: %v", err)
	}
	if err := xproto.MapWindowChecked(conn, window).Check(); err != nil {
		conn.Close()
		t.Fatalf("map window: %v", err)
	}
	if err := xproto.SetInputFocusChecked(conn, xproto.InputFocusParent, window, xproto.TimeCurrentTime).Check(); err != nil {
		conn.Close()
		t.Fatalf("focus window: %v", err)
	}
	focus, err := xproto.GetInputFocus(conn).Reply()
	if err != nil {
		conn.Close()
		t.Fatalf("verify focus: %v", err)
	}
	if focus.Focus != window {
		conn.Close()
		t.Fatalf("focus = %#v, want %#v", focus.Focus, window)
	}
	t.Cleanup(conn.Close)
	return conn, window
}

func assertReceiverAlive(t *testing.T, conn *xgb.Conn, window xproto.Window) {
	t.Helper()
	geometry, err := xproto.GetGeometry(conn, xproto.Drawable(window)).Reply()
	if err != nil {
		t.Fatalf("fixture window geometry check: %v", err)
	}
	if geometry.Width == 0 || geometry.Height == 0 {
		t.Fatalf("fixture window has empty geometry %dx%d", geometry.Width, geometry.Height)
	}
}

func requireDrain(t *testing.T, src eventSource, quiet, maxWait time.Duration) {
	t.Helper()
	if err := drainEventSource(src, quiet, maxWait); err != nil {
		t.Fatalf("drain fixture events: %v", err)
	}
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
