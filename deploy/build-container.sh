#!/usr/bin/env bash
# D06-R/D07/D08/D09 build and smoke the standalone linux/amd64 RBee runtime image
# from an exact verified source snapshot. Uses the pinned supported Alpine 3.24
# amd64 base digest and a bounded source context assembled only from that
# snapshot. Builds consume immutable image IDs written by --iidfile; the
# caller-chosen final tag is published only after all checks pass.
set -euo pipefail
umask 077

BASE_IMAGE="alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b"
RUNTIME_IMAGE="alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b"
BASE_IMAGE_RELEASE="3.24.4"
GO_TARBALL_URL_DEFAULT="https://go.dev/dl/go1.26.12.linux-amd64.tar.gz"
GO_TARBALL_SHA256_DEFAULT="625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f"

usage() {
  cat <<'EOF'
usage: deploy/build-container.sh --expected-rev SHA --image-tag NAME --output-dir DIR [--candidate-patch FILE]

Builds and smokes the linux/amd64 RBee container image from an exact verified
source snapshot. Requires Docker (default local context and default local
builder), flock, tar, the immutable Alpine 3.24.4 amd64 base image digest
present locally, and outbound HTTPS to fetch the checksum-verified official Go
1.26.12 archive during the build stage. --candidate-patch is applied once to
the clean expected revision snapshot; caller worktree changes are never used.

Coordination model: one trusted operator UID using the default local Docker
daemon and builder. Image-tag locks and output-directory claims are advisory
cooperative flock locks in fixed per-UID directories independent of TMPDIR;
the output directory is a new path claimed atomically and published with
private modes. DOCKER_HOST, DOCKER_CONTEXT, BUILDX_BUILDER, BUILDKIT_HOST,
BUILDX_CONFIG, DOCKER_CONFIG, DOCKER_BUILDKIT and non-default contexts or
effective builders are refused; multiple users sharing one daemon or multiple
hosts require an isolated daemon per operator. A failed build never
force-removes unverified image objects; it records created immutable IDs and
cleanup uncertainty in FAILED for operator review and never modifies a
competing successful output.
EOF
}

die() { echo "build-container.sh: $*" >&2; exit 1; }

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)" || exit 1
repo_root="$(cd "${script_dir}/.." && pwd)" || exit 1
# shellcheck source=deploy/snapshot.sh
source "${script_dir}/snapshot.sh"
# shellcheck source=deploy/output.sh
source "${script_dir}/output.sh"

expected_rev=""
image_tag=""
output_dir=""
candidate_patch=""
go_tarball_url="$GO_TARBALL_URL_DEFAULT"
go_tarball_sha256="$GO_TARBALL_SHA256_DEFAULT"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --expected-rev) [ "$#" -ge 2 ] || die "--expected-rev requires a value"; expected_rev="$2"; shift 2 ;;
    --image-tag) [ "$#" -ge 2 ] || die "--image-tag requires a value"; image_tag="$2"; shift 2 ;;
    --output-dir) [ "$#" -ge 2 ] || die "--output-dir requires a value"; output_dir="$2"; shift 2 ;;
    --candidate-patch) [ "$#" -ge 2 ] || die "--candidate-patch requires a value"; candidate_patch="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; die "unknown argument: $1" ;;
  esac
done
[ -n "$expected_rev" ] || die "--expected-rev is required"
[ -n "$image_tag" ] || die "--image-tag is required"
[ -n "$output_dir" ] || die "--output-dir is required"
[[ "$image_tag" =~ ^[a-z0-9][a-z0-9._-]*$ ]] || die "invalid image tag"
command -v docker >/dev/null 2>&1 || die "docker is required"
command -v sha256sum >/dev/null 2>&1 || die "sha256sum is required"
command -v flock >/dev/null 2>&1 || die "flock is required for exclusive image-tag ownership"
command -v tar >/dev/null 2>&1 || die "tar is required for rootfs inventory"
output_init "build-container.sh" "$repo_root" "$output_dir" 0
output_precheck
[ "$go_tarball_sha256" = "$GO_TARBALL_SHA256_DEFAULT" ] || die "Go archive hash override is not permitted without updating and reviewing the recipe"
[ "$go_tarball_url" = "$GO_TARBALL_URL_DEFAULT" ] || die "Go archive URL override is not permitted without updating and reviewing the recipe"

# Only the default local Docker daemon/builder participates in the per-tag
# advisory lock namespace. Refuse remote/alternate daemon, context and builder
# selectors explicitly before any source context is sent to Docker.
for selector in DOCKER_HOST DOCKER_CONTEXT BUILDX_BUILDER BUILDKIT_HOST BUILDX_CONFIG DOCKER_CONFIG DOCKER_BUILDKIT; do
  selector_value="$(printenv "$selector" 2>/dev/null || true)"
  if [ -n "$selector_value" ]; then
    case "$selector" in
      DOCKER_HOST|DOCKER_CONTEXT)
        die "$selector is not supported by the cooperative local-daemon lock model"
        ;;
      *)
        die "$selector is not supported: the build requires the default local Docker daemon and builder"
        ;;
    esac
  fi
done

work_dir="$(mktemp -d "${TMPDIR:-/tmp}/rbee-container.XXXXXX")"
chmod 700 -- "$work_dir"
invocation_id="d08-$$-${work_dir##*.}"
[[ "$invocation_id" =~ ^[A-Za-z0-9._-]+$ ]] || die "invalid generated invocation identifier"

success=0
build_stage_id=""
runtime_id=""
tag_publish_attempted=0
inspect_container_id=""
inspect_container_created=0
rootfs_container_record=""
cleanup_container_status=""
cleanup_tag_status=""

validate_image_id() {
  local value="$1" label="$2"
  if [[ ! "$value" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    die "$label returned invalid canonical immutable image ID"
  fi
}

validate_container_id() {
  local value="$1" label="$2"
  if [[ ! "$value" =~ ^[0-9a-f]{64}$ ]]; then
    die "$label returned invalid canonical container ID"
  fi
}

cleanup() {
  local rc=$?
  set +e
  if [ -n "${inspect_container_id:-}" ] && [ "${inspect_container_created:-0}" -eq 1 ]; then
    if docker rm -f "$inspect_container_id" >/dev/null 2>&1; then
      inspect_container_created=0
      cleanup_container_status="removed_verified_container_id"
    else
      cleanup_container_status="uncertain_remove_failed_retained_for_review"
    fi
  fi
  if [ "$success" -ne 1 ]; then
    if [ "${tag_publish_attempted:-0}" -eq 1 ] && [ -n "${runtime_id:-}" ] && [ -n "${image_tag:-}" ]; then
      local current_tag_id
      current_tag_id="$(docker image inspect --format '{{.Id}}' "$image_tag" 2>/dev/null)"
      if [ "$current_tag_id" = "$runtime_id" ]; then
        # The final tag was verified absent before publication. Remove only
        # this tag when it still resolves to our immutable runtime image; never
        # force-remove the underlying image or any retagged/unrelated target.
        if docker rmi "$image_tag" >/dev/null 2>&1; then
          cleanup_tag_status="removed_owned_tag"
        else
          cleanup_tag_status="uncertain_tag_remove_failed_retained_for_review"
        fi
      elif [ -n "$current_tag_id" ]; then
        cleanup_tag_status="preserved_retagged_or_unrelated_tag"
      else
        cleanup_tag_status="tag_absent_or_inspection_unconfirmed"
      fi
    fi
    if [ "${output_claimed:-0}" -eq 1 ]; then
      if output_verify_owned; then
        output_remove_owned_file "container-manifest.txt" || true
        output_remove_owned_file "container-manifest.txt.tmp" || true
        output_remove_owned_file "source-manifest.txt" || true
        output_remove_owned_file "context-manifest.txt" || true
        failed_lines=("failed" "invocation_id=$invocation_id")
        [ -n "${build_stage_id:-}" ] && failed_lines+=("build_stage_image_id=$build_stage_id")
        [ -n "${runtime_id:-}" ] && failed_lines+=("runtime_image_id=$runtime_id")
        [ -n "${inspect_container_id:-}" ] && failed_lines+=("inspection_container_id=$inspect_container_id")
        [ -n "${cleanup_container_status:-}" ] && failed_lines+=("inspection_container_cleanup=$cleanup_container_status")
        [ -n "${cleanup_tag_status:-}" ] && failed_lines+=("tag_cleanup=$cleanup_tag_status")
        output_write_failed "${failed_lines[@]}" || true
      else
        echo "build-container.sh: output ownership changed; leaving ${output_dir:-unknown} for operator review" >&2
      fi
    fi
  fi
  if [ -n "${work_dir:-}" ] && [ -d "$work_dir" ]; then
    rm -rf -- "$work_dir"
  fi
  return "$rc"
}
trap cleanup EXIT

# Validate the exact source snapshot and materialise the allowlisted context
# before any Docker daemon metadata, cache or build access.
snapshot_prepare "$repo_root" "$expected_rev" "$candidate_patch" "$work_dir"
snapshot_dir="$RBEE_SNAPSHOT_DIR"
source_manifest="$RBEE_SNAPSHOT_MANIFEST"
build_mode="$RBEE_SNAPSHOT_BUILD_MODE"
patch_sha="$RBEE_SNAPSHOT_PATCH_SHA"
source_manifest_sha="$(sha256sum "$source_manifest" | awk '{print $1}')"
source_file_count="$(awk 'NR > 1 { n++ } END { print n + 0 }' "$source_manifest")"

context_dir="$work_dir/context"
context_manifest="$work_dir/context-manifest.txt"
snapshot_copy_context "$snapshot_dir" "$context_dir" "$context_manifest"
context_manifest_sha="$(sha256sum "$context_manifest" | awk '{print $1}')"
context_file_count="$(awk 'NR > 1 { n++ } END { print n + 0 }' "$context_manifest")"

lock_file="$snapshot_dir/deploy/container-package-lock.txt"
if [ ! -f "$lock_file" ] || [ -L "$lock_file" ]; then
  die "deploy/container-package-lock.txt is missing from source snapshot"
fi
expected_build="$(awk '/^# build-packages$/{flag=1;next}/^# runtime-packages$/{flag=0}flag' "$lock_file")"
expected_runtime="$(awk '/^# runtime-packages$/{flag=1;next}flag' "$lock_file")"
if [ -z "$expected_build" ] || [ -z "$expected_runtime" ]; then
  die "package lock file is missing sections"
fi

# Acquire advisory ownership of the caller-chosen final tag in a common
# per-operator directory independent of caller TMPDIR before any Docker
# metadata access. No predictable "-build" tag is created or touched.
lock_root="/tmp/rbee-container-build-locks-$(id -u)"
if [ -L "$lock_root" ]; then
  die "image tag lock directory must not be a symlink"
fi
if [ ! -e "$lock_root" ]; then
  mkdir -m 700 -- "$lock_root" 2>/dev/null || true
fi
if [ -L "$lock_root" ] || [ ! -d "$lock_root" ]; then
  die "image tag lock directory is not a valid directory"
fi
[ "$(stat -c '%u' "$lock_root")" = "$(id -u)" ] || die "image tag lock directory must be owned by the invoking user"
if [ $((8#$(stat -c '%a' "$lock_root") & 8#077)) -ne 0 ]; then
  die "image tag lock directory must be owner-only"
fi
lock_path="$lock_root/${image_tag}.lock"
if [ -L "$lock_path" ]; then
  die "image tag lock file must not be a symlink"
fi
if [ -e "$lock_path" ] && [ ! -f "$lock_path" ]; then
  die "image tag lock path must be a regular file"
fi
exec 9>>"$lock_path" || die "failed to open image tag lock"
if [ -L "$lock_path" ] || [ ! -f "$lock_path" ]; then
  die "image tag lock path changed during open"
fi
if ! flock -n 9; then
  die "image tag is already locked by another build invocation: $image_tag"
fi

validate_backend_value() {
  local value="$1" label="$2" pattern="$3"
  [[ "$value" =~ $pattern ]] || die "invalid $label reported by local Docker CLI"
}

# Verify the effective local Docker daemon and builder rather than trusting a
# single environment variable. The supported model is the default local Docker
# context with the default builder using the local docker driver and endpoint.
verify_docker_backend() {
  local context_name client_version server_version buildx_raw buildx_version builder_out
  local builder_name builder_driver builder_endpoint builder_status builder_buildkit node_count
  context_name="$(docker context show 2>/dev/null)" || die "failed to verify active Docker context"
  [ "$context_name" = "default" ] || die "unsupported Docker context '$context_name': use the default local Docker daemon"
  docker_context="$context_name"

  client_version="$(docker version --format '{{.Client.Version}}' 2>/dev/null)" || die "failed to inspect Docker client version"
  validate_backend_value "$client_version" "Docker client version" '^[A-Za-z0-9][A-Za-z0-9._+-]*$'
  server_version="$(docker version --format '{{.Server.Version}}' 2>/dev/null)" || die "failed to inspect local Docker server version"
  validate_backend_value "$server_version" "Docker server version" '^[A-Za-z0-9][A-Za-z0-9._+-]*$'
  docker_client_version="$client_version"
  docker_server_version="$server_version"

  buildx_raw="$(docker buildx version 2>/dev/null)" || die "failed to inspect Docker buildx version"
  buildx_version="$(printf '%s\n' "$buildx_raw" | awk 'NF { print $NF; exit }')"
  validate_backend_value "$buildx_version" "Docker buildx version" '^[A-Za-z0-9][A-Za-z0-9._+-]*$'
  docker_buildx_version="$buildx_version"

  builder_out="$(docker buildx inspect 2>/dev/null)" || die "failed to inspect effective Docker builder"
  builder_name="$(printf '%s\n' "$builder_out" | awk '$1=="Name:" && !found { print $2; found=1 }')"
  builder_driver="$(printf '%s\n' "$builder_out" | awk '$1=="Driver:" && !found { print $2; found=1 }')"
  builder_endpoint="$(printf '%s\n' "$builder_out" | awk '$1=="Endpoint:" && !found { print $2; found=1 }')"
  builder_status="$(printf '%s\n' "$builder_out" | awk '$1=="Status:" && !found { print $2; found=1 }')"
  builder_buildkit="$(printf '%s\n' "$builder_out" | awk '$1=="BuildKit" && $2=="version:" && !found { print $3; found=1 }')"
  node_count="$(printf '%s\n' "$builder_out" | awk '
    /^[[:space:]]*Nodes:/ { in_nodes=1; next }
    in_nodes && /^[[:space:]]*Name:/ { count++ }
    END { print count + 0 }
  ')"
  [ "$builder_name" = "default" ] || die "unsupported effective Docker builder '$builder_name': use the default local builder"
  [ "$builder_driver" = "docker" ] || die "unsupported Docker builder driver '$builder_driver': only the local docker driver is supported"
  [ "$builder_endpoint" = "default" ] || die "unsupported Docker builder endpoint '$builder_endpoint': only the default local endpoint is supported"
  [ "$node_count" = "1" ] || die "unsupported Docker builder node count '$node_count': expected one local node"
  [ "$builder_status" = "running" ] || die "Docker builder status '$builder_status' is not running"
  [[ "$builder_buildkit" =~ ^v?[0-9]+\.[0-9]+\.[0-9]+([._+-][A-Za-z0-9]+)*$ ]] || die "invalid Docker builder BuildKit version"
  docker_builder_name="$builder_name"
  docker_builder_driver="$builder_driver"
  docker_builder_endpoint="$builder_endpoint"
  docker_builder_buildkit_version="$builder_buildkit"
}

check_tag_absent() {
  local phase="$1"
  local err="$work_dir/tag-inspect.err"
  local out rc
  set +e
  out="$(docker image inspect --format '{{.Id}}' "$image_tag" 2>"$err")"
  rc=$?
  set -e
  if [ "$rc" -eq 0 ]; then
    die "image tag already exists${phase}: $image_tag (id=$out)"
  fi
  if [ "$rc" -eq 1 ] && grep -q '^Error response from daemon: No such image:' "$err"; then
    return 0
  fi
  die "unable to determine whether image tag exists${phase} (inspect exit $rc)"
}

verify_docker_backend
check_tag_absent "; use a new owned tag"

image_id_ref=""
for image in "$BASE_IMAGE" "$RUNTIME_IMAGE"; do
  image_id_ref="$(docker image inspect --format '{{.Id}}' "$image")" || die "immutable base image is not present locally: $image (pull that exact digest first)"
  validate_image_id "$image_id_ref" "base image $image"
  arch="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")" || die "failed to inspect base image architecture: $image"
  [ "$arch" = "linux/amd64" ] || die "base image $image must resolve to linux/amd64 (got $arch)"
  repo_digests="$(docker image inspect --format '{{json .RepoDigests}}' "$image")" || die "failed to inspect base image digests: $image"
  grep -Fq -- "\"$image\"" <<< "$repo_digests" || die "local image reference does not record required digest: $image"
done
base_id="$(docker image inspect --format '{{.Id}}' "$BASE_IMAGE")" || die "failed to inspect base image ID"
runtime_base_id="$(docker image inspect --format '{{.Id}}' "$RUNTIME_IMAGE")" || die "failed to inspect runtime base image ID"
validate_image_id "$base_id" "base image"
validate_image_id "$runtime_base_id" "runtime base image"

# Claim output ownership atomically only after read-only preflight checks and
# before any build artefact or Docker build stage is created. A competing
# invocation using this path is refused without modifying its directory.
output_claim "$invocation_id"

build_labels=(
  --label "rbee.container.invocation=$invocation_id"
  --label "rbee.container.source_manifest_sha256=$source_manifest_sha"
  --label "rbee.container.context_manifest_sha256=$context_manifest_sha"
  --label "rbee.container.patch_sha256=$patch_sha"
  --label "rbee.container.base_image=$BASE_IMAGE"
)
build_args=(
  --build-arg "BASE_IMAGE=$BASE_IMAGE"
  --build-arg "RUNTIME_IMAGE=$RUNTIME_IMAGE"
  --build-arg "GO_TARBALL_URL=$go_tarball_url"
  --build-arg "GO_TARBALL_SHA256=$go_tarball_sha256"
)

build_stage_idfile="$work_dir/build-stage.iid"
runtime_idfile="$work_dir/runtime.iid"
if ! docker build --builder "$docker_builder_name" --pull=false --platform linux/amd64 --iidfile "$build_stage_idfile" "${build_labels[@]}" "${build_args[@]}" --target build -f "$context_dir/deploy/Dockerfile" "$context_dir" > "$output_dir/build-stage.log" 2>&1; then
  echo "container build stage failed" >&2
  tail -80 "$output_dir/build-stage.log" >&2
  exit 1
fi
if [ ! -f "$build_stage_idfile" ] || [ -L "$build_stage_idfile" ]; then
  die "build stage did not write a regular iidfile"
fi
build_stage_id="$(tr -d '\r\n' < "$build_stage_idfile")"
validate_image_id "$build_stage_id" "build stage"

if ! docker build --builder "$docker_builder_name" --pull=false --platform linux/amd64 --iidfile "$runtime_idfile" "${build_labels[@]}" "${build_args[@]}" --target runtime -f "$context_dir/deploy/Dockerfile" "$context_dir" > "$output_dir/runtime-stage.log" 2>&1; then
  echo "container runtime stage failed" >&2
  tail -80 "$output_dir/runtime-stage.log" >&2
  exit 1
fi
if [ ! -f "$runtime_idfile" ] || [ -L "$runtime_idfile" ]; then
  die "runtime stage did not write a regular iidfile"
fi
runtime_id="$(tr -d '\r\n' < "$runtime_idfile")"
validate_image_id "$runtime_id" "runtime stage"

verify_built_image() {
  local id="$1" label="$2" resolved
  resolved="$(docker image inspect --format '{{.Id}}' "$id")" || die "failed to inspect $label by immutable ID"
  validate_image_id "$resolved" "$label inspection"
  [ "$resolved" = "$id" ] || die "$label immutable image ID mismatch"
}

verify_image_label() {
  local image="$1" key="$2" want="$3" got
  got="$(docker image inspect --format '{{index .Config.Labels "'"$key"'"}}' "$image")" || die "failed to inspect image label $key"
  [ "$got" = "$want" ] || die "image label $key mismatch"
}

verify_built_image "$build_stage_id" "build-stage image"
verify_built_image "$runtime_id" "runtime image"
for image in "$build_stage_id" "$runtime_id"; do
  verify_image_label "$image" "rbee.container.invocation" "$invocation_id"
  verify_image_label "$image" "rbee.container.source_manifest_sha256" "$source_manifest_sha"
  verify_image_label "$image" "rbee.container.context_manifest_sha256" "$context_manifest_sha"
  verify_image_label "$image" "rbee.container.patch_sha256" "$patch_sha"
  verify_image_label "$image" "rbee.container.base_image" "$BASE_IMAGE"
done

# All package/repository inspection and smoke operations address immutable
# image IDs, never mutable tags.
docker run --rm --network none --entrypoint /bin/sh "$build_stage_id" -c 'apk info -v | sort' > "$output_dir/build-packages.txt"
docker run --rm --network none --entrypoint /bin/sh "$runtime_id" -c 'apk info -v | sort' > "$output_dir/runtime-packages.txt"
docker run --rm --network none --entrypoint /bin/sh "$build_stage_id" -c 'cat /etc/apk/repositories' > "$output_dir/build-repositories.txt"
docker run --rm --network none --entrypoint /bin/sh "$runtime_id" -c 'cat /etc/apk/repositories' > "$output_dir/runtime-repositories.txt"
expected_repositories="$work_dir/expected-repositories.txt"
printf '%s\n' \
  'https://dl-cdn.alpinelinux.org/alpine/v3.24/main' \
  'https://dl-cdn.alpinelinux.org/alpine/v3.24/community' > "$expected_repositories"
for repo_file in "$output_dir/build-repositories.txt" "$output_dir/runtime-repositories.txt"; do
  if ! cmp -s -- "$expected_repositories" "$repo_file"; then
    echo "unexpected APK repository set in $repo_file" >&2
    diff -u -- "$expected_repositories" "$repo_file" >&2 || true
    exit 1
  fi
done
if [ "$(cat "$output_dir/build-packages.txt")" != "$expected_build" ]; then
  echo "build-stage package lock mismatch" >&2
  diff -u <(printf '%s\n' "$expected_build") "$output_dir/build-packages.txt" >&2 || true
  exit 1
fi
if [ "$(cat "$output_dir/runtime-packages.txt")" != "$expected_runtime" ]; then
  echo "runtime package lock mismatch" >&2
  diff -u <(printf '%s\n' "$expected_runtime") "$output_dir/runtime-packages.txt" >&2 || true
  exit 1
fi

image_arch="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$runtime_id")" || die "failed to inspect built image architecture"
user_value="$(docker image inspect --format '{{.Config.User}}' "$runtime_id")" || die "failed to inspect built image user"
entrypoint="$(docker image inspect --format '{{json .Config.Entrypoint}}' "$runtime_id")" || die "failed to inspect built image entrypoint"
exposed_ports_count="$(docker image inspect --format '{{len .Config.ExposedPorts}}' "$runtime_id")" || die "failed to inspect built image exposed ports"
docker image inspect --format '{{json .Config}}' "$runtime_id" > "$output_dir/image-config.json" || die "failed to capture built image config"
docker image inspect "$runtime_id" > "$output_dir/image-inspect.json" || die "failed to capture built image metadata"
docker history --no-trunc --format '{{json .}}' "$runtime_id" > "$output_dir/image-history.json" || die "failed to capture built image history"
[ "$exposed_ports_count" = "0" ] || die "container image unexpectedly exposes ports"
[ "$image_arch" = "linux/amd64" ] || die "built image is not linux/amd64: $image_arch"
[ "$user_value" = "10001:10001" ] || die "built image user is not 10001:10001: $user_value"
[ "$entrypoint" = '["/opt/rbee/bin/rbee-deploy"]' ] || die "built image entrypoint does not exactly match the recipe: $entrypoint"

docker run --rm --network none --entrypoint /bin/sh "$runtime_id" -c '
  set -eu
  test "$(id -u)" = 10001
  test "$(id -g)" = 10001
  ! test -e /root/.ssh
  ldd /opt/rbee/bin/rbee > /tmp/ldd.txt
  ! grep -q "not found" /tmp/ldd.txt
  cat /tmp/ldd.txt
  /opt/rbee/bin/rbee-deploy --help >/dev/null
' > "$output_dir/smoke.log" 2>&1 || { cat "$output_dir/smoke.log" >&2; exit 1; }

# Negative helper smoke must fail with the expected RBee helper exit status and
# redacted diagnostic. Docker engine errors (125/126/127), signals, exit 0 and
# unrelated failures are never classified as expected application refusal.
expected_negative_diag="launch failed: DISPLAY environment variable is required"
negative_rc=0
docker run --rm --network none --user 10001:10001 --tmpfs /tmp:rw,noexec,nosuid,nodev --tmpfs /run/rbee:rw,noexec,nosuid,nodev "$runtime_id" \
  launch -binary /opt/rbee/bin/rbee -config /etc/rbee/config.json -lock-dir /run/rbee/locks > "$output_dir/smoke-failclosed.log" 2>&1 || negative_rc=$?
[ "$negative_rc" -eq 1 ] || die "container negative smoke expected RBee helper exit 1, got $negative_rc"
[ "$(wc -c < "$output_dir/smoke-failclosed.log")" -le 4096 ] || die "container negative smoke diagnostic exceeds bounded size"
negative_text="$(cat "$output_dir/smoke-failclosed.log")"
[ "$negative_text" = "$expected_negative_diag" ] || die "container negative smoke produced an unexpected diagnostic"

# Separate config-material refusal: the shipped binary loads an absent config
# path before any listener or native work and exits through its fixed error
# path. This remains distinct from the helper display/config preflight above.
config_negative_rc=0
docker run --rm --network none --user 10001:10001 --tmpfs /tmp:rw,noexec,nosuid,nodev \
  --entrypoint /opt/rbee/bin/rbee "$runtime_id" -config /etc/rbee/missing.json > "$output_dir/smoke-config-failclosed.log" 2>&1 || config_negative_rc=$?
[ "$config_negative_rc" -eq 1 ] || die "container missing-config smoke expected RBee exit 1, got $config_negative_rc"
[ "$(wc -c < "$output_dir/smoke-config-failclosed.log")" -le 4096 ] || die "container missing-config diagnostic exceeds bounded size"
config_negative_text="$(cat "$output_dir/smoke-config-failclosed.log")"
case "$config_negative_text" in
  *$'\n'*) die "container missing-config smoke produced multiple diagnostic lines" ;;
  *'Invalid configuration: open config "/etc/rbee/missing.json"'*) ;;
  *) die "container missing-config smoke produced an unexpected diagnostic" ;;
esac

# Separate invalid-profile material refusal created only in disposable tmpfs.
profile_negative_rc=0
docker run --rm --network none --user 10001:10001 --tmpfs /tmp:rw,noexec,nosuid,nodev --entrypoint /bin/sh "$runtime_id" -c '
  set -eu
  printf "%s\n" "{\"security\":{\"mode\":\"mtls\"},\"desktop\":{\"id\":\"isolated-vdi\"}}" > /tmp/rbee-invalid.json
  chmod 600 /tmp/rbee-invalid.json
  exec /opt/rbee/bin/rbee -config /tmp/rbee-invalid.json
' > "$output_dir/smoke-profile-failclosed.log" 2>&1 || profile_negative_rc=$?
[ "$profile_negative_rc" -eq 1 ] || die "container invalid-profile smoke expected RBee exit 1, got $profile_negative_rc"
[ "$(wc -c < "$output_dir/smoke-profile-failclosed.log")" -le 4096 ] || die "container invalid-profile diagnostic exceeds bounded size"
profile_negative_text="$(cat "$output_dir/smoke-profile-failclosed.log")"
case "$profile_negative_text" in
  *$'\n'*) die "container invalid-profile smoke produced multiple diagnostic lines" ;;
  *'Invalid configuration: security.mode mtls requires cert_file, key_file, ca_file and credentials_file'*) ;;
  *) die "container invalid-profile smoke produced an unexpected diagnostic" ;;
esac

verify_built_image "$runtime_id" "runtime image after smoke checks"

# Export the merged image filesystem of a disposable never-started container
# owned by this invocation. This includes /root and avoids unprivileged in-image
# traversal errors or elevated capabilities; it is a metadata inventory, not a
# vulnerability/secret scan or host mount exposure.
inspect_name="rbee-d08-inspect-${invocation_id}"
inspect_container_id="$(docker create --name "$inspect_name" --network none "$runtime_id")" || die "failed to create disposable inventory container"
validate_container_id "$inspect_container_id" "inventory container creation"
inspect_container_created=1
container_image="$(docker container inspect --format '{{.Image}}' "$inspect_container_id")" || die "failed to inspect disposable inventory container"
[ "$container_image" = "$runtime_id" ] || die "disposable inventory container image mismatch"
if ! docker export "$inspect_container_id" | tar --numeric-owner -tvf - | LC_ALL=C sort > "$output_dir/rootfs-inventory.txt"; then
  die "failed to export built image rootfs inventory"
fi
[ -s "$output_dir/rootfs-inventory.txt" ] || die "built image rootfs inventory is empty"
rootfs_container_record="$inspect_container_id"
docker rm "$inspect_container_id" >/dev/null || die "failed to remove disposable inventory container"
inspect_container_created=0
inspect_container_id=""

check_tag_absent " during pre-publication check"
if ! docker tag "$runtime_id" "$image_tag"; then
  die "failed to publish image tag $image_tag"
fi
tag_publish_attempted=1
published_id="$(docker image inspect --format '{{.Id}}' "$image_tag")" || die "failed to inspect published image tag"
validate_image_id "$published_id" "published tag inspection"
[ "$published_id" = "$runtime_id" ] || die "published image tag resolves to an unexpected image ID"

manifest_tmp="$work_dir/container-manifest.txt"
cat > "$manifest_tmp" <<EOF
schema_version=5
source_base_rev=$expected_rev
build_mode=$build_mode
candidate_patch_sha256=$patch_sha
source_manifest_sha256=$source_manifest_sha
source_tree_files=$source_file_count
context_manifest_sha256=$context_manifest_sha
context_files=$context_file_count
base_image=$BASE_IMAGE
base_image_release=$BASE_IMAGE_RELEASE
base_image_platform=linux/amd64
base_image_id=$base_id
runtime_image=$RUNTIME_IMAGE
runtime_base_image_id=$runtime_base_id
build_stage_image_id=$build_stage_id
runtime_image_id=$runtime_id
build_invocation_id=$invocation_id
go_toolchain=go1.26.12
go_toolchain_url=$go_tarball_url
go_toolchain_sha256=$go_tarball_sha256
go_module_proxy=https://proxy.golang.org
go_sumdb=sum.golang.org
go_env=disabled
go_work=off
go_flags=empty
go_private=empty
goos=linux
goarch=amd64
cgo_enabled=1
buildvcs=false
docker_pull=false
docker_platform=linux/amd64
concurrency_scope=single-operator-uid-default-local-docker-context-cooperative-flock
docker_context=$docker_context
docker_client_version=$docker_client_version
docker_server_version=$docker_server_version
docker_buildx_version=$docker_buildx_version
docker_builder_name=$docker_builder_name
docker_builder_driver=$docker_builder_driver
docker_builder_endpoint=$docker_builder_endpoint
docker_builder_buildkit_version=$docker_builder_buildkit_version
docker_backend_model=default-local-docker-driver
image_tag=$image_tag
image_id=$runtime_id
published_tag_id=$published_id
image_platform=$image_arch
image_user=$user_value
image_entrypoint=$entrypoint
image_exposed_ports=none
smoke_negative_expected_exit=1
smoke_negative_exit=$negative_rc
smoke_negative_diagnostic=display_required
smoke_config_expected_exit=1
smoke_config_exit=$config_negative_rc
smoke_config_diagnostic=config_open_failed
smoke_profile_expected_exit=1
smoke_profile_exit=$profile_negative_rc
smoke_profile_diagnostic=invalid_security_profile_material
smoke_image_id_after=$published_id
image_config_sha256=$(sha256sum "$output_dir/image-config.json" | awk '{print $1}')
image_inspect_sha256=$(sha256sum "$output_dir/image-inspect.json" | awk '{print $1}')
image_history_sha256=$(sha256sum "$output_dir/image-history.json" | awk '{print $1}')
rootfs_inventory_scope=merged_image_filesystem_tar_inventory_not_security_scan
rootfs_inventory_source_image_id=$runtime_id
rootfs_inventory_container_id=$rootfs_container_record
rootfs_inventory_container_removed=true
rootfs_inventory_sha256=$(sha256sum "$output_dir/rootfs-inventory.txt" | awk '{print $1}')
rootfs_inventory_entries=$(wc -l < "$output_dir/rootfs-inventory.txt" | tr -d ' ')
build_stage_log_sha256=$(sha256sum "$output_dir/build-stage.log" | awk '{print $1}')
runtime_stage_log_sha256=$(sha256sum "$output_dir/runtime-stage.log" | awk '{print $1}')
build_repositories_sha256=$(sha256sum "$output_dir/build-repositories.txt" | awk '{print $1}')
runtime_repositories_sha256=$(sha256sum "$output_dir/runtime-repositories.txt" | awk '{print $1}')
build_packages_sha256=$(sha256sum "$output_dir/build-packages.txt" | awk '{print $1}')
runtime_packages_sha256=$(sha256sum "$output_dir/runtime-packages.txt" | awk '{print $1}')
smoke_log_sha256=$(sha256sum "$output_dir/smoke.log" | awk '{print $1}')
smoke_failclosed_log_sha256=$(sha256sum "$output_dir/smoke-failclosed.log" | awk '{print $1}')
smoke_config_failclosed_log_sha256=$(sha256sum "$output_dir/smoke-config-failclosed.log" | awk '{print $1}')
smoke_profile_failclosed_log_sha256=$(sha256sum "$output_dir/smoke-profile-failclosed.log" | awk '{print $1}')
include_package_lock_sha256=$(sha256sum "$lock_file" | awk '{print $1}')
EOF

final_tag_id="$(docker image inspect --format '{{.Id}}' "$image_tag")" || die "failed to re-verify published image tag"
validate_image_id "$final_tag_id" "published tag re-verification"
[ "$final_tag_id" = "$runtime_id" ] || die "published image tag changed before receipt finalization"
output_publish_file "$source_manifest" "source-manifest.txt"
output_publish_file "$context_manifest" "context-manifest.txt"
output_publish_file "$manifest_tmp" "container-manifest.txt"
success=1
trap - EXIT
rm -rf -- "$work_dir"
echo "container image built and smoke-checked: $image_tag id=$runtime_id build-stage-id=$build_stage_id"
