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
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func ptr[T any](value T) *T {
	return &value
}

func noEnv(string) (string, bool) {
	return "", false
}

func envMap(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func writeConfig(t *testing.T, contents string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "rbee.json")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func validConfig() Config {
	cfg := Default()
	cfg.Security.Mode = "local_token"
	cfg.Security.CredentialsFile = "/run/rbee/credentials"
	cfg.Desktop.ID = "test-vdi"
	return cfg
}

func validJSON(host string, port, perClient int, level string) string {
	return fmt.Sprintf(`{
		"server": {"host": %q, "port": %d},
		"security": {
			"mode": "local_token",
			"credentials_file": "/run/rbee/credentials"
		},
		"desktop": {"id": "test-vdi"},
		"rate_limit": {"per_client": %d, "burst": %d},
		"logging": {"level": %q}
	}`, host, port, perClient, perClient, level)
}

func TestDefaults(t *testing.T) {
	cfg := Default()

	if cfg.Server.Host != "127.0.0.1" || cfg.Server.Port != 3000 {
		t.Fatalf("server defaults = %s:%d", cfg.Server.Host, cfg.Server.Port)
	}
	if cfg.Server.MaxConnections != 128 {
		t.Fatalf("server.max_connections default = %d, want 128", cfg.Server.MaxConnections)
	}
	if cfg.Security.Mode != "tls_token" {
		t.Fatalf("security mode = %q", cfg.Security.Mode)
	}
	if cfg.Desktop.ID != "" {
		t.Fatalf("desktop id = %q, want empty", cfg.Desktop.ID)
	}
	if cfg.API.EnableV1 {
		t.Fatal("api.enable_v1 default = true, want false")
	}
	if cfg.Execution.CommandTimeout.Std() != 10*time.Second ||
		cfg.Execution.MaxCommandTimeout.Std() != 30*time.Second ||
		cfg.Execution.LeaseDuration.Std() != 60*time.Second {
		t.Fatal("execution timeout defaults do not match")
	}
	if cfg.RateLimit.PerClient != 10 || cfg.RateLimit.Burst != 32 {
		t.Fatal("rate-limit defaults do not match")
	}
	if cfg.Logging.Level != "info" || cfg.Logging.Format != "json" {
		t.Fatal("logging defaults do not match")
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Default() unexpectedly validates without deployment identity and credentials")
	}
}

func TestLoadWithoutFileFailsClosed(t *testing.T) {
	if _, err := Load(LoadOptions{LookupEnv: noEnv}); err == nil {
		t.Fatal("Load accepted a configuration without mandatory credentials and desktop identity")
	}
}

func TestFileOverridesDefaults(t *testing.T) {
	path := writeConfig(t, validJSON("127.0.0.2", 4000, 20, "debug"))

	cfg, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Host != "127.0.0.2" || cfg.Server.Port != 4000 {
		t.Fatalf("server = %s:%d", cfg.Server.Host, cfg.Server.Port)
	}
	if cfg.RateLimit.PerClient != 20 || cfg.RateLimit.Burst != 20 {
		t.Fatalf("rate limit = %#v", cfg.RateLimit)
	}
	if cfg.Logging.Level != "debug" {
		t.Fatalf("logging level = %q", cfg.Logging.Level)
	}
	if cfg.Server.WriteTimeout.Std() != 45*time.Second {
		t.Fatalf("default write timeout = %s", cfg.Server.WriteTimeout)
	}
}

func TestEnvironmentOverridesFile(t *testing.T) {
	path := writeConfig(t, validJSON("127.0.0.2", 4000, 20, "debug"))
	env := envMap(map[string]string{
		"RBEE_SERVER_HOST":                    "127.0.0.3",
		"RBEE_SERVER_PORT":                    "4001",
		"RBEE_RATE_LIMIT_PER_CLIENT":          "30",
		"RBEE_RATE_LIMIT_BURST":               "30",
		"RBEE_EXECUTION_MAX_SCROLL_MAGNITUDE": "7",
		"RBEE_LOGGING_LEVEL":                  "warn",
	})

	cfg, err := Load(LoadOptions{Path: path, LookupEnv: env})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Host != "127.0.0.3" || cfg.Server.Port != 4001 {
		t.Fatalf("server = %s:%d", cfg.Server.Host, cfg.Server.Port)
	}
	if cfg.RateLimit.PerClient != 30 || cfg.RateLimit.Burst != 30 {
		t.Fatalf("rate limit = %#v", cfg.RateLimit)
	}
	if cfg.Logging.Level != "warn" {
		t.Fatalf("logging level = %q", cfg.Logging.Level)
	}
	if cfg.Execution.MaxScrollMagnitude != 7 {
		t.Fatalf("max scroll magnitude = %d, want 7", cfg.Execution.MaxScrollMagnitude)
	}
}

func TestCLIOverridesEnvironmentAndFile(t *testing.T) {
	path := writeConfig(t, validJSON("127.0.0.2", 4000, 20, "debug"))
	env := envMap(map[string]string{
		"RBEE_SERVER_HOST":           "127.0.0.3",
		"RBEE_SERVER_PORT":           "4001",
		"RBEE_RATE_LIMIT_PER_CLIENT": "30",
		"RBEE_RATE_LIMIT_BURST":      "30",
	})

	cfg, err := Load(LoadOptions{
		Path:      path,
		LookupEnv: env,
		Overrides: Overrides{
			ServerHost:         ptr("127.0.0.4"),
			ServerPort:         ptr(4002),
			RateLimitPerClient: ptr(40),
			RateLimitBurst:     ptr(40),
		},
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Host != "127.0.0.4" || cfg.Server.Port != 4002 {
		t.Fatalf("server = %s:%d", cfg.Server.Host, cfg.Server.Port)
	}
	if cfg.RateLimit.PerClient != 40 || cfg.RateLimit.Burst != 40 {
		t.Fatalf("rate limit = %#v", cfg.RateLimit)
	}
}

func TestAllOverridesApply(t *testing.T) {
	path := writeConfig(t, validJSON("127.0.0.1", 3000, 10, "info"))

	cfg, err := Load(LoadOptions{
		Path:      path,
		LookupEnv: noEnv,
		Overrides: Overrides{
			ServerHost:         ptr("127.0.0.5"),
			ServerPort:         ptr(5000),
			SecurityMode:       ptr("tls_token"),
			CertFile:           ptr("/certs/server.crt"),
			KeyFile:            ptr("/certs/server.key"),
			CAFile:             ptr("/certs/ca.crt"),
			CredentialsFile:    ptr("/run/rbee/credentials"),
			RateLimitPerClient: ptr(50),
			RateLimitBurst:     ptr(60),
		},
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Host != "127.0.0.5" || cfg.Server.Port != 5000 {
		t.Fatalf("server = %s:%d", cfg.Server.Host, cfg.Server.Port)
	}
	if cfg.Security.Mode != "tls_token" ||
		cfg.Security.CertFile != "/certs/server.crt" ||
		cfg.Security.KeyFile != "/certs/server.key" ||
		cfg.Security.CAFile != "/certs/ca.crt" ||
		cfg.Security.CredentialsFile != "/run/rbee/credentials" {
		t.Fatalf("security = %#v", cfg.Security)
	}
	if cfg.RateLimit.PerClient != 50 || cfg.RateLimit.Burst != 60 {
		t.Fatalf("rate limit = %#v", cfg.RateLimit)
	}
}

func TestEnvironmentAppliesNonStringTypes(t *testing.T) {
	path := writeConfig(t, `{
		"security": {
			"mode": "tls_token",
			"cert_file": "/certs/server.crt",
			"key_file": "/certs/server.key",
			"credentials_file": "/run/rbee/credentials"
		},
		"desktop": {"id": "test-vdi"}
	}`)
	env := envMap(map[string]string{
		"RBEE_SERVER_ALLOW_REMOTE":   "true",
		"RBEE_SERVER_READ_TIMEOUT":   "7s",
		"RBEE_SERVER_MAX_BODY_BYTES": "131072",
		"RBEE_LOGGING_FORMAT":        "text",
	})

	cfg, err := Load(LoadOptions{Path: path, LookupEnv: env})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Server.AllowRemote {
		t.Fatal("allow_remote was not applied")
	}
	if cfg.Server.ReadTimeout.Std() != 7*time.Second {
		t.Fatalf("read timeout = %s", cfg.Server.ReadTimeout)
	}
	if cfg.Server.MaxBodyBytes != 131072 {
		t.Fatalf("max body bytes = %d", cfg.Server.MaxBodyBytes)
	}
	if cfg.Logging.Format != "text" {
		t.Fatalf("logging format = %q", cfg.Logging.Format)
	}
}

func TestStrictFileErrors(t *testing.T) {
	base := validJSON("127.0.0.1", 3000, 10, "info")
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "unknown top-level field", content: `{"unknown": true}`, want: "unknown field"},
		{name: "unknown nested field", content: `{"server": {"unknown": 1}}`, want: "unknown field"},
		{name: "duplicate top-level field", content: `{"server": {"host": "127.0.0.1"}, "server": {"host": "127.0.0.1"}}`, want: "duplicate object key"},
		{name: "duplicate nested field", content: `{"server": {"host": "127.0.0.1", "host": "0.0.0.0"}}`, want: "duplicate object key"},
		{name: "extra document", content: base + `{}`, want: "more than one"},
		{name: "trailing data", content: base + `nonsense`, want: "trailing data"},
		{name: "empty", content: `   `, want: "is empty"},
		{name: "malformed", content: `{"server":`, want: "decode config"},
		{name: "numeric duration", content: `{"server": {"read_timeout": 5}}`, want: "duration"},
		{name: "null duration", content: `{"server": {"read_timeout": null}}`, want: "duration"},
		{name: "invalid duration", content: `{"server": {"read_timeout": "soon"}}`, want: "invalid duration"},
		{name: "wrong port type", content: `{"server": {"port": "3000"}}`, want: "cannot unmarshal"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, tt.content)
			_, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
			if err == nil {
				t.Fatal("Load unexpectedly succeeded")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}

func TestEnvironmentErrors(t *testing.T) {
	path := writeConfig(t, validJSON("127.0.0.1", 3000, 10, "info"))
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "port", env: map[string]string{"RBEE_SERVER_PORT": "abc"}, want: "RBEE_SERVER_PORT"},
		{name: "boolean", env: map[string]string{"RBEE_SERVER_ALLOW_REMOTE": "maybe"}, want: "RBEE_SERVER_ALLOW_REMOTE"},
		{name: "duration", env: map[string]string{"RBEE_SERVER_READ_TIMEOUT": "soon"}, want: "RBEE_SERVER_READ_TIMEOUT"},
		{name: "int64", env: map[string]string{"RBEE_SERVER_MAX_BODY_BYTES": "big"}, want: "RBEE_SERVER_MAX_BODY_BYTES"},
		{name: "max connections overflow", env: map[string]string{"RBEE_SERVER_MAX_CONNECTIONS": "999999999999999999999999"}, want: "RBEE_SERVER_MAX_CONNECTIONS"},
		{name: "max connections zero", env: map[string]string{"RBEE_SERVER_MAX_CONNECTIONS": "0"}, want: "max_connections"},
		{name: "max connections too large", env: map[string]string{"RBEE_SERVER_MAX_CONNECTIONS": "4097"}, want: "max_connections"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(LoadOptions{Path: path, LookupEnv: envMap(tt.env)})
			if err == nil {
				t.Fatal("Load unexpectedly succeeded")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}

func TestFileSizeLimit(t *testing.T) {
	path := writeConfig(t, strings.Repeat(" ", maxConfigFileBytes+1))
	_, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Load error = %v, want size rejection", err)
	}
}

func TestMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	_, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
	if err == nil || !strings.Contains(err.Error(), "open config") {
		t.Fatalf("Load error = %v, want open failure", err)
	}
}

func TestDurationJSON(t *testing.T) {
	var duration Duration
	if err := json.Unmarshal([]byte(`"5s"`), &duration); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if duration.Std() != 5*time.Second {
		t.Fatalf("duration = %s", duration)
	}

	encoded, err := json.Marshal(duration)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(encoded) != `"5s"` {
		t.Fatalf("encoded duration = %s", encoded)
	}

	if err := json.Unmarshal([]byte(`5`), &duration); err == nil {
		t.Fatal("numeric duration unexpectedly accepted")
	}
	if err := json.Unmarshal([]byte(`null`), &duration); err == nil {
		t.Fatal("null duration unexpectedly accepted")
	}
}

func TestDurationString(t *testing.T) {
	if got := Duration(5 * time.Second).String(); got != "5s" {
		t.Fatalf("Duration.String() = %q", got)
	}
}

func TestEveryLeafHasEnvTag(t *testing.T) {
	checkEnvTags(t, reflect.TypeOf(Config{}))
}

func checkEnvTags(t *testing.T, typ reflect.Type) {
	t.Helper()

	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.Type.Kind() == reflect.Struct && field.Type != reflect.TypeOf(Duration(0)) {
			checkEnvTags(t, field.Type)
			continue
		}
		if field.Tag.Get("env") == "" {
			t.Errorf("%s.%s has no env tag", typ.Name(), field.Name)
		}
	}
}

func TestMaxConnectionsDefaultsAndPrecedence(t *testing.T) {
	// Omission keeps the safe default.
	path := writeConfig(t, validJSON("127.0.0.1", 3000, 10, "info"))
	cfg, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
	if err != nil {
		t.Fatalf("Load omitted: %v", err)
	}
	if cfg.Server.MaxConnections != 128 {
		t.Fatalf("omitted max_connections = %d, want 128", cfg.Server.MaxConnections)
	}

	path = writeConfig(t, `{
		"server": {"host": "127.0.0.1", "port": 3000, "max_connections": 7},
		"security": {"mode": "local_token", "credentials_file": "/run/rbee/credentials"},
		"desktop": {"id": "test-vdi"}
	}`)
	cfg, err = Load(LoadOptions{Path: path, LookupEnv: noEnv})
	if err != nil {
		t.Fatalf("Load file value: %v", err)
	}
	if cfg.Server.MaxConnections != 7 {
		t.Fatalf("file max_connections = %d, want 7", cfg.Server.MaxConnections)
	}

	cfg, err = Load(LoadOptions{Path: path, LookupEnv: envMap(map[string]string{
		"RBEE_SERVER_MAX_CONNECTIONS": "9",
	})})
	if err != nil {
		t.Fatalf("Load env value: %v", err)
	}
	if cfg.Server.MaxConnections != 9 {
		t.Fatalf("env max_connections = %d, want 9", cfg.Server.MaxConnections)
	}
}

func TestExampleConfig(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "rbee.example.json")
	cfg, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
	if err != nil {
		t.Fatalf("Load example: %v", err)
	}
	if cfg.Server.Host != "127.0.0.1" || cfg.Server.Port != 3000 {
		t.Fatalf("example server = %s:%d", cfg.Server.Host, cfg.Server.Port)
	}
	if cfg.Desktop.ID != "vdi-example-1" {
		t.Fatalf("example desktop id = %q", cfg.Desktop.ID)
	}
	if cfg.Security.Mode != "tls_token" {
		t.Fatalf("example security mode = %q", cfg.Security.Mode)
	}
	if cfg.Server.MaxConnections != 128 {
		t.Fatalf("example max_connections = %d, want 128", cfg.Server.MaxConnections)
	}
}
