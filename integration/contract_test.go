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

// Package integration exercises the server and client contract across real
// HTTP and TLS boundaries with the desktop backend faked.
package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/ratelimit"
	"github.com/pzaino/RBee/internal/security"
	serverpkg "github.com/pzaino/RBee/internal/server"
	"github.com/pzaino/RBee/pkg/api"
	"github.com/pzaino/RBee/pkg/client"
)

const (
	testDesktop   = "vdi-test"
	fullToken     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	keyboardToken = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type tokenFixture struct {
	full     string
	keyboard string
	auth     security.Authenticator
}

func newTokenFixture(t *testing.T) tokenFixture {
	t.Helper()

	content := fmt.Sprintf(`{
		"version": 1,
		"principals": [
			{
				"id": "full",
				"token_sha256": %q,
				"desktops": [%q],
				"scopes": [%q, %q, %q, %q]
			},
			{
				"id": "keyboard",
				"token_sha256": %q,
				"desktops": [%q],
				"scopes": [%q, %q, %q]
			}
		]
	}`,
		tokenDigest(fullToken), testDesktop, security.ScopeDesktopRead, security.ScopeLeaseManage, security.ScopeInputMouse, security.ScopeInputKeyboard,
		tokenDigest(keyboardToken), testDesktop, security.ScopeDesktopRead, security.ScopeLeaseManage, security.ScopeInputKeyboard,
	)
	path := writeSecureFile(t, "credentials.json", []byte(content))
	auth, err := security.LoadTokenAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadTokenAuthenticator: %v", err)
	}
	return tokenFixture{full: fullToken, keyboard: keyboardToken, auth: auth}
}

func TestContractRequestIdempotency(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	leaseID := acquireLease(t, httpServer.URL, fixture.full, nil)
	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full, LeaseID: leaseID})
	requestID := "contract-request-1"
	for i := 0; i < 2; i++ {
		if _, err := c.ExecuteWithRequestID(context.Background(), api.Command{Action: api.ActionClick}, requestID); err != nil {
			t.Fatalf("ExecuteWithRequestID attempt %d: %v", i, err)
		}
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v, want one click", ops)
	}

	outcome, err := c.Outcome(context.Background(), requestID)
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.Status != "completed" || outcome.Effect != "dispatched" ||
		outcome.Completed != 1 || outcome.Total != 1 || outcome.FailedIndex != -1 {
		t.Fatalf("outcome = %#v", outcome)
	}

	_, err = c.ExecuteWithRequestID(context.Background(), api.Command{Action: api.ActionType, Value: "hello"}, requestID)
	requireAPIError(t, err, http.StatusConflict, api.ErrorRequestIDConflict)
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("conflicting request executed: %#v", ops)
	}
}

func TestContractBatchRequestIdempotency(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	leaseID := acquireLease(t, httpServer.URL, fixture.full, nil)
	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full, LeaseID: leaseID})
	requestID := "contract-batch-1"
	commands := []api.Command{
		{Action: api.ActionMoveMouse, X: 2, Y: 3},
		{Action: api.ActionType, Value: "hello"},
	}
	var first api.BatchResult
	for i := 0; i < 2; i++ {
		result, err := c.ExecuteBatchWithRequestID(context.Background(), commands, requestID)
		if err != nil {
			t.Fatalf("ExecuteBatchWithRequestID attempt %d: %v", i, err)
		}
		if i == 0 {
			first = result
		} else if len(result.Results) != len(first.Results) || result.Status != first.Status {
			t.Fatalf("replayed batch = %#v, want %#v", result, first)
		}
	}
	if ops := inputOperations(backend); len(ops) != 2 {
		t.Fatalf("operations = %#v, want two input calls", ops)
	}
	outcome, err := c.Outcome(context.Background(), requestID)
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.Status != "completed" || outcome.Completed != 2 || outcome.Total != 2 {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestContractV2Surface(t *testing.T) {
	fixture := newTokenFixture(t)
	cfg := tokenServerConfig()
	cfg.EnableV1 = false
	srv, backend := newContractServer(t, fixture.auth, cfg, nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	leaseID := acquireLease(t, httpServer.URL, fixture.full, nil)
	rr, body := leaseRequest(t, http.MethodPost, httpServer.URL+"/v2/commands", `{"action":"click","x":14,"y":15,"expected_generation":1}`, fixture.full, leaseID, nil)
	if rr.StatusCode != http.StatusOK {
		t.Fatalf("v2 command status = %d, body = %s", rr.StatusCode, body)
	}
	want := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 14, Y: 15}},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
	}
	if ops := inputOperations(backend); !slices.Equal(ops, want) {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}

	rr, body = leaseRequest(t, http.MethodGet, httpServer.URL+"/v2/geometry", "", fixture.full, "", nil)
	if rr.StatusCode != http.StatusOK {
		t.Fatalf("geometry status = %d, body = %s", rr.StatusCode, body)
	}
	var geometry api.DesktopGeometry
	if err := json.Unmarshal(body, &geometry); err != nil {
		t.Fatalf("decode geometry: %v", err)
	}
	if geometry.DisplayBounds.Width != 800 || geometry.DisplayBounds.Height != 600 || geometry.GeometryGeneration == 0 {
		t.Fatalf("geometry = %#v", geometry)
	}

	rr, body = leaseRequest(t, http.MethodPost, httpServer.URL+"/v1/rb", `{"action":"click"}`, fixture.full, leaseID, nil)
	if rr.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled v1 status = %d, body = %s", rr.StatusCode, body)
	}
}

func TestContractV2BatchAndRequestID(t *testing.T) {
	fixture := newTokenFixture(t)
	cfg := tokenServerConfig()
	cfg.EnableV1 = false
	srv, backend := newContractServer(t, fixture.auth, cfg, nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	leaseID := acquireLease(t, httpServer.URL, fixture.full, nil)
	requestID := "v2-contract-request"
	body := `{"commands":[{"action":"moveMouse","x":3,"y":4,"expected_generation":1},{"action":"click","x":5,"y":6,"expected_generation":1}]}`
	for i := 0; i < 2; i++ {
		req, err := http.NewRequest(http.MethodPost, httpServer.URL+"/v2/commands/batch", strings.NewReader(body))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+fixture.full)
		req.Header.Set(api.LeaseHeader, leaseID)
		req.Header.Set(api.RequestIDHeader, requestID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("v2 batch: %v", err)
		}
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("v2 batch attempt %d status = %d, body = %s", i, resp.StatusCode, payload)
		}
	}
	want := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 3, Y: 4}},
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 5, Y: 6}},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
	}
	if ops := inputOperations(backend); !slices.Equal(ops, want) {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
}

func TestContractV2ClientLeaseLifecycle(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, v2ServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	base := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
	lease, err := base.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	if lease.LeaseID == "" || lease.DesktopID != testDesktop || lease.State != "leased" {
		t.Fatalf("lease = %#v", lease)
	}
	leased, err := base.WithLeaseBinding(lease)
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}

	capabilities, err := leased.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if len(capabilities.APIVersions) != 1 || capabilities.APIVersions[0] != "v2" || !capabilities.TargetedClick {
		t.Fatalf("capabilities = %#v", capabilities)
	}
	geometry, err := leased.Geometry(context.Background())
	if err != nil {
		t.Fatalf("Geometry: %v", err)
	}
	if geometry.DisplayBounds.Width != 800 || geometry.DisplayBounds.Height != 600 {
		t.Fatalf("geometry = %#v", geometry)
	}

	targeted := api.Command{Action: api.ActionClick}
	targeted.SetTarget(14, 15)
	targeted.SetExpectedGeneration(1)
	if _, err := leased.ExecuteV2(context.Background(), targeted); err != nil {
		t.Fatalf("ExecuteV2: %v", err)
	}

	requestID := "v2-client-request"
	click := api.Command{Action: api.ActionClick}
	for i := 0; i < 2; i++ {
		if _, err := leased.ExecuteV2WithRequestID(context.Background(), click, requestID); err != nil {
			t.Fatalf("ExecuteV2WithRequestID attempt %d: %v", i, err)
		}
	}
	outcome, err := leased.Outcome(context.Background(), requestID)
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.Status != "completed" || outcome.Completed != 1 || outcome.Total != 1 {
		t.Fatalf("outcome = %#v", outcome)
	}

	if _, err := leased.RenewLease(context.Background(), lease.LeaseID); err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	released, err := leased.ReleaseLease(context.Background(), lease.LeaseID)
	if err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if released.State != "released" {
		t.Fatalf("released = %#v", released)
	}
	_, err = leased.ExecuteV2(context.Background(), click)
	requireAPIError(t, err, http.StatusConflict, api.ErrorLeaseRequired)

	want := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 14, Y: 15}},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
	}
	if ops := inputOperations(backend); !slices.Equal(ops, want) {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
}

func TestContractV2ClientLeaseConflict(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, _ := newContractServer(t, fixture.auth, v2ServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	full := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
	lease, err := full.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease full: %v", err)
	}
	keyboard := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.keyboard})
	_, err = keyboard.AcquireLease(context.Background())
	requireAPIError(t, err, http.StatusConflict, api.ErrorLeaseConflict)
	if _, err := full.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if _, err := keyboard.AcquireLease(context.Background()); err != nil {
		t.Fatalf("AcquireLease after release: %v", err)
	}
}

func TestContractTLSV2ClientLeaseLifecycle(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, v2ServerConfig(), nil)
	httpServer := httptest.NewTLSServer(srv.Handler())
	defer httpServer.Close()

	pool := x509.NewCertPool()
	pool.AddCert(httpServer.Certificate())
	c := newClient(t, client.Config{
		BaseURL:     httpServer.URL,
		BearerToken: fixture.full,
		TLSConfig:   &tls.Config{RootCAs: pool},
	})
	lease, err := c.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	leased, err := c.WithLease(lease.LeaseID)
	if err != nil {
		t.Fatalf("WithLease: %v", err)
	}
	if _, err := leased.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("ExecuteV2: %v", err)
	}
	if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v, want one click", ops)
	}
}

func TestContractMTLSV2ClientLeaseLifecycle(t *testing.T) {
	pki := newTestPKI(t)
	auth := newMTLSAuthenticator(t, pki.clientFingerprint)
	cfg := v2ServerConfig()
	cfg.AuthScheme = ""
	srv, backend := newContractServer(t, auth, cfg, nil)
	httpServer := startMTLSServer(t, srv.Handler(), pki)

	c := newClient(t, client.Config{
		BaseURL: httpServer.URL,
		TLSConfig: &tls.Config{
			RootCAs:      pki.caPool,
			Certificates: []tls.Certificate{pki.client},
		},
	})
	lease, err := c.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	leased, err := c.WithLease(lease.LeaseID)
	if err != nil {
		t.Fatalf("WithLease: %v", err)
	}
	if _, err := leased.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("ExecuteV2: %v", err)
	}
	if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v, want one click", ops)
	}
}

func TestContractCommandOverHTTP(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	leaseID := acquireLease(t, httpServer.URL, fixture.full, nil)
	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full, LeaseID: leaseID})
	result, err := c.Execute(context.Background(), api.Command{Action: api.ActionMoveMouse, X: 12, Y: 34})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != api.StatusOK {
		t.Fatalf("status = %q, want %q", result.Status, api.StatusOK)
	}
	want := []desktopfake.Operation{{Name: desktopfake.OpMove, Point: desktop.Point{X: 12, Y: 34}}}
	if ops := inputOperations(backend); !slices.Equal(ops, want) {
		t.Fatalf("backend operations = %#v, want %#v", ops, want)
	}
}

func TestContractBatchOverHTTP(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	leaseID := acquireLease(t, httpServer.URL, fixture.full, nil)
	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full, LeaseID: leaseID})
	result, err := c.ExecuteBatch(context.Background(), []api.Command{
		{Action: api.ActionMoveMouse, X: 5, Y: 6},
		{Action: api.ActionType, Value: "hello"},
	})
	if err != nil {
		t.Fatalf("ExecuteBatch: %v", err)
	}
	if result.Status != api.StatusOK || len(result.Results) != 2 {
		t.Fatalf("batch result = %#v", result)
	}
	want := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 5, Y: 6}},
		{Name: desktopfake.OpType, Text: "hello"},
	}
	if ops := inputOperations(backend); !slices.Equal(ops, want) {
		t.Fatalf("backend operations = %#v, want %#v", ops, want)
	}
}

func TestContractBatchStopsOnFailure(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	backend.FailNext(desktopfake.OpMove, errors.New("synthetic move failure"))
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	leaseID := acquireLease(t, httpServer.URL, fixture.full, nil)
	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full, LeaseID: leaseID})
	result, err := c.ExecuteBatch(context.Background(), []api.Command{
		{Action: api.ActionMoveMouse, X: 1, Y: 2},
		{Action: api.ActionType, Value: "hello"},
		{Action: api.ActionClick},
	})
	if err != nil {
		t.Fatalf("ExecuteBatch: %v", err)
	}
	if result.Status != api.StatusFailed {
		t.Fatalf("batch status = %q, want %q", result.Status, api.StatusFailed)
	}
	if len(result.Results) != 3 ||
		result.Results[0].Status != api.StatusFailed ||
		result.Results[1].Status != api.StatusSkipped ||
		result.Results[2].Status != api.StatusSkipped {
		t.Fatalf("batch results = %#v", result.Results)
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpMove {
		t.Fatalf("backend operations = %#v, want only the failed move", ops)
	}
}

func TestContractCrossRequestBatchIsAtomic(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend, exec := newContractServerWithExecution(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	leaseID := acquireLease(t, httpServer.URL, fixture.full, nil)
	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full, LeaseID: leaseID})
	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()

	type batchResponse struct {
		result api.BatchResult
		err    error
	}
	batchDone := make(chan batchResponse, 1)
	go func() {
		result, err := c.ExecuteBatch(context.Background(), []api.Command{
			{Action: api.ActionMoveMouse, X: 1, Y: 1},
			{Action: api.ActionType, Value: "hello"},
		})
		batchDone <- batchResponse{result: result, err: err}
	}()
	select {
	case <-block.Started():
	case <-time.After(2 * time.Second):
		t.Fatal("batch move did not start")
	}

	type singleResponse struct {
		result api.Result
		err    error
	}
	singleDone := make(chan singleResponse, 1)
	go func() {
		result, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick})
		singleDone <- singleResponse{result: result, err: err}
	}()
	waitForContractQueue(t, exec, 1)

	block.Release()
	batch := <-batchDone
	if batch.err != nil || batch.result.Status != api.StatusOK {
		t.Fatalf("batch = %#v, %v", batch.result, batch.err)
	}
	single := <-singleDone
	if single.err != nil || single.result.Status != api.StatusOK {
		t.Fatalf("single = %#v, %v", single.result, single.err)
	}

	want := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 1, Y: 1}},
		{Name: desktopfake.OpType, Text: "hello"},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
	}
	if ops := inputOperations(backend); !slices.Equal(ops, want) {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
}

func TestContractUnreadyExecutorRejectsClient(t *testing.T) {
	fixture := newTokenFixture(t)
	backend := desktopfake.New()
	backend.SetInfo(desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600},
		GeometryGeneration: 1,
	})
	exec, err := executor.New(backend, executor.Config{QueueCapacity: 2, CommandTimeout: time.Second, DesktopID: testDesktop, LeaseDuration: time.Minute, CleanupTimeout: time.Second, OutcomeRetention: time.Minute, OutcomeCapacity: 64})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = exec.Wait(ctx)
		_ = exec.Cleanup(ctx)
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := serverpkg.New(exec, mustAdmission(t), logger, fixture.auth, tokenServerConfig())
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
	_, err = c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	requireAPIError(t, err, http.StatusServiceUnavailable, api.ErrorUnavailable)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("unready executor received input: %#v", ops)
	}
}

func mustAdmission(t *testing.T) serverpkg.Admission {
	t.Helper()
	limits, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rateLimitHuge,
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rateLimitHuge,
		PerPrincipalBurst:     1000,
		GlobalPerSecond:       rateLimitHuge,
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}
	return limits
}

func waitForContractQueue(t *testing.T, exec *executor.Executor, want int) {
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

func TestContractAuthenticationAndAuthorizationErrors(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	wrong := newClient(t, client.Config{
		BaseURL:     httpServer.URL,
		BearerToken: strings.Repeat("z", 48),
	})
	_, err := wrong.Execute(context.Background(), api.Command{Action: api.ActionClick})
	requireAPIError(t, err, http.StatusUnauthorized, api.ErrorUnauthorized)

	keyboard := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.keyboard})
	_, err = keyboard.ExecuteBatch(context.Background(), []api.Command{
		{Action: api.ActionMoveMouse, X: 1, Y: 1},
		{Action: api.ActionType, Value: "hello"},
	})
	requireAPIError(t, err, http.StatusForbidden, api.ErrorForbidden)

	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for rejected commands: %v", ops)
	}
}

func TestContractTLSBearer(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewTLSServer(srv.Handler())
	defer httpServer.Close()

	pool := x509.NewCertPool()
	pool.AddCert(httpServer.Certificate())
	leaseID := acquireLease(t, httpServer.URL, fixture.full, &tls.Config{RootCAs: pool})
	c := newClient(t, client.Config{
		BaseURL:     httpServer.URL,
		BearerToken: fixture.full,
		LeaseID:     leaseID,
		TLSConfig:   &tls.Config{RootCAs: pool},
	})
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("backend operations = %#v, want one click", ops)
	}
}

func TestContractMTLS(t *testing.T) {
	pki := newTestPKI(t)
	auth := newMTLSAuthenticator(t, pki.clientFingerprint)
	srv, backend := newContractServer(t, auth, mtlsServerConfig(), nil)
	httpServer := startMTLSServer(t, srv.Handler(), pki)

	tlsConfig := &tls.Config{
		RootCAs:      pki.caPool,
		Certificates: []tls.Certificate{pki.client},
	}
	leaseID := acquireLease(t, httpServer.URL, "", tlsConfig)
	c := newClient(t, client.Config{
		BaseURL:   httpServer.URL,
		LeaseID:   leaseID,
		TLSConfig: tlsConfig,
	})
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("backend operations = %#v, want one click", ops)
	}

	unmapped := newClient(t, client.Config{
		BaseURL: httpServer.URL,
		TLSConfig: &tls.Config{
			RootCAs:      pki.caPool,
			Certificates: []tls.Certificate{pki.unmapped},
		},
	})
	_, err := unmapped.Execute(context.Background(), api.Command{Action: api.ActionClick})
	requireAPIError(t, err, http.StatusUnauthorized, api.ErrorUnauthorized)
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("unmapped certificate reached the backend: %v", ops)
	}
}

func TestContractMTLSRequiresClientCertificate(t *testing.T) {
	pki := newTestPKI(t)
	auth := newMTLSAuthenticator(t, pki.clientFingerprint)
	srv, _ := newContractServer(t, auth, mtlsServerConfig(), nil)
	httpServer := startMTLSServer(t, srv.Handler(), pki)

	c := newClient(t, client.Config{
		BaseURL:   httpServer.URL,
		TLSConfig: &tls.Config{RootCAs: pki.caPool},
	})
	_, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	if err == nil {
		t.Fatal("Execute succeeded without a client certificate")
	}
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		t.Fatalf("expected a TLS handshake failure, got APIError %v", apiErr)
	}
}

func TestContractRateLimit(t *testing.T) {
	fixture := newTokenFixture(t)
	admission, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rateLimitHuge,
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rateLimitTiny,
		PerPrincipalBurst:     1,
		GlobalPerSecond:       rateLimitHuge,
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), admission)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	leaseID := acquireLease(t, httpServer.URL, fixture.full, nil)
	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full, LeaseID: leaseID})
	if _, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("first Execute: %v", err)
	}
	_, err = c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	requireAPIError(t, err, http.StatusTooManyRequests, api.ErrorRateLimited)
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("backend operations = %d, want 1", len(ops))
	}
}

const (
	rateLimitHuge = 1_000_000
	rateLimitTiny = 0.000001
)

func inputOperations(backend *desktopfake.Backend) []desktopfake.Operation {
	operations := backend.Operations()
	filtered := make([]desktopfake.Operation, 0, len(operations))
	for _, operation := range operations {
		if operation.Name != desktopfake.OpInfo && operation.Name != desktopfake.OpCleanup {
			filtered = append(filtered, operation)
		}
	}
	return filtered
}

func newContractServer(t *testing.T, auth security.Authenticator, cfg serverpkg.Config, admission serverpkg.Admission) (*serverpkg.Server, *desktopfake.Backend) {
	t.Helper()
	srv, backend, _ := newContractServerWithExecution(t, auth, cfg, admission)
	return srv, backend
}

func newContractServerWithExecution(t *testing.T, auth security.Authenticator, cfg serverpkg.Config, admission serverpkg.Admission) (*serverpkg.Server, *desktopfake.Backend, *executor.Executor) {
	t.Helper()

	backend := desktopfake.New()
	backend.SetInfo(desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600},
		GeometryGeneration: 1,
	})
	exec, err := executor.New(backend, executor.Config{
		QueueCapacity:      16,
		CommandTimeout:     2 * time.Second,
		DesktopID:          testDesktop,
		LeaseDuration:      time.Minute,
		CleanupTimeout:     time.Second,
		OutcomeRetention:   time.Minute,
		OutcomeCapacity:    64,
		MaxScrollMagnitude: 10,
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	if err := exec.Probe(probeCtx); err != nil {
		probeCancel()
		t.Fatalf("executor.Probe: %v", err)
	}
	probeCancel()
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanupCancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})

	if admission == nil {
		limits, err := ratelimit.New(ratelimit.Config{
			PreAuthPerSecond:      rateLimitHuge,
			PreAuthBurst:          1000,
			PerPrincipalPerSecond: rateLimitHuge,
			PerPrincipalBurst:     1000,
			GlobalPerSecond:       rateLimitHuge,
			GlobalBurst:           1000,
		})
		if err != nil {
			t.Fatalf("ratelimit.New: %v", err)
		}
		admission = limits
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := serverpkg.New(exec, admission, logger, auth, cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return srv, backend, exec
}

func tokenServerConfig() serverpkg.Config {
	return serverpkg.Config{
		DesktopID:             testDesktop,
		MaxBodyBytes:          64 << 10,
		MaxConcurrentRequests: 64,
		MaxBatchCommands:      32,
		MaxTextBytes:          8192,
		MaxScrollMagnitude:    10,
		CommandTimeout:        2 * time.Second,
		AuthScheme:            "Bearer",
		EnableV1:              true,
	}
}

func v2ServerConfig() serverpkg.Config {
	cfg := tokenServerConfig()
	cfg.EnableV1 = false
	return cfg
}

func mtlsServerConfig() serverpkg.Config {
	cfg := tokenServerConfig()
	cfg.AuthScheme = ""
	return cfg
}

func newClient(t *testing.T, cfg client.Config) *client.Client {
	t.Helper()

	c, err := client.New(cfg)
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c
}

func requireAPIError(t *testing.T, err error, status int, code api.ErrorCode) *client.APIError {
	t.Helper()

	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *client.APIError", err)
	}
	if apiErr.StatusCode != status || apiErr.Code != code {
		t.Fatalf("APIError = %#v, want status %d code %s", apiErr, status, code)
	}
	return apiErr
}

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func writeSecureFile(t *testing.T, name string, data []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func newMTLSAuthenticator(t *testing.T, fingerprint string) security.Authenticator {
	t.Helper()

	content := fmt.Sprintf(`{
		"version": 1,
		"certificates": [
			{
				"id": "engine-mtls",
				"certificate_sha256": %q,
				"desktops": [%q],
				"scopes": [%q, %q, %q, %q]
			}
		]
	}`, fingerprint, testDesktop, security.ScopeDesktopRead, security.ScopeLeaseManage, security.ScopeInputMouse, security.ScopeInputKeyboard)
	path := writeSecureFile(t, "mtls-credentials.json", []byte(content))
	auth, err := security.LoadMTLSAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadMTLSAuthenticator: %v", err)
	}
	return auth
}

type testPKI struct {
	caPool            *x509.CertPool
	server            tls.Certificate
	client            tls.Certificate
	unmapped          tls.Certificate
	clientFingerprint string
}

func newTestPKI(t *testing.T) testPKI {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "RBee Contract CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	serverCert := issueCertificate(t, caCert, caKey, 2, "127.0.0.1", x509.ExtKeyUsageServerAuth,
		[]net.IP{net.ParseIP("127.0.0.1")}, []string{"localhost"})
	clientCert := issueCertificate(t, caCert, caKey, 3, "engine-mtls", x509.ExtKeyUsageClientAuth, nil, nil)
	unmappedCert := issueCertificate(t, caCert, caKey, 4, "engine-unmapped", x509.ExtKeyUsageClientAuth, nil, nil)

	fingerprint := sha256.Sum256(clientCert.Leaf.Raw)
	return testPKI{
		caPool:            caPool,
		server:            serverCert,
		client:            clientCert,
		unmapped:          unmappedCert,
		clientFingerprint: hex.EncodeToString(fingerprint[:]),
	}
}

func issueCertificate(t *testing.T, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, serial int64, commonName string, usage x509.ExtKeyUsage, ips []net.IP, dns []string) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{usage},
		BasicConstraintsValid: true,
		IPAddresses:           ips,
		DNSNames:              dns,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("load key pair: %v", err)
	}
	certificate.Leaf = parsed
	return certificate
}

func startMTLSServer(t *testing.T, handler http.Handler, pki testPKI) *httptest.Server {
	t.Helper()

	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{pki.server},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pki.caPool,
		MinVersion:   tls.VersionTLS12,
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func acquireLease(t *testing.T, baseURL, bearerToken string, tlsConfig *tls.Config) string {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, baseURL+"/v2/sessions", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("new lease request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if tlsConfig != nil {
		transport.TLSClientConfig = tlsConfig
	}
	httpClient := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		t.Fatalf("acquire lease status = %d: %s", resp.StatusCode, body)
	}
	var descriptor api.LeaseDescriptor
	if err := json.NewDecoder(resp.Body).Decode(&descriptor); err != nil {
		t.Fatalf("decode lease: %v", err)
	}
	if descriptor.LeaseID == "" {
		t.Fatal("acquire lease returned an empty lease id")
	}
	return descriptor.LeaseID
}

func TestContractLeaseLifecycleAndConflict(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	fullLease := acquireLease(t, httpServer.URL, fixture.full, nil)
	full := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full, LeaseID: fullLease})
	if _, err := full.Execute(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("leased Execute: %v", err)
	}

	rr, body := leaseRequest(t, http.MethodPost, httpServer.URL+"/v2/sessions", "{}", fixture.keyboard, "", nil)
	if rr.StatusCode != http.StatusConflict {
		t.Fatalf("second principal lease status = %d, body = %s", rr.StatusCode, body)
	}
	var apiErr api.ErrorResponse
	if err := json.Unmarshal(body, &apiErr); err != nil || apiErr.Error.Code != api.ErrorLeaseConflict {
		t.Fatalf("second principal lease error = %#v, %s", apiErr, body)
	}

	rr, body = leaseRequest(t, http.MethodDelete, httpServer.URL+"/v2/sessions/"+fullLease, "{}", fixture.full, "", nil)
	if rr.StatusCode != http.StatusOK {
		t.Fatalf("release status = %d, body = %s", rr.StatusCode, body)
	}
	if _, err := full.Execute(context.Background(), api.Command{Action: api.ActionClick}); err == nil {
		t.Fatal("released lease was accepted")
	} else {
		requireAPIError(t, err, http.StatusConflict, api.ErrorLeaseRequired)
	}

	keyboardLease := acquireLease(t, httpServer.URL, fixture.keyboard, nil)
	keyboard := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.keyboard, LeaseID: keyboardLease})
	if _, err := keyboard.Execute(context.Background(), api.Command{Action: api.ActionType, Value: "hello"}); err != nil {
		t.Fatalf("keyboard leased Execute: %v", err)
	}
	if ops := inputOperations(backend); len(ops) != 2 || ops[0].Name != desktopfake.OpClick || ops[1].Name != desktopfake.OpType {
		t.Fatalf("operations = %#v", ops)
	}
}

func TestContractV1RequiresLease(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
	_, err := c.Execute(context.Background(), api.Command{Action: api.ActionClick})
	requireAPIError(t, err, http.StatusConflict, api.ErrorLeaseRequired)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("backend was called without a lease: %v", ops)
	}
}

func leaseRequest(t *testing.T, method, url, body, bearer, leaseID string, tlsConfig *tls.Config) (*http.Response, []byte) {
	t.Helper()

	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new lease request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if leaseID != "" {
		req.Header.Set(api.LeaseHeader, leaseID)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if tlsConfig != nil {
		transport.TLSClientConfig = tlsConfig
	}
	httpClient := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("read %s %s: %v", method, url, err)
	}
	return resp, payload
}

func TestContractV2ScrollLifecycle(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, v2ServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	base := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
	capabilities, err := base.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if !slices.Contains(capabilities.Actions, "scroll") ||
		capabilities.ScrollUnit != api.ScrollUnitWheelDetent || capabilities.MaxScrollMagnitude != 10 {
		t.Fatalf("capabilities = %#v", capabilities)
	}
	lease, err := base.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	leased, err := base.WithLeaseBinding(lease)
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}
	requestID := "v2-scroll-request"
	for i := 0; i < 2; i++ {
		result, err := leased.ExecuteV2WithRequestID(context.Background(), api.NewScrollCommand(0, 3), requestID)
		if err != nil {
			t.Fatalf("ExecuteV2WithRequestID attempt %d: %v", i, err)
		}
		if result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusCompleted ||
			result.Outcome.Total != 1 || result.Outcome.Completed != 1 {
			t.Fatalf("result = %#v", result)
		}
	}
	outcome, err := leased.Outcome(context.Background(), requestID)
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.Status != string(api.OutcomeStatusCompleted) || outcome.Completed != 1 || outcome.Total != 1 {
		t.Fatalf("outcome = %#v", outcome)
	}
	batch := []api.Command{
		{Action: api.ActionClick},
		api.NewScrollCommand(0, 3),
		{Action: api.ActionClick},
	}
	batchResult, err := leased.ExecuteBatchV2(context.Background(), batch)
	if err != nil {
		t.Fatalf("ExecuteBatchV2: %v", err)
	}
	if batchResult.Status != api.StatusOK || batchResult.Outcome == nil ||
		batchResult.Outcome.Total != 3 || batchResult.Outcome.Completed != 3 {
		t.Fatalf("batch result = %#v", batchResult)
	}
	if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	want := []desktopfake.Operation{
		{Name: desktopfake.OpScroll, DX: 0, DY: 1},
		{Name: desktopfake.OpScroll, DX: 0, DY: 1},
		{Name: desktopfake.OpScroll, DX: 0, DY: 1},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
		{Name: desktopfake.OpScroll, DX: 0, DY: 1},
		{Name: desktopfake.OpScroll, DX: 0, DY: 1},
		{Name: desktopfake.OpScroll, DX: 0, DY: 1},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
	}
	if ops := inputOperations(backend); !slices.Equal(ops, want) {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
}

func TestContractV2FocusAndGuardLifecycle(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, v2ServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	backend.SetFocus(desktop.FocusStateKnown, 501, desktop.Rect{X: 100, Y: 80, Width: 500, Height: 400})
	base := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
	capabilities, err := base.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if !capabilities.FocusObservation || !capabilities.FocusGuard {
		t.Fatalf("focus capabilities = %#v", capabilities)
	}
	initial, err := base.Focus(context.Background())
	if err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if initial.FocusState != api.FocusStateKnown || initial.FocusToken == nil || len(*initial.FocusToken) != api.FocusTokenLength ||
		initial.FocusedWindowBounds == nil || *initial.FocusedWindowBounds != (api.Rect{X: 100, Y: 80, Width: 500, Height: 400}) {
		t.Fatalf("initial focus = %#v", initial)
	}
	lease, err := base.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	leased, err := base.WithLeaseBinding(lease)
	if err != nil {
		t.Fatalf("WithLeaseBinding: %v", err)
	}
	token := *initial.FocusToken

	guarded := api.Command{Action: api.ActionType, Value: "a"}
	guarded.SetExpectedFocus(token)
	result, err := leased.ExecuteV2WithRequestID(context.Background(), guarded, "focus-replay-1")
	if err != nil {
		t.Fatalf("guarded type: %v", err)
	}
	if result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusCompleted ||
		result.Outcome.Total != 1 || result.Outcome.Completed != 1 {
		t.Fatalf("guarded outcome = %#v", result.Outcome)
	}

	// Change focus; the stale guard fails before input and is replayable.
	backend.SetFocus(desktop.FocusStateKnown, 502, desktop.Rect{X: 50, Y: 60, Width: 200, Height: 150})
	beforeOps := len(backend.Operations())
	stale := api.Command{Action: api.ActionType, Value: "b"}
	stale.SetExpectedFocus(token)
	_, err = leased.ExecuteV2WithRequestID(context.Background(), stale, "focus-stale-1")
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict ||
		apiErr.Code != api.ErrorStaleFocus || apiErr.Outcome == nil ||
		apiErr.Outcome.Status != api.OutcomeStatusFailed ||
		apiErr.Outcome.Effect != api.OutcomeEffectNotStarted ||
		apiErr.Outcome.ErrorCode != api.ErrorStaleFocus || apiErr.Outcome.LeaseID != lease.LeaseID {
		t.Fatalf("stale error = %#v / %v", apiErr, err)
	}
	for _, op := range backend.Operations()[beforeOps:] {
		if op.Name == desktopfake.OpType {
			t.Fatalf("stale guarded command dispatched input: %#v", backend.Operations()[beforeOps:])
		}
	}
	outcome, err := leased.Outcome(context.Background(), "focus-stale-1")
	if err != nil {
		t.Fatalf("stale Outcome: %v", err)
	}
	if outcome.Status != string(api.OutcomeStatusFailed) || outcome.ErrorCode != api.ErrorStaleFocus ||
		outcome.Completed != 0 || outcome.Total != 1 {
		t.Fatalf("stale outcome = %#v", outcome)
	}

	// Fresh observation, then a batch with a stale middle guard preserves the
	// first command and skips the suffix.
	fresh, err := leased.Focus(context.Background())
	if err != nil || fresh.FocusState != api.FocusStateKnown || fresh.FocusToken == nil {
		t.Fatalf("fresh Focus = %#v, %v", fresh, err)
	}
	backend.SetFocus(desktop.FocusStateKnown, 503, desktop.Rect{X: 10, Y: 20, Width: 100, Height: 100})
	middle := api.Command{Action: api.ActionKeyTap, Value: "a"}
	middle.SetExpectedFocus(*fresh.FocusToken)
	batch := []api.Command{{Action: api.ActionClick}, middle, {Action: api.ActionClick}}
	beforeBatchOps := len(backend.Operations())
	batchResult, err := leased.ExecuteBatchV2(context.Background(), batch)
	if err != nil {
		t.Fatalf("ExecuteBatchV2: %v", err)
	}
	if batchResult.Status != api.StatusFailed || len(batchResult.Results) != 3 ||
		batchResult.Results[0].Status != api.StatusOK ||
		batchResult.Results[1].Status != api.StatusFailed || batchResult.Results[1].Error == nil ||
		batchResult.Results[1].Error.Code != api.ErrorStaleFocus ||
		batchResult.Results[2].Status != api.StatusSkipped ||
		batchResult.Outcome == nil || batchResult.Outcome.Status != api.OutcomeStatusFailed ||
		batchResult.Outcome.Effect != api.OutcomeEffectPartial ||
		batchResult.Outcome.Completed != 1 || batchResult.Outcome.Total != 3 ||
		batchResult.Outcome.FailedIndex != 1 || batchResult.Outcome.ErrorCode != api.ErrorStaleFocus {
		t.Fatalf("batch result = %#v", batchResult)
	}
	clicks, keyTaps := 0, 0
	for _, op := range backend.Operations()[beforeBatchOps:] {
		switch op.Name {
		case desktopfake.OpClick:
			clicks++
		case desktopfake.OpKeyTap:
			keyTaps++
		}
	}
	if clicks != 1 || keyTaps != 0 {
		t.Fatalf("batch native clicks=%d keyTaps=%d, want only the prefix click", clicks, keyTaps)
	}

	if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if _, err := base.Focus(context.Background()); err != nil {
		t.Fatalf("Focus after lease release: %v", err)
	}
}
