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
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/config"
	"github.com/pzaino/RBee/internal/security"
)

func deploymentTestRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func runProvisionLab(t *testing.T, args ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is required for provisioning tests")
	}
	script := filepath.Join(deploymentTestRepoRoot(t), "deploy", "provision-lab.sh")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, script, args...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func provisionLabGeneration(t *testing.T, profile, desktop string, port int, metrics bool) (string, string) {
	t.Helper()
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatalf("chmod parent: %v", err)
	}
	out := filepath.Join(parent, "generation")
	args := []string{
		"--output", out,
		"--profile", profile,
		"--desktop", desktop,
		"--port", strconv.Itoa(port),
		"--generation", "lab-" + profile,
	}
	if metrics {
		args = append(args, "--enable-metrics")
	}
	output, err := runProvisionLab(t, args...)
	if err != nil {
		t.Fatalf("provision-lab.sh %s failed: %v\n%s", profile, err, output)
	}
	return out, output
}

func intString(value int) string {
	return strconv.Itoa(value)
}

type provisionMetadata struct {
	SchemaVersion   int    `json:"schema_version"`
	Profile         string `json:"profile"`
	Desktop         string `json:"desktop"`
	Port            int    `json:"port"`
	Generation      string `json:"generation"`
	EngineID        string `json:"engine_id"`
	ReaderID        string `json:"reader_id"`
	MetricsID       string `json:"metrics_id"`
	EnableMetrics   bool   `json:"enable_metrics"`
	TLSValidityDays int    `json:"tls_validity_days"`
	OwnerUID        int    `json:"owner_uid"`
	OwnerGID        int    `json:"owner_gid"`
	RuntimeDir      string `json:"runtime_dir"`
	ClientDir       string `json:"client_dir"`
	CADir           string `json:"ca_dir"`
}

func TestProvisionLabAllProfilesAndMaterialIsolation(t *testing.T) {
	profiles := []string{"local_token", "tls_token", "mtls"}
	for _, profile := range profiles {
		t.Run(profile, func(t *testing.T) {
			out, scriptOutput := provisionLabGeneration(t, profile, "vdi-"+strings.ReplaceAll(profile, "_", "-"), 3010, true)
			metadataBytes, err := os.ReadFile(filepath.Join(out, "metadata.json"))
			if err != nil {
				t.Fatalf("read metadata: %v", err)
			}
			var metadata provisionMetadata
			if err := json.Unmarshal(metadataBytes, &metadata); err != nil {
				t.Fatalf("decode metadata: %v", err)
			}
			if metadata.SchemaVersion != 1 || metadata.Profile != profile || metadata.Port != 3010 || !metadata.EnableMetrics || metadata.TLSValidityDays != 1 {
				t.Fatalf("metadata = %#v", metadata)
			}
			if metadata.OwnerUID != os.Geteuid() || metadata.OwnerGID != os.Getegid() {
				t.Fatalf("metadata ownership = %d:%d, want %d:%d", metadata.OwnerUID, metadata.OwnerGID, os.Geteuid(), os.Getegid())
			}

			// Every generated entry must be owner-only with exact requested UID/GID.
			err = filepath.WalkDir(out, func(path string, entry os.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				stat, ok := info.Sys().(*syscall.Stat_t)
				if !ok {
					return errors.New("missing stat metadata")
				}
				if int(stat.Uid) != os.Geteuid() || int(stat.Gid) != os.Getegid() {
					return errors.New("unexpected file owner in provisioned output")
				}
				if entry.IsDir() {
					if info.Mode().Perm()&0o077 != 0 {
						return errors.New("directory accessible by group/other")
					}
				} else if info.Mode().Perm()&0o077 != 0 {
					return errors.New("file accessible by group/other")
				}
				if _, err := os.Lstat(path); err != nil {
					return err
				}
				return nil
			})
			if err != nil {
				t.Fatalf("permissions/ownership walk: %v", err)
			}

			configPath := filepath.Join(out, "runtime", "config.json")
			cfg, err := config.Load(config.LoadOptions{Path: configPath, LookupEnv: func(string) (string, bool) { return "", false }})
			if err != nil {
				t.Fatalf("config.Load(provisioned): %v", err)
			}
			if cfg.Security.Mode != profile || cfg.Server.Host != "127.0.0.1" || cfg.Server.AllowRemote || cfg.Server.Port != 3010 ||
				cfg.API.EnableV1 || !cfg.Observability.EnableMetrics || cfg.Desktop.ID != metadata.Desktop ||
				cfg.Desktop.ProbeInterval.Std() != 15*time.Second {
				t.Fatalf("provisioned config = %#v", cfg)
			}
			profileLoaded, err := security.LoadProfile(cfg.Security)
			if err != nil {
				t.Fatalf("security.LoadProfile(provisioned): %v", err)
			}
			if _, err := security.NewAuthenticator(profileLoaded); err != nil {
				t.Fatalf("security.NewAuthenticator(provisioned): %v", err)
			}

			var credentials struct {
				Version    int `json:"version"`
				Principals []struct {
					ID          string   `json:"id"`
					TokenSHA256 string   `json:"token_sha256"`
					Desktops    []string `json:"desktops"`
					Scopes      []string `json:"scopes"`
				} `json:"principals"`
				Certificates []struct {
					ID                string   `json:"id"`
					CertificateSHA256 string   `json:"certificate_sha256"`
					Desktops          []string `json:"desktops"`
					Scopes            []string `json:"scopes"`
				} `json:"certificates"`
			}
			credBytes, err := os.ReadFile(filepath.Join(out, "runtime", "credentials.json"))
			if err != nil {
				t.Fatalf("read credentials: %v", err)
			}
			if err := json.Unmarshal(credBytes, &credentials); err != nil {
				t.Fatalf("decode credentials: %v", err)
			}
			if credentials.Version != 1 {
				t.Fatalf("credentials version = %d", credentials.Version)
			}

			if profile == "mtls" {
				if len(credentials.Principals) != 0 || len(credentials.Certificates) != 3 {
					t.Fatalf("mTLS credential counts = %d principals, %d certificates", len(credentials.Principals), len(credentials.Certificates))
				}
				verifyMTLSCredentials(t, out, credentials.Certificates, scriptOutput)
				runtimeCA, err := os.ReadFile(filepath.Join(out, "runtime", "ca.crt"))
				if err != nil {
					t.Fatalf("read runtime CA: %v", err)
				}
				caFile, err := os.ReadFile(filepath.Join(out, "ca", "ca.crt"))
				if err != nil {
					t.Fatalf("read CA: %v", err)
				}
				if string(runtimeCA) != string(caFile) {
					t.Fatal("runtime CA does not match generated CA")
				}
				if _, err := os.Stat(filepath.Join(out, "runtime", "ca.key")); err == nil {
					t.Fatal("CA signing key found in runtime directory")
				}
				if _, err := os.Stat(filepath.Join(out, "runtime", "engine.key")); err == nil {
					t.Fatal("client private key found in runtime directory")
				}
			} else {
				if len(credentials.Certificates) != 0 || len(credentials.Principals) != 3 {
					t.Fatalf("token credential counts = %d principals, %d certificates", len(credentials.Principals), len(credentials.Certificates))
				}
				verifyTokenCredentials(t, out, credentials.Principals, scriptOutput)
				if profile == "tls_token" {
					if err := verifyGeneratedTLS(t, out, "server.crt", "server.key"); err != nil {
						t.Fatalf("verify server TLS material: %v", err)
					}
					if _, err := os.Stat(filepath.Join(out, "runtime", "ca.key")); err == nil {
						t.Fatal("CA signing key found in runtime directory")
					}
				}
			}

			// Generation isolation: a second provisioning run must not reuse
			// tokens, keys or certificates.
			other, _ := provisionLabGeneration(t, profile, "vdi-"+strings.ReplaceAll(profile, "_", "-"), 3011, true)
			firstEngine, err := os.ReadFile(filepath.Join(out, "client", "engine.token"))
			if err != nil && profile == "mtls" {
				firstEngine, err = os.ReadFile(filepath.Join(out, "client", "engine.crt"))
			}
			if err != nil {
				t.Fatalf("read first generation engine material: %v", err)
			}
			secondEngine, err := os.ReadFile(filepath.Join(other, "client", "engine.token"))
			if err != nil && profile == "mtls" {
				secondEngine, err = os.ReadFile(filepath.Join(other, "client", "engine.crt"))
			}
			if err != nil {
				t.Fatalf("read second generation engine material: %v", err)
			}
			if string(firstEngine) == string(secondEngine) {
				t.Fatal("two provisioning generations reused engine credential material")
			}

			verifyMaterialFailClosed(t, out, profile, cfg.Security)
		})
	}
}

func verifyTokenCredentials(t *testing.T, out string, principals []struct {
	ID          string   `json:"id"`
	TokenSHA256 string   `json:"token_sha256"`
	Desktops    []string `json:"desktops"`
	Scopes      []string `json:"scopes"`
}, scriptOutput string) {
	t.Helper()
	expectedScopes := map[string][]string{
		"engine":  {"desktop.read", "lease.manage", "input.mouse", "input.keyboard"},
		"reader":  {"desktop.read"},
		"metrics": {"metrics.read"},
	}
	seenHashes := map[string]bool{}
	seenTokens := map[string]bool{}
	for _, principal := range principals {
		want := expectedScopes[principal.ID]
		if strings.Join(principal.Scopes, ",") != strings.Join(want, ",") {
			t.Fatalf("principal %s scopes = %v, want %v", principal.ID, principal.Scopes, want)
		}
		if len(principal.Desktops) != 1 || principal.Desktops[0] == "" {
			t.Fatalf("principal %s desktops = %v", principal.ID, principal.Desktops)
		}
		tokenFile := filepath.Join(out, "client", principal.ID+".token")
		data, err := os.ReadFile(tokenFile)
		if err != nil {
			t.Fatalf("read %s token: %v", principal.ID, err)
		}
		if len(data) < 32 || strings.ContainsAny(string(data), "\r\n \t") {
			t.Fatalf("token file %s has invalid length/whitespace", principal.ID)
		}
		if strings.Contains(scriptOutput, string(data)) {
			t.Fatalf("provisioning output leaked %s raw token", principal.ID)
		}
		seenTokens[string(data)] = true
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		if digest != principal.TokenSHA256 {
			t.Fatalf("principal %s digest does not match exact token file bytes", principal.ID)
		}
		if seenHashes[digest] {
			t.Fatalf("duplicate token digest for %s", principal.ID)
		}
		seenHashes[digest] = true
	}
	if len(seenTokens) != len(principals) {
		t.Fatal("roles share token material")
	}
}

func verifyMTLSCredentials(t *testing.T, out string, certificates []struct {
	ID                string   `json:"id"`
	CertificateSHA256 string   `json:"certificate_sha256"`
	Desktops          []string `json:"desktops"`
	Scopes            []string `json:"scopes"`
}, scriptOutput string) {
	t.Helper()
	if err := verifyGeneratedTLS(t, out, "server.crt", "server.key"); err != nil {
		t.Fatalf("verify server TLS material: %v", err)
	}
	expectedScopes := map[string][]string{
		"engine":  {"desktop.read", "lease.manage", "input.mouse", "input.keyboard"},
		"reader":  {"desktop.read"},
		"metrics": {"metrics.read"},
	}
	seenFP := map[string]bool{}
	seenKeys := map[string]bool{}
	for _, mapping := range certificates {
		want := expectedScopes[mapping.ID]
		if strings.Join(mapping.Scopes, ",") != strings.Join(want, ",") {
			t.Fatalf("certificate principal %s scopes = %v, want %v", mapping.ID, mapping.Scopes, want)
		}
		certPath := filepath.Join(out, "client", mapping.ID+".crt")
		keyPath := filepath.Join(out, "client", mapping.ID+".key")
		block, _ := os.ReadFile(certPath)
		pemBlock, _ := pem.Decode(block)
		if pemBlock == nil {
			t.Fatalf("decode %s certificate PEM failed", mapping.ID)
		}
		cert, err := x509.ParseCertificate(pemBlock.Bytes)
		if err != nil {
			t.Fatalf("parse %s certificate: %v", mapping.ID, err)
		}
		sum := sha256.Sum256(cert.Raw)
		fp := hex.EncodeToString(sum[:])
		if fp != mapping.CertificateSHA256 {
			t.Fatalf("certificate principal %s fingerprint mismatch", mapping.ID)
		}
		if seenFP[fp] {
			t.Fatalf("duplicate certificate fingerprint for %s", mapping.ID)
		}
		seenFP[fp] = true
		if hasEKU(cert, x509.ExtKeyUsageClientAuth) == false {
			t.Fatalf("client certificate %s lacks clientAuth EKU", mapping.ID)
		}
		caData, err := os.ReadFile(filepath.Join(out, "client", "ca.crt"))
		if err != nil {
			t.Fatalf("read client CA: %v", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caData) {
			t.Fatal("client CA has no certificates")
		}
		if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, CurrentTime: time.Now()}); err != nil {
			t.Fatalf("client certificate %s verification failed: %v", mapping.ID, err)
		}
		keyData, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatalf("read client key %s: %v", mapping.ID, err)
		}
		if strings.Contains(scriptOutput, string(keyData)) || strings.Contains(scriptOutput, "BEGIN PRIVATE KEY") {
			t.Fatalf("provisioning output leaked private key material for %s", mapping.ID)
		}
		if seenKeys[string(keyData)] {
			t.Fatalf("duplicate client private key for %s", mapping.ID)
		}
		seenKeys[string(keyData)] = true
		if _, err := tls.X509KeyPair(block, keyData); err != nil {
			t.Fatalf("client key pair %s mismatch: %v", mapping.ID, err)
		}
		remainingDays := time.Until(cert.NotAfter).Hours() / 24
		if remainingDays <= 0 || remainingDays > 2 {
			t.Fatalf("client cert %s validity outside short lab lifetime: %.2f days", mapping.ID, remainingDays)
		}
	}
}

func verifyGeneratedTLS(t *testing.T, out, certRel, keyRel string) error {
	t.Helper()
	caData, err := os.ReadFile(filepath.Join(out, "ca", "ca.crt"))
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caData) {
		return errors.New("CA PEM contains no certificates")
	}
	certData, err := os.ReadFile(filepath.Join(out, "runtime", certRel))
	if err != nil {
		return err
	}
	keyData, err := os.ReadFile(filepath.Join(out, "runtime", keyRel))
	if err != nil {
		return err
	}
	block, _ := pem.Decode(certData)
	if block == nil {
		return errors.New("server certificate PEM decode failed")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return err
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, DNSName: "127.0.0.1", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, CurrentTime: time.Now()}); err != nil {
		return err
	}
	if !hasEKU(cert, x509.ExtKeyUsageServerAuth) {
		return errors.New("server certificate lacks serverAuth EKU")
	}
	if _, err := tls.X509KeyPair(certData, keyData); err != nil {
		return err
	}
	if remaining := time.Until(cert.NotAfter).Hours() / 24; remaining <= 0 || remaining > 2 {
		return errors.New("server certificate validity outside short lab lifetime")
	}
	caKey, err := os.ReadFile(filepath.Join(out, "ca", "ca.key"))
	if err != nil {
		return err
	}
	if string(caKey) == string(keyData) {
		return errors.New("server reused CA signing key")
	}
	return nil
}

func hasEKU(cert *x509.Certificate, want x509.ExtKeyUsage) bool {
	for _, eku := range cert.ExtKeyUsage {
		if eku == want {
			return true
		}
	}
	return false
}

func verifyMaterialFailClosed(t *testing.T, out, profile string, sec config.SecurityConfig) {
	t.Helper()
	credsPath := filepath.Join(out, "runtime", "credentials.json")
	if err := os.Chmod(credsPath, 0o644); err != nil {
		t.Fatalf("chmod credentials: %v", err)
	}
	if _, err := security.LoadProfile(sec); err == nil {
		t.Fatal("group/other-readable credentials accepted by LoadProfile")
	}
	if _, err := security.LoadTokenAuthenticator(credsPath); err == nil && profile != "mtls" {
		t.Fatal("group/other-readable token credentials accepted")
	}
	if _, err := security.LoadMTLSAuthenticator(credsPath); err == nil && profile == "mtls" {
		t.Fatal("group/other-readable mTLS credentials accepted")
	}
	if err := os.Chmod(credsPath, 0o400); err != nil {
		t.Fatalf("restore credentials mode: %v", err)
	}

	// Trusted restricted regular-file symlink is supported.
	backup := filepath.Join(out, "runtime", "credentials.real")
	if err := os.Rename(credsPath, backup); err != nil {
		t.Fatalf("rename credentials: %v", err)
	}
	if err := os.Symlink(backup, credsPath); err != nil {
		t.Fatalf("symlink credentials: %v", err)
	}
	if _, err := security.LoadProfile(sec); err != nil {
		t.Fatalf("trusted restricted credentials symlink rejected: %v", err)
	}
	if err := os.Remove(credsPath); err != nil {
		t.Fatalf("remove credentials symlink: %v", err)
	}
	if err := os.Rename(backup, credsPath); err != nil {
		t.Fatalf("restore credentials: %v", err)
	}

	// FIFO and dangling symlink fail closed before opening.
	if err := os.Rename(credsPath, backup); err != nil {
		t.Fatalf("rename credentials for fifo: %v", err)
	}
	if err := syscall.Mkfifo(credsPath, 0o600); err != nil {
		t.Fatalf("mkfifo credentials: %v", err)
	}
	if _, err := security.LoadProfile(sec); err == nil {
		t.Fatal("FIFO credentials accepted")
	}
	if err := os.Remove(credsPath); err != nil {
		t.Fatalf("remove fifo: %v", err)
	}
	if err := os.Symlink(filepath.Join(out, "runtime", "missing-target"), credsPath); err != nil {
		t.Fatalf("dangling symlink: %v", err)
	}
	if _, err := security.LoadProfile(sec); err == nil {
		t.Fatal("dangling credentials symlink accepted")
	}
	if err := os.Remove(credsPath); err != nil {
		t.Fatalf("remove dangling symlink: %v", err)
	}
	if err := os.Rename(backup, credsPath); err != nil {
		t.Fatalf("restore credentials after fifo test: %v", err)
	}

	if profile == "local_token" {
		return
	}
	keyPath := filepath.Join(out, "runtime", "server.key")
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatalf("chmod server key: %v", err)
	}
	if _, err := security.LoadProfile(sec); err == nil {
		t.Fatal("group/other-readable server private key accepted")
	}
	if err := os.Chmod(keyPath, 0o400); err != nil {
		t.Fatalf("restore server key mode: %v", err)
	}
	otherKeyPath := filepath.Join(t.TempDir(), "other.key")
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate unrelated key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(otherKey)
	if err != nil {
		t.Fatalf("marshal unrelated key: %v", err)
	}
	if err := os.WriteFile(otherKeyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write unrelated key: %v", err)
	}
	if _, err := security.LoadTLSCertificate(filepath.Join(out, "runtime", "server.crt"), otherKeyPath); err == nil {
		t.Fatal("mismatched server certificate/key pair accepted")
	}
	missingCA := sec
	missingCA.CAFile = filepath.Join(out, "runtime", "missing-ca.crt")
	if profile == "mtls" {
		if _, err := security.LoadProfile(missingCA); err == nil {
			t.Fatal("missing mTLS CA file accepted")
		}
	}
}

func TestProvisionLabRejectsUnsafeOrInvalidInvocation(t *testing.T) {
	parent := t.TempDir()
	existing := filepath.Join(parent, "existing")
	if err := os.Mkdir(existing, 0o700); err != nil {
		t.Fatalf("mkdir existing: %v", err)
	}
	if output, err := runProvisionLab(t, "--output", existing, "--profile", "local_token", "--desktop", "vdi-a", "--port", "3000"); err == nil {
		t.Fatalf("existing output path accepted: %s", output)
	}
	if output, err := runProvisionLab(t, "--output", filepath.Join(parent, "bad-profile"), "--profile", "bogus", "--desktop", "vdi-a", "--port", "3000"); err == nil {
		t.Fatalf("unsupported profile accepted: %s", output)
	}
	if output, err := runProvisionLab(t, "--output", filepath.Join(parent, "bad-port"), "--profile", "local_token", "--desktop", "vdi-a", "--port", "70000"); err == nil {
		t.Fatalf("invalid port accepted: %s", output)
	}
	if output, err := runProvisionLab(t, "--output", "../relative", "--profile", "local_token", "--desktop", "vdi-a", "--port", "3000"); err == nil {
		t.Fatalf("relative output path accepted: %s", output)
	}
	if output, err := runProvisionLab(t, "--output", filepath.Join(parent, "bad-days"), "--profile", "mtls", "--desktop", "vdi-a", "--port", "3000", "--tls-days", "365"); err == nil {
		t.Fatalf("long lab TLS validity accepted: %s", output)
	}
	if output, err := runProvisionLab(t, "--output", filepath.Join(parent, "bad-probe"), "--profile", "local_token", "--desktop", "vdi-a", "--port", "3000", "--probe-seconds", "601"); err == nil {
		t.Fatalf("out-of-range probe interval accepted: %s", output)
	}
	shared := filepath.Join(parent, "shared")
	if err := os.Mkdir(shared, 0o777); err != nil {
		t.Fatalf("mkdir shared parent: %v", err)
	}
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatalf("chmod shared parent: %v", err)
	}
	if output, err := runProvisionLab(t, "--output", filepath.Join(shared, "generation"), "--profile", "local_token", "--desktop", "vdi-a", "--port", "3000"); err == nil {
		t.Fatalf("group/other-writable output parent accepted: %s", output)
	}
	if _, err := os.Stat(filepath.Join(shared, "generation")); err == nil {
		t.Fatal("unsafe shared parent test created a partial output")
	}
	if os.Geteuid() != 0 {
		if output, err := runProvisionLab(t, "--output", filepath.Join(parent, "wrong-owner"), "--profile", "local_token", "--desktop", "vdi-a", "--port", "3000", "--owner-uid", intString(os.Geteuid()+1)); err == nil {
			t.Fatalf("non-root mismatched owner accepted: %s", output)
		}
	}
	for _, name := range []string{"bad-profile", "bad-port", "bad-days", "bad-probe", "wrong-owner"} {
		if _, err := os.Stat(filepath.Join(parent, name)); err == nil {
			t.Fatalf("invalid invocation created partial output %s", name)
		}
	}
}

func TestProvisionLabProbeIntervalAndClearProbeDisable(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{value: "0", want: 0},
		{value: "1", want: time.Second},
		{value: "600", want: 600 * time.Second},
	} {
		t.Run("probe_"+tc.value, func(t *testing.T) {
			parent := t.TempDir()
			if err := os.Chmod(parent, 0o700); err != nil {
				t.Fatalf("chmod parent: %v", err)
			}
			out := filepath.Join(parent, "generation")
			output, err := runProvisionLab(t, "--output", out,
				"--profile", "local_token", "--desktop", "vdi-probe", "--port", "3000",
				"--probe-seconds", tc.value)
			if err != nil {
				t.Fatalf("provision probe interval %s: %v\n%s", tc.value, err, output)
			}
			cfg, err := config.Load(config.LoadOptions{
				Path:      filepath.Join(out, "runtime", "config.json"),
				LookupEnv: func(string) (string, bool) { return "", false },
			})
			if err != nil {
				t.Fatalf("load provisioned config: %v", err)
			}
			if cfg.Desktop.ProbeInterval.Std() != tc.want {
				t.Fatalf("probe interval = %s, want %s", cfg.Desktop.ProbeInterval.Std(), tc.want)
			}
		})
	}
}
