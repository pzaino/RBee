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
	"net"
	"strconv"
	"strings"

	"github.com/pzaino/RBee/internal/config"
)

type cliOptions struct {
	configPath *string
	host       *string
	port       *string
	sslMode    *string
	certFile   *string
	keyFile    *string
	rateLimit  *string
}

func newCLIOptions(fs *flag.FlagSet) *cliOptions {
	return &cliOptions{
		configPath: fs.String("config", "", "path to the JSON configuration file"),
		host:       fs.String("host", "", "host to listen on (overrides config)"),
		port:       fs.String("port", "", "port to listen on (overrides config)"),
		sslMode:    fs.String("sslmode", "", "security mode: enable, disable, tls_token, mtls or local_token"),
		certFile:   fs.String("certfile", "", "TLS certificate file (overrides config)"),
		keyFile:    fs.String("keyfile", "", "TLS key file (overrides config)"),
		rateLimit:  fs.String("ratelimit", "", "per-client rate and burst as RATE,BURST"),
	}
}

func (o *cliOptions) loadOptions(fs *flag.FlagSet) (config.LoadOptions, error) {
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		set[f.Name] = true
	})

	var overrides config.Overrides

	if set["host"] {
		overrides.ServerHost = o.host
	}
	if set["port"] {
		port, err := strconv.Atoi(strings.TrimSpace(*o.port))
		if err != nil {
			return config.LoadOptions{}, fmt.Errorf("invalid -port %q: %w", *o.port, err)
		}
		overrides.ServerPort = &port
	}
	if set["sslmode"] {
		mode, err := mapSSLMode(*o.sslMode)
		if err != nil {
			return config.LoadOptions{}, err
		}
		overrides.SecurityMode = &mode
	}
	if set["certfile"] {
		overrides.CertFile = o.certFile
	}
	if set["keyfile"] {
		overrides.KeyFile = o.keyFile
	}
	if set["ratelimit"] {
		perClient, burst, err := parseRateLimit(*o.rateLimit)
		if err != nil {
			return config.LoadOptions{}, err
		}
		overrides.RateLimitPerClient = &perClient
		overrides.RateLimitBurst = &burst
	}

	return config.LoadOptions{
		Path:      *o.configPath,
		Overrides: overrides,
	}, nil
}

func mapSSLMode(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "enable", "tls_token":
		return "tls_token", nil
	case "disable", "local_token":
		return "local_token", nil
	case "mtls":
		return "mtls", nil
	default:
		return "", fmt.Errorf("unsupported -sslmode %q (use enable, disable, tls_token, mtls or local_token)", value)
	}
}

func parseRateLimit(value string) (int, int, error) {
	parts := strings.Split(value, ",")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid -ratelimit %q: expected RATE,BURST", value)
	}

	perClient, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid -ratelimit rate %q: %w", parts[0], err)
	}
	burst, err := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid -ratelimit burst %q: %w", parts[1], err)
	}
	if perClient <= 0 || burst <= 0 {
		return 0, 0, fmt.Errorf("invalid -ratelimit %q: rate and burst must be positive", value)
	}
	return perClient, burst, nil
}

func listenAddress(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func startupPolicyError(cfg config.Config) error {
	if cfg.Server.AllowRemote {
		return fmt.Errorf("remote access is not enabled in this build; keep server.allow_remote false")
	}
	if cfg.Security.Mode == "mtls" {
		return fmt.Errorf("security mode mtls is not implemented yet")
	}
	return nil
}
