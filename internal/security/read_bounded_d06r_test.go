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

package security

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestD06RReadBoundedRegularFileReplacementAndGrowth(t *testing.T) {
	t.Run("replacement before open with FIFO rejected nonblocking", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "token")
		if err := os.WriteFile(path, []byte("valid-token"), 0o600); err != nil {
			t.Fatalf("write token: %v", err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestD06RReadBoundedHelperProcess$", "-test.count=1")
		cmd.Env = append(os.Environ(), "RBEE_D06R_HELPER_PATH="+path, "RBEE_D06R_HELPER_MODE=replace-fifo")
		ctxDone := make(chan struct{})
		var output []byte
		var err error
		go func() {
			output, err = cmd.CombinedOutput()
			close(ctxDone)
		}()
		select {
		case <-ctxDone:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("bounded helper blocked on hostile FIFO replacement")
		}
		if err != nil {
			t.Fatalf("helper failed: %v\n%s", err, output)
		}
		if !strings.Contains(string(output), "REJECTED") {
			t.Fatalf("helper did not report rejection: %s", output)
		}
	})

	t.Run("growth after fstat rejected by bounded read", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(path, []byte("1234"), 0o600); err != nil {
			t.Fatalf("write token: %v", err)
		}
		original := secretAfterStatHook
		t.Cleanup(func() { secretAfterStatHook = original })
		secretAfterStatHook = func() {
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Errorf("grow token: %v", err)
				return
			}
			defer file.Close()
			_, _ = file.WriteString("56789")
		}
		if _, err := ReadBoundedRegularFile(path, "metrics token file", true, 8); err == nil || !strings.Contains(err.Error(), "exceeds 8 bytes") {
			t.Fatalf("growth error = %v, want bounded rejection", err)
		}
	})

	t.Run("valid protected file bounded", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(path, []byte("abc123"), 0o600); err != nil {
			t.Fatalf("write token: %v", err)
		}
		data, err := ReadBoundedRegularFile(path, "metrics token file", true, 4096)
		if err != nil || string(data) != "abc123" {
			t.Fatalf("valid read = %q, %v", data, err)
		}
	})
}

func TestD06RReadBoundedHelperProcess(t *testing.T) {
	path := os.Getenv("RBEE_D06R_HELPER_PATH")
	if path == "" {
		return
	}
	original := openSecretFile
	t.Cleanup(func() { openSecretFile = original })
	openSecretFile = func(openPath string) (*os.File, error) {
		_ = os.Remove(openPath)
		if err := syscall.Mkfifo(openPath, 0o600); err != nil {
			return nil, err
		}
		_ = os.Chmod(openPath, 0o600)
		return original(openPath)
	}
	if _, err := ReadBoundedRegularFile(path, "metrics token file", true, 4096); err == nil {
		t.Fatal("FIFO replacement was accepted")
	} else if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("unexpected error: %v", err)
	}
	fmt.Println("REJECTED")
}
