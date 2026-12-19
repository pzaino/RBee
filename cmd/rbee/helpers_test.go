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
	"bytes"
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
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/config"
	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/ratelimit"
	"github.com/pzaino/RBee/internal/security"
	serverpkg "github.com/pzaino/RBee/internal/server"
	"golang.org/x/time/rate"
)

type d04PKI struct {
	dir      string
	caFile   string
	caPool   *x509.CertPool
	caPEM    []byte
	server   tls.Certificate
	serverIP []net.IP

	serverCertFile string
	serverKeyFile  string
	wrongSANCert   string
	wrongSANKey    string
	expiredCert    string
	expiredKey     string
	wrongEKUCert   string
	wrongEKUKey    string

	clientMapped       tls.Certificate
	clientMappedFprint string
	clientUnmapped     tls.Certificate
	clientUntrusted    tls.Certificate
	clientExpired      tls.Certificate
	clientWrongEKU     tls.Certificate
}

func d04IssueCertificate(t *testing.T, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, serial int64, commonName string, eku x509.ExtKeyUsage, ips []net.IP, dns []string, notBefore, notAfter time.Time) (tls.Certificate, []byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{eku},
		BasicConstraintsValid: true,
		IPAddresses:           ips,
		DNSNames:              dns,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create certificate %s: %v", commonName, err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate %s: %v", commonName, err)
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
	return certificate, certPEM, keyPEM
}

func d04WritePEM(t *testing.T, dir, name string, data []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", name, err)
	}
	return path
}

func d04PrivateTestIPs() []net.IP {
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1"), net.ParseIP("10.77.0.1"), net.ParseIP("fd77::1")}
	for _, env := range []string{"RBEE_D04_PRIVATE_ADDR4", "RBEE_D04_PRIVATE_ADDR6"} {
		if value := strings.TrimSpace(os.Getenv(env)); value != "" {
			if ip := net.ParseIP(value); ip != nil {
				ips = append(ips, ip)
			}
		}
	}
	return ips
}

func newD04PKI(t *testing.T) *d04PKI {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "RBee D04 Test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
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
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)
	caFile := d04WritePEM(t, dir, "ca.pem", caPEM, 0o644)

	ips := d04PrivateTestIPs()
	serverCert, serverCertPEM, serverKeyPEM := d04IssueCertificate(t, caCert, caKey, 10, "rbee-loopback", x509.ExtKeyUsageServerAuth, ips, nil, now.Add(-time.Hour), now.Add(time.Hour))
	serverCertFile := d04WritePEM(t, dir, "server.crt", serverCertPEM, 0o644)
	serverKeyFile := d04WritePEM(t, dir, "server.key", serverKeyPEM, 0o600)

	_, wrongSANPEM, wrongSANKeyPEM := d04IssueCertificate(t, caCert, caKey, 11, "wrong-san", x509.ExtKeyUsageServerAuth, nil, []string{"wrong.example"}, now.Add(-time.Hour), now.Add(time.Hour))
	wrongSANFile := d04WritePEM(t, dir, "wrong-san.crt", wrongSANPEM, 0o644)
	wrongSANKeyFile := d04WritePEM(t, dir, "wrong-san.key", wrongSANKeyPEM, 0o600)

	_, expiredPEM, expiredKeyPEM := d04IssueCertificate(t, caCert, caKey, 12, "expired", x509.ExtKeyUsageServerAuth, []net.IP{net.ParseIP("127.0.0.1")}, nil, now.Add(-2*time.Hour), now.Add(-time.Hour))
	expiredFile := d04WritePEM(t, dir, "expired.crt", expiredPEM, 0o644)
	expiredKeyFile := d04WritePEM(t, dir, "expired.key", expiredKeyPEM, 0o600)

	_, wrongEKUPEM, wrongEKUKeyPEM := d04IssueCertificate(t, caCert, caKey, 13, "wrong-eku", x509.ExtKeyUsageClientAuth, []net.IP{net.ParseIP("127.0.0.1")}, nil, now.Add(-time.Hour), now.Add(time.Hour))
	wrongEKUFile := d04WritePEM(t, dir, "wrong-eku.crt", wrongEKUPEM, 0o644)
	wrongEKUKeyFile := d04WritePEM(t, dir, "wrong-eku.key", wrongEKUKeyPEM, 0o600)

	clientMapped, _, _ := d04IssueCertificate(t, caCert, caKey, 20, "engine-mapped", x509.ExtKeyUsageClientAuth, nil, nil, now.Add(-time.Hour), now.Add(time.Hour))
	clientUnmapped, _, _ := d04IssueCertificate(t, caCert, caKey, 21, "engine-unmapped", x509.ExtKeyUsageClientAuth, nil, nil, now.Add(-time.Hour), now.Add(time.Hour))
	clientExpired, _, _ := d04IssueCertificate(t, caCert, caKey, 22, "engine-expired", x509.ExtKeyUsageClientAuth, nil, nil, now.Add(-2*time.Hour), now.Add(-time.Hour))
	clientWrongEKU, _, _ := d04IssueCertificate(t, caCert, caKey, 23, "engine-wrong-eku", x509.ExtKeyUsageServerAuth, nil, nil, now.Add(-time.Hour), now.Add(time.Hour))

	untrustedCAKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate untrusted CA key: %v", err)
	}
	untrustedCATemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(50),
		Subject:               pkix.Name{CommonName: "RBee D04 Untrusted CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	untrustedCADER, err := x509.CreateCertificate(rand.Reader, untrustedCATemplate, untrustedCATemplate, &untrustedCAKey.PublicKey, untrustedCAKey)
	if err != nil {
		t.Fatalf("create untrusted CA: %v", err)
	}
	untrustedCACert, err := x509.ParseCertificate(untrustedCADER)
	if err != nil {
		t.Fatalf("parse untrusted CA: %v", err)
	}
	clientUntrusted, _, _ := d04IssueCertificate(t, untrustedCACert, untrustedCAKey, 24, "engine-untrusted", x509.ExtKeyUsageClientAuth, nil, nil, now.Add(-time.Hour), now.Add(time.Hour))
	fingerprint := sha256.Sum256(clientMapped.Leaf.Raw)

	return &d04PKI{
		dir:                dir,
		caFile:             caFile,
		caPool:             caPool,
		caPEM:              caPEM,
		server:             serverCert,
		serverIP:           ips,
		serverCertFile:     serverCertFile,
		serverKeyFile:      serverKeyFile,
		wrongSANCert:       wrongSANFile,
		wrongSANKey:        wrongSANKeyFile,
		expiredCert:        expiredFile,
		expiredKey:         expiredKeyFile,
		wrongEKUCert:       wrongEKUFile,
		wrongEKUKey:        wrongEKUKeyFile,
		clientMapped:       clientMapped,
		clientMappedFprint: hex.EncodeToString(fingerprint[:]),
		clientUnmapped:     clientUnmapped,
		clientUntrusted:    clientUntrusted,
		clientExpired:      clientExpired,
		clientWrongEKU:     clientWrongEKU,
	}
}

func (p *d04PKI) clientTLSConfig(cert *tls.Certificate) *tls.Config {
	cfg := &tls.Config{RootCAs: p.caPool, MinVersion: tls.VersionTLS12}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	return cfg
}

func d04WithServerName(cfg *tls.Config, addr string) *tls.Config {
	clone := cfg.Clone()
	if clone.ServerName == "" {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			host = addr
		}
		clone.ServerName = host
	}
	return clone
}

type d04TokenPrincipal struct {
	ID       string
	Token    string
	Desktops []string
	Scopes   []string
}

type d04CertPrincipal struct {
	ID       string
	Cert     tls.Certificate
	Desktops []string
	Scopes   []string
}

func d04AllScopes() []string {
	return []string{security.ScopeDesktopRead, security.ScopeLeaseManage, security.ScopeInputMouse, security.ScopeInputKeyboard}
}

func writeD04Credentials(t *testing.T, tokens []d04TokenPrincipal, certs []d04CertPrincipal) string {
	t.Helper()
	type tokenJSON struct {
		ID          string   `json:"id"`
		TokenSHA256 string   `json:"token_sha256"`
		Desktops    []string `json:"desktops"`
		Scopes      []string `json:"scopes"`
	}
	type certJSON struct {
		ID                string   `json:"id"`
		CertificateSHA256 string   `json:"certificate_sha256"`
		Desktops          []string `json:"desktops"`
		Scopes            []string `json:"scopes"`
	}
	doc := struct {
		Version      int         `json:"version"`
		Principals   []tokenJSON `json:"principals,omitempty"`
		Certificates []certJSON  `json:"certificates,omitempty"`
	}{Version: 1}
	for _, principal := range tokens {
		sum := sha256.Sum256([]byte(principal.Token))
		doc.Principals = append(doc.Principals, tokenJSON{
			ID:          principal.ID,
			TokenSHA256: hex.EncodeToString(sum[:]),
			Desktops:    principal.Desktops,
			Scopes:      principal.Scopes,
		})
	}
	for _, principal := range certs {
		leaf := principal.Cert.Leaf
		if leaf == nil && len(principal.Cert.Certificate) > 0 {
			parsed, err := x509.ParseCertificate(principal.Cert.Certificate[0])
			if err != nil {
				t.Fatalf("parse client certificate: %v", err)
			}
			leaf = parsed
		}
		if leaf == nil {
			t.Fatal("client certificate has no leaf")
		}
		sum := sha256.Sum256(leaf.Raw)
		doc.Certificates = append(doc.Certificates, certJSON{
			ID:                principal.ID,
			CertificateSHA256: hex.EncodeToString(sum[:]),
			Desktops:          principal.Desktops,
			Scopes:            principal.Scopes,
		})
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal credentials: %v", err)
	}
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write credentials: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod credentials: %v", err)
	}
	return path
}

func d04DefaultConfig() config.Config {
	cfg := config.Default()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = 0
	cfg.Execution.QueueCapacity = 8
	cfg.Execution.CommandTimeout = config.Duration(2 * time.Second)
	cfg.Execution.MaxCommandTimeout = config.Duration(5 * time.Second)
	cfg.Execution.LeaseDuration = config.Duration(30 * time.Second)
	cfg.Execution.CleanupTimeout = config.Duration(time.Second)
	cfg.Execution.ShutdownTimeout = config.Duration(3 * time.Second)
	cfg.Execution.OutcomeRetention = config.Duration(time.Minute)
	cfg.Execution.OutcomeCapacity = 64
	cfg.Desktop.ID = "vdi-d04"
	cfg.Security.Mode = "local_token"
	cfg.API.EnableV1 = false
	return cfg
}

func d04TLSConfig(cfg *config.Config, pki *d04PKI, mode string, credentialsFile string) {
	cfg.Security.Mode = mode
	cfg.Security.CredentialsFile = credentialsFile
	cfg.Security.CertFile = pki.serverCertFile
	cfg.Security.KeyFile = pki.serverKeyFile
	if mode == "mtls" {
		cfg.Security.CAFile = pki.caFile
	}
}

type recordingAdmission struct {
	inner    *ratelimit.Set
	mu       sync.Mutex
	works    []int
	controls int
}

func newRecordingAdmission(t *testing.T) *recordingAdmission {
	t.Helper()
	set, err := ratelimit.New(ratelimit.Config{
		PreAuthPerSecond:      rate.Limit(100000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(100000),
		PerPrincipalBurst:     1000,
		GlobalPerSecond:       rate.Limit(100000),
		GlobalBurst:           1000,
	})
	if err != nil {
		t.Fatalf("ratelimit.New: %v", err)
	}
	return &recordingAdmission{inner: set}
}

func (a *recordingAdmission) AllowPreAuth(source string) bool { return a.inner.AllowPreAuth(source) }

func (a *recordingAdmission) ReserveWork(principalID string, work int) (func(), func(), bool, string) {
	commit, cancel, allowed, stage := a.inner.ReserveWork(principalID, work)
	if allowed {
		a.mu.Lock()
		a.works = append(a.works, work)
		a.mu.Unlock()
	}
	return commit, cancel, allowed, stage
}

func (a *recordingAdmission) AllowControl(principalID string) bool {
	a.mu.Lock()
	a.controls++
	a.mu.Unlock()
	return a.inner.AllowControl(principalID)
}

func (a *recordingAdmission) AllowMetrics(principalID string) bool {
	return a.inner.AllowMetrics(principalID)
}

func (a *recordingAdmission) work() []int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]int(nil), a.works...)
}

func (a *recordingAdmission) reset() {
	a.mu.Lock()
	a.works = nil
	a.mu.Unlock()
}

func (a *recordingAdmission) controlCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.controls
}

func d04WaitExecutorOutcomeTerminal(t *testing.T, exec *executor.Executor, principalID, requestID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if record, found := exec.RequestOutcome(principalID, requestID); found && record.Terminal {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("executor outcome %q did not become terminal", requestID)
		}
		time.Sleep(time.Millisecond)
	}
}

func d04WaitExecutorMetric(t *testing.T, exec *executor.Executor, sample, want string) {
	t.Helper()
	prefix := sample + " "
	deadline := time.Now().Add(3 * time.Second)
	for {
		payload, err := metrics.Render(exec.MetricsSnapshot())
		if err != nil {
			t.Fatalf("render metrics: %v", err)
		}
		for _, line := range strings.Split(string(payload), "\n") {
			if strings.HasPrefix(line, prefix) && strings.TrimPrefix(line, prefix) == want {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("executor metric %s did not become %s", sample, want)
		}
		time.Sleep(time.Millisecond)
	}
}

type d04ServerOptions struct {
	cfg            config.Config
	pki            *d04PKI
	logger         *slog.Logger
	logBuf         *bytes.Buffer
	backend        *desktopfake.Backend
	admission      serverpkg.Admission
	skipHealthWait bool
}

type d04RunningServer struct {
	cfg       config.Config
	profile   security.Profile
	server    *serverpkg.Server
	exec      *executor.Executor
	backend   *desktopfake.Backend
	listener  net.Listener
	baseURL   string
	instance  string
	logBuf    *bytes.Buffer
	admission serverpkg.Admission
	cancel    context.CancelFunc
	errCh     chan error
	stopOnce  sync.Once
	stopErr   error
}

func startD04Server(t *testing.T, opts d04ServerOptions) *d04RunningServer {
	t.Helper()
	cfg := opts.cfg
	profile, err := security.LoadProfile(cfg.Security)
	if err != nil {
		t.Fatalf("LoadProfile: %v", err)
	}
	auth, err := security.NewAuthenticator(profile)
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	tlsConfig, err := loadTLSConfig(cfg.Security)
	if err != nil {
		t.Fatalf("loadTLSConfig: %v", err)
	}
	admission := opts.admission
	if admission == nil {
		admission = newRecordingAdmission(t)
	}
	logger := opts.logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	backend := opts.backend
	if backend == nil {
		backend = desktopfake.New()
		backend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600}, GeometryGeneration: 1})
		backend.SetFocus(desktop.FocusStateKnown, 424242, desktop.Rect{X: 100, Y: 80, Width: 300, Height: 200})
	}
	exec, err := executor.New(backend, executor.Config{
		QueueCapacity:      cfg.Execution.QueueCapacity,
		CommandTimeout:     cfg.Execution.CommandTimeout.Std(),
		DesktopID:          cfg.Desktop.ID,
		LeaseDuration:      cfg.Execution.LeaseDuration.Std(),
		CleanupTimeout:     cfg.Execution.CleanupTimeout.Std(),
		OutcomeRetention:   cfg.Execution.OutcomeRetention.Std(),
		OutcomeCapacity:    cfg.Execution.OutcomeCapacity,
		MaxScrollMagnitude: cfg.Execution.MaxScrollMagnitude,
		ProbeInterval:      cfg.Desktop.ProbeInterval.Std(),
		Logger:             logger,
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
	authScheme := "Bearer"
	if profile.Mode == security.ModeMTLS {
		authScheme = ""
	}
	var listener net.Listener
	srv, err := serverpkg.New(exec, admission, logger, auth, serverpkg.Config{
		DesktopID:             cfg.Desktop.ID,
		MaxBodyBytes:          cfg.Server.MaxBodyBytes,
		MaxConcurrentRequests: cfg.Server.MaxConcurrentRequests,
		MaxBatchCommands:      cfg.Execution.MaxBatchCommands,
		MaxTextBytes:          cfg.Execution.MaxTextBytes,
		MaxScrollMagnitude:    cfg.Execution.MaxScrollMagnitude,
		CommandTimeout:        cfg.Execution.CommandTimeout.Std(),
		AuthScheme:            authScheme,
		EnableV1:              cfg.API.EnableV1,
		EnableMetrics:         cfg.Observability.EnableMetrics,
		TCPStats: func() metrics.TCPStats {
			if bounded, ok := listener.(*boundedListener); ok {
				return bounded.MetricsSnapshot()
			}
			return metrics.TCPStats{}
		},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	listener, err = openListener(cfg, profile, tlsConfig != nil)
	if err != nil {
		t.Fatalf("openListener: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	serveCtx := ctx
	srvForServe := newHTTPServer(cfg, srv.Handler())
	go func() {
		errCh <- serve(serveCtx, srvForServe, listener, tlsConfig, cfg.Execution.ShutdownTimeout.Std(), cfg.Execution.CleanupTimeout.Std(), srv, logger)
	}()
	scheme := "http"
	if tlsConfig != nil {
		scheme = "https"
	}
	baseURL := scheme + "://" + listener.Addr().String()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer waitCancel()
	if !opts.skipHealthWait {
		var healthTLS *tls.Config
		if tlsConfig != nil {
			if opts.pki == nil {
				t.Fatalf("TLS server start requires pki for health check")
			}
			var healthCert *tls.Certificate
			if profile.Mode == security.ModeMTLS {
				healthCert = &opts.pki.clientMapped
			}
			healthTLS = opts.pki.clientTLSConfig(healthCert)
		}
		healthClient := &http.Client{
			Timeout: 300 * time.Millisecond,
			Transport: &http.Transport{
				Proxy:             nil,
				DisableKeepAlives: true,
				TLSClientConfig:   healthTLS,
			},
		}
		for {
			req, _ := http.NewRequestWithContext(waitCtx, http.MethodGet, baseURL+"/healthz", nil)
			resp, reqErr := healthClient.Do(req)
			if reqErr == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					break
				}
			}
			if waitCtx.Err() != nil {
				_ = listener.Close()
				cancel()
				t.Fatalf("server did not become ready at %s: %v", baseURL, reqErr)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	running := &d04RunningServer{
		cfg:       cfg,
		profile:   profile,
		server:    srv,
		exec:      exec,
		backend:   backend,
		listener:  listener,
		baseURL:   baseURL,
		instance:  exec.InstanceID(),
		logBuf:    opts.logBuf,
		admission: admission,
		cancel:    cancel,
		errCh:     errCh,
	}
	t.Cleanup(func() {
		if err := running.stop(); err != nil && !t.Failed() {
			t.Errorf("server shutdown: %v", err)
		}
	})
	return running
}

func (s *d04RunningServer) stop() error {
	s.stopOnce.Do(func() {
		s.cancel()
		timeout := s.cfg.Execution.ShutdownTimeout.Std() + s.cfg.Execution.CleanupTimeout.Std() + 2*time.Second
		select {
		case s.stopErr = <-s.errCh:
		case <-time.After(timeout):
			s.stopErr = fmt.Errorf("server did not stop within %s", timeout)
			_ = s.listener.Close()
		}
	})
	return s.stopErr
}
