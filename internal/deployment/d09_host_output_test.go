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
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func hostTools(t *testing.T) {
	t.Helper()
	_ = requireBuildGo(t)
	for _, tool := range []string{"ln", "sha256sum", "file"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s required: %v", tool, err)
		}
	}
}

func realToolPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s required: %v", name, err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		t.Fatalf("resolve %s: %v", name, err)
	}
	return path
}

func writeHostFileBarrierShim(t *testing.T) (shimDir, ready, fifo string) {
	t.Helper()
	realFile := realToolPath(t, "file")
	shimDir = t.TempDir()
	barrier := newFixtureBarrier(t)
	ready = barrier.ready
	fifo = barrier.fifo
	marker := filepath.Join(t.TempDir(), "blocked-once")
	script := fmt.Sprintf(`#!/usr/bin/env bash
if [ "${FAKE_HOST_BARRIER:-0}" = "1" ] && [ ! -e %q ]; then
  : > %q
  : > %q
  IFS= read -r _ < %q || true
fi
exec %q "$@"
`, marker, marker, ready, fifo, realFile)
	writeFixtureFile(t, filepath.Join(shimDir, "file"), script, 0o755)
	return shimDir, ready, fifo
}

func TestD09HostOutputOwnershipAndAtomicPublication(t *testing.T) {
	hostTools(t)
	fixture := newSnapshotFixture(t)

	t.Run("existing empty owner-only output directory contract and private modes", func(t *testing.T) {
		parent := t.TempDir()
		outDir := filepath.Join(parent, "empty-output")
		if err := os.Mkdir(outDir, 0o700); err != nil {
			t.Fatalf("mkdir empty output: %v", err)
		}
		output, err := runFixtureBuild(t, fixture, outDir, nil)
		if err != nil {
			t.Fatalf("host build into existing empty owner-only output failed: %v\n%s", err, output)
		}
		if got := manifestField(t, filepath.Join(outDir, "build-manifest.txt"), "schema_version"); got != "3" {
			t.Fatalf("host build manifest schema_version = %q, want 3", got)
		}
		assertPrivateTree(t, outDir)
		if marker, statErr := os.Lstat(filepath.Join(outDir, ".rbee-output-owner")); statErr != nil || marker.Mode().Perm() != 0o600 {
			t.Fatalf("host ownership marker missing or wrong mode: %v, %v", marker, statErr)
		}
		check := exec.Command("sha256sum", "-c", "SHA256SUMS")
		check.Dir = outDir
		if checkOut, checkErr := check.CombinedOutput(); checkErr != nil {
			t.Fatalf("host SHA256SUMS check failed: %v\n%s", checkErr, checkOut)
		}
		if _, err := os.Stat(filepath.Join(outDir, "rbee")); err != nil {
			t.Fatalf("host binary missing: %v", err)
		}
	})

	t.Run("existing empty non-private directory and invalid parents reject before build", func(t *testing.T) {
		outDir := filepath.Join(t.TempDir(), "open-empty")
		if err := os.Mkdir(outDir, 0o755); err != nil {
			t.Fatalf("mkdir open empty: %v", err)
		}
		output, err := runFixtureBuild(t, fixture, outDir, nil)
		if err == nil || !strings.Contains(output, "owner-only") {
			t.Fatalf("non-private empty output result = %v\n%s", err, output)
		}
		if entries, readErr := os.ReadDir(outDir); readErr != nil || len(entries) != 0 {
			t.Fatalf("rejected non-private output was modified: %v, %v", entries, readErr)
		}

		parent := t.TempDir()
		realParent := filepath.Join(parent, "real-parent")
		if err := os.Mkdir(realParent, 0o700); err != nil {
			t.Fatalf("mkdir real parent: %v", err)
		}
		linkParent := filepath.Join(parent, "linked-parent")
		if err := os.Symlink(realParent, linkParent); err != nil {
			t.Fatalf("symlink parent: %v", err)
		}
		output, err = runFixtureBuild(t, fixture, filepath.Join(linkParent, "out"), nil)
		if err == nil || !strings.Contains(output, "must not be a symlink") {
			t.Fatalf("symlink parent result = %v\n%s", err, output)
		}
	})

	t.Run("manifest publication failure leaves FAILED and no partial success receipt", func(t *testing.T) {
		realLn, err := exec.LookPath("ln")
		if err != nil {
			t.Skipf("ln required: %v", err)
		}
		realLn, err = filepath.Abs(realLn)
		if err != nil {
			t.Fatalf("resolve ln: %v", err)
		}
		shimDir := t.TempDir()
		shim := fmt.Sprintf(`#!/usr/bin/env bash
dest="${!#:-}"
if [[ "$dest" == *build-manifest.txt ]]; then
  echo "simulated host manifest publication failure" >&2
  exit 1
fi
exec %q "$@"
`, realLn)
		writeFixtureFile(t, filepath.Join(shimDir, "ln"), shim, 0o755)
		outDir := filepath.Join(t.TempDir(), "publish-fail-out")
		output, err := runFixtureBuild(t, fixture, outDir, nil, "PATH="+shimDir+":"+os.Getenv("PATH"))
		if err == nil {
			t.Fatalf("host build with failing manifest publication unexpectedly succeeded:\n%s", output)
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "build-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("failed host publication left a success manifest: %v", statErr)
		}
		for _, artifact := range []string{"rbee", "rbee-deploy", "build-info.txt", "source-manifest.txt", "SHA256SUMS"} {
			if _, statErr := os.Stat(filepath.Join(outDir, artifact)); !os.IsNotExist(statErr) {
				t.Fatalf("failed host publication left partial artifact %s: %v", artifact, statErr)
			}
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "FAILED")); statErr != nil {
			t.Fatalf("failed host publication missing FAILED marker: %v", statErr)
		}
		assertPrivateTree(t, outDir)
		failed := readFileRequired(t, filepath.Join(outDir, "FAILED"))
		if !strings.Contains(failed, "invocation_id=") || !strings.Contains(failed, "failed") {
			t.Fatalf("unexpected FAILED marker content: %q", failed)
		}
	})

	t.Run("checksum finalization failure occurs before output claim", func(t *testing.T) {
		realSha, err := exec.LookPath("sha256sum")
		if err != nil {
			t.Skipf("sha256sum required: %v", err)
		}
		realSha, err = filepath.Abs(realSha)
		if err != nil {
			t.Fatalf("resolve sha256sum: %v", err)
		}
		shimDir := t.TempDir()
		shim := fmt.Sprintf(`#!/usr/bin/env bash
for arg in "$@"; do
  if [ "$arg" = "-c" ]; then
    echo "simulated checksum finalization failure" >&2
    exit 1
  fi
done
exec %q "$@"
`, realSha)
		writeFixtureFile(t, filepath.Join(shimDir, "sha256sum"), shim, 0o755)
		outDir := filepath.Join(t.TempDir(), "hash-fail-out")
		output, err := runFixtureBuild(t, fixture, outDir, nil, "PATH="+shimDir+":"+os.Getenv("PATH"))
		if err == nil || !strings.Contains(output, "generated artifact checksum verification failed") {
			t.Fatalf("checksum failure result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("checksum failure claimed/created output directory: %v", statErr)
		}
	})

	t.Run("late output path appearance is not clobbered", func(t *testing.T) {
		realFile := realToolPath(t, "file")
		shimDir := t.TempDir()
		lateMarker := filepath.Join(t.TempDir(), "created-once")
		outDir := filepath.Join(t.TempDir(), "late-host-out")
		script := fmt.Sprintf(`#!/usr/bin/env bash
if [ ! -e %q ]; then
  : > %q
  mkdir -m 700 -- %q
  printf 'late-host-sentinel\n' > %q/keep.txt
  chmod 600 -- %q/keep.txt
fi
exec %q "$@"
`, lateMarker, lateMarker, outDir, outDir, outDir, realFile)
		writeFixtureFile(t, filepath.Join(shimDir, "file"), script, 0o755)
		output, err := runFixtureBuild(t, fixture, outDir, nil, "PATH="+shimDir+":"+os.Getenv("PATH"))
		if err == nil || !strings.Contains(output, "must be empty") {
			t.Fatalf("late host path result = %v\n%s", err, output)
		}
		if got := readFileRequired(t, filepath.Join(outDir, "keep.txt")); got != "late-host-sentinel\n" {
			t.Fatalf("late host sentinel modified: %q", got)
		}
		if _, statErr := os.Stat(filepath.Join(outDir, ".rbee-output-owner")); !os.IsNotExist(statErr) {
			t.Fatalf("late host directory received ownership marker: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "FAILED")); !os.IsNotExist(statErr) {
			t.Fatalf("late host directory received FAILED marker: %v", statErr)
		}
	})

	t.Run("host and container overlapping outputs preserve the winner in both orders", func(t *testing.T) {
		for _, hostFirst := range []bool{true, false} {
			hostFirst := hostFirst
			label := "host blocked first then container wins"
			if !hostFirst {
				label = "container claims first then host refused"
			}
			t.Run(label, func(t *testing.T) {
				fixture := newSnapshotFixture(t)
				shimDir, ready, fifo := writeHostFileBarrierShim(t)
				outDir := filepath.Join(t.TempDir(), "overlap-out")
				containerEnv := newContainerBuildEnv(t)
				containerTag := uniqueContainerTestTag(t, "d09-overlap")
				if hostFirst {
					// Host is blocked during ELF inspection, before its output claim.
					cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build.sh"),
						"--expected-rev", fixture.rev, "--output", outDir)
					var hostOut bytes.Buffer
					cmd.Stdout = &hostOut
					cmd.Stderr = &hostOut
					cmd.Env = append(os.Environ(), "PATH="+shimDir+":"+os.Getenv("PATH"), "FAKE_HOST_BARRIER=1")
					if err := cmd.Start(); err != nil {
						t.Fatalf("start blocked host build: %v", err)
					}
					t.Cleanup(func() { _ = cmd.Process.Kill() })
					waitBarrierReady(t, ready)
					containerOut, containerErr := containerEnv.run(t, fixture, containerTag, outDir)
					if containerErr != nil {
						t.Fatalf("container build failed while host blocked: %v\n%s", containerErr, containerOut)
					}
					before := snapshotTreeForTest(t, outDir)
					releaseBarrier(t, fifo)
					err := waitContainerCommand(t, cmd, &hostOut, "blocked host build")
					if err == nil || !strings.Contains(hostOut.String(), "must be empty") {
						t.Fatalf("blocked host result = %v\n%s", err, hostOut.String())
					}
					assertSnapshotEqual(t, "container winner after blocked host", before, snapshotTreeForTest(t, outDir))
					if manifestField(t, filepath.Join(outDir, "container-manifest.txt"), "image_tag") != containerTag {
						t.Fatal("container winner manifest changed")
					}
				} else {
					// Container claims output before its build stage and blocks there.
					barrier := newFixtureBarrier(t)
					containerBlockEnv := cloneContainerBuildEnv(containerEnv, barrier.env("build_build")...)
					containerCmd, containerOut := startContainerBuildCommand(t, containerBlockEnv, fixture, containerTag, outDir)
					waitBarrierReady(t, barrier.ready)
					before := snapshotTreeForTest(t, outDir)
					hostOutput, hostErr := runFixtureBuild(t, fixture, outDir, nil)
					if hostErr == nil || !strings.Contains(hostOutput, "must be empty") {
						t.Fatalf("host build while container claimed output = %v\n%s", hostErr, hostOutput)
					}
					assertSnapshotEqual(t, "container claimed output after host refusal", before, snapshotTreeForTest(t, outDir))
					releaseBarrier(t, barrier.fifo)
					if err := waitContainerCommand(t, containerCmd, containerOut, "claimed container build"); err != nil {
						t.Fatalf("container winner failed: %v\n%s", err, containerOut.String())
					}
					if _, statErr := os.Stat(filepath.Join(outDir, "build-manifest.txt")); !os.IsNotExist(statErr) {
						t.Fatalf("refused host build left a manifest: %v", statErr)
					}
					if manifestField(t, filepath.Join(outDir, "container-manifest.txt"), "image_tag") != containerTag {
						t.Fatal("container winner manifest changed")
					}
				}
			})
		}
	})

	t.Run("two host builds sharing one path produce exactly one winner", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		shimDir, ready, fifo := writeHostFileBarrierShim(t)
		outDir := filepath.Join(t.TempDir(), "host-host-out")
		blockedOutDir := outDir
		cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build.sh"),
			"--expected-rev", fixture.rev, "--output", blockedOutDir)
		var blockedOut bytes.Buffer
		cmd.Stdout = &blockedOut
		cmd.Stderr = &blockedOut
		cmd.Env = append(os.Environ(), "PATH="+shimDir+":"+os.Getenv("PATH"), "FAKE_HOST_BARRIER=1")
		if err := cmd.Start(); err != nil {
			t.Fatalf("start blocked host build: %v", err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		waitBarrierReady(t, ready)

		winnerOut, winnerErr := runFixtureBuild(t, fixture, outDir, nil)
		if winnerErr != nil {
			t.Fatalf("winning host build failed: %v\n%s", winnerErr, winnerOut)
		}
		before := snapshotTreeForTest(t, outDir)
		releaseBarrier(t, fifo)
		blockedErr := waitContainerCommand(t, cmd, &blockedOut, "blocked host build")
		if blockedErr == nil {
			t.Fatalf("second host build unexpectedly succeeded:\n%s", blockedOut.String())
		}
		if !strings.Contains(blockedOut.String(), "must be empty") && !strings.Contains(blockedOut.String(), "must not exist") && !strings.Contains(blockedOut.String(), "already locked") {
			t.Fatalf("second host build failure = %v\n%s", blockedErr, blockedOut.String())
		}
		assertSnapshotEqual(t, "host winner after loser refusal", before, snapshotTreeForTest(t, outDir))
		if got := manifestField(t, filepath.Join(outDir, "build-manifest.txt"), "schema_version"); got != "3" {
			t.Fatalf("host winner schema = %q, want 3", got)
		}
	})
}
