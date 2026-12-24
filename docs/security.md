# RBee security profiles

RBee selects one explicit security profile from `security.mode`. The service
fails startup if the selected profile's required files are missing, empty, not
regular files, or, for credential files, accessible by group or other users.
Secret, key and configuration material is opened through the shared
non-blocking Linux descriptor (`O_NONBLOCK|O_CLOEXEC|O_NOCTTY`) and the same
opened descriptor is validated with `fstat` before bounded reading, preventing
a regular-file path swap to a FIFO from blocking startup. Configuration files
must also be non-empty regular files of at most 1 MiB and not group/other
writable on Linux. Other platforms retain a fail-closed fallback for
security-sensitive secret reads and do not claim equivalent FIFO
non-blocking guarantees.

## Profiles

| Mode | Transport | Client identity |
|---|---|---|
| `local_token` | loopback HTTP only | Bearer token from the credentials file |
| `tls_token` | TLS 1.2 or newer | Bearer token from the credentials file |
| `mtls` | TLS | client certificate from the configured CA |

`local_token` is never accepted on a non-loopback listener and requires
plaintext HTTP on loopback. `tls_token` and `mtls` require TLS with minimum
version 1.2 and normal TLS 1.3 preference; the shipped CLI refuses
`server.allow_remote=true`, so mTLS is currently accepted on loopback with
verified client certificates.

## Listener checks

The intended bind host is validated before any socket is opened, then the
actual bound TCP address is validated; a failure closes the listener before a
worker or service becomes reachable. Loopback is determined from the validated
address, not from the request `Host` header or forwarding headers.

The shared bind policy accepts loopback IPv4/IPv6 literals (including
canonicalised IPv4-mapped loopback) and `localhost`. The future private
management path accepts only explicit numeric IPv4 RFC1918 or IPv6 ULA literals
when `server.allow_remote=true` and TLS is enabled. Wildcard/unspecified
(`0.0.0.0`, `::`), broadcast, multicast, link-local (including IPv6 zone-bearing
addresses), public non-private addresses, DNS hostnames and arbitrary port
strings are rejected even if `allow_remote` is true. There is no silent
fallback to loopback, no remote bypass flag, environment escape hatch or
exported test-only production enablement constructor; test-owned private
listeners are created only in isolated test harnesses after internal
validation. Note that private addressing is a defence-in-depth network
constraint, not authentication.

TLS configuration, trust roots, credentials and the certificate/key pair are
validated before the listener opens. Trust-root verification, certificate
expiry, EKU and hostname/SAN checks are enforced by TLS and the client; the
server cannot assert that its own certificate SAN matches every client URL, so
SDK server verification is authoritative on each connection.

## Credential file

The credentials file is a single strict JSON object:

```json
{
  "version": 1,
  "principals": [
    {
      "id": "engine-1",
      "token_sha256": "64 lowercase hexadecimal characters",
      "desktops": ["vdi-1"],
      "scopes": ["desktop.read", "lease.manage", "input.mouse", "input.keyboard"]
    }
  ],
  "certificates": [
    {
      "id": "engine-mtls-1",
      "certificate_sha256": "64 lowercase hexadecimal characters",
      "desktops": ["vdi-1"],
      "scopes": ["desktop.read", "lease.manage", "input.mouse", "input.keyboard"]
    }
  ]
}
```

Rules:

- unknown fields, duplicate object keys at any nesting level, extra documents
  and trailing data are rejected;
- JSON nesting deeper than 64 levels is rejected;
- version must be `1`;
- at least one principal is required;
- principal IDs must be unique within each section and match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`;
- token digests must be unique, and certificate digests must be unique;
- every certificate principal follows the same desktop and scope rules as a
  token principal;
- each desktop list and scope list must be non-empty and free of duplicates;
- the only accepted scopes are `desktop.read`, `lease.manage`, `input.mouse`,
  `input.keyboard` and `metrics.read`;
- the file must be restricted from group and other users (`0600` or stricter on
  Unix-like systems);
- files over 1 MiB are rejected (the smaller credential limit is enforced
  before reading, including if a file grows after `fstat`; certificate, key and
  CA material retains the 4 MiB limit);
- the same opened descriptor, not only its path, is checked for regular-file
  type, size and permissions via `fstat` before any read. A FIFO, directory,
  socket, device, dangling symlink or path swapped after pre-stat is rejected;
- trusted secret-manager symlinks to regular restricted files are allowed under
  the documented assumption that provisioning paths and parent directories are
  trusted and read-only; a privileged hostile administrator is outside RBee's
  guarantee.

Only the SHA-256 digest of a bearer token is stored. Bearer tokens must be at
least 32 bytes. Generate a token with a cryptographic random source and compute
its digest without placing the token in the configuration file:

```sh
token="$(openssl rand -base64 48 | tr -d '\n')"
printf '%s' "$token" | sha256sum | cut -d' ' -f1
```

Deliver the token to the authorised client over a trusted channel. Do not place
it in configuration, command-line flags, browser page context or logs.

TLS private key files must also be regular, non-empty, bounded and restricted
from group/other users on Unix-like systems. Certificate, key and CA files are
read through the same validated descriptors before parsing; PEM material is
size-bounded. Public certificate/CA permissions remain separate from the
private-key and credential permission rules. Ordinary regular files on network
filesystems remain subject to filesystem availability; provisioning should use
trusted local or supported restricted mounted storage. Rotation is restart-based
and uses the sequential maintenance-window procedure in
[../deploy/README.md](../deploy/README.md), never an overlapping start on one
display. Never place client tokens/private keys, CA signing keys or shared
Xauthority cookies in the RBee runtime mount or browser profile.

Duplicate `Authorization`, `X-RBee-Lease-ID` or `X-RBee-Request-ID` headers are
rejected rather than selecting one value. This prevents ambiguous identity or
lease selection at the HTTP boundary.

## Authentication

`local_token` and `tls_token` require `Authorization: Bearer <token>` on the
command route. Missing, malformed or unknown credentials receive 401 with
`WWW-Authenticate: Bearer`. Authentication errors are deliberately generic and
never echo the token. Command requests require a JSON media type with no charset
or UTF-8; other content types receive 415 before decoding.

Health endpoints (`GET`/`HEAD /healthz` and `/readyz`) are intentionally
unauthenticated liveness/readiness probes. They return an empty body, expose no
desktop/credential/outcome details and never call the native backend; they
still remain on the private management listener surface.

## Authorization

Every authenticated command is checked against the principal's provisioned
desktop grants and scopes. The configured `desktop.id` must appear in the
principal's `desktops` list, and the action's scope must appear in its `scopes`
list. A missing grant or scope is refused with 403 before any native call.

| Action | Required scope |
|---|---|
| `moveMouse`, `click`, `right_click`, `scroll` | `input.mouse` |
| `type`, `keyTap` | `input.keyboard` |

`desktop.read` and `lease.manage` protect the capability, geometry, focus and
outcome read endpoints and the desktop lease endpoints respectively. A
`desktop.read` request for focus also requires the configured desktop grant. The
optional `/metrics` endpoint requires an explicit `metrics.read` scope and the
configured desktop grant; `desktop.read` alone is not sufficient. Add
`metrics.read` only to a dedicated scraping principal for token or mTLS
profiles. The batch route checks every constituent command as a whole, so one
denied command denies the entire batch before any command executes. Unknown
actions are rejected without a native call.

Every command and batch also carries `X-RBee-Lease-ID`. The authenticated
principal must own that lease; a missing, malformed, expired or foreign lease is
refused with 409 before any native input. One desktop has at most one lease, so
two principals cannot interleave commands even when both hold every input
scope.

Denied requests are logged with the principal identifier and action. Credential
material is never logged.

## Rate limiting

The command and management routes are admitted in three stages. A source-keyed
limiter and a fixed global cap are applied before authentication. Authenticated
native work is charged inside the executor's admission critical section, after
deduplication, lease, queue and capacity checks have passed and immediately
before the job is enqueued. Malformed, unauthorized, invalid-lease, queue-full,
capacity-denied, replay and coalesced duplicate requests never consume the
native-work budget. A rejected request receives 429 and never reaches the
desktop backend, and an accepted charge is never leaked by a later rejection.

A non-scroll command costs one work unit and a scroll costs one unit per wheel
detent, so a batch costs the sum of its logical costs and cannot bypass the
per-principal or global budget. A guarded v2 command adds one guard unit for a
single-step action or two for a targeted `click`/`right_click`, and a geometry or
focus read costs one unit. The principal and global reservations are taken
together: if the global budget denies the work, the principal reservation is
cancelled. The configured burst must cover the largest batch cost an operator
intends to admit, including guard units. With the default scroll cap of 10 and
batch limit of 32, a worst-case all-scroll batch costs 320 units; a lower
configured burst deliberately rejects such a batch as a whole with 429.

Lease acquisition, renewal, release, status, capabilities and outcome
reconciliation use a separate bounded control budget (5/s per principal, burst
5; 50/s global, burst 50). Control handlers also have their own bounded
concurrency budget, independent of the command slots, so a release or outcome
lookup is not shed merely because every native command handler is occupied.
Recovery and reconciliation therefore remain available while native work is
saturated.

Optional `/metrics` scrapes share the pre-authentication stage and raw TCP
connection cap but use a separate small scrape budget (2/s per principal, burst
2; 5/s global, burst 5) and their own 2-handler concurrency budget. A scrape
never consumes native-work or control budget, never requires a lease, never
calls the native backend and never creates a request outcome record. Scrape
failures use the normal JSON error envelope (401/403/404/405/400/429/503);
successful scrapes use `Content-Type: text/plain; version=0.0.4; charset=utf-8`
with `Cache-Control: no-store` from the common header wrapper. Keyed rate tables
are bounded; a full table with no expired entries rejects new keys fail-closed
rather than evicting an active bucket.

The source key is the TCP peer address. `X-Forwarded-For`, `X-Real-IP` and
similar forwarding headers are not trusted, because the listener is not placed
behind a trusted proxy. Keyed limiter state is held in memory and bounded to
4096 keys per stage; entries idle for ten minutes are reclaimed when the table
reaches capacity, so source churn cannot grow it without limit. Health probes
are exempt from all three stages.

`server.max_connections` bounds accepted TCP sockets independently of rate
budgets and `server.max_concurrent_requests`: it counts handshaking, idle,
active and slow sockets from accept through closure. Native and control handler
slots remain separate; control operations progress on an existing
authenticated connection while native slots are occupied, but a fully saturated
TCP connection limit is distinct from handler saturation and can block new
connections until a slot is released.

## Audit events

Security-relevant events are emitted as structured records with fixed field
names and bounded values: authentication failures, rate-limit denials,
authorization denials, lease acquisition/renewal/release results, request-ID
conflicts and replays, geometry and focus failures, and command or batch
terminal outcomes. Records include the principal, action, effect, completed
counts and stable error classification where available. Caller-supplied
request identifiers (`X-RBee-Request-ID` and the outcome path value) are never
written to audit logs in any format or level, including command/batch outcome,
replay, submission rejection, conflict and outcome-read records; no hash,
truncated form, alias or replacement correlation identifier is logged. The
identifier remains part of request validation, deduplication, replay,
authorization and typed wire outcomes, and authorised clients reconcile it
through `GET /v2/requests/{request_id}`. Log consumers that previously
correlated by `request_id` must use the authenticated outcome API instead; no
historical logs are deleted or modified. Request bodies, type text, key
values, credentials, tokens, focus tokens, raw X11 window identifiers, raw
backend errors and unknown action names are never logged. Lease identifiers
are not logged; lease desktop and generation are recorded instead. Successful
focus read logs may include the state, geometry generation and focused window
dimensions only.

Executor lifecycle and fault transitions emit one bounded `executor state
transition` record with fixed `from`, `to` and `reason` fields (fault reasons are
fixed enumerated classes, never raw errors) at the actual transition. Fault
transitions are error-level and duplicate fault calls do not emit duplicate
records; successful periodic idle probes do not log per tick. Both JSON and
text log formats use the same fixed fields and redaction rules.
High-volume successful command and read events are emitted at debug level.
Authentication and rate-limit denials are warnings but remain bounded by the
pre-authentication admission stage and the fixed event fields.

Optional metrics expose only fixed family names, fixed label values and
numeric counters/gauges/histograms. No credential, token, focus token, desktop
or instance identifier, lease identifier, path, request body or raw backend
error is ever a metric label. Scrape requests are authenticated and rate-limited
like other management routes; the metrics handler does not log response values
or credentials.

## Request limits

The command route enforces `server.max_body_bytes` over the complete
request body, including trailing data after the first JSON value. A body that
exceeds the limit receives 413 before authorization or execution. `GET /v2/focus`
is read-only and rejects any query string or request body with
`400 invalid_request`; other methods receive `405 method_not_allowed`.

`server.max_concurrent_requests` bounds command handlers in flight. A request
that cannot acquire a slot is shed with 503 and `Retry-After: 1` instead of
queueing. Health probes do not consume command slots.

`server.max_connections` (default 128, legal range 1..4096) bounds accepted TCP
connections before TLS wrapping and before HTTP handler goroutines. Excess
clients remain in the OS accept backlog rather than allocating server
goroutines; the OS backlog is not an application queue. A connection holds one
slot across TLS handshake, keepalive, requests and closure, and closure is
idempotent. Go 1.26.12 bounds TLS handshakes by the minimum positive of
`read_header_timeout`, `read_timeout` and `write_timeout`; slow headers,
oversized headers/body, slow bodies and idle keepalives are bounded by the
existing timeouts and limits. Shutdown closes new/idle/handshaking sockets,
wakes accept/capacity waiters, and drains active handlers/native work within
the configured budgets without forcibly interrupting a CGO call.

Body/header/concurrency limits are applied after authentication and rate
admission; connection admission applies before TLS/HTTP and is intentionally a
pre-authentication bound. Malformed, unauthenticated, forbidden, wrong-desktop
or oversized requests never consume authenticated work or reach native input.

Type text is additionally bounded by `execution.max_text_bytes`. This Linux X11
backend accepts printable ASCII only; other characters are rejected before any
native dispatch rather than mistyped or sent through a clipboard fallback.
`keyTap` uses a conservative allow-list and rejects modifiers, chords and
arbitrary key names.

## Response policy

Every response, including health probes, unknown paths and admission failures,
carries `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`,
`Content-Security-Policy: default-src 'self'` and `Cache-Control: no-store`.

Command responses follow the JSON contract in `docs/api.md`. Failures carry a
stable `error.code`; messages are informational. Malformed bodies return
`invalid_request`, oversized bodies `request_too_large`, non-JSON media types
`unsupported_media_type`, unknown actions `invalid_action`, backend failures
`internal_error`, and expired whole-job budgets `execution_timeout`. Requests
rejected before executor admission use the normal error envelope.

Logs use fixed event names, error classifications and validated canonical action
names. Raw payloads, unknown field/action names, text/key values, credentials,
decoder errors and backend error text are not logged. Principal identifiers and
step indexes are logged where authorised.

## Execution safety

One serial executor owns every native call for the desktop. Single and batch
requests submit immutable jobs; there is no direct handler-to-native path.
Queued jobs are bounded by `execution.queue_capacity`, and one batch consumes one
queue slot and one absolute execution budget. Accepted batch steps run
contiguously, so another request cannot interleave between them.

The executor checks cancellation, the absolute deadline and the lease before
each step. A v2 coordinate command reads live geometry on the serial worker and
then repeats the context and lease checks before dispatching input, because a
release or expiry can occur while the geometry read is blocked. A guarded
command performs its live focus observation on the same serial worker before the
relevant native call; a targeted `click` or `right_click` repeats the check
before the click. Context/lease loss after a blocking read is rechecked first,
then stale display generation, then stale focus. Health stays responsive while
native work is blocked. If a native call remains active past its deadline, the
executor faults, rejects further admission, cancels waiting jobs and never
starts a replacement native call. A client cancellation while a native call is
active gets a bounded 100ms grace; if the call does not return, the executor
faults instead of staying ready. Cleanup runs only after the worker has
terminated; if that cannot be confirmed, shutdown fails non-zero and the display
must be reset by the supervisor. Native side effects are never automatically
retried.

Accepted jobs publish authoritative outcomes: completed commands report
`dispatched`, pre-dispatch failures `not_started`, known prefixes `partial`, and
uncertain native results `unknown`. `ErrUncertain` faults the executor
immediately. A completed multi-command job is not labelled partial merely because
it contains multiple commands.

Optional periodic idle probing runs `backend.Info` only as one non-accumulating
maintenance job on the serial worker when the executor is ready and idle
(including a valid unexpired leased idle state). It skips client work, releasing
leases, cleanup, draining, faulted, starting and invalid-lease states; it does
not mutate lease, focus/token, input or user/request state, and updates
geometry/age only while current. Cooperative stop cancellation during shutdown
or lease release is not a fault; genuine failure, timeout or a non-cooperative
call uses the existing fault/fence path. The startup display probe remains
mandatory even when `desktop.probe_interval` is `0s`.

## mTLS identities

The `mtls` profile requires a client certificate chain that verifies against
`security.ca_file`. The server uses `RequireAndVerifyClientCert`; a missing,
untrusted or expired certificate fails the TLS handshake before HTTP routing.

After verification, RBee maps the SHA-256 fingerprint of the verified leaf
certificate's DER encoding to an explicitly provisioned principal in the
`certificates` section of `credentials_file`. Common Name and Subject
Alternative Name values are not used as identity. There is no bearer-token
fallback for the mTLS profile.

Compute a client certificate fingerprint with:

```sh
openssl x509 -in client.crt -outform DER | sha256sum | cut -d' ' -f1
```

Certificate mappings, trust roots and client certificates rotate and revoke by
editing the files and restarting the service. There is no hot reload.

## TLS policy

TLS listeners require version 1.2 or newer. TLS 1.3 is preferred through the
default maximum-version policy; there is no configuration that enables older
protocol versions.

## Rotation and revocation

The credentials file, certificate mappings, trust roots and TLS key pairs are
read at startup; there is no hot reload, online revocation list or token-expiry
field. Rotation is a sequential maintenance-window operation, not a rolling
same-display replacement:

1. pre-stage and validate a complete immutable generation in protected separate
   paths using strict loaders/SDK/OpenSSL (never start a second RBee on the
   display, never mix per-file generations or overwrite active files in place);
2. freeze scheduling, reconcile accepted request IDs while the original process
   is alive, release the lease safely, stop the old process with bounded
   `SIGTERM` and require confirmed exit status 0; if abnormal/unconfirmed,
   quarantine the display and reset/recreate it plus Xauthority before reuse;
3. with the old process gone, switch the trusted supervisor/config path
   atomically to the entire staged generation, preserve one canonical per-display
   owner lock, start one replacement and verify readiness, TLS/mTLS,
   authenticated capabilities/fresh instance/fresh lease; revoke old tokens and
   certificate mappings for clients;
4. on failure stop the replacement, verify no overlap, quarantine if uncertain
   and roll back only to known-safe pinned material compatible with current
   revocation/trust (or remain unavailable). Never resurrect compromised/revoked
   credentials or fall back to unauthenticated/v1/weak TLS/public bind/replay.
   Keep protected non-secret generation/audit records and retire old secrets
   per retention policy (deletion is not a cryptographic erasure guarantee).

The operational controller owns client revocation coordination and avoiding
concurrent deployment races. A protected per-display lock namespace shared only
with trusted orchestration is an external prerequisite; direct `rbee`
invocation bypasses the launcher, and X11 same-display clients remain a shared
trust domain. Browser-to-management network isolation must be enforced
separately (all loopback aliases/IPv6, no proxy/tunnel/public port); neither
CORS/CSP nor readiness checks enforce it. Lab tests exercise sequential token
and mTLS rotation/rollback and the real isolated Supervisor 4.2.5 stop/reset/
restart/no-auto-restart flow; production automation is not provided. Readiness
is an observation gate, not ownership or display-reset proof. Full steps,
threat model and examples are in
[../deploy/README.md](../deploy/README.md).

## Deployment isolation and trust boundaries

The trusted VDI lifecycle owner, Supervisor, launch helper and management
client are trusted; browser/web content, web pages and untrusted VDI
processes are not. RBee is privileged relative to its X11 display. The display
and VDI boundary is the real isolation boundary: X11 has no per-client input
isolation, so any client authorised on the same X server can observe/inject
input. RBee API authentication, leases, focus guards and owner-only files do
not provide same-display isolation between a browser and RBee; use one isolated
display/VDI per RBee and, where feasible, a separate browser UID and protected
runtime/secret directories. Do not claim isolation from UID/Xauthority alone.

The owned X server must use an authenticated Xauthority with an owner-only
socket and no global access (`xhost +`, server `-ac`, TCP X11, host
`/tmp/.X11-unix` mount or host `DISPLAY` are prohibited). The management
listener remains loopback-only; browser-to-management separation must be
enforced by VDI/network policy or namespace separation covering all loopback
aliases (including IPv6), not by CORS/CSP or browser sandboxing. No proxy/tunnel
or published port may bridge the browser plane to management. If the platform
cannot enforce route/namespace separation, treat the example as lab-only and
not production eligible. Host/container recipes consume exact verified Git
snapshots materialised from canonical Git objects with controlled build
environments and allowlisted contexts; the container uses the pinned supported
Alpine 3.24.4 amd64 digest and exact package lock, serialises build/tag
ownership with `flock`, classifies negative smokes strictly and verifies the
image ID after smoke. Build manifests (schema 3 host, schema 5 container; historical schema 4 receipts remain historical) are
provenance records, not commit signatures or byte-identical-reproducibility
proof; schema 5 container receipts record immutable build/runtime IDs, verified
labels, final-tag publication and ownership-limited cleanup/no forced
deletion, and all required evidence digests/counts are validated and
re-verified before final tag/manifest publication, with complete receipt
schema/field validation before the tag is created. D11 records a final-tag
publication attempt before the side-effecting tag command, reconciles the
actual tag during failure cleanup while holding the per-tag lock, removes only
a verified own runtime-ID tag after confirming absence, preserves retagged or
unrelated targets, and records unconfirmed inspection states plus known IDs in
`FAILED` instead of claiming absence or success. Local D09/D10/D11
release-qualified lab evidence additionally reconstructs the verified source
via the canonical snapshot helper, checks receipt/evidence/working-tree parity
and rejects extra Go/workspace/environment/helper files before building the
driver in a controlled Go 1.26.12 environment; documented invocation scope
does not claim attestation of the already-running outer test binary. Container
rootfs inventory, package lists and allowlist/path checks are
provenance/metadata evidence, not vulnerability or secret scans. Under D14,
local scanning must use a pinned and verified official Trivy release and
vulnerability database against an exact immutable local image ID with explicit
`--image-src docker`, OS/language vulnerability and secret scopes (including
image-config secret scanning); scanner/binary/database identity, findings, triage
and unmeasured coverage (such as unregistered native libraries, historical
deleted layers or build-stage-only content) are recorded in the external D14
validation evidence rather than inferred from the build receipt. Local D07/D08
opt-in container-native and browser fixtures run on owned displays/namespaces
without weakening network or host-mount policy, but are lab evidence rather
than target VDI qualification; D08 browser lab helper/child use a cleared,
explicit sanitized environment and minimal fixture-owned `/etc` rather than
broad host configuration mounts. See [../deploy/README.md](../deploy/README.md)
for the complete trust model, build provenance/scan status and topology
checklist.

Because RBee's in-process lease is not a cross-process display mutex, the
standalone launcher `rbee-deploy launch` enforces one canonical display owner
with a protected per-display Linux `flock` inherited across `syscall.Exec`,
after validating owner-only Xauthority/socket/lock directory/binary/config and
canonical `DISPLAY=:N` (no aliases/leading zeros/mismatched flag). The lock
namespace must be trusted and shared only with cooperating orchestration; a
different lock directory or direct `rbee` invocation bypasses cooperation. A
lock being available after a crash or SIGKILL is not health evidence: no
stale-PID killing or auto-restart is provided; trusted orchestration must
quarantine and reset the display/Xauthority before replacement and must
confirm actual child exit status, not signal-zero PID liveness alone. The
standalone `wait-ready` helper accepts only explicit literal loopback origins
and exact same-origin `/metrics`, enforces one absolute shared deadline with
bounded response reads, and reads a protected metrics token through the shared
descriptor-safe bounded file path; readiness is not ownership or reset proof.
Supervisor control must stay a restricted local Unix socket with no inet
endpoint, automatic start/restart disabled, signals scoped to the owned RBee
process and stop budget covering configured drain+cleanup+overhead. Use bounded
rotated logs, core-dump protection and least capabilities; logs/metrics are
not authoritative delivery evidence. Credentials/provisioning, lifecycle/
revocation/retention and least-privilege guidance are in
[../deploy/README.md](../deploy/README.md).

## Desktop lease safety

Lease acquisition is linearised by the executor. A lease is granted only when
no other lease exists and the executor is ready. Acquisition is refused while a
previous lease is releasing, even if its active job has already stopped.

Release first marks the lease `releasing`, cancels queued jobs and requests
cancellation of the active native call. It enqueues the one privileged cleanup
job on the same serial worker that owns probe, geometry and input; no caller or
second goroutine calls cleanup directly. The lease is cleared only after that
job completes successfully. A new principal cannot acquire the desktop before
cleanup succeeds. Cleanup failure, cleanup timeout or unconfirmed quiescence
faults the executor, retains a failed lease record and requires supervised
recovery. Expiry and shutdown follow the same single-cleanup path. A
non-cooperative cleanup can only be bounded for the observer; CGO cannot be
forcibly stopped.

A caller disconnect does not abandon release: the executor completes the
bounded release operation even when the HTTP request context is cancelled. The
release budget is the command timeout plus the cleanup timeout. A client that
loses the response can read the retained lease state and must not assume the
desktop is free until the state is `released`.

## Request idempotency and outcomes

`X-RBee-Request-ID` is optional. When present, the executor stores one
authoritative terminal outcome per authenticated principal and identifier. The
request fingerprint binds that identifier to the request kind and exact ordered
command set, so an identifier cannot replay a different command or a batch with
a different shape.

A duplicate with the same fingerprint and a terminal record returns the recorded
outcome without native input. A duplicate while the original is queued or
executing waits for the original result rather than starting a second job.
Conflicting reuse receives 409 `request_id_conflict`. Invalid identifiers are
rejected before decoding or execution. The identifier is part of validation,
fingerprinting, response identity and outcome lookup, but is deliberately
omitted from audit log records; use the authenticated outcome route for
reconciliation and do not expect request IDs in process logs.

An accepted idempotent request is detached from the client connection: losing
the response does not cancel the native work, so a retry can retrieve the
outcome. The HTTP handler can therefore hold a concurrency slot until the
command timeout even after the client disconnects. Non-idempotent requests keep
the cooperative cancellation behaviour.

The registry is bounded by `execution.outcome_capacity` and
`execution.outcome_retention`. Records of the live lease are never expired or
evicted; in-flight requests remain protected until they finish or fault.
Terminal records of a closed lease remain for the configured retention window,
measured from release/failure or terminal completion, whichever is later. When
capacity is reached and no closed-lease record has expired, a new unique
identifier is shed with 503 and `Retry-After: 1` before any side effect.
Protected records are not silently evicted. Retention expiry or restart means a
later reuse of the identifier can execute again, so a missing outcome is not
permission to repeat ambiguous work.

`GET /v2/requests/{request_id}` requires `desktop.read`, applies the desktop
grant, and only exposes records owned by the authenticated principal. A record
belonging to another principal is indistinguishable from an unknown identifier.

Live-lease protection is deliberately stronger than capacity pressure: a full
registry with no expired closed-lease record rejects a new identifier with
`503` before execution rather than evicting protected work. Operators should
size `execution.outcome_capacity` for the largest unique-identifier count of a
lease, rotate long leases at safe boundaries and treat `503` as backpressure.
The default 4096 records cover about 410 seconds at 10 unique admitted jobs per
second. Deduplication protection must not be weakened to reclaim capacity.

The registry is process-local and is not replicated or persisted. A restart
forgets all identifiers and outcomes.

## V2 command surface

API v2 command routes are always registered and require the same lease,
authentication, scopes, rate limits and request limits as v1. V1 is registered
only when `api.enable_v1=true`; with the default `false`, `/v1/rb` and
`/v1/rb/batch` return 404. Disabling v1 reduces the exposed route set without
changing the v2 authorization policy.

A v2 `click` or `right_click` with both coordinates is one command that moves
the pointer and clicks under the same serial executor slot. A partial target is
rejected before native input, and a move failure prevents the click. The
command is not reported complete until both native calls return successfully.
V1 keeps its historical contract and ignores click coordinates.

`GET /v2/geometry` requires `desktop.read` and a desktop grant. It queries the
live display on the serial worker, so it cannot overlap a command, probe or
cleanup. A display-unavailable result faults the executor and makes readiness
return 503. Geometry reads do not require or consume a lease.

`GET /v2/focus` also requires `desktop.read` and a desktop grant, is read-only,
rejects queries and bodies, and shares the serial queue and command concurrency
slots without requiring a lease. The native observer uses one short-lived
authenticated XGB connection and checked `GetGeometry`, `GetInputFocus`,
`GetWindowAttributes` and `TranslateCoordinates` requests with a bounded
confirmation pass. It reports `known` only for a viewable `InputOutput` window on
the observed root, `none` for X11 focus `None`, and `unknown` for
`PointerRoot`, the root, unviewable/non-client or changing windows. Negative and
partly offscreen inner bounds are preserved. Window protocol races are healthy
`unknown`; transport, setup or root failures return `unavailable` and fault the
executor. The response never exposes raw window identifiers, titles, URLs,
selection or enumeration.

A focus token is an HMAC value bound to the process instance, desktop, current
observed state/window/bounds tuple, geometry generation and observation revision.
Unchanged observations retain the token; any observed state, window, bounds or
generation change invalidates older tokens, including change-away-and-back. The
executor keeps only the single current observation tuple and clears it on fault;
there is no token registry or historical window-ID retention. Tokens are
preconditions, not authentication or permanent window identities.

V2 `type`, `keyTap`, `click` and `right_click` may carry `expected_focus` (64
lowercase hexadecimal characters). `moveMouse`, `scroll`, v1 commands and
backends without the observer capability reject it. The executor compares the
live observed token before dispatch and returns `stale_focus` with no input when
it no longer matches; a targeted `click`/`right_click` that already moved
reports `partial` with `completed == 0` and does not click. A single command
maps `stale_focus` to 409; an accepted batch reports a failed item, skips the
suffix and carries `stale_focus` in the typed outcome. There is no automatic
retry. Display loss faults through the unavailable path, and timeout or
cancellation retains its typed outcome.

## Current limitations

- The v2 command and batch routes, and the opt-in v1 routes, enforce desktop
  grants, input scopes and lease ownership. The capability, geometry, focus and
  outcome routes enforce `desktop.read`; lease routes enforce `lease.manage`.
- Focus tokens are process-local, not persisted and not replicated. They are
  returned only to authorised `desktop.read` focus clients and are never
  logged. They are observation preconditions rather than authentication, and
  unchanged X11 state keeps the same token until an observed tuple change or
  process restart.
- Focus observation is bounded to the current root and input focus. It does not
  expose window titles, URLs, selection, enumeration or raw window identifiers.
  Focus guards verify the observed focused window/token; they do not validate
  that a pointer target belongs to the focused window and do not guarantee that
  a specific application or browser receives or acts on input.
- Batch execution is sequential and stops at the first execution failure;
  earlier commands are not rolled back and remaining commands are skipped.
- Remote access is refused at startup by the shipped CLI; mTLS is currently
  loopback-only. Future private-network activation requires a separately
  reviewed CLI/policy change, network deployment review and later gates.
- Leases are process-local and do not survive restart. A restart creates a new
  instance ID and begins a new lease generation.
- Request-ID deduplication is opt-in and process-local. Records of the live
  lease are never expired or evicted. Closed-lease records are retained for the
  configured window; capacity exhaustion rejects new identifiers rather than
  silently dropping protection. Restart still forgets records.
- The outcome registry is global rather than per-principal; one principal can
  evict another principal's terminal outcomes by consuming capacity. Per-client
  quotas remain future hardening.
- Audit records go to the configured process logger only; there is no separate
  tamper-evident audit sink or remote collector.
- Metrics are disabled by default; when enabled, they expose only a fixed
  bounded Prometheus 0.0.4 pull schema from a process-local per-instance
  collector (no global singleton, no dynamic labels). There is no push
  exporter and no metrics endpoint on a separate listener. Metrics are
  aggregates, not audit events or proof of application receipt, and reset on
  restart. Scrape rate/concurrency budgets are deliberately small; a scraper
  must handle 429 and schedule within its budget.
- Rate-limit logs are fixed-field warnings but are not sampled; the
  pre-authentication stage bounds how fast an unauthenticated source can
  generate them.
- Without `X-RBee-Request-ID`, a lost response has no replay protection.
- The native backend supports one Linux X11 screen. Wayland, multi-monitor
  topology and non-ASCII text input are not supported.
- The optional periodic idle probe runs `Info` only while the executor is idle
  and eligible (`desktop.probe_interval`, default 15s; `0s` disables periodic
  only) and is not a continuous probe during active work. There is no automatic
  recovery from a faulted executor; cooperative probe cancellation during
  shutdown/release preserves a healthy desktop, while a genuine failure, timeout
  or ambiguous stuck native call requires supervised reset. A mid-CGO display
  loss can still terminate the process and requires supervisor recovery.
- An execution timeout after native input has begun does not prove that no side
  effect occurred. Clients must not automatically retry ambiguous commands.
- Credential/TLS mapping rotation/revocation are restart-based with the
  sequential maintenance-window procedure in
  [../deploy/README.md](../deploy/README.md); there is no hot reload, overlap
  on one display or token-expiry field. Secret lifecycle/retention and lab
  provisioning are deployment-helper concerns, not a production PKI service.
  Deletion of old files is not a cryptographic erasure guarantee.
- Client certificate chain and expiry are enforced by TLS. `pkg/client` verifies
  the server against system roots or a configured CA and can present a client
  certificate for mTLS.
- `pkg/client` refuses plaintext non-loopback URLs and `InsecureSkipVerify`.
  Internally built transports bypass environment HTTP proxies and do not follow
  redirects; a supplied HTTP client is copied and its redirect policy is
  overridden without mutating the caller's value. A supplied HTTP client or
  RoundTripper remains a trusted infrastructure boundary that can bypass the
  internal transport's proxy, redirect and TLS-configuration assurances; the
  management path must use the secure default or an independently verified
  equivalent, and credentials are never attached to proxy or redirect targets.
- `pkg/client` supports v2 lease acquisition, renewal, release, status, command
  and batch submission, geometry, focus observation and capabilities.
  `WithLease` returns a bound copy rather than mutating a shared client. It does
  not renew leases automatically; callers must renew before expiry or handle
  `409 lease_expired`.
- The service remains loopback-only and is not a production security boundary
  or network-accessible desktop controller until a separately reviewed remote
  activation and later deployment gates are complete. The D06/D06-R
  deployment examples/launch guard/supervisor recipe are local evidence, not
  deployment approval; D07 added exact canonical snapshot/build provenance,
  descriptor-safe config loading, audit/redaction tests, an opt-in
  container-native Xvfb event smoke and controlled local Chromium/Firefox
  fixtures, all run locally on owned displays/namespaces. Real native arm64
  CGO execution, target VDI/browser qualification (including production page
  zoom semantics) and target Supervisor/account/network policy remain
  external/unqualified and are not inferred. D14 separately approves verified
  local Trivy scanning and compatible CodeQL preparation; exact scan findings,
  coverage gaps and CodeQL activation/analysis states are tracked in external
  D14 validation evidence rather than inferred from local fixtures. Real
  isolated Supervisor 4.2.5 parse/start/stop/no-auto-restart flow was executed
  locally via the opt-in test; target VDI Supervisor/user policy remains
  external.
  D14 implements the approved audit privacy policy: caller-supplied request IDs
  are omitted from every command, batch, replay, rejection, conflict and
  outcome-read audit log record in JSON and text formats at every level, while
  HTTP API/SDK validation, lease binding, fingerprinting, replay/coalescing,
  conflict responses and authoritative outcome retrieval are unchanged. Earlier
  D05-D13 statements describing the prior open policy remain historical and are
  not retroactively rewritten. Under the same D14 approval, local image
  vulnerability/secret scanning requires a pinned and verified official Trivy
  release and database against exact immutable image IDs with explicit scope
  and redacted coverage/triage evidence, and CodeQL preparation requires a
  compatible pinned action/runtime and independent exact-SHA analysis evidence;
  scanner execution, permanent repository configuration and any remaining
  external gate are reported separately in the external D14 validation record
  and are not a blanket security clearance. The D09 approved Go 1.26.12 patch
  upgrade remains pinned; fresh source/toolchain `govulncheck` exits 0 with no
  reachable vulnerabilities and is bounded Go reachability evidence, not an
  OS/package/image-secret or CodeQL clearance. Native arm64 CGO and target
  VDI/browser/account/network/Supervisor qualification remain external and
  unqualified. D12's inventory container ownership checks preserve verified own
  state before ordinary removal and retain unverified/uncertain targets for
  review with `FAILED` evidence. RobotGo mid-CGO display loss can still
  terminate the process and requires supervisor reset; no in-process recovery
  or native retry exists. Container builds require the default local Docker
  context/builder (rejecting environment/config selectors and non-default
  effective driver/endpoint); all receipt evidence digests/counts are checked
  and re-verified before final tag/manifest publication and the complete schema
  5 receipt is validated before tagging. Ambiguous tag mutation/errors are
  reconciled under the per-tag lock with precise confirmed/uncertain state in
  `FAILED`; no success receipt or unverified removal is claimed. D12 verifies
  the disposable inventory container's exact full ID, invocation-specific name,
  ownership label, immutable runtime image and never-started state together
  before export or ordinary non-forced removal, confirms absence before success
  claims, and retains unverified/mismatched/uncertain targets with identifying
  failure evidence rather than deleting by canonical syntax/name/image alone.
  Release-qualified qualification evidence is bound to a verified
  snapshot-derived source/context/patch and controlled driver build, with ad
  hoc runs labelled separately; source or environment drift fails before
  Docker/cleanup, and the documented invocation does not attest the
  already-running outer test binary.
