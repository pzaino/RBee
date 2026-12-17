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
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/deployment"
	"github.com/pzaino/RBee/pkg/client"
)

func requireDeployLab(t *testing.T) {
	t.Helper()
	if os.Getenv("RBEE_DEPLOY_LAB_TEST") != "1" {
		t.Skip("set RBEE_DEPLOY_LAB_TEST=1 for opt-in owned-display deployment lab tests")
	}
	for _, tool := range []string{"Xvfb", "openssl", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("BLOCKED: %s is required for deployment lab test: %v", tool, err)
		}
	}
}

func labRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

type labBinaries struct {
	rbee   string
	helper string
}

func buildLabBinaries(t *testing.T) labBinaries {
	t.Helper()
	outDir := t.TempDir()
	repo := labRepoRoot(t)
	build := func(name, pkg string) string {
		out := filepath.Join(outDir, name)
		cmd := exec.Command("go", "build", "-mod=readonly", "-trimpath", "-o", out, pkg)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "CGO_ENABLED=1")
		combined, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("build %s: %v\n%s", pkg, err, combined)
		}
		return out
	}
	return labBinaries{rbee: build("rbee", "./cmd/rbee"), helper: build("rbee-deploy", "./cmd/rbee-deploy")}
}

var labDisplayCounter atomic.Int64

type ownedXvfb struct {
	display  string
	number   int
	authPath string
	logPath  string
	cmd      *exec.Cmd
	done     chan struct{}
	mu       sync.Mutex
	waitErr  error
	stopped  bool
}

func reserveLabDisplay(t *testing.T) int {
	t.Helper()
	for attempt := 0; attempt < 200; attempt++ {
		n := 1200 + int((int64(os.Getpid())*31+labDisplayCounter.Add(1))%6000)
		if _, err := os.Lstat(fmt.Sprintf("/tmp/.X11-unix/X%d", n)); err == nil {
			continue
		}
		if _, err := os.Lstat(fmt.Sprintf("/tmp/.X%d-lock", n)); err == nil {
			continue
		}
		return n
	}
	t.Fatal("could not reserve an unused X display number")
	return 0
}

func writeLabXAuthority(t *testing.T, path, number string) {
	t.Helper()
	cookie := make([]byte, 16)
	if _, err := rand.Read(cookie); err != nil {
		t.Fatalf("generate Xauthority cookie: %v", err)
	}
	var buffer bytes.Buffer
	writeU16 := func(value uint16) { _ = binary.Write(&buffer, binary.BigEndian, value) }
	writeBytes := func(value []byte) {
		writeU16(uint16(len(value)))
		buffer.Write(value)
	}
	writeU16(0xFFFF)
	writeBytes(nil)
	writeBytes([]byte(number))
	writeBytes([]byte("MIT-MAGIC-COOKIE-1"))
	writeBytes(cookie)
	if err := os.WriteFile(path, buffer.Bytes(), 0o600); err != nil {
		t.Fatalf("write Xauthority: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod Xauthority: %v", err)
	}
}

func startOwnedXvfb(t *testing.T, number int) *ownedXvfb {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod display dir: %v", err)
	}
	auth := filepath.Join(dir, "Xauthority")
	writeLabXAuthority(t, auth, strconv.Itoa(number))
	logPath := filepath.Join(dir, "xvfb.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open Xvfb log: %v", err)
	}
	display := fmt.Sprintf(":%d", number)
	cmd := exec.Command("Xvfb", display, "-screen", "0", "800x600x24", "-noreset", "-nolisten", "tcp", "-auth", auth)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start owned Xvfb %s: %v", display, err)
	}
	_ = logFile.Close()
	x := &ownedXvfb{display: display, number: number, authPath: auth, logPath: logPath, cmd: cmd, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		x.mu.Lock()
		x.waitErr = err
		x.mu.Unlock()
		close(x.done)
	}()
	t.Cleanup(func() {
		// Receiver XGB connections registered later have already been closed by
		// LIFO cleanup ordering; give their reader goroutines a brief bounded
		// moment before the owned X server socket is torn down.
		time.Sleep(100 * time.Millisecond)
		x.terminate()
		x.cleanupOwnedFiles()
	})
	socket := fmt.Sprintf("/tmp/.X11-unix/X%d", number)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Lstat(socket); err == nil {
			break
		}
		select {
		case <-x.done:
			logData, _ := os.ReadFile(logPath)
			t.Fatalf("owned Xvfb %s exited before socket appeared: %s", display, logData)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("owned Xvfb %s socket did not appear", display)
		}
		time.Sleep(10 * time.Millisecond)
	}
	info, err := os.Lstat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("owned Xvfb socket is not a socket")
	}
	// Xvfb creates a 0777 socket by default. The isolated VDI owner hardens it
	// to owner-only; the launch helper requires this restricted socket.
	if err := os.Chmod(socket, 0o600); err != nil {
		t.Fatalf("chmod owned Xvfb socket: %v", err)
	}
	info, err = os.Lstat(socket)
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("owned Xvfb socket is not owner-only after hardening: %v %v", info.Mode(), err)
	}
	time.Sleep(100 * time.Millisecond)
	select {
	case <-x.done:
		logData, _ := os.ReadFile(logPath)
		t.Fatalf("owned Xvfb %s exited immediately: %s", display, logData)
	default:
	}
	return x
}

func (x *ownedXvfb) environment() []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "DISPLAY=") || strings.HasPrefix(entry, "XAUTHORITY=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "DISPLAY="+x.display, "XAUTHORITY="+x.authPath)
}

func (x *ownedXvfb) terminateWith(sig os.Signal) {
	x.mu.Lock()
	if x.stopped {
		x.mu.Unlock()
		return
	}
	x.stopped = true
	x.mu.Unlock()
	select {
	case <-x.done:
		return
	default:
	}
	_ = x.cmd.Process.Signal(sig)
	select {
	case <-x.done:
	case <-time.After(2 * time.Second):
		_ = x.cmd.Process.Kill()
		<-x.done
	}
}

func (x *ownedXvfb) terminate()          { x.terminateWith(syscall.SIGTERM) }
func (x *ownedXvfb) killForDisplayLoss() { x.terminateWith(syscall.SIGKILL) }

func (x *ownedXvfb) cleanupOwnedFiles() {
	_ = os.Remove(fmt.Sprintf("/tmp/.X11-unix/X%d", x.number))
	_ = os.Remove(fmt.Sprintf("/tmp/.X%d-lock", x.number))
}

type labGeneration struct {
	root         string
	profile      string
	desktop      string
	port         int
	runtimeDir   string
	clientDir    string
	configPath   string
	baseURL      string
	engineID     string
	readerID     string
	metricsID    string
	probeSeconds int
}

func provisionLab(t *testing.T, profile, desktop string, port, probeSeconds int) *labGeneration {
	t.Helper()
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatalf("chmod provision parent: %v", err)
	}
	out := filepath.Join(parent, "gen")
	script := filepath.Join(labRepoRoot(t), "deploy", "provision-lab.sh")
	cmd := exec.Command(script,
		"--output", out,
		"--profile", profile,
		"--desktop", desktop,
		"--port", strconv.Itoa(port),
		"--enable-metrics",
		"--probe-seconds", strconv.Itoa(probeSeconds),
		"--generation", "lab-"+profile,
	)
	combined, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("provision-lab.sh (%s): %v\n%s", profile, err, combined)
	}
	var metadata struct {
		EngineID  string `json:"engine_id"`
		ReaderID  string `json:"reader_id"`
		MetricsID string `json:"metrics_id"`
		ProbeSecs int    `json:"probe_seconds"`
	}
	data, err := os.ReadFile(filepath.Join(out, "metadata.json"))
	if err != nil {
		t.Fatalf("read metadata: %v", err)
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	scheme := "http"
	if profile != "local_token" {
		scheme = "https"
	}
	return &labGeneration{
		root:         out,
		profile:      profile,
		desktop:      desktop,
		port:         port,
		runtimeDir:   filepath.Join(out, "runtime"),
		clientDir:    filepath.Join(out, "client"),
		configPath:   filepath.Join(out, "runtime", "config.json"),
		baseURL:      fmt.Sprintf("%s://127.0.0.1:%d", scheme, port),
		engineID:     metadata.EngineID,
		readerID:     metadata.ReaderID,
		metricsID:    metadata.MetricsID,
		probeSeconds: metadata.ProbeSecs,
	}
}

func freeLabPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func (g *labGeneration) roleToken(t *testing.T, role string) string {
	t.Helper()
	if g.profile == "mtls" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(g.clientDir, role+".token"))
	if err != nil {
		t.Fatalf("read %s token: %v", role, err)
	}
	return string(data)
}

func (g *labGeneration) tlsConfig(t *testing.T, role string, includeClientCert bool) *tls.Config {
	t.Helper()
	if g.profile == "local_token" {
		return nil
	}
	certFile, keyFile := "", ""
	if g.profile == "mtls" && includeClientCert {
		certFile = filepath.Join(g.clientDir, role+".crt")
		keyFile = filepath.Join(g.clientDir, role+".key")
	}
	cfg, err := client.NewTLSConfig(filepath.Join(g.clientDir, "ca.crt"), certFile, keyFile)
	if err != nil {
		t.Fatalf("client.NewTLSConfig(%s/%s): %v", g.profile, role, err)
	}
	return cfg
}

func (g *labGeneration) client(t *testing.T, role string) *client.Client {
	t.Helper()
	cfg := client.Config{BaseURL: g.baseURL, TLSConfig: g.tlsConfig(t, role, true), Timeout: 8 * time.Second}
	if g.profile != "mtls" {
		cfg.BearerToken = g.roleToken(t, role)
	}
	cl, err := client.New(cfg)
	if err != nil {
		t.Fatalf("client.New(%s/%s): %v", g.profile, role, err)
	}
	t.Cleanup(cl.CloseIdleConnections)
	return cl
}

func (g *labGeneration) readinessOptions(timeout time.Duration, pid int) deployment.ReadinessOptions {
	opts := deployment.ReadinessOptions{
		BaseURL:        g.baseURL,
		MetricsURL:     g.baseURL + "/metrics",
		Timeout:        timeout,
		Interval:       100 * time.Millisecond,
		RequestTimeout: time.Second,
		PID:            pid,
	}
	if g.profile != "local_token" {
		opts.CAFile = filepath.Join(g.clientDir, "ca.crt")
	}
	if g.profile == "mtls" {
		opts.CertFile = filepath.Join(g.clientDir, "metrics.crt")
		opts.KeyFile = filepath.Join(g.clientDir, "metrics.key")
	} else {
		opts.MetricsTokenFile = filepath.Join(g.clientDir, "metrics.token")
	}
	return opts
}

func (g *labGeneration) secretStrings(t *testing.T) []string {
	t.Helper()
	var secrets []string
	for _, role := range []string{"engine", "reader", "metrics"} {
		if g.profile != "mtls" {
			data, err := os.ReadFile(filepath.Join(g.clientDir, role+".token"))
			if err != nil {
				t.Fatalf("read token %s: %v", role, err)
			}
			secrets = append(secrets, string(data))
		} else {
			data, err := os.ReadFile(filepath.Join(g.clientDir, role+".key"))
			if err != nil {
				t.Fatalf("read client key %s: %v", role, err)
			}
			secrets = append(secrets, strings.TrimSpace(string(data)))
		}
	}
	if g.profile != "local_token" {
		data, err := os.ReadFile(filepath.Join(g.root, "ca", "ca.key"))
		if err != nil {
			t.Fatalf("read CA key: %v", err)
		}
		secrets = append(secrets, strings.TrimSpace(string(data)))
	}
	return secrets
}

func assertNoSecretsInText(t *testing.T, label, text string, secrets []string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(text, secret) {
			t.Fatalf("%s leaked secret material", label)
		}
	}
}

func scrapeLabMetrics(t *testing.T, gen *labGeneration) (int, string) {
	t.Helper()
	tlsConfig := gen.tlsConfig(t, "metrics", true)
	httpClient := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("redirect not allowed")
		},
	}
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, TLSClientConfig: tlsConfig}
	httpClient.Transport = transport
	defer transport.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, gen.baseURL+"/metrics", nil)
	if err != nil {
		t.Fatalf("new metrics request: %v", err)
	}
	if gen.profile != "mtls" {
		req.Header.Set("Authorization", "Bearer "+gen.roleToken(t, "metrics"))
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("metrics scrape: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		t.Fatalf("read metrics response: %v", err)
	}
	return resp.StatusCode, string(body)
}

type labServer struct {
	gen     *labGeneration
	display *ownedXvfb
	lockDir string
	logPath string
	cmd     *exec.Cmd
	done    chan struct{}
	mu      sync.Mutex
	waitErr error
	exited  bool
}

func startLabServer(t *testing.T, bins labBinaries, gen *labGeneration, display *ownedXvfb, lockDir string) *labServer {
	t.Helper()
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "rbee.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open RBee log: %v", err)
	}
	cmd := exec.Command(bins.helper, "launch",
		"-binary", bins.rbee,
		"-config", gen.configPath,
		"-lock-dir", lockDir,
		"-display", display.display,
	)
	cmd.Env = display.environment()
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start launch helper: %v", err)
	}
	_ = logFile.Close()
	server := &labServer{gen: gen, display: display, lockDir: lockDir, logPath: logPath, cmd: cmd, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		server.mu.Lock()
		server.waitErr = err
		server.exited = true
		server.mu.Unlock()
		close(server.done)
	}()
	t.Cleanup(func() { server.killIfRunning() })
	return server
}

func (s *labServer) waitReady(t *testing.T, timeout time.Duration) {
	t.Helper()
	result := deployment.WaitReady(s.gen.readinessOptions(timeout, s.cmd.Process.Pid))
	if result.ExitCode != deployment.ExitReady {
		logData, _ := os.ReadFile(s.logPath)
		t.Fatalf("server did not become ready: %s\nlog: %s", result.String(), logData)
	}
}

func (s *labServer) logText(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(s.logPath)
	if err != nil {
		t.Fatalf("read server log: %v", err)
	}
	return string(data)
}

func (s *labServer) exitStatus() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.exited {
		return 0, false
	}
	if s.waitErr == nil {
		return 0, true
	}
	var exitErr *exec.ExitError
	if errors.As(s.waitErr, &exitErr) {
		return exitErr.ExitCode(), true
	}
	return -1, true
}

func (s *labServer) stopGraceful(t *testing.T, timeout time.Duration) int {
	t.Helper()
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM to owned RBee: %v", err)
	}
	select {
	case <-s.done:
	case <-time.After(timeout):
		_ = s.cmd.Process.Kill()
		<-s.done
		t.Fatalf("owned RBee did not exit within %s after SIGTERM", timeout)
	}
	code, ok := s.exitStatus()
	if !ok {
		t.Fatal("exit status unavailable after process exit")
	}
	return code
}

func (s *labServer) killIfRunning() {
	s.mu.Lock()
	exited := s.exited
	s.mu.Unlock()
	if exited {
		return
	}
	_ = s.cmd.Process.Kill()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
	}
}

func (s *labServer) waitExit(timeout time.Duration) (int, bool) {
	select {
	case <-s.done:
		code, _ := s.exitStatus()
		return code, true
	case <-time.After(timeout):
		return 0, false
	}
}

func writeDisplayEnv(display *ownedXvfb, fn func()) {
	oldDisplay, hadDisplay := os.LookupEnv("DISPLAY")
	oldAuth, hadAuth := os.LookupEnv("XAUTHORITY")
	_ = os.Setenv("DISPLAY", display.display)
	_ = os.Setenv("XAUTHORITY", display.authPath)
	defer func() {
		if hadDisplay {
			_ = os.Setenv("DISPLAY", oldDisplay)
		} else {
			_ = os.Unsetenv("DISPLAY")
		}
		if hadAuth {
			_ = os.Setenv("XAUTHORITY", oldAuth)
		} else {
			_ = os.Unsetenv("XAUTHORITY")
		}
	}()
	fn()
}

func assertAPIErrorStatus(t *testing.T, err error, wantStatus int) *client.APIError {
	t.Helper()
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *client.APIError status %d", err, wantStatus)
	}
	if apiErr.StatusCode != wantStatus {
		t.Fatalf("API status = %d (%v), want %d", apiErr.StatusCode, err, wantStatus)
	}
	return apiErr
}

func newLabLockDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "locks")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod lock dir: %v", err)
	}
	return dir
}

func runHelperLaunch(bins labBinaries, gen *labGeneration, display *ownedXvfb, lockDir string) (string, error) {
	cmd := exec.Command(bins.helper, "launch",
		"-binary", bins.rbee,
		"-config", gen.configPath,
		"-lock-dir", lockDir,
		"-display", display.display,
	)
	cmd.Env = display.environment()
	combined, err := cmd.CombinedOutput()
	return string(combined), err
}
