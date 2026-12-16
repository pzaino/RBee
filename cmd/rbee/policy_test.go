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
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pzaino/RBee/internal/config"
	"github.com/pzaino/RBee/internal/security"
)

func d04NoEnv(string) (string, bool) { return "", false }

func d04EnvMap(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func d04WriteConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rbee.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func d04RemoteConfigJSON(mode string) string {
	return `{
		"server": {"host": "192.168.1.10", "port": 39999, "allow_remote": true},
		"security": {
			"mode": "` + mode + `",
			"cert_file": "/certs/server.crt",
			"key_file": "/certs/server.key",
			"ca_file": "/certs/ca.crt",
			"credentials_file": "/run/rbee/credentials"
		},
		"desktop": {"id": "vdi-d04"}
	}`
}

func d04AssertStartupRejected(t *testing.T, cfg config.Config, loadErr error) {
	t.Helper()
	if loadErr != nil {
		return
	}
	if err := startupPolicyError(cfg); err == nil {
		t.Fatalf("remote configuration for mode %q was not refused", cfg.Security.Mode)
	}
}

func TestD04ShippedCLIRefusesRemoteForAllProfilesAndPaths(t *testing.T) {
	for _, mode := range []string{"local_token", "tls_token", "mtls"} {
		t.Run(mode+"/config-file", func(t *testing.T) {
			path := d04WriteConfigFile(t, d04RemoteConfigJSON(mode))
			cfg, err := config.Load(config.LoadOptions{Path: path, LookupEnv: d04NoEnv})
			d04AssertStartupRejected(t, cfg, err)
		})
		t.Run(mode+"/environment", func(t *testing.T) {
			path := d04WriteConfigFile(t, `{
				"server": {"host": "127.0.0.1", "port": 39999},
				"security": {
					"mode": "local_token",
					"cert_file": "/certs/server.crt",
					"key_file": "/certs/server.key",
					"ca_file": "/certs/ca.crt",
					"credentials_file": "/run/rbee/credentials"
				},
				"desktop": {"id": "vdi-d04"}
			}`)
			env := d04EnvMap(map[string]string{
				"RBEE_SERVER_HOST":               "192.168.1.10",
				"RBEE_SERVER_ALLOW_REMOTE":       "true",
				"RBEE_SECURITY_MODE":             mode,
				"RBEE_SECURITY_CERT_FILE":        "/certs/server.crt",
				"RBEE_SECURITY_KEY_FILE":         "/certs/server.key",
				"RBEE_SECURITY_CA_FILE":          "/certs/ca.crt",
				"RBEE_SECURITY_CREDENTIALS_FILE": "/run/rbee/credentials",
			})
			cfg, err := config.Load(config.LoadOptions{Path: path, LookupEnv: env})
			d04AssertStartupRejected(t, cfg, err)
		})
		t.Run(mode+"/cli-host-flag", func(t *testing.T) {
			remoteConfig := d04WriteConfigFile(t, d04RemoteConfigJSON(mode))
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			options := newCLIOptions(fs)
			args := []string{"-config", remoteConfig, "-host", "192.168.1.10"}
			if mode == "tls_token" {
				args = append(args, "-sslmode", "tls_token")
			}
			if mode == "mtls" {
				args = append(args, "-sslmode", "mtls")
			}
			if mode == "local_token" {
				args = append(args, "-sslmode", "disable")
			}
			if err := fs.Parse(args); err != nil {
				t.Fatalf("parse flags: %v", err)
			}
			loadOptions, err := options.loadOptions(fs)
			if err != nil {
				t.Fatalf("loadOptions: %v", err)
			}
			loadOptions.LookupEnv = d04NoEnv
			cfg, err := config.Load(loadOptions)
			d04AssertStartupRejected(t, cfg, err)
		})
	}
}

func TestD04LoadTLSConfigRejectsBadMaterialsAndRedactsMarker(t *testing.T) {
	pki := newD04PKI(t)
	marker := "D04-PRIVATE-KEY-MARKER"
	badKey := filepath.Join(t.TempDir(), "bad.key")
	if err := os.WriteFile(badKey, []byte("-----BEGIN PRIVATE KEY-----\n"+marker+"\n-----END PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatalf("write bad key: %v", err)
	}
	badCA := filepath.Join(t.TempDir(), "bad-ca.pem")
	if err := os.WriteFile(badCA, []byte("-----BEGIN CERTIFICATE-----\n"+marker+"\n-----END CERTIFICATE-----\n"), 0o644); err != nil {
		t.Fatalf("write bad CA: %v", err)
	}

	tests := []struct {
		name string
		cfg  config.SecurityConfig
	}{
		{name: "missing cert", cfg: config.SecurityConfig{Mode: "tls_token", CertFile: "/missing/cert", KeyFile: pki.serverKeyFile, CredentialsFile: "/missing/creds"}},
		{name: "mismatched key pair", cfg: config.SecurityConfig{Mode: "tls_token", CertFile: pki.serverCertFile, KeyFile: pki.expiredKey, CredentialsFile: "/missing/creds"}},
		{name: "malformed key PEM", cfg: config.SecurityConfig{Mode: "tls_token", CertFile: pki.serverCertFile, KeyFile: badKey, CredentialsFile: "/missing/creds"}},
		{name: "empty trust pool", cfg: config.SecurityConfig{Mode: "mtls", CertFile: pki.serverCertFile, KeyFile: pki.serverKeyFile, CAFile: badCA, CredentialsFile: "/missing/creds"}},
		{name: "missing CA", cfg: config.SecurityConfig{Mode: "mtls", CertFile: pki.serverCertFile, KeyFile: pki.serverKeyFile, CAFile: "/missing/ca", CredentialsFile: "/missing/creds"}},
		{name: "unknown mode", cfg: config.SecurityConfig{Mode: "bogus"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadTLSConfig(tt.cfg)
			if err == nil {
				t.Fatal("loadTLSConfig unexpectedly succeeded")
			}
			if strings.Contains(err.Error(), marker) {
				t.Fatalf("error leaked private key/CA marker: %v", err)
			}
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
			logger.Error("Failed to configure TLS", "error_class", "startup_failed", "error", err)
			if strings.Contains(logBuf.String(), marker) {
				t.Fatalf("log leaked private key/CA marker: %s", logBuf.String())
			}
		})
	}
}

func TestD04ListenBoundRejectsMismatchAndClosesListener(t *testing.T) {
	pki := newD04PKI(t)
	cfg := d04DefaultConfig()
	d04TLSConfig(&cfg, pki, "tls_token", "/unused")
	profile := security.Profile{Mode: security.ModeTLSToken}
	called := false
	var mismatched net.Listener
	_, err := listenBound(cfg, profile, true, func(string, string) (net.Listener, error) {
		called = true
		// Return a wildcard listener even though the intended host is loopback.
		listener, listenErr := net.Listen("tcp", "0.0.0.0:0")
		mismatched = listener
		return listener, listenErr
	})
	if err == nil {
		t.Fatal("listenBound accepted a mismatched wildcard listener")
	}
	if !called {
		t.Fatal("listenBound did not invoke the listen seam for a valid intended host")
	}
	if mismatched == nil {
		t.Fatal("listen seam did not return a listener")
	}
	if _, acceptErr := mismatched.Accept(); acceptErr == nil || !errors.Is(acceptErr, net.ErrClosed) {
		t.Fatalf("mismatched listener was not closed: Accept error = %v", acceptErr)
	}

	// Invalid intended host must be rejected before the listen seam is called.
	cfg.Server.Host = "vdi.example.com"
	cfg.Server.AllowRemote = true
	called = false
	if _, err := listenBound(cfg, security.Profile{Mode: security.ModeTLSToken}, true, func(string, string) (net.Listener, error) {
		called = true
		return net.Listen("tcp", "127.0.0.1:0")
	}); err == nil {
		t.Fatal("listenBound accepted a DNS hostname")
	}
	if called {
		t.Fatal("listenBound opened a socket for an invalid intended host")
	}
}
