# RBee architecture

This document describes the structure and invariants of the current RBee
implementation. It is intended for maintainers, reviewers and operators who need
to understand why the service behaves the way it does. The API contract lives in
[api.md](api.md); operational procedures live in [operations.md](operations.md).

## Scope

RBee manages input for one Linux X11 desktop. It exposes an authenticated HTTP
surface for pointer, keyboard and text commands, exclusive desktop leases, live
geometry and request outcomes.

Non-goals in this revision:

- Wayland input.
- Screen capture or OCR.
- Multiple X screens or multi-monitor coordinate translation.
- Held keys or mouse buttons.
- Unicode text expansion.
- Remote management over an untrusted network.
- Distributed leases or cross-replica deduplication.
- A production PKI/secret manager, host installer or generic supervisor daemon.

Standalone deployment helpers (`cmd/rbee-deploy`, `internal/deployment` and
`deploy/`) wrap the same RBee binary and API; they do not add routes or a
management service.

## Process context

```text
                    trusted management channel
                              |
                       +------+------+
                       | RBee process|
                       +------+------+
                              |
                 +------------+-------------+
                 | HTTP server and admission|
                 +------------+-------------+
                              |
                    immutable validated jobs
                              |
                 +------------+-------------+
                 | serial executor / worker  |
                 | queue, leases, outcomes   |
                 +------------+-------------+
                              |
                     one X11 display
                              |
                 +------------+-------------+
                 | XTEST -> focused X client |
                 +---------------------------+
```

The HTTP server never calls native input directly. All native calls, including
the startup probe, live-geometry reads, command steps and cleanup, pass through
the executor's serial worker.

## Components

| Component | Responsibility |
|---|---|
| `cmd/rbee` | Process composition, configuration, credentials, TLS, signals and lifecycle |
| `cmd/rbee-deploy` | Standalone bounded launch guard (`flock` inherited across `exec`) and startup/lifecycle readiness helper; not a management service |
| `internal/deployment` | Canonical display/lock/socket validation and bounded readiness/TLS/mTLS classification used by deployment examples and tests |
| `deploy/` | Build/container recipes, config examples, lab provisioning, Supervisor example and deployment threat/sizing/rotation documentation |
| `internal/server` | HTTP routes, admission, authentication, authorization, response mapping and audit events |
| `internal/executor` | Queue, leases, request deduplication, deadlines, focus state/tokens, periodic idle probe scheduling, fault state, outcome publication and per-instance metric accounting |
| `internal/metrics` | Fixed-schema per-instance collector and bounded Prometheus text exposition 0.0.4 renderer (no global singleton state) |
| `internal/desktop` | Narrow native backend interface, optional focus observer and shared desktop types |
| `internal/desktop/native` | Linux X11/XTEST adapter and bounded XGB focus observer |
| `internal/desktop/fake` | Deterministic backend for tests |
| `internal/security` | Profiles, credential parsing, token and mTLS authentication |
| `internal/authz` | Desktop grants and action scopes |
| `internal/ratelimit` | Pre-auth, per-principal and global work admission |
| `internal/config` | Strict typed configuration, timeout/connection validation and shared host policy application |
| `internal/netpolicy` | Shared loopback/future-private bind-address policy for intended and actual listeners |
| `internal/strictjson` | Duplicate-key-safe JSON for configuration and credentials |
| `pkg/api` | Wire types, strict command decoding, focus observation type and request fingerprints |
| `pkg/client` | v1/v2 HTTP client, lease lifecycle, TLS/mTLS, focus observation and outcome queries |

## Request pipeline

Before any HTTP middleware, the raw TCP listener reserves one of the bounded
`server.max_connections` slots before accepting from the OS backlog, wraps the
connection so closure releases exactly once, and is then wrapped by TLS for
TLS profiles. The TLS handshake and HTTP request phases are bounded by the
configured timeouts; excess clients wait in the kernel backlog rather than
spawning goroutines. Shutdown closes new/handshaking/idle sockets, the listener
and blocked waiters while draining active handlers.

For a management route, the HTTP server applies:

1. Pre-authentication admission keyed by the TCP peer address.
2. Authentication from the configured profile.
3. Concurrency admission.
4. Route-specific method and media-type checks.
5. Strict request decoding and local validation.
6. Desktop grant and action-scope authorization.
7. Lease-header and request-ID validation.
8. Executor submission.
9. Atomic work-weighted principal/global admission inside the executor once
   deduplication, lease, queue and capacity checks pass.
10. Response mapping.

Health probes bypass authentication, rate admission and command concurrency.
They never call the native desktop. When `observability.enable_metrics=true`,
`GET /metrics` is registered as an optional pipeline over the same listener:
it shares pre-authentication admission and the raw TCP connection cap, then
applies the active security profile and a separate 2-slot scrape concurrency
budget before checking method/query/body, `metrics.read` scope, desktop grant
and the independent small scrape rate budget. It does not require a lease,
does not use native/control handler slots, charges no native work and creates
no request record. It remains available while the executor is faulted or
draining. A scrape copies fixed gauges/counters under bounded locks and renders
the response only after releasing them, so no executor lock is held during
response I/O. When the setting is false the route is absent (404).

The order is deliberate: malformed, unauthenticated, unauthorized or rejected
work does not consume an authenticated rate budget, and no native call occurs
before every admission stage succeeds. `GET /v2/focus` is read-only, requires
`desktop.read` and the configured desktop grant, rejects queries and bodies, and
does not require a lease; it shares the geometry queue, serial worker and command
concurrency slots and charges one native work unit.

## Serial executor

The executor owns:

- one FIFO waiting queue;
- at most one active native job;
- the absolute whole-job deadline;
- the startup-probe state and cached geometry;
- the single current focus observation, revision and token state;
- the active lease and retained release records;
- the bounded request-outcome registry;
- the fault state.

`QueueCapacity` bounds waiting jobs, excluding the active job. A batch consumes
one queue slot but one absolute budget for all of its steps. Steps within an
accepted batch run contiguously; another request cannot interleave between them.

Before each command step, and before each native call inside a targeted click or
each wheel detent, the worker checks cancellation, the absolute deadline and the
lease generation.
A coordinate-dependent v2 command also checks its expected geometry generation
through a live read on the same worker, repeats the context and lease checks
after that blocking read, and rechecks the generation after a move before
dispatching the click. A guarded v2 command observes live focus on the same
worker before dispatch; a targeted `click` or `right_click` checks again after
the move and before the click, with context/lease loss taking precedence over
stale geometry and stale geometry over stale focus. A focus observation job
accepts a token snapshot only when it commits while the executor is still ready
and no release/cleanup is reserved; a late fenced observation cannot update the
focus state. A job admitted under a lease cannot continue after that lease has
been released, expired or replaced.

Terminal outcomes are committed at one linearisation point under the executor
mutex. The original caller, coalesced retries and the outcome registry all
observe the same immutable status/effect/progress value; a late worker return
cannot overwrite a timeout or fault outcome.

The worker cannot be pre-empted by Go during a CGO/X11 call. If a native call
remains active past the deadline, the executor faults and refuses replacement
work; cleanup cannot be confirmed until the call returns.

The executor also owns the optional periodic idle display probe loop. Ticks are
non-blocking scheduling offers: under the executor mutex a tick admits at most
one non-accumulating maintenance job only when state is `ready`, the queue is
empty, no job is active, no release/cleanup is reserved and there is either no
lease or a valid unexpired `leased` record. Starting, busy, releasing, cleanup,
draining, faulted and invalid-lease ticks are skipped without a backend call or
log. The maintenance job uses the same serial worker and performs only
`backend.Info`, with a whole-job deadline; it never mutates lease, focus/token,
input or outcome/request state, and updates cached geometry and probe age only
while the observation is still current. Cooperative stop cancellation during
shutdown or lease release returns cancelled without faulting the healthy
desktop; genuine failure, timeout or a non-cooperative active call uses the
existing fault/fence transition and cleanup rules.

The executor's per-instance metrics collector records accepted jobs and
atomically charged work units at admission, terminal job status/effect/duration
once at `commitJobLocked`, lease transitions at lock-protected state changes,
cleanup results at authoritative commit, maintenance probe results/skips
separately and actual fault transitions once. Queued cancellation, drained
queues and late fenced worker returns cannot double-count; started duration is
observed only for jobs the worker actually began.

## Leases

One desktop has at most one lease. A lease contains:

- a random 256-bit identifier;
- the desktop and process instance identifiers;
- the owning principal;
- a monotonic generation;
- a state and absolute expiry.

States are `leased`, `releasing`, `released` and `failed`. A small bounded map
retains recent released/failed records for status queries.

Acquisition is refused unless the executor is ready and no lease or release is
in progress. Release marks the lease `releasing`, drains queued work, cancels
the active job and enqueues the one privileged cleanup job on the serial worker.
The lease is cleared only after that job completes successfully, so a new owner
cannot inherit native state. Cleanup, probe, geometry, focus observation and
input cannot overlap; geometry and focus reads are rejected while
release/cleanup is reserved. Release failure,
cleanup timeout or unconfirmed quiescence faults the executor and retains a
`failed` record. The observer wait and cleanup deadline are separate; CGO cannot
be forcibly stopped.

Expiry and shutdown follow the same cleanup job. Only one cleanup invocation can
exist at a time; repeated/concurrent release calls observe the same terminal
result. Leases are process-local and do not survive a restart; the instance ID
and generation begin anew.

## Idempotency and outcomes

`X-RBee-Request-ID` is optional. When supplied, the executor keys a request
record by authenticated principal and identifier. A SHA-256 fingerprint over
the request kind and exact ordered commands prevents the identifier from
replaying a different request.

Behaviour:

- a record is bound to the originating principal, lease, generation, instance,
  kind and command fingerprint;
- a terminal duplicate with the same lease returns the recorded outcome without
  native input;
- an in-flight duplicate waits for the original result;
- a conflicting fingerprint, request kind or lease returns
  `409 request_id_conflict`;
- accepted idempotent jobs are detached from client cancellation but keep the
  absolute command deadline;
- records of the live lease are never expired or evicted;
- terminal closed-lease records are retained for a configured duration and
  bounded count;
- capacity exhaustion rejects a new identifier instead of evicting protected
  records; after clean retention expiry or restart an identifier may execute
  again, with no cross-lease guarantee.

The registry is process-local and is consulted before lease validity, so a
completed outcome can be replayed after release or a fault. `GET
/v2/requests/{request_id}` exposes the same record to its owning principal.

## Rate and work admission

The pre-authentication stage keys by TCP source. After syntax, authorization,
lease-header and request-ID checks, the executor charges native work in the same
critical section that accepts the job:

- one non-scroll command = one unit;
- one scroll = one unit per wheel detent;
- a guarded command = its logical cost plus one guard unit, or two guard units
  for a targeted `click`/`right_click` checked before the move and click;
- one batch = the sum of its logical and guard costs;
- one geometry or focus read = one unit.

The charge runs after deduplication, lease, queue and capacity checks and before
the job is enqueued, so a replay, coalesced duplicate or executor rejection
never consumes budget and an accepted charge cannot be leaked. Principal and
global charges are made together; if global admission fails, the principal
charge is rolled back. Lease acquisition, renewal, release, status,
capabilities and outcome reconciliation use a separate bounded control budget
and a separate control handler-concurrency budget so recovery remains available
during native-work saturation. Optional metrics scrapes use their own small
fixed rate budget (2/s per principal, burst 2; 5/s global, burst 5) and 2
handler slots, sharing only pre-authentication admission and the TCP connection
cap; they never consume native or control work budgets. Pre-authentication
admission has a per-source budget plus a fixed global cap. Keyed tables are
bounded and fail closed when full of active keys rather than evicting an active
bucket.

## Readiness, faults and shutdown

State transitions:

```text
starting --probe success--> ready --shutdown--> draining
    |                         |
    +----probe failure--------+----fault-----> faulted
```

`/healthz` reports process liveness. `/readyz` reflects the executor state.
Startup fails closed unless the X11 probe succeeds. A display-unavailable
result from input, geometry, focus observation or an idle maintenance probe, an
uncertain native result, a genuine idle-probe failure/timeout or an ambiguous
stuck native call faults the executor, clears focus state and rejects new work.
Cooperative cancellation of an in-flight idle probe during shutdown/release is
classified as cancelled and does not fault a healthy desktop or update
geometry/age. There is no automatic unfencing. Actual lifecycle transitions emit
one bounded redacted structured log with fixed `from`, `to` and `reason` fields;
fault transitions log once and successful idle probe ticks do not log per tick.

On `SIGINT` or `SIGTERM`, readiness is cleared, admission stops, queued jobs are
cancelled, new/idle/handshaking sockets and the listener are closed while
blocked accepts/waiters wake, active HTTP handlers drain within the shutdown
budget, and the executor waits for native quiescence. Only then does cleanup
run under its own deadline; cleanup never overlaps native work and a stuck CGO
call is not forcibly interrupted. Unconfirmed quiescence exits non-zero and
requires supervisor recovery or display reset.

## State and persistence

RBee keeps all state in memory:

- leases and lease generations;
- request fingerprints and outcomes;
- rate-limit buckets;
- cached geometry;
- the single current focus observation tuple, revision and HMAC token state;
- optional lifecycle maintenance-probe scheduling state, geometry age and
  per-instance fixed metrics counters/histograms;
- fault state.

There is no database, message broker or external queue. A restart clears all of
it. Credentials and TLS material are read from files at startup; rotation is a
sequential maintenance-window restart procedure (see
[../deploy/README.md](../deploy/README.md)), never a hot reload or overlapping
same-display replacement.

The cross-process per-display ownership guard is external host-local state: a
protected Linux lock file held via `flock` inherited across `exec` by the
trusted `rbee-deploy launch` helper. RBee's in-process lease is not a
cross-process display mutex. Lock availability after a crash is not health
evidence; trusted orchestration owns reset/recreate before restart.

## Trust boundaries

| Boundary | Control |
|---|---|
| Management client to HTTP | Bounded accepted TCP connections, TLS minimum-version policy, authentication profile, desktop/action/material scope authorization, lease ownership, request IDs, rate/work/control/scrape admission; optional `/metrics` requires explicit `metrics.read` and exposes only fixed aggregate schema |
| Metrics scrape principal to `/metrics` | Active security profile, explicit `metrics.read` scope plus desktop grant, dedicated small scrape rate/concurrency budget, no lease/native/work/request side effects, fixed labels with no secrets/IDs/paths/raw errors |
| Executor and metrics to logs/exposition | Fixed fields and enumerated labels; lifecycle/fault events only on transitions; metric render after releasing executor locks; redacted error classes only |
| Browser page to management port | Loopback-only listener, no CORS enablement, credentials never placed in page context; external VDI/namespace network policy must deny browser access to management loopback (including IPv6/aliases); SDK supplied HTTPClient/transport is a trusted boundary |
| RBee to X11 | One isolated display per service, XTEST input, owner-only Xauthority/socket, supervisor fencing; X11 is a shared trust domain |
| VDI supervisor/owner to RBee | Restricted local control, no auto-restart/startup retry before ownership gate, bounded term/stop budget, signal/exit-status propagation, reset/recreate after fault or signalled exit |
| Deployment launcher to display | Canonical `DISPLAY=:N`, owner-only socket/auth/lock directory, protected non-blocking per-display `flock` inherited across exec; no stale-PID killing; direct `rbee` start bypass is prevented by trusted orchestration only |
| Credential/lifecycle provisioning | Protected immutable generations, owner-only modes/ownership, separate runtime vs client/CA material, no secrets in argv/env/logs/image layers; lab helper is not production PKI; restart-based sequential rotation/rollback |
| Container/VDI runtime | Unprivileged UID, matching ABI shared libraries, no published ports/privileged mode/host X socket/Docker socket, read-only config/secret mounts, bounded logs/core dumps |
| Credential files | Restricted permissions, descriptor `fstat` validation, bounded reads, strict parsing, token digests rather than tokens |
| Logs | Fixed-field audit events; no caller request IDs, payloads, focus tokens, raw window IDs, bearer/private-key material, typed text or raw backend errors |

X11 has no per-client input isolation. Any process on the same display can
inject input or observe geometry. The desktop isolation boundary is therefore
the display/VDI boundary, not RBee itself.

## Extension points

New native operations must be added to the `desktop.Backend` interface and the
serial executor path. New HTTP actions must go through the shared API decoder,
authorization scope map, work admission and executor submission. New persistent
state would require an explicit design for generation fencing and recovery;
the current architecture deliberately has none. The shipped CLI remains
loopback-only; the shared bind policy documents future private-address
validation without enabling remote startup.
