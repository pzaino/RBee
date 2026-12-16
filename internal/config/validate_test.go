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

	"github.com/pzaino/RBee/pkg/api"
)

func TestValidateRejectsInvalidConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{name: "empty host", mutate: func(c *Config) { c.Server.Host = " " }, want: "server.host"},
		{name: "port zero", mutate: func(c *Config) { c.Server.Port = 0 }, want: "server.port"},
		{name: "port too high", mutate: func(c *Config) { c.Server.Port = 65536 }, want: "server.port"},
		{name: "header timeout zero", mutate: func(c *Config) { c.Server.ReadHeaderTimeout = 0 }, want: "read_header_timeout"},
		{name: "read timeout negative", mutate: func(c *Config) { c.Server.ReadTimeout = Duration(-time.Second) }, want: "read_timeout"},
		{name: "write timeout zero", mutate: func(c *Config) { c.Server.WriteTimeout = 0 }, want: "write_timeout"},
		{name: "idle timeout zero", mutate: func(c *Config) { c.Server.IdleTimeout = 0 }, want: "idle_timeout"},
		{name: "max header zero", mutate: func(c *Config) { c.Server.MaxHeaderBytes = 0 }, want: "max_header_bytes"},
		{name: "max header too large", mutate: func(c *Config) { c.Server.MaxHeaderBytes = maxHeaderBytesLimit + 1 }, want: "max_header_bytes"},
		{name: "max body zero", mutate: func(c *Config) { c.Server.MaxBodyBytes = 0 }, want: "max_body_bytes"},
		{name: "max body too large", mutate: func(c *Config) { c.Server.MaxBodyBytes = maxBodyBytesLimit + 1 }, want: "max_body_bytes"},
		{name: "max concurrent zero", mutate: func(c *Config) { c.Server.MaxConcurrentRequests = 0 }, want: "max_concurrent_requests"},
		{name: "max connections zero", mutate: func(c *Config) { c.Server.MaxConnections = 0 }, want: "max_connections"},
		{name: "max connections negative", mutate: func(c *Config) { c.Server.MaxConnections = -1 }, want: "max_connections"},
		{name: "max connections too large", mutate: func(c *Config) { c.Server.MaxConnections = maxConnectionsLimit + 1 }, want: "max_connections"},
		{name: "invalid security mode", mutate: func(c *Config) { c.Security.Mode = "bogus" }, want: "security.mode"},
		{name: "tls token missing files", mutate: func(c *Config) {
			c.Security.Mode = "tls_token"
			c.Security.CertFile = ""
			c.Security.KeyFile = ""
			c.Security.CredentialsFile = ""
		}, want: "tls_token"},
		{name: "mtls missing ca", mutate: func(c *Config) {
			c.Security.Mode = "mtls"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CAFile = ""
		}, want: "mtls"},
		{name: "mtls missing credentials", mutate: func(c *Config) {
			c.Security.Mode = "mtls"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CAFile = "/certs/ca.crt"
			c.Security.CredentialsFile = ""
		}, want: "credentials_file"},
		{name: "local token missing credentials", mutate: func(c *Config) { c.Security.CredentialsFile = "" }, want: "local_token"},
		{name: "empty desktop id", mutate: func(c *Config) { c.Desktop.ID = "" }, want: "desktop.id"},
		{name: "queue zero", mutate: func(c *Config) { c.Execution.QueueCapacity = 0 }, want: "queue_capacity"},
		{name: "queue too large", mutate: func(c *Config) { c.Execution.QueueCapacity = maxQueueCapacity + 1 }, want: "queue_capacity"},
		{name: "command timeout zero", mutate: func(c *Config) { c.Execution.CommandTimeout = 0 }, want: "command_timeout"},
		{name: "max command timeout zero", mutate: func(c *Config) { c.Execution.MaxCommandTimeout = 0 }, want: "max_command_timeout"},
		{name: "max text zero", mutate: func(c *Config) { c.Execution.MaxTextBytes = 0 }, want: "max_text_bytes"},
		{name: "max text too large", mutate: func(c *Config) { c.Execution.MaxTextBytes = maxTextBytesLimit + 1 }, want: "max_text_bytes"},
		{name: "max batch zero", mutate: func(c *Config) { c.Execution.MaxBatchCommands = 0 }, want: "max_batch_commands"},
		{name: "lease zero", mutate: func(c *Config) { c.Execution.LeaseDuration = 0 }, want: "lease_duration"},
		{name: "outcome retention zero", mutate: func(c *Config) { c.Execution.OutcomeRetention = 0 }, want: "outcome_retention"},
		{name: "outcome capacity zero", mutate: func(c *Config) { c.Execution.OutcomeCapacity = 0 }, want: "outcome_capacity"},
		{name: "max scroll zero", mutate: func(c *Config) { c.Execution.MaxScrollMagnitude = 0 }, want: "max_scroll_magnitude"},
		{name: "max scroll too large", mutate: func(c *Config) { c.Execution.MaxScrollMagnitude = api.MaxScrollMagnitudeHardLimit + 1 }, want: "max_scroll_magnitude"},
		{name: "shutdown zero", mutate: func(c *Config) { c.Execution.ShutdownTimeout = 0 }, want: "shutdown_timeout"},
		{name: "cleanup zero", mutate: func(c *Config) { c.Execution.CleanupTimeout = 0 }, want: "cleanup_timeout"},
		{name: "command exceeds max", mutate: func(c *Config) { c.Execution.CommandTimeout = Duration(31 * time.Second) }, want: "max_command_timeout"},
		{name: "max command not below write", mutate: func(c *Config) { c.Execution.MaxCommandTimeout = Duration(45 * time.Second) }, want: "write_timeout"},
		{name: "write lacks read headroom", mutate: func(c *Config) { c.Server.ReadTimeout = Duration(20 * time.Second) }, want: "read_timeout"},
		{name: "write lacks release budget", mutate: func(c *Config) {
			c.Execution.CommandTimeout = Duration(20 * time.Second)
			c.Execution.MaxCommandTimeout = Duration(20 * time.Second)
			c.Execution.CleanupTimeout = Duration(9 * time.Second)
			c.Execution.ShutdownTimeout = Duration(10 * time.Second)
			c.Server.WriteTimeout = Duration(31 * time.Second)
		}, want: "lease release budget"},
		{name: "lease release budget overflow", mutate: func(c *Config) {
			c.Execution.CommandTimeout = Duration(1 << 62)
			c.Execution.MaxCommandTimeout = Duration(1 << 62)
			c.Execution.CleanupTimeout = Duration(1 << 62)
			c.Execution.ShutdownTimeout = Duration(1<<62 + 10)
			c.Execution.LeaseDuration = Duration(1<<62 + 20)
			c.Server.WriteTimeout = Duration(1<<62 + 2)
			c.Server.ReadTimeout = Duration(1)
		}, want: "exceeds the supported duration"},
		{name: "write timeout addition overflow", mutate: func(c *Config) {
			c.Server.ReadTimeout = Duration(1<<63 - 100)
			c.Server.WriteTimeout = Duration(1<<63 - 50)
		}, want: "write_timeout"},
		{name: "lease not above max", mutate: func(c *Config) { c.Execution.LeaseDuration = Duration(30 * time.Second) }, want: "lease_duration"},
		{name: "cleanup not below shutdown", mutate: func(c *Config) { c.Execution.ShutdownTimeout = Duration(5 * time.Second) }, want: "shutdown_timeout"},
		{name: "rate per client zero", mutate: func(c *Config) { c.RateLimit.PerClient = 0 }, want: "per_client"},
		{name: "rate burst zero", mutate: func(c *Config) { c.RateLimit.Burst = 0 }, want: "burst"},
		{name: "global rate zero", mutate: func(c *Config) { c.RateLimit.GlobalPerSecond = 0 }, want: "global_per_second"},
		{name: "global burst zero", mutate: func(c *Config) { c.RateLimit.GlobalBurst = 0 }, want: "global_burst"},
		{name: "pre-auth rate zero", mutate: func(c *Config) { c.RateLimit.PreAuthPerSecond = 0 }, want: "pre_auth_per_second"},
		{name: "pre-auth burst zero", mutate: func(c *Config) { c.RateLimit.PreAuthBurst = 0 }, want: "pre_auth_burst"},
		{name: "invalid logging level", mutate: func(c *Config) { c.Logging.Level = "verbose" }, want: "logging.level"},
		{name: "invalid logging format", mutate: func(c *Config) { c.Logging.Format = "xml" }, want: "logging.format"},
		{name: "remote without opt in", mutate: func(c *Config) {
			c.Server.Host = "192.168.1.10"
			c.Server.AllowRemote = false
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}, want: "allow_remote"},
		{name: "allow remote with local token", mutate: func(c *Config) { c.Server.AllowRemote = true }, want: "local_token"},
		{name: "remote with local token", mutate: func(c *Config) {
			c.Server.Host = "192.168.1.10"
			c.Server.AllowRemote = true
		}, want: "local_token"},
		{name: "wildcard ipv4 host", mutate: func(c *Config) {
			c.Server.Host = "0.0.0.0"
			c.Server.AllowRemote = true
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}, want: "wildcard"},
		{name: "wildcard ipv6 host", mutate: func(c *Config) {
			c.Server.Host = "::"
			c.Server.AllowRemote = true
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}, want: "wildcard"},
		{name: "remote hostname", mutate: func(c *Config) {
			c.Server.Host = "vdi.example.com"
			c.Server.AllowRemote = true
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}, want: "private numeric"},
		{name: "public remote address", mutate: func(c *Config) {
			c.Server.Host = "192.0.2.10"
			c.Server.AllowRemote = true
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}, want: "private address"},
		{name: "multicast remote address", mutate: func(c *Config) {
			c.Server.Host = "224.0.0.1"
			c.Server.AllowRemote = true
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}, want: "multicast"},
		{name: "link-local remote address", mutate: func(c *Config) {
			c.Server.Host = "169.254.1.1"
			c.Server.AllowRemote = true
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}, want: "link-local"},
		{name: "zone-bearing remote address", mutate: func(c *Config) {
			c.Server.Host = "fe80::1%eth0"
			c.Server.AllowRemote = true
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}, want: "zone"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			tt.mutate(&cfg)

			err := cfg.Validate()
			if err == nil {
				t.Fatal("Validate unexpectedly succeeded")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate error = %q, want substring %q", err, tt.want)
			}
		})
	}
}

func TestValidateAcceptsValidConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "local token", mutate: func(*Config) {}},
		{name: "localhost", mutate: func(c *Config) { c.Server.Host = "localhost" }},
		{name: "remote private ipv4 tls token", mutate: func(c *Config) {
			c.Server.Host = "192.168.1.10"
			c.Server.AllowRemote = true
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}},
		{name: "remote private ipv6 ula tls token", mutate: func(c *Config) {
			c.Server.Host = "fd00::1"
			c.Server.AllowRemote = true
			c.Security.Mode = "tls_token"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}},
		{name: "remote private ipv4 mapped mtls", mutate: func(c *Config) {
			c.Server.Host = "::ffff:10.0.0.1"
			c.Server.AllowRemote = true
			c.Security.Mode = "mtls"
			c.Security.CertFile = "/certs/server.crt"
			c.Security.KeyFile = "/certs/server.key"
			c.Security.CAFile = "/certs/ca.crt"
			c.Security.CredentialsFile = "/run/rbee/credentials"
		}},
		{name: "max connections lower boundary", mutate: func(c *Config) { c.Server.MaxConnections = 1 }},
		{name: "max connections upper boundary", mutate: func(c *Config) { c.Server.MaxConnections = 4096 }},
		{name: "port boundaries", mutate: func(c *Config) { c.Server.Port = 1 }},
		{name: "port upper boundary", mutate: func(c *Config) { c.Server.Port = 65535 }},
		{name: "logging debug text", mutate: func(c *Config) {
			c.Logging.Level = "debug"
			c.Logging.Format = "text"
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			tt.mutate(&cfg)
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}
