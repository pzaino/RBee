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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/config"
)

type testCertificates struct {
	serverCertFile  string
	serverKeyFile   string
	caFile          string
	caPool          *x509.CertPool
	clientCert      tls.Certificate
	untrustedClient tls.Certificate
	expiredClient   tls.Certificate
}

func TestMTLSHandshakeRequiresTrustedClientCertificate(t *testing.T) {
	certificates := generateTestCertificates(t)

	tlsConfig, err := loadTLSConfig(config.SecurityConfig{
		Mode:     "mtls",
		CertFile: certificates.serverCertFile,
		KeyFile:  certificates.serverKeyFile,
		CAFile:   certificates.caFile,
	})
	if err != nil {
		t.Fatalf("loadTLSConfig: %v", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}),
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() {
		_ = server.Serve(tls.NewListener(listener, tlsConfig))
	}()
	defer server.Close()

	url := "https://" + listener.Addr().String()

	trustedClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs:      certificates.caPool,
			Certificates: []tls.Certificate{certificates.clientCert},
			MinVersion:   tls.VersionTLS12,
		}},
	}
	resp, err := trustedClient.Get(url)
	if err != nil {
		t.Fatalf("trusted client handshake: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("trusted client status = %d", resp.StatusCode)
	}

	untrustedClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs:      certificates.caPool,
			Certificates: []tls.Certificate{certificates.untrustedClient},
			MinVersion:   tls.VersionTLS12,
		}},
	}
	if resp, err := untrustedClient.Get(url); err == nil {
		resp.Body.Close()
		t.Fatal("client certificate from an untrusted CA unexpectedly completed the mTLS handshake")
	}

	expiredClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs:      certificates.caPool,
			Certificates: []tls.Certificate{certificates.expiredClient},
			MinVersion:   tls.VersionTLS12,
		}},
	}
	if resp, err := expiredClient.Get(url); err == nil {
		resp.Body.Close()
		t.Fatal("expired client certificate unexpectedly completed the mTLS handshake")
	}

	anonymousClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs:    certificates.caPool,
			MinVersion: tls.VersionTLS12,
		}},
	}
	if resp, err := anonymousClient.Get(url); err == nil {
		resp.Body.Close()
		t.Fatal("anonymous client unexpectedly completed the mTLS handshake")
	}
}

func generateTestCertificates(t *testing.T) testCertificates {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "RBee Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	caCertificate, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caCertificate, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create server certificate: %v", err)
	}

	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	clientTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "engine-mtls"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTemplate, caCertificate, &clientKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create client certificate: %v", err)
	}

	untrustedCAKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate untrusted CA key: %v", err)
	}
	untrustedCATemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(4),
		Subject:               pkix.Name{CommonName: "RBee Untrusted Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	untrustedCADER, err := x509.CreateCertificate(rand.Reader, untrustedCATemplate, untrustedCATemplate, &untrustedCAKey.PublicKey, untrustedCAKey)
	if err != nil {
		t.Fatalf("create untrusted CA certificate: %v", err)
	}
	untrustedCACertificate, err := x509.ParseCertificate(untrustedCADER)
	if err != nil {
		t.Fatalf("parse untrusted CA certificate: %v", err)
	}

	untrustedClientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate untrusted client key: %v", err)
	}
	untrustedClientTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(5),
		Subject:      pkix.Name{CommonName: "engine-untrusted"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	untrustedClientDER, err := x509.CreateCertificate(rand.Reader, untrustedClientTemplate, untrustedCACertificate, &untrustedClientKey.PublicKey, untrustedCAKey)
	if err != nil {
		t.Fatalf("create untrusted client certificate: %v", err)
	}

	expiredClientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate expired client key: %v", err)
	}
	expiredClientTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(6),
		Subject:      pkix.Name{CommonName: "engine-expired"},
		NotBefore:    time.Now().Add(-2 * time.Hour),
		NotAfter:     time.Now().Add(-time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	expiredClientDER, err := x509.CreateCertificate(rand.Reader, expiredClientTemplate, caCertificate, &expiredClientKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create expired client certificate: %v", err)
	}

	directory := t.TempDir()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	serverCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER})
	clientCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientDER})
	untrustedClientCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: untrustedClientDER})
	expiredClientCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: expiredClientDER})
	serverKeyPEM := privateKeyPEM(t, serverKey)
	clientKeyPEM := privateKeyPEM(t, clientKey)
	untrustedClientKeyPEM := privateKeyPEM(t, untrustedClientKey)
	expiredClientKeyPEM := privateKeyPEM(t, expiredClientKey)

	caFile := writePEMFile(t, directory, "ca.pem", caPEM, 0o644)
	serverCertFile := writePEMFile(t, directory, "server.crt", serverCertPEM, 0o644)
	serverKeyFile := writePEMFile(t, directory, "server.key", serverKeyPEM, 0o600)
	clientCertFile := writePEMFile(t, directory, "client.crt", clientCertPEM, 0o644)
	clientKeyFile := writePEMFile(t, directory, "client.key", clientKeyPEM, 0o600)
	untrustedClientCertFile := writePEMFile(t, directory, "untrusted-client.crt", untrustedClientCertPEM, 0o644)
	untrustedClientKeyFile := writePEMFile(t, directory, "untrusted-client.key", untrustedClientKeyPEM, 0o600)
	expiredClientCertFile := writePEMFile(t, directory, "expired-client.crt", expiredClientCertPEM, 0o644)
	expiredClientKeyFile := writePEMFile(t, directory, "expired-client.key", expiredClientKeyPEM, 0o600)

	clientCertificate, err := tls.LoadX509KeyPair(clientCertFile, clientKeyFile)
	if err != nil {
		t.Fatalf("load client key pair: %v", err)
	}
	untrustedClientCertificate, err := tls.LoadX509KeyPair(untrustedClientCertFile, untrustedClientKeyFile)
	if err != nil {
		t.Fatalf("load untrusted client key pair: %v", err)
	}
	expiredClientCertificate, err := tls.LoadX509KeyPair(expiredClientCertFile, expiredClientKeyFile)
	if err != nil {
		t.Fatalf("load expired client key pair: %v", err)
	}

	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		t.Fatal("append CA certificate")
	}

	return testCertificates{
		serverCertFile:  serverCertFile,
		serverKeyFile:   serverKeyFile,
		caFile:          caFile,
		caPool:          caPool,
		clientCert:      clientCertificate,
		untrustedClient: untrustedClientCertificate,
		expiredClient:   expiredClientCertificate,
	}
}

func privateKeyPEM(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()

	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func writePEMFile(t *testing.T, directory, name string, contents []byte, mode os.FileMode) string {
	t.Helper()

	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, contents, mode); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}
