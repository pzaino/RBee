# RBee operations and deployment

RBee is a loopback management service for one isolated X11 desktop. This guide
covers build, configuration, credentials, startup, shutdown, fault recovery and
deployment constraints. The API contract is in [api.md](api.md), configuration
fields in [configuration.md](configuration.md), metrics in [metrics.md](metrics.md),
security rules in [security.md](security.md), and state/action recovery guidance
in [supervisor-runbook.md](supervisor-runbook.md).

## Build and install

Requirements:

- Go 1.26.11.
- CGO and a C toolchain.
- X11/XTest development libraries.
- At runtime, an X11 display and the X11/XTest shared libraries.

```sh
GOTOOLCHAIN=go1.26.11 ./autobuild.sh rb
install -m 0755 bin/rbee /opt/rbee/bin/rbee
```

The binary is dynamically linked against X11 and XTest. Verify the runtime image
contains the matching libraries:

```sh
ldd /opt/rbee/bin/rbee
```

For reproducible image builds, install exactly Go 1.26.11, set
`GOTOOLCHAIN=local` and verify the toolchain:

```sh
export GOTOOLCHAIN=local
go env GOVERSION   # must be go1.26.11
```

The official release archive checksums at the time of this release are:

```text
go1.26.11.linux-amd64.tar.gz
9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec

go1.26.11.linux-arm64.tar.gz
6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e
```

Download the archive for the target architecture and compare it with
`sha256sum -c` before extraction. Copy the complete RBee source tree required by
the build, including `internal/`, `pkg/`, `configs/`, `go.mod`, `go.sum` and
`autobuild.sh`. Build with `./autobuild.sh rb`; the executable is `bin/rbee`.

## Directory layout

A conservative layout separates code, configuration and secrets:

```text
/opt/rbee/bin/rbee
/etc/rbee/config.json
/etc/rbee/credentials.json     mode 0600
/etc/rbee/tls/server.crt
/etc/rbee/tls/server.key       mode 0600
/etc/rbee/tls/ca.crt
```

Use a dedicated service identity where possible. Do not place tokens, private
keys or client certificates in image layers, command-line flags or environment
variables.

## Configuration

Start from [../configs/rbee.example.json](../configs/rbee.example.json). A
minimal loopback configuration is:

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
Metrics are disabled unless `observability.enable_metrics=true`.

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

```sh
DISPLAY=:99 XAUTHORITY=/run/rbee/Xauthority \
  /opt/rbee/bin/rbee -config /etc/rbee/config.json
```

The process validates configuration, remote-refusal policy, credentials,
authentication mode and TLS material before creating the serial executor or
opening a listener; listener address policy is checked before bind and the
actual bound address is verified after bind (closing the listener on failure).
It emits a structured startup event only after configuration, credentials, TLS
material, the listener and the desktop probe have succeeded. Supervisors
should wait for `/readyz`:

Poll readiness with a bounded timeout and bounded per-attempt HTTP deadlines:

```sh
ready=0
for _ in $(seq 1 100); do
  if curl -fsS --connect-timeout 1 --max-time 2 \
      http://127.0.0.1:3000/readyz >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.1
done
[ "$ready" -eq 1 ] || { echo "RBee did not become ready" >&2; exit 1; }
```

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
work. Reset the isolated X server or VDI before reuse. The shutdown observer
never forcibly frees a native slot while a CGO call may still be running.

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
bodies, typed text, key names, credentials, tokens, focus tokens, raw X11 window
identifiers, raw backend errors or unknown action names. Lease identifiers are
not logged; desktop and generation are recorded instead. Focus logs may record
the state, geometry generation and focused window dimensions, never the token or
raw window ID. Successful high-volume events are debug-level. Executor lifecycle
and fault transitions use bounded fixed fields (`from`, `to`, `reason`), log
only on actual transitions, and never emit per-tick logs for successful periodic
probes.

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
headers/bodies and idle keepalives; on Go 1.26.11 the TLS handshake deadline is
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

## Rotation and upgrade

Credentials, certificate mappings, trust roots and TLS key pairs are read at
startup. Rotation and revocation require a restart:

1. update the restricted files;
2. start the replacement process;
3. verify readiness;
4. move traffic to the replacement;
5. stop the old process.

Back up configuration and credentials only through the platform's secret
management path. Do not copy them into logs, tickets or image layers.

Known rotation-ordering limitation (outstanding D06 deployment work, not
implemented or claimed by this observability closure): the sequence above has
no atomic coordinated handover or multi-file credential/TLS swap ordering.
Updating files in place before starting the replacement can expose inconsistent
old/new credential or trust material, and overlapping old/new processes over
one display or listener can split trust or ownership. Proven safe maintenance
windows, ordered provisioning steps, rollback and supervisor handoff are
deferred to D06; operators must keep credentials and private keys out of
command-line arguments and must not treat restart-based rotation as hot,
atomic rotation.

## Container and VDI guidance

- Run one RBee process per isolated display.
- Keep the management port private; do not publish it.
- Mount configuration and secrets read-only from restricted runtime paths.
- Run the browser and RBee under separate service identities when possible.
- Do not send management traffic from browser page context.
- Pin the RBee revision used in the image.
- Provide a supervisor that observes readiness, optional metrics and exit status,
  and follow [supervisor-runbook.md](supervisor-runbook.md) for state/action
  handling.
- Scrape `/metrics` only with a dedicated `metrics.read` principal when metrics
  are enabled; keep the scrape interval within the small scrape budget.
- Reset the display or VDI after any faulted or non-quiescent shutdown.
- Verify the runtime image contains the X11/XTest libraries reported by `ldd`.

The downstream CROWler/VDI changes are summarized in
[migration.md](migration.md). They have not been applied by this repository.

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
