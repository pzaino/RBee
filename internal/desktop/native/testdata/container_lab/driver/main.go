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

// Opt-in lab-only container driver for the D07 container-native authenticated
// Xvfb smoke. It is a test fixture, not a shipping RBee component. It creates
// ephemeral local_token material inside a private tmpfs, starts Xvfb with a
// private Xauthority and owner-only socket, launches the exact runtime RBee
// helper/binary, drives the authenticated v2 SDK while capturing real X11
// input events, and verifies shutdown and cleanup. Raw tokens are never placed
// in argv, environment, URLs, logs or the report.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pzaino/RBee/pkg/api"
	"github.com/pzaino/RBee/pkg/client"

	"github.com/robotn/xgb"
	"github.com/robotn/xgb/xproto"
)

const (
	labDisplay    = ":99"
	labPort       = 38123
	labDesktopID  = "vdi-d07-container"
	labBaseURL    = "http://127.0.0.1:38123"
	labTypedText  = "rbee-07 Ascii!"
	labWindowAX   = 80
	labWindowAY   = 60
	labWindowAWin = 500
	labWindowAHei = 360
	labWindowBX   = 500
	labWindowBY   = 360
	labWindowBWin = 220
	labWindowBHei = 180
)

type labReport struct {
	OK           bool              `json:"ok"`
	Error        string            `json:"error,omitempty"`
	Checks       []string          `json:"checks"`
	EventCounts  map[string]int    `json:"event_counts,omitempty"`
	FailureStage string            `json:"failure_stage,omitempty"`
	Extra        map[string]string `json:"extra,omitempty"`
}

type managedProc struct {
	name   string
	cmd    *exec.Cmd
	waitCh chan error
	mu     sync.Mutex
	waited bool
	exited bool
	err    error
}

func startManaged(name string, cmd *exec.Cmd) (*managedProc, error) {
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	p := &managedProc{name: name, cmd: cmd, waitCh: make(chan error, 1)}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.exited = true
		p.err = err
		p.mu.Unlock()
		p.waitCh <- err
	}()
	return p, nil
}

func (p *managedProc) alive() bool {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.exited
}

func (p *managedProc) wait(timeout time.Duration) (error, bool) {
	if p == nil {
		return errors.New("nil process"), true
	}
	p.mu.Lock()
	if p.waited {
		err := p.err
		p.mu.Unlock()
		return err, true
	}
	p.mu.Unlock()
	select {
	case err := <-p.waitCh:
		p.mu.Lock()
		p.waited = true
		p.err = err
		p.mu.Unlock()
		return err, true
	case <-time.After(timeout):
		return nil, false
	}
}

func (p *managedProc) stop(signal syscall.Signal, timeout time.Duration) error {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	if p.alive() {
		_ = p.cmd.Process.Signal(signal)
	}
	err, done := p.wait(timeout)
	if !done {
		_ = p.cmd.Process.Signal(syscall.SIGKILL)
		err, done = p.wait(time.Second)
		if !done {
			return fmt.Errorf("%s did not exit after kill", p.name)
		}
	}
	return err
}

type labState struct {
	workBase   string
	sessionDir string
	authPath   string
	configPath string
	credPath   string
	lockDir    string
	xvfbLog    string
	rbeeLog    string
	xvfb       *managedProc
	rbee       *managedProc
	connA      *xgb.Conn
	connB      *xgb.Conn
	connAdmin  *xgb.Conn
	root       xproto.Window
	winA       xproto.Window
	winB       xproto.Window
	recA       *eventRecorder
	recB       *eventRecorder
	keys       *keyboardMap
	cleanupLog bool
	engineTok  string
	metricsTok string
}

func main() {
	base := os.Getenv("RBEE_LAB_WORK_DIR")
	if base == "" {
		base = "/run/rbee-lab"
	}
	report := &labReport{Checks: []string{}, Extra: map[string]string{}}
	state := &labState{workBase: base}
	err := state.run(report)
	if err != nil {
		report.OK = false
		report.Error = err.Error()
		state.printDebugLogs()
	} else {
		report.OK = true
	}
	state.cleanup()
	payload, _ := json.Marshal(report)
	fmt.Printf("RBEE_D07_CONTAINER_LAB_REPORT=%s\n", payload)
	if err != nil {
		os.Exit(1)
	}
}

func (s *labState) check(report *labReport, name string, ok bool, detail string) error {
	if !ok {
		return fmt.Errorf("%s failed: %s", name, detail)
	}
	report.Checks = append(report.Checks, name)
	return nil
}

func (s *labState) printDebugLogs() {
	tokens := []string{s.engineTok, s.metricsTok}
	for name, path := range map[string]string{"xvfb": s.xvfbLog, "rbee": s.rbeeLog} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		text := string(data)
		for _, token := range tokens {
			if token != "" {
				text = strings.ReplaceAll(text, token, "[REDACTED]")
			}
		}
		if len(text) > 2048 {
			text = text[len(text)-2048:]
		}
		fmt.Fprintf(os.Stderr, "--- %s log tail ---\n%s\n", name, text)
	}
}

func (s *labState) run(report *labReport) error {
	if err := s.prepareFiles(report); err != nil {
		return err
	}
	if err := s.startXvfb(report); err != nil {
		return err
	}
	if err := s.openX11(report); err != nil {
		return err
	}
	if err := s.startRBee(report); err != nil {
		return err
	}
	if err := s.runQualification(report); err != nil {
		return err
	}
	if err := s.stopRBeeGracefully(report); err != nil {
		return err
	}
	s.closeX11()
	if err := s.stopXvfb(report); err != nil {
		return err
	}
	if err := s.checkLogRedaction(report); err != nil {
		return err
	}
	s.cleanup()
	return nil
}

func (s *labState) prepareFiles(report *labReport) error {
	if err := os.MkdirAll(s.workBase, 0o700); err != nil {
		return fmt.Errorf("create lab work base: %w", err)
	}
	s.sessionDir = filepath.Join(s.workBase, "session-"+strconv.Itoa(os.Getpid()))
	if err := os.MkdirAll(s.sessionDir, 0o700); err != nil {
		return fmt.Errorf("create session dir: %w", err)
	}
	if err := os.Chmod(s.sessionDir, 0o700); err != nil {
		return fmt.Errorf("chmod session dir: %w", err)
	}
	s.authPath = filepath.Join(s.sessionDir, "Xauthority")
	s.configPath = filepath.Join(s.sessionDir, "config.json")
	s.credPath = filepath.Join(s.sessionDir, "credentials.json")
	s.lockDir = filepath.Join(s.sessionDir, "locks")
	s.xvfbLog = filepath.Join(s.sessionDir, "xvfb.log")
	s.rbeeLog = filepath.Join(s.sessionDir, "rbee.log")
	if err := os.MkdirAll(s.lockDir, 0o700); err != nil {
		return fmt.Errorf("create lock dir: %w", err)
	}
	if err := os.Chmod(s.lockDir, 0o700); err != nil {
		return fmt.Errorf("chmod lock dir: %w", err)
	}
	if err := writeXAuthority(s.authPath, "99"); err != nil {
		return err
	}

	engineTok, engineDigest, err := newLabToken()
	if err != nil {
		return err
	}
	metricsTok, metricsDigest, err := newLabToken()
	if err != nil {
		return err
	}
	s.engineTok = engineTok
	s.metricsTok = metricsTok
	credentials := map[string]any{
		"version": 1,
		"principals": []map[string]any{
			{
				"id":           "lab-engine",
				"token_sha256": engineDigest,
				"desktops":     []string{labDesktopID},
				"scopes":       []string{"desktop.read", "lease.manage", "input.mouse", "input.keyboard"},
			},
			{
				"id":           "lab-metrics",
				"token_sha256": metricsDigest,
				"desktops":     []string{labDesktopID},
				"scopes":       []string{"metrics.read"},
			},
		},
		"certificates": []any{},
	}
	credBytes, err := json.Marshal(credentials)
	if err != nil {
		return err
	}
	if err := os.WriteFile(s.credPath, append(credBytes, '\n'), 0o600); err != nil {
		return fmt.Errorf("write credentials: %w", err)
	}
	if err := os.Chmod(s.credPath, 0o600); err != nil {
		return err
	}
	cfg := map[string]any{
		"server": map[string]any{
			"host":            "127.0.0.1",
			"port":            labPort,
			"allow_remote":    false,
			"max_connections": 16,
		},
		"security": map[string]any{
			"mode":             "local_token",
			"credentials_file": s.credPath,
		},
		"desktop": map[string]any{
			"id":             labDesktopID,
			"probe_interval": "1s",
		},
		"api": map[string]any{
			"enable_v1": false,
		},
		"observability": map[string]any{
			"enable_metrics": true,
		},
		"logging": map[string]any{
			"level":  "debug",
			"format": "json",
		},
	}
	cfgBytes, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(s.configPath, append(cfgBytes, '\n'), 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := os.Chmod(s.configPath, 0o600); err != nil {
		return err
	}
	for label, path := range map[string]string{"Xauthority": s.authPath, "credentials": s.credPath, "config": s.configPath} {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			return fmt.Errorf("%s file must be regular owner-only", label)
		}
	}
	return s.check(report, "ephemeral_private_material", true, "")
}

func newLabToken() (string, string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	token := hex.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	return token, hex.EncodeToString(sum[:]), nil
}

func writeXAuthority(path, number string) error {
	cookie := make([]byte, 16)
	if _, err := rand.Read(cookie); err != nil {
		return fmt.Errorf("generate Xauthority cookie: %w", err)
	}
	var buf bytes.Buffer
	writeU16 := func(v uint16) { _ = binary.Write(&buf, binary.BigEndian, v) }
	writeBytes := func(v []byte) {
		writeU16(uint16(len(v)))
		buf.Write(v)
	}
	writeU16(0xFFFF)
	writeBytes(nil)
	writeBytes([]byte(number))
	writeBytes([]byte("MIT-MAGIC-COOKIE-1"))
	writeBytes(cookie)
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		return fmt.Errorf("write Xauthority: %w", err)
	}
	return os.Chmod(path, 0o600)
}

func (s *labState) startXvfb(report *labReport) error {
	if err := os.Remove("/tmp/.X11-unix/X99"); err == nil {
		return errors.New("unexpected pre-existing owned display socket")
	}
	if err := os.MkdirAll("/tmp/.X11-unix", 0o777); err != nil {
		return fmt.Errorf("create isolated X11 socket directory: %w", err)
	}
	if err := os.Chmod("/tmp/.X11-unix", 0o777); err != nil {
		return fmt.Errorf("chmod isolated X11 socket directory: %w", err)
	}
	logFile, err := os.OpenFile(s.xvfbLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open Xvfb log: %w", err)
	}
	cmd := exec.Command("/usr/bin/Xvfb", labDisplay, "-screen", "0", "800x600x24", "-noreset", "-nolisten", "tcp", "-auth", s.authPath)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + s.sessionDir}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	proc, err := startManaged("Xvfb", cmd)
	_ = logFile.Close()
	if err != nil {
		return err
	}
	s.xvfb = proc
	socket := "/tmp/.X11-unix/X99"
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, statErr := os.Lstat(socket)
		if statErr == nil && info.Mode()&os.ModeSocket != 0 {
			break
		}
		if !proc.alive() {
			return fmt.Errorf("owned Xvfb exited before socket appeared")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("owned Xvfb socket did not appear")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		return fmt.Errorf("harden owned Xvfb socket: %w", err)
	}
	info, err := os.Lstat(socket)
	if err != nil {
		return err
	}
	if info.Mode().Perm() != 0o600 {
		return fmt.Errorf("owned Xvfb socket mode = %o, want 600", info.Mode().Perm())
	}
	if owner, ok := fileOwner(info); !ok || owner != os.Geteuid() {
		return fmt.Errorf("owned Xvfb socket owner mismatch")
	}
	time.Sleep(150 * time.Millisecond)
	if !proc.alive() {
		return fmt.Errorf("owned Xvfb exited after startup")
	}
	if listening, err := portListening(6099); err != nil || listening {
		return fmt.Errorf("X11 TCP listener state err=%v listening=%v, want disabled", err, listening)
	}
	if err := s.check(report, "owned_xvfb_nolisten_tcp_private_socket", true, ""); err != nil {
		return err
	}
	return nil
}

func fileOwner(info os.FileInfo) (int, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, false
	}
	return int(stat.Uid), true
}

func portListening(port int) (bool, error) {
	hexPort := fmt.Sprintf(":%04X", port)
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		for _, line := range strings.Split(string(data), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			if strings.HasSuffix(fields[1], hexPort) && fields[3] == "0A" {
				return true, nil
			}
		}
	}
	return false, nil
}

func listeningOnLoopback(port int) (bool, error) {
	hexPort := fmt.Sprintf(":%04X", port)
	data, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(data), "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if strings.HasSuffix(fields[1], hexPort) && fields[3] == "0A" {
			local := fields[1]
			if local == "0100007F"+hexPort {
				return true, nil
			}
			return false, fmt.Errorf("management listener bound unexpected address %s", local)
		}
	}
	return false, nil
}

func (s *labState) openX11(report *labReport) error {
	if err := os.Setenv("DISPLAY", labDisplay); err != nil {
		return err
	}
	if err := os.Setenv("XAUTHORITY", s.authPath); err != nil {
		return err
	}
	open := func(name string) (*xgb.Conn, *xproto.SetupInfo, error) {
		conn, err := xgb.NewConn()
		if err != nil {
			return nil, nil, fmt.Errorf("%s X connection: %w", name, err)
		}
		setup := xproto.Setup(conn)
		if setup == nil || len(setup.Roots) != 1 {
			conn.Close()
			return nil, nil, fmt.Errorf("%s X setup has no single root", name)
		}
		return conn, setup, nil
	}
	var err error
	s.connA, _, err = open("receiver A")
	if err != nil {
		return err
	}
	s.connB, _, err = open("receiver B")
	if err != nil {
		return err
	}
	s.connAdmin, _, err = open("admin")
	if err != nil {
		return err
	}
	setup := xproto.Setup(s.connAdmin)
	s.root = setup.Roots[0].Root
	s.keys, err = loadKeyboardMap(s.connAdmin, setup)
	if err != nil {
		return err
	}
	s.winA, err = createLabWindow(s.connA, setup, labWindowAX, labWindowAY, labWindowAWin, labWindowAHei)
	if err != nil {
		return err
	}
	s.winB, err = createLabWindow(s.connB, setup, labWindowBX, labWindowBY, labWindowBWin, labWindowBHei)
	if err != nil {
		return err
	}
	if err := setInputFocus(s.connAdmin, s.winA); err != nil {
		return err
	}
	s.recA = newEventRecorder(s.connA, s.winA, s.keys)
	s.recB = newEventRecorder(s.connB, s.winB, s.keys)
	time.Sleep(100 * time.Millisecond)
	if len(s.recA.snapshot().Events) != 0 || len(s.recB.snapshot().Events) != 0 {
		return errors.New("unexpected input events before command dispatch")
	}
	if err := s.check(report, "owned_x11_receiver_windows_ready", true, ""); err != nil {
		return err
	}
	return nil
}

func createLabWindow(conn *xgb.Conn, setup *xproto.SetupInfo, x, y, width, height int) (xproto.Window, error) {
	screen := setup.DefaultScreen(conn)
	window, err := xproto.NewWindowId(conn)
	if err != nil {
		return 0, fmt.Errorf("new lab window id: %w", err)
	}
	if err := xproto.CreateWindowChecked(conn, screen.RootDepth, window, screen.Root,
		int16(x), int16(y), uint16(width), uint16(height), 0,
		xproto.WindowClassInputOutput, screen.RootVisual, 0, []uint32{}).Check(); err != nil {
		return 0, fmt.Errorf("create lab window: %w", err)
	}
	mask := uint32(xproto.EventMaskKeyPress | xproto.EventMaskKeyRelease |
		xproto.EventMaskButtonPress | xproto.EventMaskButtonRelease)
	if err := xproto.ChangeWindowAttributesChecked(conn, window,
		xproto.CwBackPixel|xproto.CwEventMask, []uint32{0xffffff, mask}).Check(); err != nil {
		return 0, fmt.Errorf("configure lab window: %w", err)
	}
	if err := xproto.MapWindowChecked(conn, window).Check(); err != nil {
		return 0, fmt.Errorf("map lab window: %w", err)
	}
	if _, err := xproto.GetGeometry(conn, xproto.Drawable(window)).Reply(); err != nil {
		return 0, fmt.Errorf("lab window geometry: %w", err)
	}
	return window, nil
}

func setInputFocus(conn *xgb.Conn, window xproto.Window) error {
	if err := xproto.SetInputFocusChecked(conn, xproto.InputFocusParent, window, xproto.TimeCurrentTime).Check(); err != nil {
		return fmt.Errorf("set input focus: %w", err)
	}
	reply, err := xproto.GetInputFocus(conn).Reply()
	if err != nil {
		return fmt.Errorf("verify input focus: %w", err)
	}
	if reply == nil || reply.Focus != window {
		return fmt.Errorf("input focus = %#v, want %d", reply, window)
	}
	return nil
}

func (s *labState) startRBee(report *labReport) error {
	logFile, err := os.OpenFile(s.rbeeLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open rbee log: %w", err)
	}
	cmd := exec.Command("/opt/rbee/bin/rbee-deploy", "launch",
		"-binary", "/opt/rbee/bin/rbee",
		"-config", s.configPath,
		"-lock-dir", s.lockDir,
		"-display", labDisplay,
	)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + s.sessionDir,
		"DISPLAY=" + labDisplay,
		"XAUTHORITY=" + s.authPath,
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	proc, err := startManaged("rbee", cmd)
	_ = logFile.Close()
	if err != nil {
		return err
	}
	s.rbee = proc

	baseClient, err := client.New(client.Config{BaseURL: labBaseURL, BearerToken: s.engineTok, Timeout: 3 * time.Second})
	if err != nil {
		return fmt.Errorf("create readiness SDK client: %w", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := baseClient.Capabilities(ctx)
		cancel()
		if err == nil {
			break
		}
		if !proc.alive() {
			return fmt.Errorf("rbee exited before readiness: %v", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("rbee readiness timeout: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	readyStatus, readyBody, err := rawLabHTTP("/readyz", "")
	if err != nil || readyStatus != http.StatusOK {
		return fmt.Errorf("readyz status=%d err=%v body=%s", readyStatus, err, string(readyBody))
	}
	healthStatus, _, err := rawLabHTTP("/healthz", "")
	if err != nil || healthStatus != http.StatusOK {
		return fmt.Errorf("healthz status=%d err=%v", healthStatus, err)
	}
	metricsStatus, metricsBody, err := rawLabHTTP("/metrics", s.metricsTok)
	if err != nil || metricsStatus != http.StatusOK {
		return fmt.Errorf("authenticated metrics status=%d err=%v", metricsStatus, err)
	}
	if strings.Contains(string(metricsBody), s.engineTok) || strings.Contains(string(metricsBody), s.metricsTok) {
		return errors.New("metrics exposition leaked a bearer token")
	}
	if !strings.Contains(string(metricsBody), `rbee_executor_state{state="ready"} 1`) {
		return errors.New("authenticated metrics did not report ready state")
	}
	if listening, err := listeningOnLoopback(labPort); err != nil || !listening {
		return fmt.Errorf("management listener loopback check err=%v listening=%v", err, listening)
	}
	if err := s.check(report, "authenticated_sdk_ready_health_readyz_metrics", true, ""); err != nil {
		return err
	}
	return nil
}

func rawLabHTTP(path, bearer string) (int, []byte, error) {
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{
		Timeout:   3 * time.Second,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirect forbidden")
		},
	}
	req, err := http.NewRequest(http.MethodGet, labBaseURL+path, nil)
	if err != nil {
		return 0, nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (256<<10)+1))
	if err != nil {
		return 0, nil, err
	}
	if len(body) > 256<<10 {
		return 0, nil, errors.New("response body exceeds bound")
	}
	return resp.StatusCode, body, nil
}

type inputEvent struct {
	Type   string `json:"type"`
	Button uint8  `json:"button,omitempty"`
	Keysym uint32 `json:"keysym,omitempty"`
	Text   string `json:"text,omitempty"`
}

type eventSnapshot struct {
	Events []inputEvent `json:"events"`
	Err    string       `json:"err,omitempty"`
}

type eventRecorder struct {
	conn   *xgb.Conn
	window xproto.Window
	keys   *keyboardMap
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	events []inputEvent
	err    error
}

func newEventRecorder(conn *xgb.Conn, window xproto.Window, keys *keyboardMap) *eventRecorder {
	r := &eventRecorder{conn: conn, window: window, keys: keys, stop: make(chan struct{}), done: make(chan struct{})}
	go r.loop()
	return r
}

func (r *eventRecorder) loop() {
	defer close(r.done)
	for {
		select {
		case <-r.stop:
			return
		default:
		}
		event, xerr := r.conn.PollForEvent()
		if xerr != nil {
			r.mu.Lock()
			if r.err == nil {
				r.err = xerr
			}
			r.mu.Unlock()
			return
		}
		if event == nil {
			time.Sleep(time.Millisecond)
			continue
		}
		switch ev := event.(type) {
		case xproto.ButtonPressEvent:
			if ev.Event == r.window {
				r.add(inputEvent{Type: "button_press", Button: uint8(ev.Detail)})
			}
		case xproto.ButtonReleaseEvent:
			if ev.Event == r.window {
				r.add(inputEvent{Type: "button_release", Button: uint8(ev.Detail)})
			}
		case xproto.KeyPressEvent:
			if ev.Event == r.window {
				sym := r.keys.lookup(ev.Detail, ev.State&1 != 0)
				r.add(inputEvent{Type: "key_press", Keysym: uint32(sym), Text: keysymText(sym)})
			}
		case xproto.KeyReleaseEvent:
			if ev.Event == r.window {
				sym := r.keys.lookup(ev.Detail, ev.State&1 != 0)
				r.add(inputEvent{Type: "key_release", Keysym: uint32(sym), Text: keysymText(sym)})
			}
		}
	}
}

func (r *eventRecorder) add(event inputEvent) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}

func (r *eventRecorder) snapshot() eventSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := eventSnapshot{Events: append([]inputEvent(nil), r.events...)}
	if r.err != nil {
		snap.Err = r.err.Error()
	}
	return snap
}

func (r *eventRecorder) close() {
	r.once.Do(func() { close(r.stop) })
	select {
	case <-r.done:
	case <-time.After(time.Second):
	}
}

type keyboardMap struct {
	min     xproto.Keycode
	perKey  int
	keysyms []xproto.Keysym
}

func loadKeyboardMap(conn *xgb.Conn, setup *xproto.SetupInfo) (*keyboardMap, error) {
	count := int(setup.MaxKeycode-setup.MinKeycode) + 1
	reply, err := xproto.GetKeyboardMapping(conn, setup.MinKeycode, byte(count)).Reply()
	if err != nil {
		return nil, fmt.Errorf("keyboard mapping: %w", err)
	}
	if reply == nil || reply.KeysymsPerKeycode == 0 {
		return nil, errors.New("empty keyboard mapping")
	}
	return &keyboardMap{min: setup.MinKeycode, perKey: int(reply.KeysymsPerKeycode), keysyms: reply.Keysyms}, nil
}

func (k *keyboardMap) lookup(code xproto.Keycode, shift bool) xproto.Keysym {
	if k == nil || code < k.min {
		return 0
	}
	index := int(code-k.min) * k.perKey
	if shift && k.perKey > 1 {
		index++
	}
	if index < 0 || index >= len(k.keysyms) {
		return 0
	}
	return k.keysyms[index]
}

func keysymText(sym xproto.Keysym) string {
	if sym >= 0x20 && sym <= 0x7e {
		return string(rune(sym))
	}
	if sym == 0xff0d {
		return "ENTER"
	}
	return ""
}

func (s *labState) runQualification(report *labReport) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	baseClient, err := client.New(client.Config{BaseURL: labBaseURL, BearerToken: s.engineTok, Timeout: 5 * time.Second})
	if err != nil {
		return err
	}
	caps, err := baseClient.Capabilities(ctx)
	if err != nil {
		return fmt.Errorf("capabilities: %w", err)
	}
	if err := s.check(report, "sdk_capabilities", caps.DesktopID == labDesktopID && caps.InstanceID != "" &&
		len(caps.APIVersions) == 1 && caps.APIVersions[0] == "v2" && caps.LeaseManagement &&
		caps.Idempotency && caps.TargetedClick && caps.LiveGeometry &&
		caps.ScrollUnit == api.ScrollUnitWheelDetent && caps.MaxScrollMagnitude == 10 &&
		caps.FocusObservation && caps.FocusGuard, fmt.Sprintf("caps=%+v", caps)); err != nil {
		return err
	}

	// Unauthorised and missing-credential management requests must not reach
	// native input; metrics unauthorised responses must not expose data.
	badClient, err := client.New(client.Config{BaseURL: labBaseURL, BearerToken: strings.Repeat("z", 48), Timeout: 3 * time.Second})
	if err != nil {
		return err
	}
	badStatus, badBody, err := rawLabHTTP("/v2/capabilities", strings.Repeat("z", 48))
	if err != nil || badStatus != http.StatusUnauthorized {
		return fmt.Errorf("unauthorised capabilities status=%d err=%v body=%s", badStatus, err, string(badBody))
	}
	unauthMetricsStatus, unauthMetricsBody, err := rawLabHTTP("/metrics", "")
	if err != nil || unauthMetricsStatus != http.StatusUnauthorized {
		return fmt.Errorf("unauthenticated metrics status=%d err=%v", unauthMetricsStatus, err)
	}
	if bytes.Contains(unauthMetricsBody, []byte("rbee_")) || bytes.Contains(unauthMetricsBody, []byte(s.metricsTok)) {
		return errors.New("unauthenticated metrics response leaked data")
	}
	if err := checkNoEvents(s.recA, s.recB, 150*time.Millisecond); err != nil {
		return fmt.Errorf("after unauthorised reads: %w", err)
	}
	if err := s.check(report, "unauthorised_reads_zero_events_and_redacted", true, ""); err != nil {
		return err
	}

	lease, err := baseClient.AcquireLease(ctx)
	if err != nil {
		return fmt.Errorf("acquire lease: %w", err)
	}
	leased, err := baseClient.WithLeaseBinding(lease)
	if err != nil {
		return fmt.Errorf("bind lease: %w", err)
	}
	if lease.DesktopID != labDesktopID || lease.InstanceID != caps.InstanceID || lease.State != "leased" || lease.Generation == 0 {
		return fmt.Errorf("lease descriptor = %+v", lease)
	}
	if err := s.check(report, "lease_acquire_and_bind", true, ""); err != nil {
		return err
	}

	geometry, err := leased.Geometry(ctx)
	if err != nil {
		return fmt.Errorf("geometry: %w", err)
	}
	if geometry.DesktopID != labDesktopID || geometry.InstanceID != caps.InstanceID ||
		geometry.DisplayBounds.X != 0 || geometry.DisplayBounds.Y != 0 ||
		geometry.DisplayBounds.Width != 800 || geometry.DisplayBounds.Height != 600 ||
		geometry.GeometryGeneration == 0 {
		return fmt.Errorf("geometry = %+v", geometry)
	}
	if err := s.check(report, "live_geometry", true, ""); err != nil {
		return err
	}

	focus, err := leased.Focus(ctx)
	if err != nil {
		return fmt.Errorf("focus: %w", err)
	}
	if focus.DesktopID != labDesktopID || focus.InstanceID != caps.InstanceID ||
		focus.FocusState != api.FocusStateKnown || focus.FocusToken == nil ||
		focus.FocusedWindowBounds == nil ||
		*focus.FocusedWindowBounds != (api.Rect{X: labWindowAX, Y: labWindowAY, Width: labWindowAWin, Height: labWindowAHei}) {
		return fmt.Errorf("focus observation = %+v", focus)
	}
	oldFocusToken := *focus.FocusToken
	if err := s.check(report, "focus_known_bounds_and_token", true, ""); err != nil {
		return err
	}

	// Unauthorised command with a syntactically valid lease header is denied
	// before native input.
	if _, err := badClient.WithLease(lease.LeaseID); err != nil {
		return err
	}
	badLeased, err := badClient.WithLease(lease.LeaseID)
	if err != nil {
		return err
	}
	_, err = badLeased.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d07-unauth-1")
	if !isAPIError(err, http.StatusUnauthorized, api.ErrorUnauthorized) {
		return fmt.Errorf("unauthorised command error = %v", err)
	}
	if err := waitNoNewEvents(s.recA, s.recB, 150*time.Millisecond); err != nil {
		return fmt.Errorf("after unauthorised command: %w", err)
	}
	if err := s.check(report, "unauthorised_command_denied_zero_events", true, ""); err != nil {
		return err
	}

	move := api.NewMoveCommand(200, 200, geometry.GeometryGeneration)
	if _, err := s.executeCompleted(ctx, report, leased, move, "d07-move-1", lease, caps.InstanceID); err != nil {
		return err
	}
	if pos, err := queryPointer(s.connAdmin, s.root); err != nil || pos.X != 200 || pos.Y != 200 {
		return fmt.Errorf("pointer after move = %+v, err=%v", pos, err)
	}
	if err := s.check(report, "native_move_pointer_position", true, ""); err != nil {
		return err
	}
	if err := waitNoNewEvents(s.recA, s.recB, 100*time.Millisecond); err != nil {
		return fmt.Errorf("after move: %w", err)
	}

	// Native click event pair.
	beforeA := len(s.recA.snapshot().Events)
	if _, err := s.executeCompleted(ctx, report, leased, api.Command{Action: api.ActionClick}, "d07-click-1", lease, caps.InstanceID); err != nil {
		return err
	}
	if err := waitEvents(s.recA, beforeA+2, 2*time.Second); err != nil {
		return err
	}
	clickEvents := s.recA.snapshot().Events[beforeA:]
	if err := verifyClick(clickEvents, 1); err != nil {
		return err
	}
	if len(s.recB.snapshot().Events) != 0 {
		return errors.New("window B received click events")
	}
	if err := waitNoNewEvents(s.recA, s.recB, 100*time.Millisecond); err != nil {
		return err
	}
	if err := s.check(report, "native_click_exact_pair", true, ""); err != nil {
		return err
	}

	// Guarded printable ASCII text with focus token.
	typed := api.Command{Action: api.ActionType, Value: labTypedText}
	typed.SetExpectedFocus(oldFocusToken)
	beforeA = len(s.recA.snapshot().Events)
	if _, err := s.executeCompleted(ctx, report, leased, typed, "d07-type-1", lease, caps.InstanceID); err != nil {
		return err
	}
	if err := waitForText(s.recA, beforeA, labTypedText, 3*time.Second); err != nil {
		return err
	}
	if err := waitNoNewEvents(s.recA, s.recB, 120*time.Millisecond); err != nil {
		return err
	}
	if err := s.check(report, "native_guarded_ascii_text_exact", true, ""); err != nil {
		return err
	}

	// Key tap events.
	beforeA = len(s.recA.snapshot().Events)
	keyTap := api.Command{Action: api.ActionKeyTap, Value: "enter"}
	keyTap.SetExpectedFocus(oldFocusToken)
	if _, err := s.executeCompleted(ctx, report, leased, keyTap, "d07-keytap-1", lease, caps.InstanceID); err != nil {
		return err
	}
	if err := waitEvents(s.recA, beforeA+2, 2*time.Second); err != nil {
		return err
	}
	keyEvents := s.recA.snapshot().Events[beforeA:]
	if err := verifyKeyPair(keyEvents, 0xff0d); err != nil {
		return err
	}
	if err := waitNoNewEvents(s.recA, s.recB, 100*time.Millisecond); err != nil {
		return err
	}
	if err := s.check(report, "native_keytap_exact_pair", true, ""); err != nil {
		return err
	}

	// Wheel scroll both axes exact press/release pairs, pointer/focus stable.
	posBeforeScroll, err := queryPointer(s.connAdmin, s.root)
	if err != nil {
		return err
	}
	beforeA = len(s.recA.snapshot().Events)
	scroll := api.NewScrollCommand(2, -3)
	if _, err := s.executeCompleted(ctx, report, leased, scroll, "d07-scroll-1", lease, caps.InstanceID); err != nil {
		return err
	}
	if err := waitEvents(s.recA, beforeA+10, 3*time.Second); err != nil {
		return err
	}
	scrollEvents := s.recA.snapshot().Events[beforeA:]
	wantScroll := []uint8{7, 7, 4, 4, 4}
	if err := verifyWheel(scrollEvents, wantScroll); err != nil {
		return err
	}
	if err := waitNoNewEvents(s.recA, s.recB, 120*time.Millisecond); err != nil {
		return err
	}
	posAfterScroll, err := queryPointer(s.connAdmin, s.root)
	if err != nil || posAfterScroll != posBeforeScroll {
		return fmt.Errorf("scroll moved pointer %+v -> %+v err=%v", posBeforeScroll, posAfterScroll, err)
	}
	focusAfterScroll, err := xproto.GetInputFocus(s.connAdmin).Reply()
	if err != nil || focusAfterScroll.Focus != s.winA {
		return fmt.Errorf("scroll changed focus: %+v err=%v", focusAfterScroll, err)
	}
	if err := s.check(report, "native_scroll_both_axes_exact_pairs_pointer_focus_stable", true, ""); err != nil {
		return err
	}

	// Same request ID replay returns the authoritative outcome without new
	// input events or terminal/work counters.
	replayBefore := len(s.recA.snapshot().Events)
	replayID := "d07-replay-1"
	replayCmd := api.Command{Action: api.ActionClick}
	firstResult, err := s.executeCompleted(ctx, report, leased, replayCmd, replayID, lease, caps.InstanceID)
	if err != nil {
		return err
	}
	if err := waitEvents(s.recA, replayBefore+2, 2*time.Second); err != nil {
		return err
	}
	if err := verifyClick(s.recA.snapshot().Events[replayBefore:], 1); err != nil {
		return err
	}
	metricsStatusBefore, metricsBodyBefore, err := rawLabHTTP("/metrics", s.metricsTok)
	if err != nil || metricsStatusBefore != http.StatusOK {
		return fmt.Errorf("metrics before replay status=%d err=%v", metricsStatusBefore, err)
	}
	beforeTerminal := metricUint(metricsBodyBefore, `rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`)
	beforeReplayCount := metricUint(metricsBodyBefore, "rbee_request_replay_terminal_total")
	countBeforeReplay := len(s.recA.snapshot().Events)
	secondResult, err := leased.ExecuteV2WithRequestID(ctx, replayCmd, replayID)
	if err != nil {
		return fmt.Errorf("same request replay: %w", err)
	}
	secondOutcome := secondResult.Outcome
	if secondOutcome == nil || secondOutcome.Status != api.OutcomeStatusCompleted ||
		secondOutcome.Completed != 1 || secondOutcome.Total != 1 ||
		secondOutcome.RequestID != replayID || secondOutcome.LeaseID != lease.LeaseID ||
		secondOutcome.InstanceID != caps.InstanceID || secondOutcome.LeaseGeneration != lease.Generation {
		return fmt.Errorf("replay outcome = %+v", secondOutcome)
	}
	if firstResult.Outcome == nil || *firstResult.Outcome != *secondOutcome {
		return fmt.Errorf("replay outcome mismatch first=%+v second=%+v", firstResult.Outcome, secondOutcome)
	}
	if err := waitNoNewEvents(s.recA, s.recB, 150*time.Millisecond); err != nil {
		return fmt.Errorf("after replay: %w", err)
	}
	if got := len(s.recA.snapshot().Events); got != countBeforeReplay {
		return fmt.Errorf("replay added %d input events", got-countBeforeReplay)
	}
	replayStatus, metricsAfter, err := rawLabHTTP("/metrics", s.metricsTok)
	if err != nil || replayStatus != http.StatusOK {
		return fmt.Errorf("metrics after replay status=%d err=%v", replayStatus, err)
	}
	afterTerminal := metricUint(metricsAfter, `rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`)
	afterReplayCount := metricUint(metricsAfter, "rbee_request_replay_terminal_total")
	if afterTerminal != beforeTerminal || afterReplayCount != beforeReplayCount+1 {
		return fmt.Errorf("replay metrics terminal %d->%d replay %d->%d", beforeTerminal, afterTerminal, beforeReplayCount, afterReplayCount)
	}
	if _, err := leased.Outcome(ctx, replayID); err != nil {
		return fmt.Errorf("replay outcome lookup: %w", err)
	}
	if err := s.check(report, "same_request_id_replay_authoritative_no_duplicate", true, ""); err != nil {
		return err
	}

	// Move focus to second owned window; stale guarded command must fail
	// without events on either window.
	if err := setInputFocus(s.connAdmin, s.winB); err != nil {
		return err
	}
	time.Sleep(50 * time.Millisecond)
	staleCmd := api.Command{Action: api.ActionType, Value: "stale"}
	staleCmd.SetExpectedFocus(oldFocusToken)
	staleErr := error(nil)
	if _, err := leased.ExecuteV2WithRequestID(ctx, staleCmd, "d07-stale-1"); !isAPIError(err, http.StatusConflict, api.ErrorStaleFocus) {
		return fmt.Errorf("stale guarded command error = %v", err)
	} else {
		staleErr = err
	}
	if err := waitNoNewEvents(s.recA, s.recB, 180*time.Millisecond); err != nil {
		return fmt.Errorf("after stale focus guard: %w", err)
	}
	var staleAPIErr *client.APIError
	if !errors.As(staleErr, &staleAPIErr) || staleAPIErr.Outcome == nil ||
		staleAPIErr.Outcome.Status != api.OutcomeStatusFailed ||
		staleAPIErr.Outcome.Effect != api.OutcomeEffectNotStarted ||
		staleAPIErr.Outcome.Completed != 0 || staleAPIErr.Outcome.Total != 1 ||
		staleAPIErr.Outcome.RequestID != "d07-stale-1" ||
		staleAPIErr.Outcome.InstanceID != caps.InstanceID ||
		staleAPIErr.Outcome.LeaseID != lease.LeaseID ||
		staleAPIErr.Outcome.LeaseGeneration != lease.Generation ||
		staleAPIErr.Outcome.ErrorCode != api.ErrorStaleFocus {
		return fmt.Errorf("stale error outcome = %+v", staleAPIErr)
	}
	staleOutcome, err := baseClient.Outcome(ctx, "d07-stale-1")
	if err != nil {
		return fmt.Errorf("stale rejected request outcome lookup: %w", err)
	}
	if staleOutcome.RequestID != "d07-stale-1" || staleOutcome.Status != string(api.OutcomeStatusFailed) ||
		staleOutcome.Effect != string(api.OutcomeEffectNotStarted) ||
		staleOutcome.Completed != 0 || staleOutcome.Total != 1 ||
		staleOutcome.InstanceID != caps.InstanceID || staleOutcome.LeaseID != lease.LeaseID ||
		staleOutcome.LeaseGeneration != lease.Generation || staleOutcome.ErrorCode != api.ErrorStaleFocus {
		return fmt.Errorf("stale recorded outcome = %+v", staleOutcome)
	}
	if err := s.check(report, "stale_focus_guard_denied_zero_events", true, ""); err != nil {
		return err
	}

	// Foreign/unowned lease denial must also make no native input.
	foreignLease := strings.Repeat("0", 64)
	foreignClient, err := baseClient.WithLease(foreignLease)
	if err != nil {
		return err
	}
	if _, err := foreignClient.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d07-foreign-1"); !isAPIError(err, http.StatusConflict, api.ErrorLeaseRequired) {
		return fmt.Errorf("foreign lease command error = %v", err)
	}
	if err := waitNoNewEvents(s.recA, s.recB, 150*time.Millisecond); err != nil {
		return fmt.Errorf("after foreign lease denial: %w", err)
	}
	if err := s.check(report, "foreign_lease_denied_zero_events", true, ""); err != nil {
		return err
	}

	// Release then a new request is denied without input; outcome lookup for
	// the denied request is absent.
	released, err := leased.ReleaseLease(ctx, lease.LeaseID)
	if err != nil {
		return fmt.Errorf("release lease: %w", err)
	}
	if released.LeaseID != lease.LeaseID || released.State != "released" ||
		released.InstanceID != lease.InstanceID || released.Generation != lease.Generation {
		return fmt.Errorf("released lease = %+v", released)
	}
	if _, err := leased.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d07-after-release-1"); !isAPIError(err, http.StatusConflict, api.ErrorLeaseRequired) {
		return fmt.Errorf("post-release command error = %v", err)
	}
	if err := waitNoNewEvents(s.recA, s.recB, 150*time.Millisecond); err != nil {
		return fmt.Errorf("after post-release denial: %w", err)
	}
	if _, err := baseClient.Outcome(ctx, "d07-after-release-1"); !isAPIError(err, http.StatusNotFound, api.ErrorNotFound) {
		return fmt.Errorf("post-release denied outcome lookup = %v", err)
	}
	if err := s.check(report, "release_then_denial_zero_events", true, ""); err != nil {
		return err
	}

	// Sandbox checks: transient UID/GID, no ambient capabilities, loopback-only
	// interfaces, read-only rootfs and no host mount.
	if err := s.checkSandbox(report); err != nil {
		return err
	}
	report.EventCounts = map[string]int{
		"window_a": len(s.recA.snapshot().Events),
		"window_b": len(s.recB.snapshot().Events),
	}
	for _, rec := range []struct {
		name string
		rec  *eventRecorder
	}{{"window_a", s.recA}, {"window_b", s.recB}} {
		if snap := rec.rec.snapshot(); snap.Err != "" {
			return fmt.Errorf("%s event recorder error: %s", rec.name, snap.Err)
		}
	}
	return nil
}

func (s *labState) executeCompleted(ctx context.Context, report *labReport, leased *client.Client, command api.Command, requestID string, lease api.LeaseDescriptor, instanceID string) (api.Result, error) {
	result, err := leased.ExecuteV2WithRequestID(ctx, command, requestID)
	if err != nil {
		return api.Result{}, fmt.Errorf("execute %s: %w", requestID, err)
	}
	outcome := result.Outcome
	if result.Status != api.StatusOK || outcome == nil ||
		outcome.Status != api.OutcomeStatusCompleted || outcome.Effect != api.OutcomeEffectDispatched ||
		outcome.Completed != 1 || outcome.Total != 1 || outcome.FailedIndex != -1 ||
		outcome.RequestID != requestID || outcome.InstanceID != instanceID ||
		outcome.LeaseID != lease.LeaseID || outcome.LeaseGeneration != lease.Generation ||
		outcome.ErrorCode != "" {
		return api.Result{}, fmt.Errorf("outcome %s = %+v result=%+v", requestID, outcome, result)
	}
	recorded, err := leased.Outcome(ctx, requestID)
	if err != nil {
		return api.Result{}, fmt.Errorf("outcome lookup %s: %w", requestID, err)
	}
	if recorded.RequestID != requestID || recorded.Status != string(api.OutcomeStatusCompleted) ||
		recorded.Completed != 1 || recorded.Total != 1 ||
		recorded.InstanceID != instanceID || recorded.LeaseID != lease.LeaseID ||
		recorded.LeaseGeneration != lease.Generation || recorded.ErrorCode != "" {
		return api.Result{}, fmt.Errorf("recorded outcome %s = %+v", requestID, recorded)
	}
	report.Extra["outcome_"+requestID] = string(recorded.Status)
	return result, nil
}

func queryPointer(conn *xgb.Conn, root xproto.Window) (desktopPoint, error) {
	reply, err := xproto.QueryPointer(conn, root).Reply()
	if err != nil {
		return desktopPoint{}, err
	}
	if reply == nil || !reply.SameScreen || reply.Root != root {
		return desktopPoint{}, fmt.Errorf("query pointer reply = %+v", reply)
	}
	return desktopPoint{X: int(reply.RootX), Y: int(reply.RootY)}, nil
}

type desktopPoint struct {
	X int
	Y int
}

func isAPIError(err error, status int, code api.ErrorCode) bool {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == status && apiErr.Code == code
}

func waitEvents(rec *eventRecorder, count int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		snap := rec.snapshot()
		if snap.Err != "" {
			return fmt.Errorf("event recorder error: %s", snap.Err)
		}
		if len(snap.Events) >= count {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %d events, have %d: %+v", count, len(snap.Events), snap.Events)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitNoNewEvents(a, b *eventRecorder, quiet time.Duration) error {
	return waitNoNewEventsFrom(a, b, len(a.snapshot().Events), len(b.snapshot().Events), quiet)
}

func waitNoNewEventsFrom(a, b *eventRecorder, countA, countB int, quiet time.Duration) error {
	deadline := time.Now().Add(quiet + time.Second)
	quietSince := time.Now()
	for {
		snapA := a.snapshot()
		snapB := b.snapshot()
		if snapA.Err != "" || snapB.Err != "" {
			return fmt.Errorf("event recorder error a=%s b=%s", snapA.Err, snapB.Err)
		}
		if len(snapA.Events) != countA || len(snapB.Events) != countB {
			return fmt.Errorf("unexpected input events a=%d->%d b=%d->%d", countA, len(snapA.Events), countB, len(snapB.Events))
		}
		if time.Since(quietSince) >= quiet {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("event quiet observation timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func checkNoEvents(a, b *eventRecorder, quiet time.Duration) error {
	return waitNoNewEventsFrom(a, b, 0, 0, quiet)
}

func verifyClick(events []inputEvent, button uint8) error {
	if len(events) != 2 {
		return fmt.Errorf("click events = %+v, want exactly press/release", events)
	}
	if events[0].Type != "button_press" || events[0].Button != button ||
		events[1].Type != "button_release" || events[1].Button != button {
		return fmt.Errorf("click events = %+v, want button %d press/release", events, button)
	}
	return nil
}

func verifyKeyPair(events []inputEvent, keysym xproto.Keysym) error {
	if len(events) != 2 {
		return fmt.Errorf("key events = %+v, want exactly press/release", events)
	}
	if events[0].Type != "key_press" || events[0].Keysym != uint32(keysym) ||
		events[1].Type != "key_release" || events[1].Keysym != uint32(keysym) {
		return fmt.Errorf("key events = %+v, want keysym 0x%x press/release", events, keysym)
	}
	return nil
}

func verifyWheel(events []inputEvent, buttons []uint8) error {
	if len(events) != len(buttons)*2 {
		return fmt.Errorf("wheel events = %+v, want %d exact pairs", events, len(buttons))
	}
	for i, button := range buttons {
		press := events[i*2]
		release := events[i*2+1]
		if press.Type != "button_press" || press.Button != button ||
			release.Type != "button_release" || release.Button != button {
			return fmt.Errorf("wheel event pair %d = %+v/%+v, want button %d", i, press, release, button)
		}
	}
	return nil
}

func waitForText(rec *eventRecorder, before int, want string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		snap := rec.snapshot()
		if snap.Err != "" {
			return fmt.Errorf("event recorder error: %s", snap.Err)
		}
		if len(snap.Events) < before {
			return errors.New("event history shrank")
		}
		events := snap.Events[before:]
		var text strings.Builder
		for _, ev := range events {
			if ev.Type == "key_press" && ev.Text != "" && ev.Text != "ENTER" {
				text.WriteString(ev.Text)
			}
		}
		if text.String() == want {
			return nil
		}
		if len(text.String()) > len(want) {
			return fmt.Errorf("typed text overflow = %q, want %q events=%+v", text.String(), want, events)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("typed text timeout = %q, want %q events=%+v", text.String(), want, events)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *labState) checkSandbox(report *labReport) error {
	if os.Getuid() != 10001 || os.Getgid() != 10001 {
		return fmt.Errorf("container UID/GID = %d:%d, want 10001:10001", os.Getuid(), os.Getgid())
	}
	statusData, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return fmt.Errorf("read process status: %w", err)
	}
	for _, line := range strings.Split(string(statusData), "\n") {
		if strings.HasPrefix(line, "CapEff:") || strings.HasPrefix(line, "CapPrm:") {
			fields := strings.Fields(line)
			if len(fields) != 2 || fields[1] != "0000000000000000" {
				return fmt.Errorf("unexpected capability line %q", line)
			}
		}
	}
	interfaces := map[string]bool{}
	data, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		name, _, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name != "" {
			interfaces[name] = true
		}
	}
	if len(interfaces) != 1 || !interfaces["lo"] {
		return fmt.Errorf("container interfaces = %v, want only lo", interfaces)
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	rootReadOnly := false
	tmpX11 := false
	labTmp := false
	for _, line := range strings.Split(string(mounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		mountPoint := fields[4]
		mountOpts := fields[5]
		fstype := fields[len(fields)-3]
		switch mountPoint {
		case "/":
			if strings.Contains(","+mountOpts+",", ",ro,") {
				rootReadOnly = true
			}
		case "/tmp":
			if fstype == "tmpfs" {
				tmpX11 = true
			}
		case s.workBase:
			if fstype == "tmpfs" {
				labTmp = true
			}
		}
		if strings.HasPrefix(mountPoint, "/media/") || strings.HasPrefix(mountPoint, "/home/") {
			return fmt.Errorf("unexpected host path mount %q", mountPoint)
		}
	}
	if !rootReadOnly || !tmpX11 || !labTmp {
		return fmt.Errorf("sandbox mount policy missing root_ro=%v tmp_tmpfs=%v work_tmpfs=%v", rootReadOnly, tmpX11, labTmp)
	}
	return s.check(report, "sandbox_uid_caps_network_readonly_tmpfs", true, "")
}

func (s *labState) stopRBeeGracefully(report *labReport) error {
	if s.rbee == nil {
		return nil
	}
	if err := s.rbee.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("signal rbee SIGTERM: %w", err)
	}
	err, done := s.rbee.wait(15 * time.Second)
	if !done {
		return errors.New("rbee did not exit after SIGTERM")
	}
	if err != nil {
		return fmt.Errorf("rbee SIGTERM exit error: %w", err)
	}
	if s.rbee.alive() {
		return errors.New("rbee still alive after wait")
	}
	if listening, err := portListening(labPort); err != nil || listening {
		return fmt.Errorf("management listener survived shutdown err=%v listening=%v", err, listening)
	}
	s.cleanupLog = true
	return s.check(report, "graceful_sigterm_exit_zero_and_listener_closed", true, "")
}

func (s *labState) stopXvfb(report *labReport) error {
	if s.xvfb == nil {
		return nil
	}
	if err := s.xvfb.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		// It may already have exited; check.
		if s.xvfb.alive() {
			return fmt.Errorf("signal Xvfb SIGTERM: %w", err)
		}
	}
	_, done := s.xvfb.wait(5 * time.Second)
	if !done {
		return errors.New("owned Xvfb did not exit after SIGTERM")
	}
	if _, err := os.Lstat("/tmp/.X11-unix/X99"); err == nil {
		// Xvfb removes its socket on graceful signal; if not, the owned temp
		// socket remains isolated to this container and is not reused.
		return errors.New("owned Xvfb socket remained after exit")
	}
	return s.check(report, "owned_xvfb_terminated_and_socket_cleaned", true, "")
}

func (s *labState) checkLogRedaction(report *labReport) error {
	data, err := os.ReadFile(s.rbeeLog)
	if err != nil {
		return fmt.Errorf("read rbee log: %w", err)
	}
	text := string(data)
	for name, needle := range map[string]string{
		"engine token":  s.engineTok,
		"metrics token": s.metricsTok,
		"typed text":    labTypedText,
	} {
		if needle != "" && strings.Contains(text, needle) {
			return fmt.Errorf("rbee log leaked %s", name)
		}
	}
	if !strings.Contains(text, `"msg":"lease acquired"`) {
		return errors.New("rbee log missing lease audit record")
	}
	return s.check(report, "rbee_log_redaction", true, "")
}

func (s *labState) closeX11() {
	for _, rec := range []*eventRecorder{s.recA, s.recB} {
		if rec != nil {
			rec.close()
		}
	}
	s.recA, s.recB = nil, nil
	for _, conn := range []*xgb.Conn{s.connA, s.connB, s.connAdmin} {
		if conn != nil {
			conn.Close()
		}
	}
	s.connA, s.connB, s.connAdmin = nil, nil, nil
	time.Sleep(30 * time.Millisecond)
}

func (s *labState) cleanup() {
	if s.xvfb != nil && s.xvfb.alive() {
		s.closeX11()
		_ = s.xvfb.stop(syscall.SIGTERM, 3*time.Second)
	}
	s.recA, s.recB = nil, nil
	s.connA, s.connB, s.connAdmin = nil, nil, nil
	if s.rbee != nil && s.rbee.alive() {
		_ = s.rbee.stop(syscall.SIGTERM, 3*time.Second)
	}
}

func metricUint(body []byte, sample string) uint64 {
	prefix := sample + " "
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, prefix) {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				return 0
			}
			value, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0
			}
			return value
		}
	}
	return 0
}
