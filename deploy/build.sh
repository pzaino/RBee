#!/usr/bin/env bash
# D06 release/candidate build recipe for the complete RBee source tree.
set -euo pipefail

usage() {
  cat <<'EOF'
usage: deploy/build.sh --expected-rev SHA --output DIR [--candidate-patch FILE]

Builds the complete RBee source tree into a new empty output directory.

Release mode (no --candidate-patch) requires a clean Git worktree whose HEAD
equals --expected-rev. Candidate mode requires HEAD to equal --expected-rev,
requires --candidate-patch to reverse-apply cleanly to the current applied
tree, and records the base revision, patch SHA-256 and source tree manifest so
the candidate is never described as the base release.
EOF
}

die() {
  echo "build.sh: $*" >&2
  exit 1
}

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)" || exit 1
repo_root="$(cd "${script_dir}/.." && pwd)" || exit 1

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

output_dir="$(realpath -m -- "$output_dir")"
case "${output_dir}/" in
  "${repo_root}/"*) die "output directory must be outside the source tree" ;;
esac

if [ -e "$output_dir" ] || [ -L "$output_dir" ]; then
  [ ! -L "$output_dir" ] || die "output directory must not be a symlink"
  [ -d "$output_dir" ] || die "output path exists and is not a directory"
  [ -z "$(find "$output_dir" -mindepth 1 -maxdepth 1 -print -quit)" ] || die "output directory must be empty"
fi

cd "$repo_root"

head_rev="$(git rev-parse HEAD)"
[ "$head_rev" = "$expected_rev" ] || die "HEAD $head_rev does not match --expected-rev $expected_rev"

required_paths=(
  autobuild.sh go.mod go.sum LICENSE README.md configs/rbee.example.json
  cmd/rbee cmd/rbee-deploy internal pkg docs deploy
)
for path in "${required_paths[@]}"; do
  [ -e "$path" ] || die "complete RBee source tree is missing required path: $path"
done

grep -q '^go 1\.26\.11$' go.mod || die "go.mod does not pin Go 1.26.11"
grep -q 'github.com/go-vgo/robotgo v0\.110\.8' go.mod || die "RobotGo pin mismatch"
grep -q 'github.com/robotn/xgb v0\.10\.0' go.mod || die "XGB pin mismatch"
grep -q 'golang.org/x/image v0\.38\.0' go.mod || die "x/image pin mismatch"

export GOTOOLCHAIN=local
export CGO_ENABLED=1
command -v go >/dev/null 2>&1 || die "go is not installed"
go_version="$(go env GOVERSION)"
[ "$go_version" = "go1.26.11" ] || die "Go toolchain is $go_version, expected go1.26.11"
go_toolchain="$(go env GOTOOLCHAIN)"
[ "$go_toolchain" = "local" ] || die "GOTOOLCHAIN must be local"
goos="$(go env GOOS)"
[ "$goos" = "linux" ] || die "native deployment build supports linux only (got $goos)"
goarch="$(go env GOARCH)"
cgo_enabled="$(go env CGO_ENABLED)"
[ "$cgo_enabled" = "1" ] || die "CGO_ENABLED must be 1 for the native build"

build_mode="release-clean"
patch_sha="none"
if [ -n "$candidate_patch" ]; then
  if [ ! -f "$candidate_patch" ] || [ -L "$candidate_patch" ]; then
    die "candidate patch must be a regular non-symlink file"
  fi
  [ -r "$candidate_patch" ] || die "candidate patch is not readable"
  patch_sha="$(sha256sum "$candidate_patch" | awk '{print $1}')"
  git apply --check --reverse --whitespace=nowarn "$candidate_patch" || die "candidate patch does not match the applied working tree"
  build_mode="candidate-applied-patch"
else
  [ -z "$(git status --porcelain=v1 --untracked-files=all)" ] || die "release build requires a clean worktree"
fi

go_mod_sha="$(sha256sum go.mod | awk '{print $1}')"
go_sum_sha="$(sha256sum go.sum | awk '{print $1}')"
mapfile -t source_files < <(git ls-files --cached --others --exclude-standard | LC_ALL=C sort -u)
[ "${#source_files[@]}" -gt 0 ] || die "source file manifest is empty"

if [ ! -e "$output_dir" ]; then
  mkdir -p -- "$output_dir"
fi
umask 022

source_manifest="$output_dir/source-manifest.txt"
{
  echo "# rbee-source-manifest-v1"
  for file in "${source_files[@]}"; do
    if [ -L "$file" ]; then
      printf 'SYMLINK  %s -> %s\n' "$file" "$(readlink "$file")"
    elif [ -f "$file" ]; then
      printf '%s  %s\n' "$(sha256sum "$file" | awk '{print $1}')" "$file"
    else
      printf 'MISSING  %s\n' "$file"
    fi
  done
} > "$source_manifest"
if grep -q '^MISSING  ' "$source_manifest"; then
  die "source manifest contains missing tracked files"
fi
tree_manifest_sha="$(sha256sum "$source_manifest" | awk '{print $1}')"

go mod verify >/dev/null || die "go mod verify failed"
go build -mod=readonly ./... || die "complete source build failed"

rbee_tmp="$output_dir/.rbee.tmp.$$"
helper_tmp="$output_dir/.rbee-deploy.tmp.$$"
cleanup_temp() {
  rm -f -- "${rbee_tmp:-}" "${helper_tmp:-}"
}
trap cleanup_temp EXIT
go build -mod=readonly -trimpath -o "$rbee_tmp" ./cmd/rbee || die "rbee build failed"
go build -mod=readonly -trimpath -o "$helper_tmp" ./cmd/rbee-deploy || die "rbee-deploy helper build failed"
mv -f -- "$rbee_tmp" "$output_dir/rbee"
mv -f -- "$helper_tmp" "$output_dir/rbee-deploy"
trap - EXIT

after_mod_sha="$(sha256sum go.mod | awk '{print $1}')"
after_sum_sha="$(sha256sum go.sum | awk '{print $1}')"
[ "$go_mod_sha" = "$after_mod_sha" ] || die "go.mod changed during build"
[ "$go_sum_sha" = "$after_sum_sha" ] || die "go.sum changed during build"

go version -m "$output_dir/rbee" > "$output_dir/build-info.txt"
{
  echo "--- rbee-deploy ---"
  go version -m "$output_dir/rbee-deploy"
} >> "$output_dir/build-info.txt"

file_line="$(file -b "$output_dir/rbee")"
ldd_output="$(ldd "$output_dir/rbee" 2>&1 || true)"
if printf '%s\n' "$ldd_output" | grep -q 'not found'; then
  die "native binary has unresolved shared library dependencies"
fi
helper_file_line="$(file -b "$output_dir/rbee-deploy")"
helper_ldd_output="$(ldd "$output_dir/rbee-deploy" 2>&1 || true)"
if printf '%s\n' "$helper_ldd_output" | grep -q 'not found'; then
  die "rbee-deploy has unresolved shared library dependencies"
fi
rbee_sha="$(sha256sum "$output_dir/rbee" | awk '{print $1}')"
helper_sha="$(sha256sum "$output_dir/rbee-deploy" | awk '{print $1}')"
rbee_bytes="$(stat -c %s "$output_dir/rbee")"
helper_bytes="$(stat -c %s "$output_dir/rbee-deploy")"
ldd_one_line="$(printf '%s' "$ldd_output" | tr '\n' '|' | sed 's/|$//')"
helper_ldd_one_line="$(printf '%s' "$helper_ldd_output" | tr '\n' '|' | sed 's/|$//')"

cat > "$output_dir/build-manifest.txt" <<EOF
schema_version=1
source_base_rev=$head_rev
build_mode=$build_mode
candidate_patch_sha256=$patch_sha
source_tree_manifest_sha256=$tree_manifest_sha
source_tree_files=${#source_files[@]}
go_version=$go_version
gotoolchain=$go_toolchain
goos=$goos
goarch=$goarch
cgo_enabled=$cgo_enabled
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
  printf '%s  %s\n' "$(sha256sum "$source_manifest" | awk '{print $1}')" "source-manifest.txt"
  printf '%s  %s\n' "$(sha256sum "$output_dir/build-info.txt" | awk '{print $1}')" "build-info.txt"
} > "$output_dir/SHA256SUMS"

echo "build mode=$build_mode base=$head_rev tree=$tree_manifest_sha"
echo "artifacts: $output_dir/rbee $output_dir/rbee-deploy"
