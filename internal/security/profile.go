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

// Package security implements RBee's authenticated security profiles,
// credential loading and listener safety checks.
package security

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"

	"github.com/pzaino/RBee/internal/config"
)

const maxSecretFileBytes = 4 << 20

// Mode identifies an authentication profile.
type Mode string

const (
	ModeTLSToken   Mode = "tls_token"
	ModeMTLS       Mode = "mtls"
	ModeLocalToken Mode = "local_token"
)

// Profile is a validated security configuration with its required files.
type Profile struct {
	Mode            Mode
	CertFile        string
	KeyFile         string
	CAFile          string
	CredentialsFile string
}

// LoadProfile validates the security mode and its required files. It fails
// closed when a required file is missing, empty, not regular or, for
// credentials, accessible by group or other users.
func LoadProfile(cfg config.SecurityConfig) (Profile, error) {
	profile := Profile{
		Mode:            Mode(cfg.Mode),
		CertFile:        cfg.CertFile,
		KeyFile:         cfg.KeyFile,
		CAFile:          cfg.CAFile,
		CredentialsFile: cfg.CredentialsFile,
	}

	switch profile.Mode {
	case ModeTLSToken:
		if err := requireFile(profile.CertFile, "certificate"); err != nil {
			return Profile{}, err
		}
		if err := requirePrivateKeyFile(profile.KeyFile); err != nil {
			return Profile{}, err
		}
		if err := requireCredentialsFile(profile.CredentialsFile); err != nil {
			return Profile{}, err
		}
	case ModeMTLS:
		if err := requireFile(profile.CertFile, "certificate"); err != nil {
			return Profile{}, err
		}
		if err := requirePrivateKeyFile(profile.KeyFile); err != nil {
			return Profile{}, err
		}
		if err := requireFile(profile.CAFile, "client CA"); err != nil {
			return Profile{}, err
		}
		if err := requireCredentialsFile(profile.CredentialsFile); err != nil {
			return Profile{}, err
		}
	case ModeLocalToken:
		if err := requireCredentialsFile(profile.CredentialsFile); err != nil {
			return Profile{}, err
		}
	default:
		return Profile{}, fmt.Errorf("unsupported security mode %q", cfg.Mode)
	}

	return profile, nil
}

// NewAuthenticator builds the authenticator for a profile. mTLS maps verified
// certificate fingerprints and never falls back to bearer authentication.
func NewAuthenticator(profile Profile) (Authenticator, error) {
	switch profile.Mode {
	case ModeTLSToken, ModeLocalToken:
		return LoadTokenAuthenticator(profile.CredentialsFile)
	case ModeMTLS:
		return LoadMTLSAuthenticator(profile.CredentialsFile)
	default:
		return nil, fmt.Errorf("unsupported security mode %q", profile.Mode)
	}
}

// ValidateBind checks the actual listener address, not a request Host header.
// A wildcard or remote address requires explicit remote opt-in and TLS.
func ValidateBind(profile Profile, allowRemote bool, addr net.Addr, tlsEnabled bool) error {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok || tcpAddr.IP == nil {
		return fmt.Errorf("listener address %v is not a usable TCP address", addr)
	}

	loopback := tcpAddr.IP.IsLoopback()
	if profile.Mode == ModeLocalToken && !loopback {
		return fmt.Errorf("local_token requires a loopback listener, got %s", tcpAddr.String())
	}
	if profile.Mode != ModeLocalToken && !tlsEnabled {
		return fmt.Errorf("security mode %s requires TLS", profile.Mode)
	}
	if !loopback {
		if !allowRemote {
			return fmt.Errorf("listener %s is not loopback; server.allow_remote is required", tcpAddr.String())
		}
		if !tlsEnabled {
			return fmt.Errorf("listener %s is not loopback and requires TLS", tcpAddr.String())
		}
	}
	return nil
}

func requireFile(path, label string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s file %q: %w", label, path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s file %q is not a regular file", label, path)
	}
	if info.Size() == 0 {
		return fmt.Errorf("%s file %q is empty", label, path)
	}
	return nil
}

func requireCredentialsFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("credentials file %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("credentials file %q is not a regular file", path)
	}
	if info.Size() == 0 {
		return fmt.Errorf("credentials file %q is empty", path)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("credentials file %q must not be accessible by group or other users", path)
	}
	return nil
}

func requirePrivateKeyFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("private key file %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("private key file %q is not a regular file", path)
	}
	if info.Size() == 0 {
		return fmt.Errorf("private key file %q is empty", path)
	}
	if info.Size() > maxSecretFileBytes {
		return fmt.Errorf("private key file %q exceeds %d bytes", path, maxSecretFileBytes)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("private key file %q must not be accessible by group or other users", path)
	}
	return nil
}

func readSecretFile(path, label string, private bool) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%s file %q: %w", label, path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("%s file %q: %w", label, path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s file %q is not a regular file", label, path)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("%s file %q is empty", label, path)
	}
	if info.Size() > maxSecretFileBytes {
		return nil, fmt.Errorf("%s file %q exceeds %d bytes", label, path, maxSecretFileBytes)
	}
	if private && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s file %q must not be accessible by group or other users", label, path)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s file %q: %w", label, path, err)
	}
	if len(data) > maxSecretFileBytes {
		return nil, fmt.Errorf("%s file %q exceeds %d bytes", label, path, maxSecretFileBytes)
	}
	return data, nil
}

// LoadTLSCertificate reads and validates the certificate and private key from
// their opened descriptors before constructing the TLS key pair.
func LoadTLSCertificate(certPath, keyPath string) (tls.Certificate, error) {
	certPEM, err := readSecretFile(certPath, "certificate", false)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyPEM, err := readSecretFile(keyPath, "private key", true)
	if err != nil {
		return tls.Certificate{}, err
	}
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load TLS key pair: %w", err)
	}
	return certificate, nil
}

// LoadCertPool reads a bounded PEM file and returns a certificate pool.
func LoadCertPool(path, label string) (*x509.CertPool, error) {
	data, err := readSecretFile(path, label, false)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("%s file %q contains no certificates", label, path)
	}
	return pool, nil
}

// nonEmptyList validates a required list of unique non-empty strings.
func nonEmptyList(values []string, label string) error {
	if len(values) == 0 {
		return fmt.Errorf("%s must not be empty", label)
	}
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s contains an empty value", label)
		}
		if seen[value] {
			return fmt.Errorf("%s contains duplicate value %q", label, value)
		}
		seen[value] = true
	}
	return nil
}
