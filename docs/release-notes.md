# RBee release notes

## Current release — December 2026

This release completes the local hardening refactor. RBee is a loopback-only
service for one isolated Linux X11 desktop. It is intended for supervised VDI
use, not for direct exposure to an untrusted network.

The exact source revision, commands and evidence are recorded in
[release-validation.md](release-validation.md). There is no release tag or
published artifact associated with this workspace.

## Highlights

### API v2

- `POST /v2/commands` and `POST /v2/commands/batch` are the primary command
  routes.
- `GET /v2/geometry` returns live display bounds and generation.
- `GET /v2/focus` returns a bounded live focus observation with a process-local
  token and focused-window bounds when focus is known.
- Optional v2 `expected_focus` guards check live focus before `type`, `keyTap`,
  `click` and `right_click`, including before both steps of a targeted click.
- `POST /v2/sessions` and the session routes provide exclusive leases.
- `GET /v2/capabilities` advertises enabled API versions and features, including
  `focus_observation` and `focus_guard`.
- `GET /v2/requests/{request_id}` returns authoritative request outcomes.

### Leases and idempotency

- Every command and batch requires an exclusive desktop lease.
- Leases have renewal, expiry, generation fencing, cleanup-before-handover and
  retained release status.
- Request IDs provide at-most-once execution within a bounded retention window.
- In-flight retries coalesce; conflicting reuse is rejected.
- Accepted idempotent requests survive client disconnects and publish
  authoritative outcomes.

### Desktop correctness

- One serial executor owns every native call, including probe, geometry and
  focus observation.
- Absolute whole-job deadlines and bounded cancellation grace.
- Startup display/XTEST probe gates readiness and root geometry is read with a
  checked `GetGeometry` request requiring origin `0,0`.
- V2 targeted clicks move and click as one logical command.
- V1 click coordinates remain ignored for compatibility.
- Bounded short-lived XGB focus observation reports `known`, `none` or `unknown`
  without exposing window identifiers or titles; negative and partly offscreen
  window bounds are preserved.
- Focus tokens are HMAC values bound to instance, desktop, observed tuple,
  geometry generation and revision; any observed change invalidates older tokens
  and no token/window-ID registry is retained.
- Guard checks run on the serial worker before native dispatch with
  lease/context, geometry and focus precedence; stale focus returns stable
  `stale_focus` and partial targeted-click outcomes never click.
- Exact printable-ASCII typing and a conservative key allow-list.
- Fault fencing for unavailable, uncertain or stuck native calls.

### Security

- Bearer-token, TLS bearer-token and mTLS profiles.
- Explicit desktop grants and action scopes; focus observation requires
  `desktop.read`, a desktop grant and no lease.
- Three-stage admission with work-weighted per-principal/global budgets.
- Strict configuration and credential JSON, including duplicate-key rejection
  and depth limits.
- Bounded structured audit events with fixed fields and no payload logging;
  audit records omit caller-supplied request IDs in all formats and levels
  while request IDs stay part of validation, replay/conflict semantics and
  authoritative outcomes; focus tokens are returned only to authorised focus
  clients and never logged, raw X11 window identifiers are neither returned nor
  logged, and typed text, bearer tokens and private-key material are never
  logged.
- Bounded accepted TCP connections (`server.max_connections`, default 128),
  TLS handshake/read/write/idle timeout discipline, descriptor-validated secret
  file opening and shutdown cleanup of idle/handshaking sockets.
- Loopback-only startup policy in this revision; the shared future private-bind
  policy validates explicit private literals but is not a remote activation
  switch.

### Client

- `pkg/client` supports v2 lease acquisition, renewal, release, status, command,
  batch, geometry, focus observation, capabilities and outcomes.
- `WithLease` returns a bound copy without mutating shared clients;
  `WithLeaseBinding` additionally binds the desktop, instance and generation,
  including bound lease renewal/status/release, geometry, focus and capability
  validation.
- Focus responses, capability coherence and `stale_focus` status/outcome
  mappings are validated by the SDK.
- TLS and mTLS transports are supported.
- The default timeout is 20 seconds.

### Observability and supervised recovery

- Optional `GET /metrics` is registered on the existing management listener
  only when `observability.enable_metrics=true` (default `false`; old configs
  load disabled). Scrapes require the active security profile, an explicit
  `metrics.read` scope and the configured desktop grant; `desktop.read` alone is
  insufficient. The route rejects queries/bodies/other methods, requires no
  lease, never calls the native backend, charges no native work and creates no
  request outcome record, and remains accessible while faulted or draining.
- The metrics collector is per-process (no global singleton), fixed-schema and
  bounded, with no unbounded maps or dynamic/high-cardinality labels. It renders
  a deterministic 51-family, 1,220-series, 1,322-line Prometheus text exposition
  0.0.4 after releasing executor/collector locks; typical payloads are about
  97 KiB, the worst-case fixed-schema width is 120,339 bytes, and rendering
  refuses payloads over 256 KiB. Families cover executor state/queue/ownership,
  admitted/terminal jobs with exact-kind correlations, work units, legacy and
  extended fixed-bucket durations, queue wait, admission-to-terminal and actual
  worker latency, outcome-registry gauges, startup/periodic probe observations
  and ages, lease operations/transitions, cleanup confirmed/unconfirmed/late
  results, maintenance results/skips, fixed fault reasons, request replay
  terminal/coalescing/conflicts, HTTP route/status/duration accounting, fixed
  admission denial stage/reason pairs, handler-slot in-use/capacity gauges and
  bounded TCP listener counters. See [metrics.md](metrics.md).
- Lifecycle transition logs are delivered through a bounded single-consumer
  queue outside the executor lock; a stalled log handler cannot block native
  work or shutdown, and overflow drops only diagnostic events, never state or
  fault counters.
- Periodic probe observations are staged in the job outcome and update cached
  geometry/age only at the first authoritative commit after current-state,
  stop/cancellation, context and lease checks. Invalid nil-error observations
  fault once without updating geometry or age; late fenced or cancelled returns
  cannot revive an observation or double-count its outcome/duration.
- Metrics scrapes share pre-authentication admission and the TCP connection cap
  but use a separate small scrape budget (2/s, burst 2 per principal; 5/s, burst
  5 global) and 2 scrape handler slots, independent of native work and control
  budgets.
- `desktop.probe_interval` (default `15s`, env
  `RBEE_DESKTOP_PROBE_INTERVAL`) adds a periodic idle display probe on the
  single serial worker. Legal values are `0s` (disable periodic only; startup
  probe remains mandatory) or `1s..10m`. Ticks admit at most one non-accumulating
  maintenance job only when ready and idle, including a valid unexpired leased
  idle state; they skip client work, release/cleanup, drain, fault, starting and
  invalid-lease states. The probe calls only `backend.Info`, does not mutate
  lease/focus/token/input/user-record state, and updates geometry/probe age only
  while current. Cooperative stop cancellation during shutdown/release is
  cancelled without faulting a healthy desktop; genuine failure, timeout or
  non-cooperative calls use the existing fault/fence machinery.
- Fixed D05-A geometry admission accounting: a pre-cancelled or lock-cancelled
  geometry context is rejected before charging or enqueueing, with locked
  child-context checks matching focus admission; accepted jobs remain charged
  and consume one work unit.
- Structured lifecycle/fault events use bounded fixed fields (`executor state
  transition`, `from`, `to`, `reason`) in both JSON and text formats, log once
  per actual transition, never include raw backend errors/secrets, and emit no
  per-tick log for successful idle probes. See
  [supervisor-runbook.md](supervisor-runbook.md).
- Deterministic, race and loopback/TLS/mTLS tests for fixed metrics schema and
  counts, scrape auth/scope/admission/redaction, D05-A zero-charge regression,
  idle probe skip/single-flight/current-update/fault/cooperative cancellation/
  logging, config strictness and repeated-scrape descriptor/goroutine
  stability.

### D14 audit privacy and security assurance preparation

- **Audit privacy now omits caller request IDs:** command, batch, replay,
  submission-rejection, conflict and outcome-read audit events never include
  the caller-supplied `X-RBee-Request-ID` or outcome path value in JSON or text
  logs at any level. No hash, truncation, alias or replacement correlation
  field is logged and no audit event is suppressed; messages, severity,
  principal, action, effect, completed/total counts, replay status and stable
  `error_class` values (including `request_id_conflict`) remain. Existing D05
  and D06-R/D07 audit tests were updated with stronger negative assertions, and
  D14 adds writer/HTTP/coalescing matrices for V1/V2 single and batch terminal
  branches, JSON/text debug/info/warn/error thresholds, maximum-length IDs,
  invalid/duplicate headers, ownership, outcome lookup and metrics redaction.
- **API/replay contracts unchanged:** request IDs remain validated and present
  in HTTP responses and typed outcomes, lease-bound fingerprints, conflict
  detection, at-most-once execution, coalescing, replay and authoritative
  `GET /v2/requests/{request_id}` retrieval. Operators that correlated logs by
  `request_id` must use the authenticated outcome API; historical logs are not
  modified. Earlier D05-D13 release-note entries describing the open policy
  remain historical.
- **Approved local scanning and compatible CodeQL preparation:** D14 authorises
  acquisition of a pinned, verified official Trivy release and vulnerability
  database for local scans of exact immutable local images, and minimal CodeQL
  preparation/configuration only where repository compatibility and permissions
  permit. Scanner binary/database identity, exact commands, immutable image IDs,
  findings/triage and coverage gaps are kept in external validation evidence;
  a successful scanner invocation is not a blanket security clearance. CodeQL
  workflow syntax or an unrelated successful CI run is not CodeQL analysis; any
  exact-SHA analysis and alert triage, or remaining permission/setup blocker, is
  reported separately in the external D14 validation record.

### Deployment and credential isolation

- Added `deploy/`: verified native host build recipe (`build.sh`), immutable
  linux/amd64 container recipe (`Dockerfile`, `build-container.sh`, exact APK
  package lock), strict loopback config examples for `local_token`, `tls_token`
  and `mtls`, lab-only ephemeral provisioning (`provision-lab.sh`), and a
  Supervisor example (`supervisord-rbee.conf.example`). The initial D06 lab
  container recorded pinned Alpine 3.20 musl digests as historical evidence;
  D06-R supersedes that unsupported deployment base with normally supported
  Alpine 3.24.4, the checksum-verified official Go 1.26.11 archive, unprivileged
  UID 10001, no EXPOSE/port publication and no runtime download/build
  toolchain.
- Added `cmd/rbee-deploy` and `internal/deployment`: a small bounded readiness/
  lifecycle helper (`wait-ready`) with finite monotonic deadlines, per-request
  timeouts, PID liveness, verified TLS/mTLS and distinct exit statuses for
  ready/unreachable/faulted/draining/process exit/unready/setup error, plus a
  cross-process per-display launch guard (`launch`) using canonical `:N`
  display validation, owner-only Xauth/socket/lock directory and a protected
  non-blocking exclusive `flock` inherited across `syscall.Exec`. Lock
  availability after a crash is explicitly not health evidence; no stale-PID
  kill or automatic restart is provided.
- Added lab provisioning secrets generation with protected `0700`/`0400`
  generations, per-role unique tokens or short-lived TLS/mTLS CA/leaf keys with
  correct SAN/EKU/CA-key separation and fingerprint/digest mappings, strict
  owner/mode/parent validation, fail-closed bad material handling and no raw
  secret in output, argv, environment or logs. `deploy/README.md` documents
  trust boundaries, same-X11-display responsibility, network separation,
  secret lifecycle/revocation/retention, capacity/fleet sizing/metrics
  budgets, Supervisor preconditions and the safe sequential token/mTLS
  rotation and rollback procedure that replaces the previous unsafe overlapping
  rotation text in `operations.md`/`security.md`.
- Added unit/lab tests for config examples, provisioning profiles and failure
  paths, launch guard/alias cases, readiness classification, Supervisor/Docker
  asset security policy, two real owned authenticated Xvfb VDI identities with
  separate credentials/leases/metrics/role isolation, token and mTLS sequential
  rotation/rollback, invalid replacement fail-closed, idle display-loss/reset/
  kill lifecycle, idle probe leaving pointer/focus/event stream unchanged,
  repeated build/start/stop/rotation cycles with FD/goroutine/temp/lock cleanup,
  untrusted-UID credential denial and cross-namespace loopback isolation.
- Historical D05/D05-R evidence tables remain unchanged; restored original D05
  T01–T32 and D05-R R01–R15 reconciliation is appended in
  `release-validation.md`. D06 lab evidence is historical local evidence only;
  its successor D06-R closure below records exact snapshot/context provenance,
  absolute readiness deadlines and descriptor-safe token reads, same-origin
  loopback validation, supported Alpine 3.24.4 qualification, real isolated
  Supervisor 4.2.5 execution, repeated in-process lifecycle and lease-denial
  closure evidence, and remaining external gates (successor CI/publication,
  arm64 CGO, browser/VDI, CodeQL, approved image/OS scanners and container-
  native Xvfb smoke) as pending/blocked.

### D06-R deployment safety closure

- Host and container builds now consume only an exact verified Git snapshot
  materialised by `deploy/snapshot.sh`; optional candidate patches apply once
  to the clean snapshot, while caller worktree/ignored files such as `go.work`,
  untracked files and ancestor workspaces cannot alter compilation. Controlled
  Go environment (`GOTOOLCHAIN=local`, `GOWORK=off`, `GOENV=off`, empty
  `GOFLAGS`, `GOPROXY` policy, `CGO_ENABLED=1`, verified Go 1.26.11) and
  source/context/image manifests are recorded; symlink, special, sensitive-
  looking and binary patch inputs fail closed.
- The container recipe moves to normally supported Alpine Linux 3.24.4
  (`v3.24`, supported through 2028-06-01) with immutable verified amd64 digest
  `alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b`
  and exact build/runtime package locks; initial D06 Alpine 3.20 remains
  historical lab evidence only. Approved OS/image-secret scanners and
  container-native Xvfb event qualification were unavailable/separate D07
  gates and are recorded BLOCKED, not clean.
- `rbee-deploy wait-ready` now enforces one absolute shared deadline across
  health/ready/metrics and bounded body reads, explicit literal loopback
  same-origin `/metrics`, strict one-active-state metrics parsing, mixed-
  profile rejection and descriptor-safe bounded owner-only token-file loads;
  readiness is observation only and not ownership/reset proof.
- Real isolated Supervisor 4.2.5 qualification is opt-in
  (`RBEE_SUPERVISOR_LAB_TEST=1`) and verifies parsed directives, no autostart,
  readiness independent of `RUNNING`, explicit start after display gate,
  competing same-display refusal, distinct display allowance, actual graceful
  exit 0 before replacement, new identity and invalid old lease/outcome/focus
  tokens, post-kill no auto-restart, startup failure no retry, bounded log
  rotation/redaction and owned-process SIGKILL escalation only after timeout.
- Original D05 T26 and D05-R R04 follow-up tests cover repeated in-process
  start/probe/lease/shutdown join cycles with bounded logger/fd/goroutine
  observations and HTTP expired/not-found/foreign/stale lease denials counted
  exactly once without native input while preserving request replay/outcome
  semantics and documented validated request-ID audit behavior.

### D07 deployment, provenance and qualification closure

- `deploy/snapshot.sh` now materialises the exact expected commit directly
  from canonical Git objects under a scrubbed Git environment with replacement
  refs, attributes, filters and hooks disabled; no `git archive`/export-ignore
  path is used. It compares materialised files against canonical tree modes
  and SHA-256 hashes, validates candidate patch full-index/tree metadata and
  applies patches only to an exact temporary candidate tree, never the caller
  worktree.
- `deploy/build.sh` clears inherited compiler/CGO/pkg-config/tool/cache
  overrides, pins `GOAMD64=v1`, verifies effective `go env` and tool identity,
  checks ELF type/ABI/build-info with `readelf`, `ldd` and `go version -m`, and
  records `build-manifest.txt` schema 3.
- `deploy/build-container.sh` serialises per-tag ownership with an owner-only
  `flock`, classifies negative startup/config/profile smokes by exact exit 1
  and bounded expected diagnostics (rejecting Docker engine statuses and
  signals as false positives), verifies the image ID is unchanged after smoke,
  records a disposable `docker export` rootfs tar inventory labelled as
  metadata rather than a security scan, and writes `container-manifest.txt`
  schema 4.
- Configuration loading shares the non-blocking Linux descriptor opener with
  protected secret readers (`internal/regularfile`), validates the opened
  descriptor via `fstat` for regularity/non-empty/bounded size/private write
  mode before bounded reading, and fails closed on FIFO/device/path replacement
  without blocking.
- Readiness checks an absolute shared deadline again after metrics parsing so
  a deadline crossing during parsing cannot publish a fault/drain
  classification; observability tests cover concurrent metrics traffic,
  render/snapshot allocation and retained-heap stability, and JSON/text
  redaction. Validated opaque request IDs remain intentionally present in
  command audit logs as an explicit open policy decision relative to the
  original D05 T27 wording; no credential, payload, lease ID, focus token or raw
  backend error is included.
- Local D07 qualification executed on owned native/lab resources: restored
  baseline readiness tests and full ordinary/race/CGO-free/vet/staticcheck
  gates; exact native Xvfb fixtures and 20/20 fresh + 20/20 same-server
  repetitions; D06 lab and real isolated Supervisor 4.2.5 lifecycle; private
  network-namespace IPv4/IPv6 token/mTLS transport; 18/18 shipped CLI remote
  refusal cases; final host/container builds; opt-in container-native Xvfb
  event smoke (23 checks); and opt-in Chromium/Firefox local fixtures covering
  click/text/key/scroll, window move/resize, DPR scaling, focus/stale guards,
  replay/outcomes, release denial and restart. Browser UI page-zoom shortcuts
  are explicitly not exercised because keyTap excludes modifier chords.
  `govulncheck` retains exit 3 with only the deferred Go 1.26.11 advisories
  `GO-2026-7052`/`7051`/`7049` fixed in Go 1.26.12. Approved
  scanner/database tooling, external CodeQL, target VDI qualification and real
  native arm64 CGO execution remain BLOCKED/external; local fixtures and
  container smoke are not production deployment approval.

### D12 inventory container ownership cleanup and final local release gates

- **Disposable inventory-container ownership is fail-closed:** the published
  D11 recipe verified the runtime image and receipt but treated a syntactically
  valid returned container ID as creation proof and force-removed it on later
  failure; an ambiguous create mutation/error could leave a container without
  name/attempt/disposition in `FAILED`. D12 checks the intended
  invocation-specific name absent before create, records the attempt/name/
  expected immutable runtime image before the side-effecting call, creates
  only with an invocation label, private `--cidfile`, `--network none` and the
  verified runtime ID, and verifies full canonical ID, exact name, invocation
  label, immutable image and never-started `created`/not-running state together
  through typed inspect before export or cleanup. Export uses the verified full
  ID; only a verified own container is removed with ordinary non-forced `rm`,
  and absence of that exact ID must be confirmed before
  `rootfs_inventory_container_removed=true`, schema 5 receipt or tag
  publication. Removal errors remain build failures; unverified/unrelated/
  mismatched or malformed/daemon-error/timeout targets are preserved and
  `FAILED` records intended name, attempt/expected image, safely observed IDs,
  precise cleanup disposition and review marker. No force/image/name-guess
  deletion, new runtime capability, schema bump or dependency change is added.
- **Regression coverage and real smoke:** `TestD12InventoryContainerAttemptCleanup`
  covers create mutation/error with and without returned ID, malformed/missing
  IDs/CID evidence, conflicting CID evidence preserving unrelated containers,
  pre-existing same-name refusal, wrong image/label/name/running state
  preservation, pre/post/remove inspect permission/engine/timeout/malformed/
  no-such classification, removal fail/mutate/error/unconfirmed retention,
  export failure cleanup, normal success verified receipt, F1/D11 dispositions
  and unrelated sentinels. `TestD12RealInventoryContainerSmoke` is an opt-in
  normal real-Docker create/inspect/ordinary-remove/absence smoke with no
  fault injection. The previous D08 image-mismatch expectation was corrected
  from deletion to verified preservation.
- **Audit policy and external gates unchanged:** D05 T27 remains
  **OPEN/PARTIAL** (no approval supplied for removing raw caller request IDs);
  fresh `govulncheck` exits 0 with no reachable Go vulnerabilities (not general
  clearance). Approved external OS/package/image-secret scanner/database
  prerequisites and CodeQL remain **BLOCKED** with the D11 bounded plan and
  maintainer-owned sequence; native arm64 CGO and target VDI/browser/account/
  network/Supervisor qualification remain external/unqualified. Readiness is
  local-only for the measured scope; publication and successor CI remain
  pending maintainer action, with no D13 or production claim.

### D11 ambiguous tag reconciliation, lab invocation scope and release readiness

- **Ambiguous final-tag publication is reconciled, not assumed:** the published
  D10 container cleanup recorded the tag publication attempt only after
  `docker tag` returned success; a daemon mutation followed by a CLI error
  could leave the final tag behind without reconciliation or a `FAILED`
  disposition. D11 records the attempt before the side-effecting call, keeps
  the existing per-tag lock held through cleanup, and classifies the actual tag
  as confirmed absent, verified own runtime ID, other/retagged target or
  unconfirmed (permission/engine/timeout/malformed inspection). Only a verified
  own tag is untagged, followed by an absence re-check; unconfirmed/retagged
  targets are retained and `FAILED` records `image_tag`, attempted status,
  precise `tag_cleanup`, observed canonical ID when applicable, and stage/runtime
  IDs. It never force-removes an immutable image or unrelated tag and never
  writes a success receipt on failure. The same attempt-before-tag ordering was
  applied to the lab's temporary base alias; the lab derived-tag path already
  recorded its attempt before the derived build. Regression
  `TestD11AmbiguousContainerTagPublication` and `TestD11LabAliasAttemptCleanup`
  cover mutation/error, retag preservation, inspection uncertainty, removal
  failure/confirmation, normal success, F1 pre-tag hash failure and alias
  cleanup.
- **Release-qualified lab invocation and provenance scope documented:** D11
  documents the exact outer `go test` invocation, build tags, environment
  variables (including the required `RBEE_CONTAINER_LAB_CANDIDATE_PATCH` for
  candidate-snapshot receipts), pinned Go 1.26.12 controls and clean-tree versus
  exact-patch prerequisites. The procedure binds verified source/context
  manifests, working-tree bytes/modes, controlled fixture-driver build and
  immutable runtime image; it explicitly does not claim standalone
  cryptographic attestation of the already-compiled outer test binary or
  protection from an arbitrary malicious toolchain/host.
- **Audit privacy remains OPEN/PARTIAL:** no explicit maintainer approval for
  removing raw request IDs from audit records was supplied for D11; existing
  raw-ID audit behavior, assertions, redaction, replay/idempotency/outcome
  contracts, API/SDK identifiers and metrics behavior are unchanged pending a
  separate explicit policy decision.
- **Readiness and assurance decisions:** fresh D11 `govulncheck ./...` on exact
  source/toolchain/current DB exits 0 with no reachable vulnerabilities (not a
  general security clearance; scanner binaries/databases and CodeQL remain
  absent/disabled/401-blocked). The bounded scanner plan is recorded as a
  maintainer approval checklist (no unapproved installation, database fetch or
  third-party upload). Local standalone readiness is accepted only for the
  measured local validation; exact published CI, privacy policy, external
  assurance, native arm64/target VDI and production authorization remain
  separately owned/pending or blocked.

### D10 receipt evidence and release-qualified source provenance

- **Container receipt evidence is fail-closed:** `deploy/build-container.sh`
  now computes every required evidence digest and inventory count through
  checked shell assignments, validates canonical lowercase SHA-256 digests and
  positive bounded counts against the actual files, re-verifies all values
  immediately before manifest construction, and validates the complete schema 5
  receipt (field set, fixed runtime/Go/Docker/backend/smoke fields, IDs and
  cross-field identity relationships) before the final tag is published. The
  success manifest is published last after the tag is re-verified; failed
  evidence reads/counts or manifest publication leave `FAILED` and no success
  manifest, preserve unrelated tags/images and remove only owned tag/container
  state using the existing owner-aware cleanup rules. No schema bump, new
  endpoint, capability or security-default relaxation is included.
- **Release-qualified lab source and driver provenance:** the container-native
  lab now reconstructs the source from the receipt's exact base revision and
  candidate patch through `deploy/snapshot.sh`, requires generated
  source/context manifests to match the receipt/evidence and the working tree
  files/modes/hashes to match that verified manifest, rejects extra
  Go/workspace/environment/helper files, and distinguishes clean committed
  `release-clean` trees from exact-byte `candidate-snapshot` patches. The lab
  driver is built from the verified snapshot in a controlled Go 1.26.12
  environment (`GOTOOLCHAIN=local`, `GOWORK=off`, `GOENV=off`, empty `GOFLAGS`,
  `GOPROXY=off`, `GOSUMDB=sum.golang.org`, `CGO_ENABLED=0`, private
  `GOTMPDIR`/`TMPDIR`, verified modules) and its build/source/patch binding is
  recorded in lab evidence; ambient contamination and mismatches fail before
  Docker/cleanup. Ad hoc mode remains explicitly labelled
  `ad_hoc_not_release_qualified` and no target CROWler/VDI capability was added.
- **TLS timeout test investigation:** the published D09 first race-attempt
  failure of `TestD04TLSHandshakeTimeoutAndInvalidHandshakesReleaseSlot`
  under unrelated host load was preserved and analyzed; the failure shows a
  legitimate 150 ms test timeout handshake racing scheduler delay, not a
  production data race or protocol defect. Repeated focused ordinary and race
  runs (including restricted `GOMAXPROCS=1`/`2` runs) pass without modification;
  no production timeout, security default or test assertion was relaxed.
- **Audit policy and assurance remain explicit:** the D05 T27 raw request-ID
  audit policy remains **OPEN/PARTIAL** with existing behavior, assertions,
  redaction, API/SDK identifiers/replay/outcome contracts unchanged. Fresh
  `govulncheck ./...` on Go 1.26.12/current database exits 0 with no reachable
  vulnerabilities; approved external scanner binaries/databases remain absent
  and CodeQL remains disabled/without exact-SHA analysis and alert API
  authentication (401), so both are **BLOCKED**, not clean. Native arm64 CGO,
  target VDI/browser/account/network/Supervisor qualification and downstream
  implementation remain external/unqualified; no D11 scope or production
  integration is claimed.

### D09 release assurance, receipt isolation and security decisions

- The D08 CI CGO-free failure `TestD04ResponseLossReplayConflictAndCoalescing`
  was traced to the test fixture polling outcome reconciliation over HTTP while
  the finite control budget is five requests per principal; the test now waits
  on in-process state/metrics with a deterministic coalescing assertion and
  spends exactly the finite five-token burst, with a separate fake-clock test
  proving burst, denial and refill independence from native work. Production
  rate limits/bursts were not relaxed; the limiter's injected clock check now
  uses `DelayFrom(now)` so the existing nil-default seam behaves consistently.
- Output ownership is atomic and cross-recipe: both `deploy/build.sh` and
  `deploy/build-container.sh` share a fixed per-UID path-keyed lock and
  exclusive `mkdir`/owner-marker claim, reject aliases/symlinks/late paths and
  publish a final manifest last without replacing existing entries. Host builds
  retain existing empty output-directory support only for owner-only `0700`
  directories and create new paths otherwise; output/evidence directories are
  `0700` with private file modes and explicit `FAILED` records without a valid
  success receipt. Manifest publication failures clean only this invocation's
  files. Historical container schema 5 remains schema 5 with new backend
  provenance fields; host schema 3 is preserved.
- Container and lab Docker usage now explicitly enforces the default local
  daemon/builder: `DOCKER_HOST`, `DOCKER_CONTEXT`, `BUILDX_BUILDER`,
  `BUILDKIT_HOST`, `BUILDX_CONFIG`, `DOCKER_CONFIG` and `DOCKER_BUILDKIT` are
  refused when set, effective context/version/buildx/builder driver/endpoint/
  node/status/BuildKit are inspected and bound (`--builder default` for both
  build stages and the derived lab fixture), and non-secret provenance is
  recorded. Tested supported CLI/buildx behaviour is Docker 29.9.2-ce, buildx
  0.38.1 (v0.38.1), BuildKit v0.34.0; inspection errors fail closed. Lab Docker
  commands/driver builds have bounded duration/output and independent bounded
  teardown; cleanup distinguishes unambiguous absence from permission/engine/
  malformed/timed-out states, stops destructive cleanup for uncertain ownership
  and retains known IDs for review.
- Release-qualified lab evidence requires an exact schema 5 source build
  receipt and expected runtime image ID, validates source/context/patch
  identity, source HEAD, evidence hashes, package/repository inventory, image
  metadata/labels, and binds derived results to that receipt. Ad hoc mode
  remains available but is explicitly labelled
  `ad_hoc_not_release_qualified`. Evidence directories are private, exclusive
  and never reused; success summary is written only after complete verification
  and confirmed cleanup, while failures leave `FAILED` and no success manifest.
- **Go patch upgrade:** maintainer approval for Go 1.26.12 was explicitly
  recorded and is implemented across `go.mod`, workflows, Dockerfile, build
  scripts/tests and current docs with verified official archive hashes
  (`625e6b...` amd64, `f9d17b...` arm64). Release native builds retain
  `CGO_ENABLED=1` for RobotGo/X11; CGO-free execution remains a separate
  portability/control-mode check. `govulncheck ./...` on exact source/toolchain
  exits 0 with no reachable vulnerabilities; external scanners/CodeQL and native
  arm64/target VDI remain BLOCKED/unqualified.
- **D05 T27 audit privacy decision remains OPEN/PARTIAL:** the maintainer
  approved only the Go patch upgrade; raw request-ID audit logging/tests and
  API/SDK identifiers/redaction contracts are unchanged pending explicit audit
  policy approval. No production readiness or downstream integration is
  claimed.

### D08 release-safety closure and downstream read-only review

- Container builds now use a fixed per-operator lock domain independent of
  caller `TMPDIR`, reject remote/alternate Docker daemon contexts, create no
  predictable `-build` tag, distinguish ambiguous daemon failures from
  confirmed tag absence, build with `--iidfile` full immutable IDs plus
  provenance labels, run all checks/smokes/rootfs inventory against immutable
  IDs, publish the final tag only after validation, and write
  `container-manifest.txt` schema 5. Failed builds leave created IDs in
  `FAILED` for operator review instead of force-removing unverified images or
  unrelated tags. Historical schema 4 receipts remain historical evidence.
- The opt-in container-native Xvfb lab binds a verified runtime image through
  an immutable alias, verifies full runtime/derived IDs, labels, binary hashes
  and runtime package closure (rejecting changed runtime packages) separately
  from fixture-only pinned additions, and cleans only recorded owned resources.
- Browser lab helpers now use a cleared explicit sanctioned environment and a
  minimal fixture-owned sanitized `/etc` (no broad host `/etc` mount), verify
  synthetic environment/file-marker absence in runner and child, and report
  missing requested browser targets individually as BLOCKED. Controlled local
  Chromium/Firefox fixtures remain display-scale/window-geometry qualifications
  only; page zoom and target VDI/browser/Google Chrome are not qualified.
- Go `1.26.11` pins remain unchanged pending explicit maintainer approval of a
  coordinated Go `1.26.12` patch upgrade (official release/security metadata
  and checksum recorded, `govulncheck` remains exit 3 with only known deferred
  `GO-2026-7052`/`7051`/`7049`). D05 T27 request-ID audit field remains an
  explicit open policy decision. Approved OS/package/image-secret scanners and
  CodeQL remain BLOCKED; local synthetic/CI evidence is not a clean scan or
  production approval.
- Read-only review of The CROWler `develop`/`main` identified browser-visible
  legacy `/v1/rb` document-context XHR, unsafe fallback/status conflation,
  direct `/opt/bin/rbee` `seluser` launch with unconditional `autorestart=true`,
  and log filtering as incompatible with RBee's current authenticated private
  management and launch/reset policy. No CROWler code,
  configuration or integration was changed; a separately authorised
  security-focused downstream review remains required. D08 validation also
  corrected historical D07 gate-name/inventory traceability without altering
  historical prose and appended the 217-row retrospective reconciliation.

## Breaking changes

- API v1 is disabled by default. Set `api.enable_v1=true` to register
  `/v1/rb` and `/v1/rb/batch`.
- Commands and batches require an authenticated principal and a lease header.
- The legacy anonymous startup is no longer sufficient. A credentials file and
  desktop grant are required.
- Configuration and credentials now reject duplicate JSON keys and nesting
  deeper than 64 levels.
- The default per-client burst increased from 10 to 32 so a full default batch
  can be admitted. Work is charged by command count, not one unit per batch.
- Rate admission happens after syntax, authorization, lease and request-ID
  checks; malformed or denied requests no longer consume authenticated budget.
- V2 coordinate commands require `expected_generation` from `/v2/geometry`;
  missing or stale generations are rejected before input.
- V2 `moveMouse` requires explicit coordinate presence. Programmatic callers
  must use `SetTarget` or `NewMoveCommand`; a bare
  `api.Command{Action: api.ActionMoveMouse}` is rejected rather than moving to
  `0,0`. Explicit `0,0` remains valid.
- V2 adds a `scroll` action with explicit signed `dx`/`dy` wheel detents. It is
  v2-only, acts at the current pointer, and is not a DOM or pixel scroll. Both
  fields are required, including an explicit zero, and `abs(dx)+abs(dy)` must
  be within the configured `execution.max_scroll_magnitude` (hard ceiling
  10000).
- Scroll work is charged one unit per detent, so a batch costs the sum of its
  logical costs. With the default cap of 10 and batch limit of 32, a worst-case
  all-scroll batch costs 320 units against the default per-principal burst of
  32 and global burst of 100. Size the burst or lower the scroll cap.
- A v2 focus guard adds one work unit to a single-step command or two to a
  targeted `click`/`right_click`. Guarded commands also have a distinct request
  fingerprint; unguarded command fingerprints and costs are unchanged.
- `expected_focus` is v2-only on `type`, `keyTap`, `click` and `right_click`.
  `moveMouse`, `scroll`, v1 commands and backends without focus observation
  reject it. A single stale guard returns `409 stale_focus`; a batch reports the
  failed item and skips the suffix.
- `GET /v2/focus` requires `desktop.read`, rejects query strings and bodies, does
  not require a lease and consumes one native work unit. Focus tokens are
  returned only to authorised focus clients and never logged; they are
  process-local, invalidated by observed focus/bounds/window/generation changes
  and cleared by restart or fault. Focus guards do not validate that a pointer
  target belongs to the focused window or guarantee delivery to a browser.
- `server.max_connections` defaults to 128 and bounds accepted TCP sockets
  including TLS handshake, idle and slow connections, independently of handler
  concurrency. The shipped CLI still rejects `server.allow_remote=true`; future
  private-network bind policy accepts only explicit private numeric literals
  with TLS and rejects wildcard/public/multicast/link-local/DNS hosts.
- Secret and private-key file loading uses a non-blocking Linux descriptor and
  validates the same opened descriptor via `fstat` before bounded reads; FIFOs
  and path swaps cannot block startup. Non-Linux secret reads fail closed.
- V2 responses carry a typed outcome with lease/instance identity and stable
  error codes. Clients must inspect it rather than assuming 2xx means success.
- Audit logs omit caller-supplied request IDs in every format and level,
  including command/batch outcomes, replay, rejection, conflict and outcome
  reads. Consumers that parsed the former optional `request_id` log attribute
  must use `GET /v2/requests/{request_id}` or other safe fields; API/SDK
  identifiers, validation, fingerprints and replay/conflict semantics are
  unchanged.
- Request-ID records are bound to the originating lease; live-lease records are
  never expired or evicted. Capacity exhaustion rejects new identifiers.
- TLS private keys must be restricted from group/other users and are validated
  through their opened descriptors.
- Duplicate Authorization, lease or request-ID headers are rejected.
- Lease control/reconciliation has a separate bounded budget from native work.
- Leases, request outcomes, focus tokens and metric counters do not survive
  restart.
- `desktop.probe_interval` defaults to `15s`, so existing configurations gain
  the periodic idle display probe unless they set `0s`. The startup probe remains
  mandatory. The probe only calls `Info` while idle/eligible and never mutates
  lease/focus/token/input/request state; a genuine failure/timeout fences the
  executor.
- Metrics remain disabled by default; `/metrics` returns 404 unless
  `observability.enable_metrics=true`. Enabling it requires a principal with the
  new `metrics.read` scope and desktop grant. Existing principals without that
  scope receive 403 and continue to work normally on existing routes.
- `observability.enable_metrics` must be a JSON boolean; explicit `null`/
  non-boolean values and a `null` observability object are rejected. Probe
  interval `null`/malformed/overflow/out-of-range values fail startup.
- Executor lifecycle/fault transitions now emit bounded structured
  `executor state transition` records; fault transitions are error-level and
  emitted once, with fixed reasons and no per-tick probe logs. Log consumers may
  observe these additional fixed-field events.
- Optional metrics enablement adds `metrics.read` to the accepted credential
  scopes for token and certificate principals; a missing scope returns 403 on
  `/metrics`, not on existing routes.

Existing deployments must read [migration.md](migration.md) before upgrading.

## Compatibility

| Consumer | Status |
|---|---|
| Current `pkg/client` v2 API | Supported |
| Current `pkg/client` v1 helpers | Supported only with `api.enable_v1=true` |
| Legacy v1 clients with bearer token and lease added | Supported with v1 enabled |
| Unmodified legacy clients | Not supported: unauthenticated and lease-less |
| Unmodified CROWler client | Receives 401/404/409 and falls back to Selenium; downstream migration required |
| Wayland | Not supported |
| Multiple X screens/monitors | Not supported |
| Non-ASCII type text | Not supported |
| Held inputs | Not implemented |
| V1 scroll | Not supported; v2 `scroll` uses wheel detents |
| Focus observation and guards | V2 only; v1 and unsupported backends reject `expected_focus` |
| Older servers without focus capabilities | Usable for non-focus operations; guards rejected locally/unsupported |

## Release-gate remediation

The release gate was revalidated after the first documentation candidate. The
executor now protects live-lease request records, binds deduplication to the
originating lease, serialises cleanup on the native worker, commits one terminal
outcome, rechecks lease/context/geometry at native dispatch boundaries, and
exposes typed v2 outcomes with identity and stable error codes. Configuration
and credential parsing, secret-file permission checks, duplicate headers,
work-admission rollback and keyed-limiter fail-closed behavior were hardened.

See [release-validation.md](release-validation.md) for the finding table,
regression matrix and unresolved conditions. Historically, the earlier
D07/D08 gate remained on Go 1.26.11 with three `net/http` findings fixed in Go
1.26.12. D09 subsequently completed the explicitly approved coordinated Go
1.26.12 patch upgrade; `govulncheck` on the source/toolchain/current database
exits 0 with no reachable vulnerabilities. External scanners/CodeQL were
BLOCKED at that time rather than clean; D14 separately authorised verified
local Trivy scanning and compatible CodeQL preparation, with exact results and
any remaining gates kept in external D14 validation evidence.

## Final gate hardening

The final loopback-core gate fixed the remaining lifecycle, SDK and admission
findings:

- a timed-out release observer is bound to its cleanup job, lease and
  generation and can no longer fault a later lease;
- a cleanup backend that returns success after its deadline is treated as
  unconfirmed;
- a blocking live geometry read is followed by a repeat lease/context check
  before input;
- v2 `moveMouse` requires explicit coordinates so a bare move cannot silently
  target `0,0`;
- command and batch outcomes are validated against the client lease, submitted
  command count, request identifier, completed prefix, failed index and effect;
  `WithLeaseBinding` adds desktop, instance and generation checks, geometry and
  capabilities validate identity and bounds, error envelopes must agree with
  the outcome code and HTTP status, and batch results (including the failed
  command's stable code) are cross-checked against the typed outcome;
  `Outcome` remains principal-wide and can reconcile a record from an earlier
  lease;
- v1 batch failures keep their plain error envelope while v2 batch failures
  use the same stable code in the per-command result and the typed outcome;
- native work is charged inside executor admission, after deduplication,
  lease, queue and capacity checks;
- control routes have a bounded handler-concurrency budget independent of
  native command slots.

D09 supersedes the historical 1.26.11 pin with the approved Go 1.26.12 patch
upgrade on the active source/toolchain; prior `govulncheck` 1.26.11 findings
are no longer reachable in the current scan (exit 0, no reachable
vulnerabilities; external scanner/CodeQL results are tracked under D14, not
inferred here). `staticcheck`
and `shellcheck` remain clean. The outcome registry is a hard
bound: live-lease records are never
evicted, and the default 4096 records cover roughly 410 seconds at 10 unique
admitted jobs per second. Long leases must be rotated and capacity sized; full
capacity is backpressure, not permission to disable deduplication.

## Known limitations

- Remote listeners are refused. mTLS is loopback-only in this revision.
- X11 has no per-client input isolation; the display/VDI is the isolation
  boundary.
- Leases, request outcomes and rate state are process-local.
- There is no distributed lease authority or cross-replica deduplication.
- Rate-limit state resets on restart; replicas do not share a global budget.
- An execution timeout after native input begins does not prove no side effect
  occurred. Do not automatically retry ambiguous commands.
- Automatic unfencing after a fault is not provided. Reset the display/VDI and
  start a new process.
- Cleanup is a serial-worker job. A non-cooperative cleanup can only bound the
  observer; it cannot be forcibly stopped by Go/CGO.
- External display resize/focus changes between OS operations cannot be
  eliminated even with generation checks or focus guards; do not guess
  browser-to-desktop coordinate offsets. Focus checks do not validate that a
  pointer target belongs to the focused window or guarantee delivery to a
  browser or other specific application.
- Focus observation is bounded to one root and input focus. It returns focus
  tokens only to authorised focus clients and never logs them; it does not
  return window titles, URLs, selection, enumeration or raw window identifiers,
  and does not implement window move/resize commands, focus stealing or
  monitoring.
- Focus tokens are process-local observation preconditions, not authentication
  or persistent window identities. They are cleared by restart or fault and are
  not valid across processes or instances.
- The TLS listener negotiates HTTP/1.1 on this revision (no HTTP/2 ALPN
  advertisement); connection-handshake bounds rely on Go 1.26.12's
  `ReadHeaderTimeout`/`ReadTimeout`/`WriteTimeout` minimum.
- Non-Linux platforms fail closed for security-sensitive secret-file opens;
  the supported runtime remains Linux X11. Bounded accepted sockets and private
  bind policy do not enable remote access; the shipped CLI still refuses it.
- Audit records go to the process logger only; there is no tamper-evident or
  remote audit sink. Audit records omit caller-supplied request IDs in every
  format and level; use authenticated outcome lookup for reconciliation.
- Client renewal is explicit; callers must renew before expiry or handle
  `409 lease_expired`.
- The outcome registry is globally bounded rather than per-principal.
- Metrics are optional, fixed-schema, process-local aggregates and reset on
  restart. There is no push exporter, separate metrics listener, dynamic
  request/principal/desktop labels or metrics endpoint for state/outcome details.
  Metrics are not audit logs and are not proof that an application received
  input. Scrape budgets are deliberately small; respect 429 and monitoring
  intervals. `/metrics` requires `metrics.read` plus the desktop grant.
- Periodic idle probing is only enabled by configuration, defaults to 15s and
  only runs `Info` when the service is ready and idle/eligible. It is not a
  continuous probe while commands/release are active, does not guarantee
  detection of a display failure that occurs during a blocking CGO call, and
  does not eliminate X11 focus/display time-of-check/time-of-use limitations.
  Cooperative cancellation of an in-flight probe during shutdown/release is not
  a fault; genuine failure/timeout/non-cooperative calls fence the executor.
- Lifecycle/fault log events use fixed fields and fixed reasons; raw backend
  errors are not logged. There is no tamper-evident or remote audit sink and no
  per-tick log for successful idle probes.
- A successful wheel dispatch does not prove that the focused application
  handled the scroll. Cancellation is observed between detents, not inside a
  RobotGo wheel call; a partial scroll is not counted as a completed logical
  command.
- `staticcheck` and `shellcheck` are clean (`staticcheck 2026.2.2/0.8.2` and
  ShellCheck 0.10.0 were invoked from their explicit local tool paths because
  they were not on the default PATH). The historical Go 1.26.11 `govulncheck`
  exit 3 findings `GO-2026-7052`/`GO-2026-7051`/`GO-2026-7049` were superseded
  by the D09 approved Go 1.26.12 upgrade; the final source/toolchain/current DB
  scan exits 0 with no reachable vulnerabilities and is bounded Go reachability
  evidence, not a clean-scan claim for D14 Trivy or CodeQL assurance.
- GitHub CI as a published-tree check, real native arm64 CGO input, target
  VDI/browser qualification, Supervisor/account policy and external production
  authorization remain external and are not inferred from local checks. Under
  the D14 approval, local Trivy scans use a pinned verified official release,
  vulnerability database and explicit scope against exact immutable image IDs;
  exact scanner/CodeQL results, coverage gaps and any remaining external
  blockers are recorded in external D14 validation evidence rather than claimed
  from local tests, rootfs inventory or workflow presence. Local D07 opt-in
  fixtures were executed for container-native Xvfb events and Chromium/Firefox
  under controlled namespaces; they are lab evidence only. The D06-R opt-in
  Supervisor 4.2.5 test was executed locally in a disposable environment;
  target VDI Supervisor/user policy remains external.
- The D06/D06-R/D07 deployment, credential-isolation and qualification
  increments are local examples/tests and evidence, not deployment approval.
  The per-display lock launcher does not prevent direct invocation of `rbee`
  outside trusted orchestration; display reset after fault/SIGKILL remains a
  trusted supervisor/operator gate. Real remote activation stays disabled and
  requires explicit future approval and qualification beyond the local D07
  evidence.

## Upgrade checklist

1. Read [migration.md](migration.md).
2. Create a restricted credentials file and, if needed, TLS/mTLS material.
3. Add `desktop.id`, the security profile and lease/rate settings to
   configuration.
4. Decide whether legacy v1 routes must remain enabled.
5. Ensure the client acquires a lease, sends the lease header and optionally
   sends request IDs. Use authenticated outcome lookup for reconciliation;
   audit logs intentionally omit caller-supplied request IDs.
6. Choose a validated deployment config example and keep the management port
   private on loopback; do not enable remote listeners.
7. Provision per-VDI/per-role secrets in protected immutable generations; keep
   client material and CA signing keys off the RBee runtime mount.
8. Start one process per isolated display through the trusted per-display
   launch guard/Supervisor example with automatic restart/startup retry
   disabled; `RUNNING` is not readiness.
9. Use bounded readiness/TLS/mTLS verification, then verify authenticated
   capabilities, fresh instance/desktop identity, lease acquisition and a
   non-destructive command before resuming automation.
10. Size connections/handlers/queue, weighted work bursts, outcome registry,
    timeouts and Supervisor stop budget from the actual deployment profile;
    scrape metrics only with a dedicated `metrics.read` principal and backoff.
11. Follow the sequential maintenance-window rotation/rollback procedure in
    [../deploy/README.md](../deploy/README.md); never overlap same-display
    processes or overwrite active credential files in place.
12. On any fault, abnormal/signalled exit or non-quiescent shutdown, treat the
    display as quarantined, verify the old process is gone and reset/recreate
    the isolated display/Xauthority before replacement; lock availability alone
    is not reset evidence.

## Documentation

- [API](api.md)
- [Configuration](configuration.md)
- [Security](security.md)
- [Desktop](desktop.md)
- [Architecture](architecture.md)
- [Operations](operations.md)
- [Metrics schema](metrics.md)
- [Supervisor state/action runbook](supervisor-runbook.md)
- [Migration](migration.md)
- [Release validation](release-validation.md)
