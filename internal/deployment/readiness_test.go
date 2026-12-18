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

package deployment

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestD06RWaitReadySharedAbsoluteDeadlineNoLateReady(t *testing.T) {
	t.Run("slow health cannot extend ready", func(t *testing.T) {
		healthStarted := make(chan struct{})
		releaseHealth := make(chan struct{})
		var readyStarted, readyCanceled, readyCompleted atomic.Bool
		readyDone := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				close(healthStarted)
				<-releaseHealth
				w.WriteHeader(http.StatusOK)
			case "/readyz":
				readyStarted.Store(true)
				defer close(readyDone)
				select {
				case <-r.Context().Done():
					readyCanceled.Store(true)
					return
				case <-time.After(80 * time.Millisecond):
					readyCompleted.Store(true)
					w.WriteHeader(http.StatusOK)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.Timeout = 120 * time.Millisecond
		opts.Interval = 5 * time.Millisecond
		opts.RequestTimeout = 300 * time.Millisecond
		resultCh := make(chan ReadinessResult, 1)
		start := time.Now()
		go func() { resultCh <- WaitReady(opts) }()
		select {
		case <-healthStarted:
		case <-time.After(time.Second):
			t.Fatal("health request did not start")
		}
		time.Sleep(90 * time.Millisecond)
		close(releaseHealth)
		var result ReadinessResult
		select {
		case result = <-resultCh:
		case <-time.After(2 * time.Second):
			t.Fatal("WaitReady did not return")
		}
		elapsed := time.Since(start)
		if result.ExitCode == ExitReady || result.Status == "ready" {
			t.Fatalf("late ready returned after shared deadline: %+v elapsed=%s", result, elapsed)
		}
		if !result.TimedOut {
			t.Fatalf("late ready result not marked timed out: %+v", result)
		}
		if readyStarted.Load() {
			select {
			case <-readyDone:
			case <-time.After(2 * time.Second):
				t.Fatal("ready handler did not finish after cancellation")
			}
		}
		if readyCompleted.Load() {
			t.Fatal("ready handler completed successfully after overall deadline")
		}
		if readyStarted.Load() && !readyCanceled.Load() {
			t.Fatal("ready request was not canceled by the shared parent deadline")
		}
		if elapsed > opts.Timeout+500*time.Millisecond {
			t.Fatalf("bounded elapsed time exceeded: %s", elapsed)
		}
	})

	t.Run("slow ready then metrics cannot run or fault past deadline", func(t *testing.T) {
		token := "d06r-metrics-token-0123456789abcdef0123456789"
		var metricsStarted, metricsCanceled, metricsCompleted atomic.Bool
		metricsDone := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				w.WriteHeader(http.StatusOK)
			case "/readyz":
				select {
				case <-time.After(65 * time.Millisecond):
					w.WriteHeader(http.StatusServiceUnavailable)
				case <-r.Context().Done():
				}
			case "/metrics":
				metricsStarted.Store(true)
				defer close(metricsDone)
				select {
				case <-r.Context().Done():
					metricsCanceled.Store(true)
					return
				case <-time.After(70 * time.Millisecond):
					metricsCompleted.Store(true)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("rbee_executor_state{state=\"faulted\"} 1\n"))
				}
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.Timeout = 100 * time.Millisecond
		opts.Interval = 5 * time.Millisecond
		opts.RequestTimeout = 300 * time.Millisecond
		opts.MetricsURL = server.URL + "/metrics"
		opts.MetricsTokenFile = writeTokenFile(t, t.TempDir(), token)
		result := WaitReady(opts)
		if result.ExitCode == ExitFaulted || result.ExitCode == ExitDraining ||
			result.Status == "faulted" || result.Status == "draining" {
			t.Fatalf("late metrics classified state after deadline: %+v", result)
		}
		if !result.TimedOut {
			t.Fatalf("result not marked timed out: %+v", result)
		}
		if metricsStarted.Load() {
			select {
			case <-metricsDone:
			case <-time.After(2 * time.Second):
				t.Fatal("metrics handler did not finish after cancellation")
			}
		}
		if metricsCompleted.Load() {
			t.Fatal("metrics request completed after overall deadline")
		}
		if metricsStarted.Load() && !metricsCanceled.Load() {
			t.Fatal("metrics request was not canceled by the shared parent deadline")
		}
		if strings.Contains(result.String(), token) {
			t.Fatalf("result leaked token: %s", result.String())
		}
	})

	t.Run("slow response body cannot extend total deadline", func(t *testing.T) {
		var readyCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				w.WriteHeader(http.StatusOK)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				select {
				case <-r.Context().Done():
				case <-time.After(120 * time.Millisecond):
					_, _ = w.Write([]byte("slow-body"))
				}
			case "/readyz":
				readyCalls.Add(1)
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.Timeout = 80 * time.Millisecond
		opts.Interval = 5 * time.Millisecond
		opts.RequestTimeout = 300 * time.Millisecond
		start := time.Now()
		result := WaitReady(opts)
		elapsed := time.Since(start)
		if result.ExitCode == ExitReady || result.Status == "ready" {
			t.Fatalf("slow health body produced late ready: %+v", result)
		}
		if !result.TimedOut {
			t.Fatalf("slow body result not timed out: %+v", result)
		}
		if readyCalls.Load() != 0 {
			t.Fatalf("ready request started after health deadline exhaustion: %d", readyCalls.Load())
		}
		if elapsed > opts.Timeout+500*time.Millisecond {
			t.Fatalf("slow body extended bounded elapsed time: %s", elapsed)
		}
	})

	t.Run("no request starts after exhaustion", func(t *testing.T) {
		var requests atomic.Int32
		firstStarted := make(chan struct{})
		var once atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if once.CompareAndSwap(false, true) {
				close(firstStarted)
			}
			<-r.Context().Done()
		}))
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.Timeout = 50 * time.Millisecond
		opts.Interval = 5 * time.Millisecond
		opts.RequestTimeout = 200 * time.Millisecond
		resultCh := make(chan ReadinessResult, 1)
		go func() { resultCh <- WaitReady(opts) }()
		select {
		case <-firstStarted:
		case <-time.After(time.Second):
			t.Fatal("first request did not start")
		}
		select {
		case result := <-resultCh:
			if !result.TimedOut || result.ExitCode == ExitReady {
				t.Fatalf("blocked request result = %+v", result)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("WaitReady did not return after deadline")
		}
		count := requests.Load()
		time.Sleep(80 * time.Millisecond)
		if got := requests.Load(); got != count || got != 1 {
			t.Fatalf("requests after deadline: before=%d after=%d, want 1", count, got)
		}
	})
}

func TestD06RWaitReadySameOriginLoopbackAndProfileValidation(t *testing.T) {
	var foreignHits atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("credentials sent to rejected foreign metrics endpoint")
		}
		_, _ = w.Write([]byte("rbee_executor_state{state=\"faulted\"} 1\n"))
	}))
	defer foreign.Close()
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/readyz":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer base.Close()
	tokenPath := writeTokenFile(t, t.TempDir(), "d06r-valid-token-0123456789abcdef")

	invalidCases := []struct {
		name string
		opts ReadinessOptions
		want string
	}{
		{name: "cross port metrics", opts: ReadinessOptions{BaseURL: base.URL, MetricsURL: foreign.URL + "/metrics", MetricsTokenFile: tokenPath, Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "metrics URL"},
		{name: "cross host nonloopback", opts: ReadinessOptions{BaseURL: "https://192.0.2.1:3000", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "base URL"},
		{name: "localhost alias", opts: ReadinessOptions{BaseURL: "http://localhost:3000", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "base URL"},
		{name: "other loopback alias", opts: ReadinessOptions{BaseURL: "http://127.0.0.2:3000", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "base URL"},
		{name: "scheme downgrade", opts: ReadinessOptions{BaseURL: "https://127.0.0.1:3000", MetricsURL: "http://127.0.0.1:3000/metrics", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "metrics URL"},
		{name: "scheme upgrade", opts: ReadinessOptions{BaseURL: "http://127.0.0.1:3000", MetricsURL: "https://127.0.0.1:3000/metrics", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "metrics URL"},
		{name: "wrong metrics path", opts: ReadinessOptions{BaseURL: base.URL, MetricsURL: base.URL + "/other", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "metrics URL"},
		{name: "metrics trailing slash", opts: ReadinessOptions{BaseURL: base.URL, MetricsURL: base.URL + "/metrics/", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "metrics URL"},
		{name: "metrics query", opts: ReadinessOptions{BaseURL: base.URL, MetricsURL: base.URL + "/metrics?x=1", MetricsTokenFile: tokenPath, Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "metrics URL"},
		{name: "base path", opts: ReadinessOptions{BaseURL: base.URL + "/api", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "base URL"},
		{name: "mixed plaintext TLS material", opts: ReadinessOptions{BaseURL: base.URL, CAFile: "/missing-ca", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "plaintext"},
		{name: "mixed mTLS bearer", opts: ReadinessOptions{BaseURL: "https://127.0.0.1:3000", CertFile: "/c", KeyFile: "/k", MetricsURL: "https://127.0.0.1:3000/metrics", MetricsTokenFile: tokenPath, Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second}, want: "must not be combined"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			result := WaitReady(tc.opts)
			if result.Status != "error" || result.ExitCode != ExitError {
				t.Fatalf("result = %+v, want setup error", result)
			}
			if !strings.Contains(result.Detail, tc.want) {
				t.Fatalf("detail = %q, want %q", result.Detail, tc.want)
			}
		})
	}
	if foreignHits.Load() != 0 {
		t.Fatalf("foreign metrics endpoint received %d request(s)", foreignHits.Load())
	}

	t.Run("valid TLS token same-origin metrics", func(t *testing.T) {
		dir := t.TempDir()
		_, serverCert, _, _, _ := generateReadinessPKI(t, dir)
		token := "d06r-tls-metrics-token-0123456789abcdef"
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				w.WriteHeader(http.StatusOK)
			case "/readyz":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "/metrics":
				if r.Header.Get("Authorization") != "Bearer "+token {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte("rbee_executor_state{state=\"starting\"} 0\nrbee_executor_state{state=\"ready\"} 0\nrbee_executor_state{state=\"draining\"} 0\nrbee_executor_state{state=\"faulted\"} 1\n"))
			default:
				http.NotFound(w, r)
			}
		}))
		server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{serverCert}}
		server.StartTLS()
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.CAFile = caCertFile(dir)
		opts.MetricsURL = server.URL + "/metrics"
		opts.MetricsTokenFile = writeTokenFile(t, t.TempDir(), token)
		result := WaitReady(opts)
		if result.Status != "faulted" || result.ExitCode != ExitFaulted {
			t.Fatalf("valid TLS token result = %+v", result)
		}
		if strings.Contains(result.String(), token) {
			t.Fatalf("result leaked token: %s", result.String())
		}
	})

	t.Run("redirect not followed", func(t *testing.T) {
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()
		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/target", http.StatusFound)
		}))
		defer redirector.Close()
		opts := fastReadiness(redirector.URL)
		opts.Timeout = 150 * time.Millisecond
		opts.RequestTimeout = 100 * time.Millisecond
		result := WaitReady(opts)
		if result.Status != "error" || result.Detail != "redirect_rejected" {
			t.Fatalf("redirect result = %+v, want terminal redirect_rejected", result)
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target received %d request(s)", targetHits.Load())
		}
	})

	t.Run("ipv6 loopback literal accepted when available", func(t *testing.T) {
		listener, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})}
		go func() { _ = server.Serve(listener) }()
		defer server.Close()
		opts := fastReadiness("http://[::1]:" + fmt.Sprint(listener.Addr().(*net.TCPAddr).Port))
		result := WaitReady(opts)
		if result.Status != "ready" || result.ExitCode != ExitReady {
			t.Fatalf("IPv6 loopback result = %+v", result)
		}
	})
}

func TestD06RParseMetricsStateAndAmbiguity(t *testing.T) {
	validOneHot := func(state string) string {
		lines := []string{}
		for _, s := range []string{"starting", "ready", "draining", "faulted"} {
			v := "0"
			if s == state {
				v = "1"
			}
			lines = append(lines, fmt.Sprintf(`rbee_executor_state{state="%s"} %s`, s, v))
		}
		return "# HELP rbee_executor_state fixed\n" + strings.Join(lines, "\n") + "\n"
	}
	for _, state := range []string{"starting", "ready", "draining", "faulted"} {
		if got := parseMetricsState([]byte(validOneHot(state))); got != state {
			t.Fatalf("parseMetricsState(%s one-hot) = %q, want %q", state, got, state)
		}
	}
	if got := parseMetricsState([]byte("rbee_executor_state{state=\"faulted\"} 1\n")); got != "faulted" {
		t.Fatalf("single faulted sample = %q, want faulted", got)
	}
	invalid := map[string]string{
		"empty":            "",
		"all zero":         "rbee_executor_state{state=\"ready\"} 0\nrbee_executor_state{state=\"faulted\"} 0\n",
		"two active":       "rbee_executor_state{state=\"ready\"} 1\nrbee_executor_state{state=\"faulted\"} 1\n",
		"duplicate state":  "rbee_executor_state{state=\"faulted\"} 1\nrbee_executor_state{state=\"faulted\"} 1\n",
		"duplicate zero":   "rbee_executor_state{state=\"ready\"} 0\nrbee_executor_state{state=\"ready\"} 0\nrbee_executor_state{state=\"faulted\"} 1\n",
		"unknown state":    "rbee_executor_state{state=\"bogus\"} 1\n",
		"value two":        "rbee_executor_state{state=\"faulted\"} 2\n",
		"value float":      "rbee_executor_state{state=\"faulted\"} 1.0\n",
		"value nan":        "rbee_executor_state{state=\"faulted\"} NaN\n",
		"missing value":    "rbee_executor_state{state=\"faulted\"}\n",
		"trailing space":   "rbee_executor_state{state=\"faulted\"} 1 \n",
		"malformed family": "rbee_executor_state_extra{state=\"faulted\"} 1\n",
		"embedded value":   "foo rbee_executor_state{state=\"faulted\"} 1\n",
		"leading space":    " rbee_executor_state{state=\"faulted\"} 1\n",
		"over limit body":  strings.Repeat("x", maxMetricsBody+1),
	}
	for name, body := range invalid {
		t.Run(name, func(t *testing.T) {
			if got := parseMetricsState([]byte(body)); got != "" {
				t.Fatalf("parseMetricsState(%s) = %q, want empty/unknown", name, got)
			}
		})
	}

	t.Run("WaitReady ambiguous metrics never fault or leak", func(t *testing.T) {
		token := "d06r-secret-token-0123456789abcdef0123"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				w.WriteHeader(http.StatusOK)
			case "/readyz":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "/metrics":
				if r.Header.Get("Authorization") != "Bearer "+token {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte("# RBEE-RAW-METRICS-MARKER\nrbee_executor_state{state=\"ready\"} 1\nrbee_executor_state{state=\"faulted\"} 1\n"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.Timeout = 120 * time.Millisecond
		opts.Interval = 500 * time.Millisecond
		opts.RequestTimeout = 80 * time.Millisecond
		opts.MetricsURL = server.URL + "/metrics"
		opts.MetricsTokenFile = writeTokenFile(t, t.TempDir(), token)
		result := WaitReady(opts)
		if result.Status != "unready" || result.ExitCode != ExitUnready || !result.TimedOut {
			t.Fatalf("ambiguous metrics result = %+v, want unready timeout", result)
		}
		if result.MetricsState != "" {
			t.Fatalf("ambiguous metrics state = %q, want empty", result.MetricsState)
		}
		if strings.Contains(result.String(), token) || strings.Contains(result.String(), "RBEE-RAW-METRICS-MARKER") {
			t.Fatalf("result leaked secret or raw metrics marker: %s", result.String())
		}
	})
}

func TestD06RProtectedMetricsTokenMaterial(t *testing.T) {
	token := "d06r-valid-token-0123456789abcdef0123"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/readyz":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/metrics":
			if r.Header.Get("Authorization") != "Bearer "+token {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte("rbee_executor_state{state=\"draining\"} 1\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	withTokenFile := func(path string) ReadinessOptions {
		opts := fastReadiness(server.URL)
		opts.Timeout = 200 * time.Millisecond
		opts.Interval = 5 * time.Millisecond
		opts.RequestTimeout = 80 * time.Millisecond
		opts.MetricsURL = server.URL + "/metrics"
		opts.MetricsTokenFile = path
		return opts
	}
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod %s: %v", name, err)
		}
		return p
	}
	valid := write("valid.token", token, 0o600)
	if result := WaitReady(withTokenFile(valid)); result.Status != "draining" || result.ExitCode != ExitDraining {
		t.Fatalf("valid token result = %+v", result)
	}
	if result := WaitReady(withTokenFile(filepath.Join(dir, "missing.token"))); result.Status != "error" {
		t.Fatalf("missing path result = %+v, want error", result)
	}
	validNewline := write("valid-newline.token", token+"\n", 0o400)
	if result := WaitReady(withTokenFile(validNewline)); result.Status != "draining" {
		t.Fatalf("valid trailing-newline token result = %+v", result)
	}
	badMode := write("badmode.token", token, 0o600)
	if err := os.Chmod(badMode, 0o644); err != nil {
		t.Fatalf("chmod bad mode: %v", err)
	}
	if result := WaitReady(withTokenFile(badMode)); result.Status != "error" {
		t.Fatalf("bad mode token accepted: %+v", result)
	}
	empty := write("empty.token", "", 0o600)
	if result := WaitReady(withTokenFile(empty)); result.Status != "error" {
		t.Fatalf("empty token accepted: %+v", result)
	}
	oversized := write("oversized.token", strings.Repeat("a", maxTokenFileSize+1), 0o600)
	if result := WaitReady(withTokenFile(oversized)); result.Status != "error" {
		t.Fatalf("oversized token accepted: %+v", result)
	}
	for name, content := range map[string]string{
		"space":       "bad token",
		"tab":         "bad\ttoken",
		"control":     "bad\x01token",
		"unicode":     "bad-token-\u00a0",
		"interior-nl": "bad\ntoken",
	} {
		p := write("invalid-"+name+".token", content, 0o600)
		if result := WaitReady(withTokenFile(p)); result.Status != "error" {
			t.Fatalf("invalid token %q accepted: %+v", name, result)
		}
	}

	t.Run("trusted restricted regular symlink accepted", func(t *testing.T) {
		target := write("symlink-target.token", token, 0o600)
		link := filepath.Join(dir, "trusted.token")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if result := WaitReady(withTokenFile(link)); result.Status != "draining" || result.ExitCode != ExitDraining {
			t.Fatalf("trusted symlink token result = %+v", result)
		}
	})
	t.Run("dangling symlink rejected", func(t *testing.T) {
		link := filepath.Join(dir, "dangling.token")
		if err := os.Symlink(filepath.Join(dir, "missing-target"), link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if result := WaitReady(withTokenFile(link)); result.Status != "error" {
			t.Fatalf("dangling symlink token accepted: %+v", result)
		}
	})
}
