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

package deployment

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCanonicalDisplayAndSocketMapping(t *testing.T) {
	valid := map[string]int{":0": 0, ":1": 1, ":99": 99, ":65535": 65535}
	for display, wantNumber := range valid {
		canonical, err := CanonicalDisplay(display)
		if err != nil || canonical != display {
			t.Fatalf("CanonicalDisplay(%q) = %q, %v", display, canonical, err)
		}
		number, err := DisplayNumber(display)
		if err != nil || number != wantNumber {
			t.Fatalf("DisplayNumber(%q) = %d, %v; want %d", display, number, err, wantNumber)
		}
		socket, err := DisplaySocketPath(display)
		if err != nil || socket != "/tmp/.X11-unix/X"+display[1:] {
			t.Fatalf("DisplaySocketPath(%q) = %q, %v", display, socket, err)
		}
	}
	invalid := []string{"", " ", "localhost:99", "127.0.0.1:99", ":99.0", ":099", ":00", ":abc", ":65536", ":-1", ":+1", " :99"}
	for _, display := range invalid {
		if got, err := CanonicalDisplay(display); err == nil {
			t.Fatalf("CanonicalDisplay(%q) accepted as %q, want rejection", display, got)
		}
	}
}

func TestValidateLockDirectoryRequiresOwnerOnlyRealDirectory(t *testing.T) {
	base := t.TempDir()
	valid := filepath.Join(base, "locks")
	if err := os.Mkdir(valid, 0o700); err != nil {
		t.Fatalf("mkdir locks: %v", err)
	}
	if err := os.Chmod(valid, 0o700); err != nil {
		t.Fatalf("chmod locks: %v", err)
	}
	resolved, err := ValidateLockDirectory(valid)
	if err != nil || resolved != valid {
		t.Fatalf("ValidateLockDirectory(valid) = %q, %v", resolved, err)
	}

	tooOpen := filepath.Join(base, "too-open")
	if err := os.Mkdir(tooOpen, 0o755); err != nil {
		t.Fatalf("mkdir too open: %v", err)
	}
	if err := os.Chmod(tooOpen, 0o755); err != nil {
		t.Fatalf("chmod too open: %v", err)
	}
	if _, err := ValidateLockDirectory(tooOpen); err == nil {
		t.Fatal("group/other-accessible lock directory was accepted")
	}

	link := filepath.Join(base, "link")
	if err := os.Symlink(valid, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := ValidateLockDirectory(link); err == nil {
		t.Fatal("symlink lock directory was accepted")
	}

	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := ValidateLockDirectory(file); err == nil {
		t.Fatal("regular file accepted as lock directory")
	}
	if _, err := ValidateLockDirectory(filepath.Join(base, "missing")); err == nil {
		t.Fatal("missing lock directory was accepted")
	}
}

func TestPrepareLaunchRejectsDisplayAliasesAndMismatch(t *testing.T) {
	for _, env := range []string{"", "localhost:9", ":09", ":9.0", ":abc"} {
		_, err := PrepareLaunch(LaunchOptions{DisplayEnv: env, Binary: "/bin/true", Config: "/dev/null", LockDir: t.TempDir(), XAuthority: "/dev/null"})
		if err == nil {
			t.Fatalf("PrepareLaunch accepted display env %q", env)
		}
	}
	_, err := PrepareLaunch(LaunchOptions{
		DisplayEnv:  ":9",
		DisplayFlag: ":10",
		Binary:      "/bin/true",
		Config:      "/dev/null",
		LockDir:     t.TempDir(),
		XAuthority:  "/dev/null",
	})
	if err == nil {
		t.Fatal("PrepareLaunch accepted mismatched canonical display flag")
	}
}
