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

package config

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func makeConfigFIFO(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod fifo %s: %v", path, err)
	}
}

func runConfigLoadHelper(t *testing.T, path, mode string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestD07ConfigLoadSafetyHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"RBEE_D07_CONFIG_HELPER_PATH="+path,
		"RBEE_D07_CONFIG_HELPER_MODE="+mode,
	)
	output, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("config helper blocked on hostile material %s: %s", path, output)
	}
	if err != nil {
		t.Fatalf("config helper failed for %s: %v\n%s", path, err, output)
	}
	if !strings.Contains(string(output), "REJECTED") {
		t.Fatalf("config helper did not report rejection for %s: %s", path, output)
	}
	return string(output)
}

// TestD07ConfigLoadSafetyHelperProcess is invoked as a bounded child by
// runConfigLoadHelper so FIFO/device material cannot hang the test process.
func TestD07ConfigLoadSafetyHelperProcess(t *testing.T) {
	path := os.Getenv("RBEE_D07_CONFIG_HELPER_PATH")
	if path == "" {
		return
	}
	if os.Getenv("RBEE_D07_CONFIG_HELPER_MODE") == "replace" {
		original := configOpenFile
		configOpenFile = func(openPath string) (*os.File, error) {
			_ = os.Remove(openPath)
			if err := syscall.Mkfifo(openPath, 0o600); err != nil {
				return nil, err
			}
			_ = os.Chmod(openPath, 0o600)
			return original(openPath)
		}
	}
	_, err := Load(LoadOptions{Path: path, LookupEnv: noEnv})
	if err == nil {
		t.Fatalf("Load unexpectedly accepted %s", path)
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Load error for %s = %v, want regular-file rejection", path, err)
	}
	fmt.Println("REJECTED")
}

func TestD07ConfigLoadRejectsNonRegularMaterialWithBoundedSubprocess(t *testing.T) {
	dir := t.TempDir()

	t.Run("direct fifo", func(t *testing.T) {
		path := filepath.Join(dir, "config.fifo")
		makeConfigFIFO(t, path)
		runConfigLoadHelper(t, path, "")
	})

	t.Run("symlink to fifo", func(t *testing.T) {
		target := filepath.Join(dir, "fifo-target")
		makeConfigFIFO(t, target)
		link := filepath.Join(dir, "config-link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		runConfigLoadHelper(t, link, "")
	})

	t.Run("replacement before open with fifo", func(t *testing.T) {
		path := filepath.Join(dir, "config-replace.json")
		if err := os.WriteFile(path, []byte(validJSON("127.0.0.1", 3000, 10, "info")), 0o600); err != nil {
			t.Fatalf("write replacement target: %v", err)
		}
		runConfigLoadHelper(t, path, "replace")
	})

	t.Run("nonregular device and directory", func(t *testing.T) {
		for _, path := range []string{"/dev/null", dir} {
			if _, err := Load(LoadOptions{Path: path, LookupEnv: noEnv}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("Load(%s) error = %v, want not-a-regular-file rejection", path, err)
			}
		}
	})

	t.Run("empty oversized and unsafe write modes", func(t *testing.T) {
		empty := filepath.Join(dir, "empty.json")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatalf("write empty: %v", err)
		}
		if _, err := Load(LoadOptions{Path: empty, LookupEnv: noEnv}); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("empty config error = %v, want empty rejection", err)
		}

		oversized := filepath.Join(dir, "oversized.json")
		if err := os.WriteFile(oversized, []byte(strings.Repeat(" ", maxConfigFileBytes+1)), 0o600); err != nil {
			t.Fatalf("write oversized: %v", err)
		}
		if _, err := Load(LoadOptions{Path: oversized, LookupEnv: noEnv}); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("oversized config error = %v, want size rejection", err)
		}

		for _, mode := range []os.FileMode{0o620, 0o602, 0o664} {
			path := filepath.Join(dir, fmt.Sprintf("writable-%o.json", mode))
			if err := os.WriteFile(path, []byte(validJSON("127.0.0.1", 3000, 10, "info")), mode); err != nil {
				t.Fatalf("write %o config: %v", mode, err)
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatalf("chmod %o config: %v", mode, err)
			}
			if _, err := Load(LoadOptions{Path: path, LookupEnv: noEnv}); err == nil || !strings.Contains(err.Error(), "writable") {
				t.Fatalf("mode %o config error = %v, want writable-mode rejection", mode, err)
			}
		}
	})

	t.Run("trusted regular symlink and ordinary mode compatibility", func(t *testing.T) {
		target := filepath.Join(dir, "config.json")
		if err := os.WriteFile(target, []byte(validJSON("127.0.0.1", 3000, 10, "info")), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		if _, err := Load(LoadOptions{Path: target, LookupEnv: noEnv}); err != nil {
			t.Fatalf("0644 regular config rejected: %v", err)
		}
		link := filepath.Join(dir, "trusted-config-link.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := Load(LoadOptions{Path: link, LookupEnv: noEnv}); err != nil {
			t.Fatalf("trusted regular symlink config rejected: %v", err)
		}
	})
}

func TestD07ConfigLoadRejectsGrowthAfterStat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "growing.json")
	payload := validJSON("127.0.0.1", 3000, 10, "info")
	if len(payload) > maxConfigFileBytes {
		t.Fatalf("fixture JSON length %d exceeds %d", len(payload), maxConfigFileBytes)
	}
	data := []byte(payload + strings.Repeat(" ", maxConfigFileBytes-len(payload)))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write max-size config: %v", err)
	}
	original := configAfterStatHook
	t.Cleanup(func() { configAfterStatHook = original })
	configAfterStatHook = func() {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Errorf("append config after stat: %v", err)
			return
		}
		defer file.Close()
		_, _ = file.WriteString("\n")
	}
	if _, err := Load(LoadOptions{Path: path, LookupEnv: noEnv}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("growth-after-stat error = %v, want size rejection", err)
	}
}
