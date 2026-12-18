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
	"strings"
	"testing"
	"time"
)

const fakeContainerDockerScript = `#!/usr/bin/env bash
set -u
printf '%s\n' "$*" >> "$FAKE_DOCKER_LOG"
all="$*"
cmd="${1:-}"; shift || true
case "$cmd" in
  image)
    sub="${1:-}"; shift || true
    case "$sub" in
      inspect)
        fmt=""; target=""
        while [ "$#" -gt 0 ]; do
          case "$1" in
            --format) fmt="${2:-}"; shift 2 ;;
            *) target="$1"; shift ;;
          esac
        done
        case "$target" in
          "$FAKE_IMAGE_TAG"|"$FAKE_IMAGE_TAG-build")
            if [ ! -f "$FAKE_BUILT_MARKER" ]; then exit 1; fi
            ;;
        esac
        case "$fmt" in
          "") echo '[{"Id":"sha256:fakeimageid"}]' ;;
          *Config.Entrypoint*) echo '["/opt/rbee/bin/rbee-deploy"]' ;;
          *Config.User*) echo '10001:10001' ;;
          *json\ .Config*) echo '{"User":"10001:10001"}' ;;
          *Os*Architecture*) echo 'linux/amd64' ;;
          *RepoDigests*) echo '["alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b"]' ;;
          *Id*) echo 'sha256:fakeimageid' ;;
          *) echo 'sha256:fakeimageid' ;;
        esac
        exit 0
        ;;
    esac
    ;;
  build)
    [ "${FAKE_DOCKER_BUILD_FAIL:-0}" = "1" ] && exit 1
    touch "$FAKE_BUILT_MARKER"
    exit 0
    ;;
  run)
    prev=""; script=""; is_build=0
    for a in "$@"; do
      [ "$a" = "${FAKE_IMAGE_TAG}-build" ] && is_build=1
      if [ "$prev" = "-c" ]; then script="$a"; fi
      prev="$a"
    done
    case "$script" in
      *"apk info -v | sort"*)
        if [ "$is_build" -eq 1 ]; then
          awk '/^# build-packages$/{f=1;next}/^# runtime-packages$/{f=0}f' "$FAKE_LOCK_FILE"
        else
          awk '/^# runtime-packages$/{f=1;next}f' "$FAKE_LOCK_FILE"
        fi
        exit 0 ;;
      *"/etc/apk/repositories"*)
        printf 'https://dl-cdn.alpinelinux.org/alpine/v3.24/main\nhttps://dl-cdn.alpinelinux.org/alpine/v3.24/community\n'
        exit 0 ;;
      *"id -u"*) echo 'ldd-ok'; exit 0 ;;
      *"/tmp/rbee-invalid.json"*)
        printf '%s\n' "${FAKE_DOCKER_PROFILE_OUT:-2026/01/01 00:00:00 Invalid configuration: security.mode mtls requires cert_file, key_file, ca_file and credentials_file}" >&2
        exit "${FAKE_DOCKER_PROFILE_RC:-1}" ;;
      *"find /"*) echo 'drwxr-xr-x 755 0:0 /'; exit 0 ;;
      "")
        case "$all" in
          *"-config /etc/rbee/missing.json"*)
            printf '%s\n' "${FAKE_DOCKER_CONFIG_OUT:-2026/01/01 00:00:00 Invalid configuration: open config \"/etc/rbee/missing.json\": open /etc/rbee/missing.json: no such file or directory}" >&2
            exit "${FAKE_DOCKER_CONFIG_RC:-1}" ;;
          *" launch "*)
            printf '%s\n' "${FAKE_DOCKER_NEG_OUT:-launch failed: DISPLAY environment variable is required}" >&2
            exit "${FAKE_DOCKER_NEG_RC:-1}" ;;
        esac
        exit 0 ;;
    esac
    exit 0
    ;;
  create) echo 'sha256:fakecontainer'; exit 0 ;;
  export) tar -cf - -T /dev/null; exit 0 ;;
  history|rmi|rm) exit 0 ;;
  *) exit 0 ;;
esac
`

func runContainerFixtureBuild(t *testing.T, fixture snapshotFixture, tag, outDir string, env ...string) (string, error) {
	t.Helper()
	requireDeployBuildTools(t)
	fakeBin := t.TempDir()
	shim := filepath.Join(fakeBin, "docker")
	writeFixtureFile(t, shim, fakeContainerDockerScript, 0o755)
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	marker := filepath.Join(t.TempDir(), "built.marker")
	tmp := t.TempDir()
	cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build-container.sh"),
		"--expected-rev", fixture.rev,
		"--image-tag", tag,
		"--output-dir", outDir,
	)
	cmd.Env = append(os.Environ(),
		"PATH="+fakeBin+":"+os.Getenv("PATH"),
		"TMPDIR="+tmp,
		"FAKE_DOCKER_LOG="+dockerLog,
		"FAKE_IMAGE_TAG="+tag,
		"FAKE_BUILT_MARKER="+marker,
		"FAKE_LOCK_FILE="+filepath.Join(fixture.repo, "deploy", "container-package-lock.txt"),
	)
	cmd.Env = append(cmd.Env, env...)
	output, err := cmd.CombinedOutput()
	return string(output) + "\nDOCKER_LOG:\n" + readOptionalFile(dockerLog), err
}

func readOptionalFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "<absent>"
	}
	return string(data)
}

func requireFailedContainerBuild(t *testing.T, output string, err error, outDir, tag, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("container build unexpectedly succeeded:\n%s", output)
	}
	if want != "" && !strings.Contains(output, want) {
		t.Fatalf("container build failure = %v, want %q:\n%s", err, want, output)
	}
	if _, statErr := os.Stat(filepath.Join(outDir, "FAILED")); statErr != nil {
		t.Fatalf("failed container build missing FAILED marker: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(outDir, "container-manifest.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("failed container build left a successful receipt: %v", statErr)
	}
	dockerLog := ""
	if idx := strings.Index(output, "DOCKER_LOG:\n"); idx >= 0 {
		dockerLog = output[idx+len("DOCKER_LOG:\n"):]
	}
	wantRMICleanup := "rmi -f " + tag + " " + tag + "-build"
	if !strings.Contains(dockerLog, wantRMICleanup) {
		t.Fatalf("failed container build did not clean owned tags (%q):\n%s", wantRMICleanup, output)
	}
	for _, line := range strings.Split(dockerLog, "\n") {
		if strings.HasPrefix(line, "rmi ") && line != wantRMICleanup {
			t.Fatalf("failed container build removed unexpected image resources %q:\n%s", line, output)
		}
	}
}

func TestD07BuildContainerNegativeSmokeClassification(t *testing.T) {
	fixture := newSnapshotFixture(t)
	t.Run("expected refusals produce classified receipts", func(t *testing.T) {
		tag := "d07-container-ok"
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := runContainerFixtureBuild(t, fixture, tag, outDir)
		if err != nil {
			t.Fatalf("expected container smoke build failed: %v\n%s", err, output)
		}
		manifest := filepath.Join(outDir, "container-manifest.txt")
		checks := map[string]string{
			"image_tag":                    tag,
			"image_id":                     "sha256:fakeimageid",
			"image_platform":               "linux/amd64",
			"image_user":                   "10001:10001",
			"image_exposed_ports":          "none",
			"smoke_negative_expected_exit": "1",
			"smoke_negative_exit":          "1",
			"smoke_negative_diagnostic":    "display_required",
			"smoke_config_expected_exit":   "1",
			"smoke_config_exit":            "1",
			"smoke_config_diagnostic":      "config_open_failed",
			"smoke_profile_expected_exit":  "1",
			"smoke_profile_exit":           "1",
			"smoke_profile_diagnostic":     "invalid_security_profile_material",
			"smoke_image_id_after":         "sha256:fakeimageid",
			"rootfs_inventory_scope":       "merged_image_filesystem_tar_inventory_not_security_scan",
		}
		for key, want := range checks {
			if got := manifestField(t, manifest, key); got != want {
				t.Fatalf("manifest %s = %q, want %q", key, got, want)
			}
		}
		if _, statErr := os.Stat(filepath.Join(outDir, "FAILED")); !os.IsNotExist(statErr) {
			t.Fatalf("successful container build has FAILED marker: %v", statErr)
		}
		if strings.Contains(output, "rmi -f ") {
			t.Fatalf("successful container build cleaned its successful tags:\n%s", output)
		}
		for _, logName := range []string{"smoke.log", "smoke-failclosed.log", "smoke-config-failclosed.log", "smoke-profile-failclosed.log"} {
			data, err := os.ReadFile(filepath.Join(outDir, logName))
			if err != nil || len(data) == 0 {
				t.Fatalf("expected smoke log %s missing or empty: %v", logName, err)
			}
		}
	})

	failureCases := []struct {
		name string
		env  []string
		want string
	}{
		{
			name: "docker 125 is not application refusal",
			env:  []string{"FAKE_DOCKER_NEG_RC=125", "FAKE_DOCKER_NEG_OUT=docker: Error response from daemon: simulated engine failure"},
			want: "expected RBee helper exit 1, got 125",
		},
		{
			name: "docker 126 is not application refusal",
			env:  []string{"FAKE_DOCKER_NEG_RC=126", "FAKE_DOCKER_NEG_OUT=OCI runtime exec failed: simulated"},
			want: "expected RBee helper exit 1, got 126",
		},
		{
			name: "docker 127 is not application refusal",
			env:  []string{"FAKE_DOCKER_NEG_RC=127", "FAKE_DOCKER_NEG_OUT=exec: simulated command not found"},
			want: "expected RBee helper exit 1, got 127",
		},
		{
			name: "signal termination is not application refusal",
			env:  []string{"FAKE_DOCKER_NEG_RC=137", "FAKE_DOCKER_NEG_OUT=Killed"},
			want: "expected RBee helper exit 1, got 137",
		},
		{
			name: "zero exit cannot be failure",
			env:  []string{"FAKE_DOCKER_NEG_RC=0", "FAKE_DOCKER_NEG_OUT=launch failed: DISPLAY environment variable is required"},
			want: "expected RBee helper exit 1, got 0",
		},
		{
			name: "exit 1 unrelated diagnostic rejected",
			env:  []string{"FAKE_DOCKER_NEG_RC=1", "FAKE_DOCKER_NEG_OUT=docker: Error response from daemon: unrelated failure"},
			want: "container negative smoke produced an unexpected diagnostic",
		},
		{
			name: "config negative engine error rejected",
			env:  []string{"FAKE_DOCKER_CONFIG_RC=125", "FAKE_DOCKER_CONFIG_OUT=docker: Error response from daemon: simulated engine failure"},
			want: "container missing-config smoke expected RBee exit 1, got 125",
		},
		{
			name: "config negative zero exit rejected",
			env:  []string{"FAKE_DOCKER_CONFIG_RC=0"},
			want: "container missing-config smoke expected RBee exit 1, got 0",
		},
		{
			name: "config negative unrelated diagnostic rejected",
			env:  []string{"FAKE_DOCKER_CONFIG_RC=1", "FAKE_DOCKER_CONFIG_OUT=unrelated refusal"},
			want: "container missing-config smoke produced an unexpected diagnostic",
		},
		{
			name: "profile negative zero exit rejected",
			env:  []string{"FAKE_DOCKER_PROFILE_RC=0"},
			want: "container invalid-profile smoke expected RBee exit 1, got 0",
		},
		{
			name: "profile negative unrelated diagnostic rejected",
			env:  []string{"FAKE_DOCKER_PROFILE_RC=1", "FAKE_DOCKER_PROFILE_OUT=unrelated profile error"},
			want: "container invalid-profile smoke produced an unexpected diagnostic",
		},
	}
	for _, tc := range failureCases {
		t.Run(tc.name, func(t *testing.T) {
			tag := "d07-neg-" + strings.ReplaceAll(strings.ToLower(tc.name[:min(12, len(tc.name))]), " ", "-")
			tag = strings.TrimRight(tag, ".")
			outDir := filepath.Join(t.TempDir(), "out")
			output, err := runContainerFixtureBuild(t, fixture, tag, outDir, tc.env...)
			requireFailedContainerBuild(t, output, err, outDir, tag, tc.want)
		})
	}

	t.Run("exclusive tag lock blocks concurrent invocation before docker access", func(t *testing.T) {
		requireDeployBuildTools(t)
		tag := "d07-locked-tag"
		tmp := t.TempDir()
		fakeBin := t.TempDir()
		writeFixtureFile(t, filepath.Join(fakeBin, "docker"), fakeContainerDockerScript, 0o755)
		dockerLog := filepath.Join(t.TempDir(), "docker.log")
		lockRoot := filepath.Join(tmp, "rbee-container-tag-locks")
		if err := os.Mkdir(lockRoot, 0o700); err != nil {
			t.Fatalf("mkdir lock root: %v", err)
		}
		lockPath := filepath.Join(lockRoot, tag+".lock")
		ready := filepath.Join(t.TempDir(), "ready")
		holder := exec.Command("bash", "-c", `exec 9>"$1"; flock 9; : > "$2"; sleep 30`, "holder", lockPath, ready)
		if err := holder.Start(); err != nil {
			t.Fatalf("start lock holder: %v", err)
		}
		t.Cleanup(func() {
			_ = holder.Process.Kill()
			_ = holder.Wait()
		})
		deadline := time.Now().Add(3 * time.Second)
		for {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("lock holder did not become ready")
			}
			time.Sleep(10 * time.Millisecond)
		}
		outDir := filepath.Join(t.TempDir(), "out")
		cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build-container.sh"),
			"--expected-rev", fixture.rev,
			"--image-tag", tag,
			"--output-dir", outDir,
		)
		cmd.Env = append(os.Environ(),
			"PATH="+fakeBin+":"+os.Getenv("PATH"),
			"TMPDIR="+tmp,
			"FAKE_DOCKER_LOG="+dockerLog,
			"FAKE_IMAGE_TAG="+tag,
			"FAKE_BUILT_MARKER="+filepath.Join(t.TempDir(), "built.marker"),
			"FAKE_LOCK_FILE="+filepath.Join(fixture.repo, "deploy", "container-package-lock.txt"),
		)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), "already locked by another build invocation") {
			t.Fatalf("concurrent invocation result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("concurrent invocation created output: %v", statErr)
		}
		if data, readErr := os.ReadFile(dockerLog); readErr == nil && len(data) != 0 {
			t.Fatalf("concurrent invocation accessed Docker before lock denial:\n%s", data)
		}
		// A second tag occupies an independent lock and is not blocked by the
		// first tag's lock.
		otherTag := "d07-independent-tag"
		otherOut := filepath.Join(t.TempDir(), "other-out")
		otherOutput, otherErr := runContainerFixtureBuildWithTmp(t, fixture, otherTag, otherOut, tmp)
		if otherErr != nil {
			t.Fatalf("independent tag build failed while another tag was locked: %v\n%s", otherErr, otherOutput)
		}
	})
}

func runContainerFixtureBuildWithTmp(t *testing.T, fixture snapshotFixture, tag, outDir, tmp string) (string, error) {
	t.Helper()
	fakeBin := t.TempDir()
	writeFixtureFile(t, filepath.Join(fakeBin, "docker"), fakeContainerDockerScript, 0o755)
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build-container.sh"),
		"--expected-rev", fixture.rev,
		"--image-tag", tag,
		"--output-dir", outDir,
	)
	cmd.Env = append(os.Environ(),
		"PATH="+fakeBin+":"+os.Getenv("PATH"),
		"TMPDIR="+tmp,
		"FAKE_DOCKER_LOG="+dockerLog,
		"FAKE_IMAGE_TAG="+tag,
		"FAKE_BUILT_MARKER="+filepath.Join(t.TempDir(), "built.marker"),
		"FAKE_LOCK_FILE="+filepath.Join(fixture.repo, "deploy", "container-package-lock.txt"),
	)
	out, err := cmd.CombinedOutput()
	return string(out) + "\nDOCKER_LOG:\n" + readOptionalFile(dockerLog), err
}
