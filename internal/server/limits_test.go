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
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/security"
)

const clickCommandBody = `{"action":"click"}`

// hiddenLengthReader prevents httptest.NewRequest from inferring the body
// length, so the test exercises streaming enforcement rather than the
// Content-Length pre-check.
type hiddenLengthReader struct {
	io.Reader
}

type failingAfterReader struct {
	remaining []byte
}

func (r *failingAfterReader) Read(p []byte) (int, error) {
	if len(r.remaining) == 0 {
		return 0, errors.New("synthetic read failure")
	}
	n := copy(p, r.remaining)
	r.remaining = r.remaining[n:]
	return n, nil
}

type failingResponseWriter struct {
	header http.Header
	status int
}

func (w *failingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingResponseWriter) WriteHeader(status int) {
	w.status = status
}

func (w *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("synthetic write failure")
}

func newBodyLimitServer(t *testing.T, backend *desktopfake.Backend, maxBody int64) *Server {
	t.Helper()

	cfg := testServerConfig()
	cfg.MaxBodyBytes = maxBody
	return newTestServerWithConfig(t, backend, permissiveAdmission(), cfg)
}

func TestCommandRejectsDeclaredOversizedBody(t *testing.T) {
	backend := desktopfake.New()
	s := newBodyLimitServer(t, backend, int64(len(clickCommandBody)-1))

	rr := serveServer(t, s, http.MethodPost, clickCommandBody)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusRequestEntityTooLarge)
	}
	if body := strings.TrimSpace(rr.Body.String()); body != "request body too large" {
		t.Fatalf("body = %q", body)
	}
	assertSecurityHeaders(t, rr)
	if ops := backend.Operations(); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an oversized body: %v", ops)
	}
}

func TestCommandRejectsStreamedOversizedBody(t *testing.T) {
	backend := desktopfake.New()
	s := newBodyLimitServer(t, backend, int64(len(clickCommandBody)-1))

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", hiddenLengthReader{strings.NewReader(clickCommandBody)})
	req.ContentLength = -1
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusRequestEntityTooLarge)
	}
	if ops := backend.Operations(); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an oversized stream: %v", ops)
	}
}

func TestCommandRejectsOversizedTrailingBody(t *testing.T) {
	backend := desktopfake.New()
	body := clickCommandBody + strings.Repeat(" ", 64)
	s := newBodyLimitServer(t, backend, int64(len(clickCommandBody)+7))

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", hiddenLengthReader{strings.NewReader(body)})
	req.ContentLength = -1
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusRequestEntityTooLarge)
	}
	if ops := backend.Operations(); len(ops) != 0 {
		t.Fatalf("desktop backend was called despite oversized trailing data: %v", ops)
	}
}

func TestCommandRejectsBodyDrainFailure(t *testing.T) {
	backend := desktopfake.New()
	s := newBodyLimitServer(t, backend, 1024)

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", &failingAfterReader{remaining: []byte(clickCommandBody)})
	req.ContentLength = -1
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
	if body := strings.TrimSpace(rr.Body.String()); body != "invalid request body" {
		t.Fatalf("body = %q", body)
	}
	if ops := backend.Operations(); len(ops) != 0 {
		t.Fatalf("desktop backend was called after a body read failure: %v", ops)
	}
}

func TestCommandWriteFailureIsLogged(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	backend := desktopfake.New()

	s, err := New(backend, permissiveAdmission(), logger, testCleanup, security.AuthenticatorFunc(allowAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(clickCommandBody))
	writer := &failingResponseWriter{}
	s.Handler().ServeHTTP(writer, req)

	if writer.status != http.StatusOK {
		t.Fatalf("status = %d, want %d", writer.status, http.StatusOK)
	}
	if ops := backend.Operations(); len(ops) != 1 {
		t.Fatalf("backend operations = %d, want 1", len(ops))
	}
	if !strings.Contains(logBuf.String(), "error writing response") {
		t.Fatalf("write failure was not logged: %q", logBuf.String())
	}
}

func TestCommandAcceptsBodyAtLimit(t *testing.T) {
	backend := desktopfake.New()
	s := newBodyLimitServer(t, backend, int64(len(clickCommandBody)))

	rr := serveServer(t, s, http.MethodPost, clickCommandBody)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	if ops := backend.Operations(); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("backend operations = %v, want one click", ops)
	}
}

func TestConcurrencyLimitShedsExcessCommands(t *testing.T) {
	backend := desktopfake.New()
	cfg := testServerConfig()
	cfg.MaxConcurrentRequests = 1
	s := newTestServerWithConfig(t, backend, permissiveAdmission(), cfg)

	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()

	firstReq := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(clickCommandBody))
	firstRR := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(firstRR, firstReq)
		close(firstDone)
	}()

	select {
	case <-block.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("first command did not reach the backend")
	}

	if rr := serveRequest(t, s, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Fatalf("health status while a command is blocked = %d, want %d", rr.Code, http.StatusOK)
	}

	second := serveServer(t, s, http.MethodPost, clickCommandBody)
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("second command status = %d, want %d", second.Code, http.StatusServiceUnavailable)
	}
	if got := second.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want %q", got, "1")
	}
	assertSecurityHeaders(t, second)
	if ops := backend.Operations(); len(ops) != 1 {
		t.Fatalf("backend operations while first is blocked = %d, want 1", len(ops))
	}

	block.Release()
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first command did not finish after release")
	}
	if firstRR.Code != http.StatusOK {
		t.Fatalf("first command status = %d, want %d", firstRR.Code, http.StatusOK)
	}

	third := serveServer(t, s, http.MethodPost, clickCommandBody)
	if third.Code != http.StatusOK {
		t.Fatalf("third command status = %d, want %d", third.Code, http.StatusOK)
	}
	if ops := backend.Operations(); len(ops) != 2 {
		t.Fatalf("backend operations after release = %d, want 2", len(ops))
	}
}

func TestConcurrencyLimitIsPerServer(t *testing.T) {
	blockedBackend := desktopfake.New()
	cfg := testServerConfig()
	cfg.MaxConcurrentRequests = 1
	blocked := newTestServerWithConfig(t, blockedBackend, permissiveAdmission(), cfg)

	block := blockedBackend.BlockNext(desktopfake.OpClick)
	defer block.Release()

	firstReq := httptest.NewRequest(http.MethodPost, "/v1/rb", strings.NewReader(clickCommandBody))
	firstRR := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		blocked.Handler().ServeHTTP(firstRR, firstReq)
		close(firstDone)
	}()

	select {
	case <-block.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("first command did not reach the blocked backend")
	}

	otherBackend := desktopfake.New()
	other := newTestServer(t, otherBackend, permissiveAdmission())
	if rr := serveServer(t, other, http.MethodPost, clickCommandBody); rr.Code != http.StatusOK {
		t.Fatalf("other server status = %d, want %d", rr.Code, http.StatusOK)
	}

	block.Release()
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked command did not finish after release")
	}
	if firstRR.Code != http.StatusOK {
		t.Fatalf("blocked server status = %d, want %d", firstRR.Code, http.StatusOK)
	}
}
