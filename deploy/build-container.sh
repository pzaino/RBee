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
inspect_container_name=""
inspect_cidfile=""
inspect_container_stage=0
inspect_container_attempted=0
inspect_container_stdout_id=""
inspect_container_cidfile_id=""
inspect_container_observed_id=""
inspect_container_id=""
inspect_container_verified_own=0
inspect_container_verified_own_id=""
inspect_container_removal_attempted=0
inspect_container_remove_result=""
inspect_container_removed=0
rootfs_container_record=""
cleanup_container_status=""
cleanup_tag_status=""
cleanup_tag_observed_id=""
TAG_STATE=""
TAG_OBSERVED_ID=""
INVENTORY_INSPECT_STATE=""
INVENTORY_INSPECT_ID=""
INVENTORY_INSPECT_NAME=""
INVENTORY_INSPECT_IMAGE=""
INVENTORY_INSPECT_LABEL=""
INVENTORY_INSPECT_STATUS=""
INVENTORY_INSPECT_RUNNING=""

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

validate_receipt_digest() {
  local value="$1" label="$2"
  [[ "$value" =~ ^[0-9a-f]{64}$ ]] || die "receipt evidence $label digest is missing or malformed"
}

validate_receipt_count() {
  local value="$1" label="$2"
  [[ "$value" =~ ^[1-9][0-9]*$ ]] || die "receipt evidence $label count is not a positive integer: $value"
  [ "$value" -le 1000000 ] || die "receipt evidence $label count exceeds expected bounds: $value"
}

# receipt_digest_file sets RECEIPT_DIGEST only after a checked, canonical
# sha256sum result. Never embed sha256sum in a heredoc or unchecked command
# substitution: a failed or malformed hash must abort receipt generation.
receipt_digest_file() {
  local label="$1" path="$2" output hash
  if [ ! -f "$path" ] || [ -L "$path" ]; then
    die "receipt evidence $label is missing or not a regular file: $path"
  fi
  output="$(sha256sum -- "$path")" || die "failed to hash receipt evidence $label: $path"
  [[ "$output" != *$'\n'* ]] || die "receipt evidence $label digest output has multiple lines"
  [[ "$output" =~ ^([0-9a-f]{64})[[:space:]][[:space:]] ]] || die "receipt evidence $label digest output is malformed"
  hash="${BASH_REMATCH[1]}"
  validate_receipt_digest "$hash" "$label"
  RECEIPT_DIGEST="$hash"
}

# receipt_count_file sets RECEIPT_COUNT only for a positive bounded integer that
# independently matches the line count of the actual inventory file.
receipt_count_file() {
  local label="$1" path="$2" count normalized actual
  if [ ! -f "$path" ] || [ -L "$path" ]; then
    die "receipt evidence $label is missing or not a regular file: $path"
  fi
  [ -s "$path" ] || die "receipt evidence $label inventory is empty"
  count="$(wc -l -- "$path")" || die "failed to count receipt evidence $label"
  normalized="${count%% *}"
  normalized="${normalized//[[:space:]]/}"
  validate_receipt_count "$normalized" "$label"
  actual="$(LC_ALL=C awk 'END { print NR }' "$path")" || die "failed to verify receipt evidence $label count"
  validate_receipt_count "$actual" "$label"
  [ "$normalized" = "$actual" ] || die "receipt evidence $label count $normalized does not match inventory $actual"
  RECEIPT_COUNT="$normalized"
}

receipt_manifest_count() {
  local label="$1" path="$2" header count total wc_total
  if [ ! -f "$path" ] || [ -L "$path" ]; then
    die "receipt evidence $label is missing or not a regular file: $path"
  fi
  header="$(head -n 1 -- "$path")" || die "failed to read receipt evidence $label header"
  [ "$header" = "# rbee-tree-manifest-v1 mode sha256 path" ] || die "receipt evidence $label has malformed manifest header"
  count="$(LC_ALL=C awk 'NR > 1 { n++ } END { print n + 0 }' "$path")" || die "failed to count receipt evidence $label entries"
  validate_receipt_count "$count" "$label"
  total="$(LC_ALL=C awk 'END { print NR }' "$path")" || die "failed to verify receipt evidence $label total lines"
  wc_total="$(wc -l -- "$path")" || die "failed to verify receipt evidence $label line count"
  wc_total="${wc_total%% *}"
  wc_total="${wc_total//[[:space:]]/}"
  validate_receipt_count "$total" "$label total"
  [ "$wc_total" = "$total" ] || die "receipt evidence $label line count mismatch"
  [ $((count + 1)) -eq "$total" ] || die "receipt evidence $label entry count does not match manifest"
  RECEIPT_COUNT="$count"
}

verify_receipt_digest_file() {
  local label="$1" path="$2" expected="$3"
  receipt_digest_file "$label" "$path"
  [ "$RECEIPT_DIGEST" = "$expected" ] || die "receipt evidence $label changed before receipt publication"
}

verify_receipt_count_file() {
  local label="$1" path="$2" expected="$3"
  receipt_count_file "$label" "$path"
  [ "$RECEIPT_COUNT" = "$expected" ] || die "receipt evidence $label inventory count changed before receipt publication"
}

verify_receipt_manifest_count_file() {
  local label="$1" path="$2" expected="$3"
  receipt_manifest_count "$label" "$path"
  [ "$RECEIPT_COUNT" = "$expected" ] || die "receipt evidence $label manifest count changed before receipt publication"
}

# Validate the complete generated schema 5 receipt before publication or tag.
validate_container_receipt_file() {
  local file="$1" line key value seen_fields=" " line_count=0
  local -A receipt_values=()
  if [ ! -f "$file" ] || [ -L "$file" ]; then
    die "generated container receipt is not a regular file"
  fi
  while IFS= read -r line || [ -n "$line" ]; do
    line_count=$((line_count + 1))
    [[ "$line" =~ ^[a-z0-9_]+= ]] || die "generated container receipt line $line_count is malformed"
    key="${line%%=*}"
    value="${line#*=}"
    [[ "$seen_fields" != *" $key "* ]] || die "generated container receipt contains duplicate field: $key"
    seen_fields="${seen_fields}${key} "
    receipt_values["$key"]="$value"
    case "$key" in
      schema_version)
        [ "$value" = "5" ] || die "generated container receipt schema_version is not 5"
        ;;
      source_base_rev)
        [[ "$value" =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]] || die "generated container receipt source_base_rev is malformed"
        ;;
      build_mode)
        [[ "$value" =~ ^(release-clean|candidate-snapshot)$ ]] || die "generated container receipt build_mode is malformed"
        ;;
      candidate_patch_sha256)
        [[ "$value" =~ ^(none|[0-9a-f]{64})$ ]] || die "generated container receipt field $key is malformed"
        ;;
      source_manifest_sha256|context_manifest_sha256|go_toolchain_sha256|image_config_sha256|image_inspect_sha256|image_history_sha256|rootfs_inventory_sha256|build_stage_log_sha256|runtime_stage_log_sha256|build_repositories_sha256|runtime_repositories_sha256|build_packages_sha256|runtime_packages_sha256|smoke_log_sha256|smoke_failclosed_log_sha256|smoke_config_failclosed_log_sha256|smoke_profile_failclosed_log_sha256|include_package_lock_sha256)
        [[ "$value" =~ ^[0-9a-f]{64}$ ]] || die "generated container receipt field $key is malformed"
        ;;
      base_image_id|runtime_base_image_id|build_stage_image_id|runtime_image_id|image_id|published_tag_id|smoke_image_id_after|rootfs_inventory_source_image_id)
        [[ "$value" =~ ^sha256:[0-9a-f]{64}$ ]] || die "generated container receipt field $key is malformed"
        ;;
      rootfs_inventory_container_id)
        [[ "$value" =~ ^[0-9a-f]{64}$ ]] || die "generated container receipt field $key is malformed"
        ;;
      source_tree_files|context_files|rootfs_inventory_entries)
        validate_receipt_count "$value" "$key"
        ;;
      base_image|runtime_image)
        [[ "$value" =~ ^[a-z0-9][a-z0-9._/-]*@sha256:[0-9a-f]{64}$ ]] || die "generated container receipt field $key is malformed"
        ;;
      base_image_release)
        [[ "$value" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] || die "generated container receipt field $key is malformed"
        ;;
      base_image_platform|image_platform)
        [ "$value" = "linux/amd64" ] || die "generated container receipt $key mismatch"
        ;;
      build_invocation_id)
        [[ "$value" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || die "generated container receipt field $key is malformed"
        ;;
      go_toolchain)
        [ "$value" = "go1.26.12" ] || die "generated container receipt Go toolchain mismatch"
        ;;
      go_toolchain_url)
        [ "$value" = "https://go.dev/dl/go1.26.12.linux-amd64.tar.gz" ] || die "generated container receipt Go archive URL mismatch"
        ;;
      go_module_proxy)
        [ "$value" = "https://proxy.golang.org" ] || die "generated container receipt Go module proxy mismatch"
        ;;
      go_sumdb)
        [ "$value" = "sum.golang.org" ] || die "generated container receipt Go sum database mismatch"
        ;;
      go_env)
        [ "$value" = "disabled" ] || die "generated container receipt Go environment mode mismatch"
        ;;
      go_work)
        [ "$value" = "off" ] || die "generated container receipt Go workspace mode mismatch"
        ;;
      go_flags|go_private)
        [ "$value" = "empty" ] || die "generated container receipt $key mismatch"
        ;;
      goos)
        [ "$value" = "linux" ] || die "generated container receipt GOOS mismatch"
        ;;
      goarch)
        [ "$value" = "amd64" ] || die "generated container receipt GOARCH mismatch"
        ;;
      cgo_enabled)
        [ "$value" = "1" ] || die "generated container receipt CGO mode mismatch"
        ;;
      buildvcs|docker_pull)
        [ "$value" = "false" ] || die "generated container receipt $key mismatch"
        ;;
      docker_platform)
        [ "$value" = "linux/amd64" ] || die "generated container receipt Docker platform mismatch"
        ;;
      concurrency_scope)
        [ "$value" = "single-operator-uid-default-local-docker-context-cooperative-flock" ] || die "generated container receipt concurrency scope mismatch"
        ;;
      docker_context|docker_builder_name|docker_builder_endpoint)
        [ "$value" = "default" ] || die "generated container receipt $key mismatch"
        ;;
      docker_client_version|docker_server_version|docker_buildx_version)
        [[ "$value" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]] || die "generated container receipt field $key is malformed"
        ;;
      docker_builder_driver)
        [ "$value" = "docker" ] || die "generated container receipt Docker builder driver mismatch"
        ;;
      docker_builder_buildkit_version)
        [[ "$value" =~ ^v?[0-9]+\.[0-9]+\.[0-9]+([._+-][A-Za-z0-9]+)*$ ]] || die "generated container receipt BuildKit version is malformed"
        ;;
      docker_backend_model)
        [ "$value" = "default-local-docker-driver" ] || die "generated container receipt Docker backend model mismatch"
        ;;
      image_tag)
        [[ "$value" =~ ^[a-z0-9][a-z0-9._-]*$ ]] || die "generated container receipt image_tag is malformed"
        ;;
      image_user)
        [ "$value" = "10001:10001" ] || die "generated container receipt user mismatch"
        ;;
      image_entrypoint)
        [ "$value" = '["/opt/rbee/bin/rbee-deploy"]' ] || die "generated container receipt entrypoint mismatch"
        ;;
      image_exposed_ports)
        [ "$value" = "none" ] || die "generated container receipt exposed ports mismatch"
        ;;
      smoke_negative_expected_exit|smoke_negative_exit|smoke_config_expected_exit|smoke_config_exit|smoke_profile_expected_exit|smoke_profile_exit)
        [ "$value" = "1" ] || die "generated container receipt $key mismatch"
        ;;
      smoke_negative_diagnostic)
        [ "$value" = "display_required" ] || die "generated container receipt negative smoke diagnostic mismatch"
        ;;
      smoke_config_diagnostic)
        [ "$value" = "config_open_failed" ] || die "generated container receipt config smoke diagnostic mismatch"
        ;;
      smoke_profile_diagnostic)
        [ "$value" = "invalid_security_profile_material" ] || die "generated container receipt profile smoke diagnostic mismatch"
        ;;
      rootfs_inventory_scope)
        [ "$value" = "merged_image_filesystem_tar_inventory_not_security_scan" ] || die "generated container receipt rootfs inventory scope mismatch"
        ;;
      rootfs_inventory_container_removed)
        [ "$value" = "true" ] || die "generated container receipt inventory container removal is not true"
        ;;
      *)
        die "generated container receipt contains unexpected field: $key"
        ;;
    esac
  done < "$file"
  [ "$line_count" -gt 0 ] || die "generated container receipt is empty"
  local required
  for required in \
    schema_version source_base_rev build_mode candidate_patch_sha256 \
    source_manifest_sha256 source_tree_files context_manifest_sha256 context_files \
    base_image base_image_release base_image_platform base_image_id runtime_image \
    runtime_base_image_id build_stage_image_id runtime_image_id build_invocation_id \
    go_toolchain go_toolchain_url go_toolchain_sha256 go_module_proxy go_sumdb \
    go_env go_work go_flags go_private goos goarch cgo_enabled buildvcs docker_pull \
    docker_platform concurrency_scope docker_context docker_client_version \
    docker_server_version docker_buildx_version docker_builder_name \
    docker_builder_driver docker_builder_endpoint docker_builder_buildkit_version \
    docker_backend_model image_tag image_id published_tag_id image_platform image_user \
    image_entrypoint image_exposed_ports smoke_negative_expected_exit smoke_negative_exit \
    smoke_negative_diagnostic smoke_config_expected_exit smoke_config_exit \
    smoke_config_diagnostic smoke_profile_expected_exit smoke_profile_exit \
    smoke_profile_diagnostic smoke_image_id_after image_config_sha256 \
    image_inspect_sha256 image_history_sha256 rootfs_inventory_scope \
    rootfs_inventory_source_image_id rootfs_inventory_container_id \
    rootfs_inventory_container_removed rootfs_inventory_sha256 rootfs_inventory_entries \
    build_stage_log_sha256 runtime_stage_log_sha256 build_repositories_sha256 \
    runtime_repositories_sha256 build_packages_sha256 runtime_packages_sha256 \
    smoke_log_sha256 smoke_failclosed_log_sha256 smoke_config_failclosed_log_sha256 \
    smoke_profile_failclosed_log_sha256 include_package_lock_sha256; do
    [[ "$seen_fields" == *" $required "* ]] || die "generated container receipt is missing required field: $required"
  done
  if [ "${receipt_values[build_mode]}" = "release-clean" ]; then
    [ "${receipt_values[candidate_patch_sha256]}" = "none" ] || die "generated release-clean receipt has a candidate patch digest"
  else
    [[ "${receipt_values[candidate_patch_sha256]}" =~ ^[0-9a-f]{64}$ ]] || die "generated candidate-snapshot receipt is missing its candidate patch digest"
  fi
  local same_id_key
  for same_id_key in image_id published_tag_id smoke_image_id_after rootfs_inventory_source_image_id; do
    [ "${receipt_values[$same_id_key]}" = "${receipt_values[runtime_image_id]}" ] || die "generated container receipt $same_id_key does not match runtime_image_id"
  done
  [ "${receipt_values[build_stage_image_id]}" != "${receipt_values[runtime_image_id]}" ] || die "generated container receipt has identical build-stage and runtime image IDs"
}

# inspect_published_tag_state classifies the current final-tag reference using
# one checked image inspection. Only an explicit Docker "No such image" is
# treated as confirmed absence; malformed IDs, timeouts, permission and engine
# errors remain unconfirmed so cleanup never claims absence without evidence.
inspect_published_tag_state() {
  local out rc err_file="$work_dir/tag-reconcile-inspect.err"
  TAG_STATE="unconfirmed"
  TAG_OBSERVED_ID=""
  if out="$(docker image inspect --format '{{.Id}}' "$image_tag" 2>"$err_file")"; then
    if [[ "$out" =~ ^sha256:[0-9a-f]{64}$ ]]; then
      TAG_OBSERVED_ID="$out"
      if [ "$out" = "$runtime_id" ]; then
        TAG_STATE="own"
      else
        TAG_STATE="other"
      fi
    else
      TAG_STATE="malformed"
    fi
  else
    rc=$?
    if [ "$rc" -eq 1 ] && grep -q '^Error response from daemon: No such image:' "$err_file"; then
      TAG_STATE="absent"
    else
      TAG_STATE="unconfirmed"
    fi
  fi
}

# reconcile_attempted_tag runs under the held per-tag lock during cleanup of a
# failed build after a final-tag publication attempt was recorded before docker
# tag. It removes only the invocation's own verified tag reference, re-inspects
# to confirm absence, and records precise confirmed/uncertain disposition for
# FAILED. It never force-removes an immutable image or an unrelated/retagged
# target, and never treats an inspection error as absence.
reconcile_attempted_tag() {
  local rmi_rc=0
  inspect_published_tag_state
  case "$TAG_STATE" in
    absent)
      cleanup_tag_status="confirmed_tag_absent_after_attempt"
      ;;
    own)
      if docker rmi "$image_tag" >/dev/null 2>&1; then
        rmi_rc=0
      else
        rmi_rc=$?
      fi
      inspect_published_tag_state
      case "$TAG_STATE" in
        absent)
          if [ "$rmi_rc" -eq 0 ]; then
            cleanup_tag_status="removed_owned_tag_confirmed_absent"
          else
            cleanup_tag_status="removed_owned_tag_confirmed_absent_after_remove_error"
          fi
          ;;
        own)
          cleanup_tag_status="uncertain_owned_tag_remove_failed_retained_for_review"
          ;;
        other)
          cleanup_tag_status="uncertain_tag_retargeted_after_remove_retained_for_review"
          ;;
        malformed)
          cleanup_tag_status="uncertain_tag_observation_malformed_after_remove_retained_for_review"
          ;;
        *)
          cleanup_tag_status="uncertain_tag_inspection_failed_after_remove_retained_for_review"
          ;;
      esac
      ;;
    other)
      cleanup_tag_status="preserved_retagged_or_unrelated_tag"
      ;;
    malformed)
      cleanup_tag_status="uncertain_tag_inspection_malformed_retained_for_review"
      ;;
    *)
      cleanup_tag_status="uncertain_tag_inspection_failed_retained_for_review"
      ;;
  esac
  cleanup_tag_observed_id="${TAG_OBSERVED_ID:-}"
}

# inspect_inventory_container_record reads the typed ownership fields of one
# exact inventory-container target (intended name or known full container ID).
# Only an explicit Docker "No such container" with exit 1 is confirmed absence;
# permission/engine/timeout errors and malformed records remain unconfirmed.
inspect_inventory_container_record() {
  local target="$1" err_file="$work_dir/inventory-container-inspect.err"
  local out rc line fmt
  local -a lines=()
  INVENTORY_INSPECT_STATE="unconfirmed"
  INVENTORY_INSPECT_ID=""
  INVENTORY_INSPECT_NAME=""
  INVENTORY_INSPECT_IMAGE=""
  INVENTORY_INSPECT_LABEL=""
  INVENTORY_INSPECT_STATUS=""
  INVENTORY_INSPECT_RUNNING=""
  if [ ! -d "$work_dir" ]; then
    return 0
  fi
  fmt=$'{{.Id}}\n{{.Name}}\n{{.Image}}\n{{index .Config.Labels "rbee.container.invocation"}}\n{{.State.Status}}\n{{.State.Running}}'
  if out="$(docker container inspect --format "$fmt" "$target" 2>"$err_file")"; then
    rc=0
  else
    rc=$?
  fi
  if [ "$rc" -ne 0 ]; then
    if [ "$rc" -eq 1 ] && grep -q '^Error response from daemon: No such container:' "$err_file"; then
      INVENTORY_INSPECT_STATE="absent"
    fi
    return 0
  fi
  while IFS= read -r line; do
    lines+=("$line")
  done <<< "$out"
  if [ "${#lines[@]}" -ne 6 ]; then
    INVENTORY_INSPECT_STATE="malformed"
    return 0
  fi
  INVENTORY_INSPECT_ID="${lines[0]}"
  INVENTORY_INSPECT_NAME="${lines[1]}"
  INVENTORY_INSPECT_IMAGE="${lines[2]}"
  INVENTORY_INSPECT_LABEL="${lines[3]}"
  INVENTORY_INSPECT_STATUS="${lines[4]}"
  INVENTORY_INSPECT_RUNNING="${lines[5]}"
  INVENTORY_INSPECT_STATE="present"
  if [[ "$INVENTORY_INSPECT_ID" =~ ^[0-9a-f]{64}$ ]] && [ -z "${inspect_container_observed_id:-}" ]; then
    inspect_container_observed_id="$INVENTORY_INSPECT_ID"
  fi
  return 0
}

inventory_inspect_is_verified_own() {
  [ "$INVENTORY_INSPECT_STATE" = "present" ] || return 1
  [ -n "${inspect_container_name:-}" ] || return 1
  [ -n "${runtime_id:-}" ] || return 1
  [ -n "${invocation_id:-}" ] || return 1
  [[ "$INVENTORY_INSPECT_ID" =~ ^[0-9a-f]{64}$ ]] || return 1
  [ "$INVENTORY_INSPECT_NAME" = "/$inspect_container_name" ] || return 1
  [ "$INVENTORY_INSPECT_IMAGE" = "$runtime_id" ] || return 1
  [ "$INVENTORY_INSPECT_LABEL" = "$invocation_id" ] || return 1
  [ "$INVENTORY_INSPECT_STATUS" = "created" ] || return 1
  [ "$INVENTORY_INSPECT_RUNNING" = "false" ] || return 1
  return 0
}

# One ordinary non-forced removal of an exact verified full container ID.
remove_verified_inventory_container_once() {
  local verified_id="$1"
  inspect_container_removal_attempted=1
  if docker rm "$verified_id" >/dev/null 2>&1; then
    inspect_container_remove_result="success"
  else
    inspect_container_remove_result="error"
  fi
}

# reconcile_inventory_container runs under failure cleanup. It never force-
# removes a container, never deletes by name/image alone, and only removes one
# verified invocation-owned never-started container when removal has not yet
# been attempted. Already-attempted removals are only re-inspected/reconciled.
reconcile_inventory_container() {
  local verified_id
  if [ "${inspect_container_removed:-0}" -eq 1 ]; then
    return 0
  fi
  if [ "${inspect_container_removal_attempted:-0}" -eq 1 ] && [ -n "${inspect_container_id:-}" ]; then
    verified_id="$inspect_container_id"
    inspect_inventory_container_record "$verified_id"
    case "$INVENTORY_INSPECT_STATE" in
      absent)
        if [ "${inspect_container_remove_result:-}" = "success" ]; then
          cleanup_container_status="removed_verified_owned_container_confirmed_absent"
        else
          cleanup_container_status="confirmed_absent_after_remove_error"
        fi
        inspect_container_removed=1
        ;;
      present)
        if inventory_inspect_is_verified_own; then
          inspect_container_verified_own_id="$INVENTORY_INSPECT_ID"
          if [ "${inspect_container_remove_result:-}" = "success" ]; then
            cleanup_container_status="removal_unconfirmed_retained_for_review"
          else
            cleanup_container_status="remove_failed_retained_for_review"
          fi
        else
          cleanup_container_status="unexpected_container_after_remove_retained_for_review"
        fi
        ;;
      malformed)
        cleanup_container_status="uncertain_removal_confirmation_malformed_retained_for_review"
        ;;
      *)
        cleanup_container_status="uncertain_removal_confirmation_failed_retained_for_review"
        ;;
    esac
    return 0
  fi
  inspect_inventory_container_record "$inspect_container_name"
  case "$INVENTORY_INSPECT_STATE" in
    absent)
      cleanup_container_status="confirmed_inventory_absent_after_attempt"
      ;;
    present)
      if inventory_inspect_is_verified_own; then
        inspect_container_verified_own=1
        inspect_container_verified_own_id="$INVENTORY_INSPECT_ID"
        inspect_container_id="$INVENTORY_INSPECT_ID"
        remove_verified_inventory_container_once "$INVENTORY_INSPECT_ID"
        inspect_inventory_container_record "$INVENTORY_INSPECT_ID"
        case "$INVENTORY_INSPECT_STATE" in
          absent)
            if [ "$inspect_container_remove_result" = "success" ]; then
              cleanup_container_status="removed_verified_owned_container_confirmed_absent"
            else
              cleanup_container_status="confirmed_absent_after_remove_error"
            fi
            inspect_container_removed=1
            ;;
          present)
            if inventory_inspect_is_verified_own; then
              inspect_container_verified_own_id="$INVENTORY_INSPECT_ID"
              if [ "$inspect_container_remove_result" = "success" ]; then
                cleanup_container_status="removal_unconfirmed_retained_for_review"
              else
                cleanup_container_status="remove_failed_retained_for_review"
              fi
            else
              cleanup_container_status="unexpected_container_after_remove_retained_for_review"
            fi
            ;;
          malformed)
            cleanup_container_status="uncertain_removal_confirmation_malformed_retained_for_review"
            ;;
          *)
            cleanup_container_status="uncertain_removal_confirmation_failed_retained_for_review"
            ;;
        esac
      else
        cleanup_container_status="preserved_unverified_or_unrelated_container_retained_for_review"
      fi
      ;;
    malformed)
      cleanup_container_status="uncertain_inventory_inspection_malformed_retained_for_review"
      ;;
    *)
      cleanup_container_status="uncertain_inventory_inspection_failed_retained_for_review"
      ;;
  esac
  return 0
}

cleanup() {
  local rc=$?
  set +e
  if [ "$success" -ne 1 ]; then
    if [ "${inspect_container_stage:-0}" -eq 1 ] && [ "${inspect_container_attempted:-0}" -eq 1 ]; then
      reconcile_inventory_container
    fi
    if [ "${tag_publish_attempted:-0}" -eq 1 ] && [ -n "${runtime_id:-}" ] && [ -n "${image_tag:-}" ]; then
      reconcile_attempted_tag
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
        [ -n "${image_tag:-}" ] && failed_lines+=("image_tag=$image_tag")
        [ "${tag_publish_attempted:-0}" -eq 1 ] && failed_lines+=("tag_publication_attempted=true")
        if [ "${inspect_container_stage:-0}" -eq 1 ]; then
          [ -n "${inspect_container_name:-}" ] && failed_lines+=("inspection_container_name=$inspect_container_name")
          [ "${inspect_container_attempted:-0}" -eq 1 ] && failed_lines+=("inspection_container_attempted=true")
          [ -n "${inspect_container_expected_image_id:-}" ] && failed_lines+=("inspection_container_expected_image_id=$inspect_container_expected_image_id")
          [ -n "${inspect_container_observed_id:-}" ] && failed_lines+=("inspection_container_id=$inspect_container_observed_id")
          if [ -n "${inspect_container_cidfile_id:-}" ] && [ "${inspect_container_cidfile_id}" != "${inspect_container_observed_id:-}" ]; then
            failed_lines+=("inspection_container_cidfile_id=$inspect_container_cidfile_id")
          fi
          if [ -n "${inspect_container_verified_own_id:-}" ] && [ "${inspect_container_verified_own_id}" != "${inspect_container_observed_id:-}" ]; then
            failed_lines+=("inspection_container_verified_id=$inspect_container_verified_own_id")
          fi
          [ "${inspect_container_verified_own:-0}" -eq 1 ] && failed_lines+=("inspection_container_verified_own=true")
          [ "${inspect_container_removal_attempted:-0}" -eq 1 ] && failed_lines+=("inspection_container_removal_attempted=true")
          [ -n "${cleanup_container_status:-}" ] && failed_lines+=("inspection_container_cleanup=$cleanup_container_status")
          case "${cleanup_container_status:-}" in
            *retained_for_review*|*uncertain*|*unconfirmed*|*precheck_name_present*) failed_lines+=("inspection_container_review_required=true") ;;
          esac
        fi
        [ -n "${cleanup_tag_status:-}" ] && failed_lines+=("tag_cleanup=$cleanup_tag_status")
        [ -n "${cleanup_tag_observed_id:-}" ] && failed_lines+=("tag_cleanup_observed_id=$cleanup_tag_observed_id")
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
[[ "$patch_sha" =~ ^(none|[0-9a-f]{64})$ ]] || die "source snapshot candidate patch digest is malformed"
receipt_digest_file "source manifest" "$source_manifest"
source_manifest_sha="$RECEIPT_DIGEST"
receipt_manifest_count "source manifest" "$source_manifest"
source_file_count="$RECEIPT_COUNT"

context_dir="$work_dir/context"
context_manifest="$work_dir/context-manifest.txt"
snapshot_copy_context "$snapshot_dir" "$context_dir" "$context_manifest"
receipt_digest_file "context manifest" "$context_manifest"
context_manifest_sha="$RECEIPT_DIGEST"
receipt_manifest_count "context manifest" "$context_manifest"
context_file_count="$RECEIPT_COUNT"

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
inspect_container_stage=1
inspect_container_name="rbee-d08-inspect-${invocation_id}"
[[ "$inspect_container_name" =~ ^rbee-d08-inspect-[A-Za-z0-9._-]+$ ]] || die "invalid inventory container name"
inspect_container_expected_image_id="$runtime_id"

# Refuse an already-present or ambiguous intended name before the side-effecting
# create. The unique invocation name is checked read-only first; no cleanup or
# ownership is claimed for a pre-existing object.
inspect_inventory_container_record "$inspect_container_name"
case "$INVENTORY_INSPECT_STATE" in
  absent)
    ;;
  present)
    cleanup_container_status="precheck_name_present_refused"
    die "inventory container name already exists before creation: $inspect_container_name"
    ;;
  *)
    cleanup_container_status="precheck_name_unconfirmed_refused"
    die "unable to determine whether inventory container name exists before creation: $inspect_container_name"
    ;;
esac

inspect_cidfile="$work_dir/inspect-container.cid"
rm -f -- "$inspect_cidfile"
inspect_container_attempted=1
inspect_create_out=""
inspect_create_rc=0
inspect_create_err="$work_dir/inspect-container-create.err"
if inspect_create_out="$(docker create --name "$inspect_container_name" --label "rbee.container.invocation=$invocation_id" --cidfile "$inspect_cidfile" --network none "$runtime_id" 2>"$inspect_create_err")"; then
  inspect_create_rc=0
else
  inspect_create_rc=$?
fi
inspect_container_stdout_id=""
inspect_container_cidfile_id=""
if [[ "$inspect_create_out" =~ ^[0-9a-f]{64}$ ]]; then
  inspect_container_stdout_id="$inspect_create_out"
fi
if [ -f "$inspect_cidfile" ] && [ ! -L "$inspect_cidfile" ]; then
  cidfile_content="$(cat -- "$inspect_cidfile" 2>/dev/null || true)"
  if [[ "$cidfile_content" =~ ^[0-9a-f]{64}$ ]]; then
    inspect_container_cidfile_id="$cidfile_content"
  fi
fi
if [ -n "$inspect_container_stdout_id" ]; then
  inspect_container_observed_id="$inspect_container_stdout_id"
elif [ -n "$inspect_container_cidfile_id" ]; then
  inspect_container_observed_id="$inspect_container_cidfile_id"
fi
if [ "$inspect_create_rc" -ne 0 ]; then
  die "failed to create disposable inventory container (exit $inspect_create_rc)"
fi
if [ -z "$inspect_container_stdout_id" ]; then
  die "inventory container creation returned missing or malformed container ID"
fi
if [ -z "$inspect_container_cidfile_id" ]; then
  die "inventory container creation missing or malformed CID file evidence"
fi
if [ "$inspect_container_stdout_id" != "$inspect_container_cidfile_id" ]; then
  die "inventory container creation CID evidence conflicts with returned ID"
fi

inspect_inventory_container_record "$inspect_container_name"
case "$INVENTORY_INSPECT_STATE" in
  absent)
    die "disposable inventory container disappeared before ownership verification"
    ;;
  present)
    ;;
  malformed)
    die "failed to inspect disposable inventory container: malformed ownership record"
    ;;
  *)
    die "failed to inspect disposable inventory container after creation"
    ;;
esac
if [ "$INVENTORY_INSPECT_IMAGE" != "$runtime_id" ]; then
  die "disposable inventory container image mismatch"
fi
if ! inventory_inspect_is_verified_own; then
  die "disposable inventory container ownership verification failed"
fi
if [ "$INVENTORY_INSPECT_ID" != "$inspect_container_stdout_id" ] || [ "$INVENTORY_INSPECT_ID" != "$inspect_container_cidfile_id" ]; then
  die "disposable inventory container ID conflicts with creation evidence"
fi
inspect_container_id="$INVENTORY_INSPECT_ID"
inspect_container_verified_own=1
inspect_container_verified_own_id="$inspect_container_id"

if ! docker export "$inspect_container_id" | tar --numeric-owner -tvf - | LC_ALL=C sort > "$output_dir/rootfs-inventory.txt"; then
  die "failed to export built image rootfs inventory"
fi
[ -s "$output_dir/rootfs-inventory.txt" ] || die "built image rootfs inventory is empty"
rootfs_container_record="$inspect_container_id"
remove_verified_inventory_container_once "$inspect_container_id"
inspect_inventory_container_record "$inspect_container_id"
if [ "$INVENTORY_INSPECT_STATE" = "absent" ] && [ "$inspect_container_remove_result" = "success" ]; then
  inspect_container_removed=1
  cleanup_container_status="removed_verified_owned_container_confirmed_absent"
  inspect_container_id=""
else
  if [ "$inspect_container_remove_result" = "success" ]; then
    die "failed to confirm disposable inventory container absence after removal"
  else
    die "failed to remove disposable inventory container"
  fi
fi

# Compute, check and re-verify every required receipt digest/count before the
# final tag or any success receipt is published. Omitted or malformed hash
# output must fail closed rather than being interpolated into a heredoc.
receipt_digest_file "image config" "$output_dir/image-config.json"
image_config_sha256="$RECEIPT_DIGEST"
receipt_digest_file "image inspect" "$output_dir/image-inspect.json"
image_inspect_sha256="$RECEIPT_DIGEST"
receipt_digest_file "image history" "$output_dir/image-history.json"
image_history_sha256="$RECEIPT_DIGEST"
receipt_digest_file "rootfs inventory" "$output_dir/rootfs-inventory.txt"
rootfs_inventory_sha256="$RECEIPT_DIGEST"
receipt_count_file "rootfs inventory" "$output_dir/rootfs-inventory.txt"
rootfs_inventory_entries="$RECEIPT_COUNT"
receipt_digest_file "build stage log" "$output_dir/build-stage.log"
build_stage_log_sha256="$RECEIPT_DIGEST"
receipt_digest_file "runtime stage log" "$output_dir/runtime-stage.log"
runtime_stage_log_sha256="$RECEIPT_DIGEST"
receipt_digest_file "build repositories" "$output_dir/build-repositories.txt"
build_repositories_sha256="$RECEIPT_DIGEST"
receipt_digest_file "runtime repositories" "$output_dir/runtime-repositories.txt"
runtime_repositories_sha256="$RECEIPT_DIGEST"
receipt_digest_file "build packages" "$output_dir/build-packages.txt"
build_packages_sha256="$RECEIPT_DIGEST"
receipt_digest_file "runtime packages" "$output_dir/runtime-packages.txt"
runtime_packages_sha256="$RECEIPT_DIGEST"
receipt_digest_file "smoke log" "$output_dir/smoke.log"
smoke_log_sha256="$RECEIPT_DIGEST"
receipt_digest_file "smoke failclosed log" "$output_dir/smoke-failclosed.log"
smoke_failclosed_log_sha256="$RECEIPT_DIGEST"
receipt_digest_file "smoke config failclosed log" "$output_dir/smoke-config-failclosed.log"
smoke_config_failclosed_log_sha256="$RECEIPT_DIGEST"
receipt_digest_file "smoke profile failclosed log" "$output_dir/smoke-profile-failclosed.log"
smoke_profile_failclosed_log_sha256="$RECEIPT_DIGEST"
receipt_digest_file "package lock" "$lock_file"
include_package_lock_sha256="$RECEIPT_DIGEST"

# Re-verify hashes/counts immediately before receipt generation so a vanished
# or changed evidence file cannot be covered by a stale computed digest.
verify_receipt_digest_file "source manifest" "$source_manifest" "$source_manifest_sha"
verify_receipt_manifest_count_file "source manifest" "$source_manifest" "$source_file_count"
verify_receipt_digest_file "context manifest" "$context_manifest" "$context_manifest_sha"
verify_receipt_manifest_count_file "context manifest" "$context_manifest" "$context_file_count"
verify_receipt_digest_file "image config" "$output_dir/image-config.json" "$image_config_sha256"
verify_receipt_digest_file "image inspect" "$output_dir/image-inspect.json" "$image_inspect_sha256"
verify_receipt_digest_file "image history" "$output_dir/image-history.json" "$image_history_sha256"
verify_receipt_digest_file "rootfs inventory" "$output_dir/rootfs-inventory.txt" "$rootfs_inventory_sha256"
verify_receipt_count_file "rootfs inventory" "$output_dir/rootfs-inventory.txt" "$rootfs_inventory_entries"
verify_receipt_digest_file "build stage log" "$output_dir/build-stage.log" "$build_stage_log_sha256"
verify_receipt_digest_file "runtime stage log" "$output_dir/runtime-stage.log" "$runtime_stage_log_sha256"
verify_receipt_digest_file "build repositories" "$output_dir/build-repositories.txt" "$build_repositories_sha256"
verify_receipt_digest_file "runtime repositories" "$output_dir/runtime-repositories.txt" "$runtime_repositories_sha256"
verify_receipt_digest_file "build packages" "$output_dir/build-packages.txt" "$build_packages_sha256"
verify_receipt_digest_file "runtime packages" "$output_dir/runtime-packages.txt" "$runtime_packages_sha256"
verify_receipt_digest_file "smoke log" "$output_dir/smoke.log" "$smoke_log_sha256"
verify_receipt_digest_file "smoke failclosed log" "$output_dir/smoke-failclosed.log" "$smoke_failclosed_log_sha256"
verify_receipt_digest_file "smoke config failclosed log" "$output_dir/smoke-config-failclosed.log" "$smoke_config_failclosed_log_sha256"
verify_receipt_digest_file "smoke profile failclosed log" "$output_dir/smoke-profile-failclosed.log" "$smoke_profile_failclosed_log_sha256"
verify_receipt_digest_file "package lock" "$lock_file" "$include_package_lock_sha256"

# This receipt uses only checked, validated variables; no command substitution
# or unchecked producer output is evaluated inside the heredoc.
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
published_tag_id=$runtime_id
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
smoke_image_id_after=$runtime_id
image_config_sha256=$image_config_sha256
image_inspect_sha256=$image_inspect_sha256
image_history_sha256=$image_history_sha256
rootfs_inventory_scope=merged_image_filesystem_tar_inventory_not_security_scan
rootfs_inventory_source_image_id=$runtime_id
rootfs_inventory_container_id=$rootfs_container_record
rootfs_inventory_container_removed=true
rootfs_inventory_sha256=$rootfs_inventory_sha256
rootfs_inventory_entries=$rootfs_inventory_entries
build_stage_log_sha256=$build_stage_log_sha256
runtime_stage_log_sha256=$runtime_stage_log_sha256
build_repositories_sha256=$build_repositories_sha256
runtime_repositories_sha256=$runtime_repositories_sha256
build_packages_sha256=$build_packages_sha256
runtime_packages_sha256=$runtime_packages_sha256
smoke_log_sha256=$smoke_log_sha256
smoke_failclosed_log_sha256=$smoke_failclosed_log_sha256
smoke_config_failclosed_log_sha256=$smoke_config_failclosed_log_sha256
smoke_profile_failclosed_log_sha256=$smoke_profile_failclosed_log_sha256
include_package_lock_sha256=$include_package_lock_sha256
EOF
validate_container_receipt_file "$manifest_tmp"

check_tag_absent " during pre-publication check"
# Record the side-effecting publication attempt before invoking docker tag so
# cleanup reconciles a tag mutation even when the CLI reports an error.
tag_publish_attempted=1
if ! docker tag "$runtime_id" "$image_tag"; then
  die "failed to publish image tag $image_tag"
fi
published_id="$(docker image inspect --format '{{.Id}}' "$image_tag")" || die "failed to inspect published image tag"
validate_image_id "$published_id" "published tag inspection"
[ "$published_id" = "$runtime_id" ] || die "published image tag resolves to an unexpected image ID"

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
