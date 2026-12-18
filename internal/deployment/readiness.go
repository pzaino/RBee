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
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/pzaino/RBee/internal/security"
)

// Readiness exit/status codes used by the bounded lifecycle helper.
type ExitStatus int

const (
	ExitReady        ExitStatus = 0
	ExitError        ExitStatus = 1
	ExitUnreachable  ExitStatus = 2
	ExitFaulted      ExitStatus = 3
	ExitDraining     ExitStatus = 4
	ExitProcessExit  ExitStatus = 5
	ExitUnready      ExitStatus = 6
	maxTokenFileSize            = 4096
	maxMetricsBody              = 1 << 20
	maxProbeBody                = 4096
)

var errRedirectNotAllowed = errors.New("redirects are not allowed")
var errProbeResponseTooLarge = errors.New("probe response exceeds bounded limit")

// ReadinessOptions configures bounded health/readiness probing. It never
// includes a bearer token in arguments; an optional metrics token is read
// from a protected file only for the optional authenticated metrics query.
type ReadinessOptions struct {
	BaseURL          string
	MetricsURL       string
	MetricsTokenFile string
	CAFile           string
	CertFile         string
	KeyFile          string
	Timeout          time.Duration
	Interval         time.Duration
	RequestTimeout   time.Duration
	PID              int
}

// ReadinessResult is the bounded classification returned to the caller.
type ReadinessResult struct {
	Status       string
	HealthCode   int
	ReadyCode    int
	MetricsState string
	Detail       string
	ExitCode     ExitStatus
	TimedOut     bool
	Elapsed      time.Duration
}

// String formats a secret-free status line.
func (r ReadinessResult) String() string {
	return fmt.Sprintf("status=%s exit=%d health=%d ready=%d metrics_state=%s detail=%s timed_out=%t elapsed_ms=%d",
		r.Status, int(r.ExitCode), r.HealthCode, r.ReadyCode, r.MetricsState, r.Detail, r.TimedOut, r.Elapsed.Milliseconds())
}

type probePlan struct {
	baseURL      *url.URL
	metricsURL   *url.URL
	metricsToken string
	client       *http.Client
	options      ReadinessOptions
}

// validateLoopbackURL accepts only an explicit numeric loopback management
// origin. It rejects remote hosts, localhost/DNS aliases, userinfo, queries,
// fragments and ambiguous paths. Callers apply endpoint path constraints.
func validateLoopbackURL(raw string) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, fmt.Errorf("URL is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("URL scheme must be http or https")
	}
	if parsed.Opaque != "" || parsed.Host == "" || parsed.Hostname() == "" {
		return nil, fmt.Errorf("URL host is required")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("URL must not contain user credentials")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
		return nil, fmt.Errorf("URL must not contain query or fragment")
	}
	host := parsed.Hostname()
	if host != "127.0.0.1" && host != "::1" {
		return nil, fmt.Errorf("URL host must be an explicit loopback literal (127.0.0.1 or ::1)")
	}
	port := parsed.Port()
	expectedHost := host
	if host == "::1" {
		expectedHost = "[" + host + "]"
	}
	if port != "" {
		number, convErr := strconv.Atoi(port)
		if convErr != nil || number < 1 || number > 65535 || strconv.Itoa(number) != port {
			return nil, fmt.Errorf("URL port is invalid")
		}
		expectedHost += ":" + port
	} else if strings.Contains(parsed.Host, ":") && host != "::1" {
		return nil, fmt.Errorf("URL host is invalid")
	}
	if parsed.Host != expectedHost {
		return nil, fmt.Errorf("URL host/port must use canonical loopback form")
	}
	if parsed.RawPath != "" {
		return nil, fmt.Errorf("URL path must be canonical")
	}
	return parsed, nil
}

func validateManagementBaseURL(raw string) (*url.URL, error) {
	parsed, err := validateLoopbackURL(raw)
	if err != nil {
		return nil, fmt.Errorf("base URL: %w", err)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return nil, fmt.Errorf("base URL must target the management origin root")
	}
	return parsed, nil
}

func validateMetricsURL(raw string, base *url.URL) (*url.URL, error) {
	parsed, err := validateLoopbackURL(raw)
	if err != nil {
		return nil, fmt.Errorf("metrics URL: %w", err)
	}
	if parsed.Path != "/metrics" {
		return nil, fmt.Errorf("metrics URL must use the exact /metrics path")
	}
	if parsed.Scheme != base.Scheme || parsed.Hostname() != base.Hostname() || effectivePort(parsed) != effectivePort(base) {
		return nil, fmt.Errorf("metrics URL must match the management base scheme, loopback host and port")
	}
	return parsed, nil
}

func effectivePort(parsed *url.URL) string {
	if port := parsed.Port(); port != "" {
		return port
	}
	if parsed.Scheme == "https" {
		return "443"
	}
	return "80"
}

func endpointURL(base *url.URL, endpoint string) string {
	copyURL := *base
	copyURL.Path = endpoint
	copyURL.RawPath = ""
	return copyURL.String()
}

func readProtectedTokenFile(path string) (string, error) {
	data, err := security.ReadBoundedRegularFile(path, "metrics token file", true, maxTokenFileSize)
	if err != nil {
		return "", fmt.Errorf("metrics token file is not a readable bounded owner-only regular file")
	}
	token := strings.TrimRight(string(data), "\r\n")
	if token == "" {
		return "", fmt.Errorf("metrics token file contains an invalid token")
	}
	for _, r := range token {
		if r < 0x21 || r > 0x7e || unicode.IsSpace(r) {
			return "", fmt.Errorf("metrics token file contains an invalid token")
		}
	}
	return token, nil
}

func buildProbeTLSConfig(opts ReadinessOptions) (*tls.Config, error) {
	if opts.CAFile == "" && opts.CertFile == "" && opts.KeyFile == "" {
		return nil, nil
	}
	if (opts.CertFile == "") != (opts.KeyFile == "") {
		return nil, fmt.Errorf("probe TLS client certificate and key must be provided together")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if opts.CAFile != "" {
		pool, err := security.LoadCertPool(opts.CAFile, "probe CA")
		if err != nil {
			return nil, fmt.Errorf("load probe CA failed")
		}
		cfg.RootCAs = pool
	}
	if opts.CertFile != "" {
		certificate, err := security.LoadTLSCertificate(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load probe client certificate failed")
		}
		cfg.Certificates = []tls.Certificate{certificate}
	}
	return cfg, nil
}

func prepareProbe(options ReadinessOptions) (probePlan, error) {
	baseURL, err := validateManagementBaseURL(options.BaseURL)
	if err != nil {
		return probePlan{}, err
	}
	if options.Timeout <= 0 {
		return probePlan{}, fmt.Errorf("timeout must be positive")
	}
	if options.Interval <= 0 {
		return probePlan{}, fmt.Errorf("interval must be positive")
	}
	if options.RequestTimeout <= 0 {
		return probePlan{}, fmt.Errorf("request timeout must be positive")
	}
	if options.PID < 0 {
		return probePlan{}, fmt.Errorf("PID must not be negative")
	}
	if (options.CertFile == "") != (options.KeyFile == "") {
		return probePlan{}, fmt.Errorf("probe TLS client certificate and key must be provided together")
	}
	if baseURL.Scheme == "http" && (options.CAFile != "" || options.CertFile != "" || options.KeyFile != "") {
		return probePlan{}, fmt.Errorf("TLS material is not valid for a plaintext loopback base URL")
	}
	if options.CertFile != "" && options.MetricsTokenFile != "" {
		return probePlan{}, fmt.Errorf("mTLS client certificate and metrics bearer token must not be combined")
	}
	if options.MetricsTokenFile != "" && options.MetricsURL == "" {
		return probePlan{}, fmt.Errorf("metrics URL is required when a metrics token file is configured")
	}
	var metricsURL *url.URL
	if options.MetricsURL != "" {
		metricsURL, err = validateMetricsURL(options.MetricsURL, baseURL)
		if err != nil {
			return probePlan{}, err
		}
	}
	var metricsToken string
	if options.MetricsTokenFile != "" {
		metricsToken, err = readProtectedTokenFile(options.MetricsTokenFile)
		if err != nil {
			return probePlan{}, err
		}
	}
	tlsConfig, err := buildProbeTLSConfig(options)
	if err != nil {
		return probePlan{}, err
	}
	transport := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		TLSClientConfig:   tlsConfig,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   options.RequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errRedirectNotAllowed
		},
	}
	return probePlan{
		baseURL:      baseURL,
		metricsURL:   metricsURL,
		metricsToken: metricsToken,
		client:       client,
		options:      options,
	}, nil
}

func classifyProbeError(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	if errors.Is(err, errRedirectNotAllowed) {
		return "redirect_rejected", true
	}
	if errors.Is(err, errProbeResponseTooLarge) {
		return "invalid_response", false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout", false
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "tls:") || strings.Contains(lower, "x509:") {
		return "tls_error", true
	}
	if strings.Contains(lower, "connection refused") {
		return "connection_refused", false
	}
	if strings.Contains(lower, "connection reset") || strings.Contains(lower, "broken pipe") {
		return "connection_reset", false
	}
	if strings.Contains(lower, "no such host") {
		return "dns_error", true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "connection_closed", false
	}
	return "connection_error", false
}

// parseMetricsState accepts only an unambiguous bounded fixed-schema state
// sample. Duplicate/conflicting/malformed lines and responses without exactly
// one active known state are rejected as unknown.
func parseMetricsState(body []byte) string {
	if len(body) == 0 || len(body) > maxMetricsBody {
		return ""
	}
	const prefix = `rbee_executor_state{state="`
	states := map[string]bool{}
	active := ""
	for _, line := range strings.Split(string(body), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(line, "rbee_executor_state") {
			if strings.Contains(line, "rbee_executor_state") {
				return ""
			}
			continue
		}
		if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, `"} 0`) && !strings.HasSuffix(line, `"} 1`) {
			return ""
		}
		quote := strings.LastIndex(line, `"} `)
		if quote < len(prefix) {
			return ""
		}
		state := line[len(prefix):quote]
		value := line[quote+3:]
		if value != "0" && value != "1" {
			return ""
		}
		switch state {
		case "starting", "ready", "draining", "faulted":
		default:
			return ""
		}
		if states[state] {
			return ""
		}
		states[state] = true
		if value == "1" {
			if active != "" {
				return ""
			}
			active = state
		}
	}
	if active == "" {
		return ""
	}
	return active
}

type readinessObservation struct {
	health  int
	ready   int
	metrics string
}

// readinessMetricsParseHook is nil in production. Tests may inject a delay
// between the pre-parse deadline check and metrics parsing to verify that a
// deadline crossing during parsing cannot classify fault/drain.
var readinessMetricsParseHook func()

func waitInterval(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func doProbeRequest(ctx context.Context, plan probePlan, method, rawURL, bearer string, maxBody int64) (int, []byte, error) {
	if ctx.Err() != nil {
		return 0, nil, ctx.Err()
	}
	request, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("invalid_request")
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := plan.client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	if response == nil {
		return 0, nil, fmt.Errorf("invalid_response")
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	_ = response.Body.Close()
	if readErr != nil {
		return 0, nil, readErr
	}
	if int64(len(body)) > maxBody {
		return 0, nil, errProbeResponseTooLarge
	}
	return response.StatusCode, body, nil
}

// WaitReady polls /healthz and /readyz with one monotonic absolute deadline
// and bounded per-request child deadlines until ready, a terminal process exit,
// an authenticated metrics-confirmed faulted or draining state, or the total
// timeout. It never treats one failed scrape as a desktop fault and never
// retries native work. No request starts or succeeds after the parent deadline.
func WaitReady(options ReadinessOptions) ReadinessResult {
	start := time.Now()
	result := ReadinessResult{Status: "error", ExitCode: ExitError}
	deadline := start.Add(options.Timeout)
	plan, err := prepareProbe(options)
	if err != nil {
		result.Detail = err.Error()
		result.Elapsed = time.Since(start)
		return result
	}
	defer plan.client.CloseIdleConnections()
	if options.PID > 0 && !processAlive(options.PID) {
		result.Status = "process_exit"
		result.ExitCode = ExitProcessExit
		result.Detail = "process_not_alive"
		result.Elapsed = time.Since(start)
		return result
	}
	if !time.Now().Before(deadline) {
		result.Status = "unreachable"
		result.ExitCode = ExitUnreachable
		result.TimedOut = true
		result.Detail = "timeout_material"
		result.Elapsed = time.Since(start)
		return result
	}
	pollCtx, cancelPoll := context.WithDeadline(context.Background(), deadline)
	defer cancelPoll()

	lastObs := readinessObservation{}
	lastUnreachableDetail := "connection_error"
	lastUnreadyDetail := "not_ready"

	deadlinePassed := func() bool {
		return !time.Now().Before(deadline) || pollCtx.Err() != nil
	}
	recordUnreachable := func(detail string, boundary bool) bool {
		if boundary && detail == "timeout" {
			if lastUnreachableDetail == "connection_error" {
				lastUnreachableDetail = detail
			}
			return true
		}
		lastUnreachableDetail = detail
		return false
	}
	setFinalResult := func() ReadinessResult {
		result.TimedOut = true
		result.HealthCode = lastObs.health
		result.ReadyCode = lastObs.ready
		result.MetricsState = lastObs.metrics
		result.Elapsed = time.Since(start)
		if lastObs.health == http.StatusOK && lastObs.ready == http.StatusServiceUnavailable {
			result.Status = "unready"
			result.ExitCode = ExitUnready
			result.Detail = lastUnreadyDetail
			return result
		}
		result.Status = "unreachable"
		result.ExitCode = ExitUnreachable
		if lastUnreachableDetail == "connection_error" && lastObs.health != 0 {
			result.Detail = lastUnreadyDetail
		} else {
			result.Detail = "timeout_" + lastUnreachableDetail
		}
		return result
	}

	for {
		if options.PID > 0 && !processAlive(options.PID) {
			result.Status = "process_exit"
			result.ExitCode = ExitProcessExit
			result.Detail = "process_not_alive"
			result.HealthCode = lastObs.health
			result.ReadyCode = lastObs.ready
			result.MetricsState = lastObs.metrics
			result.Elapsed = time.Since(start)
			return result
		}
		if deadlinePassed() {
			break
		}

		// A new attempt cannot inherit an older paired observation as current
		// evidence unless this attempt completes its health/ready observation.
		healthCtx, healthCancel := context.WithTimeout(pollCtx, options.RequestTimeout)
		healthCode, _, healthErr := doProbeRequest(healthCtx, plan, http.MethodGet, endpointURL(plan.baseURL, "/healthz"), "", maxProbeBody)
		healthCancel()
		if healthErr != nil {
			detail, terminal := classifyProbeError(healthErr)
			if terminal {
				result.Status = "error"
				result.ExitCode = ExitError
				result.Detail = detail
				result.Elapsed = time.Since(start)
				return result
			}
			boundary := deadlinePassed()
			if recordUnreachable(detail, boundary) || boundary {
				break
			}
		} else if deadlinePassed() {
			// The health response arrived after the shared deadline; keep
			// only a previously completed coherent pair, never a partial one.
			if lastUnreachableDetail == "connection_error" {
				lastUnreachableDetail = "timeout"
			}
			break
		} else if healthCode != http.StatusOK {
			lastObs = readinessObservation{health: healthCode}
			lastUnreadyDetail = fmt.Sprintf("http_health_%d", healthCode)
		} else {
			readyCtx, readyCancel := context.WithTimeout(pollCtx, options.RequestTimeout)
			readyCode, _, readyErr := doProbeRequest(readyCtx, plan, http.MethodGet, endpointURL(plan.baseURL, "/readyz"), "", maxProbeBody)
			readyCancel()
			if readyErr != nil {
				detail, terminal := classifyProbeError(readyErr)
				if terminal {
					result.Status = "error"
					result.ExitCode = ExitError
					result.Detail = detail
					result.Elapsed = time.Since(start)
					return result
				}
				boundary := deadlinePassed()
				if recordUnreachable(detail, boundary) || boundary {
					break
				}
			} else if deadlinePassed() {
				// Drop an incomplete/stale attempt; only a coherent pair
				// completed before the shared deadline can classify state.
				if lastUnreachableDetail == "connection_error" {
					lastUnreachableDetail = "timeout"
				}
				break
			} else {
				lastObs = readinessObservation{health: healthCode, ready: readyCode}
				if readyCode == http.StatusOK {
					result.Status = "ready"
					result.ExitCode = ExitReady
					result.Detail = "ready"
					result.HealthCode = healthCode
					result.ReadyCode = readyCode
					result.Elapsed = time.Since(start)
					return result
				}
				lastUnreadyDetail = fmt.Sprintf("http_ready_%d", readyCode)
				if readyCode == http.StatusServiceUnavailable && plan.metricsURL != nil {
					if deadlinePassed() {
						break
					}
					metricsCtx, metricsCancel := context.WithTimeout(pollCtx, options.RequestTimeout)
					metricsCode, metricsBody, metricsErr := doProbeRequest(metricsCtx, plan, http.MethodGet, plan.metricsURL.String(), plan.metricsToken, maxMetricsBody)
					metricsCancel()
					if metricsErr == nil && metricsCode == http.StatusOK && !deadlinePassed() {
						if readinessMetricsParseHook != nil {
							readinessMetricsParseHook()
						}
						if state := parseMetricsState(metricsBody); state != "" {
							if deadlinePassed() {
								lastObs.metrics = ""
								break
							}
							lastObs.metrics = state
							if state == "faulted" || state == "draining" {
								if state == "faulted" {
									result.Status = "faulted"
									result.ExitCode = ExitFaulted
									result.Detail = "metrics_state_faulted"
								} else {
									result.Status = "draining"
									result.ExitCode = ExitDraining
									result.Detail = "metrics_state_draining"
								}
								result.HealthCode = healthCode
								result.ReadyCode = readyCode
								result.MetricsState = state
								result.Elapsed = time.Since(start)
								return result
							}
						}
					} else if deadlinePassed() {
						lastObs.metrics = ""
						break
					}
				}
			}
		}

		remaining := time.Until(deadline)
		if remaining <= 0 || pollCtx.Err() != nil {
			break
		}
		sleep := options.Interval
		if remaining < sleep {
			sleep = remaining
		}
		if !waitInterval(pollCtx, sleep) {
			break
		}
	}

	return setFinalResult()
}
