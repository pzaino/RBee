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
				"scopes": [%q, %q]
			},
			{
				"id": "keyboard",
				"token_sha256": %q,
				"desktops": [%q],
				"scopes": [%q]
			}
		]
	}`,
		tokenDigest(fullToken), testDesktop, security.ScopeInputMouse, security.ScopeInputKeyboard,
		tokenDigest(keyboardToken), testDesktop, security.ScopeInputKeyboard,
	)
	path := writeSecureFile(t, "credentials.json", []byte(content))
	auth, err := security.LoadTokenAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadTokenAuthenticator: %v", err)
	}
	return tokenFixture{full: fullToken, keyboard: keyboardToken, auth: auth}
}

func TestContractCommandOverHTTP(t *testing.T) {
	fixture := newTokenFixture(t)
	srv, backend := newContractServer(t, fixture.auth, tokenServerConfig(), nil)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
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

	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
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

	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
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

	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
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
	exec, err := executor.New(backend, executor.Config{QueueCapacity: 2, CommandTimeout: time.Second})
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
	c := newClient(t, client.Config{
		BaseURL:     httpServer.URL,
		BearerToken: fixture.full,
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

	c := newClient(t, client.Config{
		BaseURL: httpServer.URL,
		TLSConfig: &tls.Config{
			RootCAs:      pki.caPool,
			Certificates: []tls.Certificate{pki.client},
		},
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

	c := newClient(t, client.Config{BaseURL: httpServer.URL, BearerToken: fixture.full})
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
		QueueCapacity:  16,
		CommandTimeout: 2 * time.Second,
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
		CommandTimeout:        2 * time.Second,
		AuthScheme:            "Bearer",
	}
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
				"scopes": [%q, %q]
			}
		]
	}`, fingerprint, testDesktop, security.ScopeInputMouse, security.ScopeInputKeyboard)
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
