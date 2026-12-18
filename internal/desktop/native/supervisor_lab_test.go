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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/deployment"
	"github.com/pzaino/RBee/pkg/api"
)

func requireSupervisorLab(t *testing.T) (supervisordPath, supervisorctlPath string) {
	t.Helper()
	if os.Getenv("RBEE_SUPERVISOR_LAB_TEST") != "1" {
		t.Skip("set RBEE_SUPERVISOR_LAB_TEST=1 for the opt-in real Supervisor lab qualification")
	}
	for _, tool := range []string{"Xvfb", "openssl", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("BLOCKED: %s is required for Supervisor lab qualification: %v", tool, err)
		}
	}
	svd, err := exec.LookPath("supervisord")
	if err != nil {
		t.Skipf("BLOCKED: real supervisord is required for D06-T13 Supervisor qualification: %v", err)
	}
	svctl, err := exec.LookPath("supervisorctl")
	if err != nil {
		t.Skipf("BLOCKED: real supervisorctl is required for D06-T13 Supervisor qualification: %v", err)
	}
	return svd, svctl
}

func supervisorLabPython(t *testing.T, supervisordPath string) string {
	t.Helper()
	data, err := os.ReadFile(supervisordPath)
	if err == nil {
		first := strings.SplitN(string(data), "\n", 2)[0]
		if strings.HasPrefix(first, "#!") {
			fields := strings.Fields(strings.TrimPrefix(first, "#!"))
			if len(fields) > 0 {
				if info, statErr := os.Stat(fields[0]); statErr == nil && info.Mode().Perm()&0o111 != 0 {
					return fields[0]
				}
			}
		}
	}
	for _, name := range []string{"python3", "python"} {
		if path, lookErr := exec.LookPath(name); lookErr == nil {
			return path
		}
	}
	t.Fatal("could not locate Python interpreter for Supervisor config parser verification")
	return ""
}

func readSupervisorExample(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(labRepoRoot(t), "deploy", "supervisord-rbee.conf.example"))
	if err != nil {
		t.Fatalf("read supervisor example: %v", err)
	}
	return string(data)
}

func shortLabDir(t *testing.T, prefix string) string {
	t.Helper()
	base := os.Getenv("TMPDIR")
	if base == "" {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, prefix)
	if err != nil {
		t.Fatalf("create short lab dir: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("chmod short lab dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func writeLabSupervisorConfig(t *testing.T, text string) string {
	t.Helper()
	dir := shortLabDir(t, "d06rcfg-")
	path := filepath.Join(dir, "supervisord.conf")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write supervisor config: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod supervisor config: %v", err)
	}
	return path
}

func buildMainSupervisorConfig(t *testing.T, bins labBinaries, gen *labGeneration, display *ownedXvfb, lockDir, socketPath, logDir string) string {
	t.Helper()
	current, err := user.Current()
	if err != nil || current.Username == "" {
		t.Fatalf("resolve current user: %v", err)
	}
	text := readSupervisorExample(t)
	replacements := [][2]string{
		{"/run/rbee/supervisor.sock", socketPath},
		{"/run/rbee/supervisord.pid", filepath.Join(filepath.Dir(socketPath), "supervisord.pid")},
		{"/run/rbee/locks", lockDir},
		{"/run/rbee/xauthority", display.authPath},
		{"-display :99", "-display " + display.display},
		{`DISPLAY=":99"`, `DISPLAY="` + display.display + `"`},
		{"/var/log/rbee/supervisord.log", filepath.Join(logDir, "supervisord.log")},
		{"/var/log/rbee/rbee.log", filepath.Join(logDir, "rbee.log")},
		{"childlogdir=/var/log/rbee", "childlogdir=" + logDir},
		{"/opt/rbee/bin/rbee-deploy", bins.helper},
		{"/opt/rbee/bin/rbee", bins.rbee},
		{"/etc/rbee/rbee/config.json", gen.configPath},
		{"directory=/opt/rbee", "directory=" + filepath.Dir(bins.rbee)},
		{"user=rbee", "user=" + current.Username},
		{"stdout_logfile_maxbytes=5MB", "stdout_logfile_maxbytes=1KB"},
		{"stdout_logfile_backups=3", "stdout_logfile_backups=2"},
	}
	for _, pair := range replacements {
		if !strings.Contains(text, pair[0]) {
			t.Fatalf("supervisor example template no longer contains %q", pair[0])
		}
		text = strings.ReplaceAll(text, pair[0], pair[1])
	}
	for _, secret := range gen.secretStrings(t) {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatal("generated supervisor config leaked credential material")
		}
	}
	return writeLabSupervisorConfig(t, text)
}

func buildFailureSupervisorConfig(t *testing.T, bins labBinaries, display *ownedXvfb, lockDir, socketPath, logDir string) string {
	t.Helper()
	current, err := user.Current()
	if err != nil || current.Username == "" {
		t.Fatalf("resolve current user: %v", err)
	}
	missingConfig := filepath.Join(t.TempDir(), "missing-rbee-config.json")
	text := readSupervisorExample(t)
	replacements := [][2]string{
		{"/run/rbee/supervisor.sock", socketPath},
		{"/run/rbee/supervisord.pid", filepath.Join(filepath.Dir(socketPath), "supervisord.pid")},
		{"/run/rbee/locks", lockDir},
		{"/run/rbee/xauthority", display.authPath},
		{"-display :99", "-display " + display.display},
		{`DISPLAY=":99"`, `DISPLAY="` + display.display + `"`},
		{"/var/log/rbee/supervisord.log", filepath.Join(logDir, "supervisord.log")},
		{"/var/log/rbee/rbee.log", filepath.Join(logDir, "rbee.log")},
		{"childlogdir=/var/log/rbee", "childlogdir=" + logDir},
		{"/opt/rbee/bin/rbee-deploy", bins.helper},
		{"/opt/rbee/bin/rbee", bins.rbee},
		{"/etc/rbee/rbee/config.json", missingConfig},
		{"directory=/opt/rbee", "directory=" + filepath.Dir(bins.rbee)},
		{"user=rbee", "user=" + current.Username},
	}
	for _, pair := range replacements {
		text = strings.ReplaceAll(text, pair[0], pair[1])
	}
	return writeLabSupervisorConfig(t, text)
}

func buildStubbornSupervisorConfig(t *testing.T, scriptPath, socketPath, logDir string) string {
	t.Helper()
	current, err := user.Current()
	if err != nil || current.Username == "" {
		t.Fatalf("resolve current user: %v", err)
	}
	config := fmt.Sprintf(`[unix_http_server]
file=%s
chmod=0700

[supervisord]
logfile=%s
logfile_maxbytes=1MB
logfile_backups=2
pidfile=%s
childlogdir=%s
umask=077

[supervisorctl]
serverurl=unix://%s

[rpcinterface:supervisor]
supervisor.rpcinterface_factory = supervisor.rpcinterface:make_main_rpcinterface

[program:stubborn]
command=%s
user=%s
autostart=false
autorestart=false
startretries=0
startsecs=1
stopsignal=TERM
stopwaitsecs=1
stopasgroup=false
killasgroup=false
stdout_logfile=%s
stdout_logfile_maxbytes=1MB
stdout_logfile_backups=2
redirect_stderr=true
`,
		socketPath,
		filepath.Join(logDir, "supervisord.log"),
		filepath.Join(filepath.Dir(socketPath), "supervisord.pid"),
		logDir,
		socketPath,
		scriptPath,
		current.Username,
		filepath.Join(logDir, "stubborn.log"),
	)
	return writeLabSupervisorConfig(t, config)
}

type labSupervisor struct {
	t                 *testing.T
	supervisordPath   string
	supervisorctlPath string
	configPath        string
	socketPath        string
	logPath           string
	consolePath       string
	cmd               *exec.Cmd
	done              chan struct{}
	mu                sync.Mutex
	waitErr           error
	tracked           map[int][]string
}

func startLabSupervisor(t *testing.T, supervisordPath, supervisorctlPath, configPath, socketPath, logPath, consolePath string) *labSupervisor {
	t.Helper()
	console, err := os.OpenFile(consolePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open supervisor console log: %v", err)
	}
	cmd := exec.Command(supervisordPath, "-n", "-c", configPath)
	cmd.Env = append(filterDisplayEnv(os.Environ()), "DISPLAY=", "XAUTHORITY=")
	cmd.Stdout = console
	cmd.Stderr = console
	if err := cmd.Start(); err != nil {
		_ = console.Close()
		t.Fatalf("start supervisord: %v", err)
	}
	_ = console.Close()
	instance := &labSupervisor{
		t:                 t,
		supervisordPath:   supervisordPath,
		supervisorctlPath: supervisorctlPath,
		configPath:        configPath,
		socketPath:        socketPath,
		logPath:           logPath,
		consolePath:       consolePath,
		cmd:               cmd,
		done:              make(chan struct{}),
		tracked:           make(map[int][]string),
	}
	go func() {
		err := cmd.Wait()
		instance.mu.Lock()
		instance.waitErr = err
		instance.mu.Unlock()
		close(instance.done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-instance.done:
			t.Fatalf("supervisord exited before control socket appeared: %v\nconsole=%s\nlog=%s", instance.waitError(), readFileIfExists(consolePath), readFileIfExists(logPath))
		default:
		}
		if info, err := os.Stat(socketPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if info, err := os.Stat(socketPath); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("supervisor control socket did not appear: %s console=%s log=%s", socketPath, readFileIfExists(consolePath), readFileIfExists(logPath))
	}
	t.Cleanup(instance.cleanup)
	return instance
}

func readFileIfExists(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(data)
}

func (s *labSupervisor) waitError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitErr
}

func (s *labSupervisor) trackPID(pid int, markers ...string) {
	if pid <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(markers) > 0 {
		s.tracked[pid] = append([]string(nil), markers...)
		return
	}
	if _, exists := s.tracked[pid]; !exists {
		s.tracked[pid] = nil
	}
}

func (s *labSupervisor) runCtl(timeout time.Duration, args ...string) (string, int, error) {
	return s.runCtlNoHelper(timeout, args...)
}

func (s *labSupervisor) runCtlNoHelper(timeout time.Duration, args ...string) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	full := append([]string{"-c", s.configPath}, args...)
	cmd := exec.CommandContext(ctx, s.supervisorctlPath, full...)
	cmd.Env = append(filterDisplayEnv(os.Environ()), "DISPLAY=", "XAUTHORITY=")
	output, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	return string(output), code, err
}

func (s *labSupervisor) waitDone(timeout time.Duration) bool {
	select {
	case <-s.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func ownedRuntimePIDMatches(pid int, markers []string) bool {
	if pid <= 0 {
		return false
	}
	exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	cmdline := readFileIfExists(fmt.Sprintf("/proc/%d/cmdline", pid))
	for _, marker := range markers {
		if marker == "" {
			continue
		}
		if exe != "" && (exe == marker || strings.HasPrefix(exe, marker+" ")) {
			return true
		}
		if strings.Contains(cmdline, marker) {
			return true
		}
	}
	return false
}

func (s *labSupervisor) killTracked() {
	s.mu.Lock()
	tracked := make(map[int][]string, len(s.tracked))
	for pid, markers := range s.tracked {
		tracked[pid] = append([]string(nil), markers...)
	}
	s.mu.Unlock()
	for pid, markers := range tracked {
		if !ownedRuntimePIDMatches(pid, markers) {
			continue
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func (s *labSupervisor) cleanup() {
	// Best effort: stop any running configured program before shutting down
	// the owned supervisord process. Every PID is verified against an owned
	// binary/config path before a forceful kill.
	for _, program := range []string{"rbee", "stubborn"} {
		output, _, _ := s.runCtlNoHelper(500*time.Millisecond, "pid", program)
		if pid, err := strconv.Atoi(strings.TrimSpace(output)); err == nil && pid > 0 {
			s.trackPID(pid)
		}
	}
	if s.cmd != nil && s.cmd.Process != nil {
		s.trackPID(s.cmd.Process.Pid, s.supervisordPath)
	}
	_, _, _ = s.runCtlNoHelper(1500*time.Millisecond, "shutdown")
	if s.waitDone(2500 * time.Millisecond) {
		s.killTracked()
		return
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(syscall.SIGTERM)
		if !s.waitDone(1500 * time.Millisecond) {
			_ = s.cmd.Process.Kill()
			_ = s.waitDone(1500 * time.Millisecond)
		}
	}
	s.killTracked()
}

func (s *labSupervisor) status(program string) (state string, output string, code int) {
	output, code, _ = s.runCtl(3*time.Second, "status", program)
	fields := strings.Fields(output)
	if len(fields) >= 2 && fields[0] == program {
		state = fields[1]
	}
	return state, output, code
}

func (s *labSupervisor) waitState(program, want string, timeout time.Duration) string {
	t := s.t
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		state, output, _ := s.status(program)
		last = output
		if state == want {
			return output
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("supervisor program %s did not reach %s: last=%q log=%s", program, want, last, readFileIfExists(s.logPath))
	return ""
}

func waitSupervisorLogContains(t *testing.T, path, needle string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = readFileIfExists(path)
		if strings.Contains(last, needle) {
			return last
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("supervisor log %s did not contain %q within %s:\n%s", path, needle, timeout, last)
	return ""
}

func supervisorLogPID(t *testing.T, logData, program string) int {
	t.Helper()
	pattern := regexp.MustCompile(`spawned: '` + regexp.QuoteMeta(program) + `' with pid (\d+)`)
	matches := pattern.FindAllStringSubmatch(logData, -1)
	if len(matches) == 0 {
		t.Fatalf("supervisor log has no spawn PID for %s:\n%s", program, logData)
	}
	pid, err := strconv.Atoi(matches[len(matches)-1][1])
	if err != nil || pid <= 0 {
		t.Fatalf("invalid supervisor spawn PID %q", matches[len(matches)-1][1])
	}
	return pid
}

func supervisorLogSpawnCount(logData, program string) int {
	pattern := regexp.MustCompile(`spawned: '` + regexp.QuoteMeta(program) + `' with pid \d+`)
	return len(pattern.FindAllString(logData, -1))
}

func supervisorLogExitLines(logData, program string) []string {
	var lines []string
	for _, line := range strings.Split(logData, "\n") {
		if strings.Contains(line, "exited: "+program+" ") || strings.Contains(line, "exited: '"+program+"'") ||
			strings.Contains(line, "stopped: "+program+" ") || strings.Contains(line, "stopped: '"+program+"'") ||
			strings.Contains(line, "gave up: "+program+" ") || strings.Contains(line, "gave up: '"+program+"'") {
			lines = append(lines, line)
		}
	}
	return lines
}

func parseSupervisorConfig(t *testing.T, supervisordPath, configPath string) map[string]any {
	t.Helper()
	python := supervisorLabPython(t, supervisordPath)
	script := `import json, socket, sys
from importlib.metadata import version
from supervisor.options import ServerOptions
opts = ServerOptions()
opts.realize(['-c', sys.argv[1], '-n'])
s = opts.configroot.supervisord
processes = []
for group in opts.process_group_configs:
    for pc in group.process_configs:
        env = getattr(pc, 'environment', {}) or {}
        processes.append({
            'name': pc.name,
            'uid': pc.uid,
            'command': pc.command,
            'directory': pc.directory or '',
            'priority': pc.priority,
            'autostart': bool(pc.autostart),
            'autorestart': pc.autorestart if isinstance(pc.autorestart, bool) else str(pc.autorestart),
            'startsecs': pc.startsecs,
            'startretries': pc.startretries,
            'stopsignal': int(pc.stopsignal),
            'stopwaitsecs': pc.stopwaitsecs,
            'stopasgroup': bool(pc.stopasgroup),
            'killasgroup': bool(pc.killasgroup),
            'stdout_logfile': pc.stdout_logfile or '',
            'stdout_logfile_maxbytes': pc.stdout_logfile_maxbytes,
            'stdout_logfile_backups': pc.stdout_logfile_backups,
            'redirect_stderr': bool(pc.redirect_stderr),
            'environment': {str(k): str(v) for k, v in env.items()},
        })
servers = []
for config in opts.server_configs:
    servers.append({
        'section': config.get('section') or '',
        'family': int(config.get('family', -1)),
        'file': config.get('file') or '',
        'chmod': int(config.get('chmod', 0)),
    })
print(json.dumps({
    'version': version('supervisor'),
    'supervisord': {
        'logfile': s.logfile or '',
        'logfile_maxbytes': s.logfile_maxbytes,
        'logfile_backups': s.logfile_backups,
        'pidfile': s.pidfile or '',
        'childlogdir': s.childlogdir or '',
        'umask': int(s.umask, 8) if isinstance(s.umask, str) else int(s.umask),
        'nodaemon': bool(opts.nodaemon or s.nodaemon),
        'user': s.user or '',
    },
    'unix_family': int(socket.AF_UNIX),
    'inet_family': int(socket.AF_INET),
    'servers': servers,
    'processes': processes,
}, sort_keys=True))
`
	cmd := exec.Command(python, "-c", script, configPath)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("supervisor parsed-config verification failed: %v\n%s", err, output)
	}
	var parsed map[string]any
	if err := json.Unmarshal(output, &parsed); err != nil {
		t.Fatalf("decode supervisor parsed config: %v\n%s", err, output)
	}
	return parsed
}

func jsonNumber(t *testing.T, value any) int64 {
	t.Helper()
	number, ok := value.(float64)
	if !ok {
		t.Fatalf("JSON value %#v is not a number", value)
	}
	return int64(number)
}

func directRBeeHTTP(t *testing.T, method, rawURL, token, leaseID, requestID, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new raw request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if leaseID != "" {
		req.Header.Set(api.LeaseHeader, leaseID)
	}
	if requestID != "" {
		req.Header.Set(api.RequestIDHeader, requestID)
	}
	httpClient := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	defer httpClient.CloseIdleConnections()
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("raw HTTP request %s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		t.Fatalf("read raw HTTP response: %v", err)
	}
	return resp.StatusCode, data
}

func portClosed(port int) bool {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 150*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return false
	}
	return true
}

func assertPIDGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("owned process PID %d still present after %s", pid, timeout)
}

func TestD06RSupervisorLabLifecycleAndPolicy(t *testing.T) {
	supervisordPath, supervisorctlPath := requireSupervisorLab(t)
	bins := buildLabBinaries(t)
	displayA := startOwnedXvfb(t, reserveLabDisplay(t))
	displayB := startOwnedXvfb(t, reserveLabDisplay(t))
	lockDir := newLabLockDir(t)
	portA := freeLabPort(t)
	genA := provisionLab(t, "local_token", "vdi-supervisor-a", portA, 15)
	runDir := shortLabDir(t, "d06rrun-")
	logDir := shortLabDir(t, "d06rlog-")
	socketA := filepath.Join(runDir, "supervisor.sock")
	supervisorLogA := filepath.Join(logDir, "supervisord.log")
	consoleLogA := filepath.Join(logDir, "supervisord.console.log")
	configA := buildMainSupervisorConfig(t, bins, genA, displayA, lockDir, socketA, logDir)

	parsedA := parseSupervisorConfig(t, supervisordPath, configA)
	if parsedA["version"] != "4.2.5" {
		t.Fatalf("parsed Supervisor version = %v, want 4.2.5", parsedA["version"])
	}
	superd := parsedA["supervisord"].(map[string]any)
	if superd["logfile"] != supervisorLogA || jsonNumber(t, superd["logfile_maxbytes"]) != 10*1024*1024 ||
		jsonNumber(t, superd["logfile_backups"]) != 3 || superd["childlogdir"] != logDir ||
		jsonNumber(t, superd["umask"]) != 0o077 || superd["nodaemon"] != true {
		t.Fatalf("parsed supervisord directives = %#v", superd)
	}
	servers, ok := parsedA["servers"].([]any)
	if !ok || len(servers) != 1 {
		t.Fatalf("parsed supervisor servers = %#v, want exactly one Unix server", parsedA["servers"])
	}
	uni := servers[0].(map[string]any)
	if jsonNumber(t, uni["family"]) != jsonNumber(t, parsedA["unix_family"]) || uni["file"] != socketA ||
		jsonNumber(t, uni["chmod"]) != 0o700 {
		t.Fatalf("parsed unix supervisor server = %#v", uni)
	}
	for _, line := range strings.Split(readFileIfExists(configA), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, ";") && !strings.HasPrefix(trimmed, "#") &&
			strings.Contains(strings.ToLower(trimmed), "inet_http_server") {
			t.Fatal("generated config unexpectedly configures inet_http_server")
		}
	}
	processes, ok := parsedA["processes"].([]any)
	if !ok || len(processes) != 1 {
		t.Fatalf("parsed supervisor processes = %#v", parsedA["processes"])
	}
	program := processes[0].(map[string]any)
	current, _ := user.Current()
	if program["name"] != "rbee" || program["uid"] != float64(os.Geteuid()) ||
		program["directory"] != filepath.Dir(bins.rbee) || program["autostart"] != false ||
		program["autorestart"] != false || jsonNumber(t, program["startsecs"]) != 2 ||
		jsonNumber(t, program["startretries"]) != 0 || jsonNumber(t, program["stopwaitsecs"]) != 45 ||
		jsonNumber(t, program["stopsignal"]) != int64(syscall.SIGTERM) ||
		program["stopasgroup"] != false || program["killasgroup"] != false ||
		jsonNumber(t, program["priority"]) != 999 || program["stdout_logfile"] != filepath.Join(logDir, "rbee.log") ||
		jsonNumber(t, program["stdout_logfile_maxbytes"]) != 1024 || jsonNumber(t, program["stdout_logfile_backups"]) != 2 ||
		program["redirect_stderr"] != true {
		t.Fatalf("parsed program directives = %#v (current user %v)", program, current)
	}
	command, _ := program["command"].(string)
	if !strings.Contains(command, bins.helper+" launch -binary "+bins.rbee+" -config "+genA.configPath+" -lock-dir "+lockDir+" -display "+displayA.display) {
		t.Fatalf("parsed program command = %q", command)
	}
	env, _ := program["environment"].(map[string]any)
	if env["DISPLAY"] != displayA.display || env["XAUTHORITY"] != displayA.authPath {
		t.Fatalf("parsed program environment = %#v", env)
	}
	if info, err := os.Stat(configA); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("generated config permissions = %v, %v", info, err)
	}

	supA := startLabSupervisor(t, supervisordPath, supervisorctlPath, configA, socketA, supervisorLogA, consoleLogA)
	if info, err := os.Stat(socketA); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("supervisor control socket permissions = %v, %v", info, err)
	}
	t.Logf("supervisor parsed policy: version=%v stopwaitsecs=%v startsecs=%v startretries=%v autostart=%v autorestart=%v control_socket=%s",
		parsedA["version"], jsonNumber(t, program["stopwaitsecs"]), jsonNumber(t, program["startsecs"]),
		jsonNumber(t, program["startretries"]), program["autostart"], program["autorestart"], uni["file"])

	// autostart=false: no child is spawned before explicit start.
	state, output, _ := supA.status("rbee")
	if state != "STOPPED" {
		t.Fatalf("program before explicit start = %q (code_log=%s), want STOPPED", output, readFileIfExists(supervisorLogA))
	}
	if pidOut, _, _ := supA.runCtl(2*time.Second, "pid", "rbee"); strings.TrimSpace(pidOut) != "0" {
		t.Fatalf("autostart=false program has PID %q", pidOut)
	}
	if !portClosed(portA) {
		t.Fatalf("management port %d is open before start", portA)
	}

	// External display gate: prepared socket/auth/lock dir before explicit start.
	if info, err := os.Lstat(fmt.Sprintf("/tmp/.X11-unix/X%d", displayA.number)); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("owned display socket gate invalid: %v %v", info, err)
	}
	if info, err := os.Stat(displayA.authPath); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("owned Xauthority gate invalid: %v %v", info, err)
	}
	if info, err := os.Stat(lockDir); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("owned lock directory gate invalid: %v %v", info, err)
	}

	// Explicit start after gate. Observe ready before Supervisor's startsecs
	// can mark the process RUNNING, proving RUNNING != readiness.
	startResult := make(chan struct {
		output string
		code   int
		err    error
	}, 1)
	startBegin := time.Now()
	go func() {
		out, code, err := supA.runCtl(10*time.Second, "start", "rbee")
		startResult <- struct {
			output string
			code   int
			err    error
		}{out, code, err}
	}()
	logAfterSpawn := waitSupervisorLogContains(t, supervisorLogA, "spawned: 'rbee' with pid", 4*time.Second)
	pidA := supervisorLogPID(t, logAfterSpawn, "rbee")
	supA.trackPID(pidA, bins.rbee, bins.helper)
	// Let the wrapper exec complete, then verify the child executable is the
	// shipped RBee binary and runs as the configured service user.
	deadlineExec := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadlineExec) {
		if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pidA)); err == nil && exe == bins.rbee {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pidA)); err != nil || exe != bins.rbee {
		t.Fatalf("supervisor child /proc/%d/exe = %q, %v; want shipped %s", pidA, exe, err, bins.rbee)
	}
	statusData, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pidA))
	if err != nil || !strings.Contains(string(statusData), fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d", os.Geteuid(), os.Geteuid(), os.Geteuid(), os.Geteuid())) {
		t.Fatalf("supervisor child uid mismatch: %v\n%s", err, statusData)
	}

	readyResult := deployment.WaitReady(genA.readinessOptions(15*time.Second, pidA))
	if readyResult.ExitCode != deployment.ExitReady {
		t.Fatalf("WaitReady under Supervisor = %s\nsupervisor log:\n%s", readyResult.String(), readFileIfExists(supervisorLogA))
	}
	readyElapsed := time.Since(startBegin)
	stateAtReady, outputAtReady, _ := supA.status("rbee")
	if stateAtReady != "STARTING" {
		t.Fatalf("program state when independent readiness succeeded = %q, want STARTING to prove RUNNING != readiness; startsecs=2", outputAtReady)
	}
	t.Logf("supervisor readiness observed while state=%s elapsed=%s", stateAtReady, readyElapsed)
	select {
	case result := <-startResult:
		if result.err != nil || result.code != 0 || !strings.Contains(result.output, "started") {
			t.Fatalf("supervisorctl start result = code=%d err=%v output=%q", result.code, result.err, result.output)
		}
	case <-time.After(8 * time.Second):
		t.Fatalf("supervisorctl start did not finish after startsecs: log=%s", readFileIfExists(supervisorLogA))
	}
	stateRunning, outputRunning, _ := supA.status("rbee")
	if stateRunning != "RUNNING" || !strings.Contains(outputRunning, strconv.Itoa(pidA)) {
		t.Fatalf("program after startsecs = %q, log=%s", outputRunning, readFileIfExists(supervisorLogA))
	}

	// Verified ready/identity/lease/native smoke through the shipped binary.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	receiverA, _ := openKeyReceiver(t, displayA)
	sourceA := connEventSource{conn: receiverA}
	engine := genA.client(t, "engine")
	caps, err := engine.Capabilities(ctx)
	if err != nil || caps.DesktopID != genA.desktop || caps.InstanceID == "" {
		t.Fatalf("Supervisor-managed capabilities = %#v, %v", caps, err)
	}
	leaseA, err := engine.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("Supervisor-managed AcquireLease: %v", err)
	}
	boundA, err := engine.WithLeaseBinding(leaseA)
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}
	geometryA, err := boundA.Geometry(ctx)
	if err != nil || geometryA.DesktopID != genA.desktop || geometryA.InstanceID != caps.InstanceID ||
		geometryA.DisplayBounds.Width != 800 || geometryA.DisplayBounds.Height != 600 {
		t.Fatalf("Supervisor-managed geometry = %#v, %v", geometryA, err)
	}
	focusA, err := boundA.Focus(ctx)
	if err != nil || focusA.FocusState != "known" || focusA.FocusToken == nil || *focusA.FocusToken == "" {
		t.Fatalf("Supervisor-managed focus = %#v, %v", focusA, err)
	}
	oldFocusToken := *focusA.FocusToken
	if _, err := boundA.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "supervisor-graceful-request"); err != nil {
		t.Fatalf("Supervisor-managed click: %v", err)
	}
	if !waitForButtonPress(t, receiverA, 2*time.Second) {
		t.Fatal("Supervisor-managed RBee did not deliver native click event")
	}
	requireDrain(t, sourceA, 30*time.Millisecond, time.Second)
	if _, err := boundA.ReleaseLease(ctx, leaseA.LeaseID); err != nil {
		t.Fatalf("Supervisor-managed release: %v", err)
	}
	oldInstance := caps.InstanceID
	oldLease := leaseA.LeaseID
	oldRequestID := "supervisor-graceful-request"

	// Competing same-display launch and distinct display allowance.
	genCompeting := provisionLab(t, "local_token", "vdi-supervisor-competing", freeLabPort(t), 15)
	competingOut, competingErr := runHelperLaunch(bins, genCompeting, displayA, lockDir)
	if competingErr == nil || !strings.Contains(competingOut, "already owned") {
		t.Fatalf("same-display competing launch under Supervisor not refused: err=%v out=%q", competingErr, competingOut)
	}
	if !portClosed(genCompeting.port) {
		t.Fatalf("competing same-display launch opened port %d", genCompeting.port)
	}
	portB := freeLabPort(t)
	genB := provisionLab(t, "local_token", "vdi-supervisor-b", portB, 15)
	serverB := startLabServer(t, bins, genB, displayB, lockDir)
	serverB.waitReady(t, 10*time.Second)
	engineB := genB.client(t, "engine")
	capsB, err := engineB.Capabilities(ctx)
	if err != nil || capsB.DesktopID != genB.desktop || capsB.InstanceID == caps.InstanceID {
		t.Fatalf("distinct display capabilities = %#v, %v", capsB, err)
	}
	if code := serverB.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("distinct display graceful exit = %d", code)
	}

	// Graceful stop via Supervisor: old process must actually exit with
	// status 0 (captured in Supervisor log), be gone before replacement and
	// release the lock/listener.
	stopBegin := time.Now()
	stopOut, stopCode, stopErr := supA.runCtl(10*time.Second, "stop", "rbee")
	if stopErr != nil || stopCode != 0 || !strings.Contains(stopOut, "stopped") {
		t.Fatalf("supervisorctl stop = code=%d err=%v output=%q", stopCode, stopErr, stopOut)
	}
	stopElapsed := time.Since(stopBegin)
	if stopElapsed > 10*time.Second {
		t.Fatalf("graceful Supervisor stop exceeded bound: %s", stopElapsed)
	}
	stateStopped, outputStopped, _ := supA.status("rbee")
	if stateStopped == "RUNNING" {
		t.Fatalf("program still RUNNING after stop: %q", outputStopped)
	}
	logAfterStop := readFileIfExists(supervisorLogA)
	if !strings.Contains(logAfterStop, "exited: rbee (exit status 0; expected)") &&
		!strings.Contains(logAfterStop, "stopped: rbee (exit status 0") &&
		!strings.Contains(logAfterStop, "exit status 0") {
		t.Fatalf("Supervisor log lacks actual child exit status 0 after graceful stop:\n%s", logAfterStop)
	}
	assertPIDGone(t, pidA, 3*time.Second)
	if !portClosed(portA) {
		t.Fatalf("management port %d still open after graceful stop", portA)
	}
	pidOut, _, _ := supA.runCtl(2*time.Second, "pid", "rbee")
	if strings.TrimSpace(pidOut) != "0" {
		t.Fatalf("supervisorctl pid after stop = %q, want 0", pidOut)
	}
	t.Logf("graceful stop elapsed=%s state=%s logExitLines=%q", stopElapsed, stateStopped, supervisorLogExitLines(logAfterStop, "rbee"))

	// Explicit new start after old process is gone: new identity, old lease
	// and outcome are invalid, old focus token is stale, fresh lease works.
	start2Out, start2Code, start2Err := supA.runCtl(10*time.Second, "start", "rbee")
	if start2Err != nil || start2Code != 0 || !strings.Contains(start2Out, "started") {
		t.Fatalf("second explicit start = code=%d err=%v output=%q", start2Code, start2Err, start2Out)
	}
	logAfterStart2 := readFileIfExists(supervisorLogA)
	pid2 := supervisorLogPID(t, logAfterStart2, "rbee")
	supA.trackPID(pid2, bins.rbee, bins.helper)
	if pid2 == pidA {
		t.Fatalf("replacement reused old PID %d", pid2)
	}
	ready2 := deployment.WaitReady(genA.readinessOptions(15*time.Second, pid2))
	if ready2.ExitCode != deployment.ExitReady {
		t.Fatalf("replacement WaitReady = %s", ready2.String())
	}
	engine2 := genA.client(t, "engine")
	caps2, err := engine2.Capabilities(ctx)
	if err != nil || caps2.InstanceID == oldInstance || caps2.DesktopID != genA.desktop {
		t.Fatalf("replacement capabilities = %#v, %v", caps2, err)
	}
	oldLeaseClient, err := engine2.WithLease(oldLease)
	if err != nil {
		t.Fatalf("WithLease old: %v", err)
	}
	if _, err := oldLeaseClient.ExecuteV2(ctx, api.Command{Action: api.ActionClick}); err == nil {
		t.Fatal("old lease was accepted after Supervisor restart")
	} else {
		assertAPIErrorStatus(t, err, http.StatusConflict)
	}
	if _, err := engine2.Outcome(ctx, oldRequestID); err == nil {
		t.Fatal("old outcome record was retained after Supervisor restart")
	} else {
		assertAPIErrorStatus(t, err, http.StatusNotFound)
	}
	lease2, err := engine2.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("replacement AcquireLease: %v", err)
	}
	bound2, err := engine2.WithLeaseBinding(lease2)
	if err != nil {
		t.Fatalf("replacement WithLeaseBinding: %v", err)
	}
	focus2, err := bound2.Focus(ctx)
	if err != nil || focus2.FocusToken == nil || *focus2.FocusToken == oldFocusToken {
		t.Fatalf("replacement focus = %#v, %v; want different token", focus2, err)
	}
	oldGuard := api.Command{Action: api.ActionType, Value: "x"}
	oldGuard.SetExpectedFocus(oldFocusToken)
	if _, err := bound2.ExecuteV2(ctx, oldGuard); err == nil {
		t.Fatal("old focus token was accepted after Supervisor restart")
	} else {
		assertAPIErrorStatus(t, err, http.StatusConflict)
	}
	if _, err := bound2.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "supervisor-restart-request"); err != nil {
		t.Fatalf("replacement command: %v", err)
	}
	if _, err := bound2.ReleaseLease(ctx, lease2.LeaseID); err != nil {
		t.Fatalf("replacement release: %v", err)
	}

	// Post-running kill: autorestart=false must not restart. Capture actual
	// child exit and listen-port closure, then explicitly reset and restart.
	killPid := pid2
	killInstance := caps2.InstanceID
	if err := syscall.Kill(killPid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill owned Supervisor child %d: %v", killPid, err)
	}
	waitSupervisorLogContains(t, supervisorLogA, "exited: rbee", 3*time.Second)
	assertPIDGone(t, killPid, 3*time.Second)
	stateKilled, outputKilled, _ := supA.status("rbee")
	if stateKilled == "RUNNING" {
		t.Fatalf("killed program still RUNNING: %q", outputKilled)
	}
	if !portClosed(portA) {
		t.Fatalf("management port %d still open after kill", portA)
	}
	logKilled := readFileIfExists(supervisorLogA)
	spawnsAfterKill := supervisorLogSpawnCount(logKilled, "rbee")
	time.Sleep(1500 * time.Millisecond)
	stateAfterWait, outputAfterWait, _ := supA.status("rbee")
	if stateAfterWait == "RUNNING" {
		t.Fatalf("post-kill program auto-restarted: %q", outputAfterWait)
	}
	spawnsAfterKillWait := supervisorLogSpawnCount(readFileIfExists(supervisorLogA), "rbee")
	if spawnsAfterKillWait != spawnsAfterKill {
		t.Fatalf("post-kill Supervisor spawn count changed %d -> %d", spawnsAfterKill, spawnsAfterKillWait)
	}
	if !portClosed(portA) {
		t.Fatalf("management port %d reopened without explicit restart", portA)
	}
	// Reset confirmed: old process gone, display still owned/healthy, lock
	// free for explicit restart. Never auto-recover.
	start3Out, start3Code, start3Err := supA.runCtl(10*time.Second, "start", "rbee")
	if start3Err != nil || start3Code != 0 || !strings.Contains(start3Out, "started") {
		t.Fatalf("explicit restart after kill = code=%d err=%v output=%q", start3Code, start3Err, start3Out)
	}
	logAfterStart3 := readFileIfExists(supervisorLogA)
	pid3 := supervisorLogPID(t, logAfterStart3, "rbee")
	supA.trackPID(pid3, bins.rbee, bins.helper)
	if pid3 == killPid || pid3 == pidA {
		t.Fatalf("post-kill restart reused PID %d", pid3)
	}
	ready3 := deployment.WaitReady(genA.readinessOptions(15*time.Second, pid3))
	if ready3.ExitCode != deployment.ExitReady {
		t.Fatalf("post-kill restart WaitReady = %s", ready3.String())
	}
	engine3 := genA.client(t, "engine")
	caps3, err := engine3.Capabilities(ctx)
	if err != nil || caps3.InstanceID == killInstance || caps3.InstanceID == oldInstance {
		t.Fatalf("post-kill restart capabilities = %#v, %v", caps3, err)
	}
	lease3, err := engine3.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("post-kill restart lease: %v", err)
	}
	bound3, _ := engine3.WithLeaseBinding(lease3)
	if _, err := bound3.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "supervisor-after-kill-request"); err != nil {
		t.Fatalf("post-kill restart command: %v", err)
	}
	if _, err := bound3.ReleaseLease(ctx, lease3.LeaseID); err != nil {
		t.Fatalf("post-kill restart release: %v", err)
	}

	// Bounded log rotation: exercise the parsed child log size/backups and
	// redaction with synthetic wrong credentials.
	wrongToken := "D06R-SUPERVISOR-WRONG-TOKEN-NOT-REAL"
	for i := 0; i < 80; i++ {
		code, _ := directRBeeHTTP(t, http.MethodGet, genA.baseURL+"/v2/capabilities", wrongToken, "", "", "")
		if code != http.StatusUnauthorized && code != http.StatusTooManyRequests {
			t.Fatalf("synthetic wrong-token request status = %d, want 401 or bounded 429", code)
		}
	}
	time.Sleep(200 * time.Millisecond)
	entries, err := os.ReadDir(logDir)
	if err != nil {
		t.Fatalf("read supervisor log dir: %v", err)
	}
	var childLogs []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "rbee.log") {
			info, infoErr := entry.Info()
			if infoErr != nil {
				t.Fatalf("stat child log %s: %v", entry.Name(), infoErr)
			}
			if info.Size() > 1024+512 {
				t.Fatalf("child log %s size %d exceeds bounded rotation limit", entry.Name(), info.Size())
			}
			childLogs = append(childLogs, entry.Name())
		}
	}
	if len(childLogs) < 2 {
		t.Fatalf("Supervisor child log did not rotate at configured 1KB limit: %v", childLogs)
	}
	if len(childLogs) > 3 {
		t.Fatalf("Supervisor child log backups exceeded configured bound: %v", childLogs)
	}
	combinedChildLog := ""
	for _, name := range childLogs {
		combinedChildLog += readFileIfExists(filepath.Join(logDir, name))
	}
	if strings.Contains(combinedChildLog, wrongToken) {
		t.Fatal("Supervisor child log leaked synthetic bearer token")
	}
	assertNoSecretsInText(t, "Supervisor child log", combinedChildLog, genA.secretStrings(t))
	mainLogText := readFileIfExists(supervisorLogA)
	assertNoSecretsInText(t, "Supervisor main log", mainLogText, genA.secretStrings(t))

	// Clean shutdown of the owned main Supervisor instance.
	shutdownOut, shutdownCode, shutdownErr := supA.runCtl(10*time.Second, "shutdown")
	if shutdownErr != nil || shutdownCode != 0 {
		t.Fatalf("supervisorctl shutdown = code=%d err=%v output=%q", shutdownCode, shutdownErr, shutdownOut)
	}
	if !supA.waitDone(5 * time.Second) {
		t.Fatalf("supervisord did not exit after shutdown: console=%s log=%s", readFileIfExists(consoleLogA), mainLogText)
	}
	if !portClosed(portA) {
		t.Fatalf("management port %d still open after Supervisor shutdown", portA)
	}

	// Startup failure does not retry with startretries=0/autorestart=false.
	failLogDir := shortLabDir(t, "d06rflog-")
	failRunDir := shortLabDir(t, "d06rfrun-")
	failSocket := filepath.Join(failRunDir, "supervisor.sock")
	failLog := filepath.Join(failLogDir, "supervisord.log")
	failConfig := buildFailureSupervisorConfig(t, bins, displayA, newLabLockDir(t), failSocket, failLogDir)
	failSup := startLabSupervisor(t, supervisordPath, supervisorctlPath, failConfig, failSocket, failLog, filepath.Join(failLogDir, "supervisord.console.log"))
	startFailOut, _, startFailErr := failSup.runCtl(5*time.Second, "start", "rbee")
	if startFailErr == nil && !strings.Contains(startFailOut, "FATAL") && !strings.Contains(startFailOut, "ERROR") {
		t.Fatalf("startup failure unexpectedly succeeded: %q", startFailOut)
	}
	waitSupervisorLogContains(t, failLog, "spawned: 'rbee' with pid", 3*time.Second)
	deadlineFailure := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadlineFailure) {
		if strings.Contains(readFileIfExists(failLog), "exited: rbee") || strings.Contains(readFileIfExists(failLog), "gave up: rbee") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	failText := readFileIfExists(failLog)
	if supervisorLogSpawnCount(failText, "rbee") != 1 {
		t.Fatalf("startup failure spawned %d times, want exactly 1 (no retry):\n%s", supervisorLogSpawnCount(failText, "rbee"), failText)
	}
	if !strings.Contains(failText, "exit status 1") && !strings.Contains(failText, "exited: rbee") {
		t.Fatalf("startup failure log lacks actual exit result:\n%s", failText)
	}
	time.Sleep(1500 * time.Millisecond)
	failText = readFileIfExists(failLog)
	if got := supervisorLogSpawnCount(failText, "rbee"); got != 1 {
		t.Fatalf("startup failure retried: spawn count %d\n%s", got, failText)
	}
	failState, failStatus, _ := failSup.status("rbee")
	if failState != "FATAL" {
		t.Fatalf("startup failure state = %q (%q), want FATAL", failState, failStatus)
	}
	_, _, _ = failSup.runCtl(3*time.Second, "shutdown")
	if !failSup.waitDone(3 * time.Second) {
		t.Fatalf("failure Supervisor did not shut down")
	}

	// Escalation only after timeout: an owned stubborn fixture ignores TERM;
	// Supervisor must wait stopwaitsecs and then SIGKILL the owned process.
	escLogDir := shortLabDir(t, "d06relog-")
	escRunDir := shortLabDir(t, "d06rerun-")
	scriptPath := filepath.Join(t.TempDir(), "stubborn.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\ntrap '' TERM\nwhile :; do sleep 1; done\n"), 0o700); err != nil {
		t.Fatalf("write stubborn fixture: %v", err)
	}
	if err := os.Chmod(scriptPath, 0o700); err != nil {
		t.Fatalf("chmod stubborn fixture: %v", err)
	}
	escSocket := filepath.Join(escRunDir, "supervisor.sock")
	escLog := filepath.Join(escLogDir, "supervisord.log")
	escConfig := buildStubbornSupervisorConfig(t, scriptPath, escSocket, escLogDir)
	escSup := startLabSupervisor(t, supervisordPath, supervisorctlPath, escConfig, escSocket, escLog, filepath.Join(escLogDir, "supervisord.console.log"))
	startEscOut, startEscCode, startEscErr := escSup.runCtl(5*time.Second, "start", "stubborn")
	if startEscErr != nil || startEscCode != 0 || !strings.Contains(startEscOut, "started") {
		t.Fatalf("stubborn start = code=%d err=%v output=%q", startEscCode, startEscErr, startEscOut)
	}
	waitSupervisorLogContains(t, escLog, "spawned: 'stubborn' with pid", 3*time.Second)
	stubbornPID := supervisorLogPID(t, readFileIfExists(escLog), "stubborn")
	escSup.trackPID(stubbornPID, scriptPath)
	escSup.waitState("stubborn", "RUNNING", 4*time.Second)
	stopEscBegin := time.Now()
	stopEscOut, stopEscCode, stopEscErr := escSup.runCtl(6*time.Second, "stop", "stubborn")
	stopEscElapsed := time.Since(stopEscBegin)
	if stopEscErr != nil || stopEscCode != 0 || !strings.Contains(stopEscOut, "stopped") {
		t.Fatalf("stubborn stop = code=%d err=%v output=%q", stopEscCode, stopEscErr, stopEscOut)
	}
	if stopEscElapsed < 900*time.Millisecond || stopEscElapsed > 5*time.Second {
		t.Fatalf("stubborn stop elapsed = %s, want bounded escalation after stopwaitsecs=1", stopEscElapsed)
	}
	assertPIDGone(t, stubbornPID, 2*time.Second)
	escText := readFileIfExists(escLog)
	if !strings.Contains(escText, "waiting for stubborn to stop") ||
		(!strings.Contains(strings.ToLower(escText), "killing") && !strings.Contains(escText, "SIGKILL")) {
		t.Fatalf("Supervisor escalation log missing timeout/kill evidence:\n%s", escText)
	}
	_, _, _ = escSup.runCtl(3*time.Second, "shutdown")
	if !escSup.waitDone(3 * time.Second) {
		t.Fatalf("escalation Supervisor did not shut down")
	}
	t.Logf("supervisor startup failure: spawns=%d state=%s exits=%q", supervisorLogSpawnCount(failText, "rbee"), failState, supervisorLogExitLines(failText, "rbee"))
	t.Logf("supervisor post-kill no-autorestart: state=%s spawnsBeforeWait=%d spawnsAfterWait=%d", stateAfterWait, spawnsAfterKill, spawnsAfterKillWait)
	t.Logf("supervisor escalation: elapsed=%s exits=%q", stopEscElapsed, supervisorLogExitLines(escText, "stubborn"))

	if evidenceDir := os.Getenv("RBEE_SUPERVISOR_EVIDENCE_DIR"); evidenceDir != "" {
		persistSupervisorLabEvidence(t, evidenceDir, map[string]string{
			"main-config.conf":             readFileIfExists(configA),
			"main-supervisord.log":         readFileIfExists(supervisorLogA),
			"main-supervisord.console.log": readFileIfExists(consoleLogA),
			"fail-config.conf":             readFileIfExists(failConfig),
			"fail-supervisord.log":         readFileIfExists(failLog),
			"escalation-config.conf":       readFileIfExists(escConfig),
			"escalation-supervisord.log":   escText,
		}, parsedA, map[string]string{
			"ready_elapsed":      readyElapsed.String(),
			"ready_state":        stateAtReady,
			"stop_elapsed":       stopElapsed.String(),
			"stop_state":         stateStopped,
			"stop_exit_lines":    strings.Join(supervisorLogExitLines(logAfterStop, "rbee"), "|"),
			"kill_state":         stateKilled,
			"kill_spawns_before": strconv.Itoa(spawnsAfterKill),
			"kill_spawns_after":  strconv.Itoa(spawnsAfterKillWait),
			"post_kill_state":    stateAfterWait,
			"fail_state":         failState,
			"fail_spawns":        strconv.Itoa(supervisorLogSpawnCount(failText, "rbee")),
			"fail_exit_lines":    strings.Join(supervisorLogExitLines(failText, "rbee"), "|"),
			"escalation_elapsed": stopEscElapsed.String(),
			"escalation_exits":   strings.Join(supervisorLogExitLines(escText, "stubborn"), "|"),
		})
		childEntries, _ := os.ReadDir(logDir)
		for _, entry := range childEntries {
			if strings.HasPrefix(entry.Name(), "rbee.log") {
				persistSupervisorLabEvidenceFile(t, evidenceDir, "main-"+entry.Name(), readFileIfExists(filepath.Join(logDir, entry.Name())))
			}
		}
	}
}

func persistSupervisorLabEvidenceFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create supervisor evidence dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatalf("write supervisor evidence %s: %v", name, err)
	}
}

func persistSupervisorLabEvidence(t *testing.T, dir string, files map[string]string, parsed map[string]any, observations map[string]string) {
	t.Helper()
	for name, content := range files {
		persistSupervisorLabEvidenceFile(t, dir, name, content)
	}
	parsedData, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		t.Fatalf("marshal parsed supervisor config: %v", err)
	}
	persistSupervisorLabEvidenceFile(t, dir, "parsed-main-config.json", string(parsedData))
	keys := make([]string, 0, len(observations))
	for key := range observations {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var summary strings.Builder
	for _, key := range keys {
		fmt.Fprintf(&summary, "%s=%s\n", key, observations[key])
	}
	persistSupervisorLabEvidenceFile(t, dir, "observations.txt", summary.String())
}
