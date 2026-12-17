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

package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func deployRepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func TestDeployExampleConfigsLoadWithStrictLoader(t *testing.T) {
	root := deployRepoRoot(t)
	examples := []struct {
		file    string
		mode    string
		desktop string
	}{
		{file: "rbee.local_token.example.json", mode: "local_token", desktop: "vdi-example-local"},
		{file: "rbee.tls_token.example.json", mode: "tls_token", desktop: "vdi-example-tls"},
		{file: "rbee.mtls.example.json", mode: "mtls", desktop: "vdi-example-mtls"},
	}
	noEnv := func(string) (string, bool) { return "", false }
	for _, tc := range examples {
		t.Run(tc.mode, func(t *testing.T) {
			path := filepath.Join(root, "deploy", "configs", tc.file)
			cfg, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
			if err != nil {
				t.Fatalf("config.Load(%s): %v", path, err)
			}
			if cfg.Server.Host != "127.0.0.1" || cfg.Server.AllowRemote || cfg.Server.Port != 3000 {
				t.Fatalf("server example = %#v, want loopback:3000 allow_remote=false", cfg.Server)
			}
			if cfg.Security.Mode != tc.mode {
				t.Fatalf("security mode = %q, want %q", cfg.Security.Mode, tc.mode)
			}
			if cfg.Desktop.ID != tc.desktop || cfg.Desktop.ProbeInterval.Std() != 15*time.Second {
				t.Fatalf("desktop example = %#v", cfg.Desktop)
			}
			if cfg.API.EnableV1 {
				t.Fatal("deployment example enabled legacy API v1")
			}
			if cfg.Observability.EnableMetrics {
				t.Fatal("deployment example enabled metrics by default")
			}
			if cfg.Execution.QueueCapacity != 16 || cfg.Execution.OutcomeCapacity != 4096 ||
				cfg.Execution.CommandTimeout.Std() != 10*time.Second ||
				cfg.Execution.ShutdownTimeout.Std() != 30*time.Second ||
				cfg.Execution.CleanupTimeout.Std() != 5*time.Second {
				t.Fatalf("omitted execution defaults changed: %#v", cfg.Execution)
			}
			if cfg.Server.MaxConnections != 128 || cfg.Server.MaxConcurrentRequests != 64 {
				t.Fatalf("omitted capacity defaults changed: %#v", cfg.Server)
			}
			if cfg.Logging.Level != "info" || cfg.Logging.Format != "json" {
				t.Fatalf("omitted logging defaults changed: %#v", cfg.Logging)
			}
		})
	}
}

func TestDeployExampleConfigsRejectUnknownAndMalformedFields(t *testing.T) {
	root := deployRepoRoot(t)
	path := filepath.Join(root, "deploy", "configs", "rbee.tls_token.example.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read example: %v", err)
	}
	dir := t.TempDir()
	noEnv := func(string) (string, bool) { return "", false }

	t.Run("unknown field", func(t *testing.T) {
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("unmarshal example: %v", err)
		}
		doc["unexpected_deploy_field"] = true
		raw, _ := json.Marshal(doc)
		target := filepath.Join(dir, "unknown.json")
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			t.Fatalf("write unknown config: %v", err)
		}
		if _, err := Load(LoadOptions{Path: target, LookupEnv: noEnv}); err == nil {
			t.Fatal("unknown config field was accepted")
		}
	})

	t.Run("malformed json", func(t *testing.T) {
		target := filepath.Join(dir, "malformed.json")
		if err := os.WriteFile(target, []byte(`{"server":`), 0o600); err != nil {
			t.Fatalf("write malformed config: %v", err)
		}
		if _, err := Load(LoadOptions{Path: target, LookupEnv: noEnv}); err == nil {
			t.Fatal("malformed config was accepted")
		}
	})

	t.Run("remote false explicit", func(t *testing.T) {
		if !strings.Contains(string(data), `"allow_remote": false`) {
			t.Fatal("example does not explicitly disable remote access")
		}
	})
}
