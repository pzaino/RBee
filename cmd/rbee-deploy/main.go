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
	"os"
	"time"

	"github.com/pzaino/RBee/internal/deployment"
)

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage:")
	fmt.Fprintln(w, "  rbee-deploy launch -binary PATH -config PATH -lock-dir PATH [-display :N]")
	fmt.Fprintln(w, "  rbee-deploy wait-ready -url URL [options]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "launch acquires the protected canonical per-display flock and execs RBee with -config.")
	fmt.Fprintln(w, "wait-ready performs bounded /healthz and /readyz polling; optional -metrics-url with -metrics-token-file")
	fmt.Fprintln(w, "queries authenticated metrics only to distinguish faulted/draining states. No token is accepted in argv.")
}

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(int(deployment.ExitError))
	}
	switch os.Args[1] {
	case "launch":
		os.Exit(runLaunch(os.Args[2:]))
	case "wait-ready":
		os.Exit(runWaitReady(os.Args[2:]))
	case "-h", "--help", "help":
		usage(os.Stdout)
		os.Exit(0)
	default:
		fmt.Fprintln(os.Stderr, "unknown subcommand")
		usage(os.Stderr)
		os.Exit(int(deployment.ExitError))
	}
}

func runLaunch(args []string) int {
	fs := flag.NewFlagSet("launch", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	binary := fs.String("binary", "", "path to the RBee executable")
	configPath := fs.String("config", "", "path to the non-secret RBee configuration file")
	lockDir := fs.String("lock-dir", "", "protected owner-only directory for per-display lock files")
	displayFlag := fs.String("display", "", "optional canonical :N that must match DISPLAY exactly")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "invalid launch arguments")
		return int(deployment.ExitError)
	}
	opts := deployment.LaunchOptions{
		Binary:      *binary,
		Config:      *configPath,
		LockDir:     *lockDir,
		DisplayEnv:  os.Getenv("DISPLAY"),
		DisplayFlag: *displayFlag,
		XAuthority:  os.Getenv("XAUTHORITY"),
	}
	if err := deployment.Launch(opts); err != nil {
		fmt.Fprintf(os.Stderr, "launch failed: %v\n", err)
		return int(deployment.ExitError)
	}
	return 0
}

func runWaitReady(args []string) int {
	fs := flag.NewFlagSet("wait-ready", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	baseURL := fs.String("url", "", "loopback management base URL")
	metricsURL := fs.String("metrics-url", "", "optional authenticated /metrics URL for faulted/draining classification")
	metricsTokenFile := fs.String("metrics-token-file", "", "optional protected file containing the metrics bearer token")
	caFile := fs.String("ca", "", "optional TLS CA file for verified server trust")
	certFile := fs.String("cert", "", "optional TLS client certificate for mTLS health checks")
	keyFile := fs.String("key", "", "optional TLS client private key for mTLS health checks")
	timeout := fs.Duration("timeout", 10*time.Second, "total monotonic polling deadline")
	interval := fs.Duration("interval", 200*time.Millisecond, "bounded poll interval")
	requestTimeout := fs.Duration("request-timeout", 2*time.Second, "per-request HTTP timeout")
	pid := fs.Int("pid", 0, "optional process PID used only for liveness detection")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "invalid wait-ready arguments")
		return int(deployment.ExitError)
	}
	result := deployment.WaitReady(deployment.ReadinessOptions{
		BaseURL:          *baseURL,
		MetricsURL:       *metricsURL,
		MetricsTokenFile: *metricsTokenFile,
		CAFile:           *caFile,
		CertFile:         *certFile,
		KeyFile:          *keyFile,
		Timeout:          *timeout,
		Interval:         *interval,
		RequestTimeout:   *requestTimeout,
		PID:              *pid,
	})
	fmt.Println(result.String())
	return int(result.ExitCode)
}
