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

package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

func d06SchemaShape(payload string) (int, int) {
	lines := strings.Count(payload, "\n")
	series := 0
	for _, line := range strings.Split(payload, "\n") {
		if line != "" && !strings.HasPrefix(line, "# ") {
			series++
		}
	}
	return lines, series
}

func TestD06ReconciliationThousandsUniqueTrafficKeepsFixedMetricsSchema(t *testing.T) {
	auth := security.AuthenticatorFunc(func(r *http.Request) (security.Principal, error) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		return security.Principal{
			ID:       "principal-" + token,
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeDesktopRead},
		}, nil
	})
	s, _, _ := newObsFakeServer(t, nil, auth, metricsServerConfig())
	baseline := renderObsMetrics(t, s)
	linesBefore, seriesBefore := d06SchemaShape(baseline)
	if linesBefore == 0 || seriesBefore == 0 {
		t.Fatal("baseline metrics schema unexpectedly empty")
	}

	const syntheticRequests = 3000
	for i := 0; i < syntheticRequests; i++ {
		suffix := strconv.Itoa(i)
		token := "synthetic-token-" + suffix
		var req *http.Request
		switch i % 3 {
		case 0:
			req = httptest.NewRequest(http.MethodGet, "/synthetic-unknown-path-"+suffix, nil)
		case 1:
			req = httptest.NewRequest(http.MethodGet, "/v2/capabilities", nil)
		default:
			req = httptest.NewRequest(http.MethodGet, "/v2/requests/synthetic-request-"+suffix, nil)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(api.RequestIDHeader, "synthetic-request-"+suffix)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		expected := http.StatusNotFound
		if i%3 == 1 {
			expected = http.StatusOK
		}
		if rr.Code != expected {
			t.Fatalf("synthetic request %d status = %d, want %d", i, rr.Code, expected)
		}
	}

	after := renderObsMetrics(t, s)
	linesAfter, seriesAfter := d06SchemaShape(after)
	if linesAfter != linesBefore || seriesAfter != seriesBefore {
		t.Fatalf("metrics schema changed after %d unique requests: lines %d->%d series %d->%d",
			syntheticRequests, linesBefore, linesAfter, seriesBefore, seriesAfter)
	}
	if len(after) > metrics.MaxPayloadBytes {
		t.Fatalf("metrics payload = %d bytes, exceeds %d", len(after), metrics.MaxPayloadBytes)
	}
	if strings.Contains(after, "synthetic-token-") || strings.Contains(after, "synthetic-request-") ||
		strings.Contains(after, "synthetic-unknown-path-") || strings.Contains(after, "principal-synthetic-token") {
		t.Fatal("metrics payload exposed synthetic dynamic value")
	}
}

func TestD06ReconciliationHTTP200FailedBatchNotExecutionSuccess(t *testing.T) {
	s, _, exec := newObsFakeServer(t, nil, nil, metricsServerConfig())
	lease, err := exec.AcquireLease("obs-principal")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	body := `{"commands":[{"action":"moveMouse","x":1,"y":2,"expected_generation":2}]}`
	rr := serveLease(t, s, http.MethodPost, "/v2/commands/batch", body, "", lease.ID)
	if rr.Code != http.StatusOK {
		t.Fatalf("failed batch HTTP status = %d, body = %s; want accepted 200", rr.Code, rr.Body.String())
	}
	result := decodeBatchResult(t, rr)
	if result.Status != api.StatusFailed || len(result.Results) != 1 || result.Results[0].Status != api.StatusFailed ||
		result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusFailed ||
		result.Outcome.Completed != 0 || result.Outcome.ErrorCode != api.ErrorStaleGeometry {
		t.Fatalf("failed batch result = %#v", result)
	}

	payload := renderObsMetrics(t, s)
	checks := map[string]string{
		`rbee_http_requests_total{route="v2_batch",status="200"}`:                                              "1",
		`rbee_executor_jobs_terminal_total{kind="command_single",status="failed"}`:                             "1",
		`rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`:                          "0",
		`rbee_executor_terminal_correlations_total{kind="command_batch",status="failed",effect="not_started"}`: "1",
		`rbee_executor_completed_logical_commands_total{kind="command_batch"}`:                                 "0",
	}
	for sample, want := range checks {
		if got := obsSample(t, payload, sample); got != want {
			t.Fatalf("sample %s = %s, want %s", sample, got, want)
		}
	}
	totalDenials, _ := obsDenialTotal(t, payload)
	if totalDenials != 0 {
		t.Fatalf("accepted failed batch recorded %d admission denials, want 0", totalDenials)
	}
}

func TestD06ReconciliationMetricsAuthDenialsDoNotExposePayload(t *testing.T) {
	assertDenial := func(t *testing.T, rr *httptest.ResponseRecorder) {
		t.Helper()
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, body = %s, want 401", rr.Code, rr.Body.String())
		}
		body := rr.Body.String()
		for _, forbidden := range []string{"# HELP", "# TYPE", "rbee_executor_state", "synthetic credential failure"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("denied metrics response leaked %q: %s", forbidden, body)
			}
		}
	}

	denied, _, _ := newObsFakeServer(t, nil, security.AuthenticatorFunc(func(*http.Request) (security.Principal, error) {
		return security.Principal{}, errors.New("synthetic credential failure")
	}), metricsServerConfig())
	assertDenial(t, serveMetricsRequest(t, denied, http.MethodGet, "/metrics", "", nil))
	assertDenial(t, serveMetricsRequest(t, denied, http.MethodGet, "/metrics", "", map[string]string{"Authorization": "Bearer invalid"}))

	accepted, _, _ := newObsFakeServer(t, nil, nil, metricsServerConfig())
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Add("Authorization", "Bearer first")
	req.Header.Add("Authorization", "Bearer second")
	rr := httptest.NewRecorder()
	accepted.Handler().ServeHTTP(rr, req)
	assertDenial(t, rr)
}
