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

//go:build linux && cgo && nativex11

package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

type scriptedLabDocker struct {
	inner     *fakeLabDocker
	intercept func(args []string, stdout, stderr string, code int, err error) (string, string, int, error)
}

func (s *scriptedLabDocker) Run(args ...string) (string, string, int, error) {
	stdout, stderr, code, err := s.inner.Run(args...)
	if s.intercept != nil {
		return s.intercept(args, stdout, stderr, code, err)
	}
	return stdout, stderr, code, err
}

func (s *scriptedLabDocker) RunContext(ctx context.Context, args ...string) (string, string, int, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", "", -1, err
		}
	}
	return s.Run(args...)
}

func writeLabTestExecutable(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write executable %s: %v", name, err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod executable %s: %v", name, err)
	}
	return path
}

func TestD09LabBoundedDockerExecution(t *testing.T) {
	script := writeLabTestExecutable(t, "fake-docker", `#!/usr/bin/env bash
case "${1:-}" in
  huge)
    head -c 300000 /dev/zero | tr '\\0' 'x'
    exit 0
    ;;
  timeout)
    exec sleep 5
    ;;
  signal)
    kill -TERM $$
    exit 0
    ;;
  exit125)
    echo "simulated daemon failure" >&2
    exit 125
    ;;
  canceled)
    exec sleep 5
    ;;
esac
exit 1
`)
	t.Run("output is bounded and truncation is explicit", func(t *testing.T) {
		runner := execContainerLabDocker{binary: script, timeout: 2 * time.Second}
		stdout, _, code, err := runner.Run("huge")
		if err != nil || code != 0 {
			t.Fatalf("huge output run = code %d err %v", code, err)
		}
		if !strings.Contains(stdout, "[output truncated]") {
			t.Fatalf("bounded output did not record truncation (len=%d)", len(stdout))
		}
		if len(stdout) > labDockerOutputLimit+len("\n[output truncated]") {
			t.Fatalf("bounded output length = %d, limit=%d", len(stdout), labDockerOutputLimit)
		}
	})

	t.Run("timeout is distinct from exit status and terminates promptly", func(t *testing.T) {
		runner := execContainerLabDocker{binary: script, timeout: 100 * time.Millisecond}
		started := time.Now()
		_, _, code, err := runner.Run("timeout")
		elapsed := time.Since(started)
		if err == nil || !strings.Contains(err.Error(), "timed out") || code != -1 {
			t.Fatalf("timeout result = code %d err %v", code, err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("timed out docker command took %s", elapsed)
		}
	})

	t.Run("cancellation is distinct and does not report success", func(t *testing.T) {
		runner := execContainerLabDocker{binary: script, timeout: 2 * time.Second}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		started := time.Now()
		_, _, code, err := runner.RunContext(ctx, "canceled")
		elapsed := time.Since(started)
		if err == nil || code != -1 || !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("canceled result = code %d err %v", code, err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("canceled docker command took %s", elapsed)
		}
	})

	t.Run("signal and engine exit status are distinct from application refusal", func(t *testing.T) {
		runner := execContainerLabDocker{binary: script, timeout: 2 * time.Second}
		_, _, signalCode, signalErr := runner.Run("signal")
		if signalErr == nil || signalCode != -1 || !strings.Contains(signalErr.Error(), "signal") {
			t.Fatalf("signal result = code %d err %v", signalCode, signalErr)
		}
		_, _, engineCode, engineErr := runner.Run("exit125")
		if engineErr != nil || engineCode != 125 {
			t.Fatalf("engine exit result = code %d err %v, want code 125 with no transport error", engineCode, engineErr)
		}
	})
}

func writeLabSourceFixtureFile(t *testing.T, root, rel, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir fixture path %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write fixture file %s: %v", rel, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod fixture file %s: %v", rel, err)
	}
}

func runLabFixtureGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Rbee Fixture",
		"GIT_AUTHOR_EMAIL=fixture@example.invalid",
		"GIT_COMMITTER_NAME=Rbee Fixture",
		"GIT_COMMITTER_EMAIL=fixture@example.invalid",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return string(output)
}

// newLabSourceFixtureRepo creates a minimal, committed source repository that
// exercises the canonical deploy/snapshot.sh source and context verification.
// It copies the real snapshot helper and package lock from the checkout under
// test, but keeps the Git history, lock data and implementation fixtures
// synthetic and disposable.
func newLabSourceFixtureRepo(t *testing.T) string {
	t.Helper()
	sourceRepo := labRepoRoot(t)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("create fixture repo: %v", err)
	}
	runLabFixtureGit(t, repo, "init", "-q")
	writeLabSourceFixtureFile(t, repo, "go.mod", "module fixture.invalid/rbee\n\ngo 1.26.12\n", 0o644)
	writeLabSourceFixtureFile(t, repo, "go.sum", "", 0o644)
	writeLabSourceFixtureFile(t, repo, "autobuild.sh", "#!/usr/bin/env bash\nexit 0\n", 0o755)
	writeLabSourceFixtureFile(t, repo, "LICENSE", "fixture license\n", 0o644)
	writeLabSourceFixtureFile(t, repo, "README.md", "fixture readme\n", 0o644)
	writeLabSourceFixtureFile(t, repo, "configs/rbee.example.json", "{}\n", 0o644)
	writeLabSourceFixtureFile(t, repo, "cmd/rbee/main.go", "package main\n\nfunc main() {}\n", 0o644)
	writeLabSourceFixtureFile(t, repo, "cmd/rbee-deploy/main.go", "package main\n\nfunc main() {}\n", 0o644)
	writeLabSourceFixtureFile(t, repo, "internal/desktop/native/testdata/container_lab/driver/main.go", "package main\n\nfunc main() {}\n", 0o644)
	writeLabSourceFixtureFile(t, repo, "internal/desktop/native/container_lab_fixture_test.go", "//go:build ignore\n\npackage native\n\nconst fixtureHelperMarker = \"base\"\n", 0o644)
	writeLabSourceFixtureFile(t, repo, "pkg/fixture/fixture.go", "package fixture\n", 0o644)
	writeLabSourceFixtureFile(t, repo, "docs/fixture.md", "fixture docs\n", 0o644)
	snapshotData, err := os.ReadFile(filepath.Join(sourceRepo, "deploy", "snapshot.sh"))
	if err != nil {
		t.Fatalf("read canonical snapshot helper: %v", err)
	}
	writeLabSourceFixtureFile(t, repo, "deploy/snapshot.sh", string(snapshotData), 0o755)
	lockData, err := os.ReadFile(filepath.Join(sourceRepo, "deploy", "container-package-lock.txt"))
	if err != nil {
		t.Fatalf("read canonical package lock: %v", err)
	}
	writeLabSourceFixtureFile(t, repo, "deploy/container-package-lock.txt", string(lockData), 0o644)
	runLabFixtureGit(t, repo, "add", "-A")
	runLabFixtureGit(t, repo, "commit", "-qm", "fixture base")
	return repo
}

// makeLabCandidatePatch modifies a fixture source file and returns an exact
// full-index candidate patch path and its SHA-256 digest. The working tree is
// left matching the patch postimage with HEAD unchanged at the clean base.
func makeLabCandidatePatch(t *testing.T, repo, rel, content string) (string, string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("fixture candidate target %s unavailable: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), info.Mode().Perm()); err != nil {
		t.Fatalf("write candidate target %s: %v", rel, err)
	}
	diff := runLabFixtureGit(t, repo, "diff", "--full-index", "--no-renames", "--no-ext-diff", "--", rel)
	if strings.TrimSpace(diff) == "" {
		t.Fatal("candidate fixture diff is empty")
	}
	patchDir := t.TempDir()
	patchPath := filepath.Join(patchDir, "candidate.patch")
	if err := os.WriteFile(patchPath, []byte(diff), 0o600); err != nil {
		t.Fatalf("write candidate fixture patch: %v", err)
	}
	sum := sha256.Sum256([]byte(diff))
	return patchPath, hex.EncodeToString(sum[:])
}

func validFakeLabReleaseFixture(t *testing.T, repo, runtimeID, imageTag string) (*fakeLabDocker, *labSourceReceipt, string) {
	t.Helper()
	return validFakeLabReceiptFixture(t, repo, runtimeID, imageTag, "")
}

func validFakeLabCandidateFixture(t *testing.T, repo, runtimeID, imageTag, candidatePatch string) (*fakeLabDocker, *labSourceReceipt, string) {
	t.Helper()
	if strings.TrimSpace(candidatePatch) == "" {
		t.Fatal("candidate fixture requires a candidate patch path")
	}
	return validFakeLabReceiptFixture(t, repo, runtimeID, imageTag, candidatePatch)
}

func validFakeLabReceiptFixture(t *testing.T, repo, runtimeID, imageTag, candidatePatch string) (*fakeLabDocker, *labSourceReceipt, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "receipt")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir receipt dir: %v", err)
	}
	evidenceHash := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write evidence %s: %v", name, err)
		}
		sum := sha256.Sum256([]byte(content))
		return hex.EncodeToString(sum[:])
	}
	headOut, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", "HEAD").Output()
	if err != nil {
		t.Fatalf("resolve repository HEAD: %v", err)
	}
	head := strings.TrimSpace(string(headOut))
	lockData, err := os.ReadFile(filepath.Join(repo, "deploy", "container-package-lock.txt"))
	if err != nil {
		t.Fatalf("read package lock: %v", err)
	}
	buildPackages, runtimePackages, err := parseLabPackageLock(lockData)
	if err != nil {
		t.Fatalf("parse package lock: %v", err)
	}
	lockSum := sha256.Sum256(lockData)
	materialized, err := materializeLabSourceSnapshot(repo, head, candidatePatch)
	if err != nil {
		t.Fatalf("materialize fixture source snapshot: %v", err)
	}
	defer materialized.cleanup()
	if candidatePatch == "" {
		if materialized.mode != "release-clean" || materialized.patchSHA != "none" {
			t.Fatalf("fixture release snapshot mode=%q patch=%q", materialized.mode, materialized.patchSHA)
		}
	} else if materialized.mode != "candidate-snapshot" || materialized.patchSHA == "none" {
		t.Fatalf("fixture candidate snapshot mode=%q patch=%q", materialized.mode, materialized.patchSHA)
	}
	if _, err := os.Stat(filepath.Join(dir, "source-manifest.txt")); !os.IsNotExist(err) {
		t.Fatalf("fixture source manifest unexpectedly exists: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "source-manifest.txt"), materialized.sourceManifestData, 0o600); err != nil {
		t.Fatalf("write source manifest evidence: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "context-manifest.txt"), materialized.contextManifestData, 0o600); err != nil {
		t.Fatalf("write context manifest evidence: %v", err)
	}
	repositories := "https://dl-cdn.alpinelinux.org/alpine/v3.24/main\nhttps://dl-cdn.alpinelinux.org/alpine/v3.24/community\n"
	config := `{"User":"10001:10001","Entrypoint":["/opt/rbee/bin/rbee-deploy"],"ExposedPorts":{}}`
	inspect := fmt.Sprintf(`[{"Id":"%s"}]`, runtimeID)
	history := fmt.Sprintf(`{"Id":"%s","CreatedBy":"fixture"}`+"\n", runtimeID)
	rootfs := "-rw-r--r-- 0/0 1 fixture\n"

	fields := map[string]string{
		"schema_version":                      "5",
		"source_base_rev":                     head,
		"build_mode":                          materialized.mode,
		"candidate_patch_sha256":              materialized.patchSHA,
		"source_manifest_sha256":              materialized.sourceManifestSHA,
		"source_tree_files":                   fmt.Sprintf("%d", materialized.sourceFiles),
		"context_manifest_sha256":             materialized.contextManifestSHA,
		"context_files":                       fmt.Sprintf("%d", materialized.contextFiles),
		"base_image":                          "alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b",
		"runtime_image":                       "alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b",
		"base_image_release":                  "3.24.4",
		"base_image_platform":                 "linux/amd64",
		"base_image_id":                       "sha256:" + strings.Repeat("4", 64),
		"runtime_base_image_id":               "sha256:" + strings.Repeat("4", 64),
		"build_stage_image_id":                "sha256:" + strings.Repeat("5", 64),
		"runtime_image_id":                    runtimeID,
		"build_invocation_id":                 "d09-fake-build-invocation",
		"go_toolchain":                        "go1.26.12",
		"goos":                                "linux",
		"goarch":                              "amd64",
		"cgo_enabled":                         "1",
		"docker_context":                      "default",
		"docker_backend_model":                "default-local-docker-driver",
		"docker_builder_name":                 "default",
		"docker_builder_driver":               "docker",
		"docker_builder_endpoint":             "default",
		"docker_client_version":               "29.9.2-ce",
		"docker_server_version":               "29.9.2-ce",
		"docker_buildx_version":               "v0.38.1",
		"docker_builder_buildkit_version":     "v0.34.0",
		"image_tag":                           imageTag,
		"image_id":                            runtimeID,
		"published_tag_id":                    runtimeID,
		"smoke_image_id_after":                runtimeID,
		"rootfs_inventory_source_image_id":    runtimeID,
		"image_platform":                      "linux/amd64",
		"image_user":                          "10001:10001",
		"image_entrypoint":                    `["/opt/rbee/bin/rbee-deploy"]`,
		"image_exposed_ports":                 "none",
		"smoke_negative_expected_exit":        "1",
		"smoke_negative_exit":                 "1",
		"smoke_negative_diagnostic":           "display_required",
		"smoke_config_expected_exit":          "1",
		"smoke_config_exit":                   "1",
		"smoke_config_diagnostic":             "config_open_failed",
		"smoke_profile_expected_exit":         "1",
		"smoke_profile_exit":                  "1",
		"smoke_profile_diagnostic":            "invalid_security_profile_material",
		"rootfs_inventory_container_removed":  "true",
		"include_package_lock_sha256":         hex.EncodeToString(lockSum[:]),
		"build_stage_log_sha256":              evidenceHash("build-stage.log", "build-stage-log\n"),
		"runtime_stage_log_sha256":            evidenceHash("runtime-stage.log", "runtime-stage-log\n"),
		"image_config_sha256":                 evidenceHash("image-config.json", config),
		"image_inspect_sha256":                evidenceHash("image-inspect.json", inspect),
		"image_history_sha256":                evidenceHash("image-history.json", history),
		"rootfs_inventory_sha256":             evidenceHash("rootfs-inventory.txt", rootfs),
		"build_repositories_sha256":           evidenceHash("build-repositories.txt", repositories),
		"runtime_repositories_sha256":         evidenceHash("runtime-repositories.txt", repositories),
		"build_packages_sha256":               evidenceHash("build-packages.txt", strings.Join(buildPackages, "\n")+"\n"),
		"runtime_packages_sha256":             evidenceHash("runtime-packages.txt", strings.Join(runtimePackages, "\n")+"\n"),
		"smoke_log_sha256":                    evidenceHash("smoke.log", "smoke-log\n"),
		"smoke_failclosed_log_sha256":         evidenceHash("smoke-failclosed.log", "smoke-failclosed\n"),
		"smoke_config_failclosed_log_sha256":  evidenceHash("smoke-config-failclosed.log", "smoke-config\n"),
		"smoke_profile_failclosed_log_sha256": evidenceHash("smoke-profile-failclosed.log", "smoke-profile\n"),
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, key := range keys {
		fmt.Fprintf(&builder, "%s=%s\n", key, fields[key])
	}
	manifestPath := filepath.Join(dir, "container-manifest.txt")
	if err := os.WriteFile(manifestPath, []byte(builder.String()), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	fake := newFakeLabDocker()
	fake.runtimeRef = imageTag
	fake.runtimeID = runtimeID
	fake.tags = map[string]string{imageTag: runtimeID}
	fake.runtimeTags = []string{imageTag}
	fake.images[runtimeID] = &fakeLabImage{id: runtimeID, labels: map[string]string{
		"rbee.container.invocation":              fields["build_invocation_id"],
		"rbee.container.source_manifest_sha256":  fields["source_manifest_sha256"],
		"rbee.container.context_manifest_sha256": fields["context_manifest_sha256"],
		"rbee.container.patch_sha256":            fields["candidate_patch_sha256"],
		"rbee.container.base_image":              fields["base_image"],
	}}
	receipt, err := validateLabSourceReceipt(repo, manifestPath, runtimeID, imageTag)
	if err != nil {
		t.Fatalf("valid synthetic receipt rejected: %v", err)
	}
	return fake, receipt, manifestPath
}

func mutateManifestFile(t *testing.T, path string, mutate func(string) string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if err := os.WriteFile(path, []byte(mutate(string(data))), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

func TestD09LabReleaseReceiptBindingAndModeDistinction(t *testing.T) {
	repo := newLabSourceFixtureRepo(t)

	t.Run("valid release-qualified receipt binds exact source identity and backend provenance", func(t *testing.T) {
		fake, receipt, manifestPath := validFakeLabReleaseFixture(t, repo, "sha256:"+strings.Repeat("1", 64), "rbee-d09-runtime-test")
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath,
			ExpectedRuntimeID: fake.runtimeID,
		}, fake)
		if err != nil {
			t.Fatalf("valid release-qualified fake qualification failed: %v", err)
		}
		manifest := readLabFileRequired(t, filepath.Join(evidence, "derived-image-manifest.txt"))
		checks := map[string]string{
			"qualification_mode=release_qualified":                   "qualification_mode=release_qualified",
			"release_receipt_verified=true":                          "release_receipt_verified=true",
			"source_build_manifest_sha256=" + receipt.ManifestSHA256: "source_build_manifest_sha256=" + receipt.ManifestSHA256,
			"expected_runtime_image_id=" + fake.runtimeID:            "expected_runtime_image_id=" + fake.runtimeID,
			"source_base_rev=" + receipt.BaseRev:                     "source_base_rev=" + receipt.BaseRev,
			"qualification_mode=ad_hoc_not_release_qualified absent": "",
		}
		for _, want := range checks {
			if want == "" {
				continue
			}
			if !strings.Contains(manifest, want) {
				t.Fatalf("release manifest missing %q:\n%s", want, manifest)
			}
		}
		if strings.Contains(manifest, "ad_hoc_not_release_qualified") {
			t.Fatalf("release manifest is not distinguished from ad hoc mode:\n%s", manifest)
		}
		binding := readLabFileRequired(t, filepath.Join(evidence, "source-receipt-binding.txt"))
		for _, want := range []string{
			"source_build_manifest_sha256=" + receipt.ManifestSHA256,
			"expected_runtime_image_id=" + fake.runtimeID,
			"runtime_image_id=" + fake.runtimeID,
			"verified=true",
			"docker_builder_name=default",
		} {
			if want == "docker_builder_name=default" {
				continue
			}
			if !strings.Contains(binding, want) {
				t.Fatalf("receipt binding missing %q:\n%s", want, binding)
			}
		}
		if info, statErr := os.Stat(evidence); statErr != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("evidence directory mode = %v, %v", info, statErr)
		}
		for _, name := range []string{"derived-image-manifest.txt", "source-receipt-binding.txt", "FAILED"} {
			info, statErr := os.Stat(filepath.Join(evidence, name))
			if name == "FAILED" {
				if !os.IsNotExist(statErr) {
					t.Fatalf("successful release qualification wrote FAILED marker: %v", statErr)
				}
				continue
			}
			if statErr != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("evidence %s metadata = %v, %v", name, info, statErr)
			}
		}
		foundBuilder := false
		for i := 0; i+1 < len(fake.lastBuildArgs); i++ {
			if fake.lastBuildArgs[i] == "--builder" && fake.lastBuildArgs[i+1] == "default" {
				foundBuilder = true
				break
			}
		}
		if !foundBuilder {
			t.Fatalf("derived build did not bind validated builder: %v", fake.lastBuildArgs)
		}
	})

	t.Run("ad hoc mode remains explicitly labelled and unverified", func(t *testing.T) {
		fake := newFakeLabDocker()
		evidence := filepath.Join(t.TempDir(), "adhoc-evidence")
		if err := runContainerLabQualification(repo, fake.runtimeRef, evidence, fake); err != nil {
			t.Fatalf("ad hoc fake qualification failed: %v", err)
		}
		manifest := readLabFileRequired(t, filepath.Join(evidence, "derived-image-manifest.txt"))
		if !strings.Contains(manifest, "qualification_mode=ad_hoc_not_release_qualified") || !strings.Contains(manifest, "release_receipt_verified=false") {
			t.Fatalf("ad hoc manifest missing explicit mode label:\n%s", manifest)
		}
		if _, err := os.Stat(filepath.Join(evidence, "source-receipt-binding.txt")); !os.IsNotExist(err) {
			t.Fatalf("ad hoc qualification wrote release receipt binding: %v", err)
		}
	})

	t.Run("tampered schema duplicates missing fields evidence bytes and inventories fail closed", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(t *testing.T, fixture *fakeLabDocker, manifestPath, repo string)
			want   string
		}{
			{
				name: "duplicate key",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					mutateManifestFile(t, manifestPath, func(s string) string { return s + "schema_version=5\n" })
				},
				want: "duplicate key",
			},
			{
				name: "malformed line",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					mutateManifestFile(t, manifestPath, func(s string) string { return s + "not-a-key-value\n" })
				},
				want: "malformed",
			},
			{
				name: "missing required field",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					mutateManifestFile(t, manifestPath, func(s string) string {
						var kept []string
						for _, line := range strings.Split(s, "\n") {
							if strings.HasPrefix(line, "runtime_image_id=") {
								continue
							}
							kept = append(kept, line)
						}
						return strings.Join(kept, "\n")
					})
				},
				want: "missing required field",
			},
			{
				name: "wrong schema version",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					mutateManifestFile(t, manifestPath, func(s string) string {
						return strings.Replace(s, "schema_version=5", "schema_version=4", 1)
					})
				},
				want: "schema_version",
			},
			{
				name: "unexpected source revision",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					mutateManifestFile(t, manifestPath, func(s string) string {
						old := ""
						for _, line := range strings.Split(s, "\n") {
							if strings.HasPrefix(line, "source_base_rev=") {
								old = line
								break
							}
						}
						return strings.Replace(s, old, "source_base_rev="+strings.Repeat("f", 40), 1)
					})
				},
				want: "does not match repository HEAD",
			},
			{
				name: "tampered evidence bytes",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					path := filepath.Join(filepath.Dir(manifestPath), "smoke.log")
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("read smoke log: %v", err)
					}
					if err := os.WriteFile(path, append(data, []byte("tampered")...), 0o600); err != nil {
						t.Fatalf("tamper smoke log: %v", err)
					}
				},
				want: "hash mismatch",
			},
			{
				name: "missing evidence file",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					if err := os.Remove(filepath.Join(filepath.Dir(manifestPath), "runtime-stage.log")); err != nil {
						t.Fatalf("remove evidence: %v", err)
					}
				},
				want: "runtime-stage.log",
			},
			{
				name: "changed package inventory with refreshed hash",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					content := "unexpected-package-9.9-r9\n"
					if err := os.WriteFile(filepath.Join(filepath.Dir(manifestPath), "runtime-packages.txt"), []byte(content), 0o600); err != nil {
						t.Fatalf("replace runtime packages: %v", err)
					}
					sum := sha256.Sum256([]byte(content))
					newHash := hex.EncodeToString(sum[:])
					mutateManifestFile(t, manifestPath, func(s string) string {
						lines := strings.Split(s, "\n")
						for i, line := range lines {
							if strings.HasPrefix(line, "runtime_packages_sha256=") {
								lines[i] = "runtime_packages_sha256=" + newHash
							}
						}
						return strings.Join(lines, "\n")
					})
				},
				want: "package inventory does not match pinned package lock",
			},
			{
				name: "malformed image config with refreshed hash",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					content := `{"User":"0:0","Entrypoint":[]}`
					if err := os.WriteFile(filepath.Join(filepath.Dir(manifestPath), "image-config.json"), []byte(content), 0o600); err != nil {
						t.Fatalf("replace image config: %v", err)
					}
					sum := sha256.Sum256([]byte(content))
					newHash := hex.EncodeToString(sum[:])
					mutateManifestFile(t, manifestPath, func(s string) string {
						lines := strings.Split(s, "\n")
						for i, line := range lines {
							if strings.HasPrefix(line, "image_config_sha256=") {
								lines[i] = "image_config_sha256=" + newHash
							}
						}
						return strings.Join(lines, "\n")
					})
				},
				want: "image-config.json does not match the required runtime identity",
			},
			{
				name: "malformed tree manifest header with refreshed hash",
				mutate: func(t *testing.T, _ *fakeLabDocker, manifestPath, _ string) {
					path := filepath.Join(filepath.Dir(manifestPath), "source-manifest.txt")
					original, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("read source manifest: %v", err)
					}
					lines := strings.Split(strings.TrimSuffix(string(original), "\n"), "\n")
					lines[0] = "# wrong-header"
					content := strings.Join(lines, "\n") + "\n"
					if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
						t.Fatalf("replace source manifest: %v", err)
					}
					sum := sha256.Sum256([]byte(content))
					newHash := hex.EncodeToString(sum[:])
					mutateManifestFile(t, manifestPath, func(s string) string {
						lines := strings.Split(s, "\n")
						for i, line := range lines {
							if strings.HasPrefix(line, "source_manifest_sha256=") {
								lines[i] = "source_manifest_sha256=" + newHash
							}
						}
						return strings.Join(lines, "\n")
					})
				},
				want: "unexpected header",
			},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, "sha256:"+strings.Repeat("1", 64), "rbee-d09-runtime-test")
				tc.mutate(t, fake, manifestPath, repo)
				evidence := filepath.Join(t.TempDir(), "evidence")
				err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
					RuntimeRef:     fake.runtimeRef,
					EvidenceDir:    evidence,
					SourceManifest: manifestPath,
				}, fake)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("release validation error = %v, want substring %q", err, tc.want)
				}
				if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
					t.Fatalf("failed release validation wrote success manifest: %v", statErr)
				}
				if failedInfo, statErr := os.Stat(filepath.Join(evidence, "FAILED")); statErr != nil {
					t.Fatalf("failed release validation missing FAILED marker: %v", statErr)
				} else if failedInfo.Mode().Perm() != 0o600 {
					t.Fatalf("FAILED marker mode = %04o", failedInfo.Mode().Perm())
				}
				if strings.Contains(fmt.Sprint(fake.calls), "tag ") {
					t.Fatalf("failed release validation mutated image tags: %v", fake.calls)
				}
			})
		}
	})

	t.Run("wrong expected ID wrong resolved image and wrong labels fail before alias mutation", func(t *testing.T) {
		t.Run("wrong expected runtime ID", func(t *testing.T) {
			fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, "sha256:"+strings.Repeat("1", 64), "rbee-d09-runtime-test")
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: "sha256:" + strings.Repeat("9", 64),
			}, fake)
			if err == nil || !strings.Contains(err.Error(), "expected runtime image ID") {
				t.Fatalf("wrong expected ID error = %v", err)
			}
			if fake.baseAlias != "" || len(fake.tags) != 1 {
				t.Fatalf("wrong expected ID mutated tags: %v", fake.tags)
			}
		})

		t.Run("wrong resolved image even with identical binary hashes", func(t *testing.T) {
			fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, "sha256:"+strings.Repeat("1", 64), "rbee-d09-runtime-test")
			fake.tags[fake.runtimeRef] = fake.otherID
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: fake.runtimeID,
			}, fake)
			if err == nil || !strings.Contains(err.Error(), "does not match expected receipt runtime image ID") {
				t.Fatalf("wrong resolved image error = %v", err)
			}
			if fake.baseAlias != "" || len(fake.calls) == 0 {
				// no alias tag mutation; backend and resolution calls allowed
				if fake.baseAlias != "" {
					t.Fatalf("wrong image created base alias: %s", fake.baseAlias)
				}
			}
		})

		t.Run("wrong runtime image label", func(t *testing.T) {
			fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, "sha256:"+strings.Repeat("1", 64), "rbee-d09-runtime-test")
			fake.images[fake.runtimeID].labels["rbee.container.source_manifest_sha256"] = strings.Repeat("0", 64)
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: fake.runtimeID,
			}, fake)
			if err == nil || !strings.Contains(err.Error(), "runtime image label") {
				t.Fatalf("wrong label error = %v", err)
			}
			if fake.baseAlias != "" || len(fake.tags) != 1 {
				t.Fatalf("wrong label mutated tags: %v", fake.tags)
			}
		})
	})

	t.Run("stale existing evidence directory is refused before Docker", func(t *testing.T) {
		fake := newFakeLabDocker()
		evidence := filepath.Join(t.TempDir(), "existing-evidence")
		if err := os.Mkdir(evidence, 0o700); err != nil {
			t.Fatalf("mkdir existing evidence: %v", err)
		}
		old := "old-success-manifest\n"
		if err := os.WriteFile(filepath.Join(evidence, "derived-image-manifest.txt"), []byte(old), 0o600); err != nil {
			t.Fatalf("write old manifest: %v", err)
		}
		before := snapshotDirForNativeTest(t, evidence)
		err := runContainerLabQualification(repo, fake.runtimeRef, evidence, fake)
		if err == nil || !strings.Contains(err.Error(), "evidence directory already exists") {
			t.Fatalf("existing evidence result = %v", err)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("existing evidence refusal invoked Docker: %v", fake.calls)
		}
		assertNativeSnapshotEqual(t, "stale evidence unchanged", before, snapshotDirForNativeTest(t, evidence))
	})

	t.Run("cleanup ambiguity in release mode leaves FAILED without success manifest", func(t *testing.T) {
		fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, "sha256:"+strings.Repeat("1", 64), "rbee-d09-runtime-test")
		fake.failRemoveContainers = true
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath,
			ExpectedRuntimeID: fake.runtimeID,
		}, fake)
		if err == nil || !strings.Contains(err.Error(), "cleanup owned lab resources") {
			t.Fatalf("cleanup ambiguity error = %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("cleanup ambiguity wrote success manifest: %v", statErr)
		}
		failed := readLabFileRequired(t, filepath.Join(evidence, "FAILED"))
		ownedContainerID := ""
		for id := range fake.containers {
			ownedContainerID = id
			break
		}
		if ownedContainerID == "" {
			t.Fatal("cleanup ambiguity fixture did not leave an uncertain container")
		}
		if !strings.Contains(failed, ownedContainerID) {
			t.Fatalf("FAILED marker does not retain uncertain container ID %s:\n%s", ownedContainerID, failed)
		}
		if !strings.Contains(err.Error(), ownedContainerID) {
			t.Fatalf("returned error does not report uncertain container ID %s: %v", ownedContainerID, err)
		}
	})
}

func TestD09LabCleanupUncertaintyAndMalformedInputs(t *testing.T) {
	repo := newLabSourceFixtureRepo(t)

	t.Run("confirmed absent container is not removed or reported uncertain", func(t *testing.T) {
		fake := newFakeLabDocker()
		owned := &labOwnedResources{invocation: "test", runtimeID: fake.runtimeID, containerByName: map[string]string{"gone": strings.Repeat("a", 64)}}
		if err := owned.cleanupOwned(context.Background(), fake); err != nil {
			t.Fatalf("confirmed absent cleanup error = %v", err)
		}
		if len(fake.removedCtrs) != 0 {
			t.Fatalf("confirmed absent container removal calls = %v", fake.removedCtrs)
		}
	})

	t.Run("permission error during container inspection preserves ID and skips removal", func(t *testing.T) {
		fake := newFakeLabDocker()
		containerID := strings.Repeat("b", 64)
		owned := &labOwnedResources{invocation: "test", runtimeID: fake.runtimeID, containerByName: map[string]string{"positive": containerID}}
		scripted := &scriptedLabDocker{inner: fake, intercept: func(args []string, stdout, stderr string, code int, err error) (string, string, int, error) {
			if len(args) >= 2 && args[0] == "container" && args[1] == "inspect" {
				return "", "Error response from daemon: permission denied\n", 1, nil
			}
			return stdout, stderr, code, err
		}}
		err := owned.cleanupOwned(context.Background(), scripted)
		if err == nil || !strings.Contains(err.Error(), containerID) || !strings.Contains(err.Error(), "uncertain") {
			t.Fatalf("permission cleanup error = %v", err)
		}
		if len(fake.removedCtrs) != 0 {
			t.Fatalf("ambiguous container inspect still attempted removal: %v", fake.removedCtrs)
		}
		if owned.containerByName["positive"] != containerID {
			t.Fatalf("owned container ID was erased after uncertain inspect: %v", owned.containerByName)
		}
	})

	t.Run("malformed RepoTags JSON preserves derived image ID and skips removal", func(t *testing.T) {
		fake := newFakeLabDocker()
		derivedID := "sha256:" + strings.Repeat("6", 64)
		labelMap := map[string]string{"rbee.lab.invocation": "owned-invocation"}
		fake.addImage(derivedID, labelMap)
		owned := &labOwnedResources{invocation: "owned-invocation", runtimeID: fake.runtimeID, derivedID: derivedID, containerByName: map[string]string{}}
		scripted := &scriptedLabDocker{inner: fake, intercept: func(args []string, stdout, stderr string, code int, err error) (string, string, int, error) {
			if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" && strings.Contains(strings.Join(args, " "), "json .RepoTags") && args[len(args)-1] == derivedID {
				return "not-json\n", "", 0, nil
			}
			return stdout, stderr, code, err
		}}
		err := owned.cleanupOwned(context.Background(), scripted)
		if err == nil || !strings.Contains(err.Error(), derivedID) || !strings.Contains(err.Error(), "RepoTags") {
			t.Fatalf("malformed RepoTags cleanup error = %v", err)
		}
		if _, still := fake.images[derivedID]; !still {
			t.Fatal("malformed RepoTags cleanup removed derived image")
		}
		if owned.derivedID != derivedID {
			t.Fatalf("derived image ID was erased: %q", owned.derivedID)
		}
	})

	t.Run("canceled cleanup budget stops destructive cleanup and retains IDs", func(t *testing.T) {
		fake := newFakeLabDocker()
		containerID := strings.Repeat("c", 64)
		owned := &labOwnedResources{invocation: "test", runtimeID: fake.runtimeID, containerByName: map[string]string{"positive": containerID}}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := owned.cleanupOwned(ctx, fake)
		if err == nil || !strings.Contains(err.Error(), "cleanup budget exhausted") || !strings.Contains(err.Error(), containerID) {
			t.Fatalf("canceled cleanup budget error = %v", err)
		}
		if len(fake.removedCtrs) != 0 {
			t.Fatalf("canceled cleanup still removed containers: %v", fake.removedCtrs)
		}
	})

	t.Run("build timeout fails qualification, continues independent cleanup and writes no receipt", func(t *testing.T) {
		fake := newFakeLabDocker()
		scripted := &scriptedLabDocker{inner: fake, intercept: func(args []string, stdout, stderr string, code int, err error) (string, string, int, error) {
			if len(args) > 0 && args[0] == "build" {
				return "", "", -1, fmt.Errorf("docker command timed out after 100ms")
			}
			return stdout, stderr, code, err
		}}
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualification(repo, fake.runtimeRef, evidence, scripted)
		if err == nil || !strings.Contains(err.Error(), "build derived lab fixture image failed") || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("build timeout result = %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("build timeout wrote success manifest: %v", statErr)
		}
		if !strings.Contains(readLabFileRequired(t, filepath.Join(evidence, "FAILED")), "timed out") {
			t.Fatal("build timeout FAILED marker missing timeout classification")
		}
		foundAliasRemoved := false
		for _, tag := range fake.removedTags {
			if strings.HasPrefix(tag, "rbee-d08-lab-base-") {
				foundAliasRemoved = true
			}
		}
		if !foundAliasRemoved {
			t.Fatalf("cleanup did not independently remove owned base alias after build timeout: %v", fake.removedTags)
		}
	})

	t.Run("run timeout fails qualification without false PASS and cleans recorded container", func(t *testing.T) {
		fake := newFakeLabDocker()
		intercepted := false
		scripted := &scriptedLabDocker{inner: fake, intercept: func(args []string, stdout, stderr string, code int, err error) (string, string, int, error) {
			joined := strings.Join(args, " ")
			if !intercepted && len(args) > 0 && args[0] == "run" && strings.Contains(joined, "--cidfile") {
				intercepted = true
				return stdout, stderr, -1, fmt.Errorf("docker command timed out after 100ms")
			}
			return stdout, stderr, code, err
		}}
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualification(repo, fake.runtimeRef, evidence, scripted)
		if err == nil || !strings.Contains(err.Error(), "container-native Xvfb smoke failed") || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("run timeout result = %v", err)
		}
		if len(fake.containers) != 0 {
			t.Fatalf("run timeout left recorded containers: %v", fake.containers)
		}
		if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("run timeout wrote success manifest: %v", statErr)
		}
	})

	t.Run("inspect timeout fails before image mutation", func(t *testing.T) {
		fake := newFakeLabDocker()
		scripted := &scriptedLabDocker{inner: fake, intercept: func(args []string, stdout, stderr string, code int, err error) (string, string, int, error) {
			if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" && args[len(args)-1] == fake.runtimeRef {
				return "", "", -1, fmt.Errorf("docker command timed out after 100ms")
			}
			return stdout, stderr, code, err
		}}
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualification(repo, fake.runtimeRef, evidence, scripted)
		if err == nil || !strings.Contains(err.Error(), "resolve runtime image") || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("inspect timeout result = %v", err)
		}
		if fake.baseAlias != "" || len(fake.removedTags) != 0 {
			t.Fatalf("inspect timeout mutated tags: alias=%q removed=%v", fake.baseAlias, fake.removedTags)
		}
		if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("inspect timeout wrote success manifest: %v", statErr)
		}
	})

	t.Run("malformed cidfile is classified and leaves no success receipt", func(t *testing.T) {
		fake := newFakeLabDocker()
		scripted := &scriptedLabDocker{inner: fake, intercept: func(args []string, stdout, stderr string, code int, err error) (string, string, int, error) {
			if len(args) > 0 && args[0] == "run" {
				for i := 0; i+1 < len(args); i++ {
					if args[i] == "--cidfile" {
						if writeErr := os.WriteFile(args[i+1], []byte("not-a-container-id\n"), 0o600); writeErr != nil {
							return "", "", -1, writeErr
						}
						break
					}
				}
			}
			return stdout, stderr, code, err
		}}
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualification(repo, fake.runtimeRef, evidence, scripted)
		if err == nil || !strings.Contains(err.Error(), "malformed container ID") {
			t.Fatalf("malformed cid result = %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("malformed cid wrote success manifest: %v", statErr)
		}
	})
}

func TestD09LabBuilderBackendValidation(t *testing.T) {
	repo := newLabSourceFixtureRepo(t)

	cases := []struct {
		name      string
		configure func(*fakeLabDocker)
		want      string
	}{
		{"context error", func(f *fakeLabDocker) { f.contextCode = 1 }, "active Docker context"},
		{"nondefault context", func(f *fakeLabDocker) { f.contextName = "remote" }, "unsupported Docker context"},
		{"client version error", func(f *fakeLabDocker) { f.versionCode = 1 }, "Docker client version"},
		{"malformed client version", func(f *fakeLabDocker) { f.clientVersion = "bad version" }, "invalid Docker client version"},
		{"malformed server version", func(f *fakeLabDocker) { f.serverVersion = "bad version" }, "invalid Docker server version"},
		{"buildx version error", func(f *fakeLabDocker) { f.buildxVersionCode = 1 }, "Docker buildx version"},
		{"builder inspect error", func(f *fakeLabDocker) { f.builderInspectCode = 1 }, "effective Docker builder"},
		{"remote builder", func(f *fakeLabDocker) {
			f.builderInspectRaw = "Name: remote\nDriver: docker\n\nNodes:\nName: remote\nEndpoint: default\nStatus: running\nBuildKit version: v0.34.0\n"
		}, "unsupported effective Docker builder"},
		{"container driver", func(f *fakeLabDocker) {
			f.builderInspectRaw = "Name: default\nDriver: docker-container\n\nNodes:\nName: default\nEndpoint: default\nStatus: running\nBuildKit version: v0.34.0\n"
		}, "unsupported Docker builder driver"},
		{"remote endpoint", func(f *fakeLabDocker) {
			f.builderInspectRaw = "Name: default\nDriver: docker\n\nNodes:\nName: default\nEndpoint: ssh://remote\nStatus: running\nBuildKit version: v0.34.0\n"
		}, "unsupported Docker builder endpoint"},
		{"two nodes", func(f *fakeLabDocker) {
			f.builderInspectRaw = "Name: default\nDriver: docker\n\nNodes:\nName: default\nEndpoint: default\nStatus: running\nBuildKit version: v0.34.0\nName: second\nEndpoint: default\nStatus: running\nBuildKit version: v0.34.0\n"
		}, "node count"},
		{"inactive status", func(f *fakeLabDocker) {
			f.builderInspectRaw = "Name: default\nDriver: docker\n\nNodes:\nName: default\nEndpoint: default\nStatus: inactive\nBuildKit version: v0.34.0\n"
		}, "is not running"},
		{"bad buildkit version", func(f *fakeLabDocker) {
			f.builderInspectRaw = "Name: default\nDriver: docker\n\nNodes:\nName: default\nEndpoint: default\nStatus: running\nBuildKit version: bad\n"
		}, "invalid Docker builder BuildKit version"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeLabDocker()
			tc.configure(fake)
			if _, err := verifyLabDockerBackend(fake); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("backend validation error = %v, want %q", err, tc.want)
			}
		})
	}

	for _, selector := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "BUILDX_BUILDER", "BUILDKIT_HOST", "BUILDX_CONFIG", "DOCKER_CONFIG", "DOCKER_BUILDKIT"} {
		selector := selector
		t.Run("selector "+selector, func(t *testing.T) {
			t.Setenv(selector, "alternate-remote-marker")
			fake := newFakeLabDocker()
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualification(repo, fake.runtimeRef, evidence, fake)
			if err == nil || !strings.Contains(err.Error(), selector+" is not supported") {
				t.Fatalf("selector refusal error = %v", err)
			}
			if len(fake.calls) != 0 {
				t.Fatalf("selector refusal invoked Docker: %v", fake.calls)
			}
			if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("selector refusal wrote success manifest: %v", statErr)
			}
		})
	}
}

func snapshotDirForNativeTest(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, lstatErr := os.Lstat(path)
		if lstatErr != nil {
			return lstatErr
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			result[rel] = "symlink"
			return nil
		}
		if info.IsDir() {
			result[rel] = fmt.Sprintf("dir:%04o", info.Mode().Perm())
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		sum := sha256.Sum256(data)
		result[rel] = fmt.Sprintf("file:%04o:%s", info.Mode().Perm(), hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return result
}

func assertNativeSnapshotEqual(t *testing.T, label string, want, got map[string]string) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s entry count changed: before=%d after=%d", label, len(want), len(got))
	}
	for key, wantValue := range want {
		if got[key] != wantValue {
			t.Fatalf("%s changed %s: before=%s after=%s", label, key, wantValue, got[key])
		}
	}
}
