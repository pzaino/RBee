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
	"runtime"
	"strings"
	"testing"
)

type snapshotFixture struct {
	repo  string
	rev   string
	files []string
}

type snapshotResult struct {
	output   string
	dir      string
	manifest string
	fields   map[string]string
	text     string
}

func requireDeployBuildTools(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("deployment build fixture tests require Linux shell tools")
	}
	for _, tool := range []string{"bash", "git", "sha256sum", "find", "stat"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required for deployment build fixture tests: %v", tool, err)
		}
	}
}

func writeFixtureFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func runFixtureGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", repo, "-c", "user.name=d06r", "-c", "user.email=d06r@example.invalid", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func commitFixture(t *testing.T, repo, message string) string {
	t.Helper()
	runFixtureGit(t, repo, "add", "-A")
	runFixtureGit(t, repo, "commit", "-q", "-m", message)
	return runFixtureGit(t, repo, "rev-parse", "HEAD")
}

func newSnapshotFixture(t *testing.T) snapshotFixture {
	t.Helper()
	requireDeployBuildTools(t)
	root := deploymentTestRepoRoot(t)
	repo := t.TempDir()
	files := map[string]struct {
		content string
		mode    os.FileMode
	}{
		".gitignore":                        {content: "go.work\nignored-marker*\n", mode: 0o644},
		"autobuild.sh":                      {content: "#!/usr/bin/env bash\nset -euo pipefail\necho fixture-autobuild\n", mode: 0o755},
		"go.mod":                            {content: "module example.invalid/d06rfixture\n\ngo 1.26.12\n\n// github.com/go-vgo/robotgo v0.110.8\n// github.com/robotn/xgb v0.10.0\n// golang.org/x/image v0.38.0\n", mode: 0o644},
		"go.sum":                            {content: "", mode: 0o644},
		"LICENSE":                           {content: "fixture license\n", mode: 0o644},
		"README.md":                         {content: "# Fixture\n", mode: 0o644},
		"configs/rbee.example.json":         {content: "{\"listen\":\"127.0.0.1:3000\"}\n", mode: 0o644},
		"cmd/rbee/main.go":                  {content: "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"base\") }\n", mode: 0o644},
		"cmd/rbee-deploy/main.go":           {content: "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"helper\") }\n", mode: 0o644},
		"internal/example/example.go":       {content: "package example\n\nconst Base = \"base\"\n", mode: 0o644},
		"pkg/example/example.go":            {content: "package example\n\nconst Exported = \"base\"\n", mode: 0o644},
		"docs/readme.md":                    {content: "# Fixture docs\n", mode: 0o644},
		"deploy/Dockerfile":                 {content: "FROM scratch\n", mode: 0o644},
		"deploy/container-package-lock.txt": {content: "# build-packages\nfixture-build-1\n# runtime-packages\nfixture-runtime-1\n", mode: 0o644},
		"deploy/configs/example.json":       {content: "{}\n", mode: 0o644},
	}
	for _, script := range []string{"build.sh", "build-container.sh", "snapshot.sh", "output.sh"} {
		data, err := os.ReadFile(filepath.Join(root, "deploy", script))
		if err != nil {
			t.Fatalf("read real deploy/%s: %v", script, err)
		}
		mode := os.FileMode(0o755)
		if script == "output.sh" {
			mode = 0o644
		}
		files["deploy/"+script] = struct {
			content string
			mode    os.FileMode
		}{content: string(data), mode: mode}
	}
	names := make([]string, 0, len(files))
	for name, spec := range files {
		writeFixtureFile(t, filepath.Join(repo, name), spec.content, spec.mode)
		names = append(names, name)
	}
	runFixtureGit(t, repo, "init", "-q")
	runFixtureGit(t, repo, "config", "user.name", "d06r")
	runFixtureGit(t, repo, "config", "user.email", "d06r@example.invalid")
	runFixtureGit(t, repo, "config", "commit.gpgsign", "false")
	rev := commitFixture(t, repo, "base fixture")
	return snapshotFixture{repo: repo, rev: rev, files: names}
}

func fixturePatch(t *testing.T, fixture snapshotFixture, mutate func(repo string)) string {
	t.Helper()
	repo := fixture.repo
	base := runFixtureGit(t, repo, "rev-parse", "HEAD")
	if mutate != nil {
		mutate(repo)
	}
	next := commitFixture(t, repo, "patch fixture")
	patchDir := t.TempDir()
	patchPath := filepath.Join(patchDir, "fixture.patch")
	cmd := exec.Command("git", "-C", repo, "diff", "--binary", "--full-index", "--no-ext-diff", base, next)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("generate fixture patch: %v\n%s", err, output)
	}
	if err := os.WriteFile(patchPath, output, 0o600); err != nil {
		t.Fatalf("write fixture patch: %v", err)
	}
	runFixtureGit(t, repo, "reset", "--hard", "-q", base)
	return patchPath
}

func runSnapshotPrepare(t *testing.T, fixture snapshotFixture, patch string, env ...string) (snapshotResult, error) {
	t.Helper()
	root := deploymentTestRepoRoot(t)
	work := filepath.Join(t.TempDir(), "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	script := `set -euo pipefail
source "$RBEE_SNAP_SCRIPT"
snapshot_prepare "$RBEE_REPO" "$RBEE_REV" "${RBEE_PATCH:-}" "$RBEE_WORK"
printf 'SNAPSHOT_DIR=%s\n' "$RBEE_SNAPSHOT_DIR"
printf 'SNAPSHOT_MANIFEST=%s\n' "$RBEE_SNAPSHOT_MANIFEST"
printf 'SNAPSHOT_BASE=%s\n' "$RBEE_SNAPSHOT_BASE_REV"
printf 'SNAPSHOT_PATCH=%s\n' "$RBEE_SNAPSHOT_PATCH_SHA"
printf 'SNAPSHOT_MODE=%s\n' "$RBEE_SNAPSHOT_BUILD_MODE"
cat "$RBEE_SNAPSHOT_MANIFEST"
`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(),
		"RBEE_SNAP_SCRIPT="+filepath.Join(root, "deploy", "snapshot.sh"),
		"RBEE_REPO="+fixture.repo,
		"RBEE_REV="+fixture.rev,
		"RBEE_PATCH="+patch,
		"RBEE_WORK="+work,
	)
	cmd.Env = append(cmd.Env, env...)
	output, err := cmd.CombinedOutput()
	text := string(output)
	if err != nil {
		return snapshotResult{output: text}, err
	}
	lines := strings.Split(text, "\n")
	if len(lines) < 6 {
		t.Fatalf("unexpected snapshot helper output: %q", text)
	}
	fields := map[string]string{}
	for _, line := range lines[:5] {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("malformed snapshot helper line %q", line)
		}
		fields[key] = value
	}
	manifest := strings.Join(lines[5:], "\n")
	return snapshotResult{
		output:   text,
		dir:      fields["SNAPSHOT_DIR"],
		manifest: filepath.Join(work, "source-manifest.txt"),
		fields:   fields,
		text:     manifest,
	}, nil
}

func treePaths(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return paths
}

func TestD06RSnapshotExactIsolationAndRejections(t *testing.T) {
	t.Run("clean snapshot ignores worktree only ignored workspace and records modes", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		writeFixtureFile(t, filepath.Join(fixture.repo, "go.work"), "go 1.26.12\nuse ./nonexistent\n// IGNORED-WORKSPACE-MARKER\n", 0o644)
		writeFixtureFile(t, filepath.Join(fixture.repo, "ignored-marker-secret.txt"), "IGNORED-SECRET-MARKER\n", 0o600)
		res, err := runSnapshotPrepare(t, fixture, "")
		if err != nil {
			t.Fatalf("clean snapshot failed: %v\n%s", err, res.output)
		}
		if res.fields["SNAPSHOT_MODE"] != "release-clean" || res.fields["SNAPSHOT_BASE"] != fixture.rev || res.fields["SNAPSHOT_PATCH"] != "none" {
			t.Fatalf("snapshot fields = %#v", res.fields)
		}
		if rel, err := filepath.Rel(fixture.repo, res.dir); err == nil && !strings.HasPrefix(rel, "..") {
			t.Fatalf("snapshot directory %q is inside source repo %q", res.dir, fixture.repo)
		}
		if !strings.Contains(res.text, "755 ") || !strings.Contains(res.text, "autobuild.sh\n") {
			t.Fatalf("manifest does not record executable mode:\n%s", res.text)
		}
		paths := strings.Join(treePaths(t, res.dir), "\n")
		if strings.Contains(paths, "go.work") || strings.Contains(paths, "ignored-marker-secret.txt") {
			t.Fatalf("snapshot consumed ignored caller files:\n%s", paths)
		}
		data, err := os.ReadFile(filepath.Join(res.dir, "cmd/rbee/main.go"))
		if err != nil || !strings.Contains(string(data), "base") {
			t.Fatalf("snapshot source missing or changed: %q, %v", data, err)
		}
	})

	for name, mutate := range map[string]func(repo string){
		"unstaged tracked modification": func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "internal/example/example.go"), "package example\n\nconst Base = \"dirty\"\n", 0o644)
		},
		"staged tracked modification": func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "internal/example/example.go"), "package example\n\nconst Base = \"staged\"\n", 0o644)
			runFixtureGit(t, repo, "add", "internal/example/example.go")
		},
		"untracked Go source": func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "internal/example/untracked.go"), "package example\nconst Untracked = 1\n", 0o644)
		},
	} {
		t.Run("release rejects "+name, func(t *testing.T) {
			fixture := newSnapshotFixture(t)
			mutate(fixture.repo)
			res, err := runSnapshotPrepare(t, fixture, "")
			if err == nil {
				t.Fatalf("release snapshot unexpectedly accepted %s: %s", name, res.output)
			}
			if !strings.Contains(res.output, "requires a clean worktree") {
				t.Fatalf("unexpected rejection for %s: %s", name, res.output)
			}
		})
	}

	t.Run("candidate snapshot applies patch once and isolates dirty caller tree", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		patchPath := fixturePatch(t, fixture, func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "cmd/rbee/main.go"), "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"candidate\") }\n", 0o644)
			writeFixtureFile(t, filepath.Join(repo, "internal/example/candidate.go"), "package example\n\nconst CandidateAdded = \"yes\"\n", 0o644)
		})
		patchBytes, err := os.ReadFile(patchPath)
		if err != nil {
			t.Fatalf("read patch: %v", err)
		}
		patchHash := sha256.Sum256(patchBytes)
		// Deliberately dirty the caller tree in every category; candidate
		// mode must consume only base commit plus the explicit patch.
		writeFixtureFile(t, filepath.Join(fixture.repo, "cmd/rbee/main.go"), "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"DIRTY-WORKTREE\") }\n", 0o644)
		writeFixtureFile(t, filepath.Join(fixture.repo, "internal/example/untracked.go"), "package example\nfunc Broken( {\n", 0o644)
		writeFixtureFile(t, filepath.Join(fixture.repo, "go.work"), "go 1.26.12\nuse ./missing\n", 0o644)
		res, err := runSnapshotPrepare(t, fixture, patchPath)
		if err != nil {
			t.Fatalf("candidate snapshot failed: %v\n%s", err, res.output)
		}
		if res.fields["SNAPSHOT_MODE"] != "candidate-snapshot" || res.fields["SNAPSHOT_BASE"] != fixture.rev || res.fields["SNAPSHOT_PATCH"] != hex.EncodeToString(patchHash[:]) {
			t.Fatalf("candidate snapshot fields = %#v", res.fields)
		}
		paths := strings.Join(treePaths(t, res.dir), "\n")
		if !strings.Contains(paths, "internal/example/candidate.go") {
			t.Fatalf("candidate snapshot missing added file:\n%s", paths)
		}
		if strings.Contains(paths, "untracked.go") || strings.Contains(paths, "go.work") {
			t.Fatalf("candidate snapshot consumed caller files:\n%s", paths)
		}
		mainData, err := os.ReadFile(filepath.Join(res.dir, "cmd/rbee/main.go"))
		if err != nil || !strings.Contains(string(mainData), "candidate") || strings.Contains(string(mainData), "DIRTY-WORKTREE") {
			t.Fatalf("candidate snapshot main = %q, %v", mainData, err)
		}
		if !strings.Contains(res.text, "internal/example/candidate.go\n") {
			t.Fatalf("candidate manifest missing new file:\n%s", res.text)
		}
	})

	t.Run("rejects invalid and mismatched expected revision", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		short := fixture.rev[:12]
		res, err := runSnapshotPrepare(t, snapshotFixture{repo: fixture.repo, rev: short, files: fixture.files}, "")
		if err == nil || !strings.Contains(res.output, "full lowercase commit SHA") {
			t.Fatalf("short revision result = %v\n%s", err, res.output)
		}
		writeFixtureFile(t, filepath.Join(fixture.repo, "README.md"), "# Changed\n", 0o644)
		next := commitFixture(t, fixture.repo, "next")
		res, err = runSnapshotPrepare(t, snapshotFixture{repo: fixture.repo, rev: fixture.rev, files: fixture.files}, "")
		if err == nil || !strings.Contains(res.output, "does not match --expected-rev") {
			t.Fatalf("mismatched revision (HEAD %s) result = %v\n%s", next, err, res.output)
		}
	})

	t.Run("rejects missing required path", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		if err := os.RemoveAll(filepath.Join(fixture.repo, "pkg")); err != nil {
			t.Fatalf("remove pkg: %v", err)
		}
		rev := commitFixture(t, fixture.repo, "remove pkg")
		res, err := runSnapshotPrepare(t, snapshotFixture{repo: fixture.repo, rev: rev, files: fixture.files}, "")
		if err == nil || !strings.Contains(res.output, "required source path missing: pkg") {
			t.Fatalf("missing path result = %v\n%s", err, res.output)
		}
	})

	t.Run("rejects tracked symlink and gitlink entries before archive", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		if err := os.Symlink("/etc/passwd", filepath.Join(fixture.repo, "docs", "outside-link")); err != nil {
			t.Fatalf("create symlink: %v", err)
		}
		rev := commitFixture(t, fixture.repo, "tracked symlink")
		res, err := runSnapshotPrepare(t, snapshotFixture{repo: fixture.repo, rev: rev, files: fixture.files}, "")
		if err == nil || !strings.Contains(res.output, "unsupported Git tree entry") {
			t.Fatalf("tracked symlink result = %v\n%s", err, res.output)
		}

		fixture = newSnapshotFixture(t)
		runFixtureGit(t, fixture.repo, "update-index", "--add", "--cacheinfo", "160000,"+fixture.rev+",vendor/submodule")
		runFixtureGit(t, fixture.repo, "-c", "user.name=d06r", "-c", "user.email=d06r@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "gitlink")
		rev = runFixtureGit(t, fixture.repo, "rev-parse", "HEAD")
		res, err = runSnapshotPrepare(t, snapshotFixture{repo: fixture.repo, rev: rev, files: fixture.files}, "")
		if err == nil || !strings.Contains(res.output, "unsupported Git tree entry") {
			t.Fatalf("gitlink result = %v\n%s", err, res.output)
		}
	})

	t.Run("rejects tracked sensitive filename", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		writeFixtureFile(t, filepath.Join(fixture.repo, "configs", "credentials.json"), "{\"not\":\"real\"}\n", 0o600)
		rev := commitFixture(t, fixture.repo, "sensitive file")
		res, err := runSnapshotPrepare(t, snapshotFixture{repo: fixture.repo, rev: rev, files: fixture.files}, "")
		if err == nil || !strings.Contains(res.output, "sensitive-looking file name") {
			t.Fatalf("sensitive tracked result = %v\n%s", err, res.output)
		}
	})

	t.Run("rejects mismatched sensitive binary symlink and disallowed patches", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		// Patch with unrelated context cannot apply.
		badApply := filepath.Join(t.TempDir(), "bad-apply.patch")
		writeFixtureFile(t, badApply, "diff --git a/internal/example/example.go b/internal/example/example.go\n--- a/internal/example/example.go\n+++ b/internal/example/example.go\n@@ -1,3 +1,3 @@\n package example\n \n-const Base = \"missing\"\n+const Base = \"x\"\n", 0o600)
		res, err := runSnapshotPrepare(t, fixture, badApply)
		if err == nil || !strings.Contains(res.output, "does not apply") {
			t.Fatalf("mismatched patch result = %v\n%s", err, res.output)
		}
		// Generate authentic patches for sensitive path, disallowed path, and symlink.
		sensitivePatch := fixturePatch(t, fixture, func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "configs", "credentials.json"), "{\"fake\":true}\n", 0o600)
		})
		res, err = runSnapshotPrepare(t, fixture, sensitivePatch)
		if err == nil || !strings.Contains(res.output, "sensitive-looking file name") {
			t.Fatalf("sensitive patch result = %v\n%s", err, res.output)
		}
		disallowedPatch := fixturePatch(t, fixture, func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "other", "evil.go"), "package other\n", 0o644)
		})
		res, err = runSnapshotPrepare(t, fixture, disallowedPatch)
		if err == nil || !strings.Contains(res.output, "outside permitted source roots") {
			t.Fatalf("disallowed path patch result = %v\n%s", err, res.output)
		}
		symlinkPatch := fixturePatch(t, fixture, func(repo string) {
			if err := os.Symlink("../../outside", filepath.Join(repo, "internal", "example", "escape-link")); err != nil {
				t.Fatalf("create patch symlink: %v", err)
			}
		})
		res, err = runSnapshotPrepare(t, fixture, symlinkPatch)
		if err == nil || !strings.Contains(res.output, "unsupported symlink or special file") {
			t.Fatalf("symlink patch result = %v\n%s", err, res.output)
		}
		binaryPatch := filepath.Join(t.TempDir(), "binary.patch")
		writeFixtureFile(t, binaryPatch, "diff --git a/internal/example/blob.bin b/internal/example/blob.bin\nnew file mode 100644\nGIT binary patch\nliteral 1\nA\n", 0o600)
		res, err = runSnapshotPrepare(t, fixture, binaryPatch)
		if err == nil || !strings.Contains(res.output, "binary changes") {
			t.Fatalf("binary patch result = %v\n%s", err, res.output)
		}
	})
}

func TestD06RSnapshotContextAllowlistAndMarkerIsolation(t *testing.T) {
	fixture := newSnapshotFixture(t)
	const marker = "D06R-FAKE-SECRET-MARKER-NOT-REAL"
	writeFixtureFile(t, filepath.Join(fixture.repo, "deploy", "ignored-marker-credentials.json"), marker+"\n", 0o600)
	writeFixtureFile(t, filepath.Join(fixture.repo, "ignored-marker.env"), marker+"\n", 0o600)
	writeFixtureFile(t, filepath.Join(fixture.repo, "internal", "ignored-marker.txt"), marker+"\n", 0o600)
	writeFixtureFile(t, filepath.Join(fixture.repo, "go.work"), "go 1.26.12\nuse ./nonexistent\n", 0o644)

	root := deploymentTestRepoRoot(t)
	work := filepath.Join(t.TempDir(), "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	script := `set -euo pipefail
source "$RBEE_SNAP_SCRIPT"
snapshot_prepare "$RBEE_REPO" "$RBEE_REV" "" "$RBEE_WORK"
snapshot_copy_context "$RBEE_SNAPSHOT_DIR" "$RBEE_WORK/context" "$RBEE_WORK/context-manifest.txt"
printf 'SNAP=%s\n' "$RBEE_SNAPSHOT_DIR"
cat "$RBEE_WORK/context-manifest.txt"
`
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(),
		"RBEE_SNAP_SCRIPT="+filepath.Join(root, "deploy", "snapshot.sh"),
		"RBEE_REPO="+fixture.repo,
		"RBEE_REV="+fixture.rev,
		"RBEE_WORK="+work,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("context snapshot failed: %v\n%s", err, output)
	}
	lines := strings.Split(string(output), "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "SNAP=") {
		t.Fatalf("unexpected context output: %s", output)
	}
	snapshotDir := strings.TrimPrefix(lines[0], "SNAP=")
	contextDir := filepath.Join(work, "context")
	contextManifest := strings.Join(lines[1:], "\n")
	for _, required := range []string{"go.mod\n", "cmd/rbee/main.go\n", "deploy/Dockerfile\n", "deploy/build-container.sh\n", "docs/readme.md\n"} {
		if !strings.Contains(contextManifest, required) {
			t.Fatalf("context manifest missing %q:\n%s", strings.TrimSpace(required), contextManifest)
		}
	}
	for _, forbidden := range []string{".gitignore", "go.work", "ignored-marker-credentials.json", "ignored-marker.env", "ignored-marker.txt"} {
		if strings.Contains(contextManifest, forbidden) {
			t.Fatalf("context manifest contains forbidden path %q:\n%s", forbidden, contextManifest)
		}
	}
	for _, dir := range []string{snapshotDir, contextDir} {
		for _, path := range treePaths(t, dir) {
			data, err := os.ReadFile(filepath.Join(dir, path))
			if err != nil {
				t.Fatalf("read %s/%s: %v", dir, path, err)
			}
			if strings.Contains(string(data), marker) {
				t.Fatalf("safe fake marker leaked into %s/%s", dir, path)
			}
		}
	}
	info, err := os.Stat(filepath.Join(contextDir, "autobuild.sh"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("context lost executable mode: %v, %v", info, err)
	}

	// Direct context helper calls must also reject a fabricated symlink or
	// sensitive filename even when the caller bypasses snapshot_prepare.
	fabricated := filepath.Join(t.TempDir(), "fabricated")
	copyTreeForTest(t, snapshotDir, fabricated)
	if err := os.Symlink("/etc/passwd", filepath.Join(fabricated, "docs", "fabricated-link")); err != nil {
		t.Fatalf("create fabricated symlink: %v", err)
	}
	rejectScript := `set -euo pipefail
source "$RBEE_SNAP_SCRIPT"
snapshot_copy_context "$RBEE_SRC" "$RBEE_DST" "$RBEE_DST_MANIFEST"
`
	cmd = exec.Command("bash", "-c", rejectScript)
	cmd.Env = append(os.Environ(),
		"RBEE_SNAP_SCRIPT="+filepath.Join(root, "deploy", "snapshot.sh"),
		"RBEE_SRC="+fabricated,
		"RBEE_DST="+filepath.Join(t.TempDir(), "context"),
		"RBEE_DST_MANIFEST="+filepath.Join(t.TempDir(), "manifest.txt"),
	)
	output, err = cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "unsupported symlink or special file") {
		t.Fatalf("fabricated symlink context result = %v\n%s", err, output)
	}

	fabricated = filepath.Join(t.TempDir(), "fabricated")
	copyTreeForTest(t, snapshotDir, fabricated)
	writeFixtureFile(t, filepath.Join(fabricated, "deploy", "credentials.json"), "{\"safe\":\"fixture\"}\n", 0o600)
	cmd = exec.Command("bash", "-c", rejectScript)
	cmd.Env = append(os.Environ(),
		"RBEE_SNAP_SCRIPT="+filepath.Join(root, "deploy", "snapshot.sh"),
		"RBEE_SRC="+fabricated,
		"RBEE_DST="+filepath.Join(t.TempDir(), "context"),
		"RBEE_DST_MANIFEST="+filepath.Join(t.TempDir(), "manifest.txt"),
	)
	output, err = cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "sensitive-looking file name") {
		t.Fatalf("fabricated sensitive context result = %v\n%s", err, output)
	}
}

func copyTreeForTest(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, info.Mode().Perm()); err != nil {
			return err
		}
		return os.Chmod(target, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copy tree %s -> %s: %v", src, dst, err)
	}
}

func runFixtureBuild(t *testing.T, fixture snapshotFixture, outputDir string, extraArgs []string, env ...string) (string, error) {
	t.Helper()
	args := append([]string{"--expected-rev", fixture.rev, "--output", outputDir}, extraArgs...)
	cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build.sh"), args...)
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func manifestField(t *testing.T, path, key string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest %s: %v", path, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if prefix, value, ok := strings.Cut(line, "="); ok && prefix == key {
			return value
		}
	}
	t.Fatalf("manifest %s missing key %s", path, key)
	return ""
}

func TestD06RBuildScriptSnapshotIsolationAndNegatives(t *testing.T) {
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("go toolchain is required for build fixture tests: %v", err)
	}
	versionCmd := exec.Command(goPath, "env", "GOVERSION")
	versionOut, err := versionCmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(versionOut)) != "go1.26.12" {
		t.Skipf("build fixture requires Go 1.26.12 on PATH (got %q, %v)", strings.TrimSpace(string(versionOut)), err)
	}

	t.Run("clean release isolates caller env ignored and ancestor workspaces", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		writeFixtureFile(t, filepath.Join(fixture.repo, "go.work"), "go 1.26.12\nuse ./missing-caller-workspace\n", 0o644)
		writeFixtureFile(t, filepath.Join(fixture.repo, "ignored-marker-extra.txt"), "IGNORED\n", 0o600)
		ancestorTmp := t.TempDir()
		writeFixtureFile(t, filepath.Join(ancestorTmp, "go.work"), "go 1.26.12\nuse ./missing-ancestor-workspace\n", 0o644)
		writeFixtureFile(t, filepath.Join(ancestorTmp, "bad-go-env"), "GOFLAGS=-tags=hostile\n", 0o600)
		outDir := filepath.Join(t.TempDir(), "release-out")
		output, err := runFixtureBuild(t, fixture, outDir, nil,
			"TMPDIR="+ancestorTmp,
			"GOWORK="+filepath.Join(ancestorTmp, "go.work"),
			"GOENV="+filepath.Join(ancestorTmp, "bad-go-env"),
			"GOFLAGS=-tags=hostile",
			"GOTOOLCHAIN=go1.26.10",
			"GOPROXY=https://invalid.example",
		)
		if err != nil {
			t.Fatalf("clean release build failed: %v\n%s", err, output)
		}
		if got := manifestField(t, filepath.Join(outDir, "build-manifest.txt"), "build_mode"); got != "release-clean" {
			t.Fatalf("build_mode = %q, want release-clean", got)
		}
		for key, want := range map[string]string{
			"source_base_rev":        fixture.rev,
			"candidate_patch_sha256": "none",
			"go_work":                "off",
			"go_env":                 "disabled",
			"go_flags":               "unset",
			"go_proxy":               "off",
			"go_sumdb":               "sum.golang.org",
		} {
			if got := manifestField(t, filepath.Join(outDir, "build-manifest.txt"), key); got != want {
				t.Fatalf("%s = %q, want %q", key, got, want)
			}
		}
		if data, err := os.ReadFile(filepath.Join(outDir, "source-manifest.txt")); err != nil || strings.Contains(string(data), "go.work") || strings.Contains(string(data), "ignored-marker") {
			t.Fatalf("build source manifest consumed ignored caller files: %v\n%s", err, data)
		}
		runOut, err := exec.Command(filepath.Join(outDir, "rbee")).CombinedOutput()
		if err != nil || strings.TrimSpace(string(runOut)) != "base" {
			t.Fatalf("fixture rbee output = %q, %v", runOut, err)
		}
		check := exec.Command("sha256sum", "-c", "SHA256SUMS")
		check.Dir = outDir
		if checkOut, checkErr := check.CombinedOutput(); checkErr != nil {
			t.Fatalf("SHA256SUMS check failed: %v\n%s", checkErr, checkOut)
		}
	})

	t.Run("dirty release rejects without output", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		writeFixtureFile(t, filepath.Join(fixture.repo, "internal/example/untracked.go"), "package example\nconst Untracked = 1\n", 0o644)
		outDir := filepath.Join(t.TempDir(), "dirty-out")
		output, err := runFixtureBuild(t, fixture, outDir, nil)
		if err == nil || !strings.Contains(output, "requires a clean worktree") {
			t.Fatalf("dirty release result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("rejected build left output path: %v", statErr)
		}
	})

	t.Run("candidate build consumes patch and ignores dirty caller tree", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		patchPath := fixturePatch(t, fixture, func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "cmd/rbee/main.go"), "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"candidate\") }\n", 0o644)
			writeFixtureFile(t, filepath.Join(repo, "internal/example/candidate.go"), "package example\n\nconst CandidateAdded = \"yes\"\n", 0o644)
		})
		patchBytes, err := os.ReadFile(patchPath)
		if err != nil {
			t.Fatalf("read candidate patch: %v", err)
		}
		patchHash := sha256.Sum256(patchBytes)
		writeFixtureFile(t, filepath.Join(fixture.repo, "cmd/rbee/main.go"), "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"DIRTY\") }\n", 0o644)
		writeFixtureFile(t, filepath.Join(fixture.repo, "internal/example/untracked.go"), "package example\nfunc Broken( {\n", 0o644)
		writeFixtureFile(t, filepath.Join(fixture.repo, "go.work"), "go 1.26.12\nuse ./missing\n", 0o644)
		outDir := filepath.Join(t.TempDir(), "candidate-out")
		output, err := runFixtureBuild(t, fixture, outDir, []string{"--candidate-patch", patchPath})
		if err != nil {
			t.Fatalf("candidate build failed: %v\n%s", err, output)
		}
		manifestPath := filepath.Join(outDir, "build-manifest.txt")
		if got := manifestField(t, manifestPath, "build_mode"); got != "candidate-snapshot" {
			t.Fatalf("build_mode = %q", got)
		}
		if got := manifestField(t, manifestPath, "candidate_patch_sha256"); got != hex.EncodeToString(patchHash[:]) {
			t.Fatalf("candidate patch sha = %q", got)
		}
		sourceData, err := os.ReadFile(filepath.Join(outDir, "source-manifest.txt"))
		if err != nil {
			t.Fatalf("read source manifest: %v", err)
		}
		if !strings.Contains(string(sourceData), "internal/example/candidate.go") || strings.Contains(string(sourceData), "untracked.go") || strings.Contains(string(sourceData), "go.work") {
			t.Fatalf("candidate source manifest mismatch:\n%s", sourceData)
		}
		runOut, err := exec.Command(filepath.Join(outDir, "rbee")).CombinedOutput()
		if err != nil || strings.TrimSpace(string(runOut)) != "candidate" {
			t.Fatalf("candidate rbee output = %q, %v", runOut, err)
		}
		manifestHash := sha256.Sum256(sourceData)
		if got := manifestField(t, manifestPath, "source_manifest_sha256"); got != hex.EncodeToString(manifestHash[:]) {
			t.Fatalf("source manifest sha = %q, want recorded %q", hex.EncodeToString(manifestHash[:]), got)
		}
	})

	t.Run("wrong revision wrong toolchain and unsafe outputs reject", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		writeFixtureFile(t, filepath.Join(fixture.repo, "README.md"), "# Different revision\n", 0o644)
		commitFixture(t, fixture.repo, "newer revision")
		outDir := filepath.Join(t.TempDir(), "wrong-rev-out")
		cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build.sh"), "--expected-rev", fixture.rev, "--output", outDir)
		cmd.Env = os.Environ()
		firstOut, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(firstOut), "does not match --expected-rev") {
			t.Fatalf("wrong revision result = %v\n%s", err, firstOut)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("wrong revision left output: %v", statErr)
		}
		// Restore HEAD to the fixture revision before testing the remaining
		// script checks against a clean tree.
		runFixtureGit(t, fixture.repo, "reset", "--hard", "-q", fixture.rev)

		binDir := t.TempDir()
		wrapper := fmt.Sprintf("#!/usr/bin/env bash\nif [ \"$1\" = env ] && [ \"$2\" = GOVERSION ]; then echo go1.25.0; exit 0; fi\nexec %q \"$@\"\n", goPath)
		writeFixtureFile(t, filepath.Join(binDir, "go"), wrapper, 0o755)
		outDir = filepath.Join(t.TempDir(), "wrong-go-out")
		output, err := runFixtureBuild(t, fixture, outDir, nil, "PATH="+binDir+":"+os.Getenv("PATH"))
		if err == nil || !strings.Contains(output, "expected go1.26.12") {
			t.Fatalf("wrong toolchain result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("wrong toolchain left output: %v", statErr)
		}

		insideOut := filepath.Join(fixture.repo, "out-inside")
		output, err = runFixtureBuild(t, fixture, insideOut, nil)
		if err == nil || !strings.Contains(output, "outside the source tree") {
			t.Fatalf("inside output result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(insideOut); !os.IsNotExist(statErr) {
			t.Fatalf("inside output was created: %v", statErr)
		}
		linkParent := t.TempDir()
		targetDir := filepath.Join(t.TempDir(), "target")
		if err := os.Mkdir(targetDir, 0o700); err != nil {
			t.Fatalf("mkdir target: %v", err)
		}
		linkPath := filepath.Join(linkParent, "out-link")
		if err := os.Symlink(targetDir, linkPath); err != nil {
			t.Fatalf("symlink output: %v", err)
		}
		output, err = runFixtureBuild(t, fixture, linkPath, nil)
		if err == nil || !strings.Contains(output, "must not be a symlink") {
			t.Fatalf("symlink output result = %v\n%s", err, output)
		}
		nonEmpty := filepath.Join(t.TempDir(), "nonempty")
		writeFixtureFile(t, filepath.Join(nonEmpty, "keep.txt"), "keep\n", 0o644)
		output, err = runFixtureBuild(t, fixture, nonEmpty, nil)
		if err == nil || !strings.Contains(output, "must be empty") {
			t.Fatalf("nonempty output result = %v\n%s", err, output)
		}
		if data, readErr := os.ReadFile(filepath.Join(nonEmpty, "keep.txt")); readErr != nil || string(data) != "keep\n" {
			t.Fatalf("nonempty output was modified: %q, %v", data, readErr)
		}
	})
}

func writeFakeDocker(t *testing.T, dir string) string {
	t.Helper()
	script := `#!/usr/bin/env bash
set -u
printf '%s\n' "$*" >> "$FAKE_DOCKER_LOG"
cmd="${1:-}"; shift || true
case "$cmd" in
  context)
    [ "${1:-}" = "show" ] || exit 1
    echo "default"
    exit 0
    ;;
  version)
    case "$*" in
      *Client.Version*) echo "29.9.2-ce" ;;
      *Server.Version*) echo "29.9.2-ce" ;;
      *) echo "29.9.2-ce" ;;
    esac
    exit 0
    ;;
  buildx)
    case "${1:-}" in
      version) echo "github.com/docker/buildx 0.38.1 v0.38.1" ;;
      inspect)
        printf 'Name:          default\nDriver:        docker\n\nNodes:\nName:             default\nEndpoint:         default\nStatus:           running\nBuildKit version: v0.34.0\n'
        ;;
      *) exit 1 ;;
    esac
    exit 0
    ;;
  image)
    sub="${1:-}"; shift || true
    [ "$sub" = "inspect" ] || exit 1
    fmt=""; target=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --format) fmt="${2:-}"; shift 2 ;;
        --format=*) fmt="${1#--format=}"; shift ;;
        --*) shift ;;
        *) target="$1"; shift ;;
      esac
    done
    base_id="sha256:3ea06e4cb95e726ea6c6cc4377570ac4c4050d78710004cbd631ca809daf7e8e"
    case "$target" in
      "$FAKE_IMAGE_TAG"|"$FAKE_IMAGE_TAG-build")
        echo "Error response from daemon: No such image: $target:latest" >&2
        exit 1
        ;;
    esac
    case "$fmt" in
      *'.Id'*) echo "$base_id" ;;
      *Os*Architecture*) echo "linux/amd64" ;;
      *RepoDigests*) echo '["alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b"]' ;;
      *) echo "$base_id" ;;
    esac
    exit 0
    ;;
  build)
    for last in "$@"; do :; done
    if [ -n "${FAKE_CONTEXT_LOG:-}" ]; then
      find "$last" -type f -printf '%P\n' | LC_ALL=C sort > "$FAKE_CONTEXT_LOG"
    fi
    if [ "${FAKE_DOCKER_BUILD_FAIL:-0}" = "1" ]; then
      echo "fake docker build failure" >&2
      exit 1
    fi
    exit 0
    ;;
  rmi|run|rm|create|export|tag|history)
    exit 0
    ;;
  *)
    exit 1
    ;;
esac
`
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod fake docker: %v", err)
	}
	return path
}

func TestD06RBuildContainerRejectsBeforeDockerAndFailureReceipt(t *testing.T) {
	requireDeployBuildTools(t)

	t.Run("sensitive patch rejected before any Docker access", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		sensitivePatch := fixturePatch(t, fixture, func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "deploy", "credentials.json"), "{\"fabricated\":true}\n", 0o600)
		})
		fakeBin := t.TempDir()
		writeFakeDocker(t, fakeBin)
		dockerLog := filepath.Join(t.TempDir(), "docker.log")
		contextLog := filepath.Join(t.TempDir(), "context.log")
		outDir := filepath.Join(t.TempDir(), "container-out")
		tag := uniqueContainerTestTag(t, "d06r-fake-tag")
		cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build-container.sh"),
			"--expected-rev", fixture.rev,
			"--image-tag", tag,
			"--output-dir", outDir,
			"--candidate-patch", sensitivePatch,
		)
		cmd.Env = append(os.Environ(),
			"PATH="+fakeBin+":"+os.Getenv("PATH"),
			"FAKE_DOCKER_LOG="+dockerLog,
			"FAKE_CONTEXT_LOG="+contextLog,
			"FAKE_IMAGE_TAG="+tag,
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), "sensitive-looking file name") {
			t.Fatalf("sensitive container patch result = %v\n%s", err, output)
		}
		if data, readErr := os.ReadFile(dockerLog); readErr == nil && len(data) != 0 {
			t.Fatalf("Docker was accessed before sensitive patch rejection: %s", data)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("rejected container build left output dir: %v", statErr)
		}
	})

	t.Run("build failure marks output failed and preserves no receipt", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		const marker = "D06R-CONTEXT-FAKE-MARKER-NOT-REAL"
		writeFixtureFile(t, filepath.Join(fixture.repo, "deploy", "ignored-marker-credentials.json"), marker+"\n", 0o600)
		writeFixtureFile(t, filepath.Join(fixture.repo, "go.work"), "go 1.26.12\nuse ./missing\n", 0o644)
		fakeBin := t.TempDir()
		writeFakeDocker(t, fakeBin)
		dockerLog := filepath.Join(t.TempDir(), "docker.log")
		contextLog := filepath.Join(t.TempDir(), "context.log")
		outDir := filepath.Join(t.TempDir(), "container-out")
		tag := uniqueContainerTestTag(t, "d06r-fake-tag")
		cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build-container.sh"),
			"--expected-rev", fixture.rev,
			"--image-tag", tag,
			"--output-dir", outDir,
		)
		cmd.Env = append(os.Environ(),
			"PATH="+fakeBin+":"+os.Getenv("PATH"),
			"FAKE_DOCKER_LOG="+dockerLog,
			"FAKE_CONTEXT_LOG="+contextLog,
			"FAKE_IMAGE_TAG="+tag,
			"FAKE_DOCKER_BUILD_FAIL=1",
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), "container build stage failed") {
			t.Fatalf("failing container build result = %v\n%s", err, output)
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "FAILED")); statErr != nil {
			t.Fatalf("failed container build missing FAILED marker: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "container-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("failed container build left a receipt: %v", statErr)
		}
		for _, artifact := range []string{"rbee", "rbee-deploy", "smoke.log", "source-manifest.txt"} {
			if _, statErr := os.Stat(filepath.Join(outDir, artifact)); !os.IsNotExist(statErr) {
				t.Fatalf("failed container build left artifact %s", artifact)
			}
		}
		contextData, err := os.ReadFile(contextLog)
		if err != nil {
			t.Fatalf("read context log: %v", err)
		}
		if strings.Contains(string(contextData), "credentials.json") || strings.Contains(string(contextData), "go.work") {
			t.Fatalf("context log contains ignored/secret caller path:\n%s", contextData)
		}
		logData, err := os.ReadFile(dockerLog)
		if err != nil {
			t.Fatalf("read docker log: %v", err)
		}
		if !strings.Contains(string(logData), "build ") || strings.Contains(string(logData), "rmi ") || strings.Contains(string(logData), "tag ") {
			t.Fatalf("expected build attempt and no forced removal/publication in docker log:\n%s", logData)
		}
		failedData, readErr := os.ReadFile(filepath.Join(outDir, "FAILED"))
		if readErr != nil || !strings.Contains(string(failedData), "failed") {
			t.Fatalf("failed marker content = %q, %v", failedData, readErr)
		}
	})

	t.Run("existing image tag rejected without cleanup or output", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		fakeBin := t.TempDir()
		// Fake docker answers image inspect for every query, simulating an
		// already-owned tag and base images being present.
		script := "#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> \"$FAKE_DOCKER_LOG\"\ncase \"${1:-}\" in\n  context) echo default ;;\n  version) echo 29.9.2-ce ;;\n  buildx) if [ \"${2:-}\" = version ]; then echo \"github.com/docker/buildx 0.38.1 v0.38.1\"; else printf 'Name: default\\nDriver: docker\\n\\nNodes:\\nName: default\\nEndpoint: default\\nStatus: running\\nBuildKit version: v0.34.0\\n'; fi ;;\nesac\nexit 0\n"
		writeFixtureFile(t, filepath.Join(fakeBin, "docker"), script, 0o755)
		dockerLog := filepath.Join(t.TempDir(), "docker.log")
		outDir := filepath.Join(t.TempDir(), "container-out")
		tag := uniqueContainerTestTag(t, "d06r-existing-tag")
		cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build-container.sh"),
			"--expected-rev", fixture.rev,
			"--image-tag", tag,
			"--output-dir", outDir,
		)
		cmd.Env = append(os.Environ(),
			"PATH="+fakeBin+":"+os.Getenv("PATH"),
			"FAKE_DOCKER_LOG="+dockerLog,
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), "image tag already exists") {
			t.Fatalf("existing tag result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("existing tag rejection left output: %v", statErr)
		}
		logData, _ := os.ReadFile(dockerLog)
		if strings.Contains(string(logData), "rmi ") {
			t.Fatalf("existing tag rejection removed tags: %s", logData)
		}
	})
}
