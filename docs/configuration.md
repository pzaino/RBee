# RBee configuration

RBee uses a strict typed JSON configuration. The service reads an optional JSON
file, applies documented environment overrides and explicit command-line
overrides, then validates the result.

## Precedence

Configuration is applied in this order, with later layers replacing earlier
values:

1. built-in defaults;
2. the JSON configuration file;
3. documented environment overrides;
4. explicitly provided command-line overrides.

The final result is validated as one configuration, including cross-field
constraints.

## Command-line overrides

| Flag | Overrides | Notes |
|---|---|---|
| `-config PATH` | configuration file path | optional |
| `-host HOST` | `server.host` | IPv6 hosts are supported |
| `-port PORT` | `server.port` | integer, validated range `1..65535` |
| `-sslmode MODE` | `security.mode` | `enable` maps to `tls_token`; `disable` maps to `local_token`; `tls_token`, `mtls` and `local_token` are accepted directly |
| `-certfile PATH` | `security.cert_file` | TLS certificate path |
| `-keyfile PATH` | `security.key_file` | TLS private key path |
| `-ratelimit RATE,BURST` | `rate_limit.per_client`, `rate_limit.burst` | exactly two positive integers |

Only flags explicitly supplied on the command line override lower-precedence
values. Malformed ports, rates, durations and unknown `-sslmode` values are
startup errors. Secrets and token material are never accepted as command-line
values; use restricted credential files.

In this revision, `server.allow_remote=true` is refused at startup by the
shipped CLI. The shared bind policy validates loopback literals/`localhost`, or
an explicit numeric private IPv4 RFC1918/IPv6 ULA literal with
`allow_remote=true` and TLS for a separately reviewed future activation. It
rejects DNS hostnames, wildcard/unspecified, public, multicast, broadcast and
link-local or zone-bearing addresses; the shipped CLI still refuses remote
opt-in. Token authentication is enforced for the command route; the credentials
file must exist, be non-empty and not be accessible by group or other users.
mTLS verifies client certificates against `ca_file` and maps their fingerprints
through the `certificates` section of `credentials_file`. Desktop grants and
action scopes are enforced for the command route: the configured `desktop.id`
must be granted to the principal, mouse actions require `input.mouse`, and
keyboard actions require `input.keyboard`. The service must remain loopback-only
and is not a production security boundary. See `docs/security.md`.

## File format

The configuration file is a single JSON object.

- Unknown fields are rejected at every nesting level.
- Duplicate object keys are rejected at every nesting level.
- JSON nesting deeper than 64 levels is rejected.
- A second JSON document or trailing data is rejected.
- Empty files are rejected.
- Files larger than 1 MiB are rejected.
- The file is opened through the shared non-blocking Linux descriptor
  (`O_NONBLOCK|O_CLOEXEC|O_NOCTTY`), validated on that same descriptor with
  `fstat` as a regular non-empty file within the size bound, and read
  boundedly; a FIFO, directory, device, symlink to a non-regular file, path
  replacement before open, or group/other-writable mode is rejected. Trusted
  secret-manager symlinks to restricted regular files remain supported under
  the documented provisioning-path assumption.
- Durations are strings understood by Go's `time.ParseDuration`, for example
  `"5s"`, `"30s"`, `"5m"` or `"1h30m"`. Numeric or `null` durations are
  rejected, as are malformed or overflowed duration values.
- `observability.enable_metrics` must be a JSON boolean; explicit `null` or
  non-boolean values and a `null` observability object are rejected.
- Token values, private keys and other secrets are not configuration fields.
  Credential material is referenced by file path.

`configs/rbee.example.json` contains a complete example. Minimal validated
loopback examples for each security profile are in `deploy/configs/`
(`local_token`, `tls_token`, `mtls`); they use the same strict schema, set
`server.allow_remote`/`api.enable_v1` to `false`, keep metrics off by default
and reference separate restricted runtime secret paths. Deployment,
provisioning, launch-guard, Supervisor and rotation guidance is in
[../deploy/README.md](../deploy/README.md); do not add extra pseudo-fields to
configuration for deployment purposes.

## Defaults

| Setting | Default |
|---|---|
| `server.host` | `127.0.0.1` |
| `server.port` | `3000` |
| `server.allow_remote` | `false` |
| `server.read_header_timeout` | `5s` |
| `server.read_timeout` | `10s` |
| `server.write_timeout` | `45s` |
| `server.idle_timeout` | `30s` |
| `server.max_header_bytes` | `16384` |
| `server.max_body_bytes` | `65536` |
| `server.max_concurrent_requests` | `64` |
| `server.max_connections` | `128` |
| `security.mode` | `tls_token` |
| `security.cert_file`, `key_file`, `ca_file`, `credentials_file` | empty |
| `desktop.id` | empty |
| `desktop.probe_interval` | `15s` |
| `execution.queue_capacity` | `16` |
| `execution.command_timeout` | `10s` |
| `execution.max_command_timeout` | `30s` |
| `execution.max_text_bytes` | `8192` |
| `execution.max_batch_commands` | `32` |
| `execution.lease_duration` | `60s` |
| `execution.outcome_retention` | `5m` |
| `execution.outcome_capacity` | `4096` |
| `execution.max_scroll_magnitude` | `10` |
| `execution.shutdown_timeout` | `30s` |
| `execution.cleanup_timeout` | `5s` |
| `rate_limit.per_client` | `10` |
| `rate_limit.burst` | `32` |
| `rate_limit.global_per_second` | `100` |
| `rate_limit.global_burst` | `100` |
| `rate_limit.pre_auth_per_second` | `20` |
| `rate_limit.pre_auth_burst` | `20` |
| `api.enable_v1` | `false` |
| `observability.enable_metrics` | `false` |
| `logging.level` | `info` |
| `logging.format` | `json` |

`desktop.id` and the credential paths required by the selected security mode
have no safe defaults. A configuration that omits them fails validation.

API v2 command routes (`/v2/commands`, `/v2/commands/batch`) and
`GET /v2/geometry` are always registered. `api.enable_v1=true` additionally
registers the legacy `/v1/rb` and `/v1/rb/batch` routes. With the default
`false`, v1 requests return 404. `observability.enable_metrics=true` additionally
registers `GET /metrics`; with the default `false`, `/metrics` returns 404. Both
API versions follow `docs/api.md`; metrics follow `docs/metrics.md`.

## Environment overrides

| Environment variable | Field |
|---|---|
| `RBEE_SERVER_HOST` | `server.host` |
| `RBEE_SERVER_PORT` | `server.port` |
| `RBEE_SERVER_ALLOW_REMOTE` | `server.allow_remote` |
| `RBEE_SERVER_READ_HEADER_TIMEOUT` | `server.read_header_timeout` |
| `RBEE_SERVER_READ_TIMEOUT` | `server.read_timeout` |
| `RBEE_SERVER_WRITE_TIMEOUT` | `server.write_timeout` |
| `RBEE_SERVER_IDLE_TIMEOUT` | `server.idle_timeout` |
| `RBEE_SERVER_MAX_HEADER_BYTES` | `server.max_header_bytes` |
| `RBEE_SERVER_MAX_BODY_BYTES` | `server.max_body_bytes` |
| `RBEE_SERVER_MAX_CONCURRENT_REQUESTS` | `server.max_concurrent_requests` |
| `RBEE_SERVER_MAX_CONNECTIONS` | `server.max_connections` |
| `RBEE_SECURITY_MODE` | `security.mode` |
| `RBEE_SECURITY_CERT_FILE` | `security.cert_file` |
| `RBEE_SECURITY_KEY_FILE` | `security.key_file` |
| `RBEE_SECURITY_CA_FILE` | `security.ca_file` |
| `RBEE_SECURITY_CREDENTIALS_FILE` | `security.credentials_file` |
| `RBEE_DESKTOP_ID` | `desktop.id` |
| `RBEE_DESKTOP_PROBE_INTERVAL` | `desktop.probe_interval` |
| `RBEE_EXECUTION_QUEUE_CAPACITY` | `execution.queue_capacity` |
| `RBEE_EXECUTION_COMMAND_TIMEOUT` | `execution.command_timeout` |
| `RBEE_EXECUTION_MAX_COMMAND_TIMEOUT` | `execution.max_command_timeout` |
| `RBEE_EXECUTION_MAX_TEXT_BYTES` | `execution.max_text_bytes` |
| `RBEE_EXECUTION_MAX_BATCH_COMMANDS` | `execution.max_batch_commands` |
| `RBEE_EXECUTION_LEASE_DURATION` | `execution.lease_duration` |
| `RBEE_EXECUTION_OUTCOME_RETENTION` | `execution.outcome_retention` |
| `RBEE_EXECUTION_OUTCOME_CAPACITY` | `execution.outcome_capacity` |
| `RBEE_EXECUTION_MAX_SCROLL_MAGNITUDE` | `execution.max_scroll_magnitude` |
| `RBEE_EXECUTION_SHUTDOWN_TIMEOUT` | `execution.shutdown_timeout` |
| `RBEE_EXECUTION_CLEANUP_TIMEOUT` | `execution.cleanup_timeout` |
| `RBEE_RATE_LIMIT_PER_CLIENT` | `rate_limit.per_client` |
| `RBEE_RATE_LIMIT_BURST` | `rate_limit.burst` |
| `RBEE_RATE_LIMIT_GLOBAL_PER_SECOND` | `rate_limit.global_per_second` |
| `RBEE_RATE_LIMIT_GLOBAL_BURST` | `rate_limit.global_burst` |
| `RBEE_RATE_LIMIT_PRE_AUTH_PER_SECOND` | `rate_limit.pre_auth_per_second` |
| `RBEE_RATE_LIMIT_PRE_AUTH_BURST` | `rate_limit.pre_auth_burst` |
| `RBEE_API_ENABLE_V1` | `api.enable_v1` |
| `RBEE_OBSERVABILITY_ENABLE_METRICS` | `observability.enable_metrics` |
| `RBEE_LOGGING_LEVEL` | `logging.level` |
| `RBEE_LOGGING_FORMAT` | `logging.format` |

## Server lifecycle

The configured read-header, read, write and idle timeouts and
`server.max_header_bytes` are applied to the HTTP server. The intended bind
host is validated before any socket is opened; TLS certificate, private key, CA
and credential loading and listener binding are completed before the startup
message is emitted. Invalid configuration, credentials, trust roots or TLS key
pairs fail before a listener is reachable.

`server.max_connections` bounds accepted TCP sockets (default 128, legal range
`1..4096`), including handshaking, idle keepalive, active and slow connections.
It is separate from `server.max_concurrent_requests`, which bounds HTTP handlers
in flight. The raw TCP listener reserves a connection slot before `Accept` and
is wrapped before TLS; excess clients wait in the operating-system accept
backlog rather than allocating goroutines. A slot is held until the connection
is closed (including TLS handshake failure, client EOF, transport error,
server shutdown and repeated Close). The OS backlog size is kernel-dependent
and is not a second application queue.

Go HTTP/1.1 is the negotiated protocol for this `tls.NewListener` + `Serve`
path because the server does not advertise HTTP/2 ALPN. Go 1.26.12 applies a
TLS handshake deadline equal to the minimum positive of `read_header_timeout`,
`read_timeout` and `write_timeout`; all three are required to be positive, so
stalled handshakes are bounded without a separate setting. Request headers are
bounded by `read_header_timeout`/`max_header_bytes`, the whole request read by
`read_timeout`, response delivery by `write_timeout`, and idle keepalive by
`idle_timeout`.

The configured timeouts include the detached lease-release upper bound:
`execution.command_timeout + execution.cleanup_timeout + 100ms` cancellation
grace. Validation uses checked duration arithmetic and requires
`server.write_timeout` to cover both `server.read_timeout +
execution.max_command_timeout` and `server.read_timeout + lease release upper
bound`. HTTP delivery timeouts are not execution outcomes: an accepted command
or idempotent request remains authoritative even if the client loses the
response; reconcile through the request outcome or lease state rather than
automatically retrying ambiguous work.

`SIGINT` and `SIGTERM` request shutdown. Readiness is cleared and executor
admission stops, queued jobs are cancelled, and idle or new/handshaking
connections are closed while in-flight HTTP handlers are drained up to
`execution.shutdown_timeout`; the listener closes, wakes blocked accepts and
capacity waiters, and releases underlying sockets. The serial native worker
must then terminate before cleanup runs with the independent
`execution.cleanup_timeout`. Cleanup is skipped when native quiescence cannot be
confirmed. Successful drain and cleanup exit with status 0; a shutdown,
native-drain or cleanup failure exits non-zero. An ambiguous stuck native call
requires supervisor recovery or display reset before reuse.

## Execution boundary

One serial executor owns every native call for the desktop, including the
startup probe and cleanup. The server submits immutable validated jobs and has
no direct native path.

- `execution.queue_capacity` bounds waiting jobs, excluding the active job.
- `execution.command_timeout` is the absolute whole-job budget, including queue
  wait, validation and every step of a batch.
- `execution.max_command_timeout` is the configured upper bound; there is no
  client-selected timeout.
- `execution.max_text_bytes` bounds decoded type text.
- `execution.max_batch_commands` bounds batch length.
- `execution.lease_duration` is the initial and renewed desktop lease lifetime.
- `execution.cleanup_timeout` bounds native cleanup after quiescence.
- `execution.outcome_retention` bounds how long a terminal request outcome of a
  closed lease is retained for replay and lookup. Records of the live lease are
  never expired or evicted.
- `execution.outcome_capacity` is a hard bound on retained records, including
  in-flight requests. When the table has no expired closed-lease record, a new
  identifier is rejected before any side effect; protected records are not
  silently evicted.
- `execution.max_scroll_magnitude` bounds `abs(dx)+abs(dy)` for one v2 scroll
  command. The default is 10; the legal range is 1..10000. The server validates
  single and batch requests against this value, the executor defensively
  validates scroll commands again, and `/v2/capabilities` advertises the
  effective limit and `scroll_unit: "wheel_detent"`. A zero standalone SDK
  limit means only the absolute 10000 ceiling; it never disables that ceiling.
- `desktop.probe_interval` controls the periodic idle display probe. The default
  is `15s`; legal values are `0s` or `1s..10m`. `0s` disables periodic probing
  only: the startup display/XTEST probe remains mandatory. The probe runs as a
  single non-accumulating maintenance job on the serial worker only when the
  executor is ready and idle, including a valid unexpired leased idle state, and
  skips client work, releasing leases, cleanup, draining, faulted and invalid
  lease states. It calls only backend `Info`, never mutates lease, focus/token,
  input or request state, and updates geometry/age only while current. A
  cooperative stop cancellation during shutdown/release does not fault a
  healthy desktop; a genuine failure, timeout or non-cooperative call uses the
  existing fault/fence machinery. A successful probe is not application input
  proof and is not logged per tick.

## Observability and metrics

`observability.enable_metrics` defaults to `false`; existing configurations
load with metrics disabled. When enabled, `GET /metrics` is registered on the
existing management listener and exposes a fixed Prometheus text exposition
0.0.4 schema from a per-process bounded collector with no global singleton and
no dynamic or high-cardinality labels. It requires the active `local_token`,
`tls_token` or `mtls` authentication profile, an explicit `metrics.read` scope
and the configured desktop grant. It does not require a lease, never calls the
native backend, never charges native work or creates a request outcome record,
and remains available while the executor is faulted or draining. Query strings,
request bodies and methods other than `GET` are rejected.

The metrics route shares the raw TCP connection limit and pre-authentication
stage. It has a separate small scrape concurrency budget of 2 handlers and
separate fixed rate budgets (2 scrapes/s, burst 2 per principal; 5 scrapes/s,
burst 5 global), independent of native work and control budgets. The fixed
schema has 51 families, 1,220 series and 1,322 lines (about 97 KiB typical,
120,339 bytes worst-case); rendering refuses payloads over 256 KiB. The
collector snapshot copies fixed gauges/counters under executor/collector locks
and releases them before rendering or response I/O. See
[docs/metrics.md](metrics.md) for the families, labels, histogram buckets and
accounting points, and [../deploy/README.md](../deploy/README.md) for
deployment sizing, dedicated scraper/provisioning guidance and fleet bandwidth
estimates.

The `metrics.read` scope is accepted in token and certificate principals for the
selected security profile. Configure a dedicated scraping principal with
`metrics.read` and the desktop grant; do not add the scope to interactive
clients unless they need it. No CLI flag supplies secrets or metrics scope; use
the strict credentials file.

A v2 `moveMouse` must carry both coordinates explicitly; `0,0` is valid only
when both fields are present. A v1 move keeps its historical schema.

Command and batch requests must carry a valid `X-RBee-Lease-ID` owned by the
authenticated principal. Lease acquisition requires `lease.manage`; commands
still require their input scope. See `docs/api.md`.

`GET /v2/focus` is read-only, requires `desktop.read` and the configured desktop
grant, does not require a lease and consumes one native work unit. Optional v2
`expected_focus` guards on `type`, `keyTap`, `click` and `right_click` use
process-local tokens from a `known` observation; tokens have no configuration
and are not persisted across restart. Guarded work costs one additional unit for
a single-step command and two for a targeted `click` or `right_click`.

An optional `X-RBee-Request-ID` provides at-most-once execution while the
originating lease and its retained records are protected. The registry is keyed
by principal and request identifier and additionally records the originating
lease, generation and instance. A duplicate with a different lease or request
shape is a conflict, never a replay.

Live-lease records survive TTL and capacity pressure. After a lease closes,
terminal records remain for `execution.outcome_retention`, measured from
release/failure or terminal completion, whichever is later. When
`execution.outcome_capacity` is full and no closed-lease record has expired, new
unique identifiers are rejected with 503 and `Retry-After: 1` before execution.
There is no silent eviction of protected records. Clients must finish/release
leases and rotate request identifiers; a missing outcome after retention or
restart is not permission to repeat ambiguous work.

Body-size and concurrent-request limits are separate from the executor queue
and are applied on the command routes as described below.

## Health endpoints

- `GET /healthz` returns 200 while the process can serve health requests.
- `GET /readyz` returns 200 when startup initialisation has completed and 503
  while the service is unready.
- `HEAD` is accepted for both endpoints; other methods return 405.

Readiness starts false. Startup fails closed unless the serial executor's
desktop probe succeeds; readiness is set only after that probe, server, TLS
configuration and listener initialisation. Health probes never call the native
desktop backend and remain available while native work is blocked.

Readiness reflects the executor's cached state. A display-unavailable result or
an ambiguous stuck native call faults the executor and makes `/readyz` return
503; there is no automatic unfencing. The optional periodic idle display probe
(`desktop.probe_interval`) runs `Info` through the serial worker when the
service is ready and idle (including a valid leased idle service), skips work,
release, cleanup, drain, fault and starting/invalid-lease states without
accumulating queued probes, and updates geometry/age only while current.
Cooperative stop cancellation during shutdown or release preserves a healthy
desktop; genuine failure, timeout or a non-cooperative call faults through the
existing fence machinery. The probe remains an idle health check, not proof that
an application acted on input or that an external display fault across a
blocking CGO call can be prevented.

## Rate limiting

The v2 and opt-in v1 command routes, batch routes, sessions, capabilities,
geometry, focus and outcome lookup are admitted in three stages:

1. `rate_limit.pre_auth_per_second` and `rate_limit.pre_auth_burst` bound each
   connection source before authentication. The source is the TCP peer address;
   forwarding headers are not trusted. A fixed global pre-authentication cap
   (1000/s, burst 1000) also bounds total pre-auth work.
2. `rate_limit.per_client` and `rate_limit.burst` bound each authenticated
   native-work principal independently.
3. `rate_limit.global_per_second` and `rate_limit.global_burst` cap all
   authenticated native work on the server.

Command and batch admission charges authenticated work inside the executor,
after syntax, authorization, lease-header and request-ID checks and after
deduplication, lease, queue and capacity validation. A single non-scroll command
costs one unit, a scroll costs one unit per wheel detent and a guarded command
adds one guard unit, or two for a targeted `click`/`right_click`. A batch costs
the sum of its logical and guard units. Replays, coalesced duplicates and work
rejected by the executor never consume the budget. Malformed, unauthorized,
invalid-lease, queue-full and capacity-denied work does not consume the
native-work budget. Geometry and focus reads consume one work unit.

Lease acquisition, renewal, release, status, capabilities and outcome
reconciliation use a separate fixed control budget (5/s per principal, burst 5;
50/s global, burst 50) and a separate bounded handler-concurrency budget. This
keeps recovery and reconciliation available while native work is saturated; it
is not an unlimited bypass.

Optional `/metrics` scrapes share pre-authentication admission and the raw TCP
connection cap but use a separate small scrape budget: 2 scrapes/s with burst 2
per principal and 5 scrapes/s with burst 5 global, plus 2 dedicated scrape
handler-concurrency slots. A scrape never consumes the native-work or control
budgets. Scrape denials return 429 `rate_limited`; clients should respect
`Retry-After`/monitoring intervals rather than retrying immediately.

`rate_limit.burst` must be at least the largest batch cost an operator intends
to admit, including scroll-detent and focus-guard units; the default `32` covers
32 unguarded non-scroll commands. A batch whose total cost exceeds the available
burst receives 429 as a whole. Keyed
limiter state is held in memory and bounded to 4096 keys per stage; entries idle
for ten minutes are reclaimed. If the table is full with active keys and none
have expired, new keys are rejected fail-closed instead of evicting an active
bucket. Health probes are exempt.

`-ratelimit RATE,BURST` overrides the per-principal budget only; the
pre-authentication and global budgets are configured through the file or
environment.

The management routes also enforce `server.max_body_bytes` over the complete
request body and `server.max_concurrent_requests` for handlers in flight. An
oversized body receives 413 before authorization or execution. Excess
concurrency receives 503 with `Retry-After: 1` instead of queueing. Health
probes are exempt from command concurrency admission.

Batch requests are additionally bounded by `execution.max_batch_commands`. An
empty or oversized batch receives 400 before authorization or execution.

## Validation

The loader rejects:

- a missing or blank `server.host`;
- ports outside `1..65535`;
- non-positive timeouts;
- header limits outside `1..1MiB`;
- body limits outside `1..16MiB`;
- concurrent-request limits outside `1..1024`;
- connection limits outside `1..4096`;
- queue capacities outside `1..1024`;
- text limits outside `1..1MiB`;
- batch limits outside `1..1024`;
- outcome capacities outside `1..1MiB`;
- scroll magnitudes outside `1..10000`;
- rate values outside `1..1000000`;
- unsupported security, logging-level or logging-format values;
- missing credential paths required by the selected security mode;
- a missing `desktop.id`;
- `desktop.probe_interval` outside `0s` or `1s..10m`, negative, malformed or
  overflowing; explicit `null` durations and non-boolean/null observability
  switches are rejected;
- `execution.max_command_timeout` smaller than `execution.command_timeout`;
- `server.write_timeout` not greater than `execution.max_command_timeout`;
- `server.write_timeout` smaller than `server.read_timeout` plus
  `execution.max_command_timeout` (insufficient response headroom);
- `server.write_timeout` smaller than `server.read_timeout` plus the lease
  release budget (`execution.command_timeout + execution.cleanup_timeout +
  100ms`), or duration arithmetic overflow;
- `execution.lease_duration` not greater than `execution.max_command_timeout`;
- `execution.shutdown_timeout` not greater than `execution.cleanup_timeout`;
- a non-loopback bind without `server.allow_remote`;
- a wildcard/unspecified, public, multicast, broadcast, link-local,
  zone-bearing or DNS hostname for the future private management path;
- `local_token` combined with `server.allow_remote`, TLS or a non-loopback bind.

`security.mode` accepts `tls_token`, `mtls` or `local_token`.

- `tls_token` requires `cert_file`, `key_file` and `credentials_file`.
- `mtls` requires `cert_file`, `key_file`, `ca_file` and `credentials_file`
  containing certificate mappings.
- `local_token` requires `credentials_file` and is loopback-only.
