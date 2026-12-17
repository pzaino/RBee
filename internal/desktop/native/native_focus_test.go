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
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/internal/server"
	"github.com/pzaino/RBee/pkg/api"
	"github.com/pzaino/RBee/pkg/client"

	"github.com/robotn/xgb"
	"github.com/robotn/xgb/xproto"
)

type fixtureAdmission struct{}

func (fixtureAdmission) AllowPreAuth(string) bool { return true }
func (fixtureAdmission) ReserveWork(string, int) (func(), func(), bool, string) {
	return func() {}, func() {}, true, ""
}
func (fixtureAdmission) AllowControl(string) bool { return true }
func (fixtureAdmission) AllowMetrics(string) bool { return true }

type fixtureFocusWindow struct {
	conn   *xgb.Conn
	window xproto.Window
	x      int
	y      int
	width  int
	height int
	border int
}

func openFocusFixtureConn(t *testing.T) *xgb.Conn {
	t.Helper()
	conn, err := xgb.NewConn()
	if err != nil {
		t.Fatalf("fixture X connection: %v", err)
	}
	if xproto.Setup(conn) == nil {
		conn.Close()
		t.Fatal("fixture X connection has no setup")
	}
	if _, err := xproto.GetInputFocus(conn).Reply(); err != nil {
		conn.Close()
		t.Fatalf("fixture X round trip: %v", err)
	}
	t.Cleanup(conn.Close)
	return conn
}

func createFixtureWindow(t *testing.T, parent xproto.Window, x, y, width, height, border int) *fixtureFocusWindow {
	t.Helper()
	conn := openFocusFixtureConn(t)
	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)
	window, err := xproto.NewWindowId(conn)
	if err != nil {
		t.Fatalf("new fixture window id: %v", err)
	}
	if err := xproto.CreateWindowChecked(conn, screen.RootDepth, window, parent,
		int16(x), int16(y), uint16(width), uint16(height), uint16(border),
		xproto.WindowClassInputOutput, screen.RootVisual, 0, []uint32{}).Check(); err != nil {
		t.Fatalf("create fixture window: %v", err)
	}
	mask := uint32(xproto.EventMaskKeyPress | xproto.EventMaskButtonPress |
		xproto.EventMaskButtonRelease | xproto.EventMaskStructureNotify | xproto.EventMaskExposure)
	if err := xproto.ChangeWindowAttributesChecked(conn, window,
		xproto.CwBackPixel|xproto.CwEventMask, []uint32{0xffffff, mask}).Check(); err != nil {
		t.Fatalf("configure fixture window: %v", err)
	}
	if err := xproto.MapWindowChecked(conn, window).Check(); err != nil {
		t.Fatalf("map fixture window: %v", err)
	}
	if _, err := xproto.GetGeometry(conn, xproto.Drawable(window)).Reply(); err != nil {
		t.Fatalf("fixture window round trip: %v", err)
	}
	return &fixtureFocusWindow{conn: conn, window: window, x: x, y: y, width: width, height: height, border: border}
}

func setFixtureFocus(t *testing.T, conn *xgb.Conn, focus xproto.Window) {
	t.Helper()
	if err := xproto.SetInputFocusChecked(conn, xproto.InputFocusParent, focus, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatalf("set fixture focus: %v", err)
	}
	reply, err := xproto.GetInputFocus(conn).Reply()
	if err != nil {
		t.Fatalf("verify fixture focus: %v", err)
	}
	if reply.Focus != focus {
		t.Fatalf("fixture focus = %#v, want %#v", reply.Focus, focus)
	}
}

func expectedWindowBounds(w *fixtureFocusWindow) desktop.Rect {
	return desktop.Rect{X: w.x + w.border, Y: w.y + w.border, Width: w.width, Height: w.height}
}

func expectKnownObservation(t *testing.T, backend *Backend, ctx context.Context, windowID uint32, bounds desktop.Rect) desktop.FocusObservation {
	t.Helper()
	obs, err := backend.ObserveFocus(ctx)
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	if obs.State != desktop.FocusStateKnown || obs.WindowID != windowID || obs.Bounds != bounds {
		t.Fatalf("observation = %#v, want known window=%d bounds=%#v", obs, windowID, bounds)
	}
	if obs.Info.DisplayBounds.Width != 800 || obs.Info.DisplayBounds.Height != 600 ||
		obs.Info.DisplayBounds.X != 0 || obs.Info.DisplayBounds.Y != 0 ||
		obs.Info.GeometryGeneration == 0 {
		t.Fatalf("observation info = %#v", obs.Info)
	}
	return obs
}

func fdCount() int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

func medianAndP95(samples []time.Duration) (time.Duration, time.Duration) {
	if len(samples) == 0 {
		return 0, 0
	}
	copySamples := append([]time.Duration(nil), samples...)
	sort.Slice(copySamples, func(i, j int) bool { return copySamples[i] < copySamples[j] })
	median := copySamples[len(copySamples)/2]
	index := int(math.Ceil(0.95*float64(len(copySamples)))) - 1
	if index < 0 {
		index = 0
	}
	return median, copySamples[index]
}

func TestNativeX11FocusFixture(t *testing.T) {
	if os.Getenv("RBEE_NATIVE_X11_TEST") != "1" {
		t.Skip("set RBEE_NATIVE_X11_TEST=1 with an isolated DISPLAY")
	}
	keeper := openFocusFixtureConn(t)
	root := xproto.Setup(keeper).DefaultScreen(keeper).Root
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	backend := &Backend{}
	if _, err := backend.Info(ctx); err != nil {
		t.Fatalf("Info: %v", err)
	}

	t.Run("observations", func(t *testing.T) {
		win1 := createFixtureWindow(t, root, 100, 80, 300, 200, 5)
		setFixtureFocus(t, win1.conn, win1.window)
		posBefore, err := backend.Position(ctx)
		if err != nil {
			t.Fatalf("Position before: %v", err)
		}
		expectKnownObservation(t, backend, ctx, uint32(win1.window), expectedWindowBounds(win1))
		posAfter, err := backend.Position(ctx)
		if err != nil || posBefore != posAfter {
			t.Fatalf("focus read moved pointer: before=%#v after=%#v err=%v", posBefore, posAfter, err)
		}

		// Nested/reparented client: report the exact focused child inner rectangle.
		parent := createFixtureWindow(t, root, 200, 150, 400, 300, 3)
		child := createFixtureWindow(t, parent.window, 20, 30, 150, 100, 2)
		setFixtureFocus(t, child.conn, child.window)
		childExpected := desktop.Rect{
			X:     parent.x + parent.border + child.x + child.border,
			Y:     parent.y + parent.border + child.y + child.border,
			Width: child.width, Height: child.height,
		}
		expectKnownObservation(t, backend, ctx, uint32(child.window), childExpected)

		// Negative/partly offscreen inner bounds are preserved, not clamped.
		negative := createFixtureWindow(t, root, -30, -20, 100, 60, 2)
		setFixtureFocus(t, negative.conn, negative.window)
		expectKnownObservation(t, backend, ctx, uint32(negative.window), expectedWindowBounds(negative))

		// Special focus states.
		setFixtureFocus(t, win1.conn, xproto.Window(xproto.InputFocusNone))
		obs, err := backend.ObserveFocus(ctx)
		if err != nil || obs.State != desktop.FocusStateNone || obs.WindowID != 0 || obs.Bounds != (desktop.Rect{}) {
			t.Fatalf("none observation = %#v, %v", obs, err)
		}
		setFixtureFocus(t, win1.conn, xproto.Window(xproto.InputFocusPointerRoot))
		obs, err = backend.ObserveFocus(ctx)
		if err != nil || obs.State != desktop.FocusStateUnknown || obs.WindowID != 0 {
			t.Fatalf("pointer-root observation = %#v, %v", obs, err)
		}
		setFixtureFocus(t, win1.conn, root)
		obs, err = backend.ObserveFocus(ctx)
		if err != nil || obs.State != desktop.FocusStateUnknown || obs.WindowID != 0 {
			t.Fatalf("root-focus observation = %#v, %v", obs, err)
		}

		// Move/resize then observe newly consistent bounds.
		setFixtureFocus(t, win1.conn, win1.window)
		if err := xproto.ConfigureWindowChecked(win1.conn, win1.window,
			uint16(xproto.ConfigWindowX|xproto.ConfigWindowY|xproto.ConfigWindowWidth|xproto.ConfigWindowHeight),
			[]uint32{140, 110, 320, 220}).Check(); err != nil {
			t.Fatalf("configure fixture window: %v", err)
		}
		win1.x, win1.y, win1.width, win1.height = 140, 110, 320, 220
		expectKnownObservation(t, backend, ctx, uint32(win1.window), expectedWindowBounds(win1))

		// Unmapped focus window is unknown, not fabricated.
		unmapped := createFixtureWindow(t, root, 30, 40, 120, 120, 0)
		setFixtureFocus(t, unmapped.conn, unmapped.window)
		expectKnownObservation(t, backend, ctx, uint32(unmapped.window), expectedWindowBounds(unmapped))
		if err := xproto.UnmapWindowChecked(unmapped.conn, unmapped.window).Check(); err != nil {
			t.Fatalf("unmap fixture window: %v", err)
		}
		obs, err = backend.ObserveFocus(ctx)
		if err != nil || obs.State != desktop.FocusStateUnknown {
			t.Fatalf("unmapped focus observation = %#v, %v", obs, err)
		}

		// Destroying the focused window yields unknown without faulting the desktop.
		disposable := createFixtureWindow(t, root, 60, 60, 100, 100, 0)
		setFixtureFocus(t, disposable.conn, disposable.window)
		expectKnownObservation(t, backend, ctx, uint32(disposable.window), expectedWindowBounds(disposable))
		if err := xproto.DestroyWindowChecked(disposable.conn, disposable.window).Check(); err != nil {
			t.Fatalf("destroy fixture window: %v", err)
		}
		if _, err := xproto.GetInputFocus(keeper).Reply(); err != nil {
			t.Fatalf("post-destroy focus round trip: %v", err)
		}
		obs, err = backend.ObserveFocus(ctx)
		if err != nil || (obs.State != desktop.FocusStateUnknown && obs.State != desktop.FocusStateNone) {
			t.Fatalf("destroyed focus observation = %#v, %v", obs, err)
		}
		setFixtureFocus(t, win1.conn, win1.window)
		expectKnownObservation(t, backend, ctx, uint32(win1.window), expectedWindowBounds(win1))

		// Latency/FD measurement: sample existing geometry vs focus observation.
		beforeFDs := fdCount()
		infoSamples := make([]time.Duration, 0, 10)
		for i := 0; i < 10; i++ {
			start := time.Now()
			if _, err := backend.Info(ctx); err != nil {
				t.Fatalf("Info sample: %v", err)
			}
			infoSamples = append(infoSamples, time.Since(start))
		}
		focusSamples := make([]time.Duration, 0, 10)
		for i := 0; i < 10; i++ {
			start := time.Now()
			if _, err := backend.ObserveFocus(ctx); err != nil {
				t.Fatalf("ObserveFocus sample: %v", err)
			}
			focusSamples = append(focusSamples, time.Since(start))
		}
		afterFDs := fdCount()
		infoMedian, infoP95 := medianAndP95(infoSamples)
		focusMedian, focusP95 := medianAndP95(focusSamples)
		t.Logf("latency samples=10 info_median=%s info_p95=%s focus_median=%s focus_p95=%s fds_before=%d fds_after=%d",
			infoMedian, infoP95, focusMedian, focusP95, beforeFDs, afterFDs)
		if beforeFDs >= 0 && afterFDs > beforeFDs+4 {
			t.Fatalf("file descriptors grew from %d to %d after repeated observations", beforeFDs, afterFDs)
		}
	})

	t.Run("guarded-sdk", func(t *testing.T) {
		runNativeGuardedSDKFixture(t, keeper, root, backend, ctx)
	})
}

func runNativeGuardedSDKFixture(t *testing.T, keeper *xgb.Conn, root xproto.Window, backend *Backend, ctx context.Context) {
	win1 := createFixtureWindow(t, root, 50, 50, 250, 200, 0)
	win2 := createFixtureWindow(t, root, 350, 50, 250, 200, 0)
	setFixtureFocus(t, win1.conn, win1.window)

	exec, err := executor.New(backend, executor.Config{
		QueueCapacity: 8, CommandTimeout: 2 * time.Second, DesktopID: "fixture-desktop",
		LeaseDuration: time.Minute, CleanupTimeout: time.Second, OutcomeRetention: time.Minute,
		OutcomeCapacity: 32, MaxScrollMagnitude: 10,
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
	if err := exec.Probe(probeCtx); err != nil {
		probeCancel()
		t.Fatalf("executor.Probe: %v", err)
	}
	probeCancel()
	t.Cleanup(func() {
		exec.BeginShutdown()
		waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = exec.Wait(waitCtx)
		_ = exec.Cleanup(waitCtx)
	})

	auth := security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return security.Principal{
			ID:       "fixture",
			Desktops: []string{"fixture-desktop"},
			Scopes: []string{
				security.ScopeDesktopRead, security.ScopeLeaseManage,
				security.ScopeInputMouse, security.ScopeInputKeyboard,
			},
		}, nil
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := server.New(exec, fixtureAdmission{}, logger, auth, server.Config{
		DesktopID: "fixture-desktop", MaxBodyBytes: 64 << 10, MaxConcurrentRequests: 8,
		MaxBatchCommands: 8, MaxTextBytes: 8192, MaxScrollMagnitude: 10,
		CommandTimeout: 2 * time.Second, AuthScheme: "Bearer",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()
	c, err := client.New(client.Config{BaseURL: httpServer.URL})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	lease, err := c.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	leased, err := c.WithLeaseBinding(lease)
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}

	first, err := leased.Focus(ctx)
	if err != nil || first.FocusState != api.FocusStateKnown || first.FocusToken == nil {
		t.Fatalf("initial Focus = %#v, %v", first, err)
	}
	token1 := *first.FocusToken

	guardType := func(text, token string) api.Command {
		cmd := api.Command{Action: api.ActionType, Value: text}
		cmd.SetExpectedFocus(token)
		return cmd
	}
	if _, err := leased.ExecuteV2WithRequestID(ctx, guardType("ab", token1), "native-guard-1"); err != nil {
		t.Fatalf("guarded type: %v", err)
	}
	expectKeyPresses(t, win1.conn, []rune{'a', 'b'}, 2*time.Second, 100*time.Millisecond)
	expectNoKeyPresses(t, win2.conn, 100*time.Millisecond)

	// Move focus to the second owned window; stale guard must refuse input.
	setFixtureFocus(t, win2.conn, win2.window)
	_, err = leased.ExecuteV2(ctx, guardType("c", token1))
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != api.ErrorStaleFocus || apiErr.Outcome == nil ||
		apiErr.Outcome.Status != api.OutcomeStatusFailed ||
		apiErr.Outcome.Effect != api.OutcomeEffectNotStarted {
		t.Fatalf("stale key guard error = %#v / %v", apiErr, err)
	}
	expectNoKeyPresses(t, win1.conn, 120*time.Millisecond)
	expectNoKeyPresses(t, win2.conn, 120*time.Millisecond)

	second, err := leased.Focus(ctx)
	if err != nil || second.FocusState != api.FocusStateKnown || second.FocusToken == nil {
		t.Fatalf("second Focus = %#v, %v", second, err)
	}
	token2 := *second.FocusToken
	if token2 == token1 {
		t.Fatal("focus change did not change token")
	}
	keyTap := api.Command{Action: api.ActionKeyTap, Value: "d"}
	keyTap.SetExpectedFocus(token2)
	if _, err := leased.ExecuteV2(ctx, keyTap); err != nil {
		t.Fatalf("guarded keyTap: %v", err)
	}
	expectKeyPresses(t, win2.conn, []rune{'d'}, 2*time.Second, 100*time.Millisecond)
	expectNoKeyPresses(t, win1.conn, 100*time.Millisecond)

	// Pointer is over win1 while keyboard focus is win2: stale guard refuses
	// before click; fresh focus token allows click at the pointer on win1.
	if err := backend.Move(ctx, desktop.Point{X: 60, Y: 60}); err != nil {
		t.Fatalf("move pointer into win1: %v", err)
	}
	click := func(token string) api.Command {
		cmd := api.Command{Action: api.ActionClick}
		cmd.SetExpectedFocus(token)
		return cmd
	}
	if _, err := leased.ExecuteV2(ctx, click(token1)); !errors.As(err, &apiErr) || apiErr.Code != api.ErrorStaleFocus {
		t.Fatalf("stale click guard error = %v", err)
	}
	expectNoButtonPresses(t, win1.conn, 100*time.Millisecond)
	expectNoButtonPresses(t, win2.conn, 100*time.Millisecond)
	if _, err := leased.ExecuteV2(ctx, click(token2)); err != nil {
		t.Fatalf("guarded click: %v", err)
	}
	expectButtonPresses(t, win1.conn, []uint8{1}, 2*time.Second, 100*time.Millisecond)
	expectNoButtonPresses(t, win2.conn, 100*time.Millisecond)

	// Stale token after focus changes again must refuse another click.
	setFixtureFocus(t, win1.conn, win1.window)
	if _, err := leased.ExecuteV2(ctx, click(token2)); !errors.As(err, &apiErr) || apiErr.Code != api.ErrorStaleFocus {
		t.Fatalf("second stale click guard error = %v", err)
	}
	expectNoButtonPresses(t, win1.conn, 100*time.Millisecond)
	expectNoButtonPresses(t, win2.conn, 100*time.Millisecond)

	if _, err := leased.ReleaseLease(ctx, lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	// Focus route remains usable without a lease after release.
	if _, err := c.Focus(ctx); err != nil {
		t.Fatalf("Focus after release: %v", err)
	}
	_ = keeper
}

func expectKeyPresses(t *testing.T, conn *xgb.Conn, want []rune, timeout, quiet time.Duration) {
	t.Helper()
	got := make([]rune, 0, len(want))
	deadline := time.Now().Add(timeout)
	for len(got) < len(want) && time.Now().Before(deadline) {
		event, xerr := conn.PollForEvent()
		if xerr != nil {
			t.Fatalf("poll key event: %v", xerr)
		}
		if event == nil {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if key, ok := event.(xproto.KeyPressEvent); ok {
			sym, err := keysymFor(conn, key)
			if err != nil {
				t.Fatalf("key symbol: %v", err)
			}
			got = append(got, rune(sym))
		}
	}
	if string(got) != string(want) {
		t.Fatalf("key presses = %q, want %q", string(got), string(want))
	}
	expectNoKeyPresses(t, conn, quiet)
}

func expectNoKeyPresses(t *testing.T, conn *xgb.Conn, window time.Duration) {
	t.Helper()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		event, xerr := conn.PollForEvent()
		if xerr != nil {
			t.Fatalf("poll key event during quiet check: %v", xerr)
		}
		if event == nil {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if key, ok := event.(xproto.KeyPressEvent); ok {
			sym, err := keysymFor(conn, key)
			if err != nil {
				t.Fatalf("key symbol: %v", err)
			}
			t.Fatalf("unexpected extra key press %q", string(rune(sym)))
		}
	}
}

func expectButtonPresses(t *testing.T, conn *xgb.Conn, want []uint8, timeout, quiet time.Duration) {
	t.Helper()
	got := make([]uint8, 0, len(want))
	deadline := time.Now().Add(timeout)
	for len(got) < len(want) && time.Now().Before(deadline) {
		event, xerr := conn.PollForEvent()
		if xerr != nil {
			t.Fatalf("poll button event: %v", xerr)
		}
		if event == nil {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if press, ok := event.(xproto.ButtonPressEvent); ok {
			got = append(got, uint8(press.Detail))
		}
	}
	if len(got) != len(want) {
		t.Fatalf("button presses = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("button presses = %v, want %v", got, want)
		}
	}
	expectNoButtonPresses(t, conn, quiet)
}

func expectNoButtonPresses(t *testing.T, conn *xgb.Conn, window time.Duration) {
	t.Helper()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		event, xerr := conn.PollForEvent()
		if xerr != nil {
			t.Fatalf("poll button event during quiet check: %v", xerr)
		}
		if event == nil {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if press, ok := event.(xproto.ButtonPressEvent); ok {
			t.Fatalf("unexpected button press %d", uint8(press.Detail))
		}
	}
}
