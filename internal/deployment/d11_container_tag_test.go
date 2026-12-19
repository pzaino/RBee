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
	"strings"
	"testing"
)

// d11FakeDockerScript derives a private copy of the existing fake Docker
// fixture for D11 tag-publication/cleanup fault injection. The shared script is
// left unchanged; only the test-private copy installed by d11BuildEnv handles
// the synthetic ambiguous tag error and cleanup-inspection modes.
func d11FakeDockerScript(t *testing.T) string {
	t.Helper()
	script := fakeContainerDockerScript
	tagStart := "  tag)\n"
	rmiStart := "  rmi)\n"
	rmStart := "  rm)\n"
	tagIdx := strings.Index(script, tagStart)
	if tagIdx < 0 {
		t.Fatal("shared fake Docker script has no tag handler")
	}
	rmiIdx := strings.Index(script[tagIdx:], rmiStart)
	if rmiIdx < 0 {
		t.Fatal("shared fake Docker script has no rmi handler after tag")
	}
	rmiIdx += tagIdx
	rmIdx := strings.Index(script[rmiIdx:], rmStart)
	if rmIdx < 0 {
		t.Fatal("shared fake Docker script has no rm handler after rmi")
	}
	rmIdx += rmiIdx
	tagBlock := `  tag)
    source="${1:-}"
    target="${2:-}"
    : > "$state/d11-tag-attempted"
    maybe_barrier tag_publish
    published="$source"
    if [ "${FAKE_DOCKER_RETAG_ON_TAG:-0}" = "1" ]; then
      published="$sentinel_retag"
    fi
    case "${FAKE_DOCKER_D11_TAG_MODE:-success}" in
      fail-no-mutate)
        printf 'simulated tag client failure before mutation\n' >&2
        exit 37
        ;;
      mutate-then-error)
        printf '%s\n' "$published" > "$state/tag-$target"
        printf 'simulated tag client failure after mutation\n' >&2
        exit 37
        ;;
      mutate-other-then-error)
        printf '%s\n' "$sentinel_retag" > "$state/tag-$target"
        printf 'simulated tag client failure after unrelated mutation\n' >&2
        exit 37
        ;;
      *)
        printf '%s\n' "$published" > "$state/tag-$target"
        exit 0
        ;;
    esac
    ;;
`
	rmiBlock := `  rmi)
    for target in "$@"; do
      case "$target" in -*) continue ;; esac
      if [ "$target" = "${FAKE_IMAGE_TAG:-}" ] && [ -f "$state/d11-tag-attempted" ]; then
        : > "$state/d11-tag-remove-attempted"
        case "${FAKE_DOCKER_D11_RMI_MODE:-success}" in
          fail)
            printf 'Error response from daemon: simulated tag remove failure\n' >&2
            exit 1
            ;;
          remove-then-error)
            rm -f "$state/tag-$target"
            printf 'Error response from daemon: simulated tag remove client error\n' >&2
            exit 1
            ;;
        esac
      fi
      rm -f "$state/tag-$target"
    done
    exit 0
    ;;
`
	script = script[:tagIdx] + tagBlock + rmiBlock + script[rmIdx:]
	inspectNeedle := "        maybe_barrier image_inspect\n        [ -n \"$target\" ] || exit 1\n        id=\"\"\n"
	inspectHook := `        maybe_barrier image_inspect
        [ -n "$target" ] || exit 1
        if [ "$target" = "${FAKE_IMAGE_TAG:-}" ] && [ -f "$state/d11-tag-attempted" ]; then
          inspect_mode="${FAKE_DOCKER_D11_INSPECT_MODE:-}"
          if [ -f "$state/d11-tag-remove-attempted" ]; then
            case "$inspect_mode" in
              post-remove-error)
                printf 'Error response from daemon: permission denied after remove\n' >&2
                exit 1
                ;;
              post-remove-engine)
                printf 'Error response from daemon: engine unavailable after remove\n' >&2
                exit 125
                ;;
              post-remove-malformed)
                printf 'not-a-canonical-image-id\n'
                exit 0
                ;;
              post-remove-timeout)
                printf 'docker image inspect timed out after remove\n' >&2
                exit 124
                ;;
            esac
          fi
          case "$inspect_mode" in
            permission)
              printf 'Error response from daemon: permission denied\n' >&2
              exit 1
              ;;
            engine)
              printf 'Error response from daemon: simulated engine unavailable\n' >&2
              exit 125
              ;;
            malformed)
              printf 'not-a-canonical-image-id\n'
              exit 0
              ;;
            timeout)
              printf 'docker image inspect timed out\n' >&2
              exit 124
              ;;
          esac
        fi
        id=""
`
	if strings.Count(script, inspectNeedle) != 1 {
		t.Fatalf("shared fake Docker script inspect hook count = %d, want 1", strings.Count(script, inspectNeedle))
	}
	script = strings.Replace(script, inspectNeedle, inspectHook, 1)
	return script
}

func d11TagBuildEnv(t *testing.T) *containerBuildEnv {
	t.Helper()
	env := newContainerBuildEnv(t)
	writeFixtureFile(t, filepath.Join(env.fakeBin, "docker"), d11FakeDockerScript(t), 0o755)
	return env
}

func d11ReadFailedFields(t *testing.T, outDir string) map[string]string {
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

func d11AssertTagFailure(t *testing.T, output string, err error, env *containerBuildEnv, outDir, tag string) map[string]string {
	t.Helper()
	if err == nil {
		t.Fatalf("container build unexpectedly succeeded:\n%s", output)
	}
	if strings.Contains(output, "container image built and smoke-checked:") {
		t.Fatalf("failed ambiguous tag build claimed success:\n%s", output)
	}
	if _, statErr := os.Stat(filepath.Join(outDir, "container-manifest.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("failed ambiguous tag build left success receipt: %v", statErr)
	}
	for _, partial := range []string{"source-manifest.txt", "context-manifest.txt"} {
		if _, statErr := os.Stat(filepath.Join(outDir, partial)); !os.IsNotExist(statErr) {
			t.Fatalf("failed ambiguous tag build left partial manifest %s: %v", partial, statErr)
		}
	}
	assertPrivateTree(t, outDir)
	if _, statErr := os.Stat(filepath.Join(env.stateDir, "tag-d08-unrelated-sentinel")); statErr != nil {
		t.Fatalf("ambiguous tag failure touched unrelated sentinel: %v", statErr)
	}
	fields := d11ReadFailedFields(t, outDir)
	for _, key := range []string{"failed", "invocation_id", "build_stage_image_id", "runtime_image_id", "image_tag"} {
		if strings.TrimSpace(fields[key]) == "" {
			t.Fatalf("FAILED missing %s: %v; tag_state=%q; docker_log:\n%s", key, fields, strings.TrimSpace(readOptionalFile(filepath.Join(env.stateDir, "tag-"+tag))), dockerLogOf(output))
		}
	}
	if fields["image_tag"] != tag {
		t.Fatalf("FAILED image_tag = %q, want %q", fields["image_tag"], tag)
	}
	if fields["tag_publication_attempted"] != "true" {
		t.Fatalf("FAILED tag_publication_attempted = %q, want true: %v", fields["tag_publication_attempted"], fields)
	}
	log := dockerLogOf(output)
	if !strings.Contains(log, "tag "+fields["runtime_image_id"]+" "+tag) {
		t.Fatalf("tag publication was not attempted:\n%s", log)
	}
	return fields
}

func TestD11AmbiguousContainerTagPublication(t *testing.T) {
	fixture := newSnapshotFixture(t)

	t.Run("tag error without mutation records confirmed absence", func(t *testing.T) {
		env := d11TagBuildEnv(t)
		env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D11_TAG_MODE=fail-no-mutate")
		tag := uniqueContainerTestTag(t, "d11-tag-no-mutation")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := env.run(t, fixture, tag, outDir)
		fields := d11AssertTagFailure(t, output, err, env, outDir, tag)
		if fields["tag_cleanup"] != "confirmed_tag_absent_after_attempt" {
			t.Fatalf("tag_cleanup = %q, want confirmed_tag_absent_after_attempt: %v", fields["tag_cleanup"], fields)
		}
		if strings.Contains(dockerLogOf(output), "rmi ") {
			t.Fatalf("confirmed absence attempted rmi:\n%s", dockerLogOf(output))
		}
		if _, statErr := os.Stat(filepath.Join(env.stateDir, "tag-"+tag)); !os.IsNotExist(statErr) {
			t.Fatalf("tag mutation occurred despite fail-no-mutate: %v", statErr)
		}
	})

	t.Run("tag mutation followed by client error reconciles and confirms owned removal", func(t *testing.T) {
		env := d11TagBuildEnv(t)
		env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D11_TAG_MODE=mutate-then-error")
		tag := uniqueContainerTestTag(t, "d11-tag-mutate-error")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := env.run(t, fixture, tag, outDir)
		fields := d11AssertTagFailure(t, output, err, env, outDir, tag)
		if fields["tag_cleanup"] != "removed_owned_tag_confirmed_absent" {
			t.Fatalf("tag_cleanup = %q, want removed_owned_tag_confirmed_absent: %v", fields["tag_cleanup"], fields)
		}
		if fields["tag_cleanup_observed_id"] != "" {
			t.Fatalf("confirmed removal retained observed ID %q", fields["tag_cleanup_observed_id"])
		}
		if _, statErr := os.Stat(filepath.Join(env.stateDir, "tag-"+tag)); !os.IsNotExist(statErr) {
			t.Fatalf("owned tag remained after confirmed reconciliation: %v", statErr)
		}
		log := dockerLogOf(output)
		if strings.Count(log, "image inspect --format {{.Id}} "+tag) < 2 {
			t.Fatalf("owned tag cleanup did not re-inspect absence:\n%s", log)
		}
		if !strings.Contains(log, "rmi "+tag) {
			t.Fatalf("owned tag cleanup did not attempt tag removal:\n%s", log)
		}
		if !strings.Contains(dockerLogOf(output), "tag "+fields["runtime_image_id"]+" "+tag) {
			t.Fatalf("tag attempt missing:\n%s", log)
		}
	})

	t.Run("tag error followed by unrelated retag is preserved and recorded", func(t *testing.T) {
		env := d11TagBuildEnv(t)
		env.extraEnv = append(env.extraEnv, "FAKE_DOCKER_D11_TAG_MODE=mutate-other-then-error")
		tag := uniqueContainerTestTag(t, "d11-tag-other")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := env.run(t, fixture, tag, outDir)
		fields := d11AssertTagFailure(t, output, err, env, outDir, tag)
		if fields["tag_cleanup"] != "preserved_retagged_or_unrelated_tag" {
			t.Fatalf("tag_cleanup = %q, want preserved_retagged_or_unrelated_tag: %v", fields["tag_cleanup"], fields)
		}
		gotTag := strings.TrimSpace(readOptionalFile(filepath.Join(env.stateDir, "tag-"+tag)))
		if gotTag == "" || gotTag == fields["runtime_image_id"] || gotTag != fields["tag_cleanup_observed_id"] {
			t.Fatalf("unrelated tag state/observed mismatch: tag=%q observed=%q runtime=%q", gotTag, fields["tag_cleanup_observed_id"], fields["runtime_image_id"])
		}
		if strings.Contains(dockerLogOf(output), "rmi ") {
			t.Fatalf("retagged/unrelated target was removed:\n%s", dockerLogOf(output))
		}
	})

	for _, tc := range []struct {
		name        string
		inspectMode string
		wantStatus  string
	}{
		{"permission inspection error", "permission", "uncertain_tag_inspection_failed_retained_for_review"},
		{"engine inspection error", "engine", "uncertain_tag_inspection_failed_retained_for_review"},
		{"timeout inspection error", "timeout", "uncertain_tag_inspection_failed_retained_for_review"},
		{"malformed inspection output", "malformed", "uncertain_tag_inspection_malformed_retained_for_review"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			env := d11TagBuildEnv(t)
			env.extraEnv = append(env.extraEnv,
				"FAKE_DOCKER_D11_TAG_MODE=mutate-then-error",
				"FAKE_DOCKER_D11_INSPECT_MODE="+tc.inspectMode,
			)
			tag := uniqueContainerTestTag(t, "d11-tag-inspect-"+tc.inspectMode)
			outDir := filepath.Join(t.TempDir(), "out")
			output, err := env.run(t, fixture, tag, outDir)
			fields := d11AssertTagFailure(t, output, err, env, outDir, tag)
			if fields["tag_cleanup"] != tc.wantStatus {
				t.Fatalf("tag_cleanup = %q, want %q: %v", fields["tag_cleanup"], tc.wantStatus, fields)
			}
			if fields["tag_cleanup_observed_id"] != "" {
				t.Fatalf("uncertain inspection reported observed ID %q", fields["tag_cleanup_observed_id"])
			}
			if strings.Contains(dockerLogOf(output), "rmi ") {
				t.Fatalf("uncertain inspection triggered destructive removal:\n%s", dockerLogOf(output))
			}
			if got := strings.TrimSpace(readOptionalFile(filepath.Join(env.stateDir, "tag-"+tag))); got != fields["runtime_image_id"] {
				t.Fatalf("uncertain inspection changed/removed owned tag: %q", got)
			}
		})
	}

	t.Run("owned tag removal failure is retained with runtime ID and uncertainty", func(t *testing.T) {
		env := d11TagBuildEnv(t)
		env.extraEnv = append(env.extraEnv,
			"FAKE_DOCKER_D11_TAG_MODE=mutate-then-error",
			"FAKE_DOCKER_D11_RMI_MODE=fail",
		)
		tag := uniqueContainerTestTag(t, "d11-tag-rmi-fail")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := env.run(t, fixture, tag, outDir)
		fields := d11AssertTagFailure(t, output, err, env, outDir, tag)
		if fields["tag_cleanup"] != "uncertain_owned_tag_remove_failed_retained_for_review" {
			t.Fatalf("tag_cleanup = %q, want uncertain_owned_tag_remove_failed_retained_for_review: %v", fields["tag_cleanup"], fields)
		}
		if fields["tag_cleanup_observed_id"] != fields["runtime_image_id"] {
			t.Fatalf("retained owned tag observed ID = %q, want runtime %q", fields["tag_cleanup_observed_id"], fields["runtime_image_id"])
		}
		if got := strings.TrimSpace(readOptionalFile(filepath.Join(env.stateDir, "tag-"+tag))); got != fields["runtime_image_id"] {
			t.Fatalf("failed removal lost/retargeted owned tag: %q", got)
		}
		if !strings.Contains(dockerLogOf(output), "rmi "+tag) {
			t.Fatalf("owned removal attempt missing:\n%s", dockerLogOf(output))
		}
	})

	t.Run("tag remove command error is only claimed removed when absence is confirmed", func(t *testing.T) {
		env := d11TagBuildEnv(t)
		env.extraEnv = append(env.extraEnv,
			"FAKE_DOCKER_D11_TAG_MODE=mutate-then-error",
			"FAKE_DOCKER_D11_RMI_MODE=remove-then-error",
		)
		tag := uniqueContainerTestTag(t, "d11-tag-rmi-error-absent")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := env.run(t, fixture, tag, outDir)
		fields := d11AssertTagFailure(t, output, err, env, outDir, tag)
		if fields["tag_cleanup"] != "removed_owned_tag_confirmed_absent_after_remove_error" {
			t.Fatalf("tag_cleanup = %q, want removed_owned_tag_confirmed_absent_after_remove_error: %v", fields["tag_cleanup"], fields)
		}
		if _, statErr := os.Stat(filepath.Join(env.stateDir, "tag-"+tag)); !os.IsNotExist(statErr) {
			t.Fatalf("confirmed absent tag still present: %v", statErr)
		}
	})

	t.Run("owned tag removal followed by unconfirmed inspection is retained as uncertain", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			inspectMode string
			wantStatus  string
		}{
			{"inspection error", "post-remove-error", "uncertain_tag_inspection_failed_after_remove_retained_for_review"},
			{"inspection engine error", "post-remove-engine", "uncertain_tag_inspection_failed_after_remove_retained_for_review"},
			{"inspection timeout", "post-remove-timeout", "uncertain_tag_inspection_failed_after_remove_retained_for_review"},
			{"inspection malformed", "post-remove-malformed", "uncertain_tag_observation_malformed_after_remove_retained_for_review"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				env := d11TagBuildEnv(t)
				env.extraEnv = append(env.extraEnv,
					"FAKE_DOCKER_D11_TAG_MODE=mutate-then-error",
					"FAKE_DOCKER_D11_INSPECT_MODE="+tc.inspectMode,
				)
				tag := uniqueContainerTestTag(t, "d11-tag-post-rmi-"+tc.inspectMode)
				outDir := filepath.Join(t.TempDir(), "out")
				output, err := env.run(t, fixture, tag, outDir)
				fields := d11AssertTagFailure(t, output, err, env, outDir, tag)
				if fields["tag_cleanup"] != tc.wantStatus {
					t.Fatalf("tag_cleanup = %q, want %q: %v", fields["tag_cleanup"], tc.wantStatus, fields)
				}
				if !strings.Contains(dockerLogOf(output), "rmi "+tag) {
					t.Fatalf("owned tag removal not attempted:\n%s", dockerLogOf(output))
				}
			})
		}
	})

	t.Run("normal success and pre-tag F1 hash failure remain unchanged", func(t *testing.T) {
		env := d11TagBuildEnv(t)
		tag := uniqueContainerTestTag(t, "d11-tag-success")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := env.run(t, fixture, tag, outDir)
		if err != nil {
			t.Fatalf("normal D11 fake build failed: %v\n%s", err, output)
		}
		if got := manifestField(t, filepath.Join(outDir, "container-manifest.txt"), "image_tag"); got != tag {
			t.Fatalf("success manifest image_tag = %q, want %q", got, tag)
		}
		runtimeID := manifestField(t, filepath.Join(outDir, "container-manifest.txt"), "runtime_image_id")
		if got := strings.TrimSpace(readOptionalFile(filepath.Join(env.stateDir, "tag-"+tag))); got != runtimeID {
			t.Fatalf("success tag state = %q, want %q", got, runtimeID)
		}
		if strings.Contains(dockerLogOf(output), "rmi ") {
			t.Fatalf("success unexpectedly removed tags:\n%s", dockerLogOf(output))
		}
		if _, statErr := os.Stat(filepath.Join(env.stateDir, "tag-d08-unrelated-sentinel")); statErr != nil {
			t.Fatalf("success removed sentinel: %v", statErr)
		}

		base := d11TagBuildEnv(t)
		shimDir := t.TempDir()
		writeD10HashShim(t, shimDir)
		hashEnv := cloneContainerBuildEnv(base,
			"D10_HASH_TARGET=image-config.json",
			"D10_HASH_MODE=fail",
		)
		hashEnv.fakeBin = shimDir + string(os.PathListSeparator) + base.fakeBin
		hashTag := uniqueContainerTestTag(t, "d11-tag-f1-prevent")
		hashOut := filepath.Join(t.TempDir(), "out")
		hashOutput, hashErr := hashEnv.run(t, fixture, hashTag, hashOut)
		if hashErr == nil {
			t.Fatalf("F1 hash failure unexpectedly succeeded:\n%s", hashOutput)
		}
		if _, statErr := os.Stat(filepath.Join(hashOut, "container-manifest.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("F1 hash failure left success manifest: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(hashOut, "FAILED")); statErr != nil {
			t.Fatalf("F1 hash failure missing FAILED: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(base.stateDir, "tag-"+hashTag)); !os.IsNotExist(statErr) {
			t.Fatalf("F1 hash failure published tag: %v", statErr)
		}
		if strings.Contains(dockerLogOf(hashOutput), "tag "+runtimeID+" "+hashTag) || strings.Contains(dockerLogOf(hashOutput), "tag "+"sha256:") {
			t.Fatalf("F1 hash failure attempted tag publication:\n%s", dockerLogOf(hashOutput))
		}
		hashFields := d11ReadFailedFields(t, hashOut)
		if hashFields["tag_publication_attempted"] != "" || hashFields["tag_cleanup"] != "" {
			t.Fatalf("F1 pre-tag failure recorded tag attempt/cleanup: %v", hashFields)
		}
	})
}
