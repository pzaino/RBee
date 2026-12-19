#!/usr/bin/env bash
# Shared output-directory ownership helpers for deploy/build.sh,
# deploy/build-container.sh and local qualification evidence. Sourced by those
# scripts after strict mode.
# shellcheck shell=bash

# Supported model: cooperating processes run by one trusted operator UID using
# a trustworthy local parent directory on a filesystem that supports mkdir and
# flock. Path claims are coordinated through a fixed per-UID lock directory
# independent of TMPDIR; atomic exclusive mkdir creates a fresh output path or
# an exclusive owner marker claims a pre-existing owner-only empty directory.
# This protects cooperating jobs and accidental path reuse, not arbitrary
# malicious code running as the same UID or a separate mount namespace.

RBEE_OUTPUT_LOCK_ROOT_PREFIX="/tmp/rbee-output-locks"
output_claimed=0
output_created=0
output_owner_inode=""
output_owner_invocation=""
output_lock_path=""

output_die() {
  echo "${RBEE_OUTPUT_LABEL:-output}: $*" >&2
  exit 1
}

output_check_raw_symlinks() {
  local raw="$1"
  case "$raw" in
    /*) ;;
    *) raw="${PWD}/${raw}" ;;
  esac
  local prefix="" comp
  local -a parts=()
  local IFS='/'
  read -r -a parts <<< "$raw"
  for comp in "${parts[@]}"; do
    [ -n "$comp" ] || continue
    if [ "$comp" = "." ]; then
      continue
    fi
    if [ "$comp" = ".." ]; then
      prefix="$(dirname -- "${prefix:-/}")"
      continue
    fi
    prefix="${prefix}/${comp}"
    if [ -L "$prefix" ]; then
      output_die "output path must not be a symlink or traverse a symlink component: $prefix"
    fi
  done
}

output_validate_parent() {
  local parent
  parent="$(dirname -- "$output_dir")"
  [ -d "$parent" ] || output_die "output parent directory must already exist: $parent"
  [ ! -L "$parent" ] || output_die "output parent directory must not be a symlink"
  [ -w "$parent" ] || output_die "output parent directory is not writable"
  local owner mode
  owner="$(stat -c '%u' -- "$parent")" || output_die "failed to inspect output parent owner"
  [ "$owner" = "$(id -u)" ] || output_die "output parent directory must be owned by the invoking user"
  mode="$(stat -c '%a' -- "$parent")" || output_die "failed to inspect output parent mode"
  if [ $(( 8#$mode & 8#022 )) -ne 0 ]; then
    output_die "output parent directory must not be group or other writable"
  fi
}

output_validate_existing() {
  local path="$1"
  if [ -L "$path" ] || [ -L "$output_raw_abs" ]; then
    output_die "output path must not be a symlink"
  fi
  if [ ! -e "$path" ]; then
    return 0
  fi
  [ -d "$path" ] || output_die "output path exists and is not a directory"
  if [ "$output_allow_empty" != "1" ]; then
    output_die "output directory must not exist"
  fi
  local first
  first="$(find "$path" -mindepth 1 -maxdepth 1 -print -quit)" || output_die "failed to inspect output directory contents"
  if [ -n "$first" ]; then
    output_die "output directory must be empty"
  fi
  local owner mode
  owner="$(stat -c '%u' -- "$path")" || output_die "failed to inspect output directory owner"
  [ "$owner" = "$(id -u)" ] || output_die "existing empty output directory must be owned by the invoking user"
  mode="$(stat -c '%a' -- "$path")" || output_die "failed to inspect output directory mode"
  if [ $(( 8#$mode & 8#077 )) -ne 0 ]; then
    output_die "existing empty output directory must be owner-only (0700)"
  fi
}

# output_init LABEL REPO_ROOT RAW_OUTPUT ALLOW_EXISTING_EMPTY(0|1)
output_init() {
  RBEE_OUTPUT_LABEL="$1"
  output_repo_root="$(realpath -e -- "$2")" || output_die "failed to resolve source repository root"
  output_raw="$3"
  output_allow_empty="$4"
  [ -n "$output_raw" ] || output_die "output path is required"
  case "$output_raw" in
    *$'\n'*|*$'\r'*) output_die "output path contains control characters" ;;
  esac
  case "$output_raw" in
    /*) output_raw_abs="$output_raw" ;;
    *) output_raw_abs="${PWD}/${output_raw}" ;;
  esac
  output_check_raw_symlinks "$output_raw_abs"
  output_dir="$(realpath -m -- "$output_raw_abs")" || output_die "failed to resolve output path"
  [ "$output_dir" != "/" ] || output_die "refusing to use / as output directory"
  case "${output_dir}/" in
    "${output_repo_root}/"*) output_die "output directory must be outside the source tree" ;;
  esac
  output_validate_parent
}

output_precheck() {
  output_validate_parent
  output_validate_existing "$output_dir"
}

output_lock_acquire() {
  local lock_root
  lock_root="${RBEE_OUTPUT_LOCK_ROOT_PREFIX}-$(id -u)"
  if [ -L "$lock_root" ]; then
    output_die "output lock directory must not be a symlink"
  fi
  if [ ! -e "$lock_root" ]; then
    mkdir -m 700 -- "$lock_root" 2>/dev/null || true
  fi
  if [ -L "$lock_root" ] || [ ! -d "$lock_root" ]; then
    output_die "output lock directory is not a valid directory"
  fi
  [ "$(stat -c '%u' "$lock_root")" = "$(id -u)" ] || output_die "output lock directory must be owned by the invoking user"
  if [ $(( 8#$(stat -c '%a' "$lock_root") & 8#077 )) -ne 0 ]; then
    output_die "output lock directory must be owner-only"
  fi
  local key
  key="$(printf '%s' "$output_dir" | sha256sum | awk '{print $1}')"
  [ "${#key}" -eq 64 ] || output_die "failed to derive output lock key"
  output_lock_path="$lock_root/output-${key}.lock"
  if [ -L "$output_lock_path" ]; then
    output_die "output lock file must not be a symlink"
  fi
  if [ -e "$output_lock_path" ] && [ ! -f "$output_lock_path" ]; then
    output_die "output lock path must be a regular file"
  fi
  exec 8>>"$output_lock_path" || output_die "failed to open output lock"
  if [ -L "$output_lock_path" ] || [ ! -f "$output_lock_path" ]; then
    output_die "output lock path changed during open"
  fi
  if ! flock -n 8; then
    output_die "output directory is already locked by another build invocation: $output_dir"
  fi
}

# output_claim INVOCATION_ID atomically acquires the fixed path-keyed lock and
# claims the output directory. Refusal leaves any competing path untouched.
output_claim() {
  output_owner_invocation="$1"
  case "$output_owner_invocation" in
    ''|*[!A-Za-z0-9._-]*) output_die "invalid output invocation identifier" ;;
  esac
  output_precheck
  output_lock_acquire
  # Revalidate under the lock: a late path appearance or replacement must fail
  # rather than being followed or clobbered.
  local current
  current="$(realpath -m -- "$output_raw_abs")" || output_die "failed to resolve output path"
  [ "$current" = "$output_dir" ] || output_die "output path changed while acquiring ownership"
  output_validate_parent
  output_validate_existing "$output_dir"
  output_created=0
  if [ ! -e "$output_dir" ]; then
    if ! mkdir -m 700 -- "$output_dir"; then
      # A competing path appeared between validation and mkdir; never inspect
      # or modify it beyond reporting failure.
      output_die "failed to atomically claim output directory (path appeared concurrently): $output_dir"
    fi
    output_created=1
  fi
  if [ -L "$output_dir" ] || [ ! -d "$output_dir" ]; then
    output_die "output directory changed while claiming ownership"
  fi
  local owner mode
  owner="$(stat -c '%u' -- "$output_dir")" || output_die "failed to inspect claimed output owner"
  [ "$owner" = "$(id -u)" ] || output_die "claimed output directory is not owned by the invoking user"
  mode="$(stat -c '%a' -- "$output_dir")" || output_die "failed to inspect claimed output mode"
  if [ $(( 8#$mode & 8#077 )) -ne 0 ]; then
    output_die "claimed output directory must be owner-only (0700)"
  fi
  output_owner_inode="$(stat -c '%d:%i' -- "$output_dir")" || output_die "failed to record claimed output identity"
  local marker="$output_dir/.rbee-output-owner"
  if [ -e "$marker" ] || [ -L "$marker" ]; then
    output_die "output directory already contains an ownership marker"
  fi
  if ! ( set -C; printf 'schema_version=1\nowner_uid=%s\ninvocation_id=%s\nclaimed_path=%s\n' "$(id -u)" "$output_owner_invocation" "$output_dir" > "$marker" ) 2>/dev/null; then
    if [ "$output_created" -eq 1 ]; then rmdir -- "$output_dir" 2>/dev/null || true; fi
    output_die "failed to record output ownership marker"
  fi
  if [ -L "$marker" ] || [ ! -f "$marker" ]; then
    output_die "output ownership marker changed during creation"
  fi
  output_claimed=1
}

output_verify_owned() {
  [ "${output_claimed:-0}" -eq 1 ] || return 1
  [ -n "${output_owner_invocation:-}" ] || return 1
  [ -d "$output_dir" ] && [ ! -L "$output_dir" ] || return 1
  [ "$(stat -c '%d:%i' -- "$output_dir" 2>/dev/null)" = "$output_owner_inode" ] || return 1
  local marker="$output_dir/.rbee-output-owner"
  [ -f "$marker" ] && [ ! -L "$marker" ] || return 1
  [ "$(stat -c '%u' -- "$marker" 2>/dev/null)" = "$(id -u)" ] || return 1
  grep -Fxq "owner_uid=$(id -u)" "$marker" || return 1
  grep -Fxq "invocation_id=$output_owner_invocation" "$marker" || return 1
  grep -Fxq "claimed_path=$output_dir" "$marker" || return 1
  return 0
}

# output_publish_file SRC NAME atomically publishes one regular file into the
# claimed output directory without replacing any existing entry. The manifest
# must be published last by the caller after all verification and hashes.
output_publish_file() {
  local src="$1" name="$2"
  case "$name" in
    ''|*/*|*..*) output_die "invalid output file name: $name" ;;
  esac
  if [ ! -f "$src" ] || [ -L "$src" ]; then
    output_die "source artifact is not a regular file: $src"
  fi
  output_verify_owned || output_die "output directory ownership could not be verified before publishing $name"
  local dest="$output_dir/$name"
  if [ -e "$dest" ] || [ -L "$dest" ]; then
    output_die "refusing to overwrite existing output entry: $name"
  fi
  local tmp="$output_dir/.rbee-publish-${output_owner_invocation}-${name}.tmp"
  if [ -e "$tmp" ] || [ -L "$tmp" ]; then
    output_die "temporary publication path already exists: $tmp"
  fi
  if ! cp --preserve=mode -- "$src" "$tmp"; then
    rm -f -- "$tmp"
    output_die "failed to stage output artifact: $name"
  fi
  if [ -L "$tmp" ] || [ ! -f "$tmp" ]; then
    rm -f -- "$tmp"
    output_die "staged output artifact is not a regular file: $name"
  fi
  if ! ln -- "$tmp" "$dest"; then
    rm -f -- "$tmp"
    output_die "failed to atomically publish output entry without replacement: $name"
  fi
  rm -f -- "$tmp"
}

output_remove_owned_file() {
  local name="$1"
  output_verify_owned || return 1
  local path="$output_dir/$name"
  if [ -L "$path" ]; then
    return 1
  fi
  if [ -f "$path" ]; then
    rm -f -- "$path" || return 1
  fi
  return 0
}

output_write_failed() {
  output_verify_owned || return 1
  local failed="$output_dir/FAILED"
  if [ -L "$failed" ]; then
    return 1
  fi
  if [ -e "$failed" ]; then
    [ -f "$failed" ] || return 1
    return 0
  fi
  local content="" line
  for line in "$@"; do
    content="${content}${line}"$'\n'
  done
  if ! ( set -C; printf '%s' "$content" > "$failed" ) 2>/dev/null; then
    return 1
  fi
  chmod 600 -- "$failed" 2>/dev/null || true
  return 0
}
