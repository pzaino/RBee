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
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func makeFIFO(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod fifo: %v", err)
	}
}

func runSecretHelper(t *testing.T, mode, path string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSecretFileHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"RBEE_D04_SECRET_HELPER_PATH="+path,
		"RBEE_D04_SECRET_HELPER_MODE="+mode,
	)
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("helper %s mode %s timed out (blocked on hostile filesystem target): %s", path, mode, out)
	}
	if err != nil {
		t.Fatalf("helper %s mode %s failed: %v\n%s", path, mode, err, out)
	}
	if !strings.Contains(string(out), "REJECTED") {
		t.Fatalf("helper %s mode %s did not report rejection: %s", path, mode, out)
	}
	return string(out)
}

// TestSecretFileHelperProcess is invoked as a bounded child by runSecretHelper.
func TestSecretFileHelperProcess(t *testing.T) {
	path := os.Getenv("RBEE_D04_SECRET_HELPER_PATH")
	if path == "" {
		return
	}
	mode := os.Getenv("RBEE_D04_SECRET_HELPER_MODE")
	if mode == "replace" {
		original := openSecretFile
		openSecretFile = func(openPath string) (*os.File, error) {
			_ = os.Remove(openPath)
			if err := syscall.Mkfifo(openPath, 0o600); err != nil {
				return nil, err
			}
			_ = os.Chmod(openPath, 0o600)
			return original(openPath)
		}
	}
	_, err := LoadTokenAuthenticator(path)
	if err == nil {
		fmt.Println("ACCEPTED")
		t.Fatal("hostile secret file was accepted")
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("unexpected rejection error: %v", err)
	}
	fmt.Println("REJECTED")
}

func TestSecretFileRejectsFIFOWithBoundedSubprocess(t *testing.T) {
	t.Run("direct fifo", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "credentials.fifo")
		makeFIFO(t, path)
		runSecretHelper(t, "direct", path)
	})
	t.Run("symlink to fifo", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.fifo")
		link := filepath.Join(dir, "credentials-link")
		makeFIFO(t, target)
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		runSecretHelper(t, "direct", link)
	})
}

func TestSecretFileDescriptorValidationAfterPreStatReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(path, []byte(credentialJSON("engine-1", hashToken(testToken))), 0o600); err != nil {
		t.Fatalf("write credentials: %v", err)
	}
	if err := requireCredentialsFile(path); err != nil {
		t.Fatalf("pre-stat should see a regular file: %v", err)
	}
	runSecretHelper(t, "replace", path)
}

func TestSecretFileRejectsNonRegularEmptyOverlargeAndPermissions(t *testing.T) {
	dir := t.TempDir()

	if _, err := readSecretFile(dir, "credentials", true); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory error = %v, want non-regular rejection", err)
	}

	socketDir, err := os.MkdirTemp("/tmp", "rbee-d04-sock-")
	if err != nil {
		t.Fatalf("short socket temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socketPath := filepath.Join(socketDir, "s")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("unix listener: %v", err)
	}
	defer listener.Close()
	if _, err := readSecretFile(socketPath, "credentials", true); err == nil {
		t.Fatal("unix socket was accepted as a secret file")
	}

	if _, err := readSecretFile("/dev/null", "certificate", false); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("/dev/null error = %v, want non-regular rejection", err)
	}

	dangling := filepath.Join(dir, "dangling.json")
	if err := os.Symlink(filepath.Join(dir, "missing-target"), dangling); err != nil {
		t.Fatalf("dangling symlink: %v", err)
	}
	if _, err := readSecretFile(dangling, "credentials", true); err == nil {
		t.Fatal("dangling symlink was accepted")
	}

	empty := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	if _, err := readSecretFile(empty, "credentials", true); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty file error = %v, want empty rejection", err)
	}

	overlarge := filepath.Join(dir, "overlarge.json")
	if err := os.WriteFile(overlarge, nil, 0o600); err != nil {
		t.Fatalf("write overlarge: %v", err)
	}
	if err := os.Truncate(overlarge, maxCredentialsFileBytes+1); err != nil {
		t.Fatalf("truncate overlarge: %v", err)
	}
	if _, err := LoadTokenAuthenticator(overlarge); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("overlarge credentials error = %v, want size rejection", err)
	}
	publicCert := filepath.Join(dir, "public.crt")
	if err := os.WriteFile(publicCert, []byte("certificate bytes"), 0o644); err != nil {
		t.Fatalf("write public cert: %v", err)
	}
	if _, err := readSecretFile(publicCert, "certificate", false); err != nil {
		t.Fatalf("public certificate mode rejected: %v", err)
	}
	if err := os.Chmod(publicCert, 0o640); err != nil {
		t.Fatalf("chmod public cert: %v", err)
	}
	if _, err := readSecretFile(publicCert, "private key", true); err == nil || !strings.Contains(err.Error(), "accessible") {
		t.Fatalf("group-readable private file error = %v, want permission rejection", err)
	}
}

func TestSecretFileTrustedRegularSymlinkWorks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(target, []byte(credentialJSON("engine-1", hashToken(testToken))), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(dir, "credentials-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := LoadTokenAuthenticator(link); err != nil {
		t.Fatalf("trusted regular symlink rejected: %v", err)
	}
}

func TestSecretFileGrowAfterStatIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grow.txt")
	if err := os.WriteFile(path, []byte("1234"), 0o644); err != nil {
		t.Fatalf("write grow file: %v", err)
	}
	original := secretAfterStatHook
	t.Cleanup(func() { secretAfterStatHook = original })
	secretAfterStatHook = func() {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Errorf("grow file: %v", err)
			return
		}
		defer file.Close()
		_, _ = file.WriteString("0123456789")
	}
	if _, err := readSecretFileLimited(path, "test", false, 8); err == nil || !strings.Contains(err.Error(), "exceeds 8 bytes") {
		t.Fatalf("grow-after-stat error = %v, want bounded read rejection", err)
	}
}
