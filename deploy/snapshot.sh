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
    /*|*/|*//*|.|..|./*|*/.) return 1 ;;
  esac
  [[ "$path" =~ ^[A-Za-z0-9._/-]+$ ]] || return 1
  case "/$path/" in
    *"/./"*|*"/../"*|*"/.git/"*) return 1 ;;
  esac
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
    .github/workflows/go.yml|.github/workflows/codeql.yml) return 0 ;;
    configs/*|cmd/*|internal/*|pkg/*|deploy/*|docs/*|integration/*|integration_tests/*) return 0 ;;
    *) return 1 ;;
  esac
}

# snapshot_git_object runs Git against one explicit object database with a
# scrubbed environment and disabled replace refs, attributes, filters and
# hooks. A non-empty second argument attaches the caller worktree for the few
# worktree-cleanliness queries only; canonical materialisation never uses it.
snapshot_git_object() {
  local git_dir="$1" work_tree="$2"
  shift 2
  if [ -n "$work_tree" ]; then
    env -i \
      PATH="${PATH:-/usr/bin:/bin}" \
      LC_ALL=C \
      TZ=UTC \
      HOME=/nonexistent \
      GIT_DIR="$git_dir" \
      GIT_WORK_TREE="$work_tree" \
      GIT_CONFIG_NOSYSTEM=1 \
      GIT_CONFIG_GLOBAL=/dev/null \
      GIT_CONFIG_SYSTEM=/dev/null \
      GIT_ATTR_NOSYSTEM=1 \
      GIT_NO_REPLACE_OBJECTS=1 \
      GIT_TERMINAL_PROMPT=0 \
      GIT_OPTIONAL_LOCKS=0 \
      git --no-replace-objects \
        -c core.attributesFile=/dev/null \
        -c core.autocrlf=false \
        -c core.safecrlf=false \
        -c core.fsmonitor=false \
        -c core.hooksPath=/dev/null \
        -c core.quotePath=false \
        -c core.pager=cat \
        "$@"
  else
    env -i \
      PATH="${PATH:-/usr/bin:/bin}" \
      LC_ALL=C \
      TZ=UTC \
      HOME=/nonexistent \
      GIT_DIR="$git_dir" \
      GIT_CONFIG_NOSYSTEM=1 \
      GIT_CONFIG_GLOBAL=/dev/null \
      GIT_CONFIG_SYSTEM=/dev/null \
      GIT_ATTR_NOSYSTEM=1 \
      GIT_NO_REPLACE_OBJECTS=1 \
      GIT_TERMINAL_PROMPT=0 \
      GIT_OPTIONAL_LOCKS=0 \
      git --no-replace-objects \
        -c core.attributesFile=/dev/null \
        -c core.autocrlf=false \
        -c core.safecrlf=false \
        -c core.fsmonitor=false \
        -c core.hooksPath=/dev/null \
        -c core.quotePath=false \
        -c core.pager=cat \
        "$@"
  fi
}

snapshot_is_oid() {
  local oid="$1" oid_len="$2"
  [ "${#oid}" -eq "$oid_len" ] && [[ "$oid" =~ ^[0-9a-f]+$ ]]
}

snapshot_is_zero_oid() {
  local oid="$1" oid_len="$2"
  snapshot_is_oid "$oid" "$oid_len" && [[ "$oid" =~ ^0+$ ]]
}

snapshot_list_files() {
  local root="$1"
  local out="$2"
  local raw="$out.raw"
  if ! find "$root" -mindepth 1 -type f -printf '%P\0' > "$raw"; then
    rm -f -- "$raw" "$out"
    snapshot_die "failed to list source snapshot files"
  fi
  if ! LC_ALL=C sort -z -- "$raw" > "$out"; then
    rm -f -- "$raw" "$out"
    snapshot_die "failed to sort source snapshot file list"
  fi
  rm -f -- "$raw"
}

snapshot_validate_tree() {
  local root="$1"
  [ -d "$root" ] || snapshot_die "source snapshot directory is missing"
  local bad
  if ! bad="$(find "$root" -mindepth 1 \( -type l -o \( ! -type f -a ! -type d \) \) -print -quit)"; then
    snapshot_die "failed to inspect source snapshot entries"
  fi
  [ -z "$bad" ] || snapshot_die "unsupported symlink or special file in source snapshot"
  local tmpdir list rel
  tmpdir="$(mktemp -d "${TMPDIR:-/tmp}/rbee-snapshot-tree.XXXXXX")" || snapshot_die "failed to create snapshot check directory"
  list="$tmpdir/files"
  if ! snapshot_list_files "$root" "$list"; then
    rm -rf -- "$tmpdir"
    snapshot_die "failed to enumerate source snapshot files"
  fi
  while IFS= read -r -d '' rel; do
    snapshot_valid_relpath "$rel" || snapshot_die "unsafe path in source snapshot"
    snapshot_reject_sensitive_name "$rel"
  done < "$list"
  rm -rf -- "$tmpdir"
  local required
  for required in autobuild.sh go.mod go.sum LICENSE README.md configs/rbee.example.json cmd/rbee cmd/rbee-deploy internal pkg docs deploy; do
    [ -e "$root/$required" ] || snapshot_die "required source path missing: $required"
  done
}

snapshot_write_manifest() {
  local root="$1" manifest="$2"
  local tmpdir list rel full mode hash info
  tmpdir="$(mktemp -d "${TMPDIR:-/tmp}/rbee-snapshot-manifest.XXXXXX")" || snapshot_die "failed to create manifest directory"
  list="$tmpdir/files"
  if ! snapshot_list_files "$root" "$list"; then
    rm -rf -- "$tmpdir"
    snapshot_die "failed to enumerate snapshot files"
  fi
  {
    echo "# rbee-tree-manifest-v1 mode sha256 path"
    while IFS= read -r -d '' rel; do
      snapshot_valid_relpath "$rel" || snapshot_die "unsafe path in manifest"
      snapshot_reject_sensitive_name "$rel"
      full="$root/$rel"
      if ! info="$(stat -c '%a' -- "$full")"; then
        snapshot_die "failed to stat snapshot file: $rel"
      fi
      mode="$info"
      case "$mode" in
        644|755) ;;
        *) snapshot_die "unsupported source file mode $mode for $rel" ;;
      esac
      if ! hash="$(sha256sum -- "$full")"; then
        snapshot_die "failed to hash snapshot file: $rel"
      fi
      hash="${hash%% *}"
      printf '%s %s %s\n' "$mode" "$hash" "$rel"
    done < "$list"
  } > "$manifest"
  rm -rf -- "$tmpdir"
}

snapshot_copy_context() {
  local snapshot="$1" context="$2" manifest="$3"
  snapshot_validate_tree "$snapshot"
  mkdir -m 700 -- "$context"
  local tmpdir list rel dest
  tmpdir="$(mktemp -d "${TMPDIR:-/tmp}/rbee-snapshot-context.XXXXXX")" || snapshot_die "failed to create context directory"
  list="$tmpdir/files"
  if ! snapshot_list_files "$snapshot" "$list"; then
    rm -rf -- "$tmpdir"
    snapshot_die "failed to enumerate snapshot for context"
  fi
  while IFS= read -r -d '' rel; do
    case "$rel" in
      go.mod|go.sum|LICENSE|README.md|autobuild.sh|cmd/*|internal/*|pkg/*|configs/*|deploy/*|docs/*) ;;
      *) continue ;;
    esac
    snapshot_valid_relpath "$rel" || snapshot_die "unsafe context path"
    snapshot_reject_sensitive_name "$rel"
    dest="$context/$rel"
    ( umask 022; mkdir -p -- "$(dirname -- "$dest")" ) || snapshot_die "failed to create context directory"
    cp --preserve=mode -- "$snapshot/$rel" "$dest" || snapshot_die "failed to copy context file"
  done < "$list"
  rm -rf -- "$tmpdir"
  snapshot_validate_tree "$context"
  snapshot_write_manifest "$context" "$manifest"
}

# snapshot_materialize_tree materialises exact raw blob bytes and modes from a
# canonical Git tree, then proves those files match the tree inventory by exact
# path/content/mode manifest equality. Git archive, attributes, filters and
# export-subst are never used.
snapshot_materialize_tree() {
  local git_dir="$1" treeish="$2" dest="$3" inventory="$4" expected_manifest="$5" scratch="$6"
  [ ! -e "$dest" ] || snapshot_die "snapshot destination already exists"
  mkdir -m 700 -- "$dest"
  local raw="$scratch/tree.raw" blob="$scratch/blob.tmp"
  local expected_body="$scratch/expected-manifest.body"
  local actual_manifest="$scratch/actual-manifest.txt"
  if ! snapshot_git_object "$git_dir" "" ls-tree -r -z "$treeish" > "$raw"; then
    snapshot_die "failed to enumerate canonical Git tree"
  fi
  printf '# rbee-tree-manifest-v1 mode sha256 path\n' > "$expected_manifest"
  : > "$expected_body"
  : > "$inventory"
  local -A seen=()
  local rec meta path mode type oid file_mode hash dest_path count=0
  while IFS= read -r -d '' rec; do
    [ -n "$rec" ] || snapshot_die "malformed canonical Git tree entry"
    meta="${rec%%$'\t'*}"
    [ "$meta" != "$rec" ] || snapshot_die "malformed canonical Git tree entry"
    path="${rec#*$'\t'}"
    IFS=' ' read -r mode type oid <<< "$meta"
    case "$mode:$type" in
      100644:blob|100755:blob) ;;
      *) snapshot_die "unsupported Git tree entry ($mode $type)" ;;
    esac
    snapshot_is_oid "$oid" "$RBEE_SNAPSHOT_OID_LEN" || snapshot_die "malformed object ID in canonical Git tree"
    snapshot_valid_relpath "$path" || snapshot_die "unsafe path in canonical Git tree"
    snapshot_reject_sensitive_name "$path"
    [ -z "${seen[$path]+x}" ] || snapshot_die "duplicate path in canonical Git tree"
    seen["$path"]=1
    if ! snapshot_git_object "$git_dir" "" cat-file blob "$oid" > "$blob"; then
      snapshot_die "failed to read canonical blob for $path"
    fi
    if ! hash="$(sha256sum -- "$blob")"; then
      snapshot_die "failed to hash canonical blob for $path"
    fi
    hash="${hash%% *}"
    file_mode="${mode#100}"
    dest_path="$dest/$path"
    ( umask 022; mkdir -p -- "$(dirname -- "$dest_path")" ) || snapshot_die "failed to create snapshot directory for $path"
    cp -- "$blob" "$dest_path" || snapshot_die "failed to materialize canonical file: $path"
    chmod "$file_mode" -- "$dest_path" || snapshot_die "failed to set canonical mode: $path"
    printf '%s %s %s\n' "$file_mode" "$hash" "$path" >> "$expected_body"
    printf '%s\t%s\t%s\n' "$mode" "$oid" "$path" >> "$inventory"
    count=$((count + 1))
  done < "$raw"
  rm -f -- "$blob"
  [ "$count" -gt 0 ] || snapshot_die "canonical Git tree is empty"
  if ! LC_ALL=C sort -k3,3 -- "$expected_body" >> "$expected_manifest"; then
    snapshot_die "failed to sort expected canonical tree manifest"
  fi
  snapshot_validate_tree "$dest"
  snapshot_write_manifest "$dest" "$actual_manifest"
  if ! cmp -s -- "$expected_manifest" "$actual_manifest"; then
    snapshot_die "materialized snapshot does not match canonical Git tree entries"
  fi
}

snapshot_inventory_mode() {
  local inventory="$1" path="$2"
  awk -F '\t' -v p="$path" '$3 == p { print $1; exit }' "$inventory"
}

snapshot_inventory_oid() {
  local inventory="$1" path="$2"
  awk -F '\t' -v p="$path" '$3 == p { print $2; exit }' "$inventory"
}

snapshot_validate_patch_path() {
  local path="$1"
  snapshot_valid_relpath "$path" || snapshot_die "unsafe path in candidate patch"
  snapshot_reject_sensitive_name "$path"
  snapshot_allowed_patch_path "$path" || snapshot_die "candidate patch path is outside permitted source roots: $path"
}

# snapshot_parse_patch extracts and cross-checks unified-diff metadata without
# executing anything from the patch. It rejects binary patches, unsupported
# modes, path traversal, malformed full-index lines and inconsistent rename or
# copy headers. Output columns: kind, old_path, new_path, old_oid, new_oid,
# resulting_mode.
snapshot_parse_patch() {
  local patch="$1" out="$2" oid_len="$3"
  if ! awk -v oid_len="$oid_len" '
    function fail(msg) { print "snapshot: " msg > "/dev/stderr"; exit 1 }
    function ishex(s) { return s ~ /^[0-9a-f]+$/ }
    function iszero(s,   i, c) {
      if (length(s) != oid_len || !ishex(s)) return 0
      for (i = 1; i <= length(s); i++) {
        c = substr(s, i, 1)
        if (c != "0") return 0
      }
      return 1
    }
    function checkpath(p, where) {
      if (p == "" || p ~ /^\// || p !~ /^[A-Za-z0-9._\/-]+$/)
        fail("unsupported path in candidate patch (" where ")")
      if (p ~ /(^|\/)\.\.(\/|$)/ || p ~ /(^|\/)\.(\/|$)/ || p ~ /(^|\/)\.git(\/|$)/)
        fail("unsafe path in candidate patch (" where ")")
    }
    function checkoid(o, where) {
      if (length(o) != oid_len || !ishex(o))
        fail("candidate patch index line must use full object IDs (" where ")")
    }
    function checkmode(m, where) {
      if (m != "100644" && m != "100755")
        fail("unsupported symlink or special file mode in candidate patch (" where ")")
    }
    function resetsec() {
      insec = 0
      in_hunk = 0
      hdr_old = ""; hdr_new = ""
      minus = ""; plus = ""
      ren_from = ""; ren_to = ""
      copy_from = ""; copy_to = ""
      idx_old = ""; idx_new = ""; idx_set = 0
      new_mode = "-"
      newfile = 0; deleted = 0
    }
    function emitsec(   oldp, newp, kind, oldoid, newoid) {
      if (!insec) return
      if (hdr_old == "" || hdr_new == "") fail("malformed candidate patch header")
      checkpath(hdr_old, "diff")
      checkpath(hdr_new, "diff")
      oldoid = idx_set ? idx_old : "-"
      newoid = idx_set ? idx_new : "-"
      if (ren_from != "" || ren_to != "") {
        if (ren_from == "" || ren_to == "" || copy_from != "" || copy_to != "")
          fail("inconsistent rename headers in candidate patch")
        checkpath(ren_from, "rename")
        checkpath(ren_to, "rename")
        if (hdr_old != ren_from || hdr_new != ren_to)
          fail("rename header/path mismatch in candidate patch")
        if (minus != "" && minus != ren_from) fail("rename source path mismatch")
        if (plus != "" && plus != ren_to) fail("rename target path mismatch")
        if (newfile || deleted) fail("rename with new/deleted file mode")
        if (ren_from == ren_to) fail("rename to identical path")
        kind = "rename"; oldp = ren_from; newp = ren_to
        if (idx_set && (iszero(oldoid) || iszero(newoid)))
          fail("rename index line has zero object ID")
      } else if (copy_from != "" || copy_to != "") {
        if (copy_from == "" || copy_to == "" || ren_from != "" || ren_to != "")
          fail("inconsistent copy headers in candidate patch")
        checkpath(copy_from, "copy")
        checkpath(copy_to, "copy")
        if (hdr_old != copy_from || hdr_new != copy_to)
          fail("copy header/path mismatch in candidate patch")
        if (minus != "" && minus != copy_from) fail("copy source path mismatch")
        if (plus != "" && plus != copy_to) fail("copy target path mismatch")
        if (newfile || deleted) fail("copy with new/deleted file mode")
        if (copy_from == copy_to) fail("copy to identical path")
        kind = "copy"; oldp = copy_from; newp = copy_to
        if (idx_set && (iszero(oldoid) || iszero(newoid)))
          fail("copy index line has zero object ID")
      } else {
        if (hdr_old != hdr_new) fail("patch header paths differ without rename/copy metadata")
        if (minus == "/dev/null") newfile = 1
        if (plus == "/dev/null") deleted = 1
        if (minus != "" && minus != "/dev/null" && minus != hdr_old) fail("old path header mismatch")
        if (plus != "" && plus != "/dev/null" && plus != hdr_new) fail("new path header mismatch")
        if (newfile && deleted) fail("patch section is both new and deleted")
        oldp = hdr_old; newp = hdr_new
        if (newfile) kind = "new"
        else if (deleted) kind = "delete"
        else kind = "modify"
        if (idx_set) {
          if (newfile && !iszero(oldoid)) fail("new file preimage object ID is not zero")
          if (!newfile && iszero(oldoid)) fail("existing file preimage object ID is zero")
          if (deleted && !iszero(newoid)) fail("deleted file postimage object ID is not zero")
          if (!deleted && iszero(newoid)) fail("existing file postimage object ID is zero")
        }
        if (newfile && new_mode == "-") fail("new file mode missing")
        if (deleted && new_mode != "-") fail("deleted file has resulting mode")
      }
      printf "%s\t%s\t%s\t%s\t%s\t%s\n", kind, oldp, newp, oldoid, newoid, new_mode
      insec = 0
      in_hunk = 0
    }
    BEGIN { insec = 0; in_hunk = 0 }
    {
      if ($0 ~ /^diff --git /) {
        if (insec) emitsec()
        if (substr($0, 1, 13) != "diff --git a/") fail("unsupported diff header")
        rest = substr($0, 14)
        idx = index(rest, " b/")
        if (idx == 0) fail("malformed diff header")
        first = substr(rest, 1, idx - 1)
        second = substr(rest, idx + 3)
        resetsec()
        hdr_old = first; hdr_new = second
        checkpath(hdr_old, "diff"); checkpath(hdr_new, "diff")
        insec = 1
        next
      }
      if (!insec) {
        if ($0 != "") fail("unexpected content outside candidate patch sections")
        next
      }
      if (in_hunk) next
      if ($0 ~ /^GIT binary patch$/ || $0 ~ /^Binary files /)
        fail("candidate patch contains binary changes")
      if ($0 ~ /^@@ /) { in_hunk = 1; next }
      if ($0 ~ /^new file mode /) {
        m = $4; checkmode(m, "new file mode")
        if (new_mode != "-" && new_mode != m) fail("conflicting new file mode")
        new_mode = m; newfile = 1; next
      }
      if ($0 ~ /^deleted file mode /) {
        checkmode($4, "deleted file mode"); deleted = 1; next
      }
      if ($0 ~ /^old mode /) { checkmode($3, "old mode"); next }
      if ($0 ~ /^new mode /) {
        checkmode($3, "new mode")
        if (new_mode != "-" && new_mode != $3) fail("conflicting new mode")
        new_mode = $3; next
      }
      if ($0 ~ /^index /) {
        if (idx_set) fail("duplicate index line in candidate patch")
        rest = substr($0, 7)
        n = split(rest, parts, " ")
        if (n < 1 || n > 2) fail("malformed index line in candidate patch")
        tok = parts[1]
        pos = index(tok, "..")
        if (pos == 0) fail("malformed index line in candidate patch")
        o = substr(tok, 1, pos - 1)
        nn = substr(tok, pos + 2)
        checkoid(o, "index old"); checkoid(nn, "index new")
        if (n == 2) {
          checkmode(parts[2], "index mode")
          if (new_mode == "-") new_mode = parts[2]
          else if (new_mode != parts[2]) fail("conflicting index mode")
        }
        idx_old = o; idx_new = nn; idx_set = 1; next
      }
      if ($0 ~ /^rename from /) {
        ren_from = substr($0, 13); checkpath(ren_from, "rename from"); next
      }
      if ($0 ~ /^rename to /) {
        ren_to = substr($0, 11); checkpath(ren_to, "rename to"); next
      }
      if ($0 ~ /^copy from /) {
        copy_from = substr($0, 11); checkpath(copy_from, "copy from"); next
      }
      if ($0 ~ /^copy to /) {
        copy_to = substr($0, 9); checkpath(copy_to, "copy to"); next
      }
      if ($0 ~ /^--- /) {
        v = substr($0, 5)
        if (v == "/dev/null") minus = "/dev/null"
        else {
          if (substr(v, 1, 2) != "a/") fail("unsupported old path header")
          minus = substr(v, 3); checkpath(minus, "---")
        }
        next
      }
      if ($0 ~ /^\+\+\+ /) {
        v = substr($0, 5)
        if (v == "/dev/null") plus = "/dev/null"
        else {
          if (substr(v, 1, 2) != "b/") fail("unsupported new path header")
          plus = substr(v, 3); checkpath(plus, "+++")
        }
        next
      }
      next
    }
    END { if (insec) emitsec() }
  ' "$patch" > "$out"; then
    return 1
  fi
}

snapshot_check_patch_records() {
  local parsed="$1" base_inventory="$2" oid_len="$3" expected_paths="$4"
  local kind old_path new_path old_oid new_oid new_mode
  local base_oid base_new_oid
  : > "$expected_paths"
  [ -s "$parsed" ] || snapshot_die "candidate patch does not change any permitted source file"
  while IFS=$'\t' read -r kind old_path new_path old_oid new_oid new_mode; do
    [ -n "$kind" ] || snapshot_die "malformed candidate patch record"
    case "$kind" in
      new|modify|delete)
        [ "$old_path" = "$new_path" ] || snapshot_die "inconsistent candidate patch path pair"
        snapshot_validate_patch_path "$old_path"
        base_oid="$(snapshot_inventory_oid "$base_inventory" "$old_path")" || snapshot_die "failed to inspect canonical base inventory"
        ;;
      rename|copy)
        snapshot_validate_patch_path "$old_path"
        snapshot_validate_patch_path "$new_path"
        base_oid="$(snapshot_inventory_oid "$base_inventory" "$old_path")" || snapshot_die "failed to inspect canonical base inventory"
        base_new_oid="$(snapshot_inventory_oid "$base_inventory" "$new_path")" || snapshot_die "failed to inspect canonical base inventory"
        [ -z "$base_new_oid" ] || snapshot_die "candidate patch target already exists in canonical base: $new_path"
        ;;
      *) snapshot_die "unsupported candidate patch record kind: $kind" ;;
    esac

    case "$kind" in
      new)
        [ -z "$base_oid" ] || snapshot_die "candidate patch adds a path already present in canonical base"
        if [ "$old_oid" != "-" ]; then
          snapshot_is_zero_oid "$old_oid" "$oid_len" || snapshot_die "candidate patch preimage mismatch for new file: $old_path"
        fi
        printf '%s\n' "$new_path" >> "$expected_paths"
        ;;
      delete)
        [ -n "$base_oid" ] || snapshot_die "candidate patch deletes a path absent from canonical base: $old_path"
        if [ "$old_oid" != "-" ] && [ "$old_oid" != "$base_oid" ]; then
          snapshot_die "candidate patch preimage mismatch for deleted file: $old_path"
        fi
        if [ "$new_oid" != "-" ]; then
          snapshot_is_zero_oid "$new_oid" "$oid_len" || snapshot_die "candidate patch postimage mismatch for deleted file: $old_path"
        fi
        printf '%s\n' "$old_path" >> "$expected_paths"
        ;;
      modify)
        [ -n "$base_oid" ] || snapshot_die "candidate patch modifies a path absent from canonical base: $old_path"
        if [ "$old_oid" != "-" ] && [ "$old_oid" != "$base_oid" ]; then
          snapshot_die "candidate patch preimage mismatch for modified file: $old_path"
        fi
        if [ "$new_oid" != "-" ] && snapshot_is_zero_oid "$new_oid" "$oid_len"; then
          snapshot_die "candidate patch postimage mismatch for modified file: $old_path"
        fi
        printf '%s\n' "$old_path" >> "$expected_paths"
        ;;
      rename)
        [ -n "$base_oid" ] || snapshot_die "candidate patch renames a path absent from canonical base: $old_path"
        if [ "$old_oid" != "-" ] && [ "$old_oid" != "$base_oid" ]; then
          snapshot_die "candidate patch preimage mismatch for renamed file: $old_path"
        fi
        if [ "$new_oid" != "-" ] && snapshot_is_zero_oid "$new_oid" "$oid_len"; then
          snapshot_die "candidate patch postimage mismatch for renamed file: $new_path"
        fi
        printf '%s\n%s\n' "$old_path" "$new_path" >> "$expected_paths"
        ;;
      copy)
        [ -n "$base_oid" ] || snapshot_die "candidate patch copies a path absent from canonical base: $old_path"
        if [ "$old_oid" != "-" ] && [ "$old_oid" != "$base_oid" ]; then
          snapshot_die "candidate patch preimage mismatch for copied file: $old_path"
        fi
        if [ "$new_oid" != "-" ] && snapshot_is_zero_oid "$new_oid" "$oid_len"; then
          snapshot_die "candidate patch postimage mismatch for copied file: $new_path"
        fi
        printf '%s\n' "$new_path" >> "$expected_paths"
        ;;
    esac
  done < "$parsed"
}

snapshot_check_candidate_diff() {
  local raw="$1" actual_paths="$2" oid_len="$3" scratch="$4"
  local meta path old_mode new_mode old_oid new_oid status
  : > "$actual_paths"
  while IFS= read -r -d '' meta && IFS= read -r -d '' path; do
    [ "${meta#:}" != "$meta" ] || snapshot_die "malformed candidate diff metadata"
    IFS=' ' read -r old_mode new_mode old_oid new_oid status <<< "${meta#:}"
    case "$status" in
      A)
        [ "$old_mode" = "000000" ] || snapshot_die "inconsistent added-file preimage mode"
        snapshot_is_zero_oid "$old_oid" "$oid_len" || snapshot_die "inconsistent added-file preimage object ID"
        case "$new_mode" in 100644|100755) ;; *) snapshot_die "unsupported added-file mode: $new_mode" ;; esac
        ;;
      D)
        case "$old_mode" in 100644|100755) ;; *) snapshot_die "unsupported deleted-file mode: $old_mode" ;; esac
        [ "$new_mode" = "000000" ] || snapshot_die "inconsistent deleted-file postimage mode"
        snapshot_is_zero_oid "$new_oid" "$oid_len" || snapshot_die "inconsistent deleted-file postimage object ID"
        ;;
      M)
        case "$old_mode" in 100644|100755) ;; *) snapshot_die "unsupported candidate preimage mode: $old_mode" ;; esac
        case "$new_mode" in 100644|100755) ;; *) snapshot_die "unsupported symlink or special file in candidate tree: $path" ;; esac
        snapshot_is_oid "$old_oid" "$oid_len" || snapshot_die "inconsistent modified-file preimage object ID"
        snapshot_is_oid "$new_oid" "$oid_len" || snapshot_die "inconsistent modified-file postimage object ID"
        ;;
      *)
        snapshot_die "unsupported candidate tree change type: $status"
        ;;
    esac
    snapshot_valid_relpath "$path" || snapshot_die "unsafe path in candidate tree diff"
    snapshot_reject_sensitive_name "$path"
    snapshot_allowed_patch_path "$path" || snapshot_die "candidate tree change is outside permitted source roots: $path"
    printf '%s\n' "$path" >> "$actual_paths"
  done < "$raw"
  rm -f -- "$scratch/candidate-diff.raw"
}

snapshot_check_patch_postimage() {
  local parsed="$1" candidate_inventory="$2" oid_len="$3"
  local kind old_path new_path old_oid new_oid new_mode
  local cand_oid cand_mode cand_old_oid
  while IFS=$'\t' read -r kind old_path new_path old_oid new_oid new_mode; do
    case "$kind" in
      new|modify)
        cand_oid="$(snapshot_inventory_oid "$candidate_inventory" "$new_path")" || snapshot_die "failed to inspect candidate tree inventory"
        cand_mode="$(snapshot_inventory_mode "$candidate_inventory" "$new_path")" || snapshot_die "failed to inspect candidate tree inventory"
        [ -n "$cand_oid" ] || snapshot_die "candidate patch result is missing path: $new_path"
        if [ "$new_oid" != "-" ] && [ "$new_oid" != "$cand_oid" ]; then
          snapshot_die "candidate patch postimage mismatch for file: $new_path"
        fi
        if [ "$new_mode" != "-" ] && [ "$new_mode" != "$cand_mode" ]; then
          snapshot_die "candidate patch mode mismatch for file: $new_path"
        fi
        ;;
      delete)
        cand_oid="$(snapshot_inventory_oid "$candidate_inventory" "$old_path")" || snapshot_die "failed to inspect candidate tree inventory"
        [ -z "$cand_oid" ] || snapshot_die "candidate patch deletion did not remove path: $old_path"
        if [ "$new_oid" != "-" ]; then
          snapshot_is_zero_oid "$new_oid" "$oid_len" || snapshot_die "candidate patch deletion postimage mismatch: $old_path"
        fi
        ;;
      rename)
        cand_old_oid="$(snapshot_inventory_oid "$candidate_inventory" "$old_path")" || snapshot_die "failed to inspect candidate tree inventory"
        [ -z "$cand_old_oid" ] || snapshot_die "candidate rename retained source path: $old_path"
        cand_oid="$(snapshot_inventory_oid "$candidate_inventory" "$new_path")" || snapshot_die "failed to inspect candidate tree inventory"
        cand_mode="$(snapshot_inventory_mode "$candidate_inventory" "$new_path")" || snapshot_die "failed to inspect candidate tree inventory"
        [ -n "$cand_oid" ] || snapshot_die "candidate rename result is missing path: $new_path"
        if [ "$new_oid" != "-" ] && [ "$new_oid" != "$cand_oid" ]; then
          snapshot_die "candidate patch postimage mismatch for renamed file: $new_path"
        fi
        if [ "$new_mode" != "-" ] && [ "$new_mode" != "$cand_mode" ]; then
          snapshot_die "candidate patch mode mismatch for renamed file: $new_path"
        fi
        ;;
      copy)
        cand_old_oid="$(snapshot_inventory_oid "$candidate_inventory" "$old_path")" || snapshot_die "failed to inspect candidate tree inventory"
        [ -n "$cand_old_oid" ] || snapshot_die "candidate copy removed source path: $old_path"
        cand_oid="$(snapshot_inventory_oid "$candidate_inventory" "$new_path")" || snapshot_die "failed to inspect candidate tree inventory"
        cand_mode="$(snapshot_inventory_mode "$candidate_inventory" "$new_path")" || snapshot_die "failed to inspect candidate tree inventory"
        [ -n "$cand_oid" ] || snapshot_die "candidate copy result is missing path: $new_path"
        if [ "$new_oid" != "-" ] && [ "$new_oid" != "$cand_oid" ]; then
          snapshot_die "candidate patch postimage mismatch for copied file: $new_path"
        fi
        if [ "$new_mode" != "-" ] && [ "$new_mode" != "$cand_mode" ]; then
          snapshot_die "candidate patch mode mismatch for copied file: $new_path"
        fi
        ;;
    esac
  done < "$parsed"
}

snapshot_check_clean_worktree() {
  local repo_root="$1" repo_git_dir="$2" expected_rev="$3" base_dir="$4" base_inventory="$5" scratch="$6"
  local clean_msg="release build requires a clean worktree (staged, unstaged or untracked changes present)"
  local staged_rc=0
  snapshot_git_object "$repo_git_dir" "$repo_root" diff-index --cached --quiet "$expected_rev" -- >/dev/null 2>&1 || staged_rc=$?
  if [ "$staged_rc" -eq 1 ]; then
    snapshot_die "$clean_msg"
  fi
  if [ "$staged_rc" -ne 0 ]; then
    snapshot_die "failed to inspect staged worktree state"
  fi
  if ! snapshot_git_object "$repo_git_dir" "$repo_root" ls-files --others --exclude-standard -z > "$scratch/untracked.raw"; then
    snapshot_die "failed to inspect untracked worktree files"
  fi
  if [ -s "$scratch/untracked.raw" ]; then
    snapshot_die "$clean_msg"
  fi
  local mode oid path full
  while IFS=$'\t' read -r mode oid path; do
    [ -n "$path" ] || continue
    full="$repo_root/$path"
    if [ -L "$full" ] || [ ! -f "$full" ]; then
      snapshot_die "$clean_msg"
    fi
    if ! cmp -s -- "$full" "$base_dir/$path"; then
      snapshot_die "$clean_msg"
    fi
    case "$mode" in
      100755) [ -x "$full" ] || snapshot_die "$clean_msg" ;;
      100644) [ ! -x "$full" ] || snapshot_die "$clean_msg" ;;
      *) snapshot_die "unsupported canonical tree mode" ;;
    esac
  done < "$base_inventory"
}

snapshot_prepare() {
  local repo_root="$1" expected_rev="$2" patch_file="$3" work_dir="$4"
  repo_root="$(cd "$repo_root" && pwd)" || snapshot_die "source tree path is not accessible"
  local repo_git_dir="$repo_root/.git"
  [ -d "$repo_git_dir" ] || snapshot_die "source tree must be a Git checkout"
  [[ "$expected_rev" =~ ^[0-9a-f]{40}$ || "$expected_rev" =~ ^[0-9a-f]{64}$ ]] || snapshot_die "--expected-rev must be a full lowercase commit SHA"
  local oid_len="${#expected_rev}"
  local resolved
  if ! resolved="$(snapshot_git_object "$repo_git_dir" "" rev-parse --verify "${expected_rev}^{commit}" 2>/dev/null)"; then
    snapshot_die "expected revision is not a commit: $expected_rev"
  fi
  [ "$resolved" = "$expected_rev" ] || snapshot_die "expected revision does not resolve exactly: $expected_rev"
  local head_rev
  if ! head_rev="$(snapshot_git_object "$repo_git_dir" "" rev-parse --verify HEAD 2>/dev/null)"; then
    snapshot_die "source checkout HEAD is not readable"
  fi
  [ "$head_rev" = "$expected_rev" ] || snapshot_die "HEAD $head_rev does not match --expected-rev $expected_rev"

  local source_objects="$repo_git_dir/objects"
  [ -d "$source_objects" ] || snapshot_die "source Git object store is missing"
  local scratch="$work_dir/scratch"
  [ ! -e "$scratch" ] || snapshot_die "snapshot scratch path already exists"
  mkdir -m 700 -- "$scratch"
  local base_dir="$work_dir/base"
  local base_inventory="$work_dir/base-inventory.txt"
  local base_expected_manifest="$work_dir/base-expected-manifest.txt"
  RBEE_SNAPSHOT_OID_LEN="$oid_len"
  snapshot_materialize_tree "$repo_git_dir" "$expected_rev" "$base_dir" "$base_inventory" "$base_expected_manifest" "$scratch"

  local build_mode="release-clean"
  local patch_sha="none"
  local patch_copy=""
  local snapshot="$work_dir/src"
  local candidate_tree=""
  if [ -n "$patch_file" ]; then
    if [ ! -f "$patch_file" ] || [ -L "$patch_file" ]; then
      snapshot_die "candidate patch must be a regular non-symlink file"
    fi
    [ -r "$patch_file" ] || snapshot_die "candidate patch is not readable"
    if grep -aq '^GIT binary patch$' "$patch_file" || grep -aq '^Binary files ' "$patch_file"; then
      snapshot_die "candidate patch contains binary changes"
    fi
    patch_copy="$work_dir/candidate.patch"
    cp -- "$patch_file" "$patch_copy" || snapshot_die "failed to copy candidate patch"
    chmod 600 -- "$patch_copy" || snapshot_die "failed to restrict candidate patch mode"
    if ! patch_sha="$(sha256sum -- "$patch_copy")"; then
      snapshot_die "failed to hash candidate patch"
    fi
    patch_sha="${patch_sha%% *}"
    local parsed="$scratch/parsed-patch.tsv"
    if ! snapshot_parse_patch "$patch_copy" "$parsed" "$oid_len"; then
      exit 1
    fi
    if ! snapshot_git_object "$repo_git_dir" "" apply --numstat -z "$patch_copy" > "$scratch/numstat.raw"; then
      snapshot_die "candidate patch is malformed"
    fi
    local expected_paths="$scratch/expected-paths.txt"
    snapshot_check_patch_records "$parsed" "$base_inventory" "$oid_len" "$expected_paths"
    local empty_template="$scratch/empty-template"
    mkdir -p -- "$empty_template" || snapshot_die "failed to create Git template directory"
    local candidate_git="$scratch/candidate.git"
    local object_format="sha1"
    [ "$oid_len" -eq 64 ] && object_format="sha256"
    if ! env -i \
      PATH="${PATH:-/usr/bin:/bin}" \
      LC_ALL=C \
      TZ=UTC \
      HOME=/nonexistent \
      GIT_CONFIG_NOSYSTEM=1 \
      GIT_CONFIG_GLOBAL=/dev/null \
      GIT_CONFIG_SYSTEM=/dev/null \
      GIT_ATTR_NOSYSTEM=1 \
      GIT_NO_REPLACE_OBJECTS=1 \
      GIT_TEMPLATE_DIR="$empty_template" \
      git init --quiet --bare --template="$empty_template" --object-format="$object_format" "$candidate_git" >/dev/null 2>&1; then
      snapshot_die "failed to initialize isolated candidate index"
    fi
    printf '%s\n' "$source_objects" > "$candidate_git/objects/info/alternates" || snapshot_die "failed to link source object store into isolated candidate index"
    if ! snapshot_git_object "$candidate_git" "" read-tree "$expected_rev"; then
      snapshot_die "failed to load canonical base into isolated candidate index"
    fi
    if ! snapshot_git_object "$candidate_git" "" apply --cached --whitespace=nowarn "$patch_copy"; then
      snapshot_die "candidate patch does not apply to the clean expected revision"
    fi
    if ! candidate_tree="$(snapshot_git_object "$candidate_git" "" write-tree)"; then
      snapshot_die "failed to write isolated candidate tree"
    fi
    snapshot_is_oid "$candidate_tree" "$oid_len" || snapshot_die "invalid isolated candidate tree object ID"
    local diff_raw="$scratch/candidate-diff.raw"
    if ! snapshot_git_object "$candidate_git" "" diff-tree -r --raw -z --no-renames --no-commit-id "$expected_rev" "$candidate_tree" > "$diff_raw"; then
      snapshot_die "failed to inspect resultant candidate tree"
    fi
    local actual_paths="$scratch/actual-paths.txt"
    snapshot_check_candidate_diff "$diff_raw" "$actual_paths" "$oid_len" "$scratch"
    if ! LC_ALL=C sort -o "$expected_paths" -- "$expected_paths"; then
      snapshot_die "failed to sort expected candidate paths"
    fi
    if ! LC_ALL=C sort -o "$actual_paths" -- "$actual_paths"; then
      snapshot_die "failed to sort resultant candidate paths"
    fi
    if ! cmp -s -- "$expected_paths" "$actual_paths"; then
      snapshot_die "candidate patch path set does not match resultant candidate tree"
    fi
    local candidate_inventory="$work_dir/candidate-inventory.txt"
    local candidate_expected_manifest="$work_dir/candidate-expected-manifest.txt"
    snapshot_materialize_tree "$candidate_git" "$candidate_tree" "$snapshot" "$candidate_inventory" "$candidate_expected_manifest" "$scratch"
    snapshot_check_patch_postimage "$parsed" "$candidate_inventory" "$oid_len"
    build_mode="candidate-snapshot"
  else
    snapshot_check_clean_worktree "$repo_root" "$repo_git_dir" "$expected_rev" "$base_dir" "$base_inventory" "$scratch"
    mv -- "$base_dir" "$snapshot" || snapshot_die "failed to finalize clean source snapshot"
  fi

  snapshot_validate_tree "$snapshot"
  local manifest="$work_dir/source-manifest.txt"
  snapshot_write_manifest "$snapshot" "$manifest"
  local expected_final="$base_expected_manifest"
  [ "$build_mode" = "candidate-snapshot" ] && expected_final="$work_dir/candidate-expected-manifest.txt"
  if ! cmp -s -- "$expected_final" "$manifest"; then
    snapshot_die "final snapshot manifest does not match canonical tree"
  fi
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
