#!/usr/bin/env bash
# D06-R/D07 build and smoke the standalone linux/amd64 RBee runtime image from
# an exact verified source snapshot. Uses the pinned supported Alpine 3.24
# amd64 base digest and a bounded source context assembled only from that
# snapshot.
set -euo pipefail

BASE_IMAGE="alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b"
RUNTIME_IMAGE="alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b"
BASE_IMAGE_RELEASE="3.24.4"
GO_TARBALL_URL_DEFAULT="https://go.dev/dl/go1.26.11.linux-amd64.tar.gz"
GO_TARBALL_SHA256_DEFAULT="9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec"

usage() {
  cat <<'EOF'
usage: deploy/build-container.sh --expected-rev SHA --image-tag NAME --output-dir DIR [--candidate-patch FILE]

Builds and smokes the linux/amd64 RBee container image from an exact verified
source snapshot. Requires Docker, flock, the immutable Alpine 3.24.4 amd64 base
image digest present locally, and outbound HTTPS to fetch the checksum-verified
official Go 1.26.11 archive during the build stage. --candidate-patch is applied
once to the clean expected revision snapshot; caller worktree changes are never
used.
EOF
}

die() { echo "build-container.sh: $*" >&2; exit 1; }

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)" || exit 1
repo_root="$(cd "${script_dir}/.." && pwd)" || exit 1
# shellcheck source=deploy/snapshot.sh
source "${script_dir}/snapshot.sh"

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
raw_output_dir="$output_dir"
[ ! -L "$raw_output_dir" ] || die "output directory must not be a symlink"
output_dir="$(realpath -m -- "$raw_output_dir")"
case "${output_dir}/" in
  "${repo_root}/"*) die "output directory must be outside the source tree" ;;
esac
if [ -e "$output_dir" ] || [ -L "$output_dir" ]; then
  die "output directory must not exist"
fi
[ "$go_tarball_sha256" = "$GO_TARBALL_SHA256_DEFAULT" ] || die "Go archive hash override is not permitted without updating and reviewing the recipe"
[ "$go_tarball_url" = "$GO_TARBALL_URL_DEFAULT" ] || die "Go archive URL override is not permitted without updating and reviewing the recipe"

work_dir="$(mktemp -d "${TMPDIR:-/tmp}/rbee-container.XXXXXX")"
chmod 700 -- "$work_dir"
output_created=0
build_attempted=0
success=0
inspect_container=""
cleanup() {
  local rc=$?
  if [ -n "${inspect_container:-}" ]; then
    docker rm -f "$inspect_container" >/dev/null 2>&1 || true
  fi
  if [ "$success" -ne 1 ]; then
    if [ "$output_created" -eq 1 ] && [ -d "$output_dir" ]; then
      rm -f -- "$output_dir/container-manifest.txt"
      echo "failed" > "$output_dir/FAILED" 2>/dev/null || true
    fi
    if [ "$build_attempted" -eq 1 ]; then
      # Remove only the two uniquely owned tags checked absent while this
      # invocation held the exclusive per-tag lock. Unrelated images are never
      # touched.
      docker rmi -f "$image_tag" "${image_tag}-build" >/dev/null 2>&1 || true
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

# Acquire exclusive ownership of this caller-chosen image tag before touching
# Docker metadata. The lock releases automatically when this process exits, so
# another invocation cannot race tag inspection, build or failure cleanup.
lock_root="${TMPDIR:-/tmp}/rbee-container-tag-locks"
if [ -L "$lock_root" ]; then
  die "image tag lock directory must not be a symlink"
fi
case "${lock_root}/" in
  "${repo_root}/"*) die "image tag lock directory must be outside the source tree" ;;
esac
if [ ! -e "$lock_root" ]; then
  mkdir -m 700 -- "$lock_root" || die "failed to create image tag lock directory"
fi
[ -d "$lock_root" ] || die "image tag lock path is not a directory"
[ "$(stat -c '%u' "$lock_root")" = "$(id -u)" ] || die "image tag lock directory must be owned by the invoking user"
if [ $((8#$(stat -c '%a' "$lock_root") & 8#077)) -ne 0 ]; then
  die "image tag lock directory must be owner-only"
fi
lock_path="$lock_root/${image_tag}.lock"
exec 9>"$lock_path" || die "failed to open image tag lock"
if ! flock -n 9; then
  die "image tag is already locked by another build invocation: $image_tag"
fi

if docker image inspect "$image_tag" >/dev/null 2>&1; then
  die "image tag already exists; use a new owned tag: $image_tag"
fi
if docker image inspect "${image_tag}-build" >/dev/null 2>&1; then
  die "build stage tag already exists; use a new owned tag: ${image_tag}-build"
fi
for image in "$BASE_IMAGE" "$RUNTIME_IMAGE"; do
  docker image inspect "$image" >/dev/null 2>&1 || die "immutable base image is not present locally: $image (pull that exact digest first)"
  arch="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")"
  [ "$arch" = "linux/amd64" ] || die "base image $image must resolve to linux/amd64 (got $arch)"
  if ! docker image inspect --format '{{json .RepoDigests}}' "$image" | grep -q "$image"; then
    die "local image reference does not record required digest: $image"
  fi
done

mkdir -p -- "$output_dir"
output_created=1

build_args=(
  --build-arg "BASE_IMAGE=$BASE_IMAGE"
  --build-arg "RUNTIME_IMAGE=$RUNTIME_IMAGE"
  --build-arg "GO_TARBALL_URL=$go_tarball_url"
  --build-arg "GO_TARBALL_SHA256=$go_tarball_sha256"
)
build_attempted=1
if ! docker build --pull=false --platform linux/amd64 "${build_args[@]}" --target build -t "${image_tag}-build" -f "$context_dir/deploy/Dockerfile" "$context_dir" > "$output_dir/build-stage.log" 2>&1; then
  echo "container build stage failed" >&2
  tail -80 "$output_dir/build-stage.log" >&2
  exit 1
fi
if ! docker build --pull=false --platform linux/amd64 "${build_args[@]}" --target runtime -t "$image_tag" -f "$context_dir/deploy/Dockerfile" "$context_dir" > "$output_dir/runtime-stage.log" 2>&1; then
  echo "container runtime stage failed" >&2
  tail -80 "$output_dir/runtime-stage.log" >&2
  exit 1
fi

base_arch="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$BASE_IMAGE")"
base_id="$(docker image inspect --format '{{.Id}}' "$BASE_IMAGE")"

docker run --rm --network none --entrypoint /bin/sh "${image_tag}-build" -c 'apk info -v | sort' > "$output_dir/build-packages.txt"
docker run --rm --network none --entrypoint /bin/sh "$image_tag" -c 'apk info -v | sort' > "$output_dir/runtime-packages.txt"
docker run --rm --network none --entrypoint /bin/sh "${image_tag}-build" -c 'cat /etc/apk/repositories' > "$output_dir/build-repositories.txt"
docker run --rm --network none --entrypoint /bin/sh "$image_tag" -c 'cat /etc/apk/repositories' > "$output_dir/runtime-repositories.txt"
for repo_file in "$output_dir/build-repositories.txt" "$output_dir/runtime-repositories.txt"; do
  grep -qx 'https://dl-cdn.alpinelinux.org/alpine/v3.24/main' "$repo_file" || die "unexpected APK main repository in $repo_file"
  grep -qx 'https://dl-cdn.alpinelinux.org/alpine/v3.24/community' "$repo_file" || die "unexpected APK community repository in $repo_file"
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

image_id="$(docker image inspect --format '{{.Id}}' "$image_tag")" || die "failed to inspect built image ID"
image_arch="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image_tag")" || die "failed to inspect built image architecture"
user_value="$(docker image inspect --format '{{.Config.User}}' "$image_tag")" || die "failed to inspect built image user"
entrypoint="$(docker image inspect --format '{{json .Config.Entrypoint}}' "$image_tag")" || die "failed to inspect built image entrypoint"
docker image inspect --format '{{json .Config}}' "$image_tag" > "$output_dir/image-config.json" || die "failed to capture built image config"
docker image inspect "$image_tag" > "$output_dir/image-inspect.json" || die "failed to capture built image metadata"
docker history --no-trunc --format '{{json .}}' "$image_tag" > "$output_dir/image-history.json" || die "failed to capture built image history"
if grep -q '"ExposedPorts"' "$output_dir/image-config.json"; then
  die "container image unexpectedly exposes ports"
fi
[ "$image_arch" = "linux/amd64" ] || die "built image is not linux/amd64: $image_arch"
[ "$user_value" = "10001:10001" ] || die "built image user is not 10001:10001: $user_value"
case "$entrypoint" in
  *"/opt/rbee/bin/rbee-deploy"*) ;;
  *) die "built image entrypoint does not select rbee-deploy: $entrypoint" ;;
esac

docker run --rm --network none --entrypoint /bin/sh "$image_tag" -c '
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
docker run --rm --network none --user 10001:10001 --tmpfs /tmp:rw,noexec,nosuid,nodev --tmpfs /run/rbee:rw,noexec,nosuid,nodev "$image_tag" \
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
  --entrypoint /opt/rbee/bin/rbee "$image_tag" -config /etc/rbee/missing.json > "$output_dir/smoke-config-failclosed.log" 2>&1 || config_negative_rc=$?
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
docker run --rm --network none --user 10001:10001 --tmpfs /tmp:rw,noexec,nosuid,nodev --entrypoint /bin/sh "$image_tag" -c '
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

after_smoke_id="$(docker image inspect --format '{{.Id}}' "$image_tag")" || die "failed to re-inspect built image ID after smoke"
[ "$after_smoke_id" = "$image_id" ] || die "built image identity changed during smoke checks"

# Export the merged image filesystem of a disposable never-started container
# owned by this invocation. This includes /root and avoids unprivileged in-image
# traversal errors or elevated capabilities; it is a metadata inventory, not a
# vulnerability/secret scan or host mount exposure.
inspect_container="$(docker create --network none "$image_tag")" || die "failed to create disposable inventory container"
if ! docker export "$inspect_container" | tar --numeric-owner -tvf - | LC_ALL=C sort > "$output_dir/rootfs-inventory.txt"; then
  die "failed to export built image rootfs inventory"
fi

cp -- "$source_manifest" "$output_dir/source-manifest.txt"
cp -- "$context_manifest" "$output_dir/context-manifest.txt"
cat > "$output_dir/container-manifest.txt" <<EOF
schema_version=4
source_base_rev=$expected_rev
build_mode=$build_mode
candidate_patch_sha256=$patch_sha
source_manifest_sha256=$source_manifest_sha
source_tree_files=$source_file_count
context_manifest_sha256=$context_manifest_sha
context_files=$context_file_count
base_image=$BASE_IMAGE
base_image_release=$BASE_IMAGE_RELEASE
base_image_platform=$base_arch
base_image_id=$base_id
runtime_image=$RUNTIME_IMAGE
go_toolchain=go1.26.11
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
image_tag=$image_tag
image_id=$image_id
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
smoke_image_id_after=$after_smoke_id
image_config_sha256=$(sha256sum "$output_dir/image-config.json" | awk '{print $1}')
image_inspect_sha256=$(sha256sum "$output_dir/image-inspect.json" | awk '{print $1}')
image_history_sha256=$(sha256sum "$output_dir/image-history.json" | awk '{print $1}')
rootfs_inventory_scope=merged_image_filesystem_tar_inventory_not_security_scan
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
success=1
trap - EXIT
cleanup
echo "container image built and smoke-checked: $image_tag id=$image_id"
