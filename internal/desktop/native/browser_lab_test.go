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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pzaino/RBee/pkg/api"
	"github.com/pzaino/RBee/pkg/client"

	"github.com/robotn/xgb"
	"github.com/robotn/xgb/xproto"
)

const browserLabEnvMarkerName = "RBEE_D08_LAB_ENV_MARKER"

var browserLabSanctionedEnvKeys = []string{
	"DISPLAY",
	"HOME",
	"LANG",
	"PATH",
	"TZ",
	"XAUTHORITY",
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"XDG_RUNTIME_DIR",
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type browserRunner struct {
	browser string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	reader  *bufio.Reader
	stderr  *lockedBuffer
	mu      sync.Mutex
	closed  bool
}

type browserRunnerResponse struct {
	OK               bool                 `json:"ok"`
	Error            string               `json:"error"`
	Value            json.RawMessage      `json:"value"`
	Browser          string               `json:"browser"`
	UserAgent        string               `json:"userAgent"`
	PageURL          string               `json:"pageURL"`
	FixtureURL       string               `json:"fixtureURL"`
	BrowserArgs      []string             `json:"browserArgs"`
	BrowserPid       int                  `json:"browserPid"`
	SystemPid        int                  `json:"systemPid"`
	ManagementReach  bool                 `json:"managementReachable"`
	SecretAccessible map[string]bool      `json:"secretAccessible"`
	Requests         []fixtureHTTPRequest `json:"requests"`
	OutputTail       string               `json:"outputTail"`

	RunnerEnvironmentExact         bool `json:"runnerEnvironmentExact"`
	RunnerEnvironmentMarkerPresent bool `json:"runnerEnvironmentMarkerPresent"`
	ChildEnvironmentReadable       bool `json:"childEnvironmentReadable"`
	ChildEnvironmentExact          bool `json:"childEnvironmentExact"`
	ChildEnvironmentMarkerPresent  bool `json:"childEnvironmentMarkerPresent"`
}

type fixtureHTTPRequest struct {
	Method  string `json:"method"`
	Path    string `json:"path"`
	Allowed bool   `json:"allowed"`
}

func startBrowserRunner(t *testing.T, display *ownedXvfb, browser, sessionDir string, scale float64, managementPort int, secretPaths []string) (*browserRunner, browserRunnerResponse) {
	t.Helper()
	runner := &browserRunner{browser: browser, stderr: &lockedBuffer{}}
	cmdArgs := []string{
		"--unshare-all", "--die-with-parent", "--new-session",
		"--ro-bind", "/usr", "/usr",
		"--ro-bind", "/lib", "/lib",
		"--ro-bind", "/lib64", "/lib64",
		"--ro-bind", "/bin", "/bin",
		"--ro-bind", filepath.Join(sessionDir, "etc"), "/etc",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/dev/shm",
		"--tmpfs", "/tmp",
		"--dir", "/tmp/.X11-unix",
		"--ro-bind", fmt.Sprintf("/tmp/.X11-unix/X%d", display.number), fmt.Sprintf("/tmp/.X11-unix/X%d", display.number),
		"--bind", sessionDir, "/session",
		"--clearenv",
		"--setenv", "HOME", "/session/home",
		"--setenv", "PATH", "/usr/bin:/bin",
		"--setenv", "LANG", "C.UTF-8",
		"--setenv", "TZ", "UTC",
		"--setenv", "XDG_CONFIG_HOME", "/session/home/.config",
		"--setenv", "XDG_CACHE_HOME", "/session/home/.cache",
		"--setenv", "XDG_RUNTIME_DIR", "/session/run",
		"--setenv", "DISPLAY", display.display,
		"--setenv", "XAUTHORITY", "/session/Xauthority",
		"--chdir", "/session",
		"/usr/bin/node", "/session/browser_runner.mjs",
	}
	cmd := exec.Command("bwrap", cmdArgs...)
	// Do not inherit the test process environment into the helper or browser.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	cmd.Stderr = runner.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("browser runner stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("browser runner stdout: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start bwrap browser runner: %v", err)
	}
	runner.cmd = cmd
	runner.stdin = stdin
	runner.reader = bufio.NewReader(stdout)
	t.Cleanup(func() { runner.Close() })

	initCmd := map[string]any{
		"cmd":            "init",
		"browser":        browser,
		"sessionDir":     "/session",
		"fixtureDir":     "/session/fixture",
		"scale":          scale,
		"managementPort": managementPort,
		"secretPaths":    secretPaths,
		"envKeys":        browserLabSanctionedEnvKeys,
		"envMarkerName":  browserLabEnvMarkerName,
	}
	response := runner.command(t, initCmd, 60*time.Second)
	if !response.OK {
		t.Fatalf("browser runner init failed: %s\nstderr:\n%s", response.Error, runner.stderr.String())
	}
	return runner, response
}

func (r *browserRunner) command(t *testing.T, command map[string]any, timeout time.Duration) browserRunnerResponse {
	t.Helper()
	payload, err := json.Marshal(command)
	if err != nil {
		t.Fatalf("marshal browser runner command: %v", err)
	}
	if _, err := r.stdin.Write(append(payload, '\n')); err != nil {
		t.Fatalf("write browser runner command: %v\nstderr:\n%s", err, r.stderr.String())
	}
	lines := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		line, err := r.reader.ReadString('\n')
		if err != nil {
			errCh <- err
			return
		}
		lines <- line
	}()
	select {
	case line := <-lines:
		var response browserRunnerResponse
		if err := json.Unmarshal([]byte(line), &response); err != nil {
			t.Fatalf("decode browser runner response %q: %v\nstderr:\n%s", line, err, r.stderr.String())
		}
		if !response.OK {
			t.Fatalf("browser runner command %v failed: %s\nstderr:\n%s", command["cmd"], response.Error, r.stderr.String())
		}
		return response
	case err := <-errCh:
		t.Fatalf("read browser runner response: %v\nstderr:\n%s", err, r.stderr.String())
	case <-time.After(timeout):
		t.Fatalf("browser runner command %v timed out\nstderr:\n%s", command["cmd"], r.stderr.String())
	}
	return browserRunnerResponse{}
}

func (r *browserRunner) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.mu.Unlock()
	if r.stdin != nil {
		_ = r.stdin.Close()
	}
	if r.cmd != nil && r.cmd.Process != nil {
		done := make(chan error, 1)
		go func() { done <- r.cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			if r.cmd.Process.Pid > 0 {
				_ = syscall.Kill(-r.cmd.Process.Pid, syscall.SIGTERM)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				if r.cmd.Process.Pid > 0 {
					_ = syscall.Kill(-r.cmd.Process.Pid, syscall.SIGKILL)
				}
				<-done
			}
		}
	}
}

func (r *browserRunner) evalJSON(t *testing.T, expr string, out any) {
	t.Helper()
	response := r.command(t, map[string]any{"cmd": "eval", "expr": expr}, 20*time.Second)
	if len(response.Value) == 0 || string(response.Value) == "null" {
		t.Fatalf("browser eval %q returned null", expr)
	}
	if err := json.Unmarshal(response.Value, out); err != nil {
		t.Fatalf("decode browser eval %q value %s: %v", expr, response.Value, err)
	}
}

func (r *browserRunner) evalJSONAsync(t *testing.T, expr string, out any) {
	t.Helper()
	response := r.command(t, map[string]any{"cmd": "evalAsync", "expr": expr}, 20*time.Second)
	if len(response.Value) == 0 || string(response.Value) == "null" {
		t.Fatalf("browser evalAsync %q returned null", expr)
	}
	if err := json.Unmarshal(response.Value, out); err != nil {
		t.Fatalf("decode browser evalAsync %q value %s: %v", expr, response.Value, err)
	}
}

type browserMetrics struct {
	InnerWidth  float64 `json:"innerWidth"`
	InnerHeight float64 `json:"innerHeight"`
	OuterWidth  float64 `json:"outerWidth"`
	OuterHeight float64 `json:"outerHeight"`
	ScreenX     float64 `json:"screenX"`
	ScreenY     float64 `json:"screenY"`
	DPR         float64 `json:"devicePixelRatio"`
	ScrollX     float64 `json:"scrollX"`
	ScrollY     float64 `json:"scrollY"`
	Visual      struct {
		Width      float64 `json:"width"`
		Height     float64 `json:"height"`
		Scale      float64 `json:"scale"`
		OffsetLeft float64 `json:"offsetLeft"`
		OffsetTop  float64 `json:"offsetTop"`
	} `json:"visualViewport"`
}

type browserRect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type browserPointerEvent struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Target string  `json:"target"`
}

type browserState struct {
	ButtonCount      int                  `json:"buttonCount"`
	OtherButtonCount int                  `json:"otherButtonCount"`
	WrongClickCount  int                  `json:"wrongClickCount"`
	KeyDown          int                  `json:"keyDown"`
	KeyUp            int                  `json:"keyUp"`
	InputEvents      int                  `json:"inputEvents"`
	WheelEvents      int                  `json:"wheelEvents"`
	VScrollEvents    int                  `json:"vScrollEvents"`
	HScrollEvents    int                  `json:"hScrollEvents"`
	InputValue       string               `json:"inputValue"`
	OtherValue       string               `json:"otherValue"`
	ActiveID         string               `json:"activeId"`
	VScrollTop       float64              `json:"vscrollTop"`
	VScrollLeft      float64              `json:"vscrollLeft"`
	HScrollTop       float64              `json:"hscrollTop"`
	HScrollLeft      float64              `json:"hscrollLeft"`
	LastPointer      *browserPointerEvent `json:"lastPointer"`
	LastWheel        json.RawMessage      `json:"lastWheel"`
	CSPViolations    []json.RawMessage    `json:"cspViolations"`
	PageScrollX      float64              `json:"pageScrollX"`
	PageScrollY      float64              `json:"pageScrollY"`
}

type x11WindowGeometry struct {
	X      int
	Y      int
	Width  int
	Height int
}

type measuredMapping struct {
	Scale         float64
	ObservedScale float64
	OriginX       float64
	OriginY       float64
	ChromeLeft    float64
	ChromeTop     float64
	ExpectedTop   float64
	Geometry      x11WindowGeometry
	Metrics       browserMetrics
}

func (m measuredMapping) cssToRoot(cssX, cssY float64) (int, int) {
	x := m.OriginX + cssX*m.Scale
	y := m.OriginY + cssY*m.Scale
	return int(math.Round(x)), int(math.Round(y))
}

func (m measuredMapping) centerOf(t *testing.T, runner *browserRunner, id string) (float64, float64) {
	t.Helper()
	var rect browserRect
	runner.evalJSON(t, fmt.Sprintf("window.__fixture.rect(%q)", id), &rect)
	if rect.Width <= 0 || rect.Height <= 0 {
		t.Fatalf("fixture element %s rect=%+v", id, rect)
	}
	return rect.X + rect.Width/2, rect.Y + rect.Height/2
}

func xdotool(t *testing.T, display *ownedXvfb, args ...string) string {
	t.Helper()
	cmd := exec.Command("xdotool", args...)
	cmd.Env = display.environment()
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("xdotool %v failed: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func findBrowserWindow(t *testing.T, display *ownedXvfb) int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		cmd := exec.Command("xdotool", "search", "--onlyvisible", "--name", "RBee D07 fixture")
		cmd.Env = display.environment()
		output, err := cmd.CombinedOutput()
		if err == nil {
			for _, field := range strings.Fields(string(output)) {
				id, convErr := strconv.Atoi(strings.TrimSpace(field))
				if convErr == nil && id > 0 {
					return id
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("browser window not found: %v %s", err, output)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func getWindowGeometry(t *testing.T, display *ownedXvfb, window int) x11WindowGeometry {
	t.Helper()
	output := xdotool(t, display, "getwindowgeometry", "--shell", strconv.Itoa(window))
	values := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			values[key] = value
		}
	}
	parse := func(key string) int {
		value, err := strconv.Atoi(values[key])
		if err != nil {
			t.Fatalf("window geometry %s=%q: %v\n%s", key, values[key], err, output)
		}
		return value
	}
	return x11WindowGeometry{X: parse("X"), Y: parse("Y"), Width: parse("WIDTH"), Height: parse("HEIGHT")}
}

func focusOwnedWindow(t *testing.T, display *ownedXvfb, window int) {
	t.Helper()
	writeDisplayEnv(display, func() {
		conn, err := xgb.NewConn()
		if err != nil {
			t.Fatalf("focus X connection: %v", err)
		}
		defer conn.Close()
		if err := xproto.SetInputFocusChecked(conn, xproto.InputFocusParent, xproto.Window(window), xproto.TimeCurrentTime).Check(); err != nil {
			t.Fatalf("focus browser window: %v", err)
		}
		reply, err := xproto.GetInputFocus(conn).Reply()
		if err != nil || reply == nil || reply.Focus != xproto.Window(window) {
			t.Fatalf("browser window focus reply=%+v err=%v", reply, err)
		}
	})
}

func moveResizeWindow(t *testing.T, display *ownedXvfb, window, x, y, width, height int) x11WindowGeometry {
	t.Helper()
	xdotool(t, display, "windowsize", strconv.Itoa(window), strconv.Itoa(width), strconv.Itoa(height))
	xdotool(t, display, "windowmove", strconv.Itoa(window), strconv.Itoa(x), strconv.Itoa(y))
	deadline := time.Now().Add(5 * time.Second)
	var geom x11WindowGeometry
	for {
		geom = getWindowGeometry(t, display, window)
		if geom.X == x && geom.Y == y && geom.Width == width && geom.Height == height {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("browser window geometry did not change to %dx%d+%d+%d (got %+v)", width, height, x, y, geom)
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	return geom
}

func waitPointerCSS(t *testing.T, runner *browserRunner, previous *browserPointerEvent, label string) browserPointerEvent {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var state browserState
		runner.evalJSON(t, "window.__fixture.state()", &state)
		if state.LastPointer != nil {
			changed := previous == nil || state.LastPointer.X != previous.X || state.LastPointer.Y != previous.Y
			if changed {
				return *state.LastPointer
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("native pointer move %s did not produce fresh DOM pointer event (previous=%+v current=%+v)", label, previous, state.LastPointer)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func measureMapping(t *testing.T, display *ownedXvfb, runner *browserRunner, window int, leased *client.Client, ctx context.Context, lease api.LeaseDescriptor, instanceID string, generation uint64, prefix string) measuredMapping {
	t.Helper()
	var geom x11WindowGeometry
	var metrics browserMetrics
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for {
		geom = getWindowGeometry(t, display, window)
		runner.evalJSON(t, "window.__fixture.metrics()", &metrics)
		scale := metrics.DPR
		if scale <= 0 {
			lastErr = fmt.Errorf("invalid devicePixelRatio %v", scale)
		} else if math.Abs(metrics.Visual.Scale-1) > 0.01 ||
			math.Abs(metrics.Visual.OffsetLeft) > 0.5 || math.Abs(metrics.Visual.OffsetTop) > 0.5 {
			lastErr = fmt.Errorf("unsupported visual viewport scale/offset %+v", metrics.Visual)
		} else if metrics.InnerWidth <= 0 || metrics.InnerHeight <= 0 {
			lastErr = fmt.Errorf("invalid CSS viewport %vx%v", metrics.InnerWidth, metrics.InnerHeight)
		} else if math.Abs(float64(geom.Width)-metrics.InnerWidth*scale) > 3.0 {
			lastErr = fmt.Errorf("ambiguous horizontal window/viewport mapping: X11 width=%d CSS width=%v dpr=%v",
				geom.Width, metrics.InnerWidth, scale)
		} else {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("measured coordinate mapping rejected: %v (geometry=%+v)", lastErr, geom)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Verify the mapping by moving the real X11 pointer (through RBee SDK) to
	// two independent root positions inside the viewport and comparing observed
	// browser client coordinates with window/client geometry and DPR.
	p1x := geom.X + geom.Width/5
	p1y := geom.Y + geom.Height*35/100
	p2x := geom.X + geom.Width*4/5
	p2y := geom.Y + geom.Height*85/100
	var before browserState
	runner.evalJSON(t, "window.__fixture.state()", &before)
	executeBrowserCommand(t, ctx, leased, api.NewMoveCommand(p1x, p1y, generation), prefix+"-map1", lease, instanceID)
	px1, py1 := queryPointerRoot(t, display)
	if px1 != p1x || py1 != p1y {
		t.Fatalf("mapping calibration pointer=%d,%d want %d,%d", px1, py1, p1x, p1y)
	}
	ev1 := waitPointerCSS(t, runner, before.LastPointer, prefix+"-p1")
	executeBrowserCommand(t, ctx, leased, api.NewMoveCommand(p2x, p2y, generation), prefix+"-map2", lease, instanceID)
	px2, py2 := queryPointerRoot(t, display)
	if px2 != p2x || py2 != p2y {
		t.Fatalf("mapping calibration pointer=%d,%d want %d,%d", px2, py2, p2x, p2y)
	}
	ev2 := waitPointerCSS(t, runner, &ev1, prefix+"-p2")
	if math.Abs(ev2.X-ev1.X) < 10 || math.Abs(ev2.Y-ev1.Y) < 10 {
		t.Fatalf("mapping calibration points not distinct in CSS: %+v %+v", ev1, ev2)
	}
	scaleX := (float64(p2x) - float64(p1x)) / (ev2.X - ev1.X)
	scaleY := (float64(p2y) - float64(p1y)) / (ev2.Y - ev1.Y)
	dpr := metrics.DPR
	if math.Abs(scaleX-dpr) > dpr*0.03 || math.Abs(scaleY-dpr) > dpr*0.03 || math.Abs(scaleX-scaleY) > dpr*0.03 {
		t.Fatalf("ambiguous measured scale: dpr=%v scaleX=%v scaleY=%v events=%+v/%+v geometry=%+v", dpr, scaleX, scaleY, ev1, ev2, geom)
	}
	observedScale := (scaleX + scaleY) / 2
	scale := dpr
	originX1 := float64(p1x) - ev1.X*scale
	originY1 := float64(p1y) - ev1.Y*scale
	originX2 := float64(p2x) - ev2.X*scale
	originY2 := float64(p2y) - ev2.Y*scale
	if math.Abs(originX1-originX2) > 2.5 || math.Abs(originY1-originY2) > 2.5 {
		t.Fatalf("inconsistent measured origin: p1=(%v,%v) p2=(%v,%v) scale=%v events=%+v/%+v", originX1, originY1, originX2, originY2, scale, ev1, ev2)
	}
	originX := (originX1 + originX2) / 2
	originY := (originY1 + originY2) / 2
	chromeLeft := originX - float64(geom.X)
	chromeTop := originY - float64(geom.Y)
	expectedLeft := (float64(geom.Width) - metrics.InnerWidth*dpr) / 2
	expectedTop := float64(geom.Height) - metrics.InnerHeight*dpr
	if math.Abs(chromeLeft-expectedLeft) > 5.0 {
		t.Fatalf("measured horizontal chrome offset %v disagrees with window/CSS geometry %v", chromeLeft, expectedLeft)
	}
	if chromeTop <= 0 || chromeTop >= float64(geom.Height)*0.45 || math.Abs(chromeTop-expectedTop) > 10.0 {
		t.Fatalf("measured vertical chrome offset %v disagrees with window/CSS geometry %v (geometry=%+v metrics=%+v)", chromeTop, expectedTop, geom, metrics)
	}
	return measuredMapping{
		Scale:         scale,
		ObservedScale: observedScale,
		OriginX:       originX,
		OriginY:       originY,
		ChromeLeft:    chromeLeft,
		ChromeTop:     chromeTop,
		ExpectedTop:   expectedTop,
		Geometry:      geom,
		Metrics:       metrics,
	}
}

func queryPointerRoot(t *testing.T, display *ownedXvfb) (int, int) {
	t.Helper()
	output := xdotool(t, display, "getmouselocation", "--shell")
	values := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			values[key] = value
		}
	}
	x, errX := strconv.Atoi(values["X"])
	y, errY := strconv.Atoi(values["Y"])
	if errX != nil || errY != nil {
		t.Fatalf("parse pointer location %q: %v %v", output, errX, errY)
	}
	return x, y
}

func browserStateOf(t *testing.T, runner *browserRunner) browserState {
	t.Helper()
	var state browserState
	runner.evalJSON(t, "window.__fixture.state()", &state)
	return state
}

func waitBrowserState(t *testing.T, runner *browserRunner, label string, cond func(browserState) bool) browserState {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var state browserState
	for {
		state = browserStateOf(t, runner)
		if cond(state) {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("browser state %s not reached: %+v", label, state)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func executeBrowserCommand(t *testing.T, ctx context.Context, leased *client.Client, command api.Command, requestID string, lease api.LeaseDescriptor, instanceID string) api.Result {
	t.Helper()
	result, err := leased.ExecuteV2WithRequestID(ctx, command, requestID)
	if err != nil {
		t.Fatalf("ExecuteV2WithRequestID(%s): %v", requestID, err)
	}
	if result.Status != api.StatusOK || result.Outcome == nil ||
		result.Outcome.Status != api.OutcomeStatusCompleted || result.Outcome.Effect != api.OutcomeEffectDispatched ||
		result.Outcome.Completed != 1 || result.Outcome.Total != 1 ||
		result.Outcome.RequestID != requestID || result.Outcome.LeaseID != lease.LeaseID ||
		result.Outcome.InstanceID != instanceID || result.Outcome.LeaseGeneration != lease.Generation ||
		result.Outcome.ErrorCode != "" {
		t.Fatalf("outcome %s = %+v result=%+v", requestID, result.Outcome, result)
	}
	return result
}

func checkOutcomeLookup(t *testing.T, ctx context.Context, leased *client.Client, requestID string, lease api.LeaseDescriptor, instanceID string) {
	t.Helper()
	time.Sleep(220 * time.Millisecond)
	recorded, err := leased.Outcome(ctx, requestID)
	if err != nil {
		t.Fatalf("Outcome(%s): %v", requestID, err)
	}
	if recorded.RequestID != requestID || recorded.Status != string(api.OutcomeStatusCompleted) ||
		recorded.Completed != 1 || recorded.Total != 1 ||
		recorded.InstanceID != instanceID || recorded.LeaseID != lease.LeaseID ||
		recorded.LeaseGeneration != lease.Generation || recorded.ErrorCode != "" {
		t.Fatalf("recorded outcome %s = %+v", requestID, recorded)
	}
}

func isBrowserAPIError(err error, status int, code api.ErrorCode) bool {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == status && apiErr.Code == code
}

func verifyTargetPointerMapping(t *testing.T, display *ownedXvfb, runner *browserRunner, leased *client.Client, ctx context.Context, lease api.LeaseDescriptor, instanceID string, geometryGeneration uint64, mapping measuredMapping, targetID, requestID string) browserState {
	t.Helper()
	cssX, cssY := mapping.centerOf(t, runner, targetID)
	rootX, rootY := mapping.cssToRoot(cssX, cssY)
	if rootX < mapping.Geometry.X || rootX >= mapping.Geometry.X+mapping.Geometry.Width ||
		rootY < mapping.Geometry.Y || rootY >= mapping.Geometry.Y+mapping.Geometry.Height {
		t.Fatalf("mapped target %s root=%d,%d outside browser window %+v (CSS %v,%v dpr=%v top=%v)",
			targetID, rootX, rootY, mapping.Geometry, cssX, cssY, mapping.Scale, mapping.ChromeTop)
	}
	executeBrowserCommand(t, ctx, leased, api.NewMoveCommand(rootX, rootY, geometryGeneration), requestID, lease, instanceID)
	state := waitBrowserState(t, runner, "pointer over "+targetID, func(state browserState) bool {
		return state.LastPointer != nil && state.LastPointer.Target == targetID &&
			math.Abs(state.LastPointer.X-cssX) <= 2.5 && math.Abs(state.LastPointer.Y-cssY) <= 2.5
	})
	if math.Abs(state.LastPointer.X-cssX) > 2.5 || math.Abs(state.LastPointer.Y-cssY) > 2.5 {
		t.Fatalf("native pointer event location mismatch: DOM %+v want CSS %v,%v (root %d,%d mapping %+v)",
			*state.LastPointer, cssX, cssY, rootX, rootY, mapping)
	}
	px, py := queryPointerRoot(t, display)
	if px != rootX || py != rootY {
		t.Fatalf("X11 pointer location = %d,%d, want mapped root %d,%d", px, py, rootX, rootY)
	}
	return state
}

func waitScrollStable(t *testing.T, runner *browserRunner, label string, cond func(browserState) bool) browserState {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	var previous browserState
	havePrevious := false
	stableSince := time.Now()
	for {
		state := browserStateOf(t, runner)
		if cond(state) {
			if havePrevious && state.VScrollTop == previous.VScrollTop && state.HScrollLeft == previous.HScrollLeft {
				if time.Since(stableSince) >= 250*time.Millisecond {
					return state
				}
			} else {
				previous = state
				havePrevious = true
				stableSince = time.Now()
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("browser scroll %s did not settle: %+v", label, state)
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func writeBrowserMinimalEtc(t *testing.T, sessionDir string) {
	t.Helper()
	etcDir := filepath.Join(sessionDir, "etc")
	if err := os.MkdirAll(filepath.Join(etcDir, "fonts"), 0o700); err != nil {
		t.Fatalf("create minimal browser etc: %v", err)
	}
	uid := os.Getuid()
	gid := os.Getgid()
	files := map[string]string{
		"passwd":           fmt.Sprintf("root:x:0:0:root:/root:/bin/sh\nrbee-lab:x:%d:%d:RBee Browser Lab:/session/home:/bin/sh\n", uid, gid),
		"group":            fmt.Sprintf("root:x:0:\nrbee-lab:x:%d:\n", gid),
		"nsswitch.conf":    "passwd: files\ngroup: files\nhosts: files\n",
		"hosts":            "127.0.0.1 localhost rbee-lab\n::1 localhost\n",
		"resolv.conf":      "# isolated local fixture only\n",
		"os-release":       "NAME=\"RBee Browser Lab\"\nID=rbee-lab\nVERSION_ID=1\nPRETTY_NAME=\"RBee Browser Lab synthetic environment\"\n",
		"fonts/fonts.conf": "<?xml version=\"1.0\"?>\n<!DOCTYPE fontconfig SYSTEM \"fonts.dtd\">\n<fontconfig>\n  <dir>/usr/share/fonts</dir>\n  <cachedir>/session/home/.cache/fontconfig</cachedir>\n</fontconfig>\n",
	}
	for name, content := range files {
		path := filepath.Join(etcDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir minimal browser etc/%s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write minimal browser etc/%s: %v", name, err)
		}
	}
}

func runBrowserScenario(t *testing.T, browser, scaleName string, scale float64, bins labBinaries) {
	t.Helper()
	display := startOwnedXvfb(t, reserveLabDisplay(t))
	port := freeLabPort(t)
	desktopID := "vdi-d07-browser-" + browser + "-" + strings.ReplaceAll(scaleName, ".", "_")
	gen := provisionLab(t, "local_token", desktopID, port, 1)
	lockDir := newLabLockDir(t)
	server := startLabServer(t, bins, gen, display, lockDir)
	server.waitReady(t, 10*time.Second)

	sessionDir := t.TempDir()
	if err := os.Chmod(sessionDir, 0o700); err != nil {
		t.Fatalf("chmod session dir: %v", err)
	}
	for _, dir := range []string{"fixture", "home", "home/.config", "home/.cache", "run"} {
		if err := os.MkdirAll(filepath.Join(sessionDir, dir), 0o700); err != nil {
			t.Fatalf("mkdir session %s: %v", dir, err)
		}
	}
	writeBrowserMinimalEtc(t, sessionDir)
	envMarkerValue := "D08-SYNTHETIC-ENV-MARKER-" + browser + "-" + strings.ReplaceAll(scaleName, ".", "_")
	t.Setenv(browserLabEnvMarkerName, envMarkerValue)
	syntheticMarkerFile := filepath.Join(t.TempDir(), "synthetic-env-file-marker")
	if err := os.WriteFile(syntheticMarkerFile, []byte("synthetic-only-not-a-secret\n"), 0o600); err != nil {
		t.Fatalf("write synthetic marker file: %v", err)
	}
	authData, err := os.ReadFile(display.authPath)
	if err != nil {
		t.Fatalf("read owned Xauthority: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "Xauthority"), authData, 0o600); err != nil {
		t.Fatalf("copy Xauthority to browser session: %v", err)
	}
	for _, name := range []string{"fixture.html", "fixture.css", "fixture.js"} {
		data, err := os.ReadFile(filepath.Join(labRepoRoot(t), "internal", "desktop", "native", "testdata", "browser_lab", name))
		if err != nil {
			t.Fatalf("read fixture asset %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(sessionDir, "fixture", name), data, 0o600); err != nil {
			t.Fatalf("copy fixture asset %s: %v", name, err)
		}
	}
	runnerData, err := os.ReadFile(filepath.Join(labRepoRoot(t), "internal", "desktop", "native", "testdata", "browser_lab", "browser_runner.mjs"))
	if err != nil {
		t.Fatalf("read browser runner: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "browser_runner.mjs"), runnerData, 0o600); err != nil {
		t.Fatalf("copy browser runner: %v", err)
	}
	secretPaths := []string{
		filepath.Join(gen.root, "runtime", "credentials.json"),
		filepath.Join(gen.root, "client", "engine.token"),
		filepath.Join(gen.root, "client", "metrics.token"),
		filepath.Join(gen.root, "metadata.json"),
		syntheticMarkerFile,
	}
	for _, hostEtcProbe := range []string{"/etc/hostname"} {
		if _, err := os.Stat(hostEtcProbe); err == nil {
			secretPaths = append(secretPaths, hostEtcProbe)
			break
		}
	}
	for _, path := range secretPaths {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("host secret/prerequisite path %s absent: %v", path, err)
		}
	}

	runner, initResponse := startBrowserRunner(t, display, browser, sessionDir, scale, port, secretPaths)
	if initResponse.ManagementReach {
		t.Fatalf("browser helper network namespace reached management port %d", port)
	}
	for _, path := range secretPaths {
		if initResponse.SecretAccessible[path] {
			t.Fatalf("browser helper namespace unexpectedly accessed host credential path %s", path)
		}
	}
	if !initResponse.RunnerEnvironmentExact || initResponse.RunnerEnvironmentMarkerPresent {
		t.Fatalf("browser helper environment is not restricted to the sanctioned allowlist (exact=%v markerPresent=%v)",
			initResponse.RunnerEnvironmentExact, initResponse.RunnerEnvironmentMarkerPresent)
	}
	if !initResponse.ChildEnvironmentReadable || initResponse.ChildEnvironmentMarkerPresent {
		t.Fatalf("browser child environment marker/readability check failed (readable=%v markerPresent=%v)",
			initResponse.ChildEnvironmentReadable, initResponse.ChildEnvironmentMarkerPresent)
	}
	if !strings.HasPrefix(initResponse.PageURL, initResponse.FixtureURL) || !strings.Contains(initResponse.PageURL, "http://127.0.0.1:") {
		t.Fatalf("browser page URL = %q, fixture URL = %q", initResponse.PageURL, initResponse.FixtureURL)
	}
	for _, arg := range initResponse.BrowserArgs {
		lower := strings.ToLower(arg)
		for _, forbidden := range []string{"--no-sandbox", "--disable-web-security", "--headless", "--disable-features=security"} {
			if strings.Contains(lower, forbidden) {
				t.Fatalf("browser command contains forbidden security-disabling argument %q in %v", arg, initResponse.BrowserArgs)
			}
		}
	}

	window := findBrowserWindow(t, display)
	geom := getWindowGeometry(t, display, window)
	if geom.Width <= 0 || geom.Height <= 0 {
		t.Fatalf("browser window geometry = %+v", geom)
	}
	geom = moveResizeWindow(t, display, window, 40, 30, 720, 520)
	focusOwnedWindow(t, display, window)
	runner.evalJSON(t, "window.__fixture.reset()", new(bool))

	base := gen.client(t, "engine")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	caps, err := base.Capabilities(ctx)
	if err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	if caps.DesktopID != desktopID {
		t.Fatalf("capabilities desktop = %q want %q", caps.DesktopID, desktopID)
	}
	lease, err := base.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	leased, err := base.WithLeaseBinding(lease)
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}
	geometry, err := leased.Geometry(ctx)
	if err != nil {
		t.Fatalf("Geometry: %v", err)
	}
	prefix := "d07b-" + browser + "-" + strings.ReplaceAll(scaleName, ".", "_")
	mapping := measureMapping(t, display, runner, window, leased, ctx, lease, caps.InstanceID, geometry.GeometryGeneration, prefix)

	// Measured mapping verification and native click on the expected element.
	verifyTargetPointerMapping(t, display, runner, leased, ctx, lease, caps.InstanceID,
		geometry.GeometryGeneration, mapping, "button", "d07b-move-button")
	executeBrowserCommand(t, ctx, leased, api.Command{Action: api.ActionClick}, "d07b-click-button", lease, caps.InstanceID)
	checkOutcomeLookup(t, ctx, leased, "d07b-click-button", lease, caps.InstanceID)
	state := waitBrowserState(t, runner, "button click", func(state browserState) bool {
		return state.ButtonCount == 1
	})
	if state.OtherButtonCount != 0 || state.WrongClickCount != 0 {
		t.Fatalf("click target counter mismatch: %+v", state)
	}

	// Focus input via native click, observe focus guard, type printable ASCII.
	inputX, inputY := mapping.centerOf(t, runner, "input")
	inputRootX, inputRootY := mapping.cssToRoot(inputX, inputY)
	executeBrowserCommand(t, ctx, leased, api.NewMoveCommand(inputRootX, inputRootY, geometry.GeometryGeneration), "d07b-move-input", lease, caps.InstanceID)
	executeBrowserCommand(t, ctx, leased, api.Command{Action: api.ActionClick}, "d07b-click-input", lease, caps.InstanceID)
	waitBrowserState(t, runner, "input focus", func(state browserState) bool { return state.ActiveID == "input" })
	focusObs, err := leased.Focus(ctx)
	if err != nil {
		t.Fatalf("Focus before typing: %v", err)
	}
	if focusObs.FocusState != api.FocusStateKnown || focusObs.FocusToken == nil || len(*focusObs.FocusToken) != 64 {
		t.Fatalf("focus observation = %+v", focusObs)
	}
	focusToken := *focusObs.FocusToken
	const typedText = "rbee 07 Ascii!"
	guardedType := api.Command{Action: api.ActionType, Value: typedText}
	guardedType.SetExpectedFocus(focusToken)
	executeBrowserCommand(t, ctx, leased, guardedType, "d07b-type", lease, caps.InstanceID)
	checkOutcomeLookup(t, ctx, leased, "d07b-type", lease, caps.InstanceID)
	state = waitBrowserState(t, runner, "typed input", func(state browserState) bool {
		return state.InputValue == typedText
	})
	if state.OtherValue != "" || state.ButtonCount != 1 || state.OtherButtonCount != 0 || state.WrongClickCount != 0 ||
		state.KeyDown <= 0 || state.KeyUp <= 0 || state.InputEvents <= 0 {
		t.Fatalf("typed DOM/event state mismatch: %+v", state)
	}
	typedState := state

	// Native wheel scroll on vertical then horizontal scrollable fixtures.
	vx, vy := mapping.centerOf(t, runner, "vscroll")
	vrX, vrY := mapping.cssToRoot(vx, vy)
	executeBrowserCommand(t, ctx, leased, api.NewMoveCommand(vrX, vrY, geometry.GeometryGeneration), "d07b-move-vscroll", lease, caps.InstanceID)
	executeBrowserCommand(t, ctx, leased, api.NewScrollCommand(0, 2), "d07b-scroll-v", lease, caps.InstanceID)
	afterV := waitScrollStable(t, runner, "vertical", func(state browserState) bool {
		return state.VScrollTop > 0
	})
	pxV, pyV := queryPointerRoot(t, display)
	if pxV != vrX || pyV != vrY {
		t.Fatalf("vertical scroll moved pointer %d,%d -> %d,%d", vrX, vrY, pxV, pyV)
	}
	if afterV.HScrollLeft != 0 || afterV.WheelEvents == 0 {
		t.Fatalf("vertical scroll affected horizontal/no wheel events: %+v", afterV)
	}
	hx, hy := mapping.centerOf(t, runner, "hscroll")
	hrX, hrY := mapping.cssToRoot(hx, hy)
	executeBrowserCommand(t, ctx, leased, api.NewMoveCommand(hrX, hrY, geometry.GeometryGeneration), "d07b-move-hscroll", lease, caps.InstanceID)
	executeBrowserCommand(t, ctx, leased, api.NewScrollCommand(2, 0), "d07b-scroll-h", lease, caps.InstanceID)
	checkOutcomeLookup(t, ctx, leased, "d07b-scroll-h", lease, caps.InstanceID)
	afterH := waitScrollStable(t, runner, "horizontal", func(state browserState) bool {
		return state.HScrollLeft > 0
	})
	pxH, pyH := queryPointerRoot(t, display)
	if pxH != hrX || pyH != hrY {
		t.Fatalf("horizontal scroll moved pointer %d,%d -> %d,%d", hrX, hrY, pxH, pyH)
	}
	if afterH.VScrollTop != afterV.VScrollTop || afterH.WheelEvents <= afterV.WheelEvents {
		t.Fatalf("horizontal scroll changed vertical or lacked wheel event: before=%+v after=%+v", afterV, afterH)
	}

	// Move/resize variation: re-measure mapping and verify target pointer hit
	// and click after geometry change.
	geom = moveResizeWindow(t, display, window, 60, 50, 680, 480)
	mapping = measureMapping(t, display, runner, window, leased, ctx, lease, caps.InstanceID, geometry.GeometryGeneration, prefix+"-resized")
	if mapping.Geometry.Width != geom.Width || mapping.Geometry.Height != geom.Height {
		t.Fatalf("mapping geometry staleness: %+v vs %+v", mapping.Geometry, geom)
	}
	verifyTargetPointerMapping(t, display, runner, leased, ctx, lease, caps.InstanceID,
		geometry.GeometryGeneration, mapping, "button", "d07b-move-button-resized")
	executeBrowserCommand(t, ctx, leased, api.Command{Action: api.ActionClick}, "d07b-click-button-resized", lease, caps.InstanceID)
	checkOutcomeLookup(t, ctx, leased, "d07b-click-button-resized", lease, caps.InstanceID)
	state = waitBrowserState(t, runner, "button click after resize", func(state browserState) bool {
		return state.ButtonCount == 2
	})
	if state.OtherButtonCount != 0 || state.WrongClickCount != 0 || state.InputValue != typedText {
		t.Fatalf("resize click mutated wrong state: %+v", state)
	}

	// Change X11 input focus to a second owned lab window; guarded type with
	// the old focus token must fail before input and leave DOM unchanged.
	var rootConn *xgb.Conn
	var labWindow xproto.Window
	writeDisplayEnv(display, func() {
		conn, err := xgb.NewConn()
		if err != nil {
			t.Fatalf("lab focus X connection: %v", err)
		}
		setup := xproto.Setup(conn)
		if setup == nil {
			conn.Close()
			t.Fatal("lab focus X setup unavailable")
		}
		root := setup.Roots[0].Root
		screen := setup.DefaultScreen(conn)
		windowID, err := xproto.NewWindowId(conn)
		if err != nil {
			conn.Close()
			t.Fatalf("new lab window id: %v", err)
		}
		if err := xproto.CreateWindowChecked(conn, screen.RootDepth, windowID, root,
			520, 430, 160, 110, 0, xproto.WindowClassInputOutput, screen.RootVisual, 0, []uint32{}).Check(); err != nil {
			conn.Close()
			t.Fatalf("create lab focus window: %v", err)
		}
		if err := xproto.MapWindowChecked(conn, windowID).Check(); err != nil {
			conn.Close()
			t.Fatalf("map lab focus window: %v", err)
		}
		if _, err := xproto.GetGeometry(conn, xproto.Drawable(windowID)).Reply(); err != nil {
			conn.Close()
			t.Fatalf("lab focus window round trip: %v", err)
		}
		rootConn = conn
		labWindow = windowID
	})
	t.Cleanup(func() {
		if rootConn != nil {
			rootConn.Close()
		}
	})
	if err := xproto.SetInputFocusChecked(rootConn, xproto.InputFocusParent, labWindow, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatalf("focus lab window: %v", err)
	}
	focusReply, err := xproto.GetInputFocus(rootConn).Reply()
	if err != nil || focusReply == nil || focusReply.Focus != labWindow {
		t.Fatalf("lab window focus reply=%+v err=%v", focusReply, err)
	}
	staleType := api.Command{Action: api.ActionType, Value: "stale"}
	staleType.SetExpectedFocus(focusToken)
	if _, err := leased.ExecuteV2WithRequestID(ctx, staleType, "d07b-stale-focus"); !isBrowserAPIError(err, 409, api.ErrorStaleFocus) {
		t.Fatalf("stale guarded type error = %v, want 409 stale_focus", err)
	}
	time.Sleep(120 * time.Millisecond)
	staleState := browserStateOf(t, runner)
	if staleState.InputValue != typedText || staleState.OtherValue != "" ||
		staleState.KeyDown != typedState.KeyDown || staleState.InputEvents != typedState.InputEvents ||
		staleState.ButtonCount != 2 || staleState.WrongClickCount != 0 {
		t.Fatalf("stale focus rejection mutated DOM: %+v (typed=%+v)", staleState, typedState)
	}
	if err := xproto.DestroyWindowChecked(rootConn, labWindow).Check(); err != nil {
		t.Fatalf("destroy second owned lab window: %v", err)
	}
	if err := xproto.SetInputFocusChecked(rootConn, xproto.InputFocusParent, xproto.Window(window), xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatalf("restore browser window focus: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	// Same request ID replay returns the same outcome and does not duplicate
	// DOM effects.
	replayCommand := api.Command{Action: api.ActionClick}
	// Ensure pointer is over the button target again for replay click.
	verifyTargetPointerMapping(t, display, runner, leased, ctx, lease, caps.InstanceID,
		geometry.GeometryGeneration, mapping, "button", "d07b-move-replay")
	beforeReplay := browserStateOf(t, runner)
	firstResult := executeBrowserCommand(t, ctx, leased, replayCommand, "d07b-replay", lease, caps.InstanceID)
	state = waitBrowserState(t, runner, "replay initial click", func(state browserState) bool {
		return state.ButtonCount == beforeReplay.ButtonCount+1
	})
	secondResult, err := leased.ExecuteV2WithRequestID(ctx, replayCommand, "d07b-replay")
	if err != nil {
		t.Fatalf("replay ExecuteV2: %v", err)
	}
	if secondResult.Outcome == nil || firstResult.Outcome == nil || *secondResult.Outcome != *firstResult.Outcome {
		t.Fatalf("replay outcome mismatch first=%+v second=%+v", firstResult.Outcome, secondResult.Outcome)
	}
	time.Sleep(120 * time.Millisecond)
	afterReplayState := browserStateOf(t, runner)
	if afterReplayState.ButtonCount != state.ButtonCount || afterReplayState.OtherButtonCount != 0 ||
		afterReplayState.WrongClickCount != 0 || afterReplayState.InputValue != typedText {
		t.Fatalf("replay duplicated or mutated DOM: before=%+v after=%+v", state, afterReplayState)
	}

	// Safe release then denial with no DOM effect.
	released, err := leased.ReleaseLease(ctx, lease.LeaseID)
	if err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if released.LeaseID != lease.LeaseID || released.State != "released" ||
		released.InstanceID != lease.InstanceID || released.Generation != lease.Generation {
		t.Fatalf("released lease = %+v", released)
	}
	beforeReleaseDenial := browserStateOf(t, runner)
	if _, err := leased.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d07b-after-release"); !isBrowserAPIError(err, 409, api.ErrorLeaseRequired) {
		t.Fatalf("post-release command error = %v, want 409 lease_required", err)
	}
	time.Sleep(120 * time.Millisecond)
	afterReleaseDenial := browserStateOf(t, runner)
	if afterReleaseDenial.ButtonCount != beforeReleaseDenial.ButtonCount ||
		afterReleaseDenial.WrongClickCount != beforeReleaseDenial.WrongClickCount ||
		afterReleaseDenial.InputValue != beforeReleaseDenial.InputValue {
		t.Fatalf("post-release denial mutated DOM: before=%+v after=%+v", beforeReleaseDenial, afterReleaseDenial)
	}

	// Restart invalidates prior instance identity, lease and focus token; denied
	// requests make no DOM changes and the new instance still receives input.
	if code := server.stopGraceful(t, 10*time.Second); code != 0 {
		t.Fatalf("owned RBee graceful exit code = %d, want 0", code)
	}
	server2 := startLabServer(t, bins, gen, display, lockDir)
	server2.waitReady(t, 10*time.Second)
	base2 := gen.client(t, "engine")
	caps2, err := base2.Capabilities(ctx)
	if err != nil {
		t.Fatalf("restarted capabilities: %v", err)
	}
	if caps2.InstanceID == caps.InstanceID || caps2.InstanceID == "" {
		t.Fatalf("restart did not rotate instance identity: old=%q new=%q", caps.InstanceID, caps2.InstanceID)
	}
	oldLeaseClient, err := base2.WithLease(lease.LeaseID)
	if err != nil {
		t.Fatalf("bind old lease id: %v", err)
	}
	beforeRestartDenials := browserStateOf(t, runner)
	if _, err := oldLeaseClient.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d07b-old-lease-after-restart"); !isBrowserAPIError(err, 409, api.ErrorLeaseRequired) {
		t.Fatalf("old lease after restart error = %v, want 409 lease_required", err)
	}
	lease2, err := base2.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("post-restart AcquireLease: %v", err)
	}
	leased2, err := base2.WithLeaseBinding(lease2)
	if err != nil {
		t.Fatalf("post-restart WithLeaseBinding: %v", err)
	}
	oldFocusType := api.Command{Action: api.ActionType, Value: "old"}
	oldFocusType.SetExpectedFocus(focusToken)
	if _, err := leased2.ExecuteV2WithRequestID(ctx, oldFocusType, "d07b-old-focus-after-restart"); !isBrowserAPIError(err, 409, api.ErrorStaleFocus) {
		t.Fatalf("old focus token after restart error = %v, want 409 stale_focus", err)
	}
	time.Sleep(120 * time.Millisecond)
	afterRestartDenials := browserStateOf(t, runner)
	if afterRestartDenials.ButtonCount != beforeRestartDenials.ButtonCount ||
		afterRestartDenials.WrongClickCount != beforeRestartDenials.WrongClickCount ||
		afterRestartDenials.InputValue != beforeRestartDenials.InputValue ||
		afterRestartDenials.OtherValue != beforeRestartDenials.OtherValue {
		t.Fatalf("restart-stale denials mutated DOM: before=%+v after=%+v", beforeRestartDenials, afterRestartDenials)
	}
	geometry2, err := leased2.Geometry(ctx)
	if err != nil {
		t.Fatalf("post-restart geometry: %v", err)
	}
	mapping = measureMapping(t, display, runner, window, leased2, ctx, lease2, caps2.InstanceID, geometry2.GeometryGeneration, prefix+"-restart")
	verifyTargetPointerMapping(t, display, runner, leased2, ctx, lease2, caps2.InstanceID,
		geometry2.GeometryGeneration, mapping, "button", "d07b-move-post-restart")
	executeBrowserCommand(t, ctx, leased2, api.Command{Action: api.ActionClick}, "d07b-click-post-restart", lease2, caps2.InstanceID)
	checkOutcomeLookup(t, ctx, leased2, "d07b-click-post-restart", lease2, caps2.InstanceID)
	waitBrowserState(t, runner, "post-restart button click", func(state browserState) bool {
		return state.ButtonCount == beforeRestartDenials.ButtonCount+1
	})
	if _, err := leased2.ReleaseLease(ctx, lease2.LeaseID); err != nil {
		t.Fatalf("post-restart ReleaseLease: %v", err)
	}
	if code := server2.stopGraceful(t, 10*time.Second); code != 0 {
		t.Fatalf("restarted owned RBee graceful exit code = %d, want 0", code)
	}

	// Fixture document makes no management or external transport calls; the
	// idempotent probe from outside the page (same browser network namespace)
	// verifies management port denial and credential mount isolation.
	finalState := browserStateOf(t, runner)
	if len(finalState.CSPViolations) != 0 {
		t.Fatalf("fixture page CSP violations = %+v", finalState.CSPViolations)
	}
	if finalState.PageScrollX != 0 || finalState.PageScrollY != 0 {
		t.Fatalf("fixture page unexpectedly scrolled: %+v", finalState)
	}
	separation := runner.command(t, map[string]any{
		"cmd":            "separation",
		"secretPaths":    secretPaths,
		"managementPort": port,
		"envKeys":        browserLabSanctionedEnvKeys,
		"envMarkerName":  browserLabEnvMarkerName,
	}, 10*time.Second)
	if separation.ManagementReach {
		t.Fatal("final separation check reached management port")
	}
	for _, path := range secretPaths {
		if separation.SecretAccessible[path] {
			t.Fatalf("final separation check accessed host credential path %s", path)
		}
	}
	if !separation.RunnerEnvironmentExact || separation.RunnerEnvironmentMarkerPresent ||
		!separation.ChildEnvironmentReadable || separation.ChildEnvironmentMarkerPresent {
		t.Fatalf("browser separation environment marker/allowlist regression (runnerExact=%v runnerMarker=%v childReadable=%v childMarker=%v)",
			separation.RunnerEnvironmentExact, separation.RunnerEnvironmentMarkerPresent,
			separation.ChildEnvironmentReadable, separation.ChildEnvironmentMarkerPresent)
	}
	for _, req := range separation.Requests {
		switch req.Path {
		case "/fixture.html", "/fixture.css", "/fixture.js", "/favicon.ico":
			if req.Method != "GET" && req.Method != "HEAD" {
				t.Fatalf("fixture server received unexpected method: %+v", req)
			}
		default:
			t.Fatalf("fixture server received unexpected path (potential external/management request): %+v", req)
		}
	}
	runner.command(t, map[string]any{"cmd": "close"}, 10*time.Second)
	runner.Close()

	// RBee server log redaction across both owned lifecycle instances.
	for _, srv := range []*labServer{server, server2} {
		logText := srv.logText(t)
		assertNoSecretsInText(t, "browser scenario RBee log", logText, gen.secretStrings(t))
		if strings.Contains(logText, typedText) {
			t.Fatalf("RBee log leaked typed fixture text")
		}
		if strings.Contains(logText, envMarkerValue) {
			t.Fatal("RBee log leaked synthetic environment marker value")
		}
	}

	report := map[string]any{
		"browser":                  browser,
		"scale_variant":            scaleName,
		"requested_scale":          scale,
		"user_agent":               initResponse.UserAgent,
		"browser_args":             initResponse.BrowserArgs,
		"browser_version":          commandVersion(t, browser),
		"page_url":                 initResponse.PageURL,
		"fixture_url":              initResponse.FixtureURL,
		"dpr":                      mapping.Scale,
		"observed_pointer_scale":   mapping.ObservedScale,
		"x11_geometry":             mapping.Geometry,
		"inner_width":              mapping.Metrics.InnerWidth,
		"inner_height":             mapping.Metrics.InnerHeight,
		"chrome_top_px":            mapping.ChromeTop,
		"chrome_left_px":           mapping.ChromeLeft,
		"expected_top_px":          mapping.ExpectedTop,
		"typed_text":               typedText,
		"resized_geometry":         geom,
		"final_state":              finalState,
		"management_reachable":     false,
		"separation_requests":      separation.Requests,
		"zoom_limitation":          "page zoom via browser UI shortcuts is not exercised because RBee keyTap intentionally excludes modifier chords; display scaling DPI and window position/size variations are measured and verified",
		"runner_env_exact":         initResponse.RunnerEnvironmentExact,
		"runner_env_marker_absent": !initResponse.RunnerEnvironmentMarkerPresent,
		"child_env_exact":          initResponse.ChildEnvironmentExact,
		"child_env_marker_absent":  !initResponse.ChildEnvironmentMarkerPresent,
	}
	if evidenceDir := os.Getenv("RBEE_BROWSER_LAB_EVIDENCE_DIR"); evidenceDir != "" {
		if err := os.MkdirAll(evidenceDir, 0o700); err != nil {
			t.Fatalf("create browser evidence dir: %v", err)
		}
		fileName := fmt.Sprintf("browser-%s-%s.json", browser, scaleName)
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatalf("marshal browser report: %v", err)
		}
		if bytes.Contains(data, []byte(envMarkerValue)) {
			t.Fatal("browser report leaked synthetic environment marker value")
		}
		if err := os.WriteFile(filepath.Join(evidenceDir, fileName), append(data, '\n'), 0o600); err != nil {
			t.Fatalf("write browser report: %v", err)
		}
	}
	t.Logf("browser=%s variant=%s userAgent=%q dpr=%v geometry=%+v resized=%+v scroll_v=%v scroll_h=%v final_buttons=%d",
		browser, scaleName, initResponse.UserAgent, mapping.Scale, mapping.Geometry, geom,
		afterV.VScrollTop, afterH.HScrollLeft, finalState.ButtonCount)
}

func commandVersion(t *testing.T, browser string) string {
	t.Helper()
	path := map[string]string{"chromium": "/usr/bin/chromium", "firefox": "/usr/bin/firefox"}[browser]
	output, err := exec.Command(path, "--version").CombinedOutput()
	if err != nil {
		return fmt.Sprintf("unavailable: %v", err)
	}
	return strings.TrimSpace(string(output))
}

func browserExecutableAvailable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().Perm()&0o111 != 0
}

func TestD08BrowserExecutableAvailability(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-browser")
	if browserExecutableAvailable(missing) {
		t.Fatal("missing browser path reported available")
	}
	nonExecutable := filepath.Join(t.TempDir(), "non-executable-browser")
	if err := os.WriteFile(nonExecutable, []byte("fixture"), 0o600); err != nil {
		t.Fatalf("write non-executable browser fixture: %v", err)
	}
	if browserExecutableAvailable(nonExecutable) {
		t.Fatal("non-executable browser path reported available")
	}
	executable := filepath.Join(t.TempDir(), "executable-browser")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatalf("write executable browser fixture: %v", err)
	}
	if !browserExecutableAvailable(executable) {
		t.Fatal("executable browser fixture reported unavailable")
	}
}

func TestD07LocalBrowserNativeInputFixture(t *testing.T) {
	if os.Getenv("RBEE_BROWSER_LAB_TEST") != "1" {
		t.Skip("set RBEE_BROWSER_LAB_TEST=1 for opt-in local browser native-input fixture qualification")
	}
	for _, tool := range []string{"bwrap", "node", "xdotool", "Xvfb", "openssl", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("BLOCKED: %s is required for local browser lab: %v", tool, err)
		}
	}
	bins := buildLabBinaries(t)
	for _, browser := range []string{"chromium", "firefox"} {
		browser := browser
		t.Run(browser, func(t *testing.T) {
			path := map[string]string{"chromium": "/usr/bin/chromium", "firefox": "/usr/bin/firefox"}[browser]
			if !browserExecutableAvailable(path) {
				t.Run("default_display_scale", func(t *testing.T) {
					t.Skipf("BLOCKED: requested browser %s is unavailable at %s", browser, path)
				})
				t.Run("display_scale_1.25", func(t *testing.T) {
					t.Skipf("BLOCKED: requested browser %s is unavailable at %s", browser, path)
				})
				return
			}
			t.Run("default_display_scale", func(t *testing.T) {
				runBrowserScenario(t, browser, "default", 0, bins)
			})
			t.Run("display_scale_1.25", func(t *testing.T) {
				runBrowserScenario(t, browser, "scale1.25", 1.25, bins)
			})
		})
	}
}
