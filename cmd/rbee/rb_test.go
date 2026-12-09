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
)

type mouseMoveCall struct {
	x int
	y int
}

type fakeInputBackend struct {
	moves   []mouseMoveCall
	clicks  []string
	typed   []string
	keyTaps []string
	moveErr error
	typeErr error
	keyErr  error
}

func (f *fakeInputBackend) moveMouse(x, y int) error {
	f.moves = append(f.moves, mouseMoveCall{x: x, y: y})
	return f.moveErr
}

func (f *fakeInputBackend) click(button string) {
	f.clicks = append(f.clicks, button)
}

func (f *fakeInputBackend) typeText(text string) error {
	f.typed = append(f.typed, text)
	return f.typeErr
}

func (f *fakeInputBackend) keyTap(key string) error {
	f.keyTaps = append(f.keyTaps, key)
	return f.keyErr
}

func (f *fakeInputBackend) called() bool {
	return len(f.moves) > 0 || len(f.clicks) > 0 || len(f.typed) > 0 || len(f.keyTaps) > 0
}

func serveV1(t *testing.T, backend inputBackend, method, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, "/v1/rb", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	SecurityHeadersMiddleware(commandHandler(backend)).ServeHTTP(rr, req)
	return rr
}

func TestV1CommandHandlerRecognisedActions(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantMoves  []mouseMoveCall
		wantClicks []string
		wantTyped  []string
		wantKeys   []string
	}{
		{
			name:      "moveMouse with lower-case fields",
			body:      `{"action":"moveMouse","x":100,"y":200}`,
			wantMoves: []mouseMoveCall{{x: 100, y: 200}},
		},
		{
			name:      "moveMouse with CROWler field casing",
			body:      `{"Action":"moveMouse","X":300,"Y":400}`,
			wantMoves: []mouseMoveCall{{x: 300, y: 400}},
		},
		{
			name:       "click",
			body:       `{"action":"click"}`,
			wantClicks: []string{"left"},
		},
		{
			name:       "right_click",
			body:       `{"action":"right_click"}`,
			wantClicks: []string{"right"},
		},
		{
			name:      "type",
			body:      `{"action":"type","value":"Hello, world!"}`,
			wantTyped: []string{"Hello, world!"},
		},
		{
			name:      "type with CROWler field casing",
			body:      `{"Action":"type","Value":"Hello, world!"}`,
			wantTyped: []string{"Hello, world!"},
		},
		{
			name:     "keyTap",
			body:     `{"action":"keyTap","value":"Return"}`,
			wantKeys: []string{"Return"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeInputBackend{}
			rr := serveV1(t, fake, http.MethodPost, tt.body)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
			}
			if got := rr.Body.String(); got != "Command executed" {
				t.Fatalf("body = %q, want %q", got, "Command executed")
			}
			if !slices.Equal(fake.moves, tt.wantMoves) {
				t.Errorf("moves = %#v, want %#v", fake.moves, tt.wantMoves)
			}
			if !slices.Equal(fake.clicks, tt.wantClicks) {
				t.Errorf("clicks = %#v, want %#v", fake.clicks, tt.wantClicks)
			}
			if !slices.Equal(fake.typed, tt.wantTyped) {
				t.Errorf("typed = %#v, want %#v", fake.typed, tt.wantTyped)
			}
			if !slices.Equal(fake.keyTaps, tt.wantKeys) {
				t.Errorf("key taps = %#v, want %#v", fake.keyTaps, tt.wantKeys)
			}
		})
	}
}

func TestV1CommandHandlerSetsSecurityHeaders(t *testing.T) {
	fake := &fakeInputBackend{}
	rr := serveV1(t, fake, http.MethodPost, `{"action":"click"}`)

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
	fake := &fakeInputBackend{}
	rr := serveV1(t, fake, http.MethodGet, "")

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusMethodNotAllowed)
	}
	if got := rr.Body.String(); got != "Only POST method is accepted\n" {
		t.Fatalf("body = %q", got)
	}
	if fake.called() {
		t.Fatal("native backend was called for a rejected method")
	}
}

func TestV1CommandHandlerRejectsMalformedJSONWithoutNativeCall(t *testing.T) {
	fake := &fakeInputBackend{}
	rr := serveV1(t, fake, http.MethodPost, `{"action":`)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
	if rr.Body.Len() == 0 {
		t.Fatal("expected a legacy decoder error response body")
	}
	if fake.called() {
		t.Fatal("native backend was called for malformed JSON")
	}

	// The raw decoder error is legacy information disclosure, not a promise.
	t.Logf("legacy decoder response: %q", rr.Body.String())
}

func TestV1CommandHandlerRejectsUnknownActionWithoutNativeCall(t *testing.T) {
	fake := &fakeInputBackend{}
	rr := serveV1(t, fake, http.MethodPost, `{"action":"not_an_action"}`)

	if rr.Code == http.StatusOK {
		t.Fatal("unknown action unexpectedly succeeded")
	}
	if fake.called() {
		t.Fatal("native backend was called for an unknown action")
	}

	// The exact status/body pairing is legacy behaviour; P07 replaces it with
	// stable error codes and redacted messages.
	t.Logf("legacy unknown-action response: status=%d body=%q", rr.Code, rr.Body.String())
}

func TestV1CommandHandlerPropagatesBackendErrors(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		fake  *fakeInputBackend
		check func(*testing.T, *fakeInputBackend)
	}{
		{
			name: "moveMouse",
			body: `{"action":"moveMouse","x":1,"y":2}`,
			fake: &fakeInputBackend{moveErr: errors.New("synthetic move failure")},
			check: func(t *testing.T, f *fakeInputBackend) {
				if !slices.Equal(f.moves, []mouseMoveCall{{x: 1, y: 2}}) {
					t.Fatalf("moves = %#v", f.moves)
				}
			},
		},
		{
			name: "type",
			body: `{"action":"type","value":"text"}`,
			fake: &fakeInputBackend{typeErr: errors.New("synthetic type failure")},
			check: func(t *testing.T, f *fakeInputBackend) {
				if !slices.Equal(f.typed, []string{"text"}) {
					t.Fatalf("typed = %#v", f.typed)
				}
			},
		},
		{
			name: "keyTap",
			body: `{"action":"keyTap","value":"Return"}`,
			fake: &fakeInputBackend{keyErr: errors.New("synthetic key failure")},
			check: func(t *testing.T, f *fakeInputBackend) {
				if !slices.Equal(f.keyTaps, []string{"Return"}) {
					t.Fatalf("key taps = %#v", f.keyTaps)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := serveV1(t, tt.fake, http.MethodPost, tt.body)

			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want %d", rr.Code, http.StatusInternalServerError)
			}
			if strings.Contains(rr.Body.String(), "Command executed") {
				t.Fatal("native failure was reported as success")
			}
			tt.check(t, tt.fake)

			// Raw native error text is legacy information disclosure, not a
			// permanent error contract.
			t.Logf("legacy native-error response: %q", rr.Body.String())
		})
	}
}
