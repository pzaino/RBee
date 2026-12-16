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

package security

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pzaino/RBee/internal/config"
)

const testToken = "test-token-0123456789abcdef0123456789abcdef"

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func credentialJSON(id, hash string) string {
	return fmt.Sprintf(`{
		"version": 1,
		"principals": [
			{
				"id": %q,
				"token_sha256": %q,
				"desktops": ["vdi-1"],
				"scopes": ["desktop.read", "lease.manage", "input.mouse", "input.keyboard"]
			}
		]
	}`, id, hash)
}

func certificateCredentialJSON(id, fingerprint string) string {
	return fmt.Sprintf(`{
		"version": 1,
		"certificates": [
			{
				"id": %q,
				"certificate_sha256": %q,
				"desktops": ["vdi-1"],
				"scopes": ["desktop.read", "lease.manage", "input.mouse", "input.keyboard"]
			}
		]
	}`, id, fingerprint)
}

func certificateFingerprint(certificate *x509.Certificate) string {
	sum := sha256.Sum256(certificate.Raw)
	return hex.EncodeToString(sum[:])
}

func writeFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write file: %v", err)
	}
	return path
}

func writeCredentials(t *testing.T) string {
	t.Helper()
	return writeFile(t, credentialJSON("engine-1", hashToken(testToken)), 0o600)
}

func TestLoadTokenAuthenticator(t *testing.T) {
	path := writeCredentials(t)
	authenticator, err := LoadTokenAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadTokenAuthenticator: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	principal, err := authenticator.Authenticate(req)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if principal.ID != "engine-1" {
		t.Fatalf("principal id = %q", principal.ID)
	}
	if len(principal.Desktops) != 1 || principal.Desktops[0] != "vdi-1" {
		t.Fatalf("principal desktops = %#v", principal.Desktops)
	}
	if len(principal.Scopes) != 4 {
		t.Fatalf("principal scopes = %#v", principal.Scopes)
	}
}

func TestAuthenticateRejectsInvalidCredentials(t *testing.T) {
	path := writeCredentials(t)
	authenticator, err := LoadTokenAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadTokenAuthenticator: %v", err)
	}

	tests := []struct {
		name   string
		header string
	}{
		{name: "missing"},
		{name: "wrong scheme", header: "Basic " + testToken},
		{name: "unknown token", header: "Bearer " + strings.Repeat("x", len(testToken))},
		{name: "short token", header: "Bearer short"},
		{name: "extra fields", header: "Bearer " + testToken + " extra"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/rb", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			_, err := authenticator.Authenticate(req)
			if !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("Authenticate error = %v, want ErrUnauthenticated", err)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Fatalf("authentication error leaked token: %v", err)
			}
		})
	}
}

func TestAuthenticateIsCaseInsensitiveForScheme(t *testing.T) {
	path := writeCredentials(t)
	authenticator, err := LoadTokenAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadTokenAuthenticator: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", nil)
	req.Header.Set("Authorization", "bearer "+testToken)
	if _, err := authenticator.Authenticate(req); err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
}

func TestLoadMTLSAuthenticator(t *testing.T) {
	clientCert := &x509.Certificate{Raw: []byte("client-certificate-der")}
	path := writeFile(t, certificateCredentialJSON("engine-mtls", certificateFingerprint(clientCert)), 0o600)

	authenticator, err := LoadMTLSAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadMTLSAuthenticator: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/rb", nil)
	req.TLS = &tls.ConnectionState{
		VerifiedChains: [][]*x509.Certificate{{clientCert}},
	}
	principal, err := authenticator.Authenticate(req)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if principal.ID != "engine-mtls" {
		t.Fatalf("principal id = %q", principal.ID)
	}
}

func TestMTLSAuthenticatorRejectsUnverifiedOrUnknownCertificates(t *testing.T) {
	clientCert := &x509.Certificate{Raw: []byte("client-certificate-der")}
	unknownCert := &x509.Certificate{Raw: []byte("unknown-certificate-der")}
	path := writeFile(t, certificateCredentialJSON("engine-mtls", certificateFingerprint(clientCert)), 0o600)
	authenticator, err := LoadMTLSAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadMTLSAuthenticator: %v", err)
	}

	tests := []struct {
		name string
		tls  *tls.ConnectionState
	}{
		{name: "no TLS state"},
		{name: "no verified chain", tls: &tls.ConnectionState{}},
		{name: "empty verified chain", tls: &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{}}}},
		{name: "unknown certificate", tls: &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{unknownCert}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/rb", nil)
			req.TLS = tt.tls
			req.Header.Set("Authorization", "Bearer "+testToken)
			if _, err := authenticator.Authenticate(req); !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("Authenticate error = %v, want ErrUnauthenticated", err)
			}
		})
	}
}

func TestMTLSCredentialsValidation(t *testing.T) {
	clientCert := &x509.Certificate{Raw: []byte("client-certificate-der")}
	fingerprint := certificateFingerprint(clientCert)

	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "no certificates", content: `{"version": 1}`, want: "at least one certificate"},
		{name: "invalid id", content: certificateCredentialJSON("bad id", fingerprint), want: "invalid certificate principal id"},
		{name: "invalid fingerprint", content: certificateCredentialJSON("engine-mtls", "bad"), want: "certificate_sha256"},
		{name: "duplicate digest", content: fmt.Sprintf(`{"version":1,"certificates":[
			{"id":"engine-one","certificate_sha256":%q,"desktops":["vdi-1"],"scopes":["desktop.read"]},
			{"id":"engine-two","certificate_sha256":%q,"desktops":["vdi-2"],"scopes":["desktop.read"]}
		]}`, fingerprint, fingerprint), want: "duplicate certificate digest"},
		{name: "unknown scope", content: `{"version":1,"certificates":[{"id":"engine-mtls","certificate_sha256":"` + fingerprint + `","desktops":["vdi-1"],"scopes":["desktop.write"]}]}`, want: "unsupported scope"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeFile(t, tt.content, 0o600)
			_, err := LoadMTLSAuthenticator(path)
			if err == nil {
				t.Fatal("LoadMTLSAuthenticator unexpectedly succeeded")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}

func TestCredentialsValidation(t *testing.T) {
	hash := hashToken(testToken)
	valid := credentialJSON("engine-1", hash)

	tests := []struct {
		name    string
		content string
		mode    os.FileMode
		want    string
	}{
		{name: "unknown field", content: strings.Replace(valid, `"version": 1,`, `"version": 1, "extra": true,`, 1), want: "unknown field"},
		{name: "extra document", content: valid + `{}`, want: "more than one"},
		{name: "trailing data", content: valid + "garbage", want: "trailing data"},
		{name: "empty", content: "   ", want: "empty"},
		{name: "empty principal id", content: credentialJSON("", hash), want: "invalid principal id"},
		{name: "principal id with space", content: credentialJSON("bad id", hash), want: "invalid principal id"},
		{name: "principal id with slash", content: credentialJSON("engine/1", hash), want: "invalid principal id"},
		{name: "principal id leading punctuation", content: credentialJSON("-engine", hash), want: "invalid principal id"},
		{name: "principal id too long", content: credentialJSON(strings.Repeat("a", 65), hash), want: "invalid principal id"},
		{name: "wrong version", content: strings.Replace(valid, `"version": 1`, `"version": 2`, 1), want: "version"},
		{name: "no principals", content: `{"version": 1, "principals": []}`, want: "at least one"},
		{name: "duplicate id", content: fmt.Sprintf(`{"version":1,"principals":[
			{"id":"engine-1","token_sha256":%q,"desktops":["vdi-1"],"scopes":["desktop.read"]},
			{"id":"engine-1","token_sha256":%q,"desktops":["vdi-2"],"scopes":["desktop.read"]}
		]}`, hash, hashToken("another-token-0123456789abcdef0123456789")), want: "duplicate principal"},
		{name: "duplicate digest", content: fmt.Sprintf(`{"version":1,"principals":[
			{"id":"engine-1","token_sha256":%q,"desktops":["vdi-1"],"scopes":["desktop.read"]},
			{"id":"engine-2","token_sha256":%q,"desktops":["vdi-2"],"scopes":["desktop.read"]}
		]}`, hash, hash), want: "duplicate token digest"},
		{name: "invalid hash length", content: credentialJSON("engine-1", "abcd"), want: "64"},
		{name: "invalid hash hex", content: credentialJSON("engine-1", strings.Repeat("z", 64)), want: "hexadecimal"},
		{name: "empty desktops", content: `{"version":1,"principals":[{"id":"engine-1","token_sha256":"` + hash + `","desktops":[],"scopes":["desktop.read"]}]}`, want: "desktop grant"},
		{name: "duplicate desktop", content: `{"version":1,"principals":[{"id":"engine-1","token_sha256":"` + hash + `","desktops":["vdi-1","vdi-1"],"scopes":["desktop.read"]}]}`, want: "duplicate value"},
		{name: "empty scopes", content: `{"version":1,"principals":[{"id":"engine-1","token_sha256":"` + hash + `","desktops":["vdi-1"],"scopes":[]}]}`, want: "scope grant"},
		{name: "unknown scope", content: `{"version":1,"principals":[{"id":"engine-1","token_sha256":"` + hash + `","desktops":["vdi-1"],"scopes":["desktop.write"]}]}`, want: "unsupported scope"},
		{name: "insecure permissions", content: valid, mode: 0o644, want: "group or other"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "insecure permissions" && runtime.GOOS == "windows" {
				t.Skip("permission bits are not meaningful on Windows")
			}
			mode := tt.mode
			if mode == 0 {
				mode = 0o600
			}
			path := writeFile(t, tt.content, mode)
			_, err := LoadTokenAuthenticator(path)
			if err == nil {
				t.Fatal("LoadTokenAuthenticator unexpectedly succeeded")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}

func TestLoadTokenAuthenticatorFileErrors(t *testing.T) {
	if _, err := LoadTokenAuthenticator(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing credentials unexpectedly succeeded")
	}

	path := writeFile(t, strings.Repeat(" ", maxCredentialsFileBytes+1), 0o600)
	if _, err := LoadTokenAuthenticator(path); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("oversized credentials error = %v", err)
	}
}

func TestLoadProfile(t *testing.T) {
	cert := writeFile(t, "certificate", 0o600)
	key := writeFile(t, "key", 0o600)
	ca := writeFile(t, "ca", 0o600)
	credentials := writeCredentials(t)

	tests := []struct {
		name string
		cfg  config.SecurityConfig
		want Mode
	}{
		{name: "tls token", cfg: config.SecurityConfig{Mode: "tls_token", CertFile: cert, KeyFile: key, CredentialsFile: credentials}, want: ModeTLSToken},
		{name: "mtls", cfg: config.SecurityConfig{Mode: "mtls", CertFile: cert, KeyFile: key, CAFile: ca, CredentialsFile: credentials}, want: ModeMTLS},
		{name: "local token", cfg: config.SecurityConfig{Mode: "local_token", CredentialsFile: credentials}, want: ModeLocalToken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile, err := LoadProfile(tt.cfg)
			if err != nil {
				t.Fatalf("LoadProfile: %v", err)
			}
			if profile.Mode != tt.want {
				t.Fatalf("mode = %q, want %q", profile.Mode, tt.want)
			}
		})
	}
}

func TestLoadProfileRejectsMissingFiles(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.SecurityConfig
	}{
		{name: "tls token missing cert", cfg: config.SecurityConfig{Mode: "tls_token", KeyFile: "/missing/key", CredentialsFile: "/missing/credentials"}},
		{name: "mtls missing ca", cfg: config.SecurityConfig{Mode: "mtls", CertFile: "/missing/cert", KeyFile: "/missing/key"}},
		{name: "local token missing credentials", cfg: config.SecurityConfig{Mode: "local_token"}},
		{name: "invalid mode", cfg: config.SecurityConfig{Mode: "bogus"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := LoadProfile(tt.cfg); err == nil {
				t.Fatal("LoadProfile unexpectedly succeeded")
			}
		})
	}
}

func TestLoadProfileRejectsMissingMTLSCredentials(t *testing.T) {
	cert := writeFile(t, "certificate", 0o600)
	key := writeFile(t, "key", 0o600)
	ca := writeFile(t, "ca", 0o600)
	_, err := LoadProfile(config.SecurityConfig{
		Mode:     "mtls",
		CertFile: cert,
		KeyFile:  key,
		CAFile:   ca,
	})
	if err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("LoadProfile error = %v, want missing credentials", err)
	}
}

func TestNewAuthenticator(t *testing.T) {
	credentials := writeCredentials(t)
	authenticator, err := NewAuthenticator(Profile{Mode: ModeLocalToken, CredentialsFile: credentials})
	if err != nil {
		t.Fatalf("NewAuthenticator token: %v", err)
	}
	if authenticator == nil {
		t.Fatal("NewAuthenticator returned nil for token profile")
	}

	clientCert := &x509.Certificate{Raw: []byte("client-certificate-der")}
	mtlsCredentials := writeFile(t, certificateCredentialJSON("engine-mtls", certificateFingerprint(clientCert)), 0o600)
	authenticator, err = NewAuthenticator(Profile{Mode: ModeMTLS, CredentialsFile: mtlsCredentials})
	if err != nil {
		t.Fatalf("NewAuthenticator mtls: %v", err)
	}
	if authenticator == nil {
		t.Fatal("NewAuthenticator returned nil for mtls profile")
	}

	if _, err := NewAuthenticator(Profile{Mode: ModeMTLS}); err == nil {
		t.Fatal("NewAuthenticator unexpectedly accepted mtls without mappings")
	}
}

func TestValidateBind(t *testing.T) {
	loopback := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 3000}
	ipv6Loopback := &net.TCPAddr{IP: net.ParseIP("::1"), Port: 3000}
	mappedLoopback := &net.TCPAddr{IP: net.ParseIP("::ffff:127.0.0.1"), Port: 3000}
	wildcard := &net.TCPAddr{IP: net.ParseIP("0.0.0.0"), Port: 3000}
	ipv6Wildcard := &net.TCPAddr{IP: net.ParseIP("::"), Port: 3000}
	private := &net.TCPAddr{IP: net.ParseIP("192.168.10.10"), Port: 3000}
	mappedPrivate := &net.TCPAddr{IP: net.ParseIP("::ffff:10.0.0.1"), Port: 3000}
	ula := &net.TCPAddr{IP: net.ParseIP("fd00::1"), Port: 3000}
	public := &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 3000}
	multicast := &net.TCPAddr{IP: net.ParseIP("224.0.0.1"), Port: 3000}
	linkLocal := &net.TCPAddr{IP: net.ParseIP("169.254.1.1"), Port: 3000}
	broadcast := &net.TCPAddr{IP: net.ParseIP("255.255.255.255"), Port: 3000}
	zone := &net.TCPAddr{IP: net.ParseIP("fd00::1"), Zone: "eth0", Port: 3000}

	tests := []struct {
		name        string
		profile     Profile
		allowRemote bool
		addr        net.Addr
		tlsEnabled  bool
		ok          bool
	}{
		{name: "local loopback", profile: Profile{Mode: ModeLocalToken}, addr: loopback, ok: true},
		{name: "local ipv6 loopback", profile: Profile{Mode: ModeLocalToken}, addr: ipv6Loopback, ok: true},
		{name: "local mapped loopback", profile: Profile{Mode: ModeLocalToken}, addr: mappedLoopback, ok: true},
		{name: "local wildcard", profile: Profile{Mode: ModeLocalToken}, allowRemote: true, addr: wildcard, tlsEnabled: true},
		{name: "local with tls", profile: Profile{Mode: ModeLocalToken}, addr: loopback, tlsEnabled: true},
		{name: "local with allow remote", profile: Profile{Mode: ModeLocalToken}, allowRemote: true, addr: loopback},
		{name: "tls loopback", profile: Profile{Mode: ModeTLSToken}, addr: loopback, tlsEnabled: true, ok: true},
		{name: "tls loopback without tls", profile: Profile{Mode: ModeTLSToken}, addr: loopback},
		{name: "tls wildcard", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: wildcard, tlsEnabled: true},
		{name: "tls wildcard ipv6", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: ipv6Wildcard, tlsEnabled: true},
		{name: "tls remote without opt in", profile: Profile{Mode: ModeTLSToken}, addr: private, tlsEnabled: true},
		{name: "tls remote without tls", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: private},
		{name: "tls private", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: private, tlsEnabled: true, ok: true},
		{name: "tls mapped private", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: mappedPrivate, tlsEnabled: true, ok: true},
		{name: "mtls ula", profile: Profile{Mode: ModeMTLS}, allowRemote: true, addr: ula, tlsEnabled: true, ok: true},
		{name: "tls public", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: public, tlsEnabled: true},
		{name: "tls multicast", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: multicast, tlsEnabled: true},
		{name: "tls link local", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: linkLocal, tlsEnabled: true},
		{name: "tls broadcast", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: broadcast, tlsEnabled: true},
		{name: "tls zone", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, addr: zone, tlsEnabled: true},
		{name: "unknown mode", profile: Profile{Mode: "bogus"}, addr: loopback, tlsEnabled: true},
		{name: "non tcp", profile: Profile{Mode: ModeTLSToken}, addr: &net.UnixAddr{Name: "test", Net: "unix"}, tlsEnabled: true},
		{name: "nil addr", profile: Profile{Mode: ModeTLSToken}, addr: nil, tlsEnabled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateBind(tt.profile, tt.allowRemote, tt.addr, tt.tlsEnabled)
			if tt.ok && err != nil {
				t.Fatalf("ValidateBind: %v", err)
			}
			if !tt.ok && err == nil {
				t.Fatal("ValidateBind unexpectedly succeeded")
			}
		})
	}
}

func TestValidateBindTarget(t *testing.T) {
	tests := []struct {
		name        string
		profile     Profile
		allowRemote bool
		host        string
		tlsEnabled  bool
		ok          bool
	}{
		{name: "loopback", profile: Profile{Mode: ModeTLSToken}, host: "127.0.0.1", tlsEnabled: true, ok: true},
		{name: "ipv6 loopback", profile: Profile{Mode: ModeTLSToken}, host: "::1", tlsEnabled: true, ok: true},
		{name: "localhost", profile: Profile{Mode: ModeLocalToken}, host: "localhost", ok: true},
		{name: "mapped loopback", profile: Profile{Mode: ModeTLSToken}, host: "::ffff:127.0.0.1", tlsEnabled: true, ok: true},
		{name: "private ipv4", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, host: "192.168.1.10", tlsEnabled: true, ok: true},
		{name: "mapped private", profile: Profile{Mode: ModeMTLS}, allowRemote: true, host: "::ffff:10.0.0.1", tlsEnabled: true, ok: true},
		{name: "private ula", profile: Profile{Mode: ModeMTLS}, allowRemote: true, host: "fd00::1", tlsEnabled: true, ok: true},
		{name: "dns hostname", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, host: "vdi.example.com", tlsEnabled: true},
		{name: "wildcard", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, host: "0.0.0.0", tlsEnabled: true},
		{name: "public", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, host: "8.8.8.8", tlsEnabled: true},
		{name: "multicast", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, host: "224.0.0.1", tlsEnabled: true},
		{name: "link local zone", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, host: "fe80::1%eth0", tlsEnabled: true},
		{name: "private without remote", profile: Profile{Mode: ModeTLSToken}, host: "10.0.0.1", tlsEnabled: true},
		{name: "private without tls", profile: Profile{Mode: ModeTLSToken}, allowRemote: true, host: "10.0.0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateBindTarget(tt.profile, tt.allowRemote, tt.host, tt.tlsEnabled)
			if tt.ok && err != nil {
				t.Fatalf("ValidateBindTarget: %v", err)
			}
			if !tt.ok && err == nil {
				t.Fatal("ValidateBindTarget unexpectedly succeeded")
			}
		})
	}
}

func TestPrincipalContext(t *testing.T) {
	principal := Principal{ID: "engine-1", Desktops: []string{"vdi-1"}, Scopes: []string{ScopeDesktopRead}}
	ctx := WithPrincipal(context.Background(), principal)

	got, ok := PrincipalFromContext(ctx)
	if !ok {
		t.Fatal("PrincipalFromContext did not find a principal")
	}
	if got.ID != principal.ID || len(got.Desktops) != 1 || got.Desktops[0] != "vdi-1" {
		t.Fatalf("principal = %#v", got)
	}

	if _, ok := PrincipalFromContext(context.Background()); ok {
		t.Fatal("empty context unexpectedly contained a principal")
	}
}

func TestCredentialsRejectDuplicateKeys(t *testing.T) {
	tests := []string{
		`{"version":1,"version":1,"principals":[]}`,
		`{"version":1,"principals":[{"id":"engine-1","id":"engine-2","token_sha256":"` + hashToken(testToken) + `","desktops":["vdi-1"],"scopes":["input.mouse"]}]}`,
	}
	for _, content := range tests {
		path := writeFile(t, content, 0o600)
		if _, err := LoadTokenAuthenticator(path); err == nil || !strings.Contains(err.Error(), "duplicate object key") {
			t.Fatalf("LoadTokenAuthenticator error = %v, want duplicate-key rejection", err)
		}
	}
}

func TestPrivateKeyFilePermissionsAreValidated(t *testing.T) {
	path := writeFile(t, "not-a-key", 0o644)
	if _, err := readSecretFile(path, "private key", true); err == nil || !strings.Contains(err.Error(), "accessible") {
		t.Fatalf("unsafe private key error = %v", err)
	}
	path = writeFile(t, "not-a-key", 0o600)
	if _, err := readSecretFile(path, "private key", true); err != nil {
		t.Fatalf("restricted private key rejected: %v", err)
	}
	if err := requirePrivateKeyFile(writeFile(t, "not-a-key", 0o640)); err == nil {
		t.Fatal("requirePrivateKeyFile accepted group-readable key")
	}
}
