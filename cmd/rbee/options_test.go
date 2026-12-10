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
	"io"
	"strings"
	"testing"

	"github.com/pzaino/RBee/internal/config"
)

func parseTestCLI(t *testing.T, args ...string) (config.LoadOptions, error) {
	t.Helper()

	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	options := newCLIOptions(fs)
	if err := fs.Parse(args); err != nil {
		return config.LoadOptions{}, err
	}
	return options.loadOptions(fs)
}

func TestMapSSLMode(t *testing.T) {
	tests := []struct {
		value string
		want  string
		ok    bool
	}{
		{value: "enable", want: "tls_token", ok: true},
		{value: "ENABLE", want: "tls_token", ok: true},
		{value: " tls_token ", want: "tls_token", ok: true},
		{value: "disable", want: "local_token", ok: true},
		{value: "local_token", want: "local_token", ok: true},
		{value: "mtls", want: "mtls", ok: true},
		{value: "bogus", ok: false},
		{value: "", ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			got, err := mapSSLMode(tt.value)
			if tt.ok {
				if err != nil {
					t.Fatalf("mapSSLMode(%q): %v", tt.value, err)
				}
				if got != tt.want {
					t.Fatalf("mapSSLMode(%q) = %q, want %q", tt.value, got, tt.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("mapSSLMode(%q) unexpectedly succeeded", tt.value)
			}
		})
	}
}

func TestParseRateLimit(t *testing.T) {
	tests := []struct {
		value     string
		perClient int
		burst     int
		ok        bool
	}{
		{value: "10,10", perClient: 10, burst: 10, ok: true},
		{value: " 20 , 30 ", perClient: 20, burst: 30, ok: true},
		{value: "10", ok: false},
		{value: "10,10,10", ok: false},
		{value: "abc,10", ok: false},
		{value: "10,abc", ok: false},
		{value: "0,10", ok: false},
		{value: "10,0", ok: false},
		{value: "-1,10", ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			perClient, burst, err := parseRateLimit(tt.value)
			if !tt.ok {
				if err == nil {
					t.Fatalf("parseRateLimit(%q) unexpectedly succeeded", tt.value)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRateLimit(%q): %v", tt.value, err)
			}
			if perClient != tt.perClient || burst != tt.burst {
				t.Fatalf("parseRateLimit(%q) = %d,%d; want %d,%d", tt.value, perClient, burst, tt.perClient, tt.burst)
			}
		})
	}
}

func TestListenAddress(t *testing.T) {
	tests := []struct {
		host string
		port int
		want string
	}{
		{host: "127.0.0.1", port: 3000, want: "127.0.0.1:3000"},
		{host: "::1", port: 3000, want: "[::1]:3000"},
		{host: "localhost", port: 4000, want: "localhost:4000"},
	}

	for _, tt := range tests {
		if got := listenAddress(tt.host, tt.port); got != tt.want {
			t.Fatalf("listenAddress(%q, %d) = %q, want %q", tt.host, tt.port, got, tt.want)
		}
	}
}

func TestStartupPolicyError(t *testing.T) {
	cfg := config.Default()
	if err := startupPolicyError(cfg); err != nil {
		t.Fatalf("default policy error = %v", err)
	}

	remote := cfg
	remote.Server.AllowRemote = true
	if err := startupPolicyError(remote); err == nil {
		t.Fatal("remote access unexpectedly allowed")
	}

	mtls := cfg
	mtls.Security.Mode = "mtls"
	if err := startupPolicyError(mtls); err != nil {
		t.Fatalf("mtls policy error = %v, want nil", err)
	}
}

func TestCLIOptions(t *testing.T) {
	t.Run("no flags", func(t *testing.T) {
		options, err := parseTestCLI(t)
		if err != nil {
			t.Fatalf("loadOptions: %v", err)
		}
		if options.Path != "" {
			t.Fatalf("config path = %q", options.Path)
		}
		if options.Overrides.ServerHost != nil || options.Overrides.ServerPort != nil ||
			options.Overrides.SecurityMode != nil || options.Overrides.CertFile != nil ||
			options.Overrides.KeyFile != nil || options.Overrides.RateLimitPerClient != nil ||
			options.Overrides.RateLimitBurst != nil {
			t.Fatalf("unexpected overrides: %#v", options.Overrides)
		}
	})

	t.Run("all flags", func(t *testing.T) {
		options, err := parseTestCLI(t,
			"-config", "/tmp/rbee.json",
			"-host", "127.0.0.2",
			"-port", "4000",
			"-sslmode", "disable",
			"-certfile", "/certs/server.crt",
			"-keyfile", "/certs/server.key",
			"-ratelimit", "20,30",
		)
		if err != nil {
			t.Fatalf("loadOptions: %v", err)
		}
		if options.Path != "/tmp/rbee.json" {
			t.Fatalf("config path = %q", options.Path)
		}
		if options.Overrides.ServerHost == nil || *options.Overrides.ServerHost != "127.0.0.2" {
			t.Fatalf("host override = %#v", options.Overrides.ServerHost)
		}
		if options.Overrides.ServerPort == nil || *options.Overrides.ServerPort != 4000 {
			t.Fatalf("port override = %#v", options.Overrides.ServerPort)
		}
		if options.Overrides.SecurityMode == nil || *options.Overrides.SecurityMode != "local_token" {
			t.Fatalf("security override = %#v", options.Overrides.SecurityMode)
		}
		if options.Overrides.CertFile == nil || *options.Overrides.CertFile != "/certs/server.crt" {
			t.Fatalf("cert override = %#v", options.Overrides.CertFile)
		}
		if options.Overrides.KeyFile == nil || *options.Overrides.KeyFile != "/certs/server.key" {
			t.Fatalf("key override = %#v", options.Overrides.KeyFile)
		}
		if options.Overrides.RateLimitPerClient == nil || *options.Overrides.RateLimitPerClient != 20 {
			t.Fatalf("rate override = %#v", options.Overrides.RateLimitPerClient)
		}
		if options.Overrides.RateLimitBurst == nil || *options.Overrides.RateLimitBurst != 30 {
			t.Fatalf("burst override = %#v", options.Overrides.RateLimitBurst)
		}
	})

	t.Run("enable maps to tls_token", func(t *testing.T) {
		options, err := parseTestCLI(t, "-sslmode", "enable")
		if err != nil {
			t.Fatalf("loadOptions: %v", err)
		}
		if options.Overrides.SecurityMode == nil || *options.Overrides.SecurityMode != "tls_token" {
			t.Fatalf("security override = %#v", options.Overrides.SecurityMode)
		}
	})

	invalid := []struct {
		name string
		args []string
		want string
	}{
		{name: "port", args: []string{"-port", "abc"}, want: "-port"},
		{name: "sslmode", args: []string{"-sslmode", "bogus"}, want: "-sslmode"},
		{name: "ratelimit fields", args: []string{"-ratelimit", "10"}, want: "-ratelimit"},
		{name: "ratelimit extra", args: []string{"-ratelimit", "10,10,10"}, want: "-ratelimit"},
		{name: "ratelimit zero", args: []string{"-ratelimit", "0,10"}, want: "-ratelimit"},
	}

	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseTestCLI(t, tt.args...)
			if err == nil {
				t.Fatal("loadOptions unexpectedly succeeded")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}
