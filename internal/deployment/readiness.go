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
	"os"
	"strings"
	"time"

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

func validateBaseURL(raw string) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("URL is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("URL scheme must be http or https")
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return nil, fmt.Errorf("URL host is required")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("URL must not contain user credentials")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, fmt.Errorf("URL must not contain query or fragment")
	}
	if parsed.Scheme == "http" && !isLoopbackHostname(parsed.Hostname()) {
		return nil, fmt.Errorf("plaintext HTTP is allowed only for loopback hosts")
	}
	return parsed, nil
}

func isLoopbackHostname(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func endpointURL(base *url.URL, endpoint string) string {
	copyURL := *base
	copyURL.Path = strings.TrimRight(copyURL.Path, "/") + endpoint
	copyURL.RawPath = ""
	return copyURL.String()
}

func readProtectedTokenFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("metrics token file is not readable")
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxTokenFileSize {
		return "", fmt.Errorf("metrics token file must be a bounded non-empty regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("metrics token file must be owner-only")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("metrics token file is not readable")
	}
	token := strings.TrimRight(string(data), "\r\n")
	if token == "" || strings.IndexFunc(token, func(r rune) bool { return r < 0x20 || r == 0x7f || r == ' ' }) >= 0 {
		return "", fmt.Errorf("metrics token file contains an invalid token")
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
	baseURL, err := validateBaseURL(options.BaseURL)
	if err != nil {
		return probePlan{}, fmt.Errorf("base URL: %w", err)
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
	if options.MetricsTokenFile != "" && options.MetricsURL == "" {
		return probePlan{}, fmt.Errorf("metrics URL is required when a metrics token file is configured")
	}
	var metricsURL *url.URL
	if options.MetricsURL != "" {
		metricsURL, err = validateBaseURL(options.MetricsURL)
		if err != nil {
			return probePlan{}, fmt.Errorf("metrics URL: %w", err)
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

func parseMetricsState(body []byte) string {
	for _, line := range strings.Split(string(body), "\n") {
		for _, state := range []string{"starting", "ready", "draining", "faulted"} {
			if line == `rbee_executor_state{state="`+state+`"} 1` {
				return state
			}
		}
	}
	return ""
}

// WaitReady polls /healthz and /readyz with bounded per-request deadlines until
// ready, a terminal process exit, an authenticated metrics-confirmed faulted or
// draining state, or the total timeout. It never treats one failed scrape as a
// desktop fault and never retries native work.
func WaitReady(options ReadinessOptions) ReadinessResult {
	start := time.Now()
	result := ReadinessResult{Status: "error", ExitCode: ExitError}
	plan, err := prepareProbe(options)
	if err != nil {
		result.Detail = err.Error()
		return result
	}
	deadline := start.Add(options.Timeout)
	lastUnreachableDetail := "connection_error"
	lastUnreadyDetail := "not_ready"
	var lastHealth, lastReady int
	var lastMetricsState string
poll:
	for {
		if options.PID > 0 && !processAlive(options.PID) {
			result.Status = "process_exit"
			result.ExitCode = ExitProcessExit
			result.Detail = "process_not_alive"
			result.HealthCode = lastHealth
			result.ReadyCode = lastReady
			result.MetricsState = lastMetricsState
			result.Elapsed = time.Since(start)
			return result
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		requestDeadline := options.RequestTimeout
		if remaining < requestDeadline {
			requestDeadline = remaining
		}
		requestCtx, cancel := context.WithTimeout(context.Background(), requestDeadline)
		healthURL := endpointURL(plan.baseURL, "/healthz")
		readyURL := endpointURL(plan.baseURL, "/readyz")

		request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, healthURL, nil)
		if err != nil {
			cancel()
			result.Detail = "invalid_request"
			return result
		}
		response, err := plan.client.Do(request)
		if err != nil {
			cancel()
			detail, terminal := classifyProbeError(err)
			if terminal {
				// A terminal TLS/redirect/DNS error is a deterministic
				// classification and should not be masked by the polling budget.
				result.Status = "error"
				result.ExitCode = ExitError
				result.Detail = detail
				result.Elapsed = time.Since(start)
				return result
			}
			if detail == "timeout" && time.Now().After(deadline) {
				// The overall polling deadline expired during the final
				// request. Preserve the previous concrete classification
				// (for example connection_refused before binding) when one was
				// observed instead of overwriting it with a boundary timeout.
				if lastUnreachableDetail == "connection_error" {
					lastUnreachableDetail = detail
				}
				break poll
			}
			lastUnreachableDetail = detail
			lastHealth, lastReady, lastMetricsState = 0, 0, ""
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxProbeBody))
			_ = response.Body.Close()
			healthCode := response.StatusCode
			cancel()
			if healthCode == http.StatusOK {
				readyCtx, readyCancel := context.WithTimeout(context.Background(), minDuration(requestDeadline, options.RequestTimeout))
				readyReq, reqErr := http.NewRequestWithContext(readyCtx, http.MethodGet, readyURL, nil)
				if reqErr == nil {
					readyResp, readyErr := plan.client.Do(readyReq)
					if readyErr != nil {
						readyCancel()
						detail, terminal := classifyProbeError(readyErr)
						if terminal {
							result.Status = "error"
							result.ExitCode = ExitError
							result.Detail = detail
							result.Elapsed = time.Since(start)
							return result
						}
						if detail == "timeout" && time.Now().After(deadline) {
							if lastUnreachableDetail == "connection_error" {
								lastUnreachableDetail = detail
							}
							break poll
						}
						lastUnreachableDetail = detail
					} else {
						_, _ = io.Copy(io.Discard, io.LimitReader(readyResp.Body, maxProbeBody))
						_ = readyResp.Body.Close()
						readyCode := readyResp.StatusCode
						readyCancel()
						lastHealth, lastReady = healthCode, readyCode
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
						if plan.metricsURL != nil {
							metricsCtx, metricsCancel := context.WithTimeout(context.Background(), minDuration(requestDeadline, options.RequestTimeout))
							metricsReq, metricsReqErr := http.NewRequestWithContext(metricsCtx, http.MethodGet, plan.metricsURL.String(), nil)
							if metricsReqErr == nil {
								if plan.metricsToken != "" {
									metricsReq.Header.Set("Authorization", "Bearer "+plan.metricsToken)
								}
								if metricsResp, metricsErr := plan.client.Do(metricsReq); metricsErr == nil {
									metricsBody, readErr := io.ReadAll(io.LimitReader(metricsResp.Body, maxMetricsBody+1))
									_ = metricsResp.Body.Close()
									metricsCancel()
									if readErr == nil && int64(len(metricsBody)) <= maxMetricsBody && metricsResp.StatusCode == http.StatusOK {
										state := parseMetricsState(metricsBody)
										if state != "" {
											lastMetricsState = state
											switch state {
											case "faulted":
												result.Status = "faulted"
												result.ExitCode = ExitFaulted
												result.Detail = "metrics_state_faulted"
												result.HealthCode = healthCode
												result.ReadyCode = readyCode
												result.MetricsState = state
												result.Elapsed = time.Since(start)
												return result
											case "draining":
												result.Status = "draining"
												result.ExitCode = ExitDraining
												result.Detail = "metrics_state_draining"
												result.HealthCode = healthCode
												result.ReadyCode = readyCode
												result.MetricsState = state
												result.Elapsed = time.Since(start)
												return result
											}
										}
									}
								} else {
									metricsCancel()
								}
							} else {
								metricsCancel()
							}
						}
					}
				} else {
					readyCancel()
				}
			} else {
				lastHealth, lastReady = healthCode, 0
				lastUnreadyDetail = fmt.Sprintf("http_health_%d", healthCode)
			}
		}

		remaining = time.Until(deadline)
		if remaining <= 0 {
			break
		}
		sleep := options.Interval
		if remaining < sleep {
			sleep = remaining
		}
		timer := time.NewTimer(sleep)
		<-timer.C
	}

	result.TimedOut = true
	result.HealthCode = lastHealth
	result.ReadyCode = lastReady
	result.MetricsState = lastMetricsState
	result.Elapsed = time.Since(start)
	if lastHealth == http.StatusOK && lastReady == http.StatusServiceUnavailable {
		result.Status = "unready"
		result.ExitCode = ExitUnready
		result.Detail = lastUnreadyDetail
		return result
	}
	result.Status = "unreachable"
	result.ExitCode = ExitUnreachable
	if lastUnreachableDetail == "connection_error" && lastHealth != 0 {
		result.Detail = lastUnreadyDetail
	} else {
		result.Detail = "timeout_" + lastUnreachableDetail
	}
	return result
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
