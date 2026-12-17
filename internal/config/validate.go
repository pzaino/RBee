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
	"fmt"
	"strings"
	"time"

	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/netpolicy"
	"github.com/pzaino/RBee/pkg/api"
)

const (
	maxHeaderBytesLimit         = 1 << 20
	maxBodyBytesLimit     int64 = 16 << 20
	maxConcurrentLimit          = 1024
	maxConnectionsLimit         = 4096
	maxQueueCapacity            = 1024
	maxTextBytesLimit           = 1 << 20
	maxBatchCommandsLimit       = 1024
	maxOutcomeCapacity          = 1 << 20
	maxRateLimit                = 1_000_000
)

// Validate checks ranges, enumerations and cross-field constraints.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Server.Host) == "" {
		return fmt.Errorf("server.host must not be empty")
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535")
	}
	if c.Server.ReadHeaderTimeout.Std() <= 0 {
		return fmt.Errorf("server.read_header_timeout must be positive")
	}
	if c.Server.ReadTimeout.Std() <= 0 {
		return fmt.Errorf("server.read_timeout must be positive")
	}
	if c.Server.WriteTimeout.Std() <= 0 {
		return fmt.Errorf("server.write_timeout must be positive")
	}
	if c.Server.IdleTimeout.Std() <= 0 {
		return fmt.Errorf("server.idle_timeout must be positive")
	}
	if c.Server.MaxHeaderBytes < 1 || c.Server.MaxHeaderBytes > maxHeaderBytesLimit {
		return fmt.Errorf("server.max_header_bytes must be between 1 and %d", maxHeaderBytesLimit)
	}
	if c.Server.MaxBodyBytes < 1 || c.Server.MaxBodyBytes > maxBodyBytesLimit {
		return fmt.Errorf("server.max_body_bytes must be between 1 and %d", maxBodyBytesLimit)
	}
	if c.Server.MaxConcurrentRequests < 1 || c.Server.MaxConcurrentRequests > maxConcurrentLimit {
		return fmt.Errorf("server.max_concurrent_requests must be between 1 and %d", maxConcurrentLimit)
	}
	if c.Server.MaxConnections < 1 || c.Server.MaxConnections > maxConnectionsLimit {
		return fmt.Errorf("server.max_connections must be between 1 and %d", maxConnectionsLimit)
	}

	switch c.Security.Mode {
	case "tls_token":
		if c.Security.CertFile == "" || c.Security.KeyFile == "" || c.Security.CredentialsFile == "" {
			return fmt.Errorf("security.mode tls_token requires cert_file, key_file and credentials_file")
		}
	case "mtls":
		if c.Security.CertFile == "" || c.Security.KeyFile == "" || c.Security.CAFile == "" || c.Security.CredentialsFile == "" {
			return fmt.Errorf("security.mode mtls requires cert_file, key_file, ca_file and credentials_file")
		}
	case "local_token":
		if c.Security.CredentialsFile == "" {
			return fmt.Errorf("security.mode local_token requires credentials_file")
		}
	default:
		return fmt.Errorf("security.mode must be one of tls_token, mtls or local_token")
	}

	if strings.TrimSpace(c.Desktop.ID) == "" {
		return fmt.Errorf("desktop.id must not be empty")
	}
	probeInterval := c.Desktop.ProbeInterval.Std()
	if probeInterval < 0 || (probeInterval != 0 && (probeInterval < time.Second || probeInterval > 10*time.Minute)) {
		return fmt.Errorf("desktop.probe_interval must be 0s or between 1s and 10m")
	}

	if c.Execution.QueueCapacity < 1 || c.Execution.QueueCapacity > maxQueueCapacity {
		return fmt.Errorf("execution.queue_capacity must be between 1 and %d", maxQueueCapacity)
	}
	if c.Execution.CommandTimeout.Std() <= 0 {
		return fmt.Errorf("execution.command_timeout must be positive")
	}
	if c.Execution.MaxCommandTimeout.Std() <= 0 {
		return fmt.Errorf("execution.max_command_timeout must be positive")
	}
	if c.Execution.MaxTextBytes < 1 || c.Execution.MaxTextBytes > maxTextBytesLimit {
		return fmt.Errorf("execution.max_text_bytes must be between 1 and %d", maxTextBytesLimit)
	}
	if c.Execution.MaxBatchCommands < 1 || c.Execution.MaxBatchCommands > maxBatchCommandsLimit {
		return fmt.Errorf("execution.max_batch_commands must be between 1 and %d", maxBatchCommandsLimit)
	}
	if c.Execution.LeaseDuration.Std() <= 0 {
		return fmt.Errorf("execution.lease_duration must be positive")
	}
	if c.Execution.OutcomeRetention.Std() <= 0 {
		return fmt.Errorf("execution.outcome_retention must be positive")
	}
	if c.Execution.OutcomeCapacity < 1 || c.Execution.OutcomeCapacity > maxOutcomeCapacity {
		return fmt.Errorf("execution.outcome_capacity must be between 1 and %d", maxOutcomeCapacity)
	}
	if c.Execution.MaxScrollMagnitude < 1 || c.Execution.MaxScrollMagnitude > api.MaxScrollMagnitudeHardLimit {
		return fmt.Errorf("execution.max_scroll_magnitude must be between 1 and %d", api.MaxScrollMagnitudeHardLimit)
	}
	if c.Execution.ShutdownTimeout.Std() <= 0 {
		return fmt.Errorf("execution.shutdown_timeout must be positive")
	}
	if c.Execution.CleanupTimeout.Std() <= 0 {
		return fmt.Errorf("execution.cleanup_timeout must be positive")
	}

	if c.Execution.MaxCommandTimeout.Std() < c.Execution.CommandTimeout.Std() {
		return fmt.Errorf("execution.max_command_timeout must be at least execution.command_timeout")
	}
	if c.Server.WriteTimeout.Std() <= c.Execution.MaxCommandTimeout.Std() {
		return fmt.Errorf("server.write_timeout must exceed execution.max_command_timeout")
	}
	if c.Server.WriteTimeout.Std() < c.Server.ReadTimeout.Std() ||
		c.Server.WriteTimeout.Std()-c.Server.ReadTimeout.Std() < c.Execution.MaxCommandTimeout.Std() {
		return fmt.Errorf("server.write_timeout must cover server.read_timeout plus execution.max_command_timeout")
	}
	releaseBudget, ok := executor.LeaseReleaseBudget(c.Execution.CommandTimeout.Std(), c.Execution.CleanupTimeout.Std())
	if !ok {
		return fmt.Errorf("execution.command_timeout plus execution.cleanup_timeout exceeds the supported duration")
	}
	if c.Server.WriteTimeout.Std() < c.Server.ReadTimeout.Std() ||
		c.Server.WriteTimeout.Std()-c.Server.ReadTimeout.Std() < releaseBudget {
		return fmt.Errorf("server.write_timeout must cover server.read_timeout plus the lease release budget of %s", releaseBudget)
	}
	if c.Execution.LeaseDuration.Std() <= c.Execution.MaxCommandTimeout.Std() {
		return fmt.Errorf("execution.lease_duration must exceed execution.max_command_timeout")
	}
	if c.Execution.ShutdownTimeout.Std() <= c.Execution.CleanupTimeout.Std() {
		return fmt.Errorf("execution.shutdown_timeout must exceed execution.cleanup_timeout")
	}

	rateValues := []struct {
		name  string
		value int
	}{
		{"rate_limit.per_client", c.RateLimit.PerClient},
		{"rate_limit.burst", c.RateLimit.Burst},
		{"rate_limit.global_per_second", c.RateLimit.GlobalPerSecond},
		{"rate_limit.global_burst", c.RateLimit.GlobalBurst},
		{"rate_limit.pre_auth_per_second", c.RateLimit.PreAuthPerSecond},
		{"rate_limit.pre_auth_burst", c.RateLimit.PreAuthBurst},
	}
	for _, rateValue := range rateValues {
		if rateValue.value < 1 || rateValue.value > maxRateLimit {
			return fmt.Errorf("%s must be between 1 and %d", rateValue.name, maxRateLimit)
		}
	}

	switch c.Logging.Level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("logging.level must be one of debug, info, warn or error")
	}
	switch c.Logging.Format {
	case "json", "text":
	default:
		return fmt.Errorf("logging.format must be json or text")
	}

	tlsEnabled := c.Security.Mode != "local_token"
	if err := netpolicy.ValidateHost(c.Security.Mode, c.Server.AllowRemote, c.Server.Host, tlsEnabled); err != nil {
		return err
	}
	return nil
}
