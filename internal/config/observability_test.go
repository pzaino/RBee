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
	"strings"
	"testing"
	"time"
)

func TestObservabilityAndProbeDefaults(t *testing.T) {
	cfg := Default()
	if cfg.Observability.EnableMetrics {
		t.Fatal("observability.enable_metrics default = true, want false")
	}
	if cfg.Desktop.ProbeInterval.Std() != 15*time.Second {
		t.Fatalf("desktop.probe_interval default = %s, want 15s", cfg.Desktop.ProbeInterval)
	}
}

func TestExistingConfigLoadsMetricsDisabledAndProbeDefault(t *testing.T) {
	path := writeConfig(t, validJSON("127.0.0.1", 3000, 10, "info"))
	cfg, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Observability.EnableMetrics {
		t.Fatal("legacy configuration enabled metrics")
	}
	if cfg.Desktop.ProbeInterval.Std() != 15*time.Second {
		t.Fatalf("probe interval = %s, want 15s", cfg.Desktop.ProbeInterval)
	}
}

func TestObservabilityFileAndEnvironmentPrecedence(t *testing.T) {
	path := writeConfig(t, `{
		"security": {
			"mode": "local_token",
			"credentials_file": "/run/rbee/credentials"
		},
		"desktop": {"id": "test-vdi", "probe_interval": "30s"},
		"observability": {"enable_metrics": true}
	}`)
	cfg, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
	if err != nil {
		t.Fatalf("Load file: %v", err)
	}
	if !cfg.Observability.EnableMetrics {
		t.Fatal("file enable_metrics = false, want true")
	}
	if cfg.Desktop.ProbeInterval.Std() != 30*time.Second {
		t.Fatalf("file probe interval = %s, want 30s", cfg.Desktop.ProbeInterval)
	}

	cfg, err = Load(LoadOptions{
		Path: path,
		LookupEnv: envMap(map[string]string{
			"RBEE_OBSERVABILITY_ENABLE_METRICS": "false",
			"RBEE_DESKTOP_PROBE_INTERVAL":       "0s",
		}),
	})
	if err != nil {
		t.Fatalf("Load env: %v", err)
	}
	if cfg.Observability.EnableMetrics {
		t.Fatal("env enable_metrics = true, want false")
	}
	if cfg.Desktop.ProbeInterval.Std() != 0 {
		t.Fatalf("env probe interval = %s, want 0s", cfg.Desktop.ProbeInterval)
	}
}

func TestProbeIntervalValidation(t *testing.T) {
	valid := []string{"0s", "1s", "15s", "10m"}
	for _, value := range valid {
		cfg := validConfig()
		cfg.Desktop.ProbeInterval = Duration(mustDuration(t, value))
		if err := cfg.Validate(); err != nil {
			t.Fatalf("probe interval %q rejected: %v", value, err)
		}
	}
	invalid := []string{"-1s", "1ns", "999ms", "10m1s", "8760h"}
	for _, value := range invalid {
		cfg := validConfig()
		cfg.Desktop.ProbeInterval = Duration(mustDuration(t, value))
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "desktop.probe_interval") {
			t.Fatalf("probe interval %q error = %v, want desktop.probe_interval rejection", value, err)
		}
	}
}

func mustDuration(t *testing.T, value string) time.Duration {
	t.Helper()
	parsed, err := time.ParseDuration(value)
	if err != nil {
		t.Fatalf("ParseDuration(%q): %v", value, err)
	}
	return parsed
}

func TestObservabilityStrictJsonValidation(t *testing.T) {
	base := `{
		"security": {"mode": "local_token", "credentials_file": "/run/rbee/credentials"},
		"desktop": {"id": "test-vdi"}`

	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "null enable_metrics",
			content: base + `,"observability": {"enable_metrics": null}}`,
			want:    "enable_metrics",
		},
		{
			name:    "string enable_metrics",
			content: base + `,"observability": {"enable_metrics": "true"}}`,
			want:    "enable_metrics",
		},
		{
			name:    "null observability object",
			content: base + `,"observability": null}`,
			want:    "observability",
		},
		{
			name:    "unknown observability field",
			content: base + `,"observability": {"enable_metrics": false, "other": true}}`,
			want:    "unknown field",
		},
		{
			name:    "null probe interval",
			content: `{"security":{"mode":"local_token","credentials_file":"/run/rbee/credentials"},"desktop":{"id":"test-vdi","probe_interval":null}}`,
			want:    "duration",
		},
		{
			name:    "overflow probe interval",
			content: `{"security":{"mode":"local_token","credentials_file":"/run/rbee/credentials"},"desktop":{"id":"test-vdi","probe_interval":"999999999999999999999h"}}`,
			want:    "duration",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, tt.content)
			_, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
			if err == nil {
				t.Fatalf("Load unexpectedly accepted %s", tt.name)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}

func TestObservabilityEnvironmentErrors(t *testing.T) {
	path := writeConfig(t, validJSON("127.0.0.1", 3000, 10, "info"))
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "invalid metrics boolean",
			env:  map[string]string{"RBEE_OBSERVABILITY_ENABLE_METRICS": "sometimes"},
			want: "RBEE_OBSERVABILITY_ENABLE_METRICS",
		},
		{
			name: "negative probe interval",
			env:  map[string]string{"RBEE_DESKTOP_PROBE_INTERVAL": "-1s"},
			want: "probe_interval",
		},
		{
			name: "too short probe interval",
			env:  map[string]string{"RBEE_DESKTOP_PROBE_INTERVAL": "5ms"},
			want: "probe_interval",
		},
		{
			name: "overflow probe interval",
			env:  map[string]string{"RBEE_DESKTOP_PROBE_INTERVAL": "999999999999999999999h"},
			want: "RBEE_DESKTOP_PROBE_INTERVAL",
		},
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

func TestExampleConfigContainsObservabilityDefaults(t *testing.T) {
	cfg, err := Load(LoadOptions{
		Path:      "../../configs/rbee.example.json",
		LookupEnv: noEnv,
	})
	if err != nil {
		t.Fatalf("Load example: %v", err)
	}
	if cfg.Observability.EnableMetrics {
		t.Fatal("example metrics enabled, want disabled")
	}
	if cfg.Desktop.ProbeInterval.Std() != 15*time.Second {
		t.Fatalf("example probe interval = %s, want 15s", cfg.Desktop.ProbeInterval)
	}
}
