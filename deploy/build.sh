#!/usr/bin/env bash
# D06-R release/candidate build recipe. Builds only from an exact verified
# source snapshot materialised from the pinned Git commit, with an optional
# candidate patch applied once to that clean base.
set -euo pipefail

usage() {
  cat <<'EOF'
usage: deploy/build.sh --expected-rev SHA --output DIR [--candidate-patch FILE]

Builds the complete linux/amd64 RBee native source tree from an exact verified
snapshot of --expected-rev into a new/empty output directory.

Release mode (no --candidate-patch) requires a clean Git worktree whose HEAD
equals --expected-rev. Candidate mode applies --candidate-patch exactly once to
a clean snapshot materialised from --expected-rev and records the base revision,
patch SHA-256, source manifest and controlled Go build environment. Caller
worktree modifications, untracked files and ignored files are never consumed.
EOF
}

die() {
  echo "build.sh: $*" >&2
  exit 1
}

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)" || exit 1
repo_root="$(cd "${script_dir}/.." && pwd)" || exit 1
# shellcheck source=deploy/snapshot.sh
source "${script_dir}/snapshot.sh"

expected_rev=""
output_dir=""
candidate_patch=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --expected-rev)
      [ "$#" -ge 2 ] || die "--expected-rev requires a value"
      expected_rev="$2"; shift 2 ;;
    --output)
      [ "$#" -ge 2 ] || die "--output requires a value"
      output_dir="$2"; shift 2 ;;
    --candidate-patch)
      [ "$#" -ge 2 ] || die "--candidate-patch requires a value"
      candidate_patch="$2"; shift 2 ;;
    -h|--help)
      usage; exit 0 ;;
    *)
      usage >&2; die "unknown argument: $1" ;;
  esac
done

[ -n "$expected_rev" ] || die "--expected-rev is required"
[ -n "$output_dir" ] || die "--output is required"
[ -d "$repo_root/.git" ] || die "source tree must be a Git checkout with verified history"

raw_output_dir="$output_dir"
[ ! -L "$raw_output_dir" ] || die "output path must not be a symlink"
output_dir="$(realpath -m -- "$raw_output_dir")"
case "${output_dir}/" in
  "${repo_root}/"*) die "output directory must be outside the source tree" ;;
esac
if [ -e "$output_dir" ] || [ -L "$output_dir" ]; then
  [ ! -e "$output_dir" ] || [ -d "$output_dir" ] || die "output path exists and is not a directory"
  [ ! -L "$output_dir" ] || die "output directory must not be a symlink"
  [ -z "$(find "$output_dir" -mindepth 1 -maxdepth 1 -print -quit)" ] || die "output directory must be empty"
fi

work_dir="$(mktemp -d "${TMPDIR:-/tmp}/rbee-build.XXXXXX")"
chmod 700 -- "$work_dir"
cleanup_work() {
  if [ -n "${work_dir:-}" ] && [ -d "$work_dir" ]; then
    rm -rf -- "$work_dir"
  fi
}
trap cleanup_work EXIT

snapshot_prepare "$repo_root" "$expected_rev" "$candidate_patch" "$work_dir"
snapshot_dir="$RBEE_SNAPSHOT_DIR"
source_manifest="$RBEE_SNAPSHOT_MANIFEST"
build_mode="$RBEE_SNAPSHOT_BUILD_MODE"
patch_sha="$RBEE_SNAPSHOT_PATCH_SHA"

grep -q '^go 1\.26\.11$' "$snapshot_dir/go.mod" || die "go.mod does not pin Go 1.26.11"
grep -q 'github.com/go-vgo/robotgo v0\.110\.8' "$snapshot_dir/go.mod" || die "RobotGo pin mismatch"
grep -q 'github.com/robotn/xgb v0\.10\.0' "$snapshot_dir/go.mod" || die "XGB pin mismatch"
grep -q 'golang.org/x/image v0\.38\.0' "$snapshot_dir/go.mod" || die "x/image pin mismatch"

# Controlled native build environment: the snapshot, not the caller worktree,
# is the only source root; external workspaces, GOENV, GOFLAGS and proxy module
# lookup cannot silently change the build.
export GOTOOLCHAIN=local
export GOWORK=off
export GOENV=off
export GOFLAGS=
export GO111MODULE=on
export GOPROXY=off
export GOSUMDB=sum.golang.org
export GOPRIVATE=
export GONOPROXY=
export GONOSUMDB=
export CGO_ENABLED=1
export GOOS=linux
export GOARCH=amd64
export CC=gcc

command -v go >/dev/null 2>&1 || die "go is not installed"
command -v gcc >/dev/null 2>&1 || die "gcc is not installed"
go_version="$(go env GOVERSION)"
[ "$go_version" = "go1.26.11" ] || die "Go toolchain is $go_version, expected go1.26.11"
go_toolchain="$(go env GOTOOLCHAIN)"
[ "$go_toolchain" = "local" ] || die "GOTOOLCHAIN must be local"
goos="$(go env GOOS)"
[ "$goos" = "linux" ] || die "native deployment build supports linux only (got $goos)"
goarch="$(go env GOARCH)"
[ "$goarch" = "amd64" ] || die "native deployment build requires linux/amd64 (got $goarch)"
cgo_enabled="$(go env CGO_ENABLED)"
[ "$cgo_enabled" = "1" ] || die "CGO_ENABLED must be 1 for the native build"
go_work="$(go env GOWORK)"
[ "$go_work" = "off" ] || die "GOWORK must be off"
[ "${GOENV:-}" = "off" ] || die "GOENV environment must be off"
go_env_setting="$(go env GOENV)"
[ -z "$go_env_setting" ] || die "GOENV must be disabled (got $go_env_setting)"
go_flags="$(go env GOFLAGS)"
[ -z "$go_flags" ] || die "GOFLAGS must be empty"
go_proxy="$(go env GOPROXY)"
[ "$go_proxy" = "off" ] || die "GOPROXY must be off for the controlled host build"
go_sumdb="$(go env GOSUMDB)"
[ "$go_sumdb" = "sum.golang.org" ] || die "GOSUMDB must be sum.golang.org"
for private_setting in GOPRIVATE GONOPROXY GONOSUMDB; do
  [ -z "$(go env "$private_setting")" ] || die "$private_setting must be empty"
done
cc_version="$(gcc --version | head -1)"

go_mod_sha="$(sha256sum "$snapshot_dir/go.mod" | awk '{print $1}')"
go_sum_sha="$(sha256sum "$snapshot_dir/go.sum" | awk '{print $1}')"
tree_manifest_sha="$(sha256sum "$source_manifest" | awk '{print $1}')"
source_file_count="$(awk 'NR > 1 { n++ } END { print n + 0 }' "$source_manifest")"
[ "$source_file_count" -gt 0 ] || die "source file manifest is empty"

cd "$snapshot_dir"
go mod verify >/dev/null || die "go mod verify failed"
go build -mod=readonly -buildvcs=false ./... || die "complete source build failed"

out_dir="$work_dir/publish"
mkdir -m 755 "$out_dir"
rbee_path="$out_dir/rbee"
helper_path="$out_dir/rbee-deploy"
go build -mod=readonly -buildvcs=false -trimpath -o "$rbee_path" ./cmd/rbee || die "rbee build failed"
go build -mod=readonly -buildvcs=false -trimpath -o "$helper_path" ./cmd/rbee-deploy || die "rbee-deploy helper build failed"

after_mod_sha="$(sha256sum "$snapshot_dir/go.mod" | awk '{print $1}')"
after_sum_sha="$(sha256sum "$snapshot_dir/go.sum" | awk '{print $1}')"
[ "$go_mod_sha" = "$after_mod_sha" ] || die "go.mod changed during build"
[ "$go_sum_sha" = "$after_sum_sha" ] || die "go.sum changed during build"

go version -m "$rbee_path" > "$out_dir/build-info.txt"
{
  echo "--- rbee-deploy ---"
  go version -m "$helper_path"
} >> "$out_dir/build-info.txt"

file_line="$(file -b "$rbee_path")"
ldd_output="$(ldd "$rbee_path" 2>&1 || true)"
if printf '%s\n' "$ldd_output" | grep -q 'not found'; then
  die "native binary has unresolved shared library dependencies"
fi
helper_file_line="$(file -b "$helper_path")"
helper_ldd_output="$(ldd "$helper_path" 2>&1 || true)"
if printf '%s\n' "$helper_ldd_output" | grep -q 'not found'; then
  die "rbee-deploy has unresolved shared library dependencies"
fi
rbee_sha="$(sha256sum "$rbee_path" | awk '{print $1}')"
helper_sha="$(sha256sum "$helper_path" | awk '{print $1}')"
rbee_bytes="$(stat -c %s "$rbee_path")"
helper_bytes="$(stat -c %s "$helper_path")"
ldd_one_line="$(printf '%s' "$ldd_output" | tr '\n' '|' | sed 's/|$//')"
helper_ldd_one_line="$(printf '%s' "$helper_ldd_output" | tr '\n' '|' | sed 's/|$//')"
source_manifest_out="$out_dir/source-manifest.txt"
cp -- "$source_manifest" "$source_manifest_out"

cat > "$out_dir/build-manifest.txt" <<EOF
schema_version=2
source_base_rev=$expected_rev
build_mode=$build_mode
candidate_patch_sha256=$patch_sha
source_manifest_sha256=$tree_manifest_sha
source_tree_manifest_sha256=$tree_manifest_sha
source_tree_files=$source_file_count
source_snapshot_clean_base=true
go_version=$go_version
gotoolchain=$go_toolchain
goos=$goos
goarch=$goarch
cgo_enabled=$cgo_enabled
go_work=off
go_env=disabled
go_flags=unset
go_proxy=off
go_sumdb=sum.golang.org
go_private=unset
go_compiler=gc
buildvcs=false
cc=gcc
cc_version=$cc_version
go_mod_sha256=$go_mod_sha
go_sum_sha256=$go_sum_sha
module_github.com/go-vgo/robotgo=v0.110.8
module_github.com/robotn/xgb=v0.10.0
module_golang.org/x/image=v0.38.0
artifact.rbee=rbee
artifact.rbee.sha256=$rbee_sha
artifact.rbee.bytes=$rbee_bytes
artifact.rbee.file=$file_line
artifact.rbee.ldd=$ldd_one_line
artifact.rbee_deploy=rbee-deploy
artifact.rbee_deploy.sha256=$helper_sha
artifact.rbee_deploy.bytes=$helper_bytes
artifact.rbee_deploy.file=$helper_file_line
artifact.rbee_deploy.ldd=$helper_ldd_one_line
EOF
{
  printf '%s  %s\n' "$rbee_sha" "rbee"
  printf '%s  %s\n' "$helper_sha" "rbee-deploy"
  printf '%s  %s\n' "$(sha256sum "$source_manifest_out" | awk '{print $1}')" "source-manifest.txt"
  printf '%s  %s\n' "$(sha256sum "$out_dir/build-info.txt" | awk '{print $1}')" "build-info.txt"
} > "$out_dir/SHA256SUMS"

if [ ! -e "$output_dir" ]; then
  mkdir -p -- "$output_dir"
fi
for artifact in rbee rbee-deploy build-info.txt build-manifest.txt source-manifest.txt SHA256SUMS; do
  cp --preserve=mode -- "$out_dir/$artifact" "$output_dir/$artifact"
done

echo "build mode=$build_mode base=$expected_rev tree=$tree_manifest_sha"
echo "artifacts: $output_dir/rbee $output_dir/rbee-deploy"
