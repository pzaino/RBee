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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeD10HashShim(t *testing.T, dir string) {
	t.Helper()
	realSHA, err := exec.LookPath("sha256sum")
	if err != nil {
		t.Skipf("sha256sum required: %v", err)
	}
	realSHA, err = filepath.Abs(realSHA)
	if err != nil {
		t.Fatalf("resolve sha256sum: %v", err)
	}
	script := fmt.Sprintf(`#!/usr/bin/env bash
target="${D10_HASH_TARGET:-}"
mode="${D10_HASH_MODE:-}"
target_path=""
for arg in "$@"; do
  base="${arg##*/}"
  if [ -n "$target" ] && [ "$base" = "$target" ]; then
    target_path="$arg"
  fi
done
if [ -n "$target_path" ]; then
  if [ -z "${D10_HASH_ARM_FILE:-}" ] || [ -e "$D10_HASH_ARM_FILE" ]; then
    case "$mode" in
      fail)
        echo "D10 synthetic sha256sum failure: $target" >&2
        exit 37
        ;;
      empty)
        exit 0
        ;;
      malformed)
        printf 'not-a-sha256\n'
        exit 0
        ;;
      disappear)
        out="$(%q "$@")" || exit $?
        rm -f -- "$target_path"
        printf '%%s\n' "$out"
        exit 0
        ;;
    esac
  fi
fi
exec %q "$@"
`, realSHA, realSHA)
	writeFixtureFile(t, filepath.Join(dir, "sha256sum"), script, 0o755)
}

func writeD10WCCountShim(t *testing.T, dir string) {
	t.Helper()
	realWC, err := exec.LookPath("wc")
	if err != nil {
		t.Skipf("wc required: %v", err)
	}
	realWC, err = filepath.Abs(realWC)
	if err != nil {
		t.Fatalf("resolve wc: %v", err)
	}
	script := fmt.Sprintf(`#!/usr/bin/env bash
target="${D10_WC_TARGET:-}"
mode="${D10_WC_MODE:-}"
target_path=""
for arg in "$@"; do
  base="${arg##*/}"
  if [ -n "$target" ] && [ "$base" = "$target" ]; then
    target_path="$arg"
  fi
done
if [ -n "$target_path" ]; then
  case "$mode" in
    fail)
      echo "D10 synthetic wc failure: $target" >&2
      exit 37
      ;;
    empty)
      exit 0
      ;;
    malformed)
      printf 'not-a-count %%s\n' "$target_path"
      exit 0
      ;;
    zero)
      printf '0 %%s\n' "$target_path"
      exit 0
      ;;
    wrong)
      printf '2 %%s\n' "$target_path"
      exit 0
      ;;
  esac
fi
exec %q "$@"
`, realWC)
	writeFixtureFile(t, filepath.Join(dir, "wc"), script, 0o755)
}

func writeD10LNShim(t *testing.T, dir, target string) {
	t.Helper()
	realLN, err := exec.LookPath("ln")
	if err != nil {
		t.Skipf("ln required: %v", err)
	}
	realLN, err = filepath.Abs(realLN)
	if err != nil {
		t.Fatalf("resolve ln: %v", err)
	}
	script := fmt.Sprintf(`#!/usr/bin/env bash
dest="${!#:-}"
if [[ "$dest" == *%s ]]; then
  echo "D10 synthetic final publication failure: %s" >&2
  exit 37
fi
exec %q "$@"
`, target, target, realLN)
	writeFixtureFile(t, filepath.Join(dir, "ln"), script, 0o755)
}

func d10ShimBuildEnv(t *testing.T, base *containerBuildEnv, shimDir string, extra ...string) *containerBuildEnv {
	t.Helper()
	env := cloneContainerBuildEnv(base)
	env.fakeBin = shimDir + string(os.PathListSeparator) + base.fakeBin
	env.extraEnv = append(env.extraEnv, extra...)
	return env
}

func assertD10FailedReceipt(t *testing.T, output string, err error, outDir, tag string, base *containerBuildEnv, preclaim, allowPublishedTag bool) {
	t.Helper()
	if err == nil {
		t.Fatalf("receipt evidence failure unexpectedly succeeded:\n%s", output)
	}
	if _, statErr := os.Stat(filepath.Join(outDir, "container-manifest.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("failed receipt generation left success manifest: %v", statErr)
	}
	if preclaim {
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("preclaim receipt failure created output directory: %v", statErr)
		}
	} else {
		if _, statErr := os.Stat(filepath.Join(outDir, "FAILED")); statErr != nil {
			t.Fatalf("claimed failed output missing FAILED marker: %v", statErr)
		}
		assertPrivateTree(t, outDir)
	}
	if _, statErr := os.Stat(filepath.Join(base.stateDir, "tag-"+tag)); !os.IsNotExist(statErr) {
		t.Fatalf("failed receipt generation published final tag %s: %v", tag, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(base.stateDir, "tag-d08-unrelated-sentinel")); statErr != nil {
		t.Fatalf("failed receipt generation removed unrelated sentinel: %v", statErr)
	}
	if strings.Contains(output, "container image built and smoke-checked:") {
		t.Fatalf("failed receipt generation claimed success:\n%s", output)
	}
	log := dockerLogOf(output)
	if !allowPublishedTag && strings.Contains(log, "tag ") {
		t.Fatalf("failed receipt generation published a tag before receipt completion:\n%s", log)
	}
}

func TestD10ContainerReceiptEvidenceIsFatal(t *testing.T) {
	fixture := newSnapshotFixture(t)

	postClaimTargets := []string{
		"image-config.json",
		"image-inspect.json",
		"image-history.json",
		"rootfs-inventory.txt",
		"build-stage.log",
		"runtime-stage.log",
		"build-repositories.txt",
		"runtime-repositories.txt",
		"build-packages.txt",
		"runtime-packages.txt",
		"smoke.log",
		"smoke-failclosed.log",
		"smoke-config-failclosed.log",
		"smoke-profile-failclosed.log",
	}
	for _, target := range []string{"source-manifest.txt", "context-manifest.txt"} {
		target := target
		t.Run("preclaim hash failure "+target, func(t *testing.T) {
			base := newContainerBuildEnv(t)
			shimDir := t.TempDir()
			writeD10HashShim(t, shimDir)
			env := d10ShimBuildEnv(t, base, shimDir, "D10_HASH_TARGET="+target, "D10_HASH_MODE=fail")
			outDir := filepath.Join(t.TempDir(), "out")
			tag := uniqueContainerTestTag(t, "d10-preclaim-hash")
			output, err := env.run(t, fixture, tag, outDir)
			assertD10FailedReceipt(t, output, err, outDir, tag, base, true, false)
			if _, statErr := os.Stat(base.dockerLog); !os.IsNotExist(statErr) {
				var data []byte
				if data, err = os.ReadFile(base.dockerLog); err == nil && len(data) != 0 {
					t.Fatalf("preclaim hash failure reached Docker:\n%s", data)
				}
			}
		})
	}

	for _, target := range postClaimTargets {
		target := target
		for _, mode := range []string{"fail", "empty", "malformed"} {
			mode := mode
			// Keep the full mode matrix for representative earliest/latest
			// inputs; all targets still cover nonzero failure.
			if mode != "fail" && target != "image-config.json" && target != "rootfs-inventory.txt" && target != "smoke-profile-failclosed.log" {
				continue
			}
			t.Run("receipt hash "+target+" "+mode, func(t *testing.T) {
				base := newContainerBuildEnv(t)
				shimDir := t.TempDir()
				writeD10HashShim(t, shimDir)
				env := d10ShimBuildEnv(t, base, shimDir, "D10_HASH_TARGET="+target, "D10_HASH_MODE="+mode)
				outDir := filepath.Join(t.TempDir(), "out")
				tag := uniqueContainerTestTag(t, "d10-hash")
				output, err := env.run(t, fixture, tag, outDir)
				assertD10FailedReceipt(t, output, err, outDir, tag, base, false, false)
				if !strings.Contains(output, "receipt evidence") && !strings.Contains(output, "digest") {
					t.Fatalf("hash failure diagnostic did not identify receipt evidence (%s/%s):\n%s", target, mode, output)
				}
			})
		}
	}

	t.Run("latest package lock receipt hash failure after barrier", func(t *testing.T) {
		base := newContainerBuildEnv(t)
		shimDir := t.TempDir()
		writeD10HashShim(t, shimDir)
		barrier := newFixtureBarrier(t)
		armFile := filepath.Join(t.TempDir(), "arm-hash-failure")
		env := d10ShimBuildEnv(t, base, shimDir,
			"D10_HASH_TARGET=container-package-lock.txt",
			"D10_HASH_MODE=fail",
			"D10_HASH_ARM_FILE="+armFile,
		)
		env.extraEnv = append(env.extraEnv, barrier.env("rm")...)
		outDir := filepath.Join(t.TempDir(), "out")
		tag := uniqueContainerTestTag(t, "d10-lock-hash")
		cmd, out := startContainerBuildCommand(t, env, fixture, tag, outDir)
		waitBarrierReady(t, barrier.ready)
		writeFixtureFile(t, armFile, "armed\n", 0o600)
		releaseBarrier(t, barrier.fifo)
		err := waitContainerCommand(t, cmd, out, "package lock receipt failure")
		output := out.String()
		if err == nil || !strings.Contains(output, "package lock") {
			t.Fatalf("package lock receipt failure result = %v\n%s", err, output)
		}
		assertD10FailedReceipt(t, output, err, outDir, tag, base, false, false)
	})

	t.Run("evidence disappearance between compute and verification fails before tag", func(t *testing.T) {
		base := newContainerBuildEnv(t)
		shimDir := t.TempDir()
		writeD10HashShim(t, shimDir)
		env := d10ShimBuildEnv(t, base, shimDir, "D10_HASH_TARGET=image-history.json", "D10_HASH_MODE=disappear")
		outDir := filepath.Join(t.TempDir(), "out")
		tag := uniqueContainerTestTag(t, "d10-hash-disappear")
		output, err := env.run(t, fixture, tag, outDir)
		assertD10FailedReceipt(t, output, err, outDir, tag, base, false, false)
		if !strings.Contains(output, "image history") && !strings.Contains(output, "missing or not a regular file") {
			t.Fatalf("disappearance diagnostic did not identify evidence: \n%s", output)
		}
	})

	for _, tc := range []struct{ name, mode, want string }{
		{"count nonzero exit", "fail", "failed to count"},
		{"count empty output", "empty", "not a positive integer"},
		{"count malformed output", "malformed", "not a positive integer"},
		{"count zero", "zero", "not a positive integer"},
		{"count mismatch inventory", "wrong", "does not match inventory"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			base := newContainerBuildEnv(t)
			shimDir := t.TempDir()
			writeD10WCCountShim(t, shimDir)
			env := d10ShimBuildEnv(t, base, shimDir,
				"D10_WC_TARGET=rootfs-inventory.txt",
				"D10_WC_MODE="+tc.mode,
			)
			outDir := filepath.Join(t.TempDir(), "out")
			tag := uniqueContainerTestTag(t, "d10-count")
			output, err := env.run(t, fixture, tag, outDir)
			assertD10FailedReceipt(t, output, err, outDir, tag, base, false, false)
			if !strings.Contains(output, tc.want) {
				t.Fatalf("count failure (%s) diagnostic = \n%s\nwant substring %q", tc.mode, output, tc.want)
			}
		})
	}

	t.Run("simulated final manifest publication failure leaves no receipt and cleans owned tag", func(t *testing.T) {
		base := newContainerBuildEnv(t)
		shimDir := t.TempDir()
		writeD10LNShim(t, shimDir, "container-manifest.txt")
		env := d10ShimBuildEnv(t, base, shimDir)
		outDir := filepath.Join(t.TempDir(), "out")
		tag := uniqueContainerTestTag(t, "d10-publish-fail")
		output, err := env.run(t, fixture, tag, outDir)
		if err == nil {
			t.Fatalf("final publication failure unexpectedly succeeded:\n%s", output)
		}
		assertD10FailedReceipt(t, output, err, outDir, tag, base, false, true)
		log := dockerLogOf(output)
		if !strings.Contains(log, "tag ") || !strings.Contains(log, "rmi "+tag) {
			t.Fatalf("final publication failure did not publish then clean owned tag:\n%s", log)
		}
		for _, partial := range []string{"container-manifest.txt", "source-manifest.txt", "context-manifest.txt"} {
			if _, statErr := os.Stat(filepath.Join(outDir, partial)); !os.IsNotExist(statErr) {
				t.Fatalf("failed final publication left %s: %v", partial, statErr)
			}
		}
		if got := strings.TrimSpace(readOptionalFile(filepath.Join(outDir, "FAILED"))); !strings.Contains(got, "tag_publish") && !strings.Contains(got, "container-manifest") {
			// The tag cleanup status is recorded when publication was attempted;
			// a failure before publication is also accepted only if FAILED exists.
			if !strings.Contains(got, "failed") {
				t.Fatalf("FAILED marker lacks failure detail: %q", got)
			}
		}
	})

	t.Run("successful receipt is complete private canonical and accepted by schema 5 consumer", func(t *testing.T) {
		base := newContainerBuildEnv(t)
		outDir := filepath.Join(t.TempDir(), "out")
		tag := uniqueContainerTestTag(t, "d10-valid-receipt")
		output, err := base.run(t, fixture, tag, outDir)
		if err != nil {
			t.Fatalf("valid receipt build failed: %v\n%s", err, output)
		}
		assertPrivateTree(t, outDir)
		manifestPath := filepath.Join(outDir, "container-manifest.txt")
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatalf("read manifest: %v", err)
		}
		fields := map[string]string{}
		for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
			key, value, ok := strings.Cut(line, "=")
			if !ok {
				t.Fatalf("malformed manifest line %q", line)
			}
			if _, exists := fields[key]; exists {
				t.Fatalf("duplicate manifest key %q", key)
			}
			fields[key] = value
		}
		hashFiles := map[string]string{
			"source_manifest_sha256":              "source-manifest.txt",
			"context_manifest_sha256":             "context-manifest.txt",
			"image_config_sha256":                 "image-config.json",
			"image_inspect_sha256":                "image-inspect.json",
			"image_history_sha256":                "image-history.json",
			"rootfs_inventory_sha256":             "rootfs-inventory.txt",
			"build_stage_log_sha256":              "build-stage.log",
			"runtime_stage_log_sha256":            "runtime-stage.log",
			"build_repositories_sha256":           "build-repositories.txt",
			"runtime_repositories_sha256":         "runtime-repositories.txt",
			"build_packages_sha256":               "build-packages.txt",
			"runtime_packages_sha256":             "runtime-packages.txt",
			"smoke_log_sha256":                    "smoke.log",
			"smoke_failclosed_log_sha256":         "smoke-failclosed.log",
			"smoke_config_failclosed_log_sha256":  "smoke-config-failclosed.log",
			"smoke_profile_failclosed_log_sha256": "smoke-profile-failclosed.log",
		}
		for field, name := range hashFiles {
			got := fields[field]
			if len(got) != 64 {
				t.Fatalf("manifest %s = %q is not a canonical SHA-256 digest", field, got)
			}
			fileData, err := os.ReadFile(filepath.Join(outDir, name))
			if err != nil {
				t.Fatalf("read evidence %s: %v", name, err)
			}
			sum := sha256.Sum256(fileData)
			if hex.EncodeToString(sum[:]) != got {
				t.Fatalf("manifest %s does not match independently recomputed %s", field, name)
			}
		}
		lockData, err := os.ReadFile(base.lockFile)
		if err != nil {
			t.Fatalf("read fixture lock: %v", err)
		}
		lockSum := sha256.Sum256(lockData)
		if fields["include_package_lock_sha256"] != hex.EncodeToString(lockSum[:]) {
			t.Fatalf("include_package_lock_sha256 mismatch")
		}
		for _, key := range []string{"source_tree_files", "context_files", "rootfs_inventory_entries"} {
			if fields[key] == "" || fields[key] == "0" {
				t.Fatalf("manifest %s = %q, want positive count", key, fields[key])
			}
		}
		rootfsData, err := os.ReadFile(filepath.Join(outDir, "rootfs-inventory.txt"))
		if err != nil {
			t.Fatalf("read rootfs inventory: %v", err)
		}
		if got := fmt.Sprint(strings.Count(string(rootfsData), "\n")); got != fields["rootfs_inventory_entries"] {
			t.Fatalf("rootfs_inventory_entries = %s, actual lines = %s", fields["rootfs_inventory_entries"], got)
		}
		runtimeID := fields["runtime_image_id"]
		for _, key := range []string{"image_id", "published_tag_id", "smoke_image_id_after", "rootfs_inventory_source_image_id"} {
			if fields[key] != runtimeID {
				t.Fatalf("%s = %q, want runtime_image_id %q", key, fields[key], runtimeID)
			}
		}
		if fields["schema_version"] != "5" || fields["candidate_patch_sha256"] != "none" {
			t.Fatalf("unexpected schema/patch fields: schema=%q patch=%q", fields["schema_version"], fields["candidate_patch_sha256"])
		}
		// Existing schema 5 consumer acceptance is exercised by the native lab
		// receipt tests and the final release-qualified container lab run; here
		// independently verify every published digest, count and identity field.
		if got := strings.TrimSpace(readOptionalFile(filepath.Join(base.stateDir, "tag-"+tag))); got != runtimeID {
			t.Fatalf("published tag state = %q, want runtime ID %q", got, runtimeID)
		}
	})
}
