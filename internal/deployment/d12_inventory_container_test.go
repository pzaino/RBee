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
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var d12ContainerIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func d12SHA256(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func d12SeedContainer(t *testing.T, env *containerBuildEnv, id, name, image, invocation, status, running string) (string, string) {
	t.Helper()
	cfile := filepath.Join(env.stateDir, "container-"+id)
	pfile := filepath.Join(env.stateDir, "container-name-"+name)
	content := "id=" + id + "\nname=" + name + "\nimage=" + image + "\ninvocation=" + invocation + "\nstatus=" + status + "\nrunning=" + running + "\n"
	writeFixtureFile(t, cfile, content, 0o600)
	writeFixtureFile(t, pfile, id+"\n", 0o600)
	return cfile, pfile
}

func d12SeedSentinels(t *testing.T, env *containerBuildEnv) []string {
	t.Helper()
	unrelatedID := d12SHA256("d12-unrelated-container")
	unrelatedImage := "sha256:" + d12SHA256("d12-unrelated-image")
	cfile, pfile := d12SeedContainer(t, env, unrelatedID, "d12-unrelated-container", unrelatedImage, "unrelated-invocation", "running", "true")
	extra := filepath.Join(env.stateDir, "d12-unrelated-file-sentinel")
	writeFixtureFile(t, extra, "d12-unrelated-file-content\n", 0o600)
	return []string{
		filepath.Join(env.stateDir, "tag-d08-unrelated-sentinel"),
		cfile,
		pfile,
		extra,
	}
}

func d12SnapshotFiles(t *testing.T, paths []string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("lstat sentinel %s: %v", path, err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("sentinel %s is not a regular file: %v", path, info.Mode())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read sentinel %s: %v", path, err)
		}
		sum := sha256.Sum256(data)
		snapshot[path] = fmt.Sprintf("%04o:%s", info.Mode().Perm(), hex.EncodeToString(sum[:]))
	}
	return snapshot
}

func d12AssertSentinelsUnchanged(t *testing.T, paths []string, want map[string]string) {
	t.Helper()
	got := snapshotFilesNoFail(t, paths)
	if len(got) != len(want) {
		t.Fatalf("sentinel count changed: want=%d got=%d", len(want), len(got))
	}
	for path, wantValue := range want {
		if got[path] != wantValue {
			t.Fatalf("unrelated sentinel changed %s: want=%s got=%s", path, wantValue, got[path])
		}
	}
}

func snapshotFilesNoFail(t *testing.T, paths []string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("lstat sentinel after build %s: %v", path, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read sentinel after build %s: %v", path, err)
		}
		sum := sha256.Sum256(data)
		snapshot[path] = fmt.Sprintf("%04o:%s", info.Mode().Perm(), hex.EncodeToString(sum[:]))
	}
	return snapshot
}

func d12ReadFailedFields(t *testing.T, outDir string) map[string]string {
	t.Helper()
	data := readFileRequired(t, filepath.Join(outDir, "FAILED"))
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(data, "\n"), "\n") {
		if line == "failed" {
			fields["failed"] = "true"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" {
			t.Fatalf("malformed FAILED line %q in:\n%s", line, data)
		}
		if _, exists := fields[key]; exists {
			t.Fatalf("duplicate FAILED field %q in:\n%s", key, data)
		}
		fields[key] = value
	}
	return fields
}

func d12NoDockerCommand(t *testing.T, log, command string) {
	t.Helper()
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(line)
		if line == command || strings.HasPrefix(line, command+" ") {
			t.Fatalf("unexpected Docker command %q in log:\n%s", command, log)
		}
	}
}

func d12CountDockerCommands(log, command string) int {
	count := 0
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(line)
		if line == command || strings.HasPrefix(line, command+" ") {
			count++
		}
	}
	return count
}

func d12AssertNoForceRemoval(t *testing.T, log string) {
	t.Helper()
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "rm -") || strings.HasPrefix(line, "rmi ") {
			t.Fatalf("unexpected force/image Docker command %q in inventory log:\n%s", line, log)
		}
	}
}

func d12RunInventoryFailure(t *testing.T, fixture snapshotFixture, env *containerBuildEnv, sentinels []string, uncleaned map[string]string, tag, want string) (map[string]string, string) {
	t.Helper()
	outDir := filepath.Join(t.TempDir(), "out")
	output, err := env.run(t, fixture, tag, outDir)
	if err == nil {
		t.Fatalf("container build unexpectedly succeeded:\n%s", output)
	}
	if want != "" && !strings.Contains(output, want) {
		t.Fatalf("container build output missing %q (err=%v):\n%s", want, err, output)
	}
	if strings.Contains(output, "container image built and smoke-checked:") {
		t.Fatalf("failed inventory build claimed success:\n%s", output)
	}
	for _, name := range []string{"container-manifest.txt", "source-manifest.txt", "context-manifest.txt"} {
		if _, statErr := os.Stat(filepath.Join(outDir, name)); !os.IsNotExist(statErr) {
			t.Fatalf("failed inventory build left success artifact %s: %v", name, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(env.stateDir, "tag-"+tag)); !os.IsNotExist(statErr) {
		t.Fatalf("failed inventory build published final tag %s: %v", tag, statErr)
	}
	assertPrivateTree(t, outDir)
	fields := d12ReadFailedFields(t, outDir)
	if fields["failed"] != "true" || fields["invocation_id"] == "" || fields["runtime_image_id"] == "" || fields["build_stage_image_id"] == "" {
		t.Fatalf("failed inventory receipt missing basic FAILED fields: %v", fields)
	}
	if fields["image_tag"] != tag {
		t.Fatalf("FAILED image_tag = %q, want %q", fields["image_tag"], tag)
	}
	if !strings.HasPrefix(fields["inspection_container_name"], "rbee-d08-inspect-") {
		t.Fatalf("FAILED missing intended inventory container name: %v", fields)
	}
	if fields["inspection_container_expected_image_id"] != fields["runtime_image_id"] {
		t.Fatalf("FAILED inventory expected image = %q, want runtime image %q", fields["inspection_container_expected_image_id"], fields["runtime_image_id"])
	}
	if fields["inspection_container_cleanup"] == "" {
		t.Fatalf("FAILED missing inventory container cleanup disposition: %v", fields)
	}
	if fields["tag_publication_attempted"] != "" || fields["tag_cleanup"] != "" {
		t.Fatalf("inventory failure unexpectedly recorded tag attempt/cleanup: %v", fields)
	}
	log := dockerLogOf(output)
	d12AssertNoForceRemoval(t, log)
	d12NoDockerCommand(t, log, "tag")
	if uncleaned != nil {
		d12AssertSentinelsUnchanged(t, sentinels, uncleaned)
	}
	return fields, log
}

func d12AssertContainerPresent(t *testing.T, env *containerBuildEnv, fields map[string]string) {
	t.Helper()
	id := fields["inspection_container_id"]
	if !d12ContainerIDPattern.MatchString(id) {
		t.Fatalf("FAILED missing canonical observed container ID: %q in %v", id, fields)
	}
	if _, err := os.Stat(filepath.Join(env.stateDir, "container-"+id)); err != nil {
		t.Fatalf("observed container %s was not retained: %v", id, err)
	}
	name := fields["inspection_container_name"]
	ptr := filepath.Join(env.stateDir, "container-name-"+name)
	data, err := os.ReadFile(ptr)
	if err != nil || strings.TrimSpace(string(data)) != id {
		t.Fatalf("expected container name pointer %s -> %s, got %q err=%v", name, id, string(data), err)
	}
}

func d12AssertContainerRemoved(t *testing.T, env *containerBuildEnv, fields map[string]string) {
	t.Helper()
	id := fields["inspection_container_id"]
	if !d12ContainerIDPattern.MatchString(id) {
		t.Fatalf("FAILED missing canonical container ID for removed container: %q in %v", id, fields)
	}
	if _, err := os.Stat(filepath.Join(env.stateDir, "container-"+id)); !os.IsNotExist(err) {
		t.Fatalf("verified container %s still exists: %v", id, err)
	}
	name := fields["inspection_container_name"]
	ptr := filepath.Join(env.stateDir, "container-name-"+name)
	if _, err := os.Stat(ptr); !os.IsNotExist(err) {
		t.Fatalf("removed container name pointer %s still exists: %v", ptr, err)
	}
}

func TestD12InventoryContainerAttemptCleanup(t *testing.T) {
	fixture := newSnapshotFixture(t)

	t.Run("confirmed no mutation create failure records attempted name and confirmed absence", func(t *testing.T) {
		env := newContainerBuildEnv(t)
		sentinels := d12SeedSentinels(t, env)
		before := d12SnapshotFiles(t, sentinels)
		env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_CREATE_MODE=fail-no-mutation")
		tag := uniqueContainerTestTag(t, "d12-create-fail-no-mutation")
		fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "failed to create disposable inventory container")
		if fields["inspection_container_attempted"] != "true" {
			t.Fatalf("FAILED missing attempted flag: %v", fields)
		}
		if fields["inspection_container_cleanup"] != "confirmed_inventory_absent_after_attempt" {
			t.Fatalf("cleanup = %q, want confirmed_inventory_absent_after_attempt: %v", fields["inspection_container_cleanup"], fields)
		}
		if fields["inspection_container_id"] != "" {
			t.Fatalf("no returned ID should be recorded as observed: %v", fields)
		}
		if fields["inspection_container_review_required"] != "" {
			t.Fatalf("confirmed absence should not require manual review: %v", fields)
		}
		d12NoDockerCommand(t, log, "rm")
		d12NoDockerCommand(t, log, "rmi")
		d12NoDockerCommand(t, log, "tag")
		if d12CountDockerCommands(log, "create") != 1 {
			t.Fatalf("create command count = %d, want 1:\n%s", d12CountDockerCommands(log, "create"), log)
		}
	})

	for _, tc := range []struct {
		name string
		mode string
	}{
		{"mutation then client error without returned ID reconciles verified own", "mutate-error-no-id"},
		{"mutation then client error with returned ID reconciles verified own", "mutate-error-with-id"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			env := newContainerBuildEnv(t)
			sentinels := d12SeedSentinels(t, env)
			before := d12SnapshotFiles(t, sentinels)
			env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_CREATE_MODE="+tc.mode)
			tag := uniqueContainerTestTag(t, "d12-create-"+tc.mode)
			fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "failed to create disposable inventory container")
			if fields["inspection_container_attempted"] != "true" {
				t.Fatalf("FAILED missing attempted flag: %v", fields)
			}
			if fields["inspection_container_cleanup"] != "removed_verified_owned_container_confirmed_absent" {
				t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
			}
			if fields["inspection_container_verified_own"] != "true" {
				t.Fatalf("FAILED missing verified own marker: %v", fields)
			}
			d12AssertContainerRemoved(t, env, fields)
			if d12CountDockerCommands(log, "rm") != 1 {
				t.Fatalf("rm count = %d, want 1:\n%s", d12CountDockerCommands(log, "rm"), log)
			}
			idxCreate := strings.Index(log, "create --name ")
			if idxCreate < 0 {
				t.Fatalf("missing create command:\n%s", log)
			}
			afterCreate := log[idxCreate:]
			idxInspect := strings.Index(afterCreate, "container inspect ")
			idxRm := strings.Index(afterCreate, "rm ")
			if !(idxInspect > 0 && idxRm > idxInspect) {
				t.Fatalf("missing create -> inspect -> rm reconciliation order:\n%s", log)
			}
		})
	}

	t.Run("malformed/missing returned ID and CID evidence fail without success", func(t *testing.T) {
		cases := []struct {
			name      string
			env       []string
			wantErr   string
			wantState string
		}{
			{"malformed returned ID", []string{"FAKE_DOCKER_D12_CREATE_MODE=success-malformed-id"}, "missing or malformed container ID", "removed_verified_owned_container_confirmed_absent"},
			{"missing returned ID", []string{"FAKE_DOCKER_D12_CREATE_MODE=success-missing-id"}, "missing or malformed container ID", "removed_verified_owned_container_confirmed_absent"},
			{"missing CID file", []string{"FAKE_DOCKER_CIDFILE_OMIT=1"}, "missing or malformed CID file evidence", "removed_verified_owned_container_confirmed_absent"},
			{"malformed CID file", []string{"FAKE_DOCKER_D12_CIDFILE_MODE=malformed"}, "missing or malformed CID file evidence", "removed_verified_owned_container_confirmed_absent"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				env := newContainerBuildEnv(t)
				sentinels := d12SeedSentinels(t, env)
				before := d12SnapshotFiles(t, sentinels)
				env.extraEnv = append(env.extraEnv, tc.env...)
				tag := uniqueContainerTestTag(t, "d12-cid-evidence")
				fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, tc.wantErr)
				if fields["inspection_container_attempted"] != "true" || fields["inspection_container_verified_own"] != "true" {
					t.Fatalf("expected attempted/verified own evidence: %v", fields)
				}
				if fields["inspection_container_cleanup"] != tc.wantState {
					t.Fatalf("cleanup = %q, want %q: %v", fields["inspection_container_cleanup"], tc.wantState, fields)
				}
				d12AssertContainerRemoved(t, env, fields)
				d12NoDockerCommand(t, log, "tag")
			})
		}

		t.Run("conflicting CID evidence preserves unrelated container and removes only verified own", func(t *testing.T) {
			env := newContainerBuildEnv(t)
			conflictID := d12SHA256("rbee-d12-container-sentinel")
			unrelatedID := d12SHA256("d12-conflict-unrelated-container")
			unrelatedImage := "sha256:" + d12SHA256("d12-conflict-unrelated-image")
			cf1, p1 := d12SeedContainer(t, env, conflictID, "d12-unrelated-conflict-target", unrelatedImage, "unrelated-conflict", "running", "true")
			cf2, p2 := d12SeedContainer(t, env, unrelatedID, "d12-second-unrelated", unrelatedImage, "unrelated-second", "running", "true")
			extra := filepath.Join(env.stateDir, "d12-conflict-sentinel-file")
			writeFixtureFile(t, extra, "conflict-sentinel-content\n", 0o600)
			sentinels := []string{filepath.Join(env.stateDir, "tag-d08-unrelated-sentinel"), cf1, p1, cf2, p2, extra}
			before := d12SnapshotFiles(t, sentinels)
			env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_CIDFILE_MODE=conflict")
			tag := uniqueContainerTestTag(t, "d12-cid-conflict")
			fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "CID evidence conflicts with returned ID")
			if fields["inspection_container_cleanup"] != "removed_verified_owned_container_confirmed_absent" {
				t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
			}
			if fields["inspection_container_cidfile_id"] != conflictID {
				t.Fatalf("FAILED cidfile ID = %q, want %q: %v", fields["inspection_container_cidfile_id"], conflictID, fields)
			}
			if fields["inspection_container_id"] == conflictID {
				t.Fatalf("conflicting unrelated ID recorded as primary observed owned ID: %v", fields)
			}
			d12AssertContainerRemoved(t, env, fields)
			for _, p := range []string{"rm " + conflictID, "rm -f", "rmi "} {
				if strings.Contains(log, p) {
					t.Fatalf("conflict cleanup referenced unrelated target %q:\n%s", p, log)
				}
			}
			if d12CountDockerCommands(log, "rm") != 1 {
				t.Fatalf("conflict cleanup rm count = %d, want 1:\n%s", d12CountDockerCommands(log, "rm"), log)
			}
		})
	})

	t.Run("pre-existing same-name/wrong image/label/name/running preserve unrelated or uncertain target", func(t *testing.T) {
		t.Run("pre-existing intended name refused before create", func(t *testing.T) {
			env := newContainerBuildEnv(t)
			sentinels := d12SeedSentinels(t, env)
			before := d12SnapshotFiles(t, sentinels)
			env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_PRECHECK_NAME_PRESENT=1")
			tag := uniqueContainerTestTag(t, "d12-preexisting-name")
			fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "inventory container name already exists before creation")
			if fields["inspection_container_attempted"] != "" {
				t.Fatalf("pre-existing name refusal claimed a create attempt: %v", fields)
			}
			if fields["inspection_container_cleanup"] != "precheck_name_present_refused" {
				t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
			}
			if fields["inspection_container_review_required"] != "true" {
				t.Fatalf("pre-existing name refusal missing review requirement: %v", fields)
			}
			if !d12ContainerIDPattern.MatchString(fields["inspection_container_id"]) {
				t.Fatalf("pre-existing observed canonical ID missing: %v", fields)
			}
			d12NoDockerCommand(t, log, "create")
			d12NoDockerCommand(t, log, "rm")
			d12NoDockerCommand(t, log, "rmi")
			d12NoDockerCommand(t, log, "tag")
		})

		cases := []struct {
			name    string
			env     []string
			wantErr string
			wantID  string
		}{
			{"wrong image", []string{"FAKE_DOCKER_CONTAINER_IMAGE_MISMATCH=1"}, "disposable inventory container image mismatch", ""},
			{"wrong invocation label", []string{"FAKE_DOCKER_CONTAINER_LABEL_MISMATCH=1"}, "disposable inventory container ownership verification failed", ""},
			{"wrong container name", []string{"FAKE_DOCKER_CONTAINER_NAME_MISMATCH=1"}, "disposable inventory container ownership verification failed", ""},
			{"running container state", []string{"FAKE_DOCKER_CONTAINER_STATUS=running", "FAKE_DOCKER_CONTAINER_RUNNING=true"}, "disposable inventory container ownership verification failed", ""},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				env := newContainerBuildEnv(t)
				sentinels := d12SeedSentinels(t, env)
				before := d12SnapshotFiles(t, sentinels)
				env.extraEnv = append(env.extraEnv, tc.env...)
				tag := uniqueContainerTestTag(t, "d12-unverified")
				fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, tc.wantErr)
				if fields["inspection_container_attempted"] != "true" {
					t.Fatalf("FAILED missing attempted flag: %v", fields)
				}
				if fields["inspection_container_cleanup"] != "preserved_unverified_or_unrelated_container_retained_for_review" {
					t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
				}
				if fields["inspection_container_review_required"] != "true" {
					t.Fatalf("unverified target missing review requirement: %v", fields)
				}
				if fields["inspection_container_verified_own"] != "" {
					t.Fatalf("unverified target recorded verified ownership: %v", fields)
				}
				d12AssertContainerPresent(t, env, fields)
				d12NoDockerCommand(t, log, "rm")
				d12NoDockerCommand(t, log, "rmi")
				d12NoDockerCommand(t, log, "tag")
			})
		}
	})

	t.Run("inspect permission/transport/timeout/malformed/no-such distinguish absence from uncertainty", func(t *testing.T) {
		t.Run("precheck lookup permission refused without create", func(t *testing.T) {
			env := newContainerBuildEnv(t)
			sentinels := d12SeedSentinels(t, env)
			before := d12SnapshotFiles(t, sentinels)
			env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_PRECHECK_INSPECT_MODE=permission")
			tag := uniqueContainerTestTag(t, "d12-precheck-permission")
			fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "unable to determine whether inventory container name exists before creation")
			if fields["inspection_container_attempted"] != "" {
				t.Fatalf("precheck refusal claimed create attempt: %v", fields)
			}
			if fields["inspection_container_cleanup"] != "precheck_name_unconfirmed_refused" {
				t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
			}
			if fields["inspection_container_review_required"] != "true" {
				t.Fatalf("precheck refusal missing review requirement: %v", fields)
			}
			d12NoDockerCommand(t, log, "create")
			d12NoDockerCommand(t, log, "rm")
			d12NoDockerCommand(t, log, "rmi")
			d12NoDockerCommand(t, log, "tag")
		})

		for _, mode := range []string{"permission", "engine", "timeout"} {
			mode := mode
			t.Run("post-create inspect "+mode+" retained as uncertain", func(t *testing.T) {
				env := newContainerBuildEnv(t)
				sentinels := d12SeedSentinels(t, env)
				before := d12SnapshotFiles(t, sentinels)
				env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_CONTAINER_INSPECT_MODE="+mode)
				tag := uniqueContainerTestTag(t, "d12-post-inspect-"+mode)
				fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "failed to inspect disposable inventory container after creation")
				if fields["inspection_container_attempted"] != "true" || fields["inspection_container_verified_own"] != "" {
					t.Fatalf("unexpected ownership fields: %v", fields)
				}
				if fields["inspection_container_cleanup"] != "uncertain_inventory_inspection_failed_retained_for_review" {
					t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
				}
				if fields["inspection_container_review_required"] != "true" {
					t.Fatalf("uncertain inspection missing review requirement: %v", fields)
				}
				d12AssertContainerPresent(t, env, fields)
				d12NoDockerCommand(t, log, "rm")
				d12NoDockerCommand(t, log, "rmi")
				d12NoDockerCommand(t, log, "tag")
			})
		}

		t.Run("post-create inspect malformed retained as uncertain", func(t *testing.T) {
			env := newContainerBuildEnv(t)
			sentinels := d12SeedSentinels(t, env)
			before := d12SnapshotFiles(t, sentinels)
			env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_CONTAINER_INSPECT_MODE=malformed")
			tag := uniqueContainerTestTag(t, "d12-post-inspect-malformed")
			fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "malformed ownership record")
			if fields["inspection_container_cleanup"] != "uncertain_inventory_inspection_malformed_retained_for_review" {
				t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
			}
			if fields["inspection_container_review_required"] != "true" {
				t.Fatalf("malformed inspection missing review requirement: %v", fields)
			}
			d12AssertContainerPresent(t, env, fields)
			d12NoDockerCommand(t, log, "rm")
			d12NoDockerCommand(t, log, "rmi")
		})

		t.Run("post-create inspect no-such classified confirmed absence without destructive action", func(t *testing.T) {
			env := newContainerBuildEnv(t)
			sentinels := d12SeedSentinels(t, env)
			before := d12SnapshotFiles(t, sentinels)
			env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_CONTAINER_INSPECT_MODE=no-such")
			tag := uniqueContainerTestTag(t, "d12-post-inspect-nosuch")
			fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "disappeared before ownership verification")
			if fields["inspection_container_cleanup"] != "confirmed_inventory_absent_after_attempt" {
				t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
			}
			if fields["inspection_container_review_required"] != "" {
				t.Fatalf("confirmed absence should not require review: %v", fields)
			}
			d12NoDockerCommand(t, log, "rm")
			d12NoDockerCommand(t, log, "rmi")
		})
	})

	t.Run("remove failure, remove mutation error and unconfirmed absence retain truthful state", func(t *testing.T) {
		t.Run("removal failure retains verified own container without retry", func(t *testing.T) {
			env := newContainerBuildEnv(t)
			sentinels := d12SeedSentinels(t, env)
			before := d12SnapshotFiles(t, sentinels)
			env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_RM_MODE=fail")
			tag := uniqueContainerTestTag(t, "d12-rm-fail")
			fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "failed to remove disposable inventory container")
			if fields["inspection_container_removal_attempted"] != "true" || fields["inspection_container_verified_own"] != "true" {
				t.Fatalf("missing removal/verified fields: %v", fields)
			}
			if fields["inspection_container_cleanup"] != "remove_failed_retained_for_review" {
				t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
			}
			if fields["inspection_container_review_required"] != "true" {
				t.Fatalf("remove failure missing review requirement: %v", fields)
			}
			if d12CountDockerCommands(log, "rm") != 1 {
				t.Fatalf("rm retried %d times, want 1:\n%s", d12CountDockerCommands(log, "rm"), log)
			}
			d12AssertContainerPresent(t, env, fields)
		})

		t.Run("removal mutates then errors confirms absence but fails build", func(t *testing.T) {
			env := newContainerBuildEnv(t)
			sentinels := d12SeedSentinels(t, env)
			before := d12SnapshotFiles(t, sentinels)
			env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_RM_MODE=mutate-then-error")
			tag := uniqueContainerTestTag(t, "d12-rm-mutate-error")
			fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "failed to remove disposable inventory container")
			if fields["inspection_container_cleanup"] != "confirmed_absent_after_remove_error" {
				t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
			}
			if d12CountDockerCommands(log, "rm") != 1 {
				t.Fatalf("rm count = %d, want 1:\n%s", d12CountDockerCommands(log, "rm"), log)
			}
			d12AssertContainerRemoved(t, env, fields)
		})

		t.Run("removal claims success but object remains retained unconfirmed", func(t *testing.T) {
			env := newContainerBuildEnv(t)
			sentinels := d12SeedSentinels(t, env)
			before := d12SnapshotFiles(t, sentinels)
			env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_RM_MODE=success-but-remain")
			tag := uniqueContainerTestTag(t, "d12-rm-unconfirmed")
			fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "failed to confirm disposable inventory container absence after removal")
			if fields["inspection_container_cleanup"] != "removal_unconfirmed_retained_for_review" {
				t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
			}
			if fields["inspection_container_review_required"] != "true" {
				t.Fatalf("unconfirmed removal missing review requirement: %v", fields)
			}
			if d12CountDockerCommands(log, "rm") != 1 {
				t.Fatalf("rm count = %d, want 1:\n%s", d12CountDockerCommands(log, "rm"), log)
			}
			d12AssertContainerPresent(t, env, fields)
		})

		for _, tc := range []struct {
			mode       string
			wantStatus string
		}{
			{"permission", "uncertain_removal_confirmation_failed_retained_for_review"},
			{"engine", "uncertain_removal_confirmation_failed_retained_for_review"},
			{"timeout", "uncertain_removal_confirmation_failed_retained_for_review"},
			{"malformed", "uncertain_removal_confirmation_malformed_retained_for_review"},
		} {
			tc := tc
			t.Run("post-remove confirmation "+tc.mode+" retained uncertain", func(t *testing.T) {
				env := newContainerBuildEnv(t)
				sentinels := d12SeedSentinels(t, env)
				before := d12SnapshotFiles(t, sentinels)
				env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D12_POST_RM_INSPECT_MODE="+tc.mode)
				tag := uniqueContainerTestTag(t, "d12-post-rm-"+tc.mode)
				fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "failed to confirm disposable inventory container absence after removal")
				if fields["inspection_container_cleanup"] != tc.wantStatus {
					t.Fatalf("cleanup = %q, want %q: %v", fields["inspection_container_cleanup"], tc.wantStatus, fields)
				}
				if fields["inspection_container_review_required"] != "true" {
					t.Fatalf("post-remove uncertainty missing review requirement: %v", fields)
				}
				if d12CountDockerCommands(log, "rm") != 1 {
					t.Fatalf("rm count = %d, want 1:\n%s", d12CountDockerCommands(log, "rm"), log)
				}
			})
		}
	})

	t.Run("export failure after verified own creation cleans owned non-started container", func(t *testing.T) {
		env := newContainerBuildEnv(t)
		sentinels := d12SeedSentinels(t, env)
		before := d12SnapshotFiles(t, sentinels)
		env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_EXPORT_FAIL=1")
		tag := uniqueContainerTestTag(t, "d12-export-fail")
		fields, log := d12RunInventoryFailure(t, fixture, env, sentinels, before, tag, "failed to export built image rootfs inventory")
		if fields["inspection_container_verified_own"] != "true" || fields["inspection_container_removal_attempted"] != "true" {
			t.Fatalf("missing verified/removal proof: %v", fields)
		}
		if fields["inspection_container_cleanup"] != "removed_verified_owned_container_confirmed_absent" {
			t.Fatalf("cleanup = %q: %v", fields["inspection_container_cleanup"], fields)
		}
		if d12CountDockerCommands(log, "rm") != 1 {
			t.Fatalf("rm count = %d, want 1:\n%s", d12CountDockerCommands(log, "rm"), log)
		}
		d12AssertContainerRemoved(t, env, fields)
		d12NoDockerCommand(t, log, "tag")
	})

	t.Run("normal success verifies ownership, exports inventory, confirms removal and preserves schema 5", func(t *testing.T) {
		env := newContainerBuildEnv(t)
		sentinels := d12SeedSentinels(t, env)
		before := d12SnapshotFiles(t, sentinels)
		tag := uniqueContainerTestTag(t, "d12-normal-success")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := env.run(t, fixture, tag, outDir)
		if err != nil {
			t.Fatalf("normal inventory build failed: %v\n%s", err, output)
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "FAILED")); !os.IsNotExist(statErr) {
			t.Fatalf("normal success wrote FAILED: %v", statErr)
		}
		manifestPath := filepath.Join(outDir, "container-manifest.txt")
		if got := manifestField(t, manifestPath, "schema_version"); got != "5" {
			t.Fatalf("schema_version = %q, want 5", got)
		}
		if got := manifestField(t, manifestPath, "rootfs_inventory_container_removed"); got != "true" {
			t.Fatalf("rootfs_inventory_container_removed = %q, want true", got)
		}
		containerID := manifestField(t, manifestPath, "rootfs_inventory_container_id")
		if !d12ContainerIDPattern.MatchString(containerID) {
			t.Fatalf("rootfs_inventory_container_id = %q is not a canonical container ID", containerID)
		}
		if _, statErr := os.Stat(filepath.Join(env.stateDir, "container-"+containerID)); !os.IsNotExist(statErr) {
			t.Fatalf("successful build left inventory container %s: %v", containerID, statErr)
		}
		log := dockerLogOf(output)
		if d12CountDockerCommands(log, "create") != 1 || d12CountDockerCommands(log, "rm") != 1 {
			t.Fatalf("normal build create/rm counts = %d/%d, want 1/1:\n%s", d12CountDockerCommands(log, "create"), d12CountDockerCommands(log, "rm"), log)
		}
		for _, needle := range []string{
			"create --name rbee-d08-inspect-",
			"--label rbee.container.invocation=",
			"--cidfile ",
			"--network none " + manifestField(t, manifestPath, "runtime_image_id"),
			"container inspect --format ",
			"rm " + containerID,
		} {
			if !strings.Contains(log, needle) {
				t.Fatalf("normal build log missing %q:\n%s", needle, log)
			}
		}
		d12AssertNoForceRemoval(t, log)
		assertPrivateTree(t, outDir)
		d12AssertSentinelsUnchanged(t, sentinels, before)
	})
}
