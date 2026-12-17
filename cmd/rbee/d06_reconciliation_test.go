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
	"flag"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/pzaino/RBee/internal/config"
)

func d06RemoteMetricsConfig(mode string) string {
	return fmt.Sprintf(`{
		"server": {"host": "192.168.1.10", "port": 39999, "allow_remote": true},
		"security": {
			"mode": %q,
			"cert_file": "/certs/server.crt",
			"key_file": "/certs/server.key",
			"ca_file": "/certs/ca.crt",
			"credentials_file": "/run/rbee/credentials"
		},
		"desktop": {"id": "vdi-d06"},
		"observability": {"enable_metrics": true}
	}`, mode)
}

func TestD06ReconciliationRemoteRefusalWithMetricsEnabled(t *testing.T) {
	baseFile := `{
		"server": {"host": "127.0.0.1", "port": 39999},
		"security": {
			"mode": "local_token",
			"cert_file": "/certs/server.crt",
			"key_file": "/certs/server.key",
			"ca_file": "/certs/ca.crt",
			"credentials_file": "/run/rbee/credentials"
		},
		"desktop": {"id": "vdi-d06"},
		"observability": {"enable_metrics": true}
	}`
	for _, mode := range []string{"local_token", "tls_token", "mtls"} {
		t.Run(mode+"/config-file-metrics-enabled", func(t *testing.T) {
			path := d04WriteConfigFile(t, d06RemoteMetricsConfig(mode))
			cfg, err := config.Load(config.LoadOptions{Path: path, LookupEnv: d04NoEnv})
			d04AssertStartupRejected(t, cfg, err)
		})
		t.Run(mode+"/environment-metrics-enabled", func(t *testing.T) {
			path := d04WriteConfigFile(t, baseFile)
			env := d04EnvMap(map[string]string{
				"RBEE_SERVER_HOST":                  "192.168.1.10",
				"RBEE_SERVER_ALLOW_REMOTE":          "true",
				"RBEE_SECURITY_MODE":                mode,
				"RBEE_SECURITY_CERT_FILE":           "/certs/server.crt",
				"RBEE_SECURITY_KEY_FILE":            "/certs/server.key",
				"RBEE_SECURITY_CA_FILE":             "/certs/ca.crt",
				"RBEE_SECURITY_CREDENTIALS_FILE":    "/run/rbee/credentials",
				"RBEE_OBSERVABILITY_ENABLE_METRICS": "true",
			})
			cfg, err := config.Load(config.LoadOptions{Path: path, LookupEnv: env})
			d04AssertStartupRejected(t, cfg, err)
		})
		t.Run(mode+"/cli-host-flag-metrics-enabled", func(t *testing.T) {
			remoteConfig := d04WriteConfigFile(t, d06RemoteMetricsConfig(mode))
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			options := newCLIOptions(fs)
			args := []string{"-config", remoteConfig, "-host", "192.168.1.10"}
			switch mode {
			case "local_token":
				args = append(args, "-sslmode", "disable")
			case "tls_token":
				args = append(args, "-sslmode", "tls_token")
			case "mtls":
				args = append(args, "-sslmode", "mtls")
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

func TestD06ReconciliationRemoteMetricsConfigEnablesMetricsWhenLoopback(t *testing.T) {
	// Guard against the metrics-enabled remote test passing only because a
	// malformed observability field made config.Load fail before policy.
	content := strings.Replace(d06RemoteMetricsConfig("tls_token"), `"host": "192.168.1.10"`, `"host": "127.0.0.1"`, 1)
	content = strings.Replace(content, `"allow_remote": true`, `"allow_remote": false`, 1)
	path := d04WriteConfigFile(t, content)
	cfg, err := config.Load(config.LoadOptions{Path: path, LookupEnv: d04NoEnv})
	if err != nil {
		t.Fatalf("loopback metrics-enabled reconciliation config failed to load: %v", err)
	}
	if err := startupPolicyError(cfg); err != nil {
		t.Fatalf("loopback reconciliation config unexpectedly refused by policy: %v", err)
	}
	if !cfg.Observability.EnableMetrics {
		t.Fatal("loopback metrics-enabled reconciliation config did not enable metrics")
	}
	if cfg.Security.Mode != "tls_token" {
		t.Fatalf("security mode = %q, want tls_token", cfg.Security.Mode)
	}
	if cfg.Server.AllowRemote {
		t.Fatal("reconciliation config kept remote enabled")
	}
}
