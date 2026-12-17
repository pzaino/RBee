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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fastReadiness(baseURL string) ReadinessOptions {
	return ReadinessOptions{
		BaseURL:        baseURL,
		Timeout:        500 * time.Millisecond,
		Interval:       20 * time.Millisecond,
		RequestTimeout: 200 * time.Millisecond,
	}
}

func writeTokenFile(t *testing.T, dir, token string) string {
	t.Helper()
	path := filepath.Join(dir, "metrics.token")
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod token file: %v", err)
	}
	return path
}

func TestWaitReadyClassifiesHealthReadyAndMetricsStates(t *testing.T) {
	t.Run("ready", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz", "/readyz":
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		result := WaitReady(fastReadiness(server.URL))
		if result.Status != "ready" || result.ExitCode != ExitReady || result.HealthCode != 200 || result.ReadyCode != 200 {
			t.Fatalf("ready result = %+v", result)
		}
	})

	t.Run("faulted with authenticated metrics", func(t *testing.T) {
		token := "deployment-test-metrics-token"
		var sawAuth atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				w.WriteHeader(http.StatusOK)
			case "/readyz":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "/metrics":
				if r.Header.Get("Authorization") == "Bearer "+token {
					sawAuth.Store(true)
				}
				_, _ = w.Write([]byte("# TYPE rbee_executor_state gauge\nrbee_executor_state{state=\"faulted\"} 1\n"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.MetricsURL = server.URL + "/metrics"
		opts.MetricsTokenFile = writeTokenFile(t, t.TempDir(), token)
		result := WaitReady(opts)
		if result.Status != "faulted" || result.ExitCode != ExitFaulted || result.MetricsState != "faulted" {
			t.Fatalf("faulted result = %+v", result)
		}
		if !sawAuth.Load() {
			t.Fatal("metrics query did not use bearer token from protected file")
		}
		if strings.Contains(result.String(), token) {
			t.Fatalf("result string leaked metrics token: %s", result.String())
		}
	})

	t.Run("draining with authenticated metrics", func(t *testing.T) {
		token := "deployment-test-drain-token"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				w.WriteHeader(http.StatusOK)
			case "/readyz":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "/metrics":
				_, _ = w.Write([]byte("rbee_executor_state{state=\"draining\"} 1\n"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.MetricsURL = server.URL + "/metrics"
		opts.MetricsTokenFile = writeTokenFile(t, t.TempDir(), token)
		result := WaitReady(opts)
		if result.Status != "draining" || result.ExitCode != ExitDraining || result.MetricsState != "draining" {
			t.Fatalf("draining result = %+v", result)
		}
	})

	t.Run("unready does not infer desktop fault from failed scrape", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/healthz":
				w.WriteHeader(http.StatusOK)
			case "/readyz":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "/metrics":
				w.WriteHeader(http.StatusUnauthorized)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.Timeout = 150 * time.Millisecond
		opts.MetricsURL = server.URL + "/metrics"
		opts.MetricsTokenFile = writeTokenFile(t, t.TempDir(), "wrong-token")
		result := WaitReady(opts)
		if result.Status != "unready" || result.ExitCode != ExitUnready || !result.TimedOut {
			t.Fatalf("unready result = %+v", result)
		}
		if result.MetricsState == "faulted" {
			t.Fatalf("failed metrics scrape classified faulted: %+v", result)
		}
	})

	t.Run("ready after bounded polling", func(t *testing.T) {
		var readyCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.URL.Path == "/readyz" {
				if readyCalls.Add(1) < 3 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusOK)
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()
		opts := fastReadiness(server.URL)
		opts.Timeout = 1 * time.Second
		result := WaitReady(opts)
		if result.Status != "ready" || result.ExitCode != ExitReady {
			t.Fatalf("polling result = %+v", result)
		}
		if readyCalls.Load() < 3 {
			t.Fatalf("ready calls = %d, want at least 3", readyCalls.Load())
		}
	})
}

func TestWaitReadyDistinguishesUnreachableSaturationAndProcessExit(t *testing.T) {
	t.Run("prebind connection refused while process alive", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		addr := listener.Addr().String()
		_ = listener.Close()
		opts := fastReadiness("http://" + addr)
		opts.Timeout = 150 * time.Millisecond
		opts.PID = os.Getpid()
		result := WaitReady(opts)
		if result.Status != "unreachable" || result.ExitCode != ExitUnreachable || !result.TimedOut || !strings.Contains(result.Detail, "connection_refused") {
			t.Fatalf("unreachable result = %+v", result)
		}
	})

	t.Run("accepted but blocked timeout remains unreachable not faulted", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		var conns []net.Conn
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				conns = append(conns, conn)
			}
		}()
		opts := fastReadiness("http://" + listener.Addr().String())
		opts.Timeout = 180 * time.Millisecond
		opts.RequestTimeout = 50 * time.Millisecond
		result := WaitReady(opts)
		_ = listener.Close()
		<-done
		for _, conn := range conns {
			_ = conn.Close()
		}
		if result.Status != "unreachable" || result.ExitCode != ExitUnreachable || !result.TimedOut || !strings.Contains(result.Detail, "timeout") {
			t.Fatalf("blocked connection result = %+v", result)
		}
	})

	t.Run("process exit", func(t *testing.T) {
		command := exec.Command("sh", "-c", "exit 0")
		if err := command.Run(); err != nil {
			t.Fatalf("helper process: %v", err)
		}
		opts := fastReadiness("http://127.0.0.1:1")
		opts.PID = command.Process.Pid
		result := WaitReady(opts)
		if result.Status != "process_exit" || result.ExitCode != ExitProcessExit {
			t.Fatalf("process exit result = %+v", result)
		}
	})
}

func TestWaitReadyValidationBoundsAndErrorClassification(t *testing.T) {
	noEnv := ReadinessOptions{}
	if result := WaitReady(noEnv); result.Status != "error" || result.ExitCode != ExitError {
		t.Fatalf("empty options result = %+v", result)
	}
	cases := []ReadinessOptions{
		{BaseURL: "http://192.0.2.1:3000", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second},
		{BaseURL: "http://user:pass@127.0.0.1:3000", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second},
		{BaseURL: "ftp://127.0.0.1:3000", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second},
		{BaseURL: "http://127.0.0.1:3000/?x=1", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second},
		{BaseURL: "http://127.0.0.1:3000", Timeout: 0, Interval: time.Millisecond, RequestTimeout: time.Second},
		{BaseURL: "http://127.0.0.1:3000", Timeout: time.Second, Interval: 0, RequestTimeout: time.Second},
		{BaseURL: "http://127.0.0.1:3000", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: 0},
		{BaseURL: "http://127.0.0.1:3000", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second, PID: -1},
		{BaseURL: "http://127.0.0.1:3000", Timeout: time.Second, Interval: time.Millisecond, RequestTimeout: time.Second, MetricsTokenFile: "/missing"},
	}
	for i, opts := range cases {
		result := WaitReady(opts)
		if result.Status != "error" || result.ExitCode != ExitError {
			t.Fatalf("invalid case %d result = %+v, want setup error", i, result)
		}
	}

	dir := t.TempDir()
	badMode := filepath.Join(dir, "bad-mode.token")
	if err := os.WriteFile(badMode, []byte("token"), 0o644); err != nil {
		t.Fatalf("write bad mode token: %v", err)
	}
	opts := ReadinessOptions{
		BaseURL:          "http://127.0.0.1:1/metrics",
		MetricsURL:       "http://127.0.0.1:1/metrics",
		MetricsTokenFile: badMode,
		Timeout:          time.Second,
		Interval:         time.Millisecond,
		RequestTimeout:   time.Second,
	}
	if result := WaitReady(opts); result.Status != "error" {
		t.Fatalf("group-readable token file accepted: %+v", result)
	}
}

func TestWaitReadyInvalidMaterialAndTLSMTLSVerification(t *testing.T) {
	dir := t.TempDir()
	caCert, serverCert, _, _, _ := generateReadinessPKI(t, dir)
	serverTLS := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{serverCert},
	}
	mtlsServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	pool := x509.NewCertPool()
	caParsed, err := x509.ParseCertificate(caCert.Certificate[0])
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	pool.AddCert(caParsed)
	serverTLS.ClientAuth = tls.RequireAndVerifyClientCert
	serverTLS.ClientCAs = pool
	mtlsServer.TLS = serverTLS
	mtlsServer.StartTLS()
	defer mtlsServer.Close()

	baseOpts := func() ReadinessOptions {
		opts := fastReadiness(mtlsServer.URL)
		opts.CAFile = caCertFile(dir)
		opts.CertFile = clientCertFile(dir)
		opts.KeyFile = clientKeyFile(dir)
		return opts
	}
	result := WaitReady(baseOpts())
	if result.Status != "ready" || result.ExitCode != ExitReady {
		t.Fatalf("verified mTLS readiness result = %+v", result)
	}

	wrongCA := filepath.Join(dir, "wrong-ca.crt")
	writeSelfSignedCA(t, wrongCA)
	opts := baseOpts()
	opts.CAFile = wrongCA
	result = WaitReady(opts)
	if result.Status != "error" || result.ExitCode != ExitError || result.Detail != "tls_error" {
		t.Fatalf("wrong CA result = %+v, want terminal tls_error", result)
	}

	opts = baseOpts()
	opts.CertFile = ""
	opts.KeyFile = ""
	result = WaitReady(opts)
	if result.ExitCode == ExitReady {
		t.Fatalf("mTLS without client certificate unexpectedly became ready: %+v", result)
	}
	if result.Status != "error" && result.Status != "unreachable" {
		t.Fatalf("missing client certificate result = %+v", result)
	}

	opts = baseOpts()
	opts.PID = os.Getpid()
	opts.Timeout = 250 * time.Millisecond
	opts.RequestTimeout = 100 * time.Millisecond
	opts.Interval = 25 * time.Millisecond
	opts.CertFile, opts.KeyFile = writeOtherClientPair(t, dir)
	result = WaitReady(opts)
	if result.ExitCode == ExitReady {
		t.Fatalf("untrusted client certificate unexpectedly became ready: %+v", result)
	}
	// Cert/key parse/load errors are setup errors and must fail closed.
	opts = baseOpts()
	opts.CAFile = filepath.Join(dir, "missing-ca")
	if result := WaitReady(opts); result.Status != "error" {
		t.Fatalf("missing CA result = %+v", result)
	}
	opts = baseOpts()
	opts.CertFile = clientCertFile(dir)
	opts.KeyFile = ""
	if result := WaitReady(opts); result.Status != "error" {
		t.Fatalf("cert without key result = %+v", result)
	}

	// Plaintext against a TLS endpoint must never become ready.
	parsed, _ := url.Parse(mtlsServer.URL)
	parsed.Scheme = "http"
	opts = fastReadiness(parsed.String())
	opts.Timeout = 150 * time.Millisecond
	opts.Interval = 20 * time.Millisecond
	opts.RequestTimeout = 50 * time.Millisecond
	result = WaitReady(opts)
	if result.ExitCode == ExitReady {
		t.Fatalf("plaintext readiness against TLS endpoint succeeded: %+v", result)
	}
}

func generateReadinessPKI(t *testing.T, dir string) (ca tls.Certificate, serverCert tls.Certificate, serverKeyBytes []byte, clientCert tls.Certificate, clientKeyBytes []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "RBee Readiness Test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPath := caCertFile(dir)
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}

	makeLeaf := func(serial int64, cn string, eku x509.ExtKeyUsage, sanIP net.IP) (tls.Certificate, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate leaf key: %v", err)
		}
		template := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
		}
		if sanIP != nil {
			template.IPAddresses = []net.IP{sanIP}
		}
		der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatalf("create leaf cert: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatalf("marshal leaf key: %v", err)
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatalf("leaf key pair: %v", err)
		}
		return pair, keyPEM
	}
	serverCert, serverKeyBytes = makeLeaf(2, "127.0.0.1", x509.ExtKeyUsageServerAuth, net.ParseIP("127.0.0.1"))
	clientCert, clientKeyBytes = makeLeaf(3, "rbee-probe", x509.ExtKeyUsageClientAuth, nil)
	clientPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientCert.Certificate[0]})
	if err := os.WriteFile(clientCertFile(dir), clientPEM, 0o600); err != nil {
		t.Fatalf("write client cert: %v", err)
	}
	if err := os.WriteFile(clientKeyFile(dir), clientKeyBytes, 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{caDER}}, serverCert, serverKeyBytes, clientCert, clientKeyBytes
}

func caCertFile(dir string) string     { return filepath.Join(dir, "ca.crt") }
func clientCertFile(dir string) string { return filepath.Join(dir, "client.crt") }
func clientKeyFile(dir string) string  { return filepath.Join(dir, "client.key") }

func writeSelfSignedCA(t *testing.T, path string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(99),
		Subject:               pkix.Name{CommonName: "Unrelated CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create unrelated CA: %v", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write unrelated CA: %v", err)
	}
}

func writeOtherClientPair(t *testing.T, dir string) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate unrelated key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(100),
		Subject:      pkix.Name{CommonName: "Unrelated client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create unrelated cert: %v", err)
	}
	certPath := filepath.Join(dir, "other.crt")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write unrelated cert: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal unrelated key: %v", err)
	}
	keyPath := filepath.Join(dir, "other.key")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write unrelated key: %v", err)
	}
	return certPath, keyPath
}
