# RBee deployment and per-VDI credential isolation

This directory contains the standalone deployment examples for one RBee
process owning one isolated Linux X11 display. These files are recipes and
local lab tooling, not a production PKI service, host installer, browser
manager or replacement for a VDI supervisor. Remote management remains
disabled by the shipped CLI and no production deployment approval is claimed.

The operational state machine is described in
[../docs/supervisor-runbook.md](../docs/supervisor-runbook.md); the API and
metrics contracts are in [../docs/api.md](../docs/api.md) and
[../docs/metrics.md](../docs/metrics.md).

## Files in this directory

| File | Purpose |
|---|---|
| `build.sh` | Release/candidate native build of the complete source tree from an exact verified Git snapshot, with pinned Go/module verification, atomic private output ownership and build manifest/checksum output. |
| `build-container.sh` | Builds and smokes the linux/amd64 container recipe from that exact verified snapshot, with an allowlisted context, immutable base digests, exclusive per-tag locking, validated default-local Docker backend/builder enforcement, atomic private output ownership, classified negative smokes, image-ID verification and a checked package lock. |
| `snapshot.sh` | Shared snapshot helper: materialises the exact expected commit directly from canonical Git objects into a private directory with an isolated Git environment (replace refs, attributes and filters disabled), validates tree entries/paths/modes, validates and applies an optional candidate patch once against an exact temporary tree, and records file modes/hashes. |
| `output.sh` | Shared output ownership/publication helper: fixed per-UID path-keyed lock, atomic exclusive directory claim or owner-only empty-directory claim, symlink/canonical/late-path refusal, ownership marker, private modes, final-manifest-last atomic no-replace publication and owned failure cleanup. |
| `Dockerfile`, `Dockerfile.dockerignore` | Multi-stage linux/amd64 build and minimal unprivileged runtime stage. |
| `container-package-lock.txt` | Exact APK package versions for the build and runtime stages. |
| `provision-lab.sh` | Lab-only ephemeral generator for protected tokens or short-lived TLS/mTLS material and runnable loopback configuration. |
| `configs/rbee.local_token.example.json` | Strict-loader loopback example for trusted co-located lab use. |
| `configs/rbee.tls_token.example.json` | Strict-loader loopback TLS-token example. |
| `configs/rbee.mtls.example.json` | Strict-loader loopback mTLS example. |
| `supervisord-rbee.conf.example` | Supervisor example for one RBee process per isolated display, with automatic restart and startup retry disabled. |

`cmd/rbee-deploy` provides the small bounded helpers used by the examples:
`launch` enforces one canonical per-display owner with a protected Linux
`flock`, and `wait-ready` performs bounded health/readiness polling with
optional verified TLS/mTLS and authenticated metrics classification. It is not
a new management service or API.

## Supported native runtime and build matrix

- Native runtime: Linux, X11/XTEST via CGO and RobotGo, linux/amd64 is the
  validated build/test architecture for this increment.
- Required runtime shared libraries include libX11, libXtst, libXext and their
  transitive libxcb/libXau/libXdmcp dependencies; verify the exact closure with
  `ldd` on the target and in the built image. The container recipe pins the
  matching Alpine Linux 3.24.4 musl packages in `container-package-lock.txt`.
  Alpine 3.24 is a normally supported stable branch (official support through
  2028-06-01); Alpine 3.20 used by the initial D06 lab recipe is unsupported
  for new deployment and remains historical lab evidence only.
- Wayland is not supported. Multi-monitor coordinate spaces, multiple X screens
  and non-ASCII text input are outside the current backend.
- Non-Linux secret-file opens and the native backend fail closed; non-Linux is
  not a supported deployment target.
- `CGO_ENABLED=0` cross-builds are portability checks only. They are not native
  arm64 qualification and cannot exercise the X11 backend. A native arm64 build
  recipe must use an arm64 CGO toolchain and matching X11/XTest libraries and
  must be executed on arm64 before any arm64 claim; real native arm64
  execution remains BLOCKED/unqualified in D07 (only a separate CGO-free
  cross-build may be recorded).
- Toolchain pin: approved D09 Go 1.26.12 with `GOTOOLCHAIN=local`, `CGO_ENABLED=1`,
  `-mod=readonly` and `-trimpath`. Keep the existing RobotGo v0.110.8, XGB
  v0.10.0 and x/image v0.38.0 pins unchanged.

The official Go release metadata for this pin lists:

```text
go1.26.12.linux-amd64.tar.gz  sha256 625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f
go1.26.12.linux-arm64.tar.gz  sha256 f9d17b1a3568a74cf5ff519f43de64dd6b90460fb0fc875324b3df8aba991428
```

The container recipe uses only the linux/amd64 archive and verifies the SHA-256
in the build stage before extraction. It does not download anything at runtime
and does not fetch a floating default branch.

## Reproducible build recipes

### Host build

```sh
export PATH="/path/to/go1.26.12/bin:$PATH"
export GOTOOLCHAIN=local

deploy/build.sh \
  --expected-rev 47282da31ee0fc0667cdb485821ed182f7d3c33d \
  --output /path/outside/repo/rbee-build
```

For a candidate tree carrying an explicitly supplied patch, identify it as a
candidate snapshot; never describe it as the base release:

```sh
deploy/build.sh \
  --expected-rev 47282da31ee0fc0667cdb485821ed182f7d3c33d \
  --candidate-patch /path/outside/repo/rbee-d06r-47282da.patch \
  --output /path/outside/repo/rbee-candidate-build
```

Both modes materialise the exact expected commit with `deploy/snapshot.sh`
directly from the canonical Git object database (`ls-tree -z` and
`cat-file blob` under a scrubbed Git environment with replacement refs,
attributes, filters and hooks disabled), into a private temporary directory.
The helper verifies every tracked tree entry mode/path and sensitive-looking
name, compares the materialised files against the canonical tree modes and
SHA-256 hashes, and builds only that snapshot rather than the mutable caller
checkout. `git archive`, export-ignore attributes and caller Git configuration
are not used for materialisation. Release mode requires `HEAD` to equal the
full `--expected-rev` and a clean tracked/untracked/staged worktree. Candidate
mode requires a regular readable non-binary patch, validates its full-index
pre/post object IDs, paths, renames/copies and modes, applies it exactly once
against an exact temporary tree to check the resulting changed paths (never to
the caller worktree), and records the patch SHA-256 and resulting source
manifest. Caller worktree edits, untracked files, ignored files such as
`go.work`, Git environment/index overrides, symlinks, special files, missing
required paths, or ancestor workspaces are not build inputs. Unsupported or
sensitive-looking paths in the tracked tree or patch are refused before output
is produced.

Both modes run with a controlled Go environment that explicitly clears
inherited CGO/compiler, pkg-config, `CXX`, `GOEXPERIMENT`, `GOROOT`/tool-dir
and cache-program overrides, then sets `GOTOOLCHAIN=local`, `GOWORK=off`,
`GOENV=off` (environment file disabled), empty `GOFLAGS`, `GO111MODULE=on`,
`GOPROXY=off`, `GOSUMDB=sum.golang.org`, empty private proxy overrides,
`CGO_ENABLED=1`, `GOOS=linux`, `GOARCH=amd64`, `GOAMD64=v1`, `CC=gcc`, a
private `GOTMPDIR` inside the build work directory and the verified Go 1.26.12
toolchain. They verify effective `go env` values, tool identity/hashes and
module pins, run `go mod verify`, build the whole tree with
`-mod=readonly -buildvcs=false`, optionally `-trimpath`, and refuse an output
directory inside the source tree, a symlink output path or a non-empty output
directory. Output ownership is atomic and shared with the container recipe:
the final path is claimed under the fixed per-UID path-keyed lock directory
`/tmp/rbee-output-locks-<uid>` independent of `TMPDIR`, either by exclusive
`mkdir` for a new path or, for the retained host empty-directory contract, by
claiming an existing empty owner-only (`0700`) directory owned by the invoking
user; existing non-empty, non-owner-only, symlink, alias-traversing, late or
untrusted-parent paths are refused without modifying them. The claimed
directory is `0700`, carries a `0600` `.rbee-output-owner` marker, and all
files are published without replacing existing entries with the completed
manifest last (`build-manifest.txt` schema 3 remains compatible). Failures
before claim leave the path untouched; failures after claim remove only this
invocation's published files and leave `FAILED` with no success manifest.
These guarantees cover cooperating operator jobs using a trustworthy local
parent filesystem; they are not protection against arbitrary malicious code
running as the same UID or a separate mount namespace. They verify each ELF artifact with `file`, `readelf` and `ldd`
(rejecting unresolved dynamic libraries while distinguishing static or dynamic
closure), and check `go version -m` build info for the expected module/tool and
`GOAMD64=v1` flags. They write:

- `rbee` and `rbee-deploy` native executables;
- `source-manifest.txt` (`rbee-tree-manifest-v1`: mode, SHA-256 and path for
  every file in the exact snapshot);
- `build-manifest.txt` (`schema_version=3`: base revision, release/candidate
  snapshot mode, patch SHA-256 or `none`, tree manifest SHA-256, Go/toolchain/
  OS/arch/GOAMD64/CGO/compiler/environment policy, cleared inherited compiler
  variables, module file hashes, pinned module versions, ELF/ldd/build-info
  verification and artifact SHA-256/bytes);
- `build-info.txt` (`go version -m` for both executables);
- `SHA256SUMS`.

A source manifest identifies the exact consumed files; it is not a Git commit
or signature. The build never runs `go get`, changes `go.mod`/`go.sum`, or
embeds runtime secrets. `go mod verify` and unchanged module-file hashes are
checked after build. Reproducible inputs do not imply every output bit is
identical across arbitrary toolchains or environments; byte-for-byte
reproducibility is not claimed without repeated identical-input evidence.

### Container recipe

`Dockerfile` is a linux/amd64 native-CGO multi-stage recipe using Alpine Linux
3.24.4 (`musl`, stable branch v3.24, supported through 2028-06-01) in both
stages with explicit immutable content digests:

```sh
deploy/build-container.sh \
  --expected-rev 47282da31ee0fc0667cdb485821ed182f7d3c33d \
  --image-tag rbee-d06r \
  --output-dir /path/outside/repo/rbee-container
```

Requirements:

- Docker with the immutable Alpine 3.24.4 amd64 base image digest
  `alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b`
  already present locally (the script runs with `--pull=false`, verifies the
  exact amd64 platform and local `RepoDigests`, and refuses a missing digest,
  floating tag or `--pull` fallback). The same digest is used for both stages.
- Host `flock`, `readelf`, `ldd`, `file` and `tar` utilities. Supported
  coordination boundary: one trusted operator UID using the default local
  Docker daemon/context and the default local builder. Each invocation holds an
  exclusive non-blocking `flock` for its chosen final tag in the fixed
  per-operator directory `/tmp/rbee-container-build-locks-<uid>` independent of
  caller `TMPDIR` (validating owner, mode, directory/file type and symlinks).
  `DOCKER_HOST`, `DOCKER_CONTEXT`, `BUILDX_BUILDER`, `BUILDKIT_HOST`,
  `BUILDX_CONFIG`, `DOCKER_CONFIG` and `DOCKER_BUILDKIT` are refused when set;
  `docker context show`, client/server version, `docker buildx version` and
  `docker buildx inspect` must resolve to the default local context and the
  single-node `default` builder with `docker` driver, `default` endpoint and
  `running` status before any source context reaches Docker. Both build stages
  explicitly bind `--builder default` and record non-secret
  context/client/server/buildx/builder/driver/endpoint/BuildKit provenance in
  the schema 5 manifest. Supported/tested behaviour is Docker 29.9.2-ce,
  buildx 0.38.1 (v0.38.1), BuildKit v0.34.0; inspection/version errors or
  alternate/remote builders fail closed. Multiple users sharing a daemon or
  multiple hosts require isolated daemons. No predictable `<tag>-build` image
  tag is created or touched. Ambiguous tag inspection/permission/daemon
  failures are rejected rather than treated as absence, and existing final
  tags are refused before output creation. The new `--output-dir` path must not
  exist: ownership is atomically claimed under the shared fixed per-UID
  path-keyed output lock (`/tmp/rbee-output-locks-<uid>`) with canonical
  alias/symlink/late-path refusal, private `0700` directory and `0600`
  `.rbee-output-owner` marker. A refused competing build never modifies the
  winner's directory, tag, receipt or `FAILED` record; a failed claimed build
  removes only its own partial success files, records cleanup/uncertainty
  status in `FAILED` without claiming unconfirmed removal, and retains created
  immutable IDs for operator review.
- Outbound HTTPS during the build stage to the official Go 1.26.12 archive URL
  `https://go.dev/dl/go1.26.12.linux-amd64.tar.gz` (SHA-256 verified before
  extraction) and to the explicit Go module proxy
  `https://proxy.golang.org` with `GOSUMDB=sum.golang.org` (checked against
  `go.sum`). There is no network access, package install or build toolchain in
  the runtime stage. The Dockerfile sets `GOWORK=off`, `GOENV=off`, empty
  `GOFLAGS`/private proxy overrides, `GOPROXY`, `GOSUMDB`, `CGO_ENABLED=1`,
  `GOOS=linux`, `GOARCH=amd64`, `CC=gcc`, and checks these values plus
  `go1.26.12` before building.
- The source context is materialised from the same exact verified snapshot
  through `snapshot_copy_context` and an explicit allowlist (`go.mod`,
  `go.sum`, `LICENSE`, `README.md`, `autobuild.sh`, `cmd/`, `internal/`,
  `pkg/`, `configs/`, `deploy/`, `docs/`). The helper validates every file and
  mode and refuses unexpected symlinks/special files and sensitive-looking
  names (credentials, private keys, certificates, tokens, PEM files,
  Xauthority, `.env`) before any Docker daemon metadata/cache/build access.
  No caller worktree or ignored files enter the context; no real credentials
  or Xauthority are placed in layers or build args. The allowlist/context check
  is not a general-purpose secret scanner.

The script builds `build` and `runtime` targets with Docker `--iidfile`,
immediately validates full canonical immutable IDs (`sha256:<64hex>`), labels
both images with invocation/source/context/patch/base provenance and verifies
those labels. All package/repository inventories, image config/history
inspection, positive/negative smoke checks, and disposable-export rootfs
inventory address immutable image IDs, never mutable tags. It verifies exact
APK lists and v3.24 main/community repository contents against
`container-package-lock.txt`, checks exact JSON entrypoint
`["/opt/rbee/bin/rbee-deploy"]`, exact user `10001:10001`, linux/amd64 and zero
exposed ports, runs an unprivileged runtime smoke (`id -u == 10001`, `ldd` no
`not found`, `rbee-deploy --help`), and verifies fail-closed startup through
three separately classified negative checks: helper launch without `DISPLAY`
must exit 1 with the exact bounded `launch failed: DISPLAY environment variable
is required` diagnostic, shipped RBee with a missing config must exit 1 with
the bounded config-open diagnostic, and an invalid mTLS profile must exit 1 with
the bounded missing-material diagnostic. Docker engine statuses such as
125/126/127, signals, exit 0 or unrelated diagnostics are never accepted as
expected refusal. All required receipt evidence digests are produced through
checked shell assignments, validated as canonical lowercase 64-hex SHA-256
digests, and paired with positive bounded counts that must match the actual
inventory/manifest line counts; every value is re-read and re-verified against
the actual files immediately before receipt construction. The complete
generated `container-manifest.txt` (schema 5) is validated for its exact field
set, duplicate/missing/malformed fields, fixed runtime/Go/Docker/backend/smoke
values, canonical digests/IDs/counts and cross-field identity relationships
before the tag absence check or publication. The final caller tag is published
only after all checks and a fresh absence check; the script verifies the tag
resolves to the immutable runtime ID before publishing the source/context
manifests and then the complete `container-manifest.txt` last. The receipt
records build-stage/runtime IDs, invocation/provenance labels, IDs for every
operation, package/repository evidence, full image inspect/config/history, and
the disposable-container `docker export` rootfs inventory (including `/root`,
explicitly labelled `merged_image_filesystem_tar_inventory_not_security_scan`).
The side-effecting final-tag publication attempt is recorded before invoking
`docker tag`, after the pre-publication absence check, while the per-tag lock is
held. On failure the cleanup handler reconciles that attempt by inspecting the
actual tag reference: it distinguishes confirmed absence, the invocation's own
verified runtime-image tag, another/retagged target and unconfirmed state
(permission/engine/timeout errors or malformed IDs). Only a confirmed own tag
is untagged, and only after a post-removal inspection confirms absence;
unrelated/retagged targets are preserved and any unconfirmed state is retained
without destructive action. `FAILED` records the image tag name,
`tag_publication_attempted=true`, the precise `tag_cleanup` disposition and any
observed canonical image ID together with stage/runtime IDs, writes no validated
success manifest, never force-removes an immutable image, and never claims
absence on an inspection error. The disposable inventory container is created
only after confirming the intended invocation-specific name is absent, with an
explicit invocation ownership label, private `--cidfile`, `--network none` and
the verified immutable runtime ID; the attempt/name/expected image are recorded
before the side-effecting create. Its typed inspect must verify the full
canonical container ID, exact name, invocation label, immutable image ID and
never-started `created`/not-running state together before export by that full
ID or any cleanup. Only a verified own container is removed with ordinary
`docker rm` (never by name/image guess or force flag), and absence of that exact
ID must be confirmed before `rootfs_inventory_container_removed=true`, receipt
generation or tag publication. A removal error remains a build failure even if
absence is later confirmed; verified-own containers can be removed once for
export/create failure, while already-attempted removal failures, unverified or
unrelated/mismatched objects and malformed/daemon-error/timeout uncertainty are
retained for review with intended name, attempt/expected image, safely observed
IDs, precise `inspection_container_cleanup` disposition and review marker in
`FAILED`. Historical schema 4 receipts remain historical evidence; schema 5
remains the compatible D09/D10/D11/D12 output with added `docker_context`,
client/server/buildx/builder/driver/endpoint/BuildKit and
`docker_backend_model` fields. Runtime contract:

- runs as UID/GID `10001:10001`, with no build toolchain, source tree or Go
  compiler in the runtime stage;
- no `EXPOSE` and no host port publication; the management listener stays
  loopback-only inside the isolated VDI namespace;
- entrypoint is `/opt/rbee/bin/rbee-deploy` with default
  `launch -binary /opt/rbee/bin/rbee -config /etc/rbee/config.json -lock-dir /run/rbee/locks`;
  `launch` execs RBee as the same PID so `SIGTERM` and exit status propagate;
- runtime must not be privileged, must not mount the host Docker socket, must
  not mount host `/tmp/.X11-unix` or pass a host `DISPLAY`, and must not publish
  ports. Run with read-only config/secret mounts, a tmpfs or restricted
  writable `/run/rbee` for the lock directory, bounded core dumps
  (`--ulimit core=0:0`), dropped capabilities or rootless Docker, and the VDI's
  own isolated network namespace. A container in `--network none` cannot serve
  a management client outside that namespace; the trusted management client
  must run in the VDI's isolated namespace or an equivalently controlled
  private transport. Never use host networking or a proxy/tunnel to expose the
  management port.
- Image history/config/rootfs inspection is recorded for review. Rootfs/package
  inventory and built-in allowlist/path checks are not a vulnerability or secret
  scanner. Under D14, local scans must use a pinned and verified official Trivy
  release and vulnerability database against exact immutable local image IDs
  with `--image-src docker`, explicit OS/language vulnerability and secret
  scopes (including image-config secrets); exact commands, binary/database
  identity, findings/triage, unmeasured coverage and any remaining external
  gate are kept in the external D14 validation evidence rather than claimed
  from inventory. The opt-in D07 container-native Xvfb event smoke
  (`RBEE_CONTAINER_NATIVE_X11_TEST=1` with
  `RBEE_D07_CONTAINER_RUNTIME_IMAGE=<owned runtime image>` and optional
  `RBEE_CONTAINER_LAB_EVIDENCE_DIR`, optional
  `RBEE_CONTAINER_LAB_SOURCE_MANIFEST=<schema 5 container-manifest.txt>`,
  optional `RBEE_CONTAINER_LAB_RUNTIME_IMAGE_ID=<expected full immutable ID>`
  and, for a `candidate-snapshot` receipt, the required exact
  `RBEE_CONTAINER_LAB_CANDIDATE_PATCH=<path to the exact candidate patch bytes>`
  for release-qualified mode) validates the default local Docker builder/backend,
  resolves and binds a verified full runtime image ID through a unique temporary
  base alias, validates immutable runtime/derived IDs/labels, compares runtime
  package versions against the derived fixture while recording pinned
  fixture-only additions, verifies binary hashes separately, runs the shipped
  binaries with an owned Xvfb under `--network none`, read-only rootfs,
  unprivileged user, dropped capabilities and bounded tmpfs, and cleans only
  recorded owned containers/tags/images with retag/ownership guards. Docker
  commands and generated driver builds have bounded durations/output and an
  independent bounded cleanup budget; timeout/signal/cancellation/engine errors
  are distinct from expected refusal, and ambiguous cleanup preserves known
  IDs rather than claiming removal. When a source receipt is supplied,
  release-qualified mode requires the exact schema 5 manifest, source HEAD,
  source/context/patch identity, expected runtime ID, evidence file hashes,
  package/repository inventories, image metadata and labels; it reconstructs
  the release source from the receipt revision and exact candidate patch (or
  clean committed tree for `release-clean`) through `deploy/snapshot.sh`,
  requires generated source/context manifests to match the receipt/evidence
  bytes and counts, verifies the working-tree files, modes and hashes match the
  verified manifest, and rejects extra Go/workspace/environment/helper files.
  The generated static lab driver is built from that verified snapshot with a
  controlled Go `1.26.12` environment (`GOTOOLCHAIN=local`, `GOWORK=off`,
  `GOENV=off`, empty `GOFLAGS`, `GOPROXY=off`, `GOSUMDB=sum.golang.org`,
  `CGO_ENABLED=0`, `GOOS=linux`, `GOARCH=amd64`, `GOAMD64=v1`, private
  `GOTMPDIR`/`TMPDIR`, module verification and unchanged `go.mod`/`go.sum`),
  and its provenance is recorded with the verified source/patch/context
  bindings. Ambient `GOFLAGS`/`GOWORK`/`GOENV`/`GOTOOLCHAIN` contamination,
  missing or mismatched candidate patches, source/working-tree drift and
  unsupported toolchains fail before any Docker call or cleanup mutation. Ad
  hoc runs remain available only with an explicit
  `ad_hoc_not_release_qualified` label. An evidence directory must be a new
  private path with a trustworthy parent; the exclusive claimed directory
  retains `FAILED` without a success manifest on failure and writes the success
  summary only after complete verification and confirmed cleanup. It verifies
  authenticated SDK input, replay/refusal/outcome semantics, sandbox policy and
  redacted logs. It is local container-lab evidence, not a production
  deployment or approved scanner result.
- **Release-qualified container-native lab invocation and provenance scope:**
  run from the byte-verified isolated source tree with pinned Go `1.26.12`
  (see the deployment environment setup above) and use the actual supported
  test entry point and environment variables:
  ```sh
  env -i \
    PATH="/path/to/go1.26.12/bin:/path/to/verified/bin:/usr/bin:/bin" \
    HOME=/nonexistent \
    GOTOOLCHAIN=local GOENV=off GOWORK=off GOFLAGS= \
    GOCACHE="/path/outside/repo/gocache" \
    GOMODCACHE="/path/to/verified/gomodcache" GOPATH="/path/to/gopath" \
    GOTMPDIR="/path/outside/repo/tmp" TMPDIR="/path/outside/repo/tmp" \
    CGO_ENABLED=1 GOOS=linux GOARCH=amd64 GOAMD64=v1 \
    GOPROXY=off GOSUMDB=sum.golang.org \
    RBEE_CONTAINER_NATIVE_X11_TEST=1 \
    RBEE_D07_CONTAINER_RUNTIME_IMAGE="<receipt image_tag or immutable ID>" \
    RBEE_CONTAINER_LAB_EVIDENCE_DIR="/path/to/new-private-evidence" \
    RBEE_CONTAINER_LAB_SOURCE_MANIFEST="/path/to/container-manifest.txt" \
    RBEE_CONTAINER_LAB_RUNTIME_IMAGE_ID="sha256:<expected runtime image ID>" \
    RBEE_CONTAINER_LAB_CANDIDATE_PATCH="/path/to/exact-candidate.patch" \
    go test -count=1 -tags nativex11 \
      -run '^TestD07ContainerNativeX11Smoke$' -v -timeout 12m \
      ./internal/desktop/native
  ```
  For a `release-clean` receipt, omit `RBEE_CONTAINER_LAB_CANDIDATE_PATCH` and
  run against a clean committed tree at the receipt's `source_base_rev`; for a
  `candidate-snapshot` receipt the patch file must contain the exact bytes
  whose SHA-256 equals the receipt's `candidate_patch_sha256` (the outer test
  applies/validates that exact patch through `deploy/snapshot.sh`). The outer
  test must be compiled and run in place from that isolated source; do not use
  a precompiled test binary from another checkout (`labRepoRoot` resolves the
  source tree with `runtime.Caller`) and do not override the verified Go pin,
  module inputs or controlled environment. The qualification binds the verified
  source/context manifests, working-tree files/modes/hashes, controlled fixture
  driver build and immutable runtime image, and records the invocation in
  evidence. The outer `go test` binary itself is compiled by the Go toolchain
  before tests run; these checks do not claim standalone cryptographic
  attestation of the already-running test executable or protection against an
  arbitrary malicious toolchain/host. Ad hoc mode remains
  `ad_hoc_not_release_qualified` and is not release or production
  qualification. Opt-in Chromium and Firefox local fixture qualification
  (`RBEE_BROWSER_LAB_TEST=1`, optional `RBEE_BROWSER_LAB_EVIDENCE_DIR`) uses
  owned Xvfb and private bubblewrap namespaces with a cleared helper
  environment, explicit sanctioned environment allowlist for helper and browser
  child, minimal fixture-owned sanitized `/etc` (no broad host `/etc` mount),
  synthetic env/file marker absence checks, and local fixture pages with
  browser automation protocols to exercise click/text/key/scroll, window
  move/resize, focus/stale guards, replay/outcomes, release denial and process
  restart; display scaling and window geometry are measured, while browser UI
  page-zoom shortcuts are explicitly not exercised because RBee keyTap
  excludes modifier chords. Missing requested browser targets are reported
  individually as BLOCKED. These are controlled local fixtures, not
  qualification of Google Chrome, a production VDI or target browser profile.

## Configuration examples

All three files in `configs/` are minimal strict-loader examples and are
validated in the test suite with the real `config.Load` and
`security.LoadProfile` paths. They set:

- `server.host` to literal `127.0.0.1`, `server.port` to `3000` and
  `server.allow_remote` to `false`; wildcard, public and private non-loopback
  production listeners remain refused by the shipped CLI for every profile;
- `api.enable_v1` to `false` (v1 is opt-in legacy; do not enable it for new
  deployments);
- an explicit `desktop.id`;
- default `desktop.probe_interval: "15s"` (startup probe is always mandatory;
  `0s` disables periodic probing only);
- `observability.enable_metrics: false`; enable metrics only after provisioning
  a dedicated `metrics.read` principal with the same desktop grant;
- a separate read-only config path and credential/secret paths under
  `/run/rbee/secrets/`; omitted fields retain the existing default execution,
  connection, rate and timeout bounds.

The `local_token` example is only for trusted co-located lab/VDI use. The
`tls_token` and `mtls` examples still bind loopback in this revision. Do not
add pseudo-fields or edit these examples into a remote production listener.
The shared bind policy contains future private-address validation used only by
isolated internal D04 tests; it is not an activation switch. Future remote
activation requires explicit maintainer approval, a separately reviewed exact
bind/route policy and deployment isolation, security-patch risk review and
qualification beyond the local D07 lab evidence. The D04 private-network test
harness uses a fake backend and
ephemeral credentials in owned namespaces; loopback inside a namespace is not
the Engine host's loopback and is never a standalone remote binary example.

## Lab-only ephemeral provisioning

`provision-lab.sh` is a lab helper, not a production PKI or secret manager. It
must be run as the target VDI owner or as root with an explicit matching
`--owner-uid`/`--owner-gid`. Use a private, owner-only parent directory created
for this purpose (for example `mktemp -d` under the development SSD) and a new
output path per generation:

```sh
umask 077
parent="$(mktemp -d)"
chmod 700 "$parent"
deploy/provision-lab.sh \
  --output "$parent/generation-1" \
  --profile mtls \
  --desktop vdi-lab-a \
  --port 3000 \
  --engine-id engine-a \
  --reader-id reader-a \
  --metrics-id metrics-a \
  --enable-metrics \
  --probe-seconds 1 \
  --tls-days 1 \
  --generation gen-a1
```

The script rejects an existing output path, a symlinked or group/other-writable
parent, unsupported identifiers/profiles, invalid ports/probe intervals/TLS
days, duplicate role IDs, and non-root ownership mismatches. It creates the
generation with mode `0700` directories and `0400` files owned by the required
UID/GID. Generated layout:

- `runtime/`: minimal `config.json`, server `credentials.json`, server
  `server.crt`/`server.key` for TLS/mTLS and the server trust CA where needed.
  This is the only generation directory that may be mounted read-only into the
  RBee runtime. `config.json` is non-secret read-only; `credentials.json` and
  server keys remain owner-only.
- `client/`: raw tokens (local/tls token profiles) or client leaf certificate
  and private key pairs, plus client trust `ca.crt`; distributed only through a
  trusted management channel. Never mount `client/` into the RBee runtime or
  browser profile.
- `ca/`: lab CA certificate and signing key for TLS/mTLS profiles; never mount
  `ca/` or `ca.key` into the RBee runtime.
- `metadata.json`: non-secret generation metadata, IDs and relative paths.

Each profile generates unique per-role token/certificate material and a fresh
CA per mTLS/TLS generation. `credentials.json` contains exact token SHA-256
digests of the token bytes (no trailing newline) or leaf certificate DER
SHA-256 fingerprints; scopes are explicit:

- Engine identity: `desktop.read`, `lease.manage`, `input.mouse`,
  `input.keyboard`;
- reader identity: `desktop.read`;
- metrics-only identity: `metrics.read`.

TLS/mTLS leaf validity is short (1 day default, 1–30 days allowed), server SAN
includes IP `127.0.0.1` and `localhost`, server EKU is `serverAuth`, client EKU
is `clientAuth`, and CA material is distinct from server keys. Raw tokens and
private keys are never printed, passed on the command line, or placed in the
non-secret config. Production deployments must instead use the platform's
secret manager/mount mechanism with trusted local or supported mounted secret
storage and coherent immutable generations; RBee validates regular files at
startup and supports trusted restricted symlinks to regular files, but
non-blocking descriptor opens do not make an untrusted or slow network
filesystem safe.

Credential lifecycle guidance:

- Generations are immutable directories; do not overwrite an active credential
  or key file in place or swap individual symlinks while an old process is
  running or starting.
- Treat the client token/private key as sensitive material for backup and
  access control; deliver via the trusted management channel and never into
  browser page context, logs, command arguments or container metadata.
- Revocation is performed by replacing the complete mapping/trust generation
  and restarting RBee. There is no hot reload, online revocation list or token
  expiry field.
- Retire old secret generations according to the incident/retention policy.
  Deleting a file is not a cryptographic erasure guarantee for SSD/backup
  copies; use platform media sanitisation where required.
- Disable core dumps or ensure the supervisor/runtime protects memory dumps;
  keep process logs bounded and secret-free.

## Trust boundaries and threat model

Assume the VDI lifecycle owner, Supervisor, trusted management client and RBee
service identity are trusted. RBee is privileged relative to the X11 display
(any process running RBee can inject input and query geometry/focus). Browser
content, web pages and untrusted VDI processes are untrusted.

- **One isolated display/VDI per RBee.** X11 is a shared trust domain: clients
  authorised on the same X server can observe or inject other X11 input. RBee
  API authentication, leases, focus guards and OS file permissions do not
  isolate the browser from RBee if both share an X server or service UID. Do
  not claim same-display isolation from a different UID or Xauthority cookie
  alone; use a separate isolated display/VDI and, where feasible, a separate
  browser UID and protected runtime/secret directories.
- **Secrets.** Keep configuration, credentials, server keys and Xauthority
  owner-only and read-only where applicable; keep client tokens, client keys,
  CA signing keys and Xauthority out of browser documents, command-line
  arguments, environment variables, image layers, logs and artifacts. RBee
  is given only `DISPLAY` and `XAUTHORITY` paths in its runtime environment (in
  addition to the explicit `-config` argument); do not inherit credential file
  descriptors or secret environment variables into the browser or child
  processes. Use `/run/rbee/secrets` or a trusted secret mount, not the browser
  profile directory.
- **Server/display authority.** The VDI owner creates the isolated X server
  with an authenticated Xauthority and an owner-only socket. Do not use
  `xhost +`, `-ac`, TCP X11, a global privileged cookie or a host
  `/tmp/.X11-unix` mount. Xvfb creates a `0777` socket by default in the lab
  fixture; the owned test harness hardens its exact per-display socket to
  `0600`, and the launch helper refuses group/other-accessible sockets and
  Xauthority files. A real VDI must create its socket/authority with equivalent
  owner-only controls. The test-only Xvfb `-noreset` keeper connection is not a
  production keepalive; production X servers keep their own deterministic
  lifecycle.
- **Management network plane.** The listener is loopback-only. A browser in the
  same VDI network namespace could reach that loopback unless external network
  policy/namespace separation denies it. Require an enforceable policy or
  isolated VDI network namespace that denies untrusted browser access to the
  management plane on all loopback aliases/IPv6 equivalents (`127.0.0.0/8`,
  `::1`, including mapped/alternate forms); do not rely on CORS/CSP or browser
  sandboxing for this control. Provide rules in the VDI platform, not by
  modifying host firewall/services from this repository. If the platform
  cannot enforce that separation, label the example lab-only and not production
  eligible. Do not expose ports, proxies, tunnels or management credentials in
  page scripts or third-party documents.
- **Per-display ownership.** RBee's in-process lease protects one desktop from
  another RBee client, not from a second RBee binary/process. The standalone
  launcher `rbee-deploy launch` validates a canonical local `DISPLAY=:N`,
  matching optional `-display :N`, owner-only real lock directory, owner-only
  non-empty `XAUTHORITY`, owner-only X11 socket, explicit regular executable
  and non-secret config, then acquires a non-blocking exclusive Linux `flock`
  on a protected per-display lock file and clears `FD_CLOEXEC` so the lock
  descriptor is inherited across `syscall.Exec` for the entire RBee process
  lifetime. A second launch for the same display is refused even with a
  different port or credentials; an independent display has an independent
  lock; clean process exit releases the lock; the lock path is verified not to
  change inode during acquisition and is never unlinked by the helper. The
  launcher rejects display aliases (`localhost:N`, `:N.0`, leading zeros) and
  mismatched display flags. Availability of the lock after a crash or SIGKILL
  is **not** evidence that the display is healthy or safe to reuse: no PID is
  killed, no stale-PID heuristic authorizes restart, and no automatic restart
  or state marker silently clears a reset requirement. The trusted supervisor
  or operator must require a reset/recreate of the isolated display and
  Xauthority after a fault, non-zero/SIGKILL exit or unknown cleanup result.
  Directly invoking `rbee` or another binary outside the trusted launcher and
  supervisor bypasses this guard; the external manager must enforce one owner
  per display.
- **Supervisor and logs.** Supervisor control uses a restricted local Unix
  socket with no inet HTTP server; logs are bounded/rotated and are diagnostic,
  not authoritative delivery proof. Bounded log rotation and a trusted log
  sink avoid unbounded disk consumption/backpressure; external timeouts must
  still handle a stalled logger. Lifecycle/fault events are redacted and fixed
  field; do not put secrets in commands/environment. Set core dump protection
  and least capabilities/no privilege escalation on the service identity.

## Bounded launcher and readiness helper

`rbee-deploy launch` usage:

```sh
DISPLAY=:99 XAUTHORITY=/run/rbee/xauthority \
  /opt/rbee/bin/rbee-deploy launch \
    -binary /opt/rbee/bin/rbee \
    -config /etc/rbee/rbee/config.json \
    -lock-dir /run/rbee/locks \
    -display :99
```

The helper validates material and then execs RBee with `-config` and the same
PID/environment. It refuses before exec if display/socket/auth/config/material
or lock directory is invalid, or if another live process holds the display
lock. It prints only a bounded error line (no tokens/secrets) and returns
non-zero. It does not start/restart RBee automatically, signal other processes
or interpret lock availability as display health.

`rbee-deploy wait-ready` demonstrates bounded startup/lifecycle classification
without acting as a management service:

```sh
rbee-deploy wait-ready \
  -url https://127.0.0.1:3000 \
  -metrics-url https://127.0.0.1:3000/metrics \
  -metrics-token-file /run/rbee/secrets/metrics.token \
  -ca /run/rbee/client/ca.crt \
  -cert /run/rbee/client/metrics.crt \
  -key /run/rbee/client/metrics.key \
  -timeout 10s -interval 200ms -request-timeout 2s \
  -pid "$RBEE_PID"
```

Use `-metrics-token-file` for token profiles and `-ca`/`-cert`/`-key` for
TLS/mTLS (a dedicated metrics/probe client certificate may be used; it is
verified at TLS and must not be granted input/lease scopes merely to poll
health). No token is accepted on argv; the metrics token is read once through
the shared platform-safe non-blocking descriptor reader from a protected
owner-only bounded regular file (at most 4096 bytes, growth/race/symlink-to-
FIFO or device rejected, no secret in logs/results). The standalone helper
accepts only an explicit literal loopback management origin (`127.0.0.1` or
`::1`; no `localhost`, DNS alias, userinfo, query or non-root path). An
optional `-metrics-url` must use the exact `/metrics` path and the same scheme,
loopback literal and effective port as the management base URL; cross-origin
metrics, scheme downgrade and mixed mTLS+bearer profiles are rejected before
any credential is sent. `-url` plaintext HTTP is accepted only with a literal
loopback host and no TLS material. Redirects and response sniffing are not
followed, and environment proxies are ignored. Per-request timeouts are capped
by one absolute shared parent deadline for the whole operation (including
response-body reads); no HTTP request starts after exhaustion and late results
cannot produce ready/fault/drain classifications. `/healthz` and `/readyz`
require no bearer; in mTLS the TLS transport still requires a verified client
certificate. Health/readiness probes never add a lease or call native input.
Metrics state is classified only from the bounded response of the validated
same-origin endpoint and must contain exactly one unambiguous active known
`rbee_executor_state` sample; malformed, duplicate, conflicting, unknown or
oversized bodies are unknown, and one failed scrape is never fault evidence.
PID liveness remains advisory only; actual child/Supervisor exit status and
lock ownership are separate authoritative gates. Readiness is not ownership or
display-reset proof.

Exit/status contract:

| Status | Exit | Meaning |
|---|---|---|
| `ready` | 0 | `/healthz` and `/readyz` both 200; only now may the trusted client start authenticated capability/identity/fresh-lease checks. |
| `error` | 1 | Invalid arguments/material (URL, token file mode/contents, cert/key/CA, etc.) or terminal TLS validation failure. |
| `unreachable` | 2 | Bounded deadline expired with pre-bind connection refusal, connection reset/timeout or blocked/saturated connection; not a desktop fault judgment. |
| `faulted` | 3 | Reachable health 200, readiness 503, and authenticated metrics confirmed `state="faulted"`. |
| `draining` | 4 | Reachable health/readiness plus metrics confirmed `state="draining"`. |
| `process_exit` | 5 | PID liveness check observed the process gone. |
| `unready` | 6 | Reachable health/ready/other bounded polling expired without a confirmed fault/drain state; a failed metrics scrape never by itself classifies desktop failure. |

The helper distinguishes pre-bind unreachable, alive ready, TCP saturation
(connection blocking/timeout), reachable faulted/draining and process exit; it
does not busy-spin, retry native work or restart anything. Readiness 200 is
only a gate; the client must still verify authenticated capabilities/identity
and acquire a fresh lease. `rbee` opens its listener only after configuration,
credentials/TLS and the serial startup probe succeed, so connection refusal
during early startup is expected only while the owned process is alive and
within the deadline.

Normal stop is a trusted orchestration procedure, not a helper restart:

1. stop scheduling and reconcile accepted request IDs while the original
   process is alive; release the lease safely at a boundary;
2. send `SIGTERM` once to the owned RBee process/PID (no broad process-group
   signal unless the group is exclusively RBee-owned; `stopasgroup=false` and
   `killasgroup=false` in the example);
3. wait within the configured shutdown + cleanup budget plus overhead and
   require exit status 0 before same-display replacement;
4. if exit is non-zero/signal, cleanup is unconfirmed, or the process is
   blocked/stuck, treat the display as quarantined: stop/escalate only the
   owned RBee process after its deadline, verify it is actually gone, reset or
   recreate the isolated display/Xauthority, and do not start a replacement
   until that reset is confirmed. Unknown command effects remain unknown; never
   retry uncertain input or forge an authoritative outcome after process death.
   The shutdown path never calls the backend directly.

## Supervisor example and preconditions

`supervisord-rbee.conf.example` defines one `[program:rbee]` using
`rbee-deploy launch` with explicit `-config`, protected lock directory and
canonical display. It is a standalone example and does not modify
`selenium-patches` or downstream CROWler files. It has:

- `[unix_http_server] file=/run/rbee/supervisor.sock` with `chmod=0700` and no
  `[inet_http_server]` (no public/internet control endpoint);
- `[rpcinterface:supervisor]` with the standard
  `supervisor.rpcinterface:make_main_rpcinterface` factory required by
  Supervisor configuration docs;
- `autostart=false`, `autorestart=false`, `startretries=0`, `startsecs=2` so
  Supervisor neither starts RBee before the external display/ownership gate nor
  auto-restarts it in a crash loop; `RUNNING` is a process state, not `/readyz`;
- `stopsignal=TERM`, `stopwaitsecs=45` covering the default shutdown 30s +
  cleanup 5s = 35s plus supervisor/exit overhead (adjust if configured budgets
  are larger; never silently truncate the configured budget);
- `stopasgroup=false`, `killasgroup=false` so signals apply only to the owned
  RBee process, not the X server, browser or host; `rbee-deploy launch` keeps
  the same PID via exec;
- `directory=/opt/rbee`, `user=rbee`, bounded `stdout_logfile` rotation
  (`5MB`, 3 backups), `redirect_stderr=true`, bounded Supervisor logs
  (`10MB`, 3 backups), `umask=077`, and only non-secret `DISPLAY`/`XAUTHORITY`
  environment paths.

Directive names/semantics were checked against the official Supervisor
configuration documentation (`[unix_http_server]`, `[rpcinterface:supervisor]`,
`[program:x]` restart/start/stop/log/environment/user keys, `[supervisord]`
bounds). A disposable verified Supervisor 4.2.5 environment and opt-in real
lab test are available with `RBEE_SUPERVISOR_LAB_TEST=1`:

```sh
PATH="/path/to/verified/supervisor-4.2.5/bin:$PATH" \
RBEE_SUPERVISOR_LAB_TEST=1 \
go test -count=1 -tags nativex11 -run '^TestD06RSupervisorLabLifecycleAndPolicy$' \
  -v ./internal/desktop/native
```

The test generates a temporary config from `supervisord-rbee.conf.example`,
parses it with the actual Supervisor parser to verify effective directives and
no inet endpoint, starts an owned foreground `supervisord`/`supervisorctl`,
and records only temporary/owned display, lock, credential and log resources.
It exercises no autostart, explicit start after the external display gate,
independent readiness while Supervisor is still `STARTING` (`RUNNING` is not
readiness), capabilities/identity/fresh-lease/native click smoke, competing
same-display lock refusal, distinct display allowance, bounded graceful stop
with actual exit status 0 and old process gone, new-instance identity plus old
lease/outcome/focus-token invalidation, post-running SIGKILL no auto-restart and
explicit reset/restart, startup-failure no retry with `startretries=0`, bounded
log rotation/redaction, and owned-process SIGKILL escalation only after
`stopwaitsecs`. It does not modify host Supervisor/accounts and leaves no
default host service. If real `supervisord`/`supervisorctl` is unavailable, the
test reports BLOCKED with the missing tools; static directive/policy tests
remain mandatory. On a target VDI, apply these preconditions explicitly:

1. Create the dedicated unprivileged `rbee` service user/group and directories
   `/opt/rbee/bin`, `/etc/rbee/rbee`, `/run/rbee/locks` (`0700` owned by
   `rbee`), `/var/log/rbee`, and a protected secret mount (runtime only; never
   mount client keys/CA signing key). Do not change the user's host services
   from this repository; an operator applies these steps explicitly.
2. Install verified `rbee` and `rbee-deploy`, the chosen strict config and
   runtime secret generation; create/verify the isolated display/Xauthority
   and hardened owner-only socket; ensure only one owner and no auto-start
   before the gate.
3. Review paths/users in a copy of `supervisord-rbee.conf.example`, place it in
   the VDI's service config location (not the host default without review), and
   run Supervisor's configuration check/foreground start for that isolated VDI
   only. Start/stop one program explicitly (`supervisorctl -c ... start rbee`
   / `stop rbee`), then use `wait-ready` and authenticated SDK checks. Verify
   `supervisorctl` exit status and process log/exit code; do not treat
   Supervisor `RUNNING` or `/healthz` 200 as desktop readiness.
4. On stop, allow the full `stopwaitsecs`; if the process must be killed after
   the deadline, restart only after VDI display/Xauthority reset/recreation.
   Do not run a `while true` wrapper or blind restart policy. For containers,
   forward `SIGTERM` through the entrypoint PID (the helper execs RBee) and
   preserve exit status; no host port or host X mount.

## Safe sequential rotation and rollback

This replaces the old unsafe overlapping rotation instructions. Same-display
replacement is a sequential maintenance window, not a rolling overlap. A
different listener port does not make concurrent native control of one display
safe, and in-process leases do not coordinate separate processes.

1. **Pre-stage a complete immutable generation.** Provision a new config +
   credentials + certificate/key/CA generation in a separate protected
   directory, using the lab script in tests/labs or the platform secret
   manager in production. Validate strict syntax, modes/ownership, cert-key
   pair, certificate SAN/EKU/trust chain, token/certificate fingerprints and
   client compatibility with actual loaders/SDK/OpenSSL checks, without
   starting a second RBee on the same display. Plan client updates, downtime,
   revocation window and rollback before starting. Never mix per-file
   generations, overwrite active files in place, or swap symlinks while the
   old process is still running or reading startup material.
2. **Freeze and stop the old owner.** Stop scheduling new commands for that
   display; reconcile already accepted request IDs while the original process
   is still available; release the lease safely at a boundary; persist only
   necessary redacted operational state. Do not retry ambiguous input. Stop the
   old service with bounded `SIGTERM` and confirm process exit and status 0. If
   exit is abnormal/signalled or cleanup is unconfirmed, mark reset required
   and reset/recreate the isolated display and Xauthority before any
   replacement. A cleanly confirmed worker may permit planned reuse of the
   same healthy display; uncertain external state may not.
3. **Select the staged generation and start one replacement.** With the old
   process confirmed gone, switch the trusted Supervisor/config path atomically
   to the entire staged generation while preserving one canonical per-display
   lock and its protected namespace. Start exactly one replacement from the
   verified binary/config/material via the launcher; RBee reads files only at
   startup (no hot reload). Run bounded readiness and TLS checks, then verify
   authenticated `Capabilities`, fresh instance/desktop identity and a fresh
   lease binding. Switch clients to the new generation credentials; confirm
   old tokens/certificate mappings are revoked and old leases/focus
   tokens/outcomes are missing on the new instance. No commands may be sent
   until readiness and new ownership are verified.
4. **Failure/rollback.** On startup or qualification failure, stop the failed
   replacement, verify no old/new overlap, quarantine/reset the display if
   state is uncertain, and roll back only to a known-safe pinned
   binary/config/generation compatible with current credential revocation and
   trust. Never resurrect a compromised/revoked credential just to restore
   service; stage fresh compatible material if needed or remain unavailable.
   Never fall back to legacy unauthenticated/v1, weakened TLS, a public bind
   or automatic replay. Keep a protected non-secret audit of generation,
   version, time and outcome. The operational controller is responsible for
   revoking old credentials across all clients and avoiding races with
   concurrent deployments; do not automate production rotation/reset from lab
   scripts.

The D06 and D06-R lab tests exercise both token and mTLS sequential
rotation/rollback on owned Xvfb displays: old tokens/certificates are denied,
new credentials succeed, an attempted overlap launch is refused by the
per-display lock, invalid replacement generations fail closed before
listening, rollback uses only the known-safe non-revoked generation, fresh
process identities/leases/outcomes are checked and no secret appears in logs.
The D06-R real Supervisor test additionally verifies owner/supervisor stop,
reset/restart, no auto-restart and old lease/outcome/focus invalidation. These
tests are lab evidence, not production automation and do not claim cross-
process enforcement against uncooperative clients or arbitrary direct RBee
invocations. A protected per-display lock namespace shared only with trusted
orchestration remains an external prerequisite; X11 clients on the same display
remain a shared trust domain. Browser-to-management network-plane separation
must be enforced by separate VDI/network policy, not CORS/CSP or a proxy/tunnel.
Readiness helpers are observation gates only, not ownership or reset proof.

## Capacity, sizing and telemetry

Defaults are in [../docs/configuration.md](../docs/configuration.md); derive
deployment capacity from the actual configured values, not only rate limits.

- Accepted TCP connections: `server.max_connections` default 128, legal
  1..4096, counted across TLS handshaking, idle keepalive, active and slow
  sockets, independent of handler concurrency. Native and control
  `server.max_concurrent_requests` defaults are 64 each; optional scrape
  handler slots are 2. Queue capacity default 16 with one serial native worker.
  Default TLS handshake bound is the minimum positive of `read_header_timeout`,
  `read_timeout` and `write_timeout` (default 5s); default idle keepalive is
  30s; read timeout default 10s, write timeout 45s. Budget persistent client
  and monitor connections and limited keepalive; health/control do not bypass
  raw TCP saturation.
- Native work is weighted: each non-scroll command costs 1, scroll costs one
  unit per wheel detent, guarded single-step adds 1, guarded targeted
  click/right-click adds 2, geometry/focus reads cost 1. A batch is admitted
  atomically as its total cost. With default max batch 32 and scroll magnitude
  10, a worst-case all-scroll batch costs 320 units, exceeding default
  per-principal burst 32/global burst 100; that batch is deliberately rejected
  whole with 429. Size `rate_limit.burst`/`global_burst` for the intended job
  mix or lower max scroll/batch limits; never silently split or replay an
  ambiguous batch.
- Outcome registry default capacity 4096 records and retention 5 minutes after
  close/completion; live-lease records are protected. At 10 unique admitted
  jobs/s a single long lease fills it in ~409.6s; multiple recently closed
  leases also consume capacity. Size `execution.outcome_capacity` from peak
  live-lease unique request IDs + retained earlier leases + margin, rotate
  leases deliberately at safe boundaries, and watch
  `rbee_outcome_registry_records` / `rbee_outcome_registry_capacity`. Capacity
  backpressure is `503` with `Retry-After: 1` before side effects; never
  disable dedup to reclaim space.
- Default lease duration 60s exceeds default max command timeout 30s; renew
  early without unbounded retries. Default SDK timeout 20s vs effective command
  timeout 10s (max configured 30s); release upper bound is
  `execution.command_timeout + execution.cleanup_timeout + 100ms` (default
  15.1s). Distinguish client/transport deadlines from authoritative executor
  outcomes; reconcile via outcomes, do not infer no side effect.
- Supervisor shutdown/wait budget default 35s plus overhead; the example uses
  `stopwaitsecs=45`. Increase it when configured shutdown/cleanup budgets grow;
  do not silently truncate budgets.
- Monitor actual fixed metrics (labels are fixed; no dynamic secret IDs):
  `rbee_outcome_registry_records`, `rbee_outcome_registry_capacity`,
  `rbee_executor_active_job`, `rbee_executor_queue_depth`,
  `rbee_executor_job_worker_duration_seconds`,
  `rbee_executor_job_admission_to_terminal_seconds`,
  `rbee_admission_denials_total`, `rbee_lease_ownership_state`,
  `rbee_desktop_observation_known`, `rbee_executor_faults_total`, and the
  handler-slot/TCP gauges documented in [../docs/metrics.md](../docs/metrics.md).
  Keep semantics: aggregates are monitoring signals, not audit/delivery proof.
- Use a dedicated `metrics.read` principal with the same desktop grant; scrape at
  a modest interval with jitter (for example 30s) and bounded exponential
  backoff on connection/429/5xx failures. Do not scrape in a tight loop; a
  failed scrape never classifies a desktop as faulted. Scrape budgets are
  independent of native work (2/s burst 2 per principal, 5/s burst 5 global,
  2 handler slots). Transport/connection failures are handled with bounded
  backoff; no automatic retry of uncertain commands.
- Fleet bandwidth estimate using the fixed D05-R schema: typical payload
  ~97,478 bytes (51 families, 1,220 series, 1,322 lines; defensive limit
  256 KiB, max fixed width 120,339 bytes). For N VDIs scraping every T seconds
  with no compression: typical `≈ 97.5 kB × N / T`, worst-case fixed width
  `≈ 120.3 kB × N / T` (e.g. 100 VDIs at 30s: ~325 kB/s typical, ~401 kB/s
  worst-case; 1000 VDIs at 30s: ~3.25 MB/s typical, ~4.01 MB/s worst-case
  before protocol overhead). Collector cardinality is ~1,220 series/target plus
  external metadata. The historical 19.8ms local average scrape time is a small
  experiment, not a universal latency promise. Logs and authoritative outcomes
  remain the reconciliation path, not metrics.

## Deployment acceptance checklist and current limits

Before any VDI deployment is approved:

- [ ] verified source revision/patch SHA-256 and snapshot source/context
      manifests; Go 1.26.12, `GOTOOLCHAIN=local`, `GOAMD64=v1`, controlled
      cleared inherited compiler/CGO environment, `GOWORK=off`/`GOENV=off`/
      empty `GOFLAGS` and unchanged module/tool pins; native build ELF/ldd/
      build-info closure verified on matching runtime (or Alpine 3.24.4
      container recipe built and smoked with immutable inputs, exclusive tag
      ownership, classified negative smokes, unchanged image ID and recorded
      image manifest/history/rootfs inventory); container-native Xvfb event
      smoke is available as opt-in local container-lab evidence and is not a
      production VDI qualification;
- [ ] isolated per-VDI generation/config/secrets with owner-only modes and
      ownership, no raw secrets in repo/artifacts/argv/env/logs/image layers;
      CA signing key/client material excluded from runtime mount;
- [ ] strict loaded config with loopback host, `allow_remote:false`,
      `api.enable_v1:false`, explicit desktop ID, metrics off unless dedicated
      grant;
- [ ] owned authenticated X11 display with restricted socket/Xauthority;
      no host X socket, host display, TCP X11, `xhost +`/`-ac`; separate
      browser/RBee identities where feasible and enforced network-plane
      separation from browser to management loopback; if not feasible, mark
      lab-only/not production eligible;
- [ ] single-owner supervisor/launch guard verified, no automatic restart or
      startup retry, bounded logs/control socket, signal/exit-status
      propagation and shutdown budget >= configured drain+cleanup;
- [ ] bounded readiness and TLS/mTLS identity checks, authenticated
      capabilities/identity/fresh lease, no commands before readiness and new
      ownership;
- [ ] sequential token/mTLS rotation and rollback procedure tested in the lab;
      no overlapping same-display replacement, no in-place active credential
      overwrite, no revoked credential resurrection;
- [ ] capacity/outcome/rate/connection budgets sized for workload, dedicated
      metrics scraper, backoff and fleet bandwidth planned;
- [ ] known risk review: D09 implemented the explicitly maintainer-approved Go
      1.26.12 patch upgrade; D14 fresh `govulncheck` on final source/toolchain/
      current DB exits 0 with no reachable Go vulnerabilities (bounded
      reachability evidence, not a clean claim for image scanners/CodeQL),
      RobotGo mid-CGO display loss can terminate the process and requires
      supervisor reset, X11 shared-display trust limitation, no native arm64
      qualification, and controlled local browser fixtures are not a production
      target VDI/browser qualification. D14 implements the approved audit
      privacy policy: caller-supplied request IDs are omitted from every audit
      log format/level while API/SDK validation, replay/conflict semantics and
      outcome lookup are unchanged; earlier D05 T27 open-policy text remains
      historical. D14 authorises verified local Trivy scans of exact immutable
      image IDs and compatible CodeQL preparation; exact scanner/CodeQL results,
      coverage gaps and any remaining external blockers are recorded in
      external D14 validation evidence, not inferred from the build receipt or
      workflow presence. Real isolated Supervisor 4.2.5 parse/start/stop policy
      tests and container-native/browser fixtures are available opt-in and
      recorded in release-validation; target VDI Supervisor/account/browser
      policy remains an operator/external gate;
- [ ] maintainer review of the published increment and successor CI on the
      published SHA; published D12 baseline `9aae4f8` has a completed successful
      CI run, while D14 publication and successor CI/CodeQL remain pending; no
      commit/push/merge/tag, CI rerun or production deployment is performed by
      this repository task.

Current D14 delivery status is **local audit-privacy change and measured
validation evidence only; publication, successor CI and external
scan/CodeQL/platform gates remain separate**. D14 removes caller-supplied
request IDs from all command/batch/replay/rejection/conflict/outcome-read audit
logs in JSON and text formats at every level, with stronger regression coverage
and unchanged API/SDK validation, deduplication, replay/coalescing, conflict
responses and authoritative outcome retrieval. D14 approved Trivy acquisition
and scanning must bind a verified pinned scanner/database and findings/triage to
each exact immutable local image ID; D14 CodeQL preparation must verify workflow
action/runtime compatibility and keep any exact-SHA analysis/alert triage
separate from workflow configuration. Controlled local Chromium/Firefox
fixtures, container ownership/immutable-ID regression, default-local-builder
enforcement and container-native release-qualified smoke remain local
owned-display/namespace evidence only. Go 1.26.12 pins, module versions, package
locks, security defaults and output modes are unchanged from published D12;
native arm64/target VDI/browser/account/network/Supervisor qualification remains
unqualified, production remote activation remains disabled and requires
explicit future approval, and the external D14 report carries exact artifact,
scan and successor statuses. The D08 read-only CROWler assessment remains
historical source evidence only; no CROWler implementation
or downstream integration was performed.
