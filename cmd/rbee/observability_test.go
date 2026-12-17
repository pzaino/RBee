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
	"bytes"
	"crypto/tls"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/config"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/security"
	serverpkg "github.com/pzaino/RBee/internal/server"
)

type d05UnlimitedMetricsAdmission struct {
	serverpkg.Admission
}

func (d05UnlimitedMetricsAdmission) AllowMetrics(string) bool { return true }

const (
	d05MetricsToken      = "d05-metrics-token-0123456789abcdef0123456789abcdef"
	d05ReaderToken       = "d05-reader-token-0123456789abcdef0123456789abcdef01"
	d05WrongMetricsToken = "d05-wrong-token-0123456789abcdef0123456789abcdef012"
)

func d05MetricsHTTP(t *testing.T, baseURL, bearer string, tlsConfig *tls.Config) (int, http.Header, string, error) {
	t.Helper()
	transport := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		TLSClientConfig:   tlsConfig,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	req, err := http.NewRequest(http.MethodGet, baseURL+"/metrics", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return 0, nil, "", readErr
	}
	return resp.StatusCode, resp.Header, string(body), nil
}

func d05Wait(t *testing.T, timeout time.Duration, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func TestD05MetricsEndpointProfilesAndAuthorization(t *testing.T) {
	pki := newD04PKI(t)
	allScopes := d04AllScopes()
	metricsScopes := append(append([]string(nil), allScopes...), security.ScopeMetricsRead)

	t.Run("local_token", func(t *testing.T) {
		creds := writeD04Credentials(t, []d04TokenPrincipal{
			{ID: "engine", Token: d05MetricsToken, Desktops: []string{"vdi-d04"}, Scopes: metricsScopes},
			{ID: "reader", Token: d05ReaderToken, Desktops: []string{"vdi-d04"}, Scopes: allScopes},
		}, nil)
		cfg := d04DefaultConfig()
		cfg.Observability.EnableMetrics = true
		cfg.Security.CredentialsFile = creds
		server := startD04Server(t, d04ServerOptions{cfg: cfg})
		recorder := server.admission.(*recordingAdmission)
		recorder.reset()

		status, header, body, err := d05MetricsHTTP(t, server.baseURL, d05MetricsToken, nil)
		if err != nil {
			t.Fatalf("metrics request: %v", err)
		}
		if status != http.StatusOK {
			t.Fatalf("local metrics status = %d, body = %s", status, body)
		}
		if got := header.Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
			t.Fatalf("Content-Type = %q", got)
		}
		if !strings.Contains(body, "# TYPE rbee_executor_state gauge") ||
			!strings.Contains(body, `rbee_executor_state{state="ready"} 1`) {
			t.Fatalf("metrics body missing fixed schema: %s", body)
		}
		if got := len(recorder.work()); got != 0 {
			t.Fatalf("metrics scrape charged native work: %v", recorder.work())
		}
		if got := len(d04InputOperations(server.backend)); got != 0 {
			t.Fatalf("metrics scrape generated input operations: %d", got)
		}
		for _, forbidden := range []string{d05MetricsToken, cfg.Desktop.ID, server.instance} {
			if forbidden != "" && strings.Contains(body, forbidden) {
				t.Fatalf("metrics payload contains dynamic/sensitive value %q", forbidden)
			}
		}

		if status, _, _, err := d05MetricsHTTP(t, server.baseURL, d05WrongMetricsToken, nil); err != nil || status != http.StatusUnauthorized {
			t.Fatalf("wrong token metrics status = %d, err = %v, want 401", status, err)
		}
		if status, _, _, err := d05MetricsHTTP(t, server.baseURL, d05ReaderToken, nil); err != nil || status != http.StatusForbidden {
			t.Fatalf("missing metrics.read status = %d, err = %v, want 403", status, err)
		}
	})

	t.Run("metrics disabled default", func(t *testing.T) {
		creds := writeD04Credentials(t, []d04TokenPrincipal{
			{ID: "engine", Token: d05MetricsToken, Desktops: []string{"vdi-d04"}, Scopes: metricsScopes},
		}, nil)
		cfg := d04DefaultConfig()
		cfg.Security.CredentialsFile = creds
		if cfg.Observability.EnableMetrics {
			t.Fatal("test config default unexpectedly enabled metrics")
		}
		server := startD04Server(t, d04ServerOptions{cfg: cfg})
		status, _, _, err := d05MetricsHTTP(t, server.baseURL, d05MetricsToken, nil)
		if err != nil {
			t.Fatalf("disabled metrics request: %v", err)
		}
		if status != http.StatusNotFound {
			t.Fatalf("disabled metrics status = %d, want 404", status)
		}
	})

	t.Run("tls_token", func(t *testing.T) {
		creds := writeD04Credentials(t, []d04TokenPrincipal{
			{ID: "engine", Token: d05MetricsToken, Desktops: []string{"vdi-d04"}, Scopes: metricsScopes},
		}, nil)
		cfg := d04DefaultConfig()
		cfg.Observability.EnableMetrics = true
		d04TLSConfig(&cfg, pki, "tls_token", creds)
		server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
		status, header, body, err := d05MetricsHTTP(t, server.baseURL, d05MetricsToken, pki.clientTLSConfig(nil))
		if err != nil {
			t.Fatalf("TLS metrics request: %v", err)
		}
		if status != http.StatusOK {
			t.Fatalf("TLS metrics status = %d, body = %s", status, body)
		}
		if got := header.Get("Content-Type"); got != "text/plain; version=0.0.4; charset=utf-8" {
			t.Fatalf("TLS Content-Type = %q", got)
		}
		if !strings.Contains(body, `rbee_executor_state{state="ready"} 1`) ||
			!strings.Contains(body, "rbee_tcp_connections_capacity 128") {
			t.Fatalf("TLS metrics body missing schema or listener gauges: %s", body)
		}
		if status, _, _, err := d05MetricsHTTP(t, server.baseURL, d05MetricsToken, nil); err == nil && status != 0 {
			t.Fatalf("plaintext client unexpectedly reached TLS metrics status %d", status)
		}
		if status, _, _, err := d05MetricsHTTP(t, server.baseURL, d05WrongMetricsToken, pki.clientTLSConfig(nil)); err != nil || status != http.StatusUnauthorized {
			t.Fatalf("wrong TLS token metrics status = %d, err = %v, want 401", status, err)
		}
	})

	t.Run("mtls", func(t *testing.T) {
		creds := writeD04Credentials(t, nil, []d04CertPrincipal{
			{ID: "metrics-mtls", Cert: pki.clientMapped, Desktops: []string{"vdi-d04"}, Scopes: []string{security.ScopeMetricsRead}},
		})
		cfg := d04DefaultConfig()
		cfg.Observability.EnableMetrics = true
		d04TLSConfig(&cfg, pki, "mtls", creds)
		server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
		status, _, body, err := d05MetricsHTTP(t, server.baseURL, "", pki.clientTLSConfig(&pki.clientMapped))
		if err != nil {
			t.Fatalf("mTLS metrics request: %v", err)
		}
		if status != http.StatusOK {
			t.Fatalf("mTLS metrics status = %d, body = %s", status, body)
		}
		if !strings.Contains(body, `rbee_executor_state{state="ready"} 1`) {
			t.Fatalf("mTLS metrics body missing schema: %s", body)
		}
		if status, _, _, err := d05MetricsHTTP(t, server.baseURL, "", pki.clientTLSConfig(&pki.clientUnmapped)); err != nil || status != http.StatusUnauthorized {
			t.Fatalf("unmapped mTLS metrics status = %d, err = %v, want 401", status, err)
		}
		if _, _, _, err := d05MetricsHTTP(t, server.baseURL, "", pki.clientTLSConfig(nil)); err == nil {
			t.Fatal("anonymous mTLS metrics client unexpectedly succeeded")
		}
		if got := len(d04InputOperations(server.backend)); got != 0 {
			t.Fatalf("mTLS metrics requests generated input operations: %d", got)
		}
	})
}

func TestD05PeriodicIdleProbeWiringAndMetrics(t *testing.T) {
	creds := writeD04Credentials(t, []d04TokenPrincipal{
		{ID: "engine", Token: d05MetricsToken, Desktops: []string{"vdi-d04"}, Scopes: append(d04AllScopes(), security.ScopeMetricsRead)},
	}, nil)
	cfg := d04DefaultConfig()
	cfg.Observability.EnableMetrics = true
	cfg.Desktop.ProbeInterval = config.Duration(20 * time.Millisecond)
	cfg.Security.CredentialsFile = creds
	server := startD04Server(t, d04ServerOptions{cfg: cfg})

	d05Wait(t, 2*time.Second, "periodic idle probe", func() bool {
		return d04CountOp(server.backend, "info") >= 3
	})
	status, _, body, err := d05MetricsHTTP(t, server.baseURL, d05MetricsToken, nil)
	if err != nil {
		t.Fatalf("metrics request: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("metrics status = %d, body = %s", status, body)
	}
	if !strings.Contains(body, "rbee_desktop_probe_interval_seconds 0.02") {
		t.Fatalf("metrics missing configured probe interval: %s", body)
	}
	if strings.Contains(body, "rbee_desktop_probe_last_success_timestamp_seconds 0\n") {
		t.Fatalf("metrics did not record maintenance success timestamp: %s", body)
	}
	if !strings.Contains(body, `rbee_desktop_observation_known{source="startup"} 1`) ||
		!strings.Contains(body, `rbee_desktop_observation_known{source="periodic"} 1`) {
		t.Fatalf("metrics missing explicit probe known flags: %s", body)
	}
	if !strings.Contains(body, `rbee_desktop_probe_outcomes_total{source="startup",result="success"} 1`) ||
		!strings.Contains(body, `rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`) {
		t.Fatalf("metrics missing startup/periodic probe outcomes: %s", body)
	}
	if strings.Contains(body, `rbee_maintenance_probes_total{result="success"} 0`) {
		t.Fatalf("metrics maintenance success counter is zero: %s", body)
	}
	if got := len(d04InputOperations(server.backend)); got != 0 {
		t.Fatalf("periodic idle probe generated input operations: %d", got)
	}
}

func TestD05RepeatedMetricsScrapesNoDescriptorOrGoroutineGrowth(t *testing.T) {
	creds := writeD04Credentials(t, []d04TokenPrincipal{
		{ID: "engine", Token: d05MetricsToken, Desktops: []string{"vdi-d04"}, Scopes: append(d04AllScopes(), security.ScopeMetricsRead)},
	}, nil)
	cfg := d04DefaultConfig()
	cfg.Observability.EnableMetrics = true
	cfg.Desktop.ProbeInterval = 0
	cfg.Security.CredentialsFile = creds
	admission := d05UnlimitedMetricsAdmission{Admission: newRecordingAdmission(t)}
	server := startD04Server(t, d04ServerOptions{cfg: cfg, admission: admission})
	bounded := server.listener.(*boundedListener)

	// Warm up HTTP/TLS runtime state and the first scrape.
	status, _, warmBody, err := d05MetricsHTTP(t, server.baseURL, d05MetricsToken, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("warmup metrics status = %d, err = %v", status, err)
	}
	payloadBytes := len(warmBody)
	payloadLines := strings.Count(warmBody, "\n")
	payloadSeries := 0
	for _, line := range strings.Split(warmBody, "\n") {
		if line != "" && !strings.HasPrefix(line, "# ") {
			payloadSeries++
		}
	}
	d04WaitFor(t, 2*time.Second, "warmup connection release", func() bool {
		return bounded.ActiveConnections() == 0
	})
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	beforeFD := d04OpenFDCount()
	beforeGoroutines := runtime.NumGoroutine()

	const cycles = 20
	var totalLatency time.Duration
	var maxLatency time.Duration
	for i := 0; i < cycles; i++ {
		start := time.Now()
		status, _, body, err := d05MetricsHTTP(t, server.baseURL, d05MetricsToken, nil)
		elapsed := time.Since(start)
		if err != nil || status != http.StatusOK {
			t.Fatalf("scrape cycle %d status = %d, err = %v", i, status, err)
		}
		if len(body) > metrics.MaxPayloadBytes || strings.Count(body, "\n") != payloadLines {
			t.Fatalf("scrape cycle %d payload shape changed: bytes=%d lines=%d/%d series=%d",
				i, len(body), strings.Count(body, "\n"), payloadLines, payloadSeries)
		}
		series := 0
		for _, line := range strings.Split(body, "\n") {
			if line != "" && !strings.HasPrefix(line, "# ") {
				series++
			}
		}
		if series != payloadSeries {
			t.Fatalf("scrape cycle %d series count changed: %d/%d", i, series, payloadSeries)
		}
		totalLatency += elapsed
		if elapsed > maxLatency {
			maxLatency = elapsed
		}
	}
	d04WaitFor(t, 2*time.Second, "scrape connection release", func() bool {
		return bounded.ActiveConnections() == 0
	})
	runtime.GC()
	d04WaitFor(t, 2*time.Second, "goroutine stabilization after scrape cycles", func() bool {
		return runtime.NumGoroutine() <= beforeGoroutines+4
	})
	afterFD := d04OpenFDCount()
	afterGoroutines := runtime.NumGoroutine()
	avgMicros := float64(totalLatency.Microseconds()) / cycles
	maxMicros := float64(maxLatency.Microseconds())
	t.Logf("metrics_scrape_cycles=%d payload_bytes=%d payload_lines=%d payload_series=%d fds_before=%d fds_after=%d goroutines_before=%d goroutines_after=%d avg_scrape_us=%.1f max_scrape_us=%.1f",
		cycles, payloadBytes, payloadLines, payloadSeries, beforeFD, afterFD, beforeGoroutines, afterGoroutines, avgMicros, maxMicros)
	if beforeFD >= 0 && afterFD > beforeFD+4 {
		t.Fatalf("file descriptors grew across %d scrape cycles: before=%d after=%d", cycles, beforeFD, afterFD)
	}
	if afterGoroutines > beforeGoroutines+8 {
		t.Fatalf("goroutines grew across %d scrape cycles: before=%d after=%d", cycles, beforeGoroutines, afterGoroutines)
	}
	if len(warmBody) > metrics.MaxPayloadBytes {
		t.Fatalf("metrics payload = %d bytes, exceeds target", len(warmBody))
	}
	if got := len(d04InputOperations(server.backend)); got != 0 {
		t.Fatalf("repeated scrapes generated input operations: %d", got)
	}
}

func TestD05LifecycleEventsRedactedInProcessLogs(t *testing.T) {
	for _, format := range []string{"json", "text"} {
		t.Run(format, func(t *testing.T) {
			creds := writeD04Credentials(t, []d04TokenPrincipal{
				{ID: "engine", Token: d05MetricsToken, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()},
			}, nil)
			cfg := d04DefaultConfig()
			cfg.Desktop.ProbeInterval = 0
			cfg.Security.CredentialsFile = creds
			var logBuf bytes.Buffer
			options := &slog.HandlerOptions{Level: slog.LevelDebug}
			var handler slog.Handler
			if format == "json" {
				handler = slog.NewJSONHandler(&logBuf, options)
			} else {
				handler = slog.NewTextHandler(&logBuf, options)
			}
			logger := slog.New(handler)
			server := startD04Server(t, d04ServerOptions{cfg: cfg, logger: logger, logBuf: &logBuf})
			if err := server.stop(); err != nil {
				t.Fatalf("stop: %v", err)
			}
			logs := logBuf.String()
			transitionLines := 0
			for _, line := range strings.Split(logs, "\n") {
				if strings.Contains(line, "executor state transition") {
					transitionLines++
				}
			}
			if transitionLines != 2 {
				t.Fatalf("state transition log lines = %d, want 2: %s", transitionLines, logs)
			}
			for _, want := range []string{"startup_probe_succeeded", "shutdown_requested"} {
				if !strings.Contains(logs, want) {
					t.Fatalf("lifecycle logs missing %q: %s", want, logs)
				}
			}
			if strings.Contains(logs, d05MetricsToken) {
				t.Fatalf("lifecycle logs leaked bearer token: %s", logs)
			}
		})
	}
}
