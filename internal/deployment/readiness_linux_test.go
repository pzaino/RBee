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

//go:build linux

package deployment

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestD06RProtectedMetricsTokenFIFOAndSymlinkToFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "token.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if err := os.Chmod(fifo, 0o600); err != nil {
		t.Fatalf("chmod fifo: %v", err)
	}
	link := filepath.Join(dir, "token-link")
	if err := os.Symlink(fifo, link); err != nil {
		t.Fatalf("symlink fifo: %v", err)
	}
	deviceLink := filepath.Join(dir, "token-device")
	if err := os.Symlink("/dev/null", deviceLink); err != nil {
		t.Fatalf("symlink device: %v", err)
	}
	optsFor := func(path string) ReadinessOptions {
		return ReadinessOptions{
			BaseURL:          "http://127.0.0.1:1",
			MetricsURL:       "http://127.0.0.1:1/metrics",
			MetricsTokenFile: path,
			Timeout:          time.Second,
			Interval:         time.Millisecond,
			RequestTimeout:   100 * time.Millisecond,
		}
	}
	for name, path := range map[string]string{"fifo": fifo, "symlink-to-fifo": link, "symlink-to-device": deviceLink} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			result := WaitReady(optsFor(path))
			elapsed := time.Since(start)
			if result.Status != "error" || result.ExitCode != ExitError {
				t.Fatalf("result = %+v, want setup error", result)
			}
			if elapsed > 500*time.Millisecond {
				t.Fatalf("hostile token target blocked for %s", elapsed)
			}
		})
	}
}
