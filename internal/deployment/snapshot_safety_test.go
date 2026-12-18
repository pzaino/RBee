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
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func gitTreePaths(t *testing.T, repo, rev string) []string {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "ls-tree", "-r", "-z", "--name-only", rev)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-tree %s: %v", rev, err)
	}
	raw := strings.TrimSuffix(string(out), "\x00")
	if raw == "" {
		return nil
	}
	paths := strings.Split(raw, "\x00")
	sort.Strings(paths)
	return paths
}

func assertSnapshotFileSet(t *testing.T, snapshot string, expected []string) {
	t.Helper()
	actual := treePaths(t, snapshot)
	sort.Strings(actual)
	if strings.Join(actual, "\n") != strings.Join(expected, "\n") {
		t.Fatalf("snapshot file set mismatch:\nactual:\n%s\nexpected:\n%s",
			strings.Join(actual, "\n"), strings.Join(expected, "\n"))
	}
}

func TestD07SnapshotCanonicalTreeIgnoresAttributesAndReplacementRefs(t *testing.T) {
	t.Run("export attributes cannot omit or substitute tracked files", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		writeFixtureFile(t, filepath.Join(fixture.repo, ".gitattributes"), strings.Join([]string{
			"docs/readme.md export-ignore",
			"docs/subst.txt export-subst",
		}, "\n")+"\n", 0o644)
		writeFixtureFile(t, filepath.Join(fixture.repo, "docs", "subst.txt"), "commit=$Format:%H$\n", 0o644)
		fixture.rev = commitFixture(t, fixture.repo, "add attributes and substitution marker")

		infoAttrs := filepath.Join(fixture.repo, ".git", "info", "attributes")
		writeFixtureFile(t, infoAttrs, "internal/example/example.go export-ignore\ncmd/rbee/main.go export-subst\n", 0o644)
		externalAttrs := filepath.Join(t.TempDir(), "external-attributes")
		writeFixtureFile(t, externalAttrs, "pkg/example/example.go export-ignore\n", 0o644)
		runFixtureGit(t, fixture.repo, "config", "core.attributesFile", externalAttrs)

		res, err := runSnapshotPrepare(t, fixture, "")
		if err != nil {
			t.Fatalf("snapshot with hostile attributes failed: %v\n%s", err, res.output)
		}
		expected := gitTreePaths(t, fixture.repo, fixture.rev)
		assertSnapshotFileSet(t, res.dir, expected)
		for _, required := range []string{
			"internal/example/example.go",
			"cmd/rbee/main.go",
			"pkg/example/example.go",
			"docs/readme.md",
			"docs/subst.txt",
			".gitattributes",
		} {
			if _, err := os.Stat(filepath.Join(res.dir, required)); err != nil {
				t.Fatalf("attribute-filtered file %s missing from snapshot: %v", required, err)
			}
		}
		subst, err := os.ReadFile(filepath.Join(res.dir, "docs", "subst.txt"))
		if err != nil || string(subst) != "commit=$Format:%H$\n" {
			t.Fatalf("export-subst modified snapshot bytes: %q, %v", subst, err)
		}
		example, err := os.ReadFile(filepath.Join(res.dir, "internal", "example", "example.go"))
		if err != nil || !strings.Contains(string(example), `const Base = "base"`) {
			t.Fatalf("export-ignore omitted or changed tracked base file: %q, %v", example, err)
		}
	})

	t.Run("replacement refs do not alter canonical materialisation", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		base := fixture.rev
		writeFixtureFile(t, filepath.Join(fixture.repo, "internal", "example", "example.go"), "package example\n\nconst Base = \"replaced\"\n", 0o644)
		replacement := commitFixture(t, fixture.repo, "replacement target")
		runFixtureGit(t, fixture.repo, "reset", "--hard", "-q", base)
		runFixtureGit(t, fixture.repo, "replace", base, replacement)

		res, err := runSnapshotPrepare(t, fixture, "")
		if err != nil {
			t.Fatalf("snapshot under replacement ref failed: %v\n%s", err, res.output)
		}
		data, err := os.ReadFile(filepath.Join(res.dir, "internal", "example", "example.go"))
		if err != nil || !strings.Contains(string(data), `const Base = "base"`) || strings.Contains(string(data), "replaced") {
			t.Fatalf("snapshot consumed replacement ref bytes: %q, %v", data, err)
		}
		assertSnapshotFileSet(t, res.dir, gitTreePaths(t, fixture.repo, base))
	})

	t.Run("caller git environment and index overrides are isolated", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		other := newSnapshotFixture(t)
		writeFixtureFile(t, filepath.Join(other.repo, "internal", "example", "example.go"), "package example\n\nconst Base = \"hostile\"\n", 0o644)
		commitFixture(t, other.repo, "hostile tree")
		hostileConfig := filepath.Join(t.TempDir(), "hostile-gitconfig")
		writeFixtureFile(t, hostileConfig, "[core]\n\tattributesFile = /nonexistent\n", 0o600)

		res, err := runSnapshotPrepare(t, fixture, "",
			"GIT_DIR="+filepath.Join(other.repo, ".git"),
			"GIT_WORK_TREE="+other.repo,
			"GIT_INDEX_FILE="+filepath.Join(other.repo, ".git", "index"),
			"GIT_OBJECT_DIRECTORY="+filepath.Join(other.repo, ".git", "objects"),
			"GIT_ALTERNATE_OBJECT_DIRECTORIES="+filepath.Join(other.repo, ".git", "objects"),
			"GIT_CONFIG_GLOBAL="+hostileConfig,
			"GIT_CONFIG_PARAMETERS='core.attributesFile=/nonexistent'",
			"GIT_REPLACE_REF_BASE=refs/heads/hostile",
		)
		if err != nil {
			t.Fatalf("snapshot with hostile Git environment failed: %v\n%s", err, res.output)
		}
		data, err := os.ReadFile(filepath.Join(res.dir, "internal", "example", "example.go"))
		if err != nil || !strings.Contains(string(data), `const Base = "base"`) || strings.Contains(string(data), "hostile") {
			t.Fatalf("snapshot consumed hostile Git environment: %q, %v", data, err)
		}
		assertSnapshotFileSet(t, res.dir, gitTreePaths(t, fixture.repo, fixture.rev))
	})

	t.Run("tree inventory producer failure cannot silently truncate snapshot", func(t *testing.T) {
		requireDeployBuildTools(t)
		fixture := newSnapshotFixture(t)
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Skipf("git required: %v", err)
		}
		if !filepath.IsAbs(realGit) {
			realGit, err = filepath.Abs(realGit)
			if err != nil {
				t.Fatalf("resolve git path: %v", err)
			}
		}
		shimDir := t.TempDir()
		shim := filepath.Join(shimDir, "git")
		writeFixtureFile(t, shim, "#!/usr/bin/env bash\ncase \" $* \" in\n  *\" ls-tree \"*) echo 'simulated ls-tree failure' >&2; exit 1 ;;\nesac\nexec "+realGit+" \"$@\"\n", 0o755)
		res, err := runSnapshotPrepare(t, fixture, "", "PATH="+shimDir+":"+os.Getenv("PATH"))
		if err == nil || !strings.Contains(res.output, "failed to enumerate canonical Git tree") {
			t.Fatalf("failed inventory producer result = %v\n%s", err, res.output)
		}
	})
}

func TestD07SnapshotPatchMetadataAndPreimageSafety(t *testing.T) {
	t.Run("valid rename and deletion patches round-trip resultant tree", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		renamePatch := fixturePatch(t, fixture, func(repo string) {
			if err := os.Rename(filepath.Join(repo, "internal", "example", "example.go"), filepath.Join(repo, "internal", "example", "renamed.go")); err != nil {
				t.Fatalf("rename fixture file: %v", err)
			}
		})
		res, err := runSnapshotPrepare(t, fixture, renamePatch)
		if err != nil {
			t.Fatalf("valid rename patch failed: %v\n%s", err, res.output)
		}
		if _, err := os.Stat(filepath.Join(res.dir, "internal", "example", "example.go")); !os.IsNotExist(err) {
			t.Fatalf("renamed source path still present: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(res.dir, "internal", "example", "renamed.go"))
		if err != nil || !strings.Contains(string(data), `const Base = "base"`) {
			t.Fatalf("renamed target content = %q, %v", data, err)
		}

		fixture = newSnapshotFixture(t)
		deletePatch := fixturePatch(t, fixture, func(repo string) {
			if err := os.Remove(filepath.Join(repo, "deploy", "configs", "example.json")); err != nil {
				t.Fatalf("delete fixture file: %v", err)
			}
		})
		res, err = runSnapshotPrepare(t, fixture, deletePatch)
		if err != nil {
			t.Fatalf("valid deletion patch failed: %v\n%s", err, res.output)
		}
		if _, err := os.Stat(filepath.Join(res.dir, "deploy", "configs", "example.json")); !os.IsNotExist(err) {
			t.Fatalf("deleted path still present: %v", err)
		}
	})

	t.Run("full-index preimage and postimage mismatches reject", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		patchPath := fixturePatch(t, fixture, func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "internal", "example", "example.go"), "package example\n\nconst Base = \"changed\"\n", 0o644)
		})
		baseOID := runFixtureGit(t, fixture.repo, "rev-parse", fixture.rev+":internal/example/example.go")
		data, err := os.ReadFile(patchPath)
		if err != nil {
			t.Fatalf("read patch: %v", err)
		}
		badOld := strings.Replace(string(data), "index "+baseOID+"..", "index "+strings.Repeat("1", len(baseOID))+"..", 1)
		if badOld == string(data) {
			t.Fatalf("could not locate full-index preimage line in patch:\n%s", data)
		}
		badOldPath := filepath.Join(t.TempDir(), "bad-old.patch")
		writeFixtureFile(t, badOldPath, badOld, 0o600)
		res, err := runSnapshotPrepare(t, fixture, badOldPath)
		if err == nil || !strings.Contains(res.output, "preimage mismatch") {
			t.Fatalf("mismatched full-index preimage result = %v\n%s", err, res.output)
		}

		// Tamper the postimage portion of a new-file patch.
		fixture = newSnapshotFixture(t)
		addPatch := fixturePatch(t, fixture, func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "internal", "example", "candidate.go"), "package example\n\nconst Candidate = 1\n", 0o644)
		})
		data, err = os.ReadFile(addPatch)
		if err != nil {
			t.Fatalf("read add patch: %v", err)
		}
		tampered := false
		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if strings.HasPrefix(line, "index ") && strings.Contains(line, "..") {
				rest := strings.TrimPrefix(line, "index ")
				left, right, ok := strings.Cut(rest, "..")
				if !ok {
					continue
				}
				modePart := ""
				if idx := strings.IndexByte(right, ' '); idx >= 0 {
					modePart = right[idx:]
					right = right[:idx]
				}
				lines[i] = "index " + left + ".." + strings.Repeat("2", len(right)) + modePart
				tampered = true
				break
			}
		}
		if !tampered {
			t.Fatalf("could not locate index line in added-file patch:\n%s", data)
		}
		badNewPath := filepath.Join(t.TempDir(), "bad-new.patch")
		writeFixtureFile(t, badNewPath, strings.Join(lines, "\n"), 0o600)
		res, err = runSnapshotPrepare(t, fixture, badNewPath)
		if err == nil || !strings.Contains(res.output, "postimage mismatch") {
			t.Fatalf("mismatched full-index postimage result = %v\n%s", err, res.output)
		}
	})

	t.Run("rename metadata overrides, disallowed targets and quoted paths reject", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		malformed := filepath.Join(t.TempDir(), "bad-rename.patch")
		writeFixtureFile(t, malformed, strings.Join([]string{
			"diff --git a/internal/example/example.go b/internal/example/example.go",
			"similarity index 100%",
			"rename from internal/example/example.go",
			"rename to internal/example/renamed.go",
			"",
		}, "\n"), 0o600)
		res, err := runSnapshotPrepare(t, fixture, malformed)
		if err == nil || !strings.Contains(res.output, "rename header/path mismatch") {
			t.Fatalf("malformed rename result = %v\n%s", err, res.output)
		}

		disallowed := fixturePatch(t, fixture, func(repo string) {
			if err := os.MkdirAll(filepath.Join(repo, "other"), 0o755); err != nil {
				t.Fatalf("mkdir other: %v", err)
			}
			if err := os.Rename(filepath.Join(repo, "internal", "example", "example.go"), filepath.Join(repo, "other", "renamed.go")); err != nil {
				t.Fatalf("rename outside allowed roots: %v", err)
			}
		})
		res, err = runSnapshotPrepare(t, fixture, disallowed)
		if err == nil || !strings.Contains(res.output, "outside permitted source roots") {
			t.Fatalf("disallowed rename result = %v\n%s", err, res.output)
		}

		quoted := fixturePatch(t, fixture, func(repo string) {
			writeFixtureFile(t, filepath.Join(repo, "internal", "example", "bad name.go"), "package example\n", 0o644)
		})
		res, err = runSnapshotPrepare(t, fixture, quoted)
		if err == nil || !strings.Contains(res.output, "unsupported path in candidate patch") {
			t.Fatalf("quoted path patch result = %v\n%s", err, res.output)
		}
	})
}
