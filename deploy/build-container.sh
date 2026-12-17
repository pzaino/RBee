#!/usr/bin/env bash
# Build the standalone linux/amd64 runtime image from a verified clean/candidate
# source tree using an explicit source context without workspace secret files.
set -euo pipefail

BASE_IMAGE_DEFAULT="alpine@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"
RUNTIME_IMAGE_DEFAULT="alpine@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"
GO_TARBALL_URL_DEFAULT="https://go.dev/dl/go1.26.11.linux-amd64.tar.gz"
GO_TARBALL_SHA256_DEFAULT="9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec"

usage() {
  cat <<'EOF'
usage: deploy/build-container.sh --expected-rev SHA --image-tag NAME --output-dir DIR [--candidate-patch FILE]

Builds and smokes the linux/amd64 container image used by the deployment
examples. Requires Docker, the two immutable Alpine 3.20 base image digests to
be present locally (docker image inspect), and outbound HTTPS to fetch the
checksum-verified official Go 1.26.11 archive during the build stage.
EOF
}

die() { echo "build-container.sh: $*" >&2; exit 1; }

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)" || exit 1
repo_root="$(cd "${script_dir}/.." && pwd)" || exit 1
expected_rev=""
image_tag=""
output_dir=""
candidate_patch=""
base_image="${BASE_IMAGE:-$BASE_IMAGE_DEFAULT}"
runtime_image="${RUNTIME_IMAGE:-$RUNTIME_IMAGE_DEFAULT}"
go_tarball_url="${GO_TARBALL_URL:-$GO_TARBALL_URL_DEFAULT}"
go_tarball_sha256="${GO_TARBALL_SHA256:-$GO_TARBALL_SHA256_DEFAULT}"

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

head_rev="$(git -C "$repo_root" rev-parse HEAD)"
[ "$head_rev" = "$expected_rev" ] || die "HEAD $head_rev does not match --expected-rev $expected_rev"
if [ -n "$candidate_patch" ]; then
  if [ ! -f "$candidate_patch" ] || [ -L "$candidate_patch" ]; then
    die "candidate patch must be a regular non-symlink file"
  fi
  git -C "$repo_root" apply --check --reverse --whitespace=nowarn "$candidate_patch" || die "candidate patch does not match applied tree"
  build_mode="candidate-applied-patch"
else
  [ -z "$(git -C "$repo_root" status --porcelain=v1 --untracked-files=all)" ] || die "release container build requires a clean worktree"
  build_mode="release-clean"
fi
for image in "$base_image" "$runtime_image"; do
  case "$image" in
    *@sha256:*) ;;
    *) die "base and runtime images must use explicit @sha256 digests" ;;
  esac
  docker image inspect "$image" >/dev/null 2>&1 || die "immutable base image is not present locally: $image (pull that exact digest first)"
done
[ "$go_tarball_sha256" = "$GO_TARBALL_SHA256_DEFAULT" ] || die "Go archive hash override is not permitted without updating and reviewing the recipe"
[ "$go_tarball_url" = "$GO_TARBALL_URL_DEFAULT" ] || die "Go archive URL override is not permitted without updating and reviewing the recipe"

output_dir="$(realpath -m -- "$output_dir")"
if [ -e "$output_dir" ] || [ -L "$output_dir" ]; then
  die "output directory must not exist"
fi
mkdir -p -- "$(dirname -- "$output_dir")"

context_dir="$(mktemp -d "${TMPDIR:-/tmp}/rbee-container-context.XXXXXX")"
cleanup() {
  rm -rf -- "$context_dir"
}
trap cleanup EXIT
chmod 700 -- "$context_dir"

mapfile -t source_files < <(git -C "$repo_root" ls-files --cached --others --exclude-standard | LC_ALL=C sort -u)
for file in "${source_files[@]}"; do
  case "$file" in
    go.mod|go.sum|LICENSE|README.md|autobuild.sh|cmd/*|internal/*|pkg/*|configs/*|deploy/*|docs/*) ;;
    *) continue ;;
  esac
  if printf '%s\n' "$file" | grep -Eq '(^|/)(credentials\.json|[^/]*\.key|[^/]*\.crt|[^/]*\.token|[^/]*\.pem|Xauthority|\.env)$'; then
    die "refusing to copy sensitive-looking file into container context: $file"
  fi
  dest="$context_dir/$file"
  mkdir -p -- "$(dirname -- "$dest")"
  cp -p -- "$repo_root/$file" "$dest"
done

mkdir -p -- "$output_dir"
build_args=(
  --build-arg "BASE_IMAGE=$base_image"
  --build-arg "RUNTIME_IMAGE=$runtime_image"
  --build-arg "GO_TARBALL_URL=$go_tarball_url"
  --build-arg "GO_TARBALL_SHA256=$go_tarball_sha256"
)
if ! docker build --pull=false "${build_args[@]}" --target build -t "${image_tag}-build" -f "$context_dir/deploy/Dockerfile" "$context_dir" > "$output_dir/build-stage.log" 2>&1; then
  echo "container build stage failed" >&2
  tail -80 "$output_dir/build-stage.log" >&2
  exit 1
fi
if ! docker build --pull=false "${build_args[@]}" --target runtime -t "$image_tag" -f "$context_dir/deploy/Dockerfile" "$context_dir" > "$output_dir/runtime-stage.log" 2>&1; then
  echo "container runtime stage failed" >&2
  tail -80 "$output_dir/runtime-stage.log" >&2
  exit 1
fi

docker run --rm --network none --entrypoint /bin/sh "${image_tag}-build" -c 'apk info -v | sort' > "$output_dir/build-packages.txt"
docker run --rm --network none --entrypoint /bin/sh "$image_tag" -c 'apk info -v | sort' > "$output_dir/runtime-packages.txt"
lock_file="$repo_root/deploy/container-package-lock.txt"
if [ ! -f "$lock_file" ]; then
  die "deploy/container-package-lock.txt is missing"
fi
expected_build="$(awk '/^# build-packages$/{flag=1;next}/^# runtime-packages$/{flag=0}flag' "$lock_file")"
expected_runtime="$(awk '/^# runtime-packages$/{flag=1;next}flag' "$lock_file")"
if [ -z "$expected_build" ] || [ -z "$expected_runtime" ]; then
  die "package lock file is missing sections"
fi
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

docker run --rm --network none --entrypoint /bin/sh "$image_tag" -c '
  set -eu
  test "$(id -u)" = 10001
  ! test -e /root/.ssh
  ldd /opt/rbee/bin/rbee > /tmp/ldd.txt
  ! grep -q "not found" /tmp/ldd.txt
  cat /tmp/ldd.txt
  /opt/rbee/bin/rbee-deploy --help >/dev/null
' > "$output_dir/smoke.log" 2>&1 || { cat "$output_dir/smoke.log" >&2; exit 1; }
docker run --rm --network none --user 10001:10001 --tmpfs /tmp:rw,noexec,nosuid,nodev --tmpfs /run/rbee:rw,noexec,nosuid,nodev "$image_tag" \
  launch -binary /opt/rbee/bin/rbee -config /etc/rbee/config.json -lock-dir /run/rbee/locks > "$output_dir/smoke-failclosed.log" 2>&1 && die "container unexpectedly started without mounted config/display"
image_id="$(docker image inspect --format '{{.Id}}' "$image_tag")"
image_arch="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image_tag")"
user_value="$(docker image inspect --format '{{.Config.User}}' "$image_tag")"
entrypoint="$(docker image inspect --format '{{json .Config.Entrypoint}}' "$image_tag")"
docker image inspect --format '{{json .Config}}' "$image_tag" > "$output_dir/image-config.json"
if grep -q '"ExposedPorts"' "$output_dir/image-config.json"; then
  die "container image unexpectedly exposes ports"
fi
cat > "$output_dir/container-manifest.txt" <<EOF
schema_version=1
source_base_rev=$head_rev
build_mode=$build_mode
base_image=$base_image
runtime_image=$runtime_image
go_tarball_url=$go_tarball_url
go_tarball_sha256=$go_tarball_sha256
image_tag=$image_tag
image_id=$image_id
image_platform=$image_arch
image_user=$user_value
image_entrypoint=$entrypoint
image_exposed_ports=none
image_config_sha256=$(sha256sum "$output_dir/image-config.json" | awk '{print $1}')
build_stage_log_sha256=$(sha256sum "$output_dir/build-stage.log" | awk '{print $1}')
runtime_stage_log_sha256=$(sha256sum "$output_dir/runtime-stage.log" | awk '{print $1}')
build_packages_sha256=$(sha256sum "$output_dir/build-packages.txt" | awk '{print $1}')
runtime_packages_sha256=$(sha256sum "$output_dir/runtime-packages.txt" | awk '{print $1}')
smoke_log_sha256=$(sha256sum "$output_dir/smoke.log" | awk '{print $1}')
include_package_lock_sha256=$(sha256sum "$lock_file" | awk '{print $1}')
EOF
echo "container image built and smoke-checked: $image_tag id=$image_id"
