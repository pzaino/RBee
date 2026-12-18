#!/usr/bin/env bash
# Shared verified source-snapshot helpers for deploy/build.sh and
# deploy/build-container.sh. Sourced by those scripts after strict mode.
# shellcheck shell=bash

snapshot_die() {
  echo "snapshot: $*" >&2
  exit 1
}

snapshot_valid_relpath() {
  local path="$1"
  [ -n "$path" ] || return 1
  case "$path" in
    /*|..|../*|*/../*|*/..) return 1 ;;
  esac
  [[ "$path" =~ ^[A-Za-z0-9._/-]+$ ]] || return 1
  return 0
}

snapshot_reject_sensitive_name() {
  local path="$1"
  if printf '%s\n' "$path" | grep -Eq '(^|/)(credentials\.json|[^/]*\.key|[^/]*\.crt|[^/]*\.token|[^/]*\.pem|Xauthority|\.env)$'; then
    snapshot_die "refusing sensitive-looking file name: $path"
  fi
}

snapshot_allowed_patch_path() {
  case "$1" in
    go.mod|go.sum|LICENSE|README.md|autobuild.sh) return 0 ;;
    configs/*|cmd/*|internal/*|pkg/*|deploy/*|docs/*|integration/*|integration_tests/*) return 0 ;;
    *) return 1 ;;
  esac
}

snapshot_validate_tree() {
  local root="$1"
  local bad
  bad="$(find "$root" -mindepth 1 \( -type l -o \( ! -type f -a ! -type d \) \) -print -quit)"
  [ -z "$bad" ] || snapshot_die "unsupported symlink or special file in source snapshot"
  local rel
  while IFS= read -r rel; do
    snapshot_valid_relpath "$rel" || snapshot_die "unsafe path in source snapshot"
    snapshot_reject_sensitive_name "$rel"
  done < <(find "$root" -type f -printf '%P\n' | LC_ALL=C sort)
  local required
  for required in autobuild.sh go.mod go.sum LICENSE README.md configs/rbee.example.json cmd/rbee cmd/rbee-deploy internal pkg docs deploy; do
    [ -e "$root/$required" ] || snapshot_die "required source path missing: $required"
  done
}

snapshot_write_manifest() {
  local root="$1" manifest="$2"
  {
    echo "# rbee-tree-manifest-v1 mode sha256 path"
    local rel full mode hash
    while IFS= read -r rel; do
      snapshot_valid_relpath "$rel" || snapshot_die "unsafe path in manifest"
      snapshot_reject_sensitive_name "$rel"
      full="$root/$rel"
      mode="$(stat -c '%a' -- "$full")"
      case "$mode" in
        644|755) ;;
        *) snapshot_die "unsupported source file mode $mode for $rel" ;;
      esac
      hash="$(sha256sum "$full" | awk '{print $1}')"
      printf '%s %s %s\n' "$mode" "$hash" "$rel"
    done < <(find "$root" -type f -printf '%P\n' | LC_ALL=C sort)
  } > "$manifest"
}

snapshot_copy_context() {
  local snapshot="$1" context="$2" manifest="$3"
  snapshot_validate_tree "$snapshot"
  mkdir -m 700 "$context"
  local rel dest
  while IFS= read -r rel; do
    case "$rel" in
      go.mod|go.sum|LICENSE|README.md|autobuild.sh|cmd/*|internal/*|pkg/*|configs/*|deploy/*|docs/*) ;;
      *) continue ;;
    esac
    snapshot_valid_relpath "$rel" || snapshot_die "unsafe context path"
    snapshot_reject_sensitive_name "$rel"
    dest="$context/$rel"
    mkdir -p -- "$(dirname -- "$dest")"
    cp --preserve=mode -- "$snapshot/$rel" "$dest"
  done < <(find "$snapshot" -type f -printf '%P\n' | LC_ALL=C sort)
  snapshot_validate_tree "$context"
  snapshot_write_manifest "$context" "$manifest"
}

snapshot_prepare() {
  local repo_root="$1" expected_rev="$2" patch_file="$3" work_dir="$4"
  [ -d "$repo_root/.git" ] || snapshot_die "source tree must be a Git checkout"
  [[ "$expected_rev" =~ ^[0-9a-f]{40}$ || "$expected_rev" =~ ^[0-9a-f]{64}$ ]] || snapshot_die "--expected-rev must be a full lowercase commit SHA"
  local resolved
  resolved="$(git -C "$repo_root" rev-parse --verify "${expected_rev}^{commit}" 2>/dev/null)" || snapshot_die "expected revision is not a commit: $expected_rev"
  [ "$resolved" = "$expected_rev" ] || snapshot_die "expected revision does not resolve exactly: $expected_rev"
  local head_rev
  head_rev="$(git -C "$repo_root" rev-parse HEAD)"
  [ "$head_rev" = "$expected_rev" ] || snapshot_die "HEAD $head_rev does not match --expected-rev $expected_rev"

  local tree_entry meta path mode type
  while IFS= read -r -d '' tree_entry; do
    meta="${tree_entry%%$'\t'*}"
    path="${tree_entry#*$'\t'}"
    mode="${meta%% *}"
    type="${meta#* }"
    type="${type%% *}"
    case "$mode:$type" in
      100644:blob|100755:blob) ;;
      *) snapshot_die "unsupported Git tree entry ($mode $type): $path" ;;
    esac
    snapshot_valid_relpath "$path" || snapshot_die "unsafe path in expected revision: $path"
    snapshot_reject_sensitive_name "$path"
  done < <(git -C "$repo_root" ls-tree -r -z "$expected_rev")

  local build_mode="release-clean"
  local patch_sha="none"
  local patch_copy=""
  if [ -n "$patch_file" ]; then
    if [ ! -f "$patch_file" ] || [ -L "$patch_file" ]; then
      snapshot_die "candidate patch must be a regular non-symlink file"
    fi
    [ -r "$patch_file" ] || snapshot_die "candidate patch is not readable"
    if grep -aq '^GIT binary patch$' "$patch_file" || grep -aq '^Binary files ' "$patch_file"; then
      snapshot_die "candidate patch contains binary changes"
    fi
    patch_copy="$work_dir/candidate.patch"
    cp -- "$patch_file" "$patch_copy"
    chmod 600 -- "$patch_copy"
    patch_sha="$(sha256sum "$patch_copy" | awk '{print $1}')"
    local changed=0 added deleted path rec rest
    while IFS= read -r -d '' rec; do
      added="${rec%%$'\t'*}"
      rest="${rec#*$'\t'}"
      deleted="${rest%%$'\t'*}"
      path="${rest#*$'\t'}"
      [ "$added" = "-" ] || [ "$deleted" = "-" ] && snapshot_die "candidate patch contains binary change"
      snapshot_valid_relpath "$path" || snapshot_die "candidate patch has unsafe path"
      snapshot_reject_sensitive_name "$path"
      snapshot_allowed_patch_path "$path" || snapshot_die "candidate patch path is outside permitted source roots: $path"
      changed=$((changed + 1))
    done < <(git -C "$repo_root" apply --numstat -z "$patch_copy")
    [ "$changed" -gt 0 ] || snapshot_die "candidate patch does not change any permitted source file"
    build_mode="candidate-snapshot"
  else
    [ -z "$(git -C "$repo_root" status --porcelain=v1 --untracked-files=all)" ] || snapshot_die "release build requires a clean worktree (staged, unstaged or untracked changes present)"
  fi

  local snapshot="$work_dir/src"
  mkdir -m 700 "$snapshot"
  (
    umask 022
    git -C "$repo_root" archive --format=tar "$expected_rev" | tar -x -C "$snapshot"
  )
  snapshot_validate_tree "$snapshot"

  if [ -n "$patch_copy" ]; then
    git -C "$snapshot" apply --check --whitespace=nowarn "$patch_copy" || snapshot_die "candidate patch does not apply to the clean expected revision"
    ( umask 022; git -C "$snapshot" apply --whitespace=nowarn "$patch_copy" ) || snapshot_die "candidate patch application failed"
    snapshot_validate_tree "$snapshot"
  fi

  local manifest="$work_dir/source-manifest.txt"
  snapshot_write_manifest "$snapshot" "$manifest"
  # shellcheck disable=SC2034 # consumed by the sourcing build scripts.
  RBEE_SNAPSHOT_DIR="$snapshot"
  # shellcheck disable=SC2034 # consumed by the sourcing build scripts.
  RBEE_SNAPSHOT_MANIFEST="$manifest"
  # shellcheck disable=SC2034 # consumed by the sourcing build scripts.
  RBEE_SNAPSHOT_BASE_REV="$expected_rev"
  # shellcheck disable=SC2034 # consumed by the sourcing build scripts.
  RBEE_SNAPSHOT_PATCH_SHA="$patch_sha"
  # shellcheck disable=SC2034 # consumed by the sourcing build scripts.
  RBEE_SNAPSHOT_BUILD_MODE="$build_mode"
}
