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
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gotests/RBee/internal/desktop"
	desktopfake "gotests/RBee/internal/desktop/fake"

	"golang.org/x/time/rate"
)

func newTestAPIServer(t *testing.T, backend desktop.Backend, limiter *rate.Limiter) *apiServer {
	t.Helper()

	api, err := newAPIServer(backend, limiter)
	if err != nil {
		t.Fatalf("newAPIServer: %v", err)
	}
	return api
}

func permissiveLimiter() *rate.Limiter {
	return rate.NewLimiter(rate.Limit(1000), 1000)
}

func serveServer(t *testing.T, api *apiServer, method, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, "/v1/rb", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	api.routes().ServeHTTP(rr, req)
	return rr
}

func serveV1(t *testing.T, backend desktop.Backend, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	return serveServer(t, newTestAPIServer(t, backend, permissiveLimiter()), method, body)
}

func TestNewAPIServerRejectsNilDependencies(t *testing.T) {
	if _, err := newAPIServer(nil, permissiveLimiter()); err == nil {
		t.Fatal("newAPIServer accepted a nil desktop backend")
	}
	if _, err := newAPIServer(desktopfake.New(), nil); err == nil {
		t.Fatal("newAPIServer accepted a nil rate limiter")
	}
}

func TestAPIServerUsesDedicatedMux(t *testing.T) {
	api := newTestAPIServer(t, desktopfake.New(), permissiveLimiter())
	if api.routes() == http.DefaultServeMux {
		t.Fatal("API server reused http.DefaultServeMux")
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", nil)
	if _, pattern := http.DefaultServeMux.Handler(req); pattern != "" {
		t.Fatalf("http.DefaultServeMux unexpectedly handles /v1/rb via %q", pattern)
	}

	rr := httptest.NewRecorder()
	api.routes().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/not-rbee", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want %d", rr.Code, http.StatusNotFound)
	}
}

func TestAPIServerRateLimiterIsPerInstance(t *testing.T) {
	blockedBackend := desktopfake.New()
	blocked := newTestAPIServer(t, blockedBackend, rate.NewLimiter(rate.Limit(0), 0))

	rr := serveServer(t, blocked, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("blocked limiter status = %d, want %d", rr.Code, http.StatusTooManyRequests)
	}
	if got := blockedBackend.Operations(); len(got) != 0 {
		t.Fatalf("backend operations after rate rejection = %#v, want none", got)
	}

	allowedBackend := desktopfake.New()
	allowed := newTestAPIServer(t, allowedBackend, permissiveLimiter())

	rr = serveServer(t, allowed, http.MethodPost, `{"action":"click"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("allowed limiter status = %d, want %d", rr.Code, http.StatusOK)
	}
	want := []desktopfake.Operation{{Name: desktopfake.OpClick, Button: desktop.ButtonLeft}}
	if got := allowedBackend.Operations(); !slices.Equal(got, want) {
		t.Fatalf("backend operations = %#v, want %#v", got, want)
	}
}

func TestAPIServerDispatchesToInjectedBackends(t *testing.T) {
	firstBackend := desktopfake.New()
	secondBackend := desktopfake.New()
	firstAPI := newTestAPIServer(t, firstBackend, permissiveLimiter())
	secondAPI := newTestAPIServer(t, secondBackend, permissiveLimiter())

	if rr := serveServer(t, firstAPI, http.MethodPost, `{"action":"click"}`); rr.Code != http.StatusOK {
		t.Fatalf("first server status = %d, want %d", rr.Code, http.StatusOK)
	}
	if rr := serveServer(t, secondAPI, http.MethodPost, `{"action":"moveMouse","x":7,"y":9}`); rr.Code != http.StatusOK {
		t.Fatalf("second server status = %d, want %d", rr.Code, http.StatusOK)
	}

	firstWant := []desktopfake.Operation{{Name: desktopfake.OpClick, Button: desktop.ButtonLeft}}
	if got := firstBackend.Operations(); !slices.Equal(got, firstWant) {
		t.Fatalf("first backend operations = %#v, want %#v", got, firstWant)
	}
	secondWant := []desktopfake.Operation{{
		Name:  desktopfake.OpMove,
		Point: desktop.Point{X: 7, Y: 9},
	}}
	if got := secondBackend.Operations(); !slices.Equal(got, secondWant) {
		t.Fatalf("second backend operations = %#v, want %#v", got, secondWant)
	}
}

func TestV1CommandHandlerRecognisedActions(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []desktopfake.Operation
	}{
		{
			name: "moveMouse with lower-case fields",
			body: `{"action":"moveMouse","x":100,"y":200}`,
			want: []desktopfake.Operation{{
				Name:  desktopfake.OpMove,
				Point: desktop.Point{X: 100, Y: 200},
			}},
		},
		{
			name: "moveMouse with CROWler field casing",
			body: `{"Action":"moveMouse","X":300,"Y":400}`,
			want: []desktopfake.Operation{{
				Name:  desktopfake.OpMove,
				Point: desktop.Point{X: 300, Y: 400},
			}},
		},
		{
			name: "click",
			body: `{"action":"click"}`,
			want: []desktopfake.Operation{{
				Name:   desktopfake.OpClick,
				Button: desktop.ButtonLeft,
			}},
		},
		{
			name: "right_click",
			body: `{"action":"right_click"}`,
			want: []desktopfake.Operation{{
				Name:   desktopfake.OpClick,
				Button: desktop.ButtonRight,
			}},
		},
		{
			name: "type",
			body: `{"action":"type","value":"Hello, world!"}`,
			want: []desktopfake.Operation{{
				Name: desktopfake.OpType,
				Text: "Hello, world!",
			}},
		},
		{
			name: "type with CROWler field casing",
			body: `{"Action":"type","Value":"Hello, world!"}`,
			want: []desktopfake.Operation{{
				Name: desktopfake.OpType,
				Text: "Hello, world!",
			}},
		},
		{
			name: "keyTap",
			body: `{"action":"keyTap","value":"Return"}`,
			want: []desktopfake.Operation{{
				Name: desktopfake.OpKeyTap,
				Key:  "Return",
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := desktopfake.New()
			rr := serveV1(t, backend, http.MethodPost, tt.body)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
			}
			if got := rr.Body.String(); got != "Command executed" {
				t.Fatalf("body = %q, want %q", got, "Command executed")
			}
			if got := backend.Operations(); !slices.Equal(got, tt.want) {
				t.Errorf("backend operations = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestV1CommandHandlerSetsSecurityHeaders(t *testing.T) {
	rr := serveV1(t, desktopfake.New(), http.MethodPost, `{"action":"click"}`)

	want := map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'self'",
	}
	for header, value := range want {
		if got := rr.Header().Get(header); got != value {
			t.Errorf("%s = %q, want %q", header, got, value)
		}
	}
}

func TestV1CommandHandlerRejectsNonPost(t *testing.T) {
	backend := desktopfake.New()
	rr := serveV1(t, backend, http.MethodGet, "")

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusMethodNotAllowed)
	}
	if got := rr.Body.String(); got != "Only POST method is accepted\n" {
		t.Fatalf("body = %q", got)
	}
	if got := backend.Operations(); len(got) != 0 {
		t.Fatalf("backend operations = %#v, want none", got)
	}
}

func TestV1CommandHandlerRejectsMalformedJSONWithoutNativeCall(t *testing.T) {
	backend := desktopfake.New()
	rr := serveV1(t, backend, http.MethodPost, `{"action":`)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
	if rr.Body.Len() == 0 {
		t.Fatal("expected a legacy decoder error response body")
	}
	if got := backend.Operations(); len(got) != 0 {
		t.Fatalf("backend operations = %#v, want none", got)
	}

	// The raw decoder error is legacy information disclosure, not a promise.
	t.Logf("legacy decoder response: %q", rr.Body.String())
}

func TestV1CommandHandlerRejectsUnknownActionWithoutNativeCall(t *testing.T) {
	backend := desktopfake.New()
	rr := serveV1(t, backend, http.MethodPost, `{"action":"not_an_action"}`)

	if rr.Code == http.StatusOK {
		t.Fatal("unknown action unexpectedly succeeded")
	}
	if got := backend.Operations(); len(got) != 0 {
		t.Fatalf("backend operations = %#v, want none", got)
	}

	// The exact status/body pairing is legacy behaviour; the secured API
	// replaces it with stable error codes and redacted messages.
	t.Logf("legacy unknown-action response: status=%d body=%q", rr.Code, rr.Body.String())
}

func TestV1CommandHandlerPropagatesBackendErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
		op   desktopfake.OperationName
		want desktopfake.Operation
	}{
		{
			name: "moveMouse",
			body: `{"action":"moveMouse","x":1,"y":2}`,
			op:   desktopfake.OpMove,
			want: desktopfake.Operation{
				Name:  desktopfake.OpMove,
				Point: desktop.Point{X: 1, Y: 2},
			},
		},
		{
			name: "type",
			body: `{"action":"type","value":"text"}`,
			op:   desktopfake.OpType,
			want: desktopfake.Operation{
				Name: desktopfake.OpType,
				Text: "text",
			},
		},
		{
			name: "keyTap",
			body: `{"action":"keyTap","value":"Return"}`,
			op:   desktopfake.OpKeyTap,
			want: desktopfake.Operation{
				Name: desktopfake.OpKeyTap,
				Key:  "Return",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := desktopfake.New()
			backend.FailNext(tt.op, errors.New("injected operation failure"))
			rr := serveV1(t, backend, http.MethodPost, tt.body)

			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want %d", rr.Code, http.StatusInternalServerError)
			}
			if strings.Contains(rr.Body.String(), "Command executed") {
				t.Fatal("native failure was reported as success")
			}
			if got := backend.Operations(); !slices.Equal(got, []desktopfake.Operation{tt.want}) {
				t.Fatalf("backend operations = %#v, want %#v", got, []desktopfake.Operation{tt.want})
			}

			// Raw native error text is legacy information disclosure, not a
			// permanent error contract.
			t.Logf("legacy native-error response: %q", rr.Body.String())
		})
	}
}
