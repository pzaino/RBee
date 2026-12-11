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
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/pkg/api"
)

func TestCommandRequiresJSONMediaType(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	tests := []struct {
		name        string
		contentType string
		want        int
	}{
		{name: "missing", contentType: "", want: http.StatusUnsupportedMediaType},
		{name: "text", contentType: "text/plain", want: http.StatusUnsupportedMediaType},
		{name: "wrong charset", contentType: "application/json; charset=iso-8859-1", want: http.StatusUnsupportedMediaType},
		{name: "json", contentType: "application/json", want: http.StatusOK},
		{name: "json utf8", contentType: "application/json; charset=UTF-8", want: http.StatusOK},
		{name: "json mixed case", contentType: `Application/JSON; Charset="utf-8"`, want: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(`{"action":"click"}`))
			if tt.contentType != "" {
				req.Header.Set("Content-Type", tt.contentType)
			}
			attachTestLease(t, s, req)
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, req)
			if rr.Code != tt.want {
				t.Fatalf("status = %d, want %d", rr.Code, tt.want)
			}
			if tt.want == http.StatusUnsupportedMediaType {
				assertErrorResponse(t, rr, tt.want, api.ErrorUnsupportedMediaType)
			}
		})
	}
}

func TestCommandMethodSetsAllow(t *testing.T) {
	s := newTestServer(t, desktopfake.New(), permissiveAdmission())
	req := httptest.NewRequest(http.MethodGet, "/v1/rb", nil)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusMethodNotAllowed)
	}
	if got := rr.Header().Get("Allow"); got != http.MethodPost {
		t.Fatalf("Allow = %q, want POST", got)
	}
}

func TestCommandRejectsInvalidParameters(t *testing.T) {
	backend := desktopfake.New()
	s := newTestServer(t, backend, permissiveAdmission())

	bodies := []string{
		`{"action":null}`,
		`{"action":"type","value":null}`,
		`{"action":"type","value":"café"}`,
		`{"action":"type","value":"\ud800"}`,
		`{"action":"keyTap","value":"ctrl"}`,
		`{"action":"moveMouse","x":2147483648}`,
	}
	for _, body := range bodies {
		if rr := serveServer(t, s, http.MethodPost, body); rr.Code != http.StatusBadRequest {
			t.Fatalf("body %s status = %d, want 400", body, rr.Code)
		}
	}

	invalidUTF8 := append([]byte(`{"action":"type","value":"`), 0xff)
	invalidUTF8 = append(invalidUTF8, []byte(`"}`)...)
	req := httptest.NewRequest(http.MethodPost, "/v1/rb", bytes.NewReader(invalidUTF8))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid UTF-8 status = %d, want 400", rr.Code)
	}

	batch := `{"commands":[{"action":"click"},{"action":"type","value":"café"}]}`
	if rr := serveBatch(t, s, batch); rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid last batch item status = %d, want 400", rr.Code)
	}

	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("invalid parameters reached the backend: %#v", ops)
	}
}

func TestTextLimitIsEnforcedBeforeExecution(t *testing.T) {
	backend := desktopfake.New()
	cfg := testServerConfig()
	cfg.MaxTextBytes = 3
	s := newTestServerWithConfig(t, backend, permissiveAdmission(), cfg)

	if rr := serveServer(t, s, http.MethodPost, `{"action":"type","value":"abcd"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("oversized text reached the backend: %#v", ops)
	}
}

func TestQueueFullReturnsServiceUnavailable(t *testing.T) {
	backend := desktopfake.New()
	exec := newTestExecutorWithConfig(t, backend, 1, 2*time.Second)
	s := newTestServerWithExecutor(t, exec, permissiveAdmission(), testLogger(), testServerConfig())

	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()

	first := serveAsync(t, s, `{"action":"moveMouse","x":1,"y":1}`)
	waitForBlock(t, block.Started())

	second := serveAsync(t, s, `{"action":"click"}`)
	waitForExecutorQueue(t, exec, 1)

	rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`)
	assertErrorResponse(t, rr, http.StatusServiceUnavailable, api.ErrorUnavailable)
	if got := rr.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}

	block.Release()
	if code := waitAsync(t, first); code != http.StatusOK {
		t.Fatalf("first status = %d", code)
	}
	if code := waitAsync(t, second); code != http.StatusOK {
		t.Fatalf("second status = %d", code)
	}
}

func TestExecutionTimeoutFaultsAndReturns504(t *testing.T) {
	backend := desktopfake.New()
	exec := newTestExecutorWithConfig(t, backend, 4, 100*time.Millisecond)
	cfg := testServerConfig()
	cfg.CommandTimeout = 100 * time.Millisecond
	s := newTestServerWithExecutor(t, exec, permissiveAdmission(), testLogger(), cfg)

	block := backend.BlockNextNonCooperative(desktopfake.OpMove)
	defer block.Release()

	rr := serveServer(t, s, http.MethodPost, `{"action":"moveMouse","x":1,"y":1}`)
	assertErrorResponse(t, rr, http.StatusGatewayTimeout, api.ErrorExecutionTimeout)

	if rr := serveRequest(t, s, http.MethodGet, "/readyz", ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz status = %d, want 503", rr.Code)
	}
	if rr := serveRequest(t, s, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", rr.Code)
	}
	if rr := serveServer(t, s, http.MethodPost, `{"action":"click"}`); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("post-fault status = %d, want 503", rr.Code)
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpMove {
		t.Fatalf("input operations = %#v, want only the timed-out move", ops)
	}
}

func TestBatchExecutionTimeoutReturns504(t *testing.T) {
	backend := desktopfake.New()
	exec := newTestExecutorWithConfig(t, backend, 4, 100*time.Millisecond)
	cfg := testServerConfig()
	cfg.CommandTimeout = 100 * time.Millisecond
	s := newTestServerWithExecutor(t, exec, permissiveAdmission(), testLogger(), cfg)

	block := backend.BlockNextNonCooperative(desktopfake.OpMove)
	defer block.Release()

	rr := serveBatch(t, s, `{"commands":[{"action":"moveMouse","x":1,"y":1},{"action":"type","value":"not sent"}]}`)
	assertErrorResponse(t, rr, http.StatusGatewayTimeout, api.ErrorExecutionTimeout)
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpMove {
		t.Fatalf("input operations = %#v, want only the timed-out move", ops)
	}
}

func TestLogsDoNotContainUnvalidatedInput(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	backend := desktopfake.New()
	s := newTestServerWithLogger(t, backend, permissiveAdmission(), logger)

	serveServer(t, s, http.MethodPost, `{"action":"type","value":"canary-secret\ud800"}`)
	serveServer(t, s, http.MethodPost, `{"action":"canary-action"}`)

	logged := logBuf.String()
	for _, canary := range []string{"canary-secret", "canary-action"} {
		if strings.Contains(logged, canary) {
			t.Fatalf("log contains unvalidated input %q: %q", canary, logged)
		}
	}
}

func serveAsync(t *testing.T, s *Server, body string) <-chan int {
	t.Helper()
	result := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		attachTestLease(t, s, req)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		result <- rr.Code
	}()
	return result
}

func waitAsync(t *testing.T, result <-chan int) int {
	t.Helper()
	select {
	case code := <-result:
		return code
	case <-time.After(3 * time.Second):
		t.Fatal("request did not complete")
		return 0
	}
}

func waitForBlock(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked operation did not start")
	}
}

func waitForExecutorQueue(t *testing.T, exec *executor.Executor, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if exec.Snapshot().QueueLen == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("queue length = %d, want %d", exec.Snapshot().QueueLen, want)
}
