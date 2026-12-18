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

// Package config defines RBee's typed configuration, strict JSON decoding,
// precedence rules and validation.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/pzaino/RBee/internal/regularfile"
	"github.com/pzaino/RBee/internal/strictjson"
)

const maxConfigFileBytes = 1 << 20

// Duration is a JSON configuration duration expressed as a Go duration string.
type Duration time.Duration

// Std returns the standard library duration value.
func (d Duration) Std() time.Duration {
	return time.Duration(d)
}

// String returns the duration in Go duration syntax.
func (d Duration) String() string {
	return time.Duration(d).String()
}

// MarshalJSON encodes the duration as a string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON decodes a duration string such as "5s" or "1m30s".
func (d *Duration) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return fmt.Errorf("duration must be a string")
	}

	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("duration must be a string: %w", err)
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

// Config is the complete service configuration.
type Config struct {
	Server        ServerConfig        `json:"server"`
	Security      SecurityConfig      `json:"security"`
	Desktop       DesktopConfig       `json:"desktop"`
	Execution     ExecutionConfig     `json:"execution"`
	RateLimit     RateLimitConfig     `json:"rate_limit"`
	API           APIConfig           `json:"api"`
	Observability ObservabilityConfig `json:"observability"`
	Logging       LoggingConfig       `json:"logging"`
}

// ServerConfig controls the HTTP listener and its resource bounds.
type ServerConfig struct {
	Host                  string   `json:"host" env:"RBEE_SERVER_HOST"`
	Port                  int      `json:"port" env:"RBEE_SERVER_PORT"`
	AllowRemote           bool     `json:"allow_remote" env:"RBEE_SERVER_ALLOW_REMOTE"`
	ReadHeaderTimeout     Duration `json:"read_header_timeout" env:"RBEE_SERVER_READ_HEADER_TIMEOUT"`
	ReadTimeout           Duration `json:"read_timeout" env:"RBEE_SERVER_READ_TIMEOUT"`
	WriteTimeout          Duration `json:"write_timeout" env:"RBEE_SERVER_WRITE_TIMEOUT"`
	IdleTimeout           Duration `json:"idle_timeout" env:"RBEE_SERVER_IDLE_TIMEOUT"`
	MaxHeaderBytes        int      `json:"max_header_bytes" env:"RBEE_SERVER_MAX_HEADER_BYTES"`
	MaxBodyBytes          int64    `json:"max_body_bytes" env:"RBEE_SERVER_MAX_BODY_BYTES"`
	MaxConcurrentRequests int      `json:"max_concurrent_requests" env:"RBEE_SERVER_MAX_CONCURRENT_REQUESTS"`
	MaxConnections        int      `json:"max_connections" env:"RBEE_SERVER_MAX_CONNECTIONS"`
}

// SecurityConfig controls authentication and TLS credentials.
type SecurityConfig struct {
	Mode            string `json:"mode" env:"RBEE_SECURITY_MODE"`
	CertFile        string `json:"cert_file" env:"RBEE_SECURITY_CERT_FILE"`
	KeyFile         string `json:"key_file" env:"RBEE_SECURITY_KEY_FILE"`
	CAFile          string `json:"ca_file" env:"RBEE_SECURITY_CA_FILE"`
	CredentialsFile string `json:"credentials_file" env:"RBEE_SECURITY_CREDENTIALS_FILE"`
}

// DesktopConfig identifies the isolated desktop owned by this service.
type DesktopConfig struct {
	ID            string   `json:"id" env:"RBEE_DESKTOP_ID"`
	ProbeInterval Duration `json:"probe_interval" env:"RBEE_DESKTOP_PROBE_INTERVAL"`
}

// ExecutionConfig bounds command execution, leases and retained outcomes.
type ExecutionConfig struct {
	QueueCapacity      int      `json:"queue_capacity" env:"RBEE_EXECUTION_QUEUE_CAPACITY"`
	CommandTimeout     Duration `json:"command_timeout" env:"RBEE_EXECUTION_COMMAND_TIMEOUT"`
	MaxCommandTimeout  Duration `json:"max_command_timeout" env:"RBEE_EXECUTION_MAX_COMMAND_TIMEOUT"`
	MaxTextBytes       int      `json:"max_text_bytes" env:"RBEE_EXECUTION_MAX_TEXT_BYTES"`
	MaxBatchCommands   int      `json:"max_batch_commands" env:"RBEE_EXECUTION_MAX_BATCH_COMMANDS"`
	LeaseDuration      Duration `json:"lease_duration" env:"RBEE_EXECUTION_LEASE_DURATION"`
	OutcomeRetention   Duration `json:"outcome_retention" env:"RBEE_EXECUTION_OUTCOME_RETENTION"`
	OutcomeCapacity    int      `json:"outcome_capacity" env:"RBEE_EXECUTION_OUTCOME_CAPACITY"`
	MaxScrollMagnitude int      `json:"max_scroll_magnitude" env:"RBEE_EXECUTION_MAX_SCROLL_MAGNITUDE"`
	ShutdownTimeout    Duration `json:"shutdown_timeout" env:"RBEE_EXECUTION_SHUTDOWN_TIMEOUT"`
	CleanupTimeout     Duration `json:"cleanup_timeout" env:"RBEE_EXECUTION_CLEANUP_TIMEOUT"`
}

// RateLimitConfig bounds per-client, global and pre-authentication traffic.
type RateLimitConfig struct {
	PerClient        int `json:"per_client" env:"RBEE_RATE_LIMIT_PER_CLIENT"`
	Burst            int `json:"burst" env:"RBEE_RATE_LIMIT_BURST"`
	GlobalPerSecond  int `json:"global_per_second" env:"RBEE_RATE_LIMIT_GLOBAL_PER_SECOND"`
	GlobalBurst      int `json:"global_burst" env:"RBEE_RATE_LIMIT_GLOBAL_BURST"`
	PreAuthPerSecond int `json:"pre_auth_per_second" env:"RBEE_RATE_LIMIT_PRE_AUTH_PER_SECOND"`
	PreAuthBurst     int `json:"pre_auth_burst" env:"RBEE_RATE_LIMIT_PRE_AUTH_BURST"`
}

// APIConfig controls optional legacy API exposure.
type APIConfig struct {
	EnableV1 bool `json:"enable_v1" env:"RBEE_API_ENABLE_V1"`
}

// ObservabilityConfig controls optional observability surfaces. Metrics are
// disabled by default and must be enabled explicitly.
type ObservabilityConfig struct {
	EnableMetrics bool `json:"enable_metrics" env:"RBEE_OBSERVABILITY_ENABLE_METRICS"`
}

// UnmarshalJSON rejects explicit null and non-boolean metric switches so a
// malformed observability block cannot silently fall back to defaults.
func (o *ObservabilityConfig) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("observability must be a JSON object")
	}
	var raw struct {
		EnableMetrics json.RawMessage `json:"enable_metrics"`
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return err
	}
	if len(raw.EnableMetrics) > 0 {
		value := bytes.TrimSpace(raw.EnableMetrics)
		if bytes.Equal(value, []byte("null")) {
			return fmt.Errorf("observability.enable_metrics must be a boolean")
		}
		var enabled bool
		if err := json.Unmarshal(value, &enabled); err != nil {
			return fmt.Errorf("observability.enable_metrics must be a boolean: %w", err)
		}
		o.EnableMetrics = enabled
	}
	return nil
}

// LoggingConfig controls structured log output.
type LoggingConfig struct {
	Level  string `json:"level" env:"RBEE_LOGGING_LEVEL"`
	Format string `json:"format" env:"RBEE_LOGGING_FORMAT"`
}

// Default returns the built-in configuration defaults. Mandatory deployment
// identity and credentials are intentionally empty and must be supplied.
func Default() Config {
	return Config{
		Server: ServerConfig{
			Host:                  "127.0.0.1",
			Port:                  3000,
			AllowRemote:           false,
			ReadHeaderTimeout:     Duration(5 * time.Second),
			ReadTimeout:           Duration(10 * time.Second),
			WriteTimeout:          Duration(45 * time.Second),
			IdleTimeout:           Duration(30 * time.Second),
			MaxHeaderBytes:        16 << 10,
			MaxBodyBytes:          64 << 10,
			MaxConcurrentRequests: 64,
			MaxConnections:        128,
		},
		Security: SecurityConfig{Mode: "tls_token"},
		Desktop:  DesktopConfig{ProbeInterval: Duration(15 * time.Second)},
		Execution: ExecutionConfig{
			QueueCapacity:      16,
			CommandTimeout:     Duration(10 * time.Second),
			MaxCommandTimeout:  Duration(30 * time.Second),
			MaxTextBytes:       8192,
			MaxBatchCommands:   32,
			LeaseDuration:      Duration(60 * time.Second),
			OutcomeRetention:   Duration(5 * time.Minute),
			OutcomeCapacity:    4096,
			MaxScrollMagnitude: 10,
			ShutdownTimeout:    Duration(30 * time.Second),
			CleanupTimeout:     Duration(5 * time.Second),
		},
		RateLimit: RateLimitConfig{
			PerClient:        10,
			Burst:            32,
			GlobalPerSecond:  100,
			GlobalBurst:      100,
			PreAuthPerSecond: 20,
			PreAuthBurst:     20,
		},
		API:           APIConfig{EnableV1: false},
		Observability: ObservabilityConfig{EnableMetrics: false},
		Logging:       LoggingConfig{Level: "info", Format: "json"},
	}
}

// Overrides carries explicitly provided CLI values. A nil pointer means the
// flag was not supplied.
type Overrides struct {
	ServerHost         *string
	ServerPort         *int
	SecurityMode       *string
	CertFile           *string
	KeyFile            *string
	CAFile             *string
	CredentialsFile    *string
	RateLimitPerClient *int
	RateLimitBurst     *int
}

// LoadOptions controls configuration loading.
type LoadOptions struct {
	Path      string
	LookupEnv func(string) (string, bool)
	Overrides Overrides
}

// Load applies defaults, then the config file, then environment overrides and
// finally explicit CLI overrides. Every layer is validated with the same rules.
func Load(opts LoadOptions) (Config, error) {
	cfg := Default()

	if opts.Path != "" {
		if err := decodeFile(opts.Path, &cfg); err != nil {
			return Config{}, err
		}
	}

	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	if err := applyEnv(&cfg, lookup); err != nil {
		return Config{}, err
	}

	applyOverrides(&cfg, opts.Overrides)

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// configOpenFile and configAfterStatHook are unexported test seams. Production
// uses the shared descriptor-safe opener; the hook is nil by default and lets
// tests exercise a file that grows after fstat.
var (
	configOpenFile      = regularfile.Open
	configAfterStatHook func()
)

func decodeFile(path string, cfg *Config) error {
	file, err := configOpenFile(path)
	if err != nil {
		return fmt.Errorf("open config %q: %w", path, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat config %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("config %q is not a regular file", path)
	}
	if info.Size() == 0 {
		return fmt.Errorf("config %q is empty", path)
	}
	if info.Size() > maxConfigFileBytes {
		return fmt.Errorf("config %q exceeds %d bytes", path, maxConfigFileBytes)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("config %q must not be group/other writable", path)
	}
	if configAfterStatHook != nil {
		configAfterStatHook()
	}

	data, err := io.ReadAll(io.LimitReader(file, maxConfigFileBytes+1))
	if err != nil {
		return fmt.Errorf("read config %q: %w", path, err)
	}
	if len(data) > maxConfigFileBytes {
		return fmt.Errorf("config %q exceeds %d bytes", path, maxConfigFileBytes)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("config %q is empty", path)
	}

	if err := strictjson.Decode(data, cfg); err != nil {
		return fmt.Errorf("decode config %q: %w", path, err)
	}
	return nil
}

func applyOverrides(cfg *Config, overrides Overrides) {
	if overrides.ServerHost != nil {
		cfg.Server.Host = *overrides.ServerHost
	}
	if overrides.ServerPort != nil {
		cfg.Server.Port = *overrides.ServerPort
	}
	if overrides.SecurityMode != nil {
		cfg.Security.Mode = *overrides.SecurityMode
	}
	if overrides.CertFile != nil {
		cfg.Security.CertFile = *overrides.CertFile
	}
	if overrides.KeyFile != nil {
		cfg.Security.KeyFile = *overrides.KeyFile
	}
	if overrides.CAFile != nil {
		cfg.Security.CAFile = *overrides.CAFile
	}
	if overrides.CredentialsFile != nil {
		cfg.Security.CredentialsFile = *overrides.CredentialsFile
	}
	if overrides.RateLimitPerClient != nil {
		cfg.RateLimit.PerClient = *overrides.RateLimitPerClient
	}
	if overrides.RateLimitBurst != nil {
		cfg.RateLimit.Burst = *overrides.RateLimitBurst
	}
}
