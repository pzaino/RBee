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
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const fakeContainerDockerScript = `#!/usr/bin/env bash
set -u
state="${FAKE_DOCKER_STATE:?}"
log="${FAKE_DOCKER_LOG:?}"
printf '%s\n' "$*" >> "$log"

maybe_barrier() {
  local point="$1"
  [ -n "${FAKE_DOCKER_BARRIER_POINT:-}" ] || return 0
  [ "$point" = "$FAKE_DOCKER_BARRIER_POINT" ] || return 0
  if [ -n "${FAKE_DOCKER_READY_FILE:-}" ]; then : > "$FAKE_DOCKER_READY_FILE"; fi
  if [ -n "${FAKE_DOCKER_RELEASE_FIFO:-}" ]; then IFS= read -r _ < "$FAKE_DOCKER_RELEASE_FIFO" || true; fi
}

base_id="sha256:3ea06e4cb95e726ea6c6cc4377570ac4c4050d78710004cbd631ca809daf7e8e"
base_digest="alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b"
sentinel_zero="sha256:$(printf 'rbee-d08-sentinel' | sha256sum | awk '{print $1}')"
sentinel_retag="sha256:$(printf 'rbee-d08-retag-sentinel' | sha256sum | awk '{print $1}')"
container_sentinel_zero="$(printf 'rbee-d12-container-sentinel' | sha256sum | awk '{print $1}')"

cmd="${1:-}"
shift || true
case "$cmd" in
  context)
    sub="${1:-}"
    shift || true
    [ "$sub" = "show" ] || exit 1
    maybe_barrier context_show
    [ "${FAKE_DOCKER_CONTEXT_ERROR:-0}" = "1" ] && exit 1
    printf '%s\n' "${FAKE_DOCKER_CONTEXT:-default}"
    exit 0
    ;;
  version)
    fmt=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --format) fmt="${2:-}"; shift 2 ;;
        --format=*) fmt="${1#--format=}"; shift ;;
        *) shift ;;
      esac
    done
    [ "${FAKE_DOCKER_VERSION_ERROR:-0}" = "1" ] && exit 1
    case "$fmt" in
      *Client.Version*) printf '%s\n' "${FAKE_DOCKER_CLIENT_VERSION:-29.9.2-ce}" ;;
      *Server.Version*) printf '%s\n' "${FAKE_DOCKER_SERVER_VERSION:-29.9.2-ce}" ;;
      *) printf '%s\n' "${FAKE_DOCKER_CLIENT_VERSION:-29.9.2-ce}" ;;
    esac
    exit 0
    ;;
  buildx)
    sub="${1:-}"
    shift || true
    case "$sub" in
      version)
        [ "${FAKE_DOCKER_BUILDX_VERSION_ERROR:-0}" = "1" ] && exit 1
        printf '%s\n' "${FAKE_DOCKER_BUILDX_VERSION_LINE:-github.com/docker/buildx 0.38.1 v0.38.1}"
        exit 0
        ;;
      inspect)
        maybe_barrier buildx_inspect
        [ "${FAKE_DOCKER_BUILDX_INSPECT_ERROR:-0}" = "1" ] && exit 1
        [ "${FAKE_DOCKER_BUILDER_OUTPUT_EMPTY:-0}" = "1" ] && exit 0
        if [ -n "${FAKE_DOCKER_BUILDER_OUTPUT:-}" ]; then
          printf '%s\n' "$FAKE_DOCKER_BUILDER_OUTPUT"
          exit 0
        fi
        printf 'Name:          %s\n' "${FAKE_DOCKER_BUILDER_NAME:-default}"
        printf 'Driver:        %s\n' "${FAKE_DOCKER_BUILDER_DRIVER:-docker}"
        printf '\nNodes:\n'
        printf 'Name:             %s\n' "${FAKE_DOCKER_BUILDER_NODE_NAME:-default}"
        printf 'Endpoint:         %s\n' "${FAKE_DOCKER_BUILDER_ENDPOINT:-default}"
        printf 'Status:           %s\n' "${FAKE_DOCKER_BUILDER_STATUS:-running}"
        printf 'BuildKit version: %s\n' "${FAKE_DOCKER_BUILDER_BUILDKIT:-v0.34.0}"
        if [ "${FAKE_DOCKER_BUILDER_SECOND_NODE:-0}" = "1" ]; then
          printf 'Name:             remote-node\n'
          printf 'Endpoint:         remote-endpoint\n'
          printf 'Status:           running\n'
          printf 'BuildKit version: v0.34.0\n'
        fi
        exit 0
        ;;
      *) exit 1 ;;
    esac
    ;;
  image)
    sub="${1:-}"
    shift || true
    case "$sub" in
      inspect)
        fmt=""
        target=""
        while [ "$#" -gt 0 ]; do
          case "$1" in
            --format) fmt="${2:-}"; shift 2 ;;
            --format=*) fmt="${1#--format=}"; shift ;;
            --*) shift ;;
            *) target="$1"; shift ;;
          esac
        done
        maybe_barrier image_inspect
        [ -n "$target" ] || exit 1
        id=""
        is_base=0
        if [[ "$target" =~ ^sha256:[0-9a-f]{64}$ ]]; then
          if [ -f "$state/id-$target.kind" ]; then
            id="$target"
          elif [ "$target" = "$base_id" ]; then
            id="$target"
            is_base=1
          else
            echo "Error response from daemon: No such image: $target" >&2
            exit 1
          fi
        elif [[ "$target" == *"@sha256:"* ]]; then
          if [ "$target" = "$base_digest" ]; then
            id="$base_id"
            is_base=1
          else
            echo "Error response from daemon: No such image: $target" >&2
            exit 1
          fi
        else
          tagfile="$state/tag-$target"
          if [ -f "$tagfile" ]; then
            id="$(cat "$tagfile")"
          else
            if [ "${FAKE_DOCKER_TAG_INSPECT_ERROR:-0}" = "1" ]; then
              echo "Error response from daemon: permission denied" >&2
              exit 1
            fi
            echo "Error response from daemon: No such image: $target:latest" >&2
            exit 1
          fi
        fi
        if [ -z "$fmt" ]; then
          printf '[{"Id":"%s","Config":{"User":"10001:10001","Entrypoint":["/opt/rbee/bin/rbee-deploy"],"Labels":{}}}]\n' "$id"
          exit 0
        fi
        case "$fmt" in
          *'json .RepoDigests'*)
            if [ "$is_base" = "1" ]; then
              printf '["%s"]\n' "$base_digest"
            else
              printf '[]\n'
            fi
            ;;
          *'Os'*'Architecture'*)
            if [ "$is_base" = "1" ]; then
              printf '%s\n' "${FAKE_DOCKER_ARCH:-linux/amd64}"
            else
              printf '%s\n' "${FAKE_DOCKER_BUILT_ARCH:-${FAKE_DOCKER_ARCH:-linux/amd64}}"
            fi
            ;;
          *'len .Config.ExposedPorts'*) printf '%s\n' "${FAKE_DOCKER_EXPOSED_PORTS_COUNT:-0}" ;;
          *'Config.User'*) printf '%s\n' "${FAKE_DOCKER_USER:-10001:10001}" ;;
          *'Config.Entrypoint'*) printf '%s\n' "${FAKE_DOCKER_ENTRYPOINT:-[\"/opt/rbee/bin/rbee-deploy\"]}" ;;
          *'json .Config'*)
            printf '{"User":"%s","Entrypoint":%s}\n' "${FAKE_DOCKER_USER:-10001:10001}" "${FAKE_DOCKER_ENTRYPOINT:-[\"/opt/rbee/bin/rbee-deploy\"]}"
            ;;
          *'index .Config.Labels'*)
            key="$(printf '%s' "$fmt" | sed -n 's/.*Config.Labels "\([^"]*\)".*/\1/p')"
            label_file="$state/id-$id.labels"
            if [ -n "$key" ] && [ -f "$label_file" ]; then
              awk -F= -v k="$key" '$1 == k { print substr($0, index($0, "=") + 1); found=1; exit } END { if (!found) print "<no value>" }' "$label_file"
            else
              printf '%s\n' '<no value>'
            fi
            ;;
          *)
            printf '%s\n' "$id"
            ;;
        esac
        exit 0
        ;;
    esac
    ;;
  build)
    iid=""
    target=""
    label_lines=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --iidfile) iid="${2:-}"; shift 2 ;;
        --target) target="${2:-}"; shift 2 ;;
        --label) label_lines="${label_lines}${2:-}"$'\n'; shift 2 ;;
        --build-arg|--platform|-f|--file|--builder) shift 2 ;;
        --*) shift ;;
        *) shift ;;
      esac
    done
    invocation="$(printf '%s' "$label_lines" | sed -n 's/^rbee.container.invocation=//p' | head -n 1)"
    [ -n "$invocation" ] || invocation="no-invocation"
    maybe_barrier "build_${target}"
    if [ "${FAKE_DOCKER_BUILD_FAIL_TARGET:-}" = "$target" ] || [ "${FAKE_DOCKER_BUILD_FAIL:-0}" = "1" ]; then
      echo "fake docker build failure" >&2
      exit 1
    fi
    digest="$(printf '%s' "${target}:${invocation}:${FAKE_DOCKER_BUILD_SALT:-}" | sha256sum | awk '{print $1}')"
    id="sha256:${digest}"
    if [ "${FAKE_DOCKER_BAD_ID_TARGET:-}" = "$target" ]; then
      case "${FAKE_DOCKER_BAD_ID_MODE:-prefix}" in
        prefix) id="sha256:${digest:0:24}" ;;
        noprefix) id="${digest}" ;;
        empty) id="" ;;
      esac
    fi
    if [[ "$id" =~ ^sha256:[0-9a-f]{64}$ ]]; then
      printf '%s\n' "$target" > "$state/id-$id.kind"
      printf '%s' "$label_lines" > "$state/id-$id.labels"
      if [ "${FAKE_DOCKER_DROP_RUNTIME_AFTER_BUILD:-0}" = "1" ] && [ "$target" = "runtime" ]; then
        rm -f "$state/id-$id.kind"
      fi
    fi
    if [ -n "$iid" ]; then
      mkdir -p "$(dirname "$iid")"
      printf '%s\n' "$id" > "$iid"
    fi
    if [ "$target" = "runtime" ] && [ "${FAKE_DOCKER_INJECT_TAG_AFTER_RUNTIME:-0}" = "1" ] && [ -n "${FAKE_IMAGE_TAG:-}" ]; then
      printf '%s\n' "$sentinel_zero" > "$state/tag-${FAKE_IMAGE_TAG}"
    fi
    exit 0
    ;;
  run)
    image=""
    script=""
    prev=""
    all=" $* "
    for a in "$@"; do
      [[ "$a" =~ ^sha256:[0-9a-f]{64}$ ]] && image="$a"
      [ "$prev" = "-c" ] && script="$a"
      prev="$a"
    done
    maybe_barrier run
    if [ -z "$image" ] || [ ! -f "$state/id-$image.kind" ]; then
      echo "Error response from daemon: No such image: $image" >&2
      exit 1
    fi
    kind="$(cat "$state/id-$image.kind")"
    case "$script" in
      *"apk info -v | sort"*)
        if [ "$kind" = "build" ]; then
          awk '/^# build-packages$/{f=1;next}/^# runtime-packages$/{f=0}f' "$FAKE_LOCK_FILE"
        else
          awk '/^# runtime-packages$/{f=1;next}f' "$FAKE_LOCK_FILE"
        fi
        [ "${FAKE_DOCKER_EXTRA_PACKAGE:-0}" = "1" ] && [ "$kind" = "runtime" ] && printf '%s\n' 'extra-unexpected-package-9.9-r9'
        exit 0
        ;;
      *"/etc/apk/repositories"*)
        printf 'https://dl-cdn.alpinelinux.org/alpine/v3.24/main\nhttps://dl-cdn.alpinelinux.org/alpine/v3.24/community\n'
        exit 0
        ;;
      *"id -u"*)
        printf 'ldd-ok\n'
        exit 0
        ;;
      *"/tmp/rbee-invalid.json"*)
        printf '%s\n' "${FAKE_DOCKER_PROFILE_OUT:-2026/01/01 00:00:00 Invalid configuration: security.mode mtls requires cert_file, key_file, ca_file and credentials_file}" >&2
        exit "${FAKE_DOCKER_PROFILE_RC:-1}"
        ;;
    esac
    case "$all" in
      *" -config /etc/rbee/missing.json "*|*" -config /etc/rbee/missing.json"*)
        printf '%s\n' "${FAKE_DOCKER_CONFIG_OUT:-2026/01/01 00:00:00 Invalid configuration: open config \"/etc/rbee/missing.json\": open /etc/rbee/missing.json: no such file or directory}" >&2
        exit "${FAKE_DOCKER_CONFIG_RC:-1}"
        ;;
      *" launch "*)
        printf '%s\n' "${FAKE_DOCKER_NEG_OUT:-launch failed: DISPLAY environment variable is required}" >&2
        exit "${FAKE_DOCKER_NEG_RC:-1}"
        ;;
    esac
    exit 0
    ;;
  create)
    name=""
    image=""
    cidfile=""
    invocation=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --name) name="${2:-}"; shift 2 ;;
        --label)
          label_value="${2:-}"
          case "$label_value" in
            rbee.container.invocation=*) invocation="${label_value#rbee.container.invocation=}" ;;
          esac
          shift 2
          ;;
        --cidfile) cidfile="${2:-}"; shift 2 ;;
        --network|--user|--entrypoint|--tmpfs|--cap-drop|--security-opt|--ulimit|--pids-limit|--memory) shift 2 ;;
        --*) shift ;;
        *) image="$1"; shift ;;
      esac
    done
    maybe_barrier create
    : > "$state/d12-create-attempted"
    if [ "${FAKE_DOCKER_D12_CREATE_MODE:-success}" = "fail-no-mutation" ] || [ "${FAKE_DOCKER_CREATE_FAIL:-0}" = "1" ]; then
      echo "fake docker create failure" >&2
      exit 1
    fi
    cid="$(printf 'container:%s:%s:%s' "$name" "$image" "${FAKE_DOCKER_CONTAINER_SALT:-}" | sha256sum | awk '{print $1}')"
    {
      printf 'id=%s\n' "$cid"
      printf 'name=%s\n' "$name"
      printf 'image=%s\n' "$image"
      printf 'invocation=%s\n' "$invocation"
      printf 'status=%s\n' "${FAKE_DOCKER_CONTAINER_STATUS:-created}"
      printf 'running=%s\n' "${FAKE_DOCKER_CONTAINER_RUNNING:-false}"
    } > "$state/container-$cid"
    printf '%s\n' "$cid" > "$state/container-name-$name"
    if [ "${FAKE_DOCKER_CIDFILE_OMIT:-0}" != "1" ] && [ -n "$cidfile" ]; then
      mkdir -p "$(dirname "$cidfile")"
      case "${FAKE_DOCKER_D12_CIDFILE_MODE:-own}" in
        conflict) printf '%s\n' "${FAKE_DOCKER_CONFLICT_CONTAINER_ID:-$container_sentinel_zero}" > "$cidfile" ;;
        malformed) printf 'not-a-container-id\n' > "$cidfile" ;;
        *) printf '%s\n' "$cid" > "$cidfile" ;;
      esac
    fi
    case "${FAKE_DOCKER_D12_CREATE_MODE:-success}" in
      mutate-error-no-id)
        printf 'simulated create client error after container state mutation\n' >&2
        exit 37
        ;;
      mutate-error-with-id)
        printf '%s\n' "$cid"
        printf 'simulated create client error after container state mutation\n' >&2
        exit 37
        ;;
      success-malformed-id)
        printf 'sha256:not-a-container-id\n'
        exit 0
        ;;
      success-missing-id)
        exit 0
        ;;
      *)
        printf '%s\n' "$cid"
        exit 0
        ;;
    esac
    ;;
  container)
    sub="${1:-}"
    shift || true
    [ "$sub" = "inspect" ] || exit 1
    fmt=""
    target=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --format) fmt="${2:-}"; shift 2 ;;
        --format=*) fmt="${1#--format=}"; shift ;;
        --*) shift ;;
        *) target="$1"; shift ;;
      esac
    done
    maybe_barrier container_inspect
    pre_mode="${FAKE_DOCKER_D12_PRECHECK_INSPECT_MODE:-}"
    post_mode="${FAKE_DOCKER_D12_CONTAINER_INSPECT_MODE:-}"
    post_rm_mode="${FAKE_DOCKER_D12_POST_RM_INSPECT_MODE:-}"
    inspect_mode="success"
    if [ ! -f "$state/d12-create-attempted" ] && [ -n "$pre_mode" ]; then
      inspect_mode="$pre_mode"
    elif [ -f "$state/d12-create-attempted" ] && [ -n "$post_mode" ]; then
      inspect_mode="$post_mode"
    fi
    if [ -f "$state/d12-rm-attempted" ] && [ -n "$post_rm_mode" ]; then
      inspect_mode="$post_rm_mode"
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
      timeout)
        printf 'docker container inspect timed out\n' >&2
        exit 124
        ;;
      malformed)
        printf 'not-a-container-inspect-record\n'
        exit 0
        ;;
      no-such)
        printf 'Error response from daemon: No such container: %s\n' "$target" >&2
        exit 1
        ;;
    esac
    if [ ! -f "$state/d12-create-attempted" ] && [ "${FAKE_DOCKER_D12_PRECHECK_NAME_PRESENT:-0}" = "1" ] && [[ "$target" == rbee-d08-inspect-* ]]; then
      printf '%s\n' "${FAKE_DOCKER_D12_PRECHECK_ID:-$container_sentinel_zero}" "/$target" "$sentinel_zero" "unrelated-precheck" "running" "true"
      exit 0
    fi
    cfile="$state/container-$target"
    if [ ! -f "$cfile" ] && [ -f "$state/container-name-$target" ]; then
      mapped_cid="$(cat "$state/container-name-$target" 2>/dev/null || true)"
      if [ -n "$mapped_cid" ]; then
        cfile="$state/container-$mapped_cid"
      fi
    fi
    if [ ! -f "$cfile" ]; then
      echo "Error response from daemon: No such container: $target" >&2
      exit 1
    fi
    id="$(sed -n 's/^id=//p' "$cfile" | head -n 1)"
    name="$(sed -n 's/^name=//p' "$cfile" | head -n 1)"
    image="$(sed -n 's/^image=//p' "$cfile" | head -n 1)"
    invocation="$(sed -n 's/^invocation=//p' "$cfile" | head -n 1)"
    status="$(sed -n 's/^status=//p' "$cfile" | head -n 1)"
    running="$(sed -n 's/^running=//p' "$cfile" | head -n 1)"
    if [ -z "$id" ]; then id="$target"; fi
    if [ "${FAKE_DOCKER_CONTAINER_IMAGE_MISMATCH:-0}" = "1" ]; then image="$sentinel_zero"; fi
    if [ "${FAKE_DOCKER_CONTAINER_LABEL_MISMATCH:-0}" = "1" ]; then invocation="not-$invocation"; fi
    if [ "${FAKE_DOCKER_CONTAINER_NAME_MISMATCH:-0}" = "1" ]; then name="${name}-unrelated"; fi
    case "$fmt" in
      *'.State.Status'*)
        printf '%s\n' "$id" "/$name" "$image" "${invocation:-<no value>}" "$status" "$running"
        ;;
      *'.Image'*) printf '%s\n' "$image" ;;
      *'.Id'*) printf '%s\n' "$id" ;;
      *) printf '%s\n' "$id" ;;
    esac
    exit 0
    ;;
  export)
    target="${1:-}"
    maybe_barrier export
    if [ "${FAKE_DOCKER_EXPORT_FAIL:-0}" = "1" ]; then
      echo "fake docker export failure" >&2
      exit 37
    fi
    if [ ! -f "$state/container-$target" ]; then
      echo "Error response from daemon: No such container: $target" >&2
      exit 1
    fi
    tmp="$(mktemp "$state/export.XXXXXX")"
    printf 'fixture-rootfs-entry\n' > "$tmp"
    tar --numeric-owner -cf - -C "$state" "$(basename "$tmp")"
    rm -f "$tmp"
    exit 0
    ;;
  tag)
    source="${1:-}"
    target="${2:-}"
    maybe_barrier tag_publish
    published="$source"
    if [ "${FAKE_DOCKER_RETAG_ON_TAG:-0}" = "1" ]; then
      published="$sentinel_retag"
    fi
    printf '%s\n' "$published" > "$state/tag-$target"
    exit 0
    ;;
  rmi)
    for target in "$@"; do
      case "$target" in -*) continue ;; esac
      rm -f "$state/tag-$target"
    done
    exit 0
    ;;
  rm)
    maybe_barrier rm
    : > "$state/d12-rm-attempted"
    for target in "$@"; do
      case "$target" in -*) continue ;; esac
      cfile="$state/container-$target"
      if [ ! -f "$cfile" ] && [ -f "$state/container-name-$target" ]; then
        mapped_cid="$(cat "$state/container-name-$target" 2>/dev/null || true)"
        if [ -n "$mapped_cid" ]; then
          cfile="$state/container-$mapped_cid"
        fi
      fi
      cname=""
      if [ -f "$cfile" ]; then
        cname="$(sed -n 's/^name=//p' "$cfile" | head -n 1)"
      fi
      case "${FAKE_DOCKER_D12_RM_MODE:-success}" in
        fail)
          printf 'Error response from daemon: simulated container remove failure\n' >&2
          exit 1
          ;;
        mutate-then-error)
          [ -n "$cname" ] && rm -f "$state/container-name-$cname"
          rm -f "$cfile"
          printf 'Error response from daemon: simulated container remove client error\n' >&2
          exit 1
          ;;
        success-but-remain)
          exit 0
          ;;
      esac
      if [ -f "$cfile" ]; then
        [ -n "$cname" ] && rm -f "$state/container-name-$cname"
        rm -f "$cfile"
      fi
    done
    exit 0
    ;;
  history)
    image="${!#:-}"
    printf '{"Id":"%s","CreatedBy":"fixture"}\n' "$image"
    exit 0
    ;;
  *)
    echo "fake docker: unsupported command $cmd" >&2
    exit 1
    ;;
esac
`

type containerBuildEnv struct {
	stateDir  string
	dockerLog string
	fakeBin   string
	lockFile  string
	tmpDir    string
	extraEnv  []string
}

var containerTestTagSeq atomic.Uint64

func uniqueContainerTestTag(t *testing.T, prefix string) string {
	t.Helper()
	return fmt.Sprintf("%s-%d-%d", prefix, os.Getpid(), containerTestTagSeq.Add(1))
}

func newContainerBuildEnv(t *testing.T) *containerBuildEnv {
	t.Helper()
	requireDeployBuildTools(t)
	base := t.TempDir()
	env := &containerBuildEnv{
		stateDir:  filepath.Join(base, "state"),
		dockerLog: filepath.Join(base, "docker.log"),
		fakeBin:   filepath.Join(base, "bin"),
		tmpDir:    filepath.Join(base, "tmp"),
		lockFile:  filepath.Join(base, "package-lock.txt"),
	}
	for _, dir := range []string{env.stateDir, env.fakeBin, env.tmpDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	writeFixtureFile(t, filepath.Join(env.fakeBin, "docker"), fakeContainerDockerScript, 0o755)
	writeFixtureFile(t, env.lockFile, "# build-packages\nfixture-build-1\n# runtime-packages\nfixture-runtime-1\n", 0o644)
	// Seed a sentinel unrelated tag that must never be touched or removed.
	writeFixtureFile(t, filepath.Join(env.stateDir, "tag-d08-unrelated-sentinel"), "sha256:0000000000000000000000000000000000000000000000000000000000000000\n", 0o600)
	return env
}

func (e *containerBuildEnv) command(fixture snapshotFixture, tag, outDir string, extra ...string) *exec.Cmd {
	args := []string{
		"--expected-rev", fixture.rev,
		"--image-tag", tag,
		"--output-dir", outDir,
	}
	args = append(args, extra...)
	cmd := exec.Command(filepath.Join(fixture.repo, "deploy", "build-container.sh"), args...)
	env := append(os.Environ(),
		"PATH="+e.fakeBin+":"+os.Getenv("PATH"),
		"TMPDIR="+e.tmpDir,
		"FAKE_DOCKER_STATE="+e.stateDir,
		"FAKE_DOCKER_LOG="+e.dockerLog,
		"FAKE_IMAGE_TAG="+tag,
		"FAKE_LOCK_FILE="+e.lockFile,
	)
	env = append(env, e.extraEnv...)
	cmd.Env = env
	return cmd
}

func (e *containerBuildEnv) run(t *testing.T, fixture snapshotFixture, tag, outDir string, extra ...string) (string, error) {
	t.Helper()
	cmd := e.command(fixture, tag, outDir, extra...)
	output, err := cmd.CombinedOutput()
	return string(output) + "\nDOCKER_LOG:\n" + readOptionalFile(e.dockerLog), err
}

func readOptionalFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "<absent>"
	}
	return string(data)
}

func readFileRequired(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func dockerLogOf(output string) string {
	if idx := strings.Index(output, "DOCKER_LOG:\n"); idx >= 0 {
		return output[idx+len("DOCKER_LOG:\n"):]
	}
	return ""
}

func requireFailedContainerBuild(t *testing.T, output string, err error, outDir, want string) {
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
	log := dockerLogOf(output)
	for _, line := range strings.Split(log, "\n") {
		if strings.HasPrefix(line, "rmi ") {
			t.Fatalf("failed build force/removed image resources instead of leaving owned IDs for review: %q\n%s", line, log)
		}
	}
	if strings.Contains(log, "d08-unrelated-sentinel") && (strings.Contains(log, "rmi ") || strings.Contains(log, "rm ")) {
		t.Fatalf("failed build referenced unrelated sentinel in removal:\n%s", log)
	}
}

func TestD08BuildContainerOwnershipImmutableIDsAndReceipts(t *testing.T) {
	fixture := newSnapshotFixture(t)

	t.Run("lock symlink and invalid lock-root mode fail before docker", func(t *testing.T) {
		uid := os.Getuid()
		lockRoot := "/tmp/rbee-container-build-locks-" + itoa(uid)
		if err := os.MkdirAll(lockRoot, 0o700); err != nil {
			t.Fatalf("mkdir lock root: %v", err)
		}
		if err := os.Chmod(lockRoot, 0o700); err != nil {
			t.Fatalf("chmod lock root: %v", err)
		}
		tag := uniqueContainerTestTag(t, "d08-lock-symlink")
		lockPath := filepath.Join(lockRoot, tag+".lock")
		_ = os.Remove(lockPath)
		sentinel := filepath.Join(t.TempDir(), "sentinel-lock-target")
		writeFixtureFile(t, sentinel, "unchanged\n", 0o600)
		if err := os.Symlink(sentinel, lockPath); err != nil {
			t.Fatalf("symlink lock: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(lockPath) })
		buildEnv := newContainerBuildEnv(t)
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := buildEnv.run(t, fixture, tag, outDir)
		if err == nil || !strings.Contains(output, "lock file must not be a symlink") {
			t.Fatalf("lock symlink result = %v\n%s", err, output)
		}
		if got := readFileRequired(t, sentinel); got != "unchanged\n" {
			t.Fatalf("lock symlink target was modified: %q", got)
		}
		if data, err := os.ReadFile(buildEnv.dockerLog); err == nil && len(data) != 0 {
			t.Fatalf("lock symlink reached Docker:\n%s", data)
		}
		_ = os.Remove(lockPath)
		if err := os.Chmod(lockRoot, 0o755); err != nil {
			t.Fatalf("chmod lock root open: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockRoot, 0o700) })
		out2 := filepath.Join(t.TempDir(), "out2")
		output, err = buildEnv.run(t, fixture, uniqueContainerTestTag(t, "d08-lock-mode"), out2)
		if err == nil || !strings.Contains(output, "lock directory must be owner-only") {
			t.Fatalf("lock mode result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(out2); !os.IsNotExist(statErr) {
			t.Fatalf("invalid lock root mode created output: %v", statErr)
		}
	})

	t.Run("valid build publishes tag last and uses only immutable IDs for checks", func(t *testing.T) {
		t.Parallel()
		buildEnv := newContainerBuildEnv(t)
		tag := uniqueContainerTestTag(t, "d08-valid-receipt")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := buildEnv.run(t, fixture, tag, outDir)
		if err != nil {
			t.Fatalf("valid container fixture build failed: %v\n%s", err, output)
		}
		manifest := filepath.Join(outDir, "container-manifest.txt")
		if got := manifestField(t, manifest, "schema_version"); got != "5" {
			t.Fatalf("schema_version = %q, want 5", got)
		}
		stageID := manifestField(t, manifest, "build_stage_image_id")
		runtimeID := manifestField(t, manifest, "runtime_image_id")
		if manifestField(t, manifest, "image_id") != runtimeID {
			t.Fatalf("image_id does not match runtime_image_id")
		}
		if manifestField(t, manifest, "published_tag_id") != runtimeID {
			t.Fatalf("published_tag_id does not match runtime_image_id")
		}
		if !strings.HasPrefix(stageID, "sha256:") || !strings.HasPrefix(runtimeID, "sha256:") || stageID == runtimeID {
			t.Fatalf("invalid generated immutable IDs stage=%q runtime=%q", stageID, runtimeID)
		}
		checks := map[string]string{
			"image_tag":                          tag,
			"image_platform":                     "linux/amd64",
			"image_user":                         "10001:10001",
			"image_entrypoint":                   "[\"/opt/rbee/bin/rbee-deploy\"]",
			"image_exposed_ports":                "none",
			"smoke_negative_expected_exit":       "1",
			"smoke_negative_exit":                "1",
			"smoke_negative_diagnostic":          "display_required",
			"smoke_config_expected_exit":         "1",
			"smoke_config_exit":                  "1",
			"smoke_config_diagnostic":            "config_open_failed",
			"smoke_profile_expected_exit":        "1",
			"smoke_profile_exit":                 "1",
			"smoke_profile_diagnostic":           "invalid_security_profile_material",
			"smoke_image_id_after":               runtimeID,
			"rootfs_inventory_source_image_id":   runtimeID,
			"rootfs_inventory_container_removed": "true",
			"docker_context":                     "default",
			"docker_client_version":              "29.9.2-ce",
			"docker_server_version":              "29.9.2-ce",
			"docker_buildx_version":              "v0.38.1",
			"docker_builder_name":                "default",
			"docker_builder_driver":              "docker",
			"docker_builder_endpoint":            "default",
			"docker_builder_buildkit_version":    "v0.34.0",
			"docker_backend_model":               "default-local-docker-driver",
		}
		for key, want := range checks {
			if got := manifestField(t, manifest, key); got != want {
				t.Fatalf("manifest %s = %q, want %q", key, got, want)
			}
		}
		containerID := manifestField(t, manifest, "rootfs_inventory_container_id")
		if len(containerID) != 64 {
			t.Fatalf("manifest container ID %q is not a full container ID", containerID)
		}
		assertPrivateTree(t, outDir)
		if marker, err := os.Lstat(filepath.Join(outDir, ".rbee-output-owner")); err != nil || marker.Mode().Perm() != 0o600 {
			t.Fatalf("output ownership marker = %v, %v", marker, err)
		}
		log := dockerLogOf(output)
		for _, stage := range []string{"--target build ", "--target runtime "} {
			foundBuilder := false
			for _, line := range strings.Split(log, "\n") {
				if strings.HasPrefix(line, "build --builder default ") && strings.Contains(line, stage) {
					foundBuilder = true
					break
				}
			}
			if !foundBuilder {
				t.Fatalf("stage %q did not bind validated builder default:\n%s", stage, log)
			}
		}
		if !strings.Contains(log, "tag "+runtimeID+" "+tag) {
			t.Fatalf("final tag was not published from immutable runtime ID:\n%s", log)
		}
		if strings.Contains(log, " "+tag+" ") || strings.Contains(log, " "+tag+"-build") ||
			strings.Contains(log, " "+runtimeID+"-build") || strings.Contains(log, " "+stageID+"-build") {
			t.Fatalf("docker log contains a mutable tag in an operation or predictable stage alias:\n%s", log)
		}
		if strings.Contains(log, "rmi ") {
			t.Fatalf("successful build removed image resources:\n%s", log)
		}
		if !strings.Contains(log, "rm "+containerID) {
			t.Fatalf("successful build did not remove its recorded inspection container %s:\n%s", containerID, log)
		}
		if strings.Contains(log, "d08-unrelated-sentinel") {
			t.Fatalf("build touched unrelated sentinel:\n%s", log)
		}
		lines := strings.Split(strings.TrimSpace(log), "\n")
		if len(lines) < 2 || !strings.HasPrefix(lines[0], "context show") {
			t.Fatalf("unexpected docker startup sequence:\n%s", log)
		}
		tagAt := -1
		for i, line := range lines {
			if strings.HasPrefix(line, "tag "+runtimeID+" "+tag) {
				tagAt = i
			}
		}
		if tagAt < 0 {
			t.Fatalf("final tag was not published:\n%s", log)
		}
		for _, later := range lines[tagAt+1:] {
			if !strings.HasPrefix(later, "image inspect --format {{.Id}} "+tag) {
				t.Fatalf("unexpected docker operation after final tag publication %q:\n%s", later, log)
			}
		}
	})

	failureCases := []struct {
		name     string
		env      []string
		want     string
		allowTag bool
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
		{
			name: "wrong entrypoint containing right substring rejected",
			env:  []string{`FAKE_DOCKER_ENTRYPOINT=["/bin/sh","-c","/opt/rbee/bin/rbee-deploy"]`},
			want: "entrypoint does not exactly match the recipe",
		},
		{
			name: "empty entrypoint rejected",
			env:  []string{`FAKE_DOCKER_ENTRYPOINT=[]`},
			want: "entrypoint does not exactly match the recipe",
		},
		{
			name: "wrong user rejected",
			env:  []string{"FAKE_DOCKER_USER=0:0"},
			want: "built image user is not 10001:10001",
		},
		{
			name: "exposed port rejected",
			env:  []string{"FAKE_DOCKER_EXPOSED_PORTS_COUNT=1"},
			want: "container image unexpectedly exposes ports",
		},
		{
			name: "wrong built architecture rejected",
			env:  []string{"FAKE_DOCKER_BUILT_ARCH=linux/arm64"},
			want: "built image is not linux/amd64",
		},
		{
			name: "extra runtime package rejected",
			env:  []string{"FAKE_DOCKER_EXTRA_PACKAGE=1"},
			want: "runtime package lock mismatch",
		},
		{
			name: "runtime build failure leaves no receipt or image removal",
			env:  []string{"FAKE_DOCKER_BUILD_FAIL_TARGET=runtime"},
			want: "container runtime stage failed",
		},
		{
			name: "malformed iidfile truncated ID rejected",
			env:  []string{"FAKE_DOCKER_BAD_ID_TARGET=build", "FAKE_DOCKER_BAD_ID_MODE=prefix"},
			want: "returned invalid canonical immutable image ID",
		},
		{
			name: "malformed iidfile missing prefix rejected",
			env:  []string{"FAKE_DOCKER_BAD_ID_TARGET=runtime", "FAKE_DOCKER_BAD_ID_MODE=noprefix"},
			want: "returned invalid canonical immutable image ID",
		},
		{
			name: "runtime image disappearance after build rejected",
			env:  []string{"FAKE_DOCKER_DROP_RUNTIME_AFTER_BUILD=1"},
			want: "failed to inspect runtime image by immutable ID",
		},
		{
			name: "inventory container image mismatch preserved unverified without removal",
			env:  []string{"FAKE_DOCKER_CONTAINER_IMAGE_MISMATCH=1"},
			want: "disposable inventory container image mismatch",
		},
		{
			name: "tag appearing during build is not overwritten",
			env:  []string{"FAKE_DOCKER_INJECT_TAG_AFTER_RUNTIME=1"},
			want: "image tag already exists during pre-publication check",
		},
		{
			name:     "published tag reassignment caught and unrelated target untouched",
			env:      []string{"FAKE_DOCKER_RETAG_ON_TAG=1"},
			want:     "published image tag resolves to an unexpected image ID",
			allowTag: true,
		},
	}
	for _, tc := range failureCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			buildEnv := newContainerBuildEnv(t)
			buildEnv.extraEnv = append(buildEnv.extraEnv, tc.env...)
			tag := uniqueContainerTestTag(t, "d08-fail")
			outDir := filepath.Join(t.TempDir(), "out")
			output, err := buildEnv.run(t, fixture, tag, outDir)
			requireFailedContainerBuild(t, output, err, outDir, tc.want)
			log := dockerLogOf(output)
			if tc.allowTag {
				if !strings.Contains(log, "tag ") {
					t.Fatalf("expected publication attempt for retag test:\n%s", log)
				}
				if _, statErr := os.Stat(filepath.Join(buildEnv.stateDir, "tag-"+tag)); statErr != nil {
					t.Fatalf("cleanup removed retagged unrelated tag: %v", statErr)
				}
			} else if strings.Contains(log, "tag ") {
				t.Fatalf("failed build published a tag:\n%s", log)
			}
			if _, statErr := os.Stat(filepath.Join(buildEnv.stateDir, "tag-d08-unrelated-sentinel")); statErr != nil {
				t.Fatalf("failed build removed unrelated sentinel: %v", statErr)
			}
			if tc.name == "inventory container image mismatch preserved unverified without removal" {
				for _, line := range strings.Split(log, "\n") {
					trimmed := strings.TrimSpace(line)
					if strings.HasPrefix(trimmed, "rm ") || strings.HasPrefix(trimmed, "rmi ") {
						t.Fatalf("unverified inventory container mismatch was removed by %q:\n%s", trimmed, log)
					}
				}
				failedData, readErr := os.ReadFile(filepath.Join(outDir, "FAILED"))
				if readErr != nil {
					t.Fatalf("read mismatch FAILED: %v", readErr)
				}
				failed := string(failedData)
				for _, want := range []string{
					"inspection_container_name=rbee-d08-inspect-",
					"inspection_container_attempted=true",
					"inspection_container_cleanup=preserved_unverified_or_unrelated_container_retained_for_review",
					"inspection_container_review_required=true",
				} {
					if !strings.Contains(failed, want) {
						t.Fatalf("mismatch FAILED missing %q:\n%s", want, failed)
					}
				}
				fields := map[string]string{}
				for _, line := range strings.Split(strings.TrimSuffix(failed, "\n"), "\n") {
					if k, v, ok := strings.Cut(line, "="); ok {
						fields[k] = v
					}
				}
				id := fields["inspection_container_id"]
				if len(id) != 64 {
					t.Fatalf("mismatch FAILED missing canonical observed container ID %q:\n%s", id, failed)
				}
				if _, statErr := os.Stat(filepath.Join(buildEnv.stateDir, "container-"+id)); statErr != nil {
					t.Fatalf("mismatch observed container %s was removed: %v", id, statErr)
				}
				if _, statErr := os.Stat(filepath.Join(buildEnv.stateDir, "container-name-"+fields["inspection_container_name"])); statErr != nil {
					t.Fatalf("mismatch observed container name pointer was removed: %v", statErr)
				}
			}
		})
	}

	t.Run("existing image tag rejected without output or cleanup", func(t *testing.T) {
		t.Parallel()
		buildEnv := newContainerBuildEnv(t)
		tag := uniqueContainerTestTag(t, "d08-existing-tag")
		sentinel := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		writeFixtureFile(t, filepath.Join(buildEnv.stateDir, "tag-"+tag), sentinel+"\n", 0o600)
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := buildEnv.run(t, fixture, tag, outDir)
		if err == nil || !strings.Contains(output, "image tag already exists") {
			t.Fatalf("existing tag result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("existing tag rejection created output: %v", statErr)
		}
		if got := strings.TrimSpace(readFileRequired(t, filepath.Join(buildEnv.stateDir, "tag-"+tag))); got != sentinel {
			t.Fatalf("existing tag changed to %q", got)
		}
		if strings.Contains(dockerLogOf(output), "rmi ") || strings.Contains(dockerLogOf(output), "tag ") {
			t.Fatalf("existing tag rejection removed or overwrote tags:\n%s", dockerLogOf(output))
		}
	})

	t.Run("inspection daemon failure is not treated as confirmed absence", func(t *testing.T) {
		t.Parallel()
		buildEnv := newContainerBuildEnv(t)
		buildEnv.extraEnv = append(buildEnv.extraEnv, "FAKE_DOCKER_TAG_INSPECT_ERROR=1")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := buildEnv.run(t, fixture, uniqueContainerTestTag(t, "d08-daemon-error"), outDir)
		if err == nil || !strings.Contains(output, "unable to determine whether image tag exists") {
			t.Fatalf("daemon inspect error result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("ambiguous inspect failure created output: %v", statErr)
		}
		if strings.Contains(dockerLogOf(output), "build ") || strings.Contains(dockerLogOf(output), "tag ") {
			t.Fatalf("ambiguous inspect failure continued to build/tag:\n%s", dockerLogOf(output))
		}
	})

	t.Run("container creation failure leaves FAILED without receipt", func(t *testing.T) {
		t.Parallel()
		buildEnv := newContainerBuildEnv(t)
		buildEnv.extraEnv = append(buildEnv.extraEnv, "FAKE_DOCKER_CREATE_FAIL=1")
		outDir := filepath.Join(t.TempDir(), "out")
		output, err := buildEnv.run(t, fixture, uniqueContainerTestTag(t, "d08-create-fail"), outDir)
		requireFailedContainerBuild(t, output, err, outDir, "failed to create disposable inventory container")
		if strings.Contains(dockerLogOf(output), "tag ") {
			t.Fatalf("create failure published tag:\n%s", dockerLogOf(output))
		}
	})

	t.Run("shared per-user lock rejects same tag despite TMPDIR differences", func(t *testing.T) {
		t.Parallel()
		buildEnv := newContainerBuildEnv(t)
		tag := uniqueContainerTestTag(t, "d08-lock-shared")
		out1 := filepath.Join(t.TempDir(), "out1")
		out2 := filepath.Join(t.TempDir(), "out2")
		otherTmp := filepath.Join(t.TempDir(), "other-tmp")
		if err := os.MkdirAll(otherTmp, 0o700); err != nil {
			t.Fatalf("mkdir other tmp: %v", err)
		}
		ready := filepath.Join(t.TempDir(), "ready")
		release := filepath.Join(t.TempDir(), "release.fifo")
		if err := syscall.Mkfifo(release, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		env := &containerBuildEnv{
			stateDir:  buildEnv.stateDir,
			dockerLog: buildEnv.dockerLog,
			fakeBin:   buildEnv.fakeBin,
			lockFile:  buildEnv.lockFile,
			tmpDir:    buildEnv.tmpDir,
			extraEnv: []string{
				"FAKE_DOCKER_BARRIER_POINT=context_show",
				"FAKE_DOCKER_READY_FILE=" + ready,
				"FAKE_DOCKER_RELEASE_FIFO=" + release,
			},
		}
		first := env.command(fixture, tag, out1)
		var firstOut bytes.Buffer
		first.Stdout = &firstOut
		first.Stderr = &firstOut
		if err := first.Start(); err != nil {
			t.Fatalf("start first build: %v", err)
		}
		t.Cleanup(func() {
			if first.Process != nil {
				_ = first.Process.Kill()
			}
		})
		waitBarrierReady(t, ready)
		// The second invocation uses another TMPDIR and tag lock-independent
		// environment; the fixed per-operator lock domain must reject it
		// before Docker is invoked.
		secondLog := filepath.Join(t.TempDir(), "second-docker.log")
		second := buildEnv.command(fixture, tag, out2)
		second.Env = append(second.Env, "TMPDIR="+otherTmp, "FAKE_DOCKER_LOG="+secondLog)
		ctxCh := make(chan struct {
			out string
			err error
		}, 1)
		go func() {
			out, err := second.CombinedOutput()
			ctxCh <- struct {
				out string
				err error
			}{string(out), err}
		}()
		select {
		case result := <-ctxCh:
			if result.err == nil || !strings.Contains(result.out, "already locked by another build invocation") {
				t.Fatalf("second same-tag build result = %v\n%s", result.err, result.out)
			}
		case <-time.After(120 * time.Second):
			t.Fatal("second same-tag build did not fail on shared lock")
		}
		if data, err := os.ReadFile(secondLog); err == nil && len(data) != 0 {
			t.Fatalf("second invocation accessed Docker while lock was held:\n%s", data)
		}
		releaseBarrier(t, release)
		if err := first.Wait(); err != nil {
			t.Fatalf("first build failed: %v\n%s", err, firstOut.String())
		}
		if _, err := os.Stat(filepath.Join(out2, "container-manifest.txt")); !os.IsNotExist(err) {
			t.Fatalf("blocked second invocation produced manifest: %v", err)
		}
	})

	for _, suffixFirst := range []bool{false, true} {
		suffixFirst := suffixFirst
		label := "final-name-first"
		if suffixFirst {
			label = "legacy-stage-like-name-first"
		}
		t.Run("final and legacy-stage-like names do not collide "+label, func(t *testing.T) {
			t.Parallel()
			base := uniqueContainerTestTag(t, "d08-overlap")
			order := struct{ first, second string }{first: base, second: base + "-build"}
			if suffixFirst {
				order.first, order.second = order.second, order.first
			}
			buildEnv := newContainerBuildEnv(t)
			ready := filepath.Join(t.TempDir(), "ready")
			release := filepath.Join(t.TempDir(), "release.fifo")
			if err := syscall.Mkfifo(release, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			runOne := func(tag, outDir string) (string, error) {
				custom := &containerBuildEnv{
					stateDir:  buildEnv.stateDir,
					dockerLog: buildEnv.dockerLog,
					fakeBin:   buildEnv.fakeBin,
					lockFile:  buildEnv.lockFile,
					tmpDir:    buildEnv.tmpDir,
					extraEnv: []string{
						"FAKE_DOCKER_BARRIER_POINT=context_show",
						"FAKE_DOCKER_READY_FILE=" + ready,
						"FAKE_DOCKER_RELEASE_FIFO=" + release,
					},
				}
				cmd := custom.command(fixture, tag, outDir)
				var buf bytes.Buffer
				cmd.Stdout = &buf
				cmd.Stderr = &buf
				if err := cmd.Start(); err != nil {
					t.Fatalf("start %s build: %v", tag, err)
				}
				t.Cleanup(func() {
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
					}
				})
				waitBarrierReady(t, ready)
				// Release first invocation before starting the other so the two
				// names are proven not to share a lock or clean each other.
				releaseBarrier(t, release)
				if err := cmd.Wait(); err != nil {
					return buf.String(), err
				}
				return buf.String(), nil
			}
			out1 := filepath.Join(t.TempDir(), "out1")
			out2 := filepath.Join(t.TempDir(), "out2")
			if output, err := runOne(order.first, out1); err != nil {
				t.Fatalf("first overlapping-name build failed: %v\n%s", err, output)
			}
			// Recreate barrier FIFO because the first release consumed it.
			_ = os.Remove(ready)
			_ = os.Remove(release)
			if err := syscall.Mkfifo(release, 0o600); err != nil {
				t.Fatalf("mkfifo second: %v", err)
			}
			if output, err := runOne(order.second, out2); err != nil {
				t.Fatalf("second overlapping-name build failed: %v\n%s", err, output)
			}
			for _, out := range []string{out1, out2} {
				log := dockerLogOf(out)
				if strings.Contains(log, "rmi ") {
					t.Fatalf("overlapping build removed image resources:\n%s", log)
				}
			}
			if got := strings.TrimSpace(readFileRequired(t, filepath.Join(buildEnv.stateDir, "tag-"+order.first))); !strings.HasPrefix(got, "sha256:") {
				t.Fatalf("first tag lost/changed: %q", got)
			}
			if got := strings.TrimSpace(readFileRequired(t, filepath.Join(buildEnv.stateDir, "tag-"+order.second))); !strings.HasPrefix(got, "sha256:") {
				t.Fatalf("second tag lost/changed: %q", got)
			}
		})
	}

	t.Run("unsupported daemon selection/context fails closed before tags", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			env  []string
			want string
		}{
			{"docker host", []string{"DOCKER_HOST=tcp://127.0.0.1:2375"}, "DOCKER_HOST is not supported"},
			{"docker context env", []string{"DOCKER_CONTEXT=remote"}, "DOCKER_CONTEXT is not supported"},
			{"nondefault context", []string{"FAKE_DOCKER_CONTEXT=remote"}, "unsupported Docker context"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				buildEnv := newContainerBuildEnv(t)
				buildEnv.extraEnv = append(buildEnv.extraEnv, tc.env...)
				outDir := filepath.Join(t.TempDir(), "out")
				output, err := buildEnv.run(t, fixture, uniqueContainerTestTag(t, "d08-context"), outDir)
				if err == nil || !strings.Contains(output, tc.want) {
					t.Fatalf("context refusal result = %v\n%s", err, output)
				}
				if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
					t.Fatalf("context refusal created output: %v", statErr)
				}
				if strings.Contains(dockerLogOf(output), "build ") || strings.Contains(dockerLogOf(output), "tag ") {
					t.Fatalf("context refusal progressed to build/tag:\n%s", dockerLogOf(output))
				}
			})
		}
	})

}

func waitBarrierReady(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("barrier ready file %s not created", path)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func releaseBarrier(t *testing.T, fifo string) {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for {
		fd, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			_, _ = syscall.Write(fd, []byte("release\n"))
			_ = syscall.Close(fd)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("barrier writer for %s failed: %v", fifo, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var digits [20]byte
	pos := len(digits)
	for value > 0 {
		pos--
		digits[pos] = byte('0' + value%10)
		value /= 10
	}
	if negative {
		pos--
		digits[pos] = '-'
	}
	return string(digits[pos:])
}
