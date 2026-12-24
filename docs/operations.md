# RBee operations and deployment

RBee is a loopback management service for one isolated X11 desktop. This guide
covers build, configuration, credentials, startup, shutdown, fault recovery and
deployment constraints. The API contract is in [api.md](api.md), configuration
fields in [configuration.md](configuration.md), metrics in [metrics.md](metrics.md),
security rules in [security.md](security.md), and state/action recovery guidance
in [supervisor-runbook.md](supervisor-runbook.md).

## Build and install

Requirements:

- Go 1.26.12.
- CGO and a C toolchain.
- X11/XTest development libraries.
- At runtime, an X11 display and the X11/XTest shared libraries.

```sh
GOTOOLCHAIN=go1.26.12 ./autobuild.sh rb
install -m 0755 bin/rbee /opt/rbee/bin/rbee
```

The binary is dynamically linked against X11 and XTest. Verify the runtime image
contains the matching libraries:

```sh
ldd /opt/rbee/bin/rbee
```

For a pinned host build with exact-snapshot/module verification and
build manifest/checksum output, use `deploy/build.sh`:

```sh
export GOTOOLCHAIN=local
deploy/build.sh --expected-rev <exact-base-sha> --output /path/outside/repo/rbee-build
```

`deploy/snapshot.sh` materialises the exact expected commit directly from the
canonical Git object database into a private temporary snapshot instead of
building the live workspace (`git archive`, export-ignore attributes and caller
Git configuration are not used). Release mode requires `HEAD` to equal
`--expected-rev` and a clean tracked/untracked/staged tree (ignored caller
workspace files such as `go.work` are never read). Candidate builds validate
the patch full-index/tree metadata and apply it exactly once to that clean
snapshot against an exact temporary tree, recording candidate-snapshot base
revision and patch SHA-256; caller worktree/untracked/ignored/ancestor-
workspace changes and sensitive/symlink/special-file inputs are isolated or
refused. The build clears inherited CGO/compiler/pkg-config/tool overrides and
forces controlled Go settings (`GOTOOLCHAIN=local`, `GOWORK=off`, `GOENV=off`,
empty `GOFLAGS`/private proxies, `CGO_ENABLED=1`, `GOOS=linux`,
`GOARCH=amd64`, `GOAMD64=v1`, `CC=gcc`, private `GOTMPDIR`) plus
`go mod verify`/`-mod=readonly -buildvcs=false`, ELF/readelf/ldd/build-info
checks, and never changes module files. Build manifests use schema 3; a source
manifest identifies exact snapshot files/hashes and is not a commit signature,
and byte-identical output is not claimed without repeated evidence.

The pinned linux/amd64 container recipe and package lock are in
`deploy/Dockerfile` and `deploy/container-package-lock.txt` using normally
supported Alpine Linux 3.24.4 (`v3.24`, supported through 2028-06-01) with
immutable amd64 digest
`alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b`;
build it with `deploy/build-container.sh` after placing that exact digest
locally. The script materialises the same exact snapshot and an allowlisted
context, rejects sensitive/symlink inputs before Docker access, verifies the
Go archive SHA-256 and explicit Go module proxy/sumdb checks in the build
stage, and records source/context/image manifests (container manifest schema
5, including validated default-local Docker backend/driver/version provenance). Build invocations are serialised per image tag with an owner-only `flock`; output directories are atomically claimed under a shared path-keyed lock and published privately with the manifest last; alternate Docker daemon/builder selectors and non-default effective builders are refused before any source context is sent to Docker.
negative smokes require exact RBee exit 1 and bounded expected diagnostics so
Docker engine statuses such as 125/126/127 or signals cannot be mistaken for
expected refusal; and the image ID is re-inspected unchanged after smoke. The
rootfs listing is a metadata inventory of a disposable `docker export`, not a
vulnerability or secret scan. The runtime rootfs listing and package lock are metadata inventory, not
vulnerability or secret scans; approved local scanner evidence and measured
coverage/gaps are reported separately in the D14 validation record. The
container runs as unprivileged UID 10001 with no published ports, no build
toolchain in the runtime stage and no host X socket/display access. See
[../deploy/README.md](../deploy/README.md) for complete build, container,
unprivileged execution, image-inspection/scanning status and safety
preconditions.

For reproducible image builds, install exactly Go 1.26.12, set
`GOTOOLCHAIN=local` and verify the toolchain:

```sh
export GOTOOLCHAIN=local
go env GOVERSION   # must be go1.26.12
```

The official Go release metadata for this approved D09 pin lists the archive
checksums below:

```text
go1.26.12.linux-amd64.tar.gz
625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f

go1.26.12.linux-arm64.tar.gz
f9d17b1a3568a74cf5ff519f43de64dd6b90460fb0fc875324b3df8aba991428
```

Download the archive for the target architecture from the official Go release
location and compare it with `sha256sum -c` before extraction. Copy the
complete RBee source tree required by the build, including `internal/`, `pkg/`,
`configs/`, `cmd/`, `docs/`, `deploy/`, `go.mod`, `go.sum` and
`autobuild.sh`. Build with `./autobuild.sh rb` or `deploy/build.sh`; the
executable is `bin/rbee` (or the selected build output directory). Native arm64
CGO execution requires a matching arm64 toolchain/X11 image and is not
qualified by `CGO_ENABLED=0` cross-builds.

## Directory layout

A conservative layout separates code, configuration and secrets:

```text
/opt/rbee/bin/rbee
/opt/rbee/bin/rbee-deploy
/etc/rbee/rbee/config.json             non-secret, read-only
/run/rbee/secrets/credentials.json     mode 0400
/run/rbee/secrets/server.crt
/run/rbee/secrets/server.key           mode 0400
/run/rbee/secrets/ca.crt
/run/rbee/locks/                       mode 0700, owner-only
/run/rbee/xauthority                   mode 0600, owner-only
```

Keep client tokens/private keys/certificates and CA signing keys out of the
runtime mount; mount only the server runtime generation. Use a dedicated
service identity where possible. Do not place tokens, private keys or client
certificates in image layers, command-line flags or environment variables.

## Configuration

Start from one of the validated deployment examples in
`deploy/configs/` (`local_token`, `tls_token`, `mtls`) or
[../configs/rbee.example.json](../configs/rbee.example.json). A minimal
loopback configuration is:

```json
{
  "server": {"host": "127.0.0.1", "port": 3000},
  "security": {
    "mode": "local_token",
    "credentials_file": "/etc/rbee/credentials.json"
  },
  "desktop": {"id": "vdi-1"}
}
```

Defaults fill the remaining fields. Validation is strict: unknown fields,
duplicate keys, malformed/null/overflowing durations, non-boolean/null
observability switches, inconsistent limits and non-loopback binds fail startup.
Periodic idle probing defaults to `desktop.probe_interval: "15s"`; `0s`
disables periodic probing only while the startup probe remains mandatory.
Metrics are disabled unless `observability.enable_metrics=true`. A supplied
configuration file is opened through the shared non-blocking descriptor
(`O_NONBLOCK|O_CLOEXEC|O_NOCTTY`), validated on the same descriptor with
`fstat` as a non-empty regular file of at most 1 MiB whose mode is not
group/other writable on Linux, then read boundedly; a FIFO, device, directory
or path replaced with one fails closed rather than blocking startup. Trusted
secret-manager symlinks to restricted regular files remain supported under the
documented provisioning-path assumption.

Remote listeners are refused in this revision by the shipped CLI.
`security.mode` may be `local_token`, `tls_token` or `mtls`; the latter two
still require a loopback listener until remote enablement is explicitly
designed and reviewed. The shared bind policy already rejects wildcard, public,
multicast, broadcast, link-local/zone-bearing and DNS hosts and (for a
separately reviewed future private management path) accepts only explicit
numeric RFC1918 IPv4 or IPv6 ULA literals with `allow_remote=true` and TLS.
That future policy is not an activation switch; the CLI still refuses
`server.allow_remote=true` for all profiles, config/env/flag paths.

## Credentials

Generate a token and its digest without writing the token into configuration:

```sh
token="$(openssl rand -base64 48 | tr -d '\n')"
printf '%s' "$token" | sha256sum | cut -d' ' -f1
```

The credentials file is strict JSON with `version: 1`, one or more principals,
unique IDs and digests, unique non-empty desktop/scope lists and no unknown or
duplicate keys. It must be a regular file, non-empty, no larger than 1 MiB and
restricted from group and other users:

```sh
chmod 600 /etc/rbee/credentials.json
```

Deliver the raw token to the client over a trusted channel. The client sends it
as `Authorization: Bearer <token>`.

For mTLS, add a `certificates` section containing the SHA-256 fingerprints of
trusted leaf certificates. Common Name and SAN are not identities.

The accepted scopes are `desktop.read`, `lease.manage`, `input.mouse`,
`input.keyboard` and `metrics.read`. Add `metrics.read` only to a dedicated
metrics scraper principal (token or mTLS certificate) that also has the
configured desktop grant. The optional `/metrics` endpoint does not require a
lease and never consumes native work, but it requires the active security
profile and this explicit scope.

## Display and user environment

RBee must run with:

- `DISPLAY` pointing at the isolated X server;
- `XAUTHORITY` pointing at a readable authority file, when the display uses
  one;
- read access to the X socket and X authority;
- no competing input automation on the same display;
- restricted private key and credential files (`0600` or stricter) on Unix-like
  systems, including the resolved target of any trusted secret-manager symlink.

The service probes the display before readiness. A nonempty `DISPLAY` alone is
not sufficient. After readiness, the optional periodic idle probe runs
`backend.Info` on the single serial worker only when the service is idle and
eligible, skipping client work, release/cleanup, drain, fault and invalid lease
states. It does not mutate lease, focus/token, input or request state.

The isolated X server is owned by the VDI lifecycle and must remain ready for
the service lifetime. A genuine server reset, death or lost display invalidates
the desktop session; RBee does not reconnect or unfence it, and a supervisor
must reset the isolated display or VDI before reuse. Bare Xvfb resets when its
last client disconnects, so native-test fixtures use `-noreset -nolisten tcp`
with a private Xauthority and a test-only keeper connection; that fixture
lifecycle is not a production keepalive.

## Start and readiness

Run one process per isolated display under the trusted VDI owner/supervisor.
Use the protected cross-process launch guard (`rbee-deploy launch`) rather than
starting a second process on the same display, and wait with the bounded helper:

```sh
DISPLAY=:99 XAUTHORITY=/run/rbee/xauthority \
  /opt/rbee/bin/rbee-deploy launch \
    -binary /opt/rbee/bin/rbee \
    -config /etc/rbee/rbee/config.json \
    -lock-dir /run/rbee/locks -display :99
```

```sh
/opt/rbee/bin/rbee-deploy wait-ready \
  -url http://127.0.0.1:3000 -metrics-url http://127.0.0.1:3000/metrics \
  -metrics-token-file /run/rbee/secrets/metrics.token \
  -timeout 10s -interval 200ms -request-timeout 2s -pid "$RBEE_PID"
```

For TLS/mTLS add `-ca`, `-cert` and `-key` file paths; never pass a bearer
token in argv. The standalone helper accepts only literal loopback origins
(`127.0.0.1` or `::1`, no `localhost`/DNS alias), requires an optional metrics
URL to match the base scheme/host/effective port and exact `/metrics` path,
rejects mixed mTLS+bearer profiles and reads any token once through the shared
descriptor-safe bounded owner-only reader. It enforces one absolute shared
parent deadline across health/ready/metrics and response-body reads with
bounded per-request child timeouts, optional advisory PID liveness, verified
TLS/mTLS and status classification (ready=0, setup/error=1, unreachable=2,
faulted=3, draining=4, process_exit=5, unready=6). States are parsed strictly
from exactly one active known metric sample; a failed scrape, malformed body
or timeout is not fault evidence and cannot reset/restart anything.
`RUNNING`/lock availability/readiness are not ownership, health or display-
reset proof; do not auto-restart. See
[../deploy/README.md](../deploy/README.md) for the guard/lock contract,
readiness behavior, Supervisor example and real opt-in
`RBEE_SUPERVISOR_LAB_TEST=1` qualification (verified Supervisor 4.2.5).

The process validates configuration, remote-refusal policy, credentials,
authentication mode and TLS material before creating the serial executor or
opening a listener; listener address policy is checked before bind and the
actual bound address is verified after bind (closing the listener on failure).
It emits a structured startup event only after configuration, credentials, TLS
material, the listener and the desktop probe have succeeded. Supervisors
should wait for `/readyz` using a bounded helper or bounded loop.

The launch guard requires a canonical `DISPLAY=:N` (aliases and leading zeros
are rejected), an owner-only real lock directory, an owner-only nonempty
Xauthority, an owner-only X11 socket owned by the service user, and a protected
non-symlink lock file. It acquires a non-blocking exclusive `flock` inherited
across `syscall.Exec`; a second launch on the same display is refused even with
different port/credentials, while another display is independent. Do not
unlink the lock file while a process is live. Directly starting `rbee` outside
the trusted launcher/supervisor bypasses this guard; external orchestration
must enforce single ownership.

`/healthz` reports process liveness. `/readyz` returns 503 while unready,
draining or faulted. Both accept `GET` and `HEAD`; they are intentionally
unauthenticated, return an empty body, expose no privileged output and never call
the native backend. Keep the management port private regardless. Startup opens
the listener only after configuration, credentials, TLS material and the
startup display probe succeed, so connection refusal while the process is
starting is expected until it becomes ready; it is distinct from a reachable
faulted process where `/healthz` is 200 and `/readyz` is 503.

The executor emits one structured `executor state transition` record with fixed
`from`, `to` and `reason` fields for actual lifecycle transitions
(`startup_probe_succeeded`, `shutdown_requested` or a fixed fault reason).
Fault transitions are error-level and never duplicated; successful periodic
probes do not log per tick. Supervisors should wait for `/readyz` and consult
[supervisor-runbook.md](supervisor-runbook.md) for state/action handling.

## Shutdown

Send `SIGTERM` or `SIGINT`. RBee:

1. clears readiness and stops admission;
2. cancels queued jobs and closes new/handshaking/idle sockets while closing the
   listener and waking blocked accepts/capacity waiters;
3. drains active HTTP handlers and native work within the bounded shutdown
   budget (idle keepalive connections do not hold the drain open);
4. waits for native quiescence;
5. runs cleanup under `execution.cleanup_timeout`;
6. exits 0 only if drain and cleanup are confirmed.

A non-zero exit after shutdown means the display may still have unresolved native
work. Treat the display as quarantined: stop/escalate only the owned RBee
process after its deadline, verify it is actually gone, reset/recreate the
isolated display and Xauthority, and do not start a replacement until reset is
confirmed. A free launch lock after crash is not reset confirmation. The
shutdown observer never forcibly frees a native slot while a CGO call may still
be running.

## Fault handling

RBee faults the executor when:

- the startup probe cannot access the display or XTEST;
- a display-unavailable result is returned by input, geometry or focus
  observation;
- a native result is explicitly uncertain;
- a native call (including a periodic idle probe) does not return within its
  deadline or the cancellation grace;
- a periodic idle probe returns a genuine failure or timeout;
- cleanup or release quiescence cannot be confirmed.

A cooperative stop cancellation of an in-flight idle probe during shutdown or
lease release is classified as cancelled and does not fault a healthy desktop,
update geometry/age or mutate lease/focus state.

A faulted process remains alive for health checks but `/readyz` returns 503 and
new commands/leases are rejected. There is no automatic recovery. The supervisor
must terminate the process, reset the display/VDI, and start a new instance.
The error-level `executor state transition` log is emitted once with a fixed
fault reason and does not include raw backend errors or secrets. See
[supervisor-runbook.md](supervisor-runbook.md) for the full state/action matrix.

An execution timeout after native input has begun does not prove that no input
occurred. Do not automatically retry ambiguous commands.

## Logging and audit

RBee writes structured logs in JSON or text according to `logging.level` and
`logging.format`. Security-relevant records include authentication failures,
rate-limit denials, authorization denials, lease lifecycle events, request
replays/conflicts, geometry and focus failures, and terminal command/batch
outcomes.

Logs use fixed fields and error classifications. They never include request
bodies, typed text, key names, credentials, tokens, focus tokens, raw X11
window identifiers, raw backend errors or unknown action names. Lease
identifiers are not logged; desktop and generation are recorded instead. Focus
logs may record the state, geometry generation and focused window dimensions,
never the token or raw window ID. Successful high-volume events are
debug-level. Executor lifecycle and fault transitions use bounded fixed fields
(`from`, `to`, `reason`), log only on actual transitions, and never emit
per-tick logs for successful periodic probes. Caller-supplied request IDs are
never recorded in audit logs in any format or level: command/batch terminal
outcomes, replay, submission rejection, conflict and outcome-read records omit
the identifier and do not replace it with a hash, truncation, alias or new
correlation field. Event messages, severity, principal, action, effect,
completed/total counts, replay status and stable classifications (including
`error_class=request_id_conflict`) remain available. The identifier continues
to be validated and carried in HTTP/SDK requests, lease/fingerprint checks,
replay/coalescing, conflict responses and authoritative outcomes; reconcile
through `GET /v2/requests/{request_id}` rather than logs. Log consumers that
relied on `request_id` must update their correlation, and historical logs are
not deleted or rewritten. Raw credentials, payloads, lease IDs, focus tokens,
raw window IDs and raw errors remain excluded from these records and from
metrics.

Request outcomes include the process instance, lease and generation, so a
missing or mismatched identity is visible. A missing outcome is not proof that
no input occurred; do not automatically retry an ambiguous command.

Optional bounded Prometheus metrics are available only when
`observability.enable_metrics=true` at `GET /metrics`, requiring the active
security profile, `metrics.read` scope and desktop grant. Scrapes require no
lease, consume no native work and create no outcome record; they remain
available while faulted or draining. The fixed schema, labels, histograms and
accounting points are documented in [metrics.md](metrics.md). Metrics are
aggregates, not audit logs or proof of application receipt, and reset on
restart. There is no push exporter, metrics endpoint for state/outcome labels,
or separate tamper-evident audit sink in this revision; collect logs and metrics
through the supervisor or platform monitoring layer.

## Capacity and rate tuning

Defaults:

- max accepted connections 128 (range 1..4096);
- queue capacity 16;
- command timeout 10 seconds;
- lease duration 60 seconds;
- outcome retention 5 minutes / 4096 records;
- per-client rate 10 per second, burst 32;
- global rate 100 per second, burst 100;
- pre-authentication rate 20 per second, burst 20;
- periodic idle probe interval 15s (`0s` disables periodic only; legal non-zero
  range 1s..10m);
- metrics disabled by default; when enabled, scrape limits are fixed at 2/s
  burst 2 per principal and 5/s burst 5 global with 2 scrape handler slots.

`server.max_connections` counts accepted TCP sockets (TLS handshaking, idle
keepalive, active and slow) separately from `server.max_concurrent_requests`
handlers and native queue slots. Excess clients stay in the kernel backlog;
there is no goroutine per waiting client and no per-IP connection map. Existing
`read_header_timeout`/`read_timeout`/`write_timeout`/`idle_timeout` bound slow
headers/bodies and idle keepalives; on Go 1.26.12 the TLS handshake deadline is
the minimum positive of `read_header_timeout`, `read_timeout` and
`write_timeout` (default 5s). Connection saturation can block new TCP
connections, while control operations remain usable on an existing
authenticated connection when only native handler slots are saturated.

The lease-release upper bound is `execution.command_timeout +
execution.cleanup_timeout + 100ms` cancellation grace (default 15.1s).
Configuration validation uses checked duration arithmetic and requires
`server.write_timeout` to cover both `server.read_timeout +
execution.max_command_timeout` and `server.read_timeout + lease release upper
bound`; defaults (read 10s, max command 30s, release 15.1s, write 45s) remain
coherent. HTTP timeouts govern delivery only, not authoritative execution:
losing a response does not prove no native side effect occurred; reconcile via
request outcomes/lease status and never automatically retry ambiguous work.

A non-scroll command costs one work unit and a scroll costs one unit per wheel
detent; a batch costs the sum of its logical costs. A v2 focus guard adds one
unit to a single-step command or two units to a targeted `click`/`right_click`
(checked before the move and before the click), and a geometry or focus read
costs one unit. `rate_limit.burst` and `rate_limit.global_burst` must be at
least the largest batch cost the deployment intends to admit, including these
guard units. With the default scroll cap of 10 and default batch limit of 32, a
worst-case all-scroll batch costs 320 units, while the default per-principal
burst is 32 and the global burst is 100. Size the burst for the intended
workload or lower `execution.max_scroll_magnitude`. A batch larger than the
available burst is rejected with 429 as a whole and is never split
automatically. Work is charged only when the executor accepts the job; rejected
work and replays never consume budget. Lease control and outcome reconciliation
use a separate fixed control budget and separate handler concurrency so they
remain available while native work is saturated. Optional `/metrics` scrapes
share pre-authentication admission and the TCP connection cap but use their own
small fixed rate/concurrency budget; a scrape consumes no native work and
renders a fixed schema under 256 KiB (51 families, 1,220 series, 1,322 lines;
about 97 KiB typical, 120,339 bytes worst-case fixed-schema width) after
releasing executor and HTTP collector locks. A scrape does not require a lease,
does not call the native backend and does not create a request outcome record.
Missing `metrics.read` scope or desktop grant is 403; scrape-budget exhaustion
is 429; disabled metrics is 404. The executor snapshot is copied under lock and
rendered/written after unlock, so monitoring does not hold native-execution
locks during response I/O.

V2 coordinate commands require `expected_generation` from
`GET /v2/geometry`. A v2 `moveMouse` must also carry both coordinates
explicitly. Re-read geometry before constructing moves or targeted clicks; a
stale generation is rejected with `409 stale_geometry`. Do not guess desktop
offsets from browser viewport coordinates.

V2 `scroll` does not use `expected_generation`; it acts at the current pointer.
Use `{"action":"scroll","dx":0,"dy":3}` for three wheel detents down. Both
fields are required explicitly, including an explicit zero. The effective
maximum is advertised by `GET /v2/capabilities` as `max_scroll_magnitude` with
`scroll_unit: "wheel_detent"`. Scroll is v2-only.

`GET /v2/focus` requires `desktop.read` and the desktop grant, does not require a
lease, rejects query strings and request bodies, and consumes one work unit on
the same serial queue and command concurrency slots as geometry and input. It
returns `focus_state` (`known`, `none` or `unknown`) plus display identity and
generation; for `known` it also returns a 64-character lowercase hexadecimal
focus token and the focused window's inner root-pixel bounds (including negative
or partly offscreen bounds). Raw window identifiers and titles are never
returned.

V2 `type`, `keyTap`, `click` and `right_click` may carry `expected_focus` from a
`known` response. The serial worker re-observes live focus before the relevant
native call and again before the click of a targeted `click`/`right_click`. A
mismatch returns `stale_focus`: HTTP 409 for a single command, or a failed batch
item with the suffix skipped, preserving `not_started` or the known `partial`
prefix. There is no automatic retry. Focus tokens are returned only to
authorised focus clients, are process-local and are invalidated by any observed
focus, window, bounds or display-generation change; do not treat a missing or
stale token as permission to repeat ambiguous work. Focus checks verify the
observed focused window token; they do not validate that a pointer target
belongs to the focused window and do not guarantee delivery to a particular
application or browser. Capabilities advertise `focus_observation` and
`focus_guard`; `moveMouse`, `scroll`, v1 commands and backends without focus
support reject guards.

The outcome registry is a hard capacity bound, not an LRU cache for live work.
Records belonging to the live lease are never expired or evicted. Size
`execution.outcome_capacity` for the maximum number of unique request
identifiers one lease may use: with the default 4096 records and 10 unique
admitted jobs per second, a single long lease fills the registry in roughly
410 seconds. Long-running leases must rotate deliberately (release and
reacquire at a safe boundary), and operators must size `outcome_capacity` and
`outcome_retention` for the expected session. When the registry is full,
new unique identifiers receive `503` with `Retry-After: 1` before any native
side effect; handle that backpressure. Never disable or weaken deduplication to
reclaim capacity. A missing or expired outcome is never proof that no input
occurred.

The client's default request timeout is 20 seconds. If command or cleanup
budgets are increased, increase the client timeout accordingly.

For deployment sizing, use the complete checked procedure in
[../deploy/README.md](../deploy/README.md): size accepted TCP connections,
handler slots, queue capacity, weighted batch bursts, outcome registry capacity
and retention, lease/command/release timing, and Supervisor shutdown budget
together. Monitor fixed metrics including `rbee_outcome_registry_records`,
`rbee_outcome_registry_capacity`, `rbee_executor_active_job`,
`rbee_executor_job_worker_duration_seconds`,
`rbee_executor_job_admission_to_terminal_seconds`,
`rbee_admission_denials_total`, `rbee_lease_ownership_state`,
`rbee_desktop_observation_known` and `rbee_executor_faults_total` with a
dedicated `metrics.read` principal and modest interval/backoff. Fixed-schema
payload is about 97.5 kB typical (120,339 bytes maximum fixed width, <256 KiB
guard); with N VDIs at scrape interval T seconds, budget roughly 97.5 kB × N /
T typical and 120.3 kB × N / T worst case plus overhead, and ~1,220 series per
target before external metadata. A failed scrape is not a desktop fault and
metrics are aggregates, not audit or delivery proof.

## Rotation and upgrade

Credentials, certificate mappings, trust roots and TLS key pairs are read at
startup. Rotation and revocation require a restart; there is no hot reload or
overlapping same-display rolling replacement. A different listener port does
not make concurrent native control of one display safe, and process-local
leases do not coordinate separate processes. Use a sequential maintenance
window, replacing the old text that previously started a replacement before
stopping the old process:

1. **Pre-stage and validate a complete immutable generation.** Create a new
   protected config + credential + key/certificate/CA generation in a separate
   path and validate syntax, modes/ownership, key pair, SAN/EKU/trust and
   client compatibility using strict loaders/SDK/OpenSSL without starting a
   second RBee on the same display. Plan client update, downtime/revocation and
   rollback beforehand. Never mix per-file generations, overwrite active files
   in place, or swap symlinks while the old process is using them. For lab
   material use `deploy/provision-lab.sh`; for production use the platform
   secret manager with trusted local/mounted provenance.
2. **Freeze scheduling and stop the old owner.** Reconcile accepted request IDs
   while the original process is available, release the lease safely at a
   boundary, and persist only necessary redacted state. Do not retry ambiguous
   input. Send `SIGTERM` once with a bounded wait covering configured shutdown
   + cleanup + overhead and require confirmed process exit status 0. If exit is
   abnormal/signalled or cleanup is unconfirmed, mark reset required and
   reset/recreate the isolated display/Xauthority before any replacement. A
   confirmed clean worker permits planned same-healthy-display reuse.
3. **Switch generation and start exactly one replacement.** With the old process
   confirmed gone, atomically select the entire staged generation in the
   trusted supervisor/config path while preserving the protected canonical
   per-display lock. Start via the verified binary/launcher; RBee reads files
   only at startup. Wait for bounded `/readyz`/TLS verification, then verify
   authenticated `Capabilities`, fresh instance/desktop identity and a fresh
   lease binding before switching clients. Confirm old tokens/cert mappings are
   revoked and old leases/outcomes/focus tokens are absent on the new instance.
4. **Fail closed or roll back safely.** If startup/qualification fails, stop the
   failed replacement, verify no old/new overlap and quarantine/reset if state
   is uncertain. Roll back only to a pinned known-safe generation compatible
   with current credential revocation/trust; never resurrect a compromised or
   revoked credential to restore service, and stage fresh material or remain
   unavailable instead. Never fall back to legacy unauthenticated/v1 routes,
   weakened TLS, public bind or automatic replay. Keep a protected non-secret
   audit of generation/version/time/outcome and retire old secret generations
   per retention policy. The operational controller is responsible for client
   revocation coordination and avoiding concurrent deployment races.

The D06 and D06-R lab tests exercise both token and mTLS sequential
rotation/rollback on owned Xvfb displays, including refusal of overlapping
starts, fail-closed bad replacements, non-revoked rollback and the D06-R real
Supervisor 4.2.5 explicit stop/reset/restart/no-auto-restart behavior. D07 adds
opt-in local controlled Chromium and Firefox fixtures under owned Xvfb and
private bubblewrap namespaces, verifying measured coordinate mapping, window
move/resize, DPR scaling, click/text/key/scroll, focus/stale guards, replay,
outcomes, release denial and restart with the real shipped runtime. Browser UI
page-zoom shortcuts are excluded because RBee keyTap intentionally does not
synthesize modifier chords; display scaling and geometry variations are
measured instead. These are local fixture results, not target VDI/browser
qualification. All these tests are lab evidence, not production automation;
readiness/admission/lock helpers do not enforce cooperation of arbitrary direct
`rbee` invocations or
uncooperative X clients, and browser-to-management isolation remains a separate
VDI/network-policy boundary (no CORS/CSP/proxy/tunnel substitute). See
[../deploy/README.md](../deploy/README.md) for commands, secret lifecycle,
threat boundaries and Supervisor preconditions.

## Container and VDI guidance

- Use one RBee process per isolated display and one isolated VDI/X11 trust
  domain; X11 clients on the same display can inject/observe input. Separate
  browser and RBee service identities and protected runtime/secret directories
  where feasible; do not claim same-display isolation from UID/Xauthority alone.
- Keep the management port loopback-only and private. Do not publish ports,
  proxy/tunnel management to the browser plane, or run with host networking or
  a host `/tmp/.X11-unix`/DISPLAY mount. Enforce browser-to-management network
  separation with VDI/network policy on all loopback aliases/IPv6, not CORS/CSP.
- Start from the strict validated examples in `deploy/configs/`; keep
  `server.allow_remote:false`, `api.enable_v1:false`, explicit desktop ID and
  metrics opt-in. Remote activation remains refused and requires explicit
  future review and qualification beyond the local D07 evidence.
- Mount only the runtime generation (non-secret config and server credentials/
  keys) read-only from restricted paths; never mount client tokens/private keys,
  CA signing keys, browser profiles or Xauthority cookies shared across VDIs.
  Use owner-only directories/files and a trusted local/secret-manager mount.
- Run under a dedicated unprivileged service identity; use
  `deploy/supervisord-rbee.conf.example` or an equivalent trusted supervisor
  with `autostart=false`, `autorestart=false`, `startretries=0`,
  `stopsignal=TERM`, `stopwaitsecs` covering drain+cleanup+overhead,
  `stopasgroup=false`/`killasgroup=false`, bounded rotated logs, restricted
  local control socket and no inet supervisor endpoint. `RUNNING` is not
  readiness; readiness is not ownership/reset proof and only a clean confirmed
  exit permits planned reuse. Escalate only the owned process after timeout;
  verify `/readyz` then authenticated capabilities/identity/fresh lease.
- Use the per-display `rbee-deploy launch` lock guard or proven equivalent
  supervisor ownership invariant. One canonical display, one protected lock
  namespace shared only with trusted orchestration, no stale-PID killing, no
  automatic restart after fault/SIGKILL; direct RBee invocation bypasses the
  guard and X11 same-display clients remain trusted; reset/recreate
  display/Xauthority before starting a replacement.
- Build the container with `deploy/build-container.sh` from the exact verified
  snapshot and its Alpine 3.24.4 immutable amd64 digest/package lock; review
  recorded context/source/image manifests (schema 5), history and rootfs
  inventory separately. Schema 5 records build-stage/runtime immutable IDs,
  labels, lock/daemon scope and ID-only smoke/export operations; every required
  evidence digest/count is checked and re-verified against the actual files,
  the complete receipt field set/fixed values/ID relationships are validated
  before any final tag publication, and the success manifest is published last
  after the tag resolves to the immutable runtime ID. A final-tag publication
  attempt is recorded before tagging and reconciled under the per-tag lock on
  failure: only a verified own runtime-ID tag is removed after confirming
  absence, retagged/unrelated targets are preserved, and unconfirmed
  inspection/removal outcomes are retained with tag/runtime/stage IDs in
  `FAILED`, never a success receipt. The disposable rootfs-export container is
  created only for an absent invocation-specific name with an ownership label,
  private CID file, `--network none` and verified immutable runtime image; its
  full canonical ID/name/label/image/never-started state must verify together
  before export by full ID, ordinary non-forced removal and confirmed absence
  before `rootfs_inventory_container_removed=true` or success receipt. Only
  verified owned containers are removed once; unverified/unrelated/uncertain
  objects are retained with name/attempt/ID/disposition/review evidence in
  `FAILED`. Rootfs inventory, package lists and path checks are not
  vulnerability/secret scans; under the D14 approval, scan exact immutable
  local image IDs with a pinned verified official Trivy release/database and
  explicit `--image-src docker`, vulnerability and secret/config-secret scope,
  keeping redacted findings and unmeasured coverage limits in the external
  validation evidence. The opt-in container-native Xvfb event smoke
  (`RBEE_CONTAINER_NATIVE_X11_TEST=1`) provides local container-lab event
  evidence using an owned temporary derived image under `--network none`,
  read-only rootfs, dropped capabilities and bounded tmpfs without host
  socket/display/network-policy weakening; release-qualified runs additionally
  require verified source/context/patch provenance reconstructed via
  `deploy/snapshot.sh`, exact `RBEE_CONTAINER_LAB_CANDIDATE_PATCH` for
  candidate-snapshot receipts (documented in `deploy/README.md`) and a
  controlled Go 1.26.12 driver build from that verified source, failing closed
  on source, environment or toolchain drift; the outer test invocation scope
  does not claim attestation of the already-running test binary. Runtime must
  be unprivileged, no published ports, no privileged mode/Docker socket, no
  host display, bounded core dumps/capabilities and forward `SIGTERM`/exit
  status via the exec entrypoint. Inspect `/opt/rbee/bin` with `ldd` on
  matching ABI packages.
- Scrape `/metrics` only with a dedicated `metrics.read` principal at a modest
  interval with bounded backoff; metrics are optional aggregates, not audit or
  delivery proof. Retain logs/outcomes for reconciliation.
- Reset/recreate the isolated display/VDI after any faulted, non-quiescent or
  signalled shutdown; unknown input effects remain unknown. RobotGo mid-CGO
  display loss can terminate the process and requires supervised reset.

The downstream CROWler/VDI changes are summarized in
[migration.md](migration.md). They have not been applied by this repository.
See [../deploy/README.md](../deploy/README.md) and
[supervisor-runbook.md](supervisor-runbook.md) for the complete examples,
threat model, acceptance checklist and current local-validation limits.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| Startup exits 1 before listening | Invalid configuration, credentials, TLS files or display probe |
| `/readyz` returns 503 | Executor not ready, faulted or shutting down |
| `401 unauthorized` | Missing/invalid token, unverified certificate or unmapped certificate |
| `403 forbidden` | Missing desktop grant or action/metrics scope (including missing `metrics.read`) |
| `404 not_found` on `/metrics` | Metrics are disabled by default; set `observability.enable_metrics=true` |
| `400 invalid_request` on `/metrics` | Query string or request body supplied; use plain bodyless `GET` (other methods return 405) |
| `409 lease_required` | No lease header, expired/released lease or foreign lease |
| `409 lease_conflict` | Another lease owns the desktop |
| `409 request_id_conflict` | Request ID reused for a different request |
| `409 stale_focus` | Observed focus changed after the guard token was read |
| `429 rate_limited` | Pre-auth, principal, global, work, control or scrape budget exhausted |
| `503 unavailable` with `Retry-After` | Queue full, concurrency limit, lease registry capacity or service shutdown |
| `504 execution_timeout` | Whole-job deadline expired |
| Pointer does not move on v1 click | V1 ignores click coordinates by contract; use v2 |
| `400 invalid_request` on v2 move | `moveMouse` omitted one coordinate; use `SetTarget` or `NewMoveCommand` |
| `400 invalid_request` on `/v2/focus` | Query string or body supplied; use a plain bodyless `GET` (other methods return 405) |
| Focus token rejected or missing | Focus changed or state is `none`/`unknown`; re-read `GET /v2/focus` and verify capabilities |
| New clients stall while existing connections work | `server.max_connections` saturated by idle/slow/handshaking sockets or OS backlog; close clients or size the cap/timeouts |
| `/readyz` 503 while `/healthz` 200, metrics state `faulted` | Executor faulted (including idle probe failure/timeout); follow the supervisor runbook, reset display/VDI and restart, do not retry ambiguous work |
| `rbee_desktop_probe_age_seconds` grows while idle (or `rbee_desktop_observation_known{source="periodic"}` is 0) | Periodic probe disabled (`0s`), no successful periodic probe yet, service busy/release/cleanup, or state not ready; check `rbee_desktop_observation_known`, `rbee_desktop_startup_probe_age_seconds`, `rbee_maintenance_probes_total`, `rbee_maintenance_probe_skips_total` and state; do not force input probing |
