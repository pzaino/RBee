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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestD07WaitReadyDeadlineCrossingDuringMetricsParsingCannotClassify(t *testing.T) {
	token := "d07-readiness-parse-token-0123456789abcdef"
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
			_, _ = w.Write([]byte("rbee_executor_state{state=\"faulted\"} 1\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	original := readinessMetricsParseHook
	t.Cleanup(func() { readinessMetricsParseHook = original })
	readinessMetricsParseHook = func() { time.Sleep(120 * time.Millisecond) }

	opts := fastReadiness(server.URL)
	opts.Timeout = 100 * time.Millisecond
	opts.Interval = 5 * time.Millisecond
	opts.RequestTimeout = 500 * time.Millisecond
	opts.MetricsURL = server.URL + "/metrics"
	opts.MetricsTokenFile = writeTokenFile(t, t.TempDir(), token)
	result := WaitReady(opts)
	if result.Status == "faulted" || result.Status == "draining" ||
		result.ExitCode == ExitFaulted || result.ExitCode == ExitDraining {
		t.Fatalf("deadline crossing during metrics parse classified terminal state: %+v", result)
	}
	if !result.TimedOut {
		t.Fatalf("deadline crossing during metrics parse not marked timed out: %+v", result)
	}
	if result.MetricsState != "" {
		t.Fatalf("metrics state retained after deadline crossing: %+v", result)
	}
	if strings.Contains(result.String(), token) {
		t.Fatalf("result leaked metrics token: %s", result.String())
	}
}
