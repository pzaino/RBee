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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fixtureBarrier struct {
	ready string
	fifo  string
}

func newFixtureBarrier(t *testing.T) *fixtureBarrier {
	t.Helper()
	b := &fixtureBarrier{
		ready: filepath.Join(t.TempDir(), "ready"),
		fifo:  filepath.Join(t.TempDir(), "release.fifo"),
	}
	if err := os.MkdirAll(filepath.Dir(b.ready), 0o700); err != nil {
		t.Fatalf("mkdir barrier dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(b.fifo), 0o700); err != nil {
		t.Fatalf("mkdir barrier fifo dir: %v", err)
	}
	if err := syscall.Mkfifo(b.fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	return b
}

func (b *fixtureBarrier) env(point string) []string {
	return []string{
		"FAKE_DOCKER_BARRIER_POINT=" + point,
		"FAKE_DOCKER_READY_FILE=" + b.ready,
		"FAKE_DOCKER_RELEASE_FIFO=" + b.fifo,
	}
}

func snapshotTreeForTest(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	info, err := os.Lstat(root)
	if err != nil {
		t.Fatalf("lstat snapshot root %s: %v", root, err)
	}
	record := func(rel, path string, info os.FileInfo) {
		mode := info.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			target, linkErr := os.Readlink(path)
			if linkErr != nil {
				t.Fatalf("readlink %s: %v", path, linkErr)
			}
			result[rel] = fmt.Sprintf("symlink:%s", target)
		case mode.IsDir():
			result[rel] = fmt.Sprintf("dir:%04o", mode.Perm())
		case mode.IsRegular():
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("read %s: %v", path, readErr)
			}
			sum := sha256.Sum256(data)
			result[rel] = fmt.Sprintf("file:%04o:%d:%s", mode.Perm(), len(data), hex.EncodeToString(sum[:]))
		default:
			result[rel] = fmt.Sprintf("special:%v", mode)
		}
	}
	record(".", root, info)
	if info.Mode().IsDir() && info.Mode()&os.ModeSymlink == 0 {
		err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if path == root {
				return nil
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			info, lstatErr := os.Lstat(path)
			if lstatErr != nil {
				return lstatErr
			}
			record(filepath.ToSlash(rel), path, info)
			return nil
		})
		if err != nil {
			t.Fatalf("walk snapshot root %s: %v", root, err)
		}
	}
	return result
}

func assertSnapshotEqual(t *testing.T, label string, want, got map[string]string) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s snapshot entry count changed: before=%d after=%d\nbefore=%v\nafter=%v", label, len(want), len(got), want, got)
	}
	keys := make([]string, 0, len(want))
	for key := range want {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if want[key] != got[key] {
			t.Fatalf("%s snapshot changed at %s: before=%s after=%s", label, key, want[key], got[key])
		}
	}
}

func assertPrivateTree(t *testing.T, root string) {
	t.Helper()
	rootInfo, err := os.Lstat(root)
	if err != nil {
		t.Fatalf("lstat %s: %v", root, err)
	}
	if !rootInfo.IsDir() || rootInfo.Mode().Perm()&0o077 != 0 {
		t.Fatalf("output directory %s mode = %04o, want owner-only directory", root, rootInfo.Mode().Perm())
	}
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, lstatErr := os.Lstat(path)
		if lstatErr != nil {
			return lstatErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("unexpected symlink in output tree: %s", path)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return fmt.Errorf("output entry %s mode %04o is not private", path, info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("private output tree %s: %v", root, err)
	}
}

func cloneContainerBuildEnv(base *containerBuildEnv, extra ...string) *containerBuildEnv {
	clone := *base
	clone.extraEnv = append(append([]string(nil), base.extraEnv...), extra...)
	return &clone
}

func startContainerBuildCommand(t *testing.T, env *containerBuildEnv, fixture snapshotFixture, tag, outDir string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	cmd := env.command(fixture, tag, outDir)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("start container build: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	return cmd, &output
}

func waitContainerCommand(t *testing.T, cmd *exec.Cmd, output *bytes.Buffer, label string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(180 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		t.Fatalf("%s did not complete within 180s; output:\n%s", label, output.String())
		return nil
	}
}

func TestD09ContainerOutputOwnershipReviewerAndLateClaims(t *testing.T) {
	fixture := newSnapshotFixture(t)

	t.Run("blocked first invocation is refused while winner receipt bytes survive", func(t *testing.T) {
		base := newContainerBuildEnv(t)
		outDir := filepath.Join(t.TempDir(), "out")
		blockedTag := uniqueContainerTestTag(t, "d09-ab-blocked")
		winnerTag := uniqueContainerTestTag(t, "d09-ab-winner")
		barrier := newFixtureBarrier(t)
		blockedEnv := cloneContainerBuildEnv(base, barrier.env("context_show")...)
		blockedCmd, blockedOut := startContainerBuildCommand(t, blockedEnv, fixture, blockedTag, outDir)
		waitBarrierReady(t, barrier.ready)

		winnerOut, winnerErr := base.run(t, fixture, winnerTag, outDir)
		if winnerErr != nil {
			t.Fatalf("winner build failed: %v\n%s", winnerErr, winnerOut)
		}
		if _, err := os.Stat(filepath.Join(outDir, "container-manifest.txt")); err != nil {
			t.Fatalf("winner manifest missing: %v", err)
		}
		before := snapshotTreeForTest(t, outDir)

		releaseBarrier(t, barrier.fifo)
		blockedErr := waitContainerCommand(t, blockedCmd, blockedOut, "blocked first build")
		if blockedErr == nil || !strings.Contains(blockedOut.String(), "output directory must not exist") {
			t.Fatalf("blocked first build result = %v\n%s", blockedErr, blockedOut.String())
		}
		after := snapshotTreeForTest(t, outDir)
		assertSnapshotEqual(t, "winner output after blocked first refused", before, after)
		if _, err := os.Stat(filepath.Join(outDir, "FAILED")); !os.IsNotExist(err) {
			t.Fatalf("refused invocation wrote FAILED into winner directory: %v", err)
		}
		if manifestField(t, filepath.Join(outDir, "container-manifest.txt"), "image_tag") != winnerTag {
			t.Fatal("winner manifest did not retain winner tag")
		}
		if strings.TrimSpace(readOptionalFile(filepath.Join(base.stateDir, "tag-"+winnerTag))) == "" {
			t.Fatal("winner tag disappeared after blocked invocation exited")
		}
		if strings.Contains(dockerLogOf(blockedOut.String()), "build ") || strings.Contains(dockerLogOf(blockedOut.String()), "tag ") {
			t.Fatalf("refused invocation reached build/tag:\n%s", dockerLogOf(blockedOut.String()))
		}
	})

	t.Run("claimed winner blocks second distinct tag without mutation", func(t *testing.T) {
		base := newContainerBuildEnv(t)
		outDir := filepath.Join(t.TempDir(), "out")
		winnerTag := uniqueContainerTestTag(t, "d09-claim-winner")
		loserTag := uniqueContainerTestTag(t, "d09-claim-loser")
		barrier := newFixtureBarrier(t)
		winnerEnv := cloneContainerBuildEnv(base, barrier.env("build_build")...)
		winnerCmd, winnerOut := startContainerBuildCommand(t, winnerEnv, fixture, winnerTag, outDir)
		waitBarrierReady(t, barrier.ready)
		claimedSnapshot := snapshotTreeForTest(t, outDir)

		loserLog := filepath.Join(t.TempDir(), "loser-docker.log")
		loserEnv := cloneContainerBuildEnv(base, "FAKE_DOCKER_LOG="+loserLog)
		loserOut, loserErr := loserEnv.run(t, fixture, loserTag, outDir)
		if loserErr == nil || !strings.Contains(loserOut, "output directory must not exist") {
			t.Fatalf("loser result = %v\n%s", loserErr, loserOut)
		}
		if data, err := os.ReadFile(loserLog); err == nil && len(data) != 0 {
			t.Fatalf("refused loser accessed Docker:\n%s", data)
		}
		assertSnapshotEqual(t, "claimed output after loser refusal", claimedSnapshot, snapshotTreeForTest(t, outDir))

		releaseBarrier(t, barrier.fifo)
		if err := waitContainerCommand(t, winnerCmd, winnerOut, "claimed winner build"); err != nil {
			t.Fatalf("winner build failed: %v\n%s", err, winnerOut.String())
		}
		if manifestField(t, filepath.Join(outDir, "container-manifest.txt"), "image_tag") != winnerTag {
			t.Fatal("claimed winner manifest missing winner tag")
		}
		if _, err := os.Stat(filepath.Join(outDir, "FAILED")); !os.IsNotExist(err) {
			t.Fatalf("claimed winner output contains FAILED: %v", err)
		}
		if _, err := os.Stat(filepath.Join(base.stateDir, "tag-"+loserTag)); !os.IsNotExist(err) {
			t.Fatalf("loser tag was unexpectedly published: %v", err)
		}
		assertPrivateTree(t, outDir)
	})

	t.Run("late directory sentinel and late symlink are not clobbered", func(t *testing.T) {
		for _, variant := range []string{"directory", "symlink"} {
			variant := variant
			t.Run(variant, func(t *testing.T) {
				base := newContainerBuildEnv(t)
				parent := t.TempDir()
				outDir := filepath.Join(parent, "out")
				tag := uniqueContainerTestTag(t, "d09-late")
				barrier := newFixtureBarrier(t)
				env := cloneContainerBuildEnv(base, barrier.env("buildx_inspect")...)
				cmd, out := startContainerBuildCommand(t, env, fixture, tag, outDir)
				waitBarrierReady(t, barrier.ready)
				targetDir := filepath.Join(parent, "late-target")
				writeFixtureFile(t, filepath.Join(targetDir, "sentinel.txt"), "late-sentinel\n", 0o600)
				if err := os.Chmod(targetDir, 0o700); err != nil {
					t.Fatalf("chmod target: %v", err)
				}
				var checkedPath string
				if variant == "directory" {
					writeFixtureFile(t, filepath.Join(outDir, "sentinel.txt"), "late-directory-sentinel\n", 0o600)
					if err := os.Chmod(outDir, 0o700); err != nil {
						t.Fatalf("chmod late output: %v", err)
					}
					checkedPath = outDir
				} else {
					if err := os.Symlink(targetDir, outDir); err != nil {
						t.Fatalf("late output symlink: %v", err)
					}
					checkedPath = targetDir
				}
				before := snapshotTreeForTest(t, checkedPath)
				releaseBarrier(t, barrier.fifo)
				err := waitContainerCommand(t, cmd, out, "late path build")
				if err == nil {
					t.Fatal("late path appearance was accepted")
				}
				output := out.String()
				if variant == "directory" && !strings.Contains(output, "output directory must not exist") {
					t.Fatalf("late directory error = %v\n%s", err, output)
				}
				if variant == "symlink" && !strings.Contains(output, "must not be a symlink") {
					t.Fatalf("late symlink error = %v\n%s", err, output)
				}
				assertSnapshotEqual(t, "late path "+variant, before, snapshotTreeForTest(t, checkedPath))
				if variant == "directory" {
					if _, statErr := os.Stat(filepath.Join(outDir, ".rbee-output-owner")); !os.IsNotExist(statErr) {
						t.Fatalf("late directory received ownership marker: %v", statErr)
					}
					if _, statErr := os.Stat(filepath.Join(outDir, "FAILED")); !os.IsNotExist(statErr) {
						t.Fatalf("late directory received FAILED marker: %v", statErr)
					}
				}
				if _, statErr := os.Stat(filepath.Join(base.stateDir, "tag-"+tag)); !os.IsNotExist(statErr) {
					t.Fatalf("late path refusal published tag: %v", statErr)
				}
			})
		}
	})

	t.Run("canonical alias reuse is refused without modifying existing output", func(t *testing.T) {
		base := newContainerBuildEnv(t)
		parent := t.TempDir()
		outDir := filepath.Join(parent, "out")
		firstTag := uniqueContainerTestTag(t, "d09-canonical-first")
		if output, err := base.run(t, fixture, firstTag, outDir); err != nil {
			t.Fatalf("first canonical build failed: %v\n%s", err, output)
		}
		before := snapshotTreeForTest(t, outDir)
		aliasPath := parent + string(filepath.Separator) + "." + string(filepath.Separator) + "out"
		secondTag := uniqueContainerTestTag(t, "d09-canonical-second")
		output, err := base.run(t, fixture, secondTag, aliasPath)
		if err == nil || !strings.Contains(output, "output directory must not exist") {
			t.Fatalf("canonical alias result = %v\n%s", err, output)
		}
		assertSnapshotEqual(t, "canonical alias output", before, snapshotTreeForTest(t, outDir))
		if _, statErr := os.Stat(filepath.Join(base.stateDir, "tag-"+secondTag)); !os.IsNotExist(statErr) {
			t.Fatalf("canonical alias invocation published tag: %v", statErr)
		}
	})
}

func TestD09ContainerOutputPreflightAndPrivatePublication(t *testing.T) {
	fixture := newSnapshotFixture(t)

	t.Run("invalid parent and path forms reject before Docker", func(t *testing.T) {
		cases := []struct {
			name    string
			prepare func(t *testing.T, parent string) string
			want    string
		}{
			{
				name: "final symlink",
				prepare: func(t *testing.T, parent string) string {
					target := filepath.Join(parent, "target")
					if err := os.Mkdir(target, 0o700); err != nil {
						t.Fatalf("mkdir target: %v", err)
					}
					link := filepath.Join(parent, "link")
					if err := os.Symlink(target, link); err != nil {
						t.Fatalf("symlink: %v", err)
					}
					return link
				},
				want: "must not be a symlink",
			},
			{
				name: "existing regular file",
				prepare: func(t *testing.T, parent string) string {
					path := filepath.Join(parent, "file")
					writeFixtureFile(t, path, "existing\n", 0o600)
					return path
				},
				want: "exists and is not a directory",
			},
			{
				name: "missing parent",
				prepare: func(t *testing.T, parent string) string {
					return filepath.Join(parent, "missing", "out")
				},
				want: "output parent directory must already exist",
			},
			{
				name: "parent symlink",
				prepare: func(t *testing.T, parent string) string {
					realParent := filepath.Join(parent, "real-parent")
					if err := os.Mkdir(realParent, 0o700); err != nil {
						t.Fatalf("mkdir real parent: %v", err)
					}
					link := filepath.Join(parent, "linked-parent")
					if err := os.Symlink(realParent, link); err != nil {
						t.Fatalf("symlink parent: %v", err)
					}
					return filepath.Join(link, "out")
				},
				want: "must not be a symlink",
			},
			{
				name: "group writable parent",
				prepare: func(t *testing.T, parent string) string {
					openParent := filepath.Join(parent, "open-parent")
					if err := os.Mkdir(openParent, 0o777); err != nil {
						t.Fatalf("mkdir open parent: %v", err)
					}
					if err := os.Chmod(openParent, 0o777); err != nil {
						t.Fatalf("chmod open parent: %v", err)
					}
					t.Cleanup(func() { _ = os.Chmod(openParent, 0o700) })
					return filepath.Join(openParent, "out")
				},
				want: "must not be group or other writable",
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				buildEnv := newContainerBuildEnv(t)
				parent := t.TempDir()
				outDir := tc.prepare(t, parent)
				output, err := buildEnv.run(t, fixture, uniqueContainerTestTag(t, "d09-preflight"), outDir)
				if err == nil || !strings.Contains(output, tc.want) {
					t.Fatalf("preflight result = %v, want %q\n%s", err, tc.want, output)
				}
				log := dockerLogOf(output)
				if strings.Contains(log, "build ") || strings.Contains(log, "tag ") {
					t.Fatalf("preflight failure progressed to build/tag:\n%s", log)
				}
			})
		}
	})

	t.Run("failure after claim writes FAILED without receipt and keeps private modes", func(t *testing.T) {
		buildEnv := newContainerBuildEnv(t)
		buildEnv.extraEnv = append(buildEnv.extraEnv, "FAKE_DOCKER_BUILD_FAIL=1")
		outDir := filepath.Join(t.TempDir(), "out")
		tag := uniqueContainerTestTag(t, "d09-fail-private")
		output, err := buildEnv.run(t, fixture, tag, outDir)
		if err == nil || !strings.Contains(output, "container build stage failed") {
			t.Fatalf("failed build result = %v\n%s", err, output)
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "container-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("failed build left receipt: %v", statErr)
		}
		assertPrivateTree(t, outDir)
		if info, statErr := os.Lstat(filepath.Join(outDir, ".rbee-output-owner")); statErr != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("ownership marker missing or wrong mode: %v, %v", info, statErr)
		}
		failed := readFileRequired(t, filepath.Join(outDir, "FAILED"))
		if !strings.Contains(failed, "invocation_id=") {
			t.Fatalf("FAILED marker missing invocation: %q", failed)
		}
		if strings.Contains(dockerLogOf(output), "rmi ") {
			t.Fatalf("failed pre-publication build removed images:\n%s", dockerLogOf(output))
		}
	})

	t.Run("manifest publication failure leaves no receipt and preserves unrelated sentinel", func(t *testing.T) {
		base := newContainerBuildEnv(t)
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
if [[ "$dest" == *container-manifest.txt ]]; then
  echo "simulated atomic manifest publication failure" >&2
  exit 1
fi
exec %q "$@"
`, realLn)
		writeFixtureFile(t, filepath.Join(shimDir, "ln"), shim, 0o755)
		buildEnv := cloneContainerBuildEnv(base)
		buildEnv.fakeBin = shimDir + string(os.PathListSeparator) + base.fakeBin
		outDir := filepath.Join(t.TempDir(), "out")
		tag := uniqueContainerTestTag(t, "d09-publish-fail")
		output, err := buildEnv.run(t, fixture, tag, outDir)
		if err == nil || !strings.Contains(output, "container-manifest.txt") && !strings.Contains(output, "publish") && !strings.Contains(output, "refusing") {
			t.Fatalf("manifest publication failure result = %v\n%s", err, output)
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "container-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("failed publication left receipt: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "FAILED")); statErr != nil {
			t.Fatalf("failed publication missing FAILED marker: %v", statErr)
		}
		assertPrivateTree(t, outDir)
		if _, statErr := os.Stat(filepath.Join(base.stateDir, "tag-d08-unrelated-sentinel")); statErr != nil {
			t.Fatalf("failed publication removed unrelated sentinel: %v", statErr)
		}
	})
}

func TestD09ContainerBuilderBackendEnforcement(t *testing.T) {
	fixture := newSnapshotFixture(t)

	t.Run("alternate builder selectors and daemon variables reject before Docker", func(t *testing.T) {
		for _, selector := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "BUILDX_BUILDER", "BUILDKIT_HOST", "BUILDX_CONFIG", "DOCKER_CONFIG", "DOCKER_BUILDKIT"} {
			selector := selector
			t.Run(selector, func(t *testing.T) {
				buildEnv := newContainerBuildEnv(t)
				buildEnv.extraEnv = append(buildEnv.extraEnv, selector+"=alternate-remote-builder-marker")
				outDir := filepath.Join(t.TempDir(), "out")
				output, err := buildEnv.run(t, fixture, uniqueContainerTestTag(t, "d09-selector"), outDir)
				if err == nil || !strings.Contains(output, selector+" is not supported") {
					t.Fatalf("selector refusal result = %v, want %s refusal\n%s", err, selector, output)
				}
				if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
					t.Fatalf("selector refusal created output: %v", statErr)
				}
				if _, statErr := os.Stat(buildEnv.dockerLog); !os.IsNotExist(statErr) {
					t.Fatalf("selector refusal invoked Docker:\n%s", readOptionalFile(buildEnv.dockerLog))
				}
			})
		}
	})

	t.Run("backend inspection mismatches fail closed before context or tags", func(t *testing.T) {
		cases := []struct {
			name string
			env  []string
			want string
		}{
			{"context inspection error", []string{"FAKE_DOCKER_CONTEXT_ERROR=1"}, "failed to verify active Docker context"},
			{"version inspection error", []string{"FAKE_DOCKER_VERSION_ERROR=1"}, "failed to inspect Docker client version"},
			{"buildx version error", []string{"FAKE_DOCKER_BUILDX_VERSION_ERROR=1"}, "failed to inspect Docker buildx version"},
			{"builder inspect error", []string{"FAKE_DOCKER_BUILDX_INSPECT_ERROR=1"}, "failed to inspect effective Docker builder"},
			{"remote builder name", []string{"FAKE_DOCKER_BUILDER_NAME=remote"}, "unsupported effective Docker builder"},
			{"container driver", []string{"FAKE_DOCKER_BUILDER_DRIVER=docker-container"}, "unsupported Docker builder driver"},
			{"remote endpoint", []string{"FAKE_DOCKER_BUILDER_ENDPOINT=ssh://remote"}, "unsupported Docker builder endpoint"},
			{"inactive builder", []string{"FAKE_DOCKER_BUILDER_STATUS=inactive"}, "is not running"},
			{"second node", []string{"FAKE_DOCKER_BUILDER_SECOND_NODE=1"}, "unsupported Docker builder node count"},
			{"malformed buildkit version", []string{"FAKE_DOCKER_BUILDER_BUILDKIT=not-a-version"}, "invalid Docker builder BuildKit version"},
			{"malformed client version", []string{"FAKE_DOCKER_CLIENT_VERSION=29.9.2 hostile"}, "invalid Docker client version"},
			{"empty builder output", []string{"FAKE_DOCKER_BUILDER_OUTPUT_EMPTY=1"}, "unsupported effective Docker builder"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				buildEnv := newContainerBuildEnv(t)
				buildEnv.extraEnv = append(buildEnv.extraEnv, tc.env...)
				outDir := filepath.Join(t.TempDir(), "out")
				output, err := buildEnv.run(t, fixture, uniqueContainerTestTag(t, "d09-backend"), outDir)
				if err == nil || !strings.Contains(output, tc.want) {
					t.Fatalf("backend rejection = %v, want %q\n%s", err, tc.want, output)
				}
				if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
					t.Fatalf("backend rejection created output: %v", statErr)
				}
				log := dockerLogOf(output)
				if strings.Contains(log, "tag ") || strings.Contains(log, "build --") {
					t.Fatalf("backend rejection progressed to tag/build:\n%s", log)
				}
			})
		}
	})

	t.Run("independent output paths succeed concurrently", func(t *testing.T) {
		base := newContainerBuildEnv(t)
		type result struct {
			out string
			err error
		}
		results := make(chan result, 2)
		for i := 0; i < 2; i++ {
			i := i
			go func() {
				env := cloneContainerBuildEnv(base)
				env.dockerLog = filepath.Join(t.TempDir(), fmt.Sprintf("docker-%d.log", i))
				tag := uniqueContainerTestTag(t, fmt.Sprintf("d09-independent-%d", i))
				outDir := filepath.Join(t.TempDir(), "out")
				out, err := env.run(t, fixture, tag, outDir)
				if err == nil {
					if field := manifestField(t, filepath.Join(outDir, "container-manifest.txt"), "image_tag"); field != tag {
						err = fmt.Errorf("manifest image_tag = %q, want %q", field, tag)
					}
					assertPrivateTree(t, outDir)
				}
				results <- result{out: out, err: err}
			}()
		}
		for i := 0; i < 2; i++ {
			res := <-results
			if res.err != nil {
				t.Fatalf("independent concurrent build %d failed: %v\n%s", i, res.err, res.out)
			}
		}
	})
}
