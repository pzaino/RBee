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
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/config"
	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
	"github.com/pzaino/RBee/pkg/client"
)

const (
	d04Token       = "d04-bearer-token-0123456789abcdef0123456789abcdef"
	d04KeyboardTok = "d04-keyboard-token-0123456789abcdef0123456789abcdef"
	d04Token2      = "d04-second-engine-token-0123456789abcdef0123456789ab"
	d04WrongToken  = "d04-wrong-bearer-token-0123456789abcdef0123456789"
)

func d04InputOperations(backend *desktopfake.Backend) []desktopfake.Operation {
	var filtered []desktopfake.Operation
	for _, operation := range backend.Operations() {
		switch operation.Name {
		case desktopfake.OpInfo, desktopfake.OpCleanup, desktopfake.OpPosition, desktopfake.OpFocus:
			continue
		default:
			filtered = append(filtered, operation)
		}
	}
	return filtered
}

func d04CountOp(backend *desktopfake.Backend, name desktopfake.OperationName) int {
	count := 0
	for _, operation := range backend.Operations() {
		if operation.Name == name {
			count++
		}
	}
	return count
}

func d04NewClient(t *testing.T, baseURL, token string, tlsConfig *tls.Config, timeout time.Duration) *client.Client {
	t.Helper()
	cfg := client.Config{BaseURL: baseURL, BearerToken: token, TLSConfig: tlsConfig}
	if timeout != 0 {
		cfg.Timeout = timeout
	}
	c, err := client.New(cfg)
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c
}

func d04ExpectTLSFailure(t *testing.T, c *client.Client, label string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var lastErr error
	for {
		_, err := c.Capabilities(ctx)
		if err == nil {
			t.Fatalf("%s unexpectedly completed an authenticated request", label)
		}
		var apiErr *client.APIError
		if errors.As(err, &apiErr) {
			t.Fatalf("%s reached HTTP layer with status %d code %s; want handshake failure", label, apiErr.StatusCode, apiErr.Code)
		}
		lastErr = err
		message := strings.ToLower(err.Error())
		if !strings.Contains(message, "connection refused") && !strings.Contains(message, "network is unreachable") {
			return err
		}
		if ctx.Err() != nil {
			t.Fatalf("%s did not produce a TLS failure before timeout: %v", label, lastErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestD04ProtocolNegotiationStaysHTTP11(t *testing.T) {
	pki := newD04PKI(t)
	creds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
	cfg := d04DefaultConfig()
	d04TLSConfig(&cfg, pki, "tls_token", creds)
	server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})

	conn := d04DialTLS(t, server.listener.Addr().String(), pki.clientTLSConfig(nil))
	defer conn.Close()
	if state := conn.(*tls.Conn).ConnectionState(); state.NegotiatedProtocol != "" {
		t.Fatalf("negotiated ALPN protocol = %q, want empty (HTTP/1.1 only)", state.NegotiatedProtocol)
	}
	reader := bufio.NewReader(conn)
	if err := d04WriteHTTPRequest(conn, http.MethodGet, "/healthz", nil, "Connection: close\r\n"); err != nil {
		t.Fatalf("health request: %v", err)
	}
	status, resp := d04ReadHTTPStatus(t, reader)
	if status != http.StatusOK || resp.Proto != "HTTP/1.1" {
		t.Fatalf("health response = %d %s, want 200 HTTP/1.1", status, resp.Proto)
	}
	base := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
	if _, err := base.Capabilities(context.Background()); err != nil {
		t.Fatalf("Capabilities over HTTP/1.1 TLS: %v", err)
	}
}

func TestD04TLSAndMTLSHandshakeMatrix(t *testing.T) {
	pki := newD04PKI(t)

	t.Run("tls_token", func(t *testing.T) {
		creds := writeD04Credentials(t, []d04TokenPrincipal{
			{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()},
			{ID: "keyboard", Token: d04KeyboardTok, Desktops: []string{"vdi-d04"}, Scopes: []string{security.ScopeDesktopRead, security.ScopeLeaseManage, security.ScopeInputKeyboard}},
		}, nil)
		cfg := d04DefaultConfig()
		d04TLSConfig(&cfg, pki, "tls_token", creds)
		server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})

		base := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
		if _, err := base.Capabilities(context.Background()); err != nil {
			t.Fatalf("trusted TLS token Capabilities: %v", err)
		}
		lease, err := base.AcquireLease(context.Background())
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		leased, err := base.WithLeaseBinding(lease)
		if err != nil {
			t.Fatalf("WithLeaseBinding: %v", err)
		}
		if _, err := leased.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
			t.Fatalf("ExecuteV2: %v", err)
		}
		if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
			t.Fatalf("ReleaseLease: %v", err)
		}
		if got := d04CountOp(server.backend, desktopfake.OpClick); got != 1 {
			t.Fatalf("click operations = %d, want 1", got)
		}

		// Keyboard-only principal acquires a lease but cannot dispatch mouse input.
		keyboard := d04NewClient(t, server.baseURL, d04KeyboardTok, pki.clientTLSConfig(nil), 0)
		keyboardLease, err := keyboard.AcquireLease(context.Background())
		if err != nil {
			t.Fatalf("keyboard AcquireLease: %v", err)
		}
		keyboardLeased, _ := keyboard.WithLeaseBinding(keyboardLease)
		_, err = keyboardLeased.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick})
		var apiErr *client.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden || apiErr.Code != api.ErrorForbidden {
			t.Fatalf("keyboard mouse error = %#v / %v, want 403 forbidden", apiErr, err)
		}
		if got := d04CountOp(server.backend, desktopfake.OpClick); got != 1 {
			t.Fatalf("forbidden command reached backend: clicks=%d", got)
		}
		if _, err := keyboard.ReleaseLease(context.Background(), keyboardLease.LeaseID); err != nil {
			t.Fatalf("keyboard ReleaseLease: %v", err)
		}

		// Wrong bearer and wrong CA fail without native input.
		opsBefore := len(server.backend.Operations())
		wrongToken := d04NewClient(t, server.baseURL, d04WrongToken, pki.clientTLSConfig(nil), 0)
		_, err = wrongToken.Capabilities(context.Background())
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized || apiErr.Code != api.ErrorUnauthorized {
			t.Fatalf("wrong token error = %#v / %v, want 401", apiErr, err)
		}
		otherPool := x509.NewCertPool()
		wrongCA := d04NewClient(t, server.baseURL, d04Token, &tls.Config{RootCAs: otherPool, MinVersion: tls.VersionTLS12}, time.Second)
		d04ExpectTLSFailure(t, wrongCA, "wrong CA")
		if len(server.backend.Operations()) != opsBefore {
			t.Fatalf("rejected TLS token clients performed native operations")
		}

		// Plaintext to a TLS listener cannot authenticate or reach native work.
		raw := d04DialTCP(t, server.listener.Addr().String())
		_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.WriteString(raw, "GET /readyz HTTP/1.1\r\nHost: x\r\n\r\n")
		_, _ = io.ReadAll(raw)
		_ = raw.Close()
		if len(server.backend.Operations()) != opsBefore {
			t.Fatalf("plaintext request to TLS listener performed native operations")
		}
		if _, err := client.New(client.Config{BaseURL: "http://10.0.0.1:3000", BearerToken: d04Token}); err == nil {
			t.Fatal("SDK accepted plaintext remote HTTP")
		}
	})

	t.Run("wrong_san_server", func(t *testing.T) {
		creds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
		cfg := d04DefaultConfig()
		d04TLSConfig(&cfg, pki, "tls_token", creds)
		cfg.Security.CertFile = pki.wrongSANCert
		cfg.Security.KeyFile = pki.wrongSANKey
		server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki, skipHealthWait: true})
		c := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), time.Second)
		err := d04ExpectTLSFailure(t, c, "wrong SAN")
		if !strings.Contains(strings.ToLower(err.Error()), "certificate") {
			t.Fatalf("wrong SAN error = %v", err)
		}
		if got := len(d04InputOperations(server.backend)); got != 0 {
			t.Fatalf("wrong-SAN client triggered %d native operations", got)
		}
	})

	t.Run("expired_server_cert", func(t *testing.T) {
		creds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
		cfg := d04DefaultConfig()
		d04TLSConfig(&cfg, pki, "tls_token", creds)
		cfg.Security.CertFile = pki.expiredCert
		cfg.Security.KeyFile = pki.expiredKey
		server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki, skipHealthWait: true})
		c := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), time.Second)
		err := d04ExpectTLSFailure(t, c, "expired server cert")
		if !strings.Contains(strings.ToLower(err.Error()), "expired") {
			t.Fatalf("expired server cert error = %v", err)
		}
		if got := len(d04InputOperations(server.backend)); got != 0 {
			t.Fatalf("expired-cert client triggered %d native operations", got)
		}
	})

	t.Run("mtls", func(t *testing.T) {
		creds := writeD04Credentials(t,
			[]d04TokenPrincipal{{ID: "fallback", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}},
			[]d04CertPrincipal{{ID: "engine-mtls", Cert: pki.clientMapped, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}},
		)
		cfg := d04DefaultConfig()
		d04TLSConfig(&cfg, pki, "mtls", creds)
		server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})

		mapped := d04NewClient(t, server.baseURL, "", pki.clientTLSConfig(&pki.clientMapped), 0)
		if _, err := mapped.Capabilities(context.Background()); err != nil {
			t.Fatalf("mapped mTLS Capabilities: %v", err)
		}
		lease, err := mapped.AcquireLease(context.Background())
		if err != nil {
			t.Fatalf("mapped mTLS AcquireLease: %v", err)
		}
		leased, _ := mapped.WithLeaseBinding(lease)
		if _, err := leased.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
			t.Fatalf("mapped mTLS ExecuteV2: %v", err)
		}
		if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
			t.Fatalf("mapped mTLS ReleaseLease: %v", err)
		}
		if got := d04CountOp(server.backend, desktopfake.OpClick); got != 1 {
			t.Fatalf("mapped mTLS clicks = %d, want 1", got)
		}

		opsBefore := len(server.backend.Operations())
		for _, tc := range []struct {
			name string
			cfg  *tls.Config
		}{
			{name: "absent client cert", cfg: pki.clientTLSConfig(nil)},
			{name: "untrusted client cert", cfg: pki.clientTLSConfig(&pki.clientUntrusted)},
			{name: "expired client cert", cfg: pki.clientTLSConfig(&pki.clientExpired)},
			{name: "wrong EKU client cert", cfg: pki.clientTLSConfig(&pki.clientWrongEKU)},
		} {
			c := d04NewClient(t, server.baseURL, "", tc.cfg, time.Second)
			d04ExpectTLSFailure(t, c, tc.name)
			if len(server.backend.Operations()) != opsBefore {
				t.Fatalf("%s performed native operations", tc.name)
			}
		}

		// A valid CA-signed but unmapped certificate reaches HTTP and is denied;
		// a bearer token in the same file is not a fallback for mTLS.
		unmapped := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(&pki.clientUnmapped), 0)
		_, err = unmapped.Capabilities(context.Background())
		var apiErr *client.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized || apiErr.Code != api.ErrorUnauthorized {
			t.Fatalf("unmapped mTLS + bearer error = %#v / %v, want 401 unauthorized", apiErr, err)
		}
		if len(server.backend.Operations()) != opsBefore {
			t.Fatalf("unmapped mTLS request performed native operations")
		}
	})
}

func TestD04TwoDesktopsIsolationAndContention(t *testing.T) {
	pki := newD04PKI(t)
	creds := writeD04Credentials(t, []d04TokenPrincipal{
		{ID: "engine1", Token: d04Token, Desktops: []string{"vdi-a", "vdi-b"}, Scopes: d04AllScopes()},
		{ID: "engine2", Token: d04Token2, Desktops: []string{"vdi-a"}, Scopes: d04AllScopes()},
	}, nil)

	makeServer := func(desktopID string) *d04RunningServer {
		cfg := d04DefaultConfig()
		cfg.Desktop.ID = desktopID
		d04TLSConfig(&cfg, pki, "tls_token", creds)
		return startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
	}
	serverA := makeServer("vdi-a")
	serverB := makeServer("vdi-b")
	if serverA.instance == serverB.instance {
		t.Fatal("two independent desktops share an instance identity")
	}
	clientA1 := d04NewClient(t, serverA.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
	clientA2 := d04NewClient(t, serverA.baseURL, d04Token2, pki.clientTLSConfig(nil), 0)
	clientB1 := d04NewClient(t, serverB.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
	clientB2 := d04NewClient(t, serverB.baseURL, d04Token2, pki.clientTLSConfig(nil), 0)

	leaseA, err := clientA1.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("acquire A: %v", err)
	}
	if leaseA.DesktopID != "vdi-a" || leaseA.InstanceID != serverA.instance {
		t.Fatalf("lease A = %#v", leaseA)
	}
	_, err = clientA2.AcquireLease(context.Background())
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != api.ErrorLeaseConflict {
		t.Fatalf("contention error = %#v / %v, want 409 lease_conflict", apiErr, err)
	}

	leaseB, err := clientB1.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("acquire B while A leased: %v", err)
	}
	if leaseB.DesktopID != "vdi-b" || leaseB.InstanceID != serverB.instance {
		t.Fatalf("lease B = %#v", leaseB)
	}
	leasedA1, _ := clientA1.WithLeaseBinding(leaseA)
	leasedB1, _ := clientB1.WithLeaseBinding(leaseB)
	if _, err := leasedB1.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("execute on B: %v", err)
	}
	if got := d04CountOp(serverB.backend, desktopfake.OpClick); got != 1 {
		t.Fatalf("desktop B clicks = %d, want 1", got)
	}
	if got := len(d04InputOperations(serverA.backend)); got != 0 {
		t.Fatalf("desktop A received %d input operations while only B ran", got)
	}

	leasedB2, _ := clientB2.WithLease(leaseB.LeaseID)
	_, err = leasedB2.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden || apiErr.Code != api.ErrorForbidden {
		t.Fatalf("wrong-desktop error = %#v / %v, want 403 forbidden", apiErr, err)
	}
	if got := d04CountOp(serverB.backend, desktopfake.OpClick); got != 1 {
		t.Fatalf("wrong-desktop command reached backend: clicks=%d", got)
	}

	leasedAWrong, _ := clientB1.WithLease(leaseA.LeaseID)
	_, err = leasedAWrong.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != api.ErrorLeaseRequired {
		t.Fatalf("foreign lease on B error = %#v / %v, want 409 lease_required", apiErr, err)
	}
	if got := d04CountOp(serverB.backend, desktopfake.OpClick); got != 1 {
		t.Fatalf("foreign lease command reached backend B: clicks=%d", got)
	}

	if _, err := leasedA1.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
		t.Fatalf("execute on A: %v", err)
	}
	if got := d04CountOp(serverA.backend, desktopfake.OpClick); got != 1 {
		t.Fatalf("desktop A clicks = %d, want 1", got)
	}
	if got := d04CountOp(serverB.backend, desktopfake.OpClick); got != 1 {
		t.Fatalf("desktop B clicks changed after A command: %d", got)
	}
	if _, err := clientA1.ReleaseLease(context.Background(), leaseA.LeaseID); err != nil {
		t.Fatalf("release A: %v", err)
	}
	// Releasing through an unbound copy is allowed by the API contract.
	if _, err := clientB1.ReleaseLease(context.Background(), leaseB.LeaseID); err != nil {
		t.Fatalf("release B: %v", err)
	}
}

func TestD04TransportFocusGeometryGuardsScrollAndWorkCosts(t *testing.T) {
	pki := newD04PKI(t)
	creds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
	cfg := d04DefaultConfig()
	d04TLSConfig(&cfg, pki, "tls_token", creds)
	server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
	recorder, ok := server.admission.(*recordingAdmission)
	if !ok {
		t.Fatal("expected recording admission")
	}
	base := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
	capabilities, err := base.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if !capabilities.FocusObservation || !capabilities.FocusGuard || capabilities.MaxScrollMagnitude != 10 {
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

	recorder.reset()
	focus, err := leased.Focus(context.Background())
	if err != nil || focus.FocusState != api.FocusStateKnown || focus.FocusToken == nil {
		t.Fatalf("Focus = %#v, %v", focus, err)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("focus work = %v, want [1]", got)
	}
	recorder.reset()
	if _, err := leased.Geometry(context.Background()); err != nil {
		t.Fatalf("Geometry: %v", err)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("geometry work = %v, want [1]", got)
	}

	token := *focus.FocusToken
	guardedType := api.Command{Action: api.ActionType, Value: "a"}
	guardedType.SetExpectedFocus(token)
	recorder.reset()
	result, err := leased.ExecuteV2(context.Background(), guardedType)
	if err != nil {
		t.Fatalf("guarded type: %v", err)
	}
	if result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusCompleted {
		t.Fatalf("guarded type outcome = %#v", result.Outcome)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("guarded type work = %v, want [2]", got)
	}
	if got := d04CountOp(server.backend, desktopfake.OpType); got != 1 {
		t.Fatalf("type operations = %d, want 1", got)
	}

	// Focus change invalidates the token before native dispatch.
	server.backend.SetFocus(desktop.FocusStateKnown, 5555, desktop.Rect{X: 10, Y: 20, Width: 200, Height: 150})
	typeBefore := d04CountOp(server.backend, desktopfake.OpType)
	recorder.reset()
	_, err = leased.ExecuteV2(context.Background(), guardedType)
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != api.ErrorStaleFocus ||
		apiErr.Outcome == nil || apiErr.Outcome.Status != api.OutcomeStatusFailed ||
		apiErr.Outcome.Effect != api.OutcomeEffectNotStarted || apiErr.Outcome.Completed != 0 || apiErr.Outcome.Total != 1 {
		t.Fatalf("stale focus error = %#v / %v", apiErr, err)
	}
	if d04CountOp(server.backend, desktopfake.OpType) != typeBefore {
		t.Fatal("stale guarded command dispatched input")
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("stale guarded type charge = %v, want [2]", got)
	}

	recorder.reset()
	fresh, err := leased.Focus(context.Background())
	if err != nil || fresh.FocusToken == nil || *fresh.FocusToken == token {
		t.Fatalf("fresh Focus = %#v, %v", fresh, err)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("fresh focus work = %v, want [1]", got)
	}
	token = *fresh.FocusToken
	targeted := api.Command{Action: api.ActionClick}
	targeted.SetTarget(120, 130)
	targeted.SetExpectedGeneration(1)
	targeted.SetExpectedFocus(token)
	recorder.reset()
	result, err = leased.ExecuteV2(context.Background(), targeted)
	if err != nil || result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusCompleted {
		t.Fatalf("targeted guarded click = %#v, %v", result, err)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("targeted guarded click work = %v, want [3]", got)
	}
	input := d04InputOperations(server.backend)
	if len(input) < 2 || input[len(input)-2].Name != desktopfake.OpMove || input[len(input)-1].Name != desktopfake.OpClick {
		t.Fatalf("targeted click input sequence = %#v", input)
	}

	recorder.reset()
	if _, err := leased.ExecuteV2(context.Background(), api.NewScrollCommand(0, 2)); err != nil {
		t.Fatalf("scroll: %v", err)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("scroll work = %v, want [2]", got)
	}
	if got := d04CountOp(server.backend, desktopfake.OpScroll); got != 2 {
		t.Fatalf("scroll detent operations = %d, want 2", got)
	}

	recorder.reset()
	scrollOpsBefore := d04CountOp(server.backend, desktopfake.OpScroll)
	_, err = leased.ExecuteV2(context.Background(), api.NewScrollCommand(0, 11))
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Code != api.ErrorInvalidRequest {
		t.Fatalf("oversized scroll error = %#v / %v", apiErr, err)
	}
	if got := recorder.work(); len(got) != 0 {
		t.Fatalf("rejected oversized scroll charged work: %v", got)
	}
	if d04CountOp(server.backend, desktopfake.OpScroll) != scrollOpsBefore {
		t.Fatal("rejected oversized scroll dispatched input")
	}

	// Mixed batch cost: click(1) + scroll(0,1)(1) + guarded type(2) = 4.
	batchType := api.Command{Action: api.ActionType, Value: "b"}
	batchType.SetExpectedFocus(token)
	recorder.reset()
	batchResult, err := leased.ExecuteBatchV2(context.Background(), []api.Command{
		{Action: api.ActionClick},
		api.NewScrollCommand(0, 1),
		batchType,
	})
	if err != nil || batchResult.Outcome == nil || batchResult.Outcome.Status != api.OutcomeStatusCompleted ||
		batchResult.Outcome.Total != 3 || batchResult.Outcome.Completed != 3 {
		t.Fatalf("mixed batch = %#v, %v", batchResult, err)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 4 {
		t.Fatalf("mixed batch work = %v, want [4]", got)
	}
	input = d04InputOperations(server.backend)
	if len(input) < 3 {
		t.Fatalf("mixed batch input = %#v", input)
	}
	tail := input[len(input)-3:]
	if tail[0].Name != desktopfake.OpClick || tail[1].Name != desktopfake.OpScroll || tail[2].Name != desktopfake.OpType || tail[2].Text != "b" {
		t.Fatalf("mixed batch input order = %#v", tail)
	}

	// V1 is disabled by default and cannot run input.
	recorder.reset()
	inputBefore := len(d04InputOperations(server.backend))
	_, err = leased.Execute(context.Background(), api.Command{Action: api.ActionClick})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Code != api.ErrorNotFound {
		t.Fatalf("v1 disabled error = %#v / %v, want 404", apiErr, err)
	}
	if len(d04InputOperations(server.backend)) != inputBefore {
		t.Fatal("disabled v1 route dispatched input")
	}
	if got := recorder.work(); len(got) != 0 {
		t.Fatalf("disabled v1 route charged work: %v", got)
	}
	if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
}

func TestD04ResponseLossReplayConflictAndCoalescing(t *testing.T) {
	pki := newD04PKI(t)
	creds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
	cfg := d04DefaultConfig()
	d04TLSConfig(&cfg, pki, "tls_token", creds)
	server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
	recorder := server.admission.(*recordingAdmission)
	base := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
	lease, err := base.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	leased, _ := base.WithLeaseBinding(lease)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Controlled response loss: send a raw authenticated request, wait until
	// native dispatch starts, close the connection without reading a response,
	// then reconcile through the SDK without a second native dispatch.
	block := server.backend.BlockNext(desktopfake.OpClick)
	raw := d04DialTLS(t, server.listener.Addr().String(), pki.clientTLSConfig(nil))
	headers := "Authorization: Bearer " + d04Token + "\r\n" +
		"X-RBee-Lease-ID: " + lease.LeaseID + "\r\n" +
		"X-RBee-Request-ID: d04-loss-1\r\n" +
		"Content-Type: application/json\r\nConnection: close\r\n"
	if err := d04WriteHTTPRequest(raw, http.MethodPost, "/v2/commands", []byte(`{"action":"click"}`), headers); err != nil {
		t.Fatalf("write raw request: %v", err)
	}
	select {
	case <-block.Started():
	case <-time.After(3 * time.Second):
		t.Fatal("raw request did not reach native dispatch")
	}
	_ = raw.Close()
	block.Release()
	// Wait for the in-process terminal record before spending one HTTP
	// control token on outcome reconciliation. The true control budget is a
	// five-request burst per principal; polling over HTTP here conflates
	// replay/coalescing coverage with control-budget timing.
	d04WaitExecutorOutcomeTerminal(t, server.exec, "engine", "d04-loss-1")
	outcome, err := leased.Outcome(ctx, "d04-loss-1")
	if err != nil {
		t.Fatalf("Outcome: %v", err)
	}
	if outcome.Status != string(api.OutcomeStatusCompleted) || outcome.Completed != 1 || outcome.Total != 1 {
		t.Fatalf("reconciled outcome = %#v", outcome)
	}
	if got := d04CountOp(server.backend, desktopfake.OpClick); got != 1 {
		t.Fatalf("clicks after response loss = %d, want 1", got)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("work after response loss = %v, want [1]", got)
	}
	result, err := leased.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d04-loss-1")
	if err != nil || result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusCompleted {
		t.Fatalf("replay after response loss = %#v, %v", result, err)
	}
	if got := d04CountOp(server.backend, desktopfake.OpClick); got != 1 {
		t.Fatalf("replay dispatched again: clicks=%d", got)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("replay was charged again: %v", got)
	}

	// Different body under the same request ID is a conflict.
	_, err = leased.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionType, Value: "x"}, "d04-loss-1")
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != api.ErrorRequestIDConflict {
		t.Fatalf("different body conflict = %#v / %v, want 409 request_id_conflict", apiErr, err)
	}
	if d04CountOp(server.backend, desktopfake.OpType) != 0 {
		t.Fatal("conflicting request executed input")
	}
	if got := recorder.work(); len(got) != 1 {
		t.Fatalf("conflict charged work: %v", got)
	}

	// Concurrent duplicates coalesce and dispatch/charge once.
	recorder.reset()
	block = server.backend.BlockNext(desktopfake.OpClick)
	results := make(chan error, 2)
	go func() {
		_, err := leased.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d04-concurrent-1")
		results <- err
	}()
	select {
	case <-block.Started():
	case <-time.After(3 * time.Second):
		t.Fatal("first concurrent request did not reach native dispatch")
	}
	go func() {
		_, err := leased.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d04-concurrent-1")
		results <- err
	}()
	// Deterministically prove the duplicate joined the in-flight request before
	// releasing native execution; no sleep-based ordering is used.
	d04WaitExecutorMetric(t, server.exec, "rbee_request_replay_coalescing_total", "1")
	block.Release()
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatalf("concurrent duplicate error: %v", err)
		}
	}
	if got := d04CountOp(server.backend, desktopfake.OpClick); got != 2 {
		t.Fatalf("clicks after concurrent duplicate = %d, want 2", got)
	}
	if got := recorder.work(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("concurrent duplicate work = %v, want [1]", got)
	}

	// A closed-lease retained record still conflicts with a different lease.
	if _, err := leased.ReleaseLease(ctx, lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	lease2, err := base.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("AcquireLease second: %v", err)
	}
	leased2, _ := base.WithLeaseBinding(lease2)
	recorder.reset()
	_, err = leased2.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d04-loss-1")
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != api.ErrorRequestIDConflict {
		t.Fatalf("different lease conflict = %#v / %v, want 409 request_id_conflict", apiErr, err)
	}
	if got := d04CountOp(server.backend, desktopfake.OpClick); got != 2 {
		t.Fatalf("different lease replay dispatched input: clicks=%d", got)
	}
	if got := recorder.work(); len(got) != 0 {
		t.Fatalf("different lease conflict charged work: %v", got)
	}
	if _, err := leased2.ReleaseLease(ctx, lease2.LeaseID); err != nil {
		t.Fatalf("ReleaseLease second: %v", err)
	}
	if got := recorder.controlCount(); got != 5 {
		t.Fatalf("control charges = %d, want exactly the finite burst of 5", got)
	}
}

func TestD04RestartInvalidatesIdentityLeaseFocusTokenAndOutcome(t *testing.T) {
	pki := newD04PKI(t)
	creds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
	cfg := d04DefaultConfig()
	d04TLSConfig(&cfg, pki, "tls_token", creds)

	first := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
	base1 := d04NewClient(t, first.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
	lease1, err := base1.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("first AcquireLease: %v", err)
	}
	leased1, _ := base1.WithLeaseBinding(lease1)
	focus1, err := leased1.Focus(context.Background())
	if err != nil || focus1.FocusToken == nil {
		t.Fatalf("first Focus = %#v, %v", focus1, err)
	}
	guard1 := api.Command{Action: api.ActionType, Value: "a"}
	guard1.SetExpectedFocus(*focus1.FocusToken)
	if _, err := leased1.ExecuteV2WithRequestID(context.Background(), guard1, "d04-restart-1"); err != nil {
		t.Fatalf("first guarded type: %v", err)
	}
	if got := d04CountOp(first.backend, desktopfake.OpType); got != 1 {
		t.Fatalf("first type operations = %d, want 1", got)
	}
	if err := first.stop(); err != nil {
		t.Fatalf("first stop: %v", err)
	}

	second := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
	if second.instance == first.instance {
		t.Fatal("restart reused the process instance identity")
	}
	base2 := d04NewClient(t, second.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
	var apiErr *client.APIError
	_, err = base2.Outcome(context.Background(), "d04-restart-1")
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Code != api.ErrorNotFound {
		t.Fatalf("post-restart outcome error = %#v / %v, want 404 not_found", apiErr, err)
	}
	if got := len(d04InputOperations(second.backend)); got != 0 {
		t.Fatalf("outcome lookup after restart auto-retried input: %#v", d04InputOperations(second.backend))
	}

	// The old bound lease client fails identity validation, and the old lease
	// identifier cannot execute on the new instance.
	oldBoundOnNew, err := base2.WithLeaseBinding(lease1)
	if err != nil {
		t.Fatalf("binding stale descriptor to new base: %v", err)
	}
	if _, err := oldBoundOnNew.Capabilities(context.Background()); !errors.Is(err, client.ErrProtocol) {
		t.Fatalf("old bound client capabilities error = %v, want ErrProtocol", err)
	}
	_, err = base2.LeaseStatus(context.Background(), lease1.LeaseID)
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("old lease status error = %v, want 404", err)
	}
	_, err = oldBoundOnNew.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("old lease command error = %#v / %v, want 409", apiErr, err)
	}
	if got := len(d04InputOperations(second.backend)); got != 0 {
		t.Fatalf("old lease command dispatched input: %#v", d04InputOperations(second.backend))
	}

	lease2, err := base2.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("second AcquireLease: %v", err)
	}
	leased2, _ := base2.WithLeaseBinding(lease2)
	oldFocusGuard := api.Command{Action: api.ActionType, Value: "b"}
	oldFocusGuard.SetExpectedFocus(*focus1.FocusToken)
	_, err = leased2.ExecuteV2(context.Background(), oldFocusGuard)
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != api.ErrorStaleFocus {
		t.Fatalf("stale focus across restart error = %#v / %v, want 409 stale_focus", apiErr, err)
	}
	if got := len(d04InputOperations(second.backend)); got != 0 {
		t.Fatalf("stale focus across restart dispatched input: %#v", d04InputOperations(second.backend))
	}
	focus2, err := leased2.Focus(context.Background())
	if err != nil || focus2.FocusToken == nil || *focus2.FocusToken == *focus1.FocusToken {
		t.Fatalf("second Focus = %#v, %v", focus2, err)
	}
	newGuard := api.Command{Action: api.ActionType, Value: "c"}
	newGuard.SetExpectedFocus(*focus2.FocusToken)
	if _, err := leased2.ExecuteV2(context.Background(), newGuard); err != nil {
		t.Fatalf("fresh guarded type after restart: %v", err)
	}
	if got := d04CountOp(second.backend, desktopfake.OpType); got != 1 {
		t.Fatalf("new type operations = %d, want 1", got)
	}
	if _, err := leased2.ReleaseLease(context.Background(), lease2.LeaseID); err != nil {
		t.Fatalf("second ReleaseLease: %v", err)
	}
}

func TestD04ControlLivenessUnderNativeSaturationAndTCPExhaustion(t *testing.T) {
	pki := newD04PKI(t)
	creds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
	cfg := d04DefaultConfig()
	cfg.Server.MaxConnections = 2
	cfg.Server.MaxConcurrentRequests = 1
	cfg.Execution.CommandTimeout = config.Duration(4 * time.Second)
	cfg.Execution.MaxCommandTimeout = config.Duration(10 * time.Second)
	d04TLSConfig(&cfg, pki, "tls_token", creds)
	server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
	bounded := server.listener.(*boundedListener)
	d04WaitFor(t, time.Second, "health connection release", func() bool {
		return bounded.ActiveConnections() == 0
	})

	control := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 2*time.Second)
	lease, err := control.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	if _, err := control.Capabilities(context.Background()); err != nil {
		t.Fatalf("pre-saturation Capabilities: %v", err)
	}
	if bounded.ActiveConnections() != 1 {
		t.Fatalf("persistent control connection count = %d, want 1", bounded.ActiveConnections())
	}

	command := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 5*time.Second)
	leased, _ := command.WithLeaseBinding(lease)
	block := server.backend.BlockNext(desktopfake.OpClick)
	defer block.Release()
	commandDone := make(chan error, 1)
	go func() {
		_, err := leased.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick})
		commandDone <- err
	}()
	select {
	case <-block.Started():
	case <-time.After(3 * time.Second):
		t.Fatal("command did not reach native saturation")
	}
	d04WaitFor(t, 2*time.Second, "capacity saturated", func() bool {
		return bounded.ActiveConnections() == 2
	})

	// Control remains available over its established authenticated connection
	// while the only native handler slot is occupied.
	if _, err := control.Capabilities(context.Background()); err != nil {
		t.Fatalf("control failed during native saturation: %v", err)
	}

	// A new TCP connection cannot be accepted while both slots are occupied.
	third := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 300*time.Millisecond)
	start := time.Now()
	_, err = third.Capabilities(context.Background())
	if err == nil {
		t.Fatal("new connection succeeded while the TCP connection cap was saturated")
	}
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		t.Fatalf("unaccepted connection reached HTTP layer: %#v", apiErr)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("unaccepted connection attempt took %s", elapsed)
	}
	if bounded.ActiveConnections() != 2 {
		t.Fatalf("active connection count changed under TCP exhaustion: %d", bounded.ActiveConnections())
	}

	block.Release()
	select {
	case err := <-commandDone:
		if err != nil {
			t.Fatalf("blocked command error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked command did not finish")
	}
	third.CloseIdleConnections()
	command.CloseIdleConnections()
	d04WaitFor(t, 2*time.Second, "command connection released", func() bool {
		return bounded.ActiveConnections() == 1
	})
	fresh := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 2*time.Second)
	if _, err := fresh.Capabilities(context.Background()); err != nil {
		t.Fatalf("new connection after freeing slot: %v", err)
	}
	fresh.CloseIdleConnections()
	if _, err := control.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	control.CloseIdleConnections()
}

func TestD04LogsRedactBearerFocusTextWindowIDAndKeyMarkers(t *testing.T) {
	pki := newD04PKI(t)
	validToken := "D04-BEARER-SECRET-MARKER-0123456789abcdef0123456789"
	wrongToken := "D04-WRONG-BEARER-MARKER-0123456789abcdef0123456789"
	textMarker := "D04-TYPED-TEXT-MARKER"
	privateKeyMarker := "D04-PRIVATE-KEY-MARKER"
	const rawWindowID = uint32(4294967295)
	creds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: validToken, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
	cfg := d04DefaultConfig()
	d04TLSConfig(&cfg, pki, "tls_token", creds)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	backend := desktopfake.New()
	backend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600}, GeometryGeneration: 1})
	backend.SetFocus(desktop.FocusStateKnown, rawWindowID, desktop.Rect{X: 100, Y: 80, Width: 300, Height: 200})
	server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki, logger: logger, logBuf: &logBuf, backend: backend})

	base := d04NewClient(t, server.baseURL, validToken, pki.clientTLSConfig(nil), 0)
	focus, err := base.Focus(context.Background())
	if err != nil || focus.FocusToken == nil {
		t.Fatalf("Focus = %#v, %v", focus, err)
	}
	focusToken := *focus.FocusToken
	lease, err := base.AcquireLease(context.Background())
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	leased, _ := base.WithLeaseBinding(lease)
	guarded := api.Command{Action: api.ActionType, Value: textMarker}
	guarded.SetExpectedFocus(focusToken)
	if _, err := leased.ExecuteV2WithRequestID(context.Background(), guarded, "d04-log-request"); err != nil {
		t.Fatalf("guarded type: %v", err)
	}
	bad := d04NewClient(t, server.baseURL, wrongToken, pki.clientTLSConfig(nil), 0)
	if _, err := bad.Capabilities(context.Background()); err == nil {
		t.Fatal("wrong bearer unexpectedly succeeded")
	}
	if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if err := server.stop(); err != nil {
		t.Fatalf("server stop: %v", err)
	}

	// Malformed key material containing a marker must not leak through errors
	// or structured logs.
	badKey := writePEMFile(t, t.TempDir(), "bad.key", []byte("-----BEGIN PRIVATE KEY-----\n"+privateKeyMarker+"\n-----END PRIVATE KEY-----\n"), 0o600)
	_, tlsErr := loadTLSConfig(config.SecurityConfig{Mode: "tls_token", CertFile: pki.serverCertFile, KeyFile: badKey, CredentialsFile: creds})
	if tlsErr == nil {
		t.Fatal("malformed private key unexpectedly loaded")
	}
	logger.Error("Failed to configure TLS", "error_class", "startup_failed", "error", tlsErr)

	logs := logBuf.String()
	if !strings.Contains(logs, "authentication failed") || !strings.Contains(logs, "command completed") {
		t.Fatalf("expected audit/debug events missing from captured logs: %s", logs)
	}
	for name, marker := range map[string]string{
		"valid bearer":  validToken,
		"wrong bearer":  wrongToken,
		"focus token":   focusToken,
		"typed text":    textMarker,
		"raw window id": fmt.Sprint(rawWindowID),
		"lease id":      lease.LeaseID,
		"private key":   privateKeyMarker,
	} {
		if strings.Contains(logs, marker) {
			t.Errorf("logs leaked %s marker", name)
		}
	}
}

func TestD04PrivateNetworkTransportOutsideLoopback(t *testing.T) {
	addr4 := strings.TrimSpace(os.Getenv("RBEE_D04_PRIVATE_ADDR4"))
	addr6 := strings.TrimSpace(os.Getenv("RBEE_D04_PRIVATE_ADDR6"))
	var addrs []string
	for _, addr := range []string{addr4, addr6} {
		if addr != "" {
			parsed, err := netip.ParseAddr(addr)
			if err != nil || !parsed.IsPrivate() || parsed.IsLoopback() || parsed.IsUnspecified() {
				t.Fatalf("private test address %q must be an explicit private literal", addr)
			}
			addrs = append(addrs, addr)
		}
	}
	if len(addrs) == 0 {
		t.Skip("set RBEE_D04_PRIVATE_ADDR4/RBEE_D04_PRIVATE_ADDR6 inside an isolated network namespace")
	}
	pki := newD04PKI(t)
	tokenCreds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
	mtlsCreds := writeD04Credentials(t, nil, []d04CertPrincipal{{ID: "engine-mtls", Cert: pki.clientMapped, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}})

	for _, addr := range addrs {
		host := addr
		t.Run("tls_token/"+host, func(t *testing.T) {
			cfg := d04DefaultConfig()
			cfg.Server.Host = host
			cfg.Server.AllowRemote = true
			d04TLSConfig(&cfg, pki, "tls_token", tokenCreds)
			server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
			if !strings.Contains(server.baseURL, host) {
				t.Fatalf("private base URL = %s, want host %s", server.baseURL, host)
			}
			base := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
			if _, err := base.Capabilities(context.Background()); err != nil {
				t.Fatalf("private TLS token Capabilities: %v", err)
			}
			lease, err := base.AcquireLease(context.Background())
			if err != nil {
				t.Fatalf("private TLS token AcquireLease: %v", err)
			}
			leased, _ := base.WithLeaseBinding(lease)
			focus, err := leased.Focus(context.Background())
			if err != nil || focus.FocusToken == nil {
				t.Fatalf("private TLS token Focus = %#v, %v", focus, err)
			}
			guard := api.Command{Action: api.ActionType, Value: "p"}
			guard.SetExpectedFocus(*focus.FocusToken)
			if _, err := leased.ExecuteV2(context.Background(), guard); err != nil {
				t.Fatalf("private TLS token guarded type: %v", err)
			}
			if got := d04CountOp(server.backend, desktopfake.OpType); got != 1 {
				t.Fatalf("private TLS token type operations = %d", got)
			}
			if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
				t.Fatalf("private TLS token ReleaseLease: %v", err)
			}
		})
		t.Run("mtls/"+host, func(t *testing.T) {
			cfg := d04DefaultConfig()
			cfg.Server.Host = host
			cfg.Server.AllowRemote = true
			d04TLSConfig(&cfg, pki, "mtls", mtlsCreds)
			server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
			base := d04NewClient(t, server.baseURL, "", pki.clientTLSConfig(&pki.clientMapped), 0)
			if _, err := base.Capabilities(context.Background()); err != nil {
				t.Fatalf("private mTLS Capabilities: %v", err)
			}
			lease, err := base.AcquireLease(context.Background())
			if err != nil {
				t.Fatalf("private mTLS AcquireLease: %v", err)
			}
			leased, _ := base.WithLeaseBinding(lease)
			if _, err := leased.ExecuteV2(context.Background(), api.Command{Action: api.ActionClick}); err != nil {
				t.Fatalf("private mTLS ExecuteV2: %v", err)
			}
			if got := d04CountOp(server.backend, desktopfake.OpClick); got != 1 {
				t.Fatalf("private mTLS click operations = %d", got)
			}
			if _, err := leased.ReleaseLease(context.Background(), lease.LeaseID); err != nil {
				t.Fatalf("private mTLS ReleaseLease: %v", err)
			}
		})
	}
}

func TestD04OversizedBodyAndHeaderOverTLSAreBounded(t *testing.T) {
	pki := newD04PKI(t)
	creds := writeD04Credentials(t, []d04TokenPrincipal{{ID: "engine", Token: d04Token, Desktops: []string{"vdi-d04"}, Scopes: d04AllScopes()}}, nil)
	cfg := d04DefaultConfig()
	d04TLSConfig(&cfg, pki, "tls_token", creds)
	cfg.Server.MaxBodyBytes = 64
	cfg.Server.MaxHeaderBytes = 512
	server := startD04Server(t, d04ServerOptions{cfg: cfg, pki: pki})
	addr := server.listener.Addr().String()

	// Declared oversized body is rejected before decoding/execution and the
	// connection is closed or reusable without leaking a slot.
	raw := d04DialTLS(t, addr, pki.clientTLSConfig(nil))
	_ = raw.SetDeadline(time.Now().Add(3 * time.Second))
	headers := "Authorization: Bearer " + d04Token + "\r\nContent-Type: application/json\r\nContent-Length: 100000\r\nConnection: close\r\n"
	if _, err := io.WriteString(raw, "POST /v2/commands HTTP/1.1\r\nHost: test\r\n"+headers+"\r\n"); err != nil {
		t.Fatalf("write oversized body request: %v", err)
	}
	status, _ := d04ReadHTTPStatus(t, bufio.NewReader(raw))
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", status)
	}
	_ = raw.Close()

	// Oversized headers are rejected with 431 and release the slot.
	raw = d04DialTLS(t, addr, pki.clientTLSConfig(nil))
	_ = raw.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(raw, "GET /healthz HTTP/1.1\r\nHost: test\r\nX-Pad: "+strings.Repeat("a", 16384)+"\r\n\r\n"); err != nil {
		t.Fatalf("write oversized header request: %v", err)
	}
	line, _ := bufio.NewReader(raw).ReadString('\n')
	if !strings.Contains(line, "431") {
		t.Fatalf("oversized header response line = %q, want 431", line)
	}
	_ = raw.Close()
	bounded := server.listener.(*boundedListener)
	d04WaitFor(t, 2*time.Second, "rejected connections released", func() bool {
		return bounded.ActiveConnections() == 0
	})

	// Subsequent valid authenticated client still connects and runs.
	base := d04NewClient(t, server.baseURL, d04Token, pki.clientTLSConfig(nil), 0)
	if _, err := base.Capabilities(context.Background()); err != nil {
		t.Fatalf("valid client after oversized requests: %v", err)
	}
	if got := len(d04InputOperations(server.backend)); got != 0 {
		t.Fatalf("rejected oversized requests dispatched input: %#v", d04InputOperations(server.backend))
	}
}
