#!/usr/bin/env bash
# D06-R/D07 release/candidate build recipe. Builds only from an exact verified
# source snapshot materialised from the pinned Git commit, with an optional
# candidate patch applied once to that clean base.
set -euo pipefail
umask 077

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
# shellcheck source=deploy/output.sh
source "${script_dir}/output.sh"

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

output_init "build.sh" "$repo_root" "$output_dir" 1
output_precheck

work_dir="$(mktemp -d "${TMPDIR:-/tmp}/rbee-build.XXXXXX")"
chmod 700 -- "$work_dir"
invocation_id="d09-$$-${work_dir##*.}"
[[ "$invocation_id" =~ ^[A-Za-z0-9._-]+$ ]] || die "invalid generated invocation identifier"
success=0
cleanup_work() {
  local rc=$?
  set +e
  if [ "$success" -ne 1 ] && [ "${output_claimed:-0}" -eq 1 ]; then
    if output_verify_owned; then
      for artifact in rbee rbee-deploy build-info.txt build-manifest.txt source-manifest.txt SHA256SUMS; do
        output_remove_owned_file "$artifact" || true
      done
      output_write_failed "failed" "invocation_id=${invocation_id}" || true
    else
      echo "build.sh: output ownership changed; leaving ${output_dir:-unknown} for operator review" >&2
    fi
  fi
  if [ -n "${work_dir:-}" ] && [ -d "$work_dir" ]; then
    rm -rf -- "$work_dir"
  fi
  return "$rc"
}
trap cleanup_work EXIT

snapshot_prepare "$repo_root" "$expected_rev" "$candidate_patch" "$work_dir"
snapshot_dir="$RBEE_SNAPSHOT_DIR"
source_manifest="$RBEE_SNAPSHOT_MANIFEST"
build_mode="$RBEE_SNAPSHOT_BUILD_MODE"
patch_sha="$RBEE_SNAPSHOT_PATCH_SHA"

grep -q '^go 1\.26\.12$' "$snapshot_dir/go.mod" || die "go.mod does not pin Go 1.26.12"
grep -q 'github.com/go-vgo/robotgo v0\.110\.8' "$snapshot_dir/go.mod" || die "RobotGo pin mismatch"
grep -q 'github.com/robotn/xgb v0\.10\.0' "$snapshot_dir/go.mod" || die "XGB pin mismatch"
grep -q 'golang.org/x/image v0\.38\.0' "$snapshot_dir/go.mod" || die "x/image pin mismatch"

# Explicitly controlled native build environment. Caller CGO/compiler/tool
# overrides cannot silently alter compilation, linking or provenance. The
# snapshot, not the caller worktree, is the only source root. The local module
# cache and Go build cache are recorded trusted host inputs; module content is
# verified by go mod verify against the pinned go.mod/go.sum.
unset CGO_CFLAGS CGO_CPPFLAGS CGO_CXXFLAGS CGO_FFLAGS CGO_LDFLAGS
unset CGO_CFLAGS_ALLOW CGO_CFLAGS_DISALLOW
unset CGO_CPPFLAGS_ALLOW CGO_CPPFLAGS_DISALLOW
unset CGO_CXXFLAGS_ALLOW CGO_CXXFLAGS_DISALLOW
unset CGO_FFLAGS_ALLOW CGO_FFLAGS_DISALLOW
unset CGO_LDFLAGS_ALLOW CGO_LDFLAGS_DISALLOW
unset CXX GOEXPERIMENT GOROOT GOTOOLDIR
unset PKG_CONFIG PKG_CONFIG_PATH PKG_CONFIG_LIBDIR PKG_CONFIG_SYSROOT_DIR
unset GOCACHEPROG GOBIN
unset CPATH C_INCLUDE_PATH CPLUS_INCLUDE_PATH OBJC_INCLUDE_PATH LIBRARY_PATH LD_RUN_PATH
unset GCC_EXEC_PREFIX COMPILER_PATH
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
export GOINSECURE=
export CGO_ENABLED=1
export GOOS=linux
export GOARCH=amd64
export GOAMD64=v1
export CC=gcc

go_tmp="$work_dir/gotmp"
mkdir -m 700 -- "$go_tmp"
export GOTMPDIR="$go_tmp"

command -v go >/dev/null 2>&1 || die "go is not installed"
command -v gcc >/dev/null 2>&1 || die "gcc is not installed"
command -v file >/dev/null 2>&1 || die "file is not installed"
command -v readelf >/dev/null 2>&1 || die "readelf is not installed"
command -v ldd >/dev/null 2>&1 || die "ldd is not installed"
go_bin="$(command -v go)"
go_bin_real="$(readlink -f -- "$go_bin")"
[ -x "$go_bin_real" ] || die "resolved go binary is not executable"
go_bin_sha="$(sha256sum -- "$go_bin_real" | awk '{print $1}')"
go_version="$(go env GOVERSION)"
[ "$go_version" = "go1.26.12" ] || die "Go toolchain is $go_version, expected go1.26.12"
go_cmd_version="$(go version)"
go_toolchain="$(go env GOTOOLCHAIN)"
[ "$go_toolchain" = "local" ] || die "GOTOOLCHAIN must be local"
goos="$(go env GOOS)"
[ "$goos" = "linux" ] || die "native deployment build supports linux only (got $goos)"
goarch="$(go env GOARCH)"
[ "$goarch" = "amd64" ] || die "native deployment build requires linux/amd64 (got $goarch)"
goamd64="$(go env GOAMD64)"
[ "$goamd64" = "v1" ] || die "GOAMD64 must be controlled at v1 (got $goamd64)"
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
for cgo_var in CGO_CFLAGS CGO_CPPFLAGS CGO_CXXFLAGS CGO_FFLAGS CGO_LDFLAGS \
  CGO_CFLAGS_ALLOW CGO_CFLAGS_DISALLOW CGO_CPPFLAGS_ALLOW CGO_CPPFLAGS_DISALLOW \
  CGO_CXXFLAGS_ALLOW CGO_CXXFLAGS_DISALLOW CGO_FFLAGS_ALLOW CGO_FFLAGS_DISALLOW \
  CGO_LDFLAGS_ALLOW CGO_LDFLAGS_DISALLOW CXX GOEXPERIMENT GOROOT GOTOOLDIR \
  PKG_CONFIG PKG_CONFIG_PATH PKG_CONFIG_LIBDIR PKG_CONFIG_SYSROOT_DIR \
  GOCACHEPROG GOBIN; do
  if [ -n "$(printenv "$cgo_var" || true)" ]; then
    die "uncontrolled inherited environment variable remains set: $cgo_var"
  fi
done
go_root="$(go env GOROOT)"
go_root_real="$(readlink -f -- "$go_root")"
[ "$go_bin_real" = "$go_root_real/bin/go" ] || die "resolved go binary does not match GOROOT: $go_root"
go_tool_dir="$(go env GOTOOLDIR)"
case "${go_tool_dir}/" in
  "${go_root_real}/"*) ;;
  *) die "resolved GOTOOLDIR is outside controlled GOROOT: $go_tool_dir" ;;
esac
cgo_cflags="$(go env CGO_CFLAGS)"
cgo_cppflags="$(go env CGO_CPPFLAGS)"
cgo_cxxflags="$(go env CGO_CXXFLAGS)"
cgo_fflags="$(go env CGO_FFLAGS)"
cgo_ldflags="$(go env CGO_LDFLAGS)"
[ "$cgo_cflags" = "-O2 -g" ] || die "unexpected effective CGO_CFLAGS: $cgo_cflags"
[ -z "$cgo_cppflags" ] || die "unexpected effective CGO_CPPFLAGS: $cgo_cppflags"
[ "$cgo_cxxflags" = "-O2 -g" ] || die "unexpected effective CGO_CXXFLAGS: $cgo_cxxflags"
[ "$cgo_fflags" = "-O2 -g" ] || die "unexpected effective CGO_FFLAGS: $cgo_fflags"
[ "$cgo_ldflags" = "-O2 -g" ] || die "unexpected effective CGO_LDFLAGS: $cgo_ldflags"
go_cxx="$(go env CXX)"
[ "$go_cxx" = "g++" ] || die "unexpected effective CXX default: $go_cxx"
go_pkg_config="$(go env PKG_CONFIG)"
[ "$go_pkg_config" = "pkg-config" ] || die "unexpected effective PKG_CONFIG default: $go_pkg_config"
go_experiment="$(go env GOEXPERIMENT)"
[ -z "$go_experiment" ] || die "unexpected effective GOEXPERIMENT: $go_experiment"
go_cache="$(go env GOCACHE)"
go_path="$(go env GOPATH)"
go_mod_cache="$(go env GOMODCACHE)"
go_tmp_setting="$(go env GOTMPDIR)"
go_cache_prog="$(go env GOCACHEPROG)"
[ -z "$go_cache_prog" ] || die "GOCACHEPROG must be disabled"
[ "$go_tmp_setting" = "$go_tmp" ] || die "GOTMPDIR must stay inside the private build work directory"
case "$go_cache" in /*) ;; *) die "GOCACHE must be an absolute controlled cache path" ;; esac
case "$go_path" in /*) ;; *) die "GOPATH must be an absolute controlled path" ;; esac
case "$go_mod_cache" in /*) ;; *) die "GOMODCACHE must be an absolute controlled module cache path" ;; esac
[ -d "$go_mod_cache" ] || die "GOMODCACHE must already exist for offline verified module lookup"
case "${go_cache}/" in "${repo_root}/"*) die "GOCACHE must be outside the source tree" ;; esac
case "${go_mod_cache}/" in "${repo_root}/"*) die "GOMODCACHE must be outside the source tree" ;; esac
cc_bin="$(command -v gcc)"
cc_bin_real="$(readlink -f -- "$cc_bin")"
[ -x "$cc_bin_real" ] || die "resolved gcc binary is not executable"
cc_sha="$(sha256sum -- "$cc_bin_real" | awk '{print $1}')"
cc_version="$(gcc --version | head -1)"
[ -n "$cc_version" ] || die "gcc version is unavailable"

verify_build_info() {
  local info_file="$1" label="$2"
  grep -q ' go1\.26\.12$' "$info_file" || die "$label build info does not record Go 1.26.12"
  grep -Eq '^[[:space:]]+build[[:space:]]+CGO_ENABLED=1$' "$info_file" || die "$label build info does not record CGO_ENABLED=1"
  grep -Eq '^[[:space:]]+build[[:space:]]+GOARCH=amd64$' "$info_file" || die "$label build info does not record GOARCH=amd64"
  grep -Eq '^[[:space:]]+build[[:space:]]+GOOS=linux$' "$info_file" || die "$label build info does not record GOOS=linux"
  grep -Eq '^[[:space:]]+build[[:space:]]+GOAMD64=v1$' "$info_file" || die "$label build info does not record GOAMD64=v1"
}

verify_native_artifact() {
  local path="$1" label="$2"
  local file_line eh ldd_output ldd_rc ldd_kind
  file_line="$(file -b "$path")" || die "file inspection failed for $label"
  case "$file_line" in
    *"ELF 64-bit"*"x86-64"*) ;;
    *) die "$label is not a linux/amd64 ELF executable: $file_line" ;;
  esac
  eh="$(readelf -hW "$path" 2>&1)" || die "readelf header inspection failed for $label"
  printf '%s\n' "$eh" | grep -q 'Class:[[:space:]]*ELF64' || die "$label ELF class is not ELF64"
  printf '%s\n' "$eh" | grep -q 'Machine:[[:space:]]*Advanced Micro Devices X86-64' || die "$label ELF machine is not x86-64"
  ldd_rc=0
  ldd_output="$(ldd "$path" 2>&1)" || ldd_rc=$?
  if [ "$ldd_rc" -eq 0 ]; then
    if printf '%s\n' "$ldd_output" | grep -q 'not found'; then
      die "$label has unresolved shared library dependencies"
    fi
    [ -n "$ldd_output" ] || die "$label ldd produced no dependency output"
    ldd_kind="dynamic"
  else
    if printf '%s\n' "$file_line" | grep -q 'statically linked' &&
       printf '%s\n' "$ldd_output" | grep -Eqi 'not a dynamic executable|statically linked'; then
      local phdr
      phdr="$(readelf -lW "$path" 2>&1)" || die "readelf program header inspection failed for $label"
      if printf '%s\n' "$phdr" | grep -q ' INTERP '; then
        die "$label ldd failed but ELF program headers request an interpreter"
      fi
      if printf '%s\n' "$phdr" | grep -q ' DYNAMIC '; then
        die "$label ldd failed but ELF has a dynamic segment"
      fi
      ldd_kind="static-verified"
    else
      die "$label ldd failed with exit $ldd_rc: $ldd_output"
    fi
  fi
  artifact_file="$file_line"
  artifact_ldd="$ldd_kind"
  artifact_ldd_output="$(printf '%s' "$ldd_output" | tr '\n' '|' | sed 's/|$//')"
}

go_mod_sha="$(sha256sum "$snapshot_dir/go.mod" | awk '{print $1}')"
go_sum_sha="$(sha256sum "$snapshot_dir/go.sum" | awk '{print $1}')"
tree_manifest_sha="$(sha256sum "$source_manifest" | awk '{print $1}')"
source_file_count="$(awk 'NR > 1 { n++ } END { print n + 0 }' "$source_manifest")"
[ "$source_file_count" -gt 0 ] || die "source file manifest is empty"

cd "$snapshot_dir"
go mod verify >/dev/null || die "go mod verify failed"
go build -mod=readonly -buildvcs=false ./... || die "complete source build failed"

out_dir="$work_dir/publish"
mkdir -m 700 "$out_dir"
rbee_path="$out_dir/rbee"
helper_path="$out_dir/rbee-deploy"
go build -mod=readonly -buildvcs=false -trimpath -o "$rbee_path" ./cmd/rbee || die "rbee build failed"
go build -mod=readonly -buildvcs=false -trimpath -o "$helper_path" ./cmd/rbee-deploy || die "rbee-deploy helper build failed"

after_mod_sha="$(sha256sum "$snapshot_dir/go.mod" | awk '{print $1}')"
after_sum_sha="$(sha256sum "$snapshot_dir/go.sum" | awk '{print $1}')"
[ "$go_mod_sha" = "$after_mod_sha" ] || die "go.mod changed during build"
[ "$go_sum_sha" = "$after_sum_sha" ] || die "go.sum changed during build"

rbee_info="$work_dir/rbee-build-info.txt"
helper_info="$work_dir/rbee-deploy-build-info.txt"
go version -m "$rbee_path" > "$rbee_info" || die "rbee build info is unavailable"
go version -m "$helper_path" > "$helper_info" || die "rbee-deploy build info is unavailable"
verify_build_info "$rbee_info" "rbee"
verify_build_info "$helper_info" "rbee-deploy"
{
  cat "$rbee_info"
  echo "--- rbee-deploy ---"
  cat "$helper_info"
} > "$out_dir/build-info.txt"

verify_native_artifact "$rbee_path" "rbee"
rbee_file_line="$artifact_file"
rbee_ldd_kind="$artifact_ldd"
ldd_one_line="$artifact_ldd_output"
verify_native_artifact "$helper_path" "rbee-deploy"
helper_file_line="$artifact_file"
helper_ldd_kind="$artifact_ldd"
helper_ldd_one_line="$artifact_ldd_output"

rbee_sha="$(sha256sum "$rbee_path" | awk '{print $1}')"
helper_sha="$(sha256sum "$helper_path" | awk '{print $1}')"
rbee_bytes="$(stat -c %s "$rbee_path")"
helper_bytes="$(stat -c %s "$helper_path")"
source_manifest_out="$out_dir/source-manifest.txt"
cp -- "$source_manifest" "$source_manifest_out"

cat > "$out_dir/build-manifest.txt" <<EOF
schema_version=3
source_base_rev=$expected_rev
build_mode=$build_mode
candidate_patch_sha256=$patch_sha
source_manifest_sha256=$tree_manifest_sha
source_tree_manifest_sha256=$tree_manifest_sha
source_tree_files=$source_file_count
source_snapshot_clean_base=true
go_version=$go_version
go_version_full=$go_cmd_version
gotoolchain=$go_toolchain
goos=$goos
goarch=$goarch
goamd64=$goamd64
cgo_enabled=$cgo_enabled
go_work=off
go_env=disabled
go_flags=unset
go_proxy=off
go_sumdb=sum.golang.org
go_private=unset
go_experiment=unset
go_compiler=gc
buildvcs=false
cc=gcc
cc_path=$cc_bin_real
cc_sha256=$cc_sha
cc_version=$cc_version
cxx=default-g++
pkg_config=default-pkg-config
cgo_cflags=$cgo_cflags
cgo_cppflags=empty
cgo_cxxflags=$cgo_cxxflags
cgo_fflags=$cgo_fflags
cgo_ldflags=$cgo_ldflags
cgo_allow_disallow=unset
compiler_env=cleared
go_binary=$go_bin_real
go_binary_sha256=$go_bin_sha
goroot=$go_root_real
gotooldir=$go_tool_dir
gocache=$go_cache
gopath=$go_path
gomodcache=$go_mod_cache
gotmpdir=private-build-workdir
gocacheprog=unset
go_mod_sha256=$go_mod_sha
go_sum_sha256=$go_sum_sha
module_github.com/go-vgo/robotgo=v0.110.8
module_github.com/robotn/xgb=v0.10.0
module_golang.org/x/image=v0.38.0
artifact.rbee=rbee
artifact.rbee.sha256=$rbee_sha
artifact.rbee.bytes=$rbee_bytes
artifact.rbee.file=$rbee_file_line
artifact.rbee.ldd_kind=$rbee_ldd_kind
artifact.rbee.ldd=$ldd_one_line
artifact.rbee_deploy=rbee-deploy
artifact.rbee_deploy.sha256=$helper_sha
artifact.rbee_deploy.bytes=$helper_bytes
artifact.rbee_deploy.file=$helper_file_line
artifact.rbee_deploy.ldd_kind=$helper_ldd_kind
artifact.rbee_deploy.ldd=$helper_ldd_one_line
EOF
{
  printf '%s  %s\n' "$rbee_sha" "rbee"
  printf '%s  %s\n' "$helper_sha" "rbee-deploy"
  printf '%s  %s\n' "$(sha256sum "$source_manifest_out" | awk '{print $1}')" "source-manifest.txt"
  printf '%s  %s\n' "$(sha256sum "$out_dir/build-info.txt" | awk '{print $1}')" "build-info.txt"
} > "$out_dir/SHA256SUMS"

( cd "$out_dir" && sha256sum -c -- SHA256SUMS >/dev/null ) || die "generated artifact checksum verification failed"

# Claim the final output directory atomically under the shared path-keyed lock
# and publish the complete receipt last. A competing build or late path
# appearance is refused without modifying its directory or files.
output_claim "$invocation_id"
for artifact in rbee rbee-deploy build-info.txt source-manifest.txt SHA256SUMS build-manifest.txt; do
  output_publish_file "$out_dir/$artifact" "$artifact"
done
success=1

echo "build mode=$build_mode base=$expected_rev tree=$tree_manifest_sha"
echo "artifacts: $output_dir/rbee $output_dir/rbee-deploy"
