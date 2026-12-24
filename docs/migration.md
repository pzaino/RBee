# Migrating to the current RBee API

This guide describes the move from the legacy RBee service and from the earlier
v1-only refactor to the current v2-primary API. It covers configuration, client
code, v1 compatibility and the downstream CROWler/VDI integration.

The current API is documented in [api.md](api.md). Configuration is documented in
[configuration.md](configuration.md).

## Compatibility summary

| Area | Legacy behaviour | Current behaviour |
|---|---|---|
| Command route | `POST /v1/rb` always present, no authentication | `POST /v2/commands` primary; v1 only when `api.enable_v1=true` |
| Lease | None | Required exclusive lease on every command and batch |
| Request IDs | None | Optional `X-RBee-Request-ID`, lease-bound deduplication and outcomes |
| Click coordinates | Ignored | V2 targeted click with expected display generation; v1 still ignores coordinates |
| Geometry | Cached only, no route | `GET /v2/geometry` live read and generation guard |
| Focus | Unavailable | `GET /v2/focus` live read without a lease; optional v2 `expected_focus` guard |
| Scroll | Selector/value rejected | V2-only wheel-detent `scroll` with explicit signed deltas |
| Security | Anonymous | Bearer token, TLS token or mTLS profile |
| Rate admission | One per-request limiter | Pre-auth + per-principal/global work budgets + separate control/scrape budgets |
| Observability | Ad-hoc logs only | Structured lifecycle/fault logs, optional fixed-schema `/metrics`, periodic idle display probe |
| Configuration | Flags only | Strict typed JSON + environment + explicit CLI overrides |
| Credentials | None | Restricted credentials file with token digests or certificate mappings |
| Logging | Ad-hoc | Structured bounded audit events; caller request IDs omitted from logs |

## Configuration migration

Legacy flag-only startup:

```sh
rbee -host localhost -port 3000 -sslmode disable
```

Current equivalents:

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

```sh
rbee -config /etc/rbee/config.json
```

Notes:

- `-sslmode enable` maps to `tls_token`; `-sslmode disable` maps to
  `local_token`. Prefer canonical mode names in configuration.
- Malformed ports, rates, durations and unknown modes are startup errors.
- `-ratelimit RATE,BURST` overrides only the per-principal budget.
- `desktop.id` is mandatory and must appear in each principal's desktop grants.
- Credentials and TLS material are file references, never inline secrets.
- `api.enable_v1` defaults to `false`. Set it to `true` only for a legacy
  consumer that has not moved to v2.
- `observability.enable_metrics` defaults to `false`; existing configurations
  load with metrics disabled and `/metrics` absent (404). Set it to `true` only
  when a dedicated scraper principal has `metrics.read` and the desktop grant.
  The observability block is strict: `enable_metrics` must be a JSON boolean,
  explicit `null`/non-boolean values and a `null` observability object are
  rejected.
- `desktop.probe_interval` defaults to `15s`. Existing configurations without
  the field gain the periodic idle probe on that interval. Set it to `0s` to
  disable periodic probing only; the startup display probe is still mandatory.
  Non-zero values must be in `1s..10m`; malformed, `null` or overflow durations
  fail startup.
- `rate_limit.burst` now defaults to 32 so a full default batch can be admitted.
  Set it at least as large as any batch the deployment will submit.
- `server.max_connections` is an additive setting with default 128 (range
  1..4096). Existing configs that omit it keep the safe default; tiny embedded
  tests or constrained deployments may lower it explicitly. It bounds accepted
  TCP sockets, including idle/handshaking sockets, separately from handler
  concurrency.
- Timeout validation now uses checked arithmetic and also requires
  `server.write_timeout` to cover `server.read_timeout` plus the lease-release
  upper bound (`execution.command_timeout + execution.cleanup_timeout +
  100ms`). Defaults remain coherent; unusually large cleanup/command budgets
  may need a larger `write_timeout`.
- Configuration and credential loading open secret/key files with a
  non-blocking Linux descriptor and validate the opened descriptor via `fstat`
  before reading. FIFOs/directories/sockets/devices are rejected promptly;
  trusted secret-manager symlinks to restricted regular files remain supported
  under trusted provisioning-parent assumptions. Non-Linux secret reads fail
  closed.
- The shipped CLI still refuses `server.allow_remote=true` for all profiles.
  The shared future-private bind policy validates explicit numeric RFC1918/IPv6
  ULA hosts with `allow_remote=true` and TLS, rejecting wildcards, public,
  broadcast, multicast, link-local/zone and DNS hosts. Remote activation is a
  separate reviewed change, not part of this release.
- If using `pkg/client`, the secure internal transport remains the default;
  a caller-supplied `HTTPClient`/RoundTripper is trusted infrastructure and can
  bypass its proxy, redirect and TLS assurances.
- Duplicate JSON keys, excessive nesting, unknown fields and trailing documents
  are rejected in configuration and credentials.

## Credential migration

Create a restricted credentials file:

```json
{
  "version": 1,
  "principals": [
    {
      "id": "engine-1",
      "token_sha256": "<sha256 digest>",
      "desktops": ["vdi-1"],
      "scopes": ["desktop.read", "lease.manage", "input.mouse", "input.keyboard"]
    }
  ]
}
```

```sh
chmod 600 /etc/rbee/credentials.json
```

Tokens must be at least 32 bytes. Only the digest is stored. For mTLS, add a
`certificates` section with verified leaf fingerprints; CN and SAN are not used
as identities. The accepted scopes are now `desktop.read`, `lease.manage`,
`input.mouse`, `input.keyboard` and `metrics.read`. Add `metrics.read` only to a
dedicated metrics scraper principal when the optional endpoint is enabled; it
does not imply command or lease rights and requires the configured desktop
grant.

Keep credentials per-VDI and per-role rather than sharing one global secret.
The `deploy/provision-lab.sh` helper and `deploy/configs/*.example.json` files
demonstrate protected local lab provisioning with separate runtime/client/CA
material; they are not a production PKI or secret manager. In production use
the platform secret manager with protected immutable generations and trusted
local/mounted storage. Rotation/revocation is restart-based using the
sequential maintenance-window procedure in
[../deploy/README.md](../deploy/README.md): stage and validate a complete new
generation, reconcile/stop the old owner with confirmed exit 0 (or reset the
display/Xauthority if abnormal), switch the whole generation atomically, start
one replacement with the per-display lock, verify readiness/TLS/fresh
identity/lease, and revoke old material; never overwrite active files in place,
start an overlapping process on the same display, or resurrect compromised
credentials.

## API migration

### 1. Enable authentication and a desktop grant

Every command now requires an authenticated principal with:

- the configured `desktop.id` in its desktop grants;
- `input.mouse` for pointer actions;
- `input.keyboard` for text/key actions;
- `lease.manage` for sessions;
- `desktop.read` for geometry, focus observation, capabilities and outcomes.

### 2. Acquire and bind a lease

V2 command and batch requests require `X-RBee-Lease-ID`:

```http
POST /v2/sessions
Authorization: Bearer <token>
Content-Type: application/json

{}
```

Use the returned `lease_id` on every command. Release it explicitly when done;
otherwise it expires after `execution.lease_duration`. Renew before expiry if
the session is longer than the lease.

Only one principal can own the desktop at a time. A second acquisition receives
`409 lease_conflict`.

### 3. Move commands to v2

```http
POST /v2/commands
Authorization: Bearer <token>
X-RBee-Lease-ID: <lease_id>
X-RBee-Request-ID: <optional idempotency key>
Content-Type: application/json

{"action":"click","x":640,"y":480,"expected_generation":2}
```

`moveMouse`, `click`, `right_click`, `type` and `keyTap` keep their names. V2
adds wheel-detent `scroll` with explicit signed `dx`/`dy`; it is not available
on v1 and is not a DOM or pixel scroll. V2 targeted `click` and `right_click`
move before clicking; v1 ignores supplied click coordinates. A partial target
receives 400. A v2 `moveMouse` must carry both coordinates explicitly; use
`SetTarget` or `NewMoveCommand` when building one in Go. Use
`api.NewScrollCommand(dx, dy)` for scroll.

V2 coordinate commands (`moveMouse`, or `click`/`right_click` with coordinates)
require `expected_generation`, normally read from `GET /v2/geometry`. A missing
generation returns `400 geometry_generation_required`; a stale generation
returns `409 stale_geometry` with a typed outcome. V1 does not accept
`expected_generation`.

V2 `type`, `keyTap`, `click` and `right_click` optionally accept an
`expected_focus` token read from a `known` `GET /v2/focus` response. A stale
observation returns `stale_focus` (409 for a single command, or a failed batch
item with the suffix skipped) before dispatching the guarded native call; a
targeted click rechecks before its second native call and reports `partial` if
the move already ran. Guards are v2-only and are rejected on `moveMouse`,
`scroll` and v1 commands. A guarded command costs one extra work unit, or two
for a targeted `click`/`right_click`. They are optional: deployments that do not
need them keep the existing request shapes and costs. Check `GET /v2/capabilities`
for `focus_observation` and `focus_guard` before using them.

Batches move to `POST /v2/commands/batch`. They are authorized as a whole,
execute sequentially and stop on the first execution failure. A batch costs its
logical command costs (one unit per non-scroll command, one per scroll detent)
plus focus-guard units against rate admission.

### 4. Add request IDs for replay safety

`X-RBee-Request-ID` is optional but recommended. Reusing the same identifier
with the same principal and exact request returns the recorded outcome instead
of executing again. Reuse with a different request returns
`409 request_id_conflict`.

Records are bound to the originating lease and are never expired or evicted
while that lease is live. After release/failure they are retained for the
configured window. Capacity exhaustion rejects new unique identifiers rather
than dropping protection. A retry with a different lease is a conflict. After
clean closed-lease retention or restart the identifier can execute again; do not
reuse an identifier for a different logical operation, and never treat a missing
outcome as permission to repeat ambiguous work.

Audit logs deliberately omit caller-supplied request IDs in every format and
level, including conflict/rejection and outcome-read records, while retaining
the principal, action, effect, counts, replay flag and stable error classes.
Do not correlate work through log fields for request IDs; use
`GET /v2/requests/{request_id}` and typed v2 outcomes. Wire/API/SDK request-ID
semantics are unchanged.

### 5. Use geometry

`GET /v2/geometry` returns live display bounds and generation. It requires
`desktop.read`, not a lease. Use it before computing targeted coordinates.

### 6. Use focus observation and guards

`GET /v2/focus` returns the live display identity, geometry generation and
`focus_state` (`known`, `none` or `unknown`). It requires `desktop.read` and the
desktop grant, not a lease, rejects query strings and bodies, and consumes one
native work unit. For `known`, `focus_token` is a 64-character lowercase
hexadecimal observation precondition and `focused_window_bounds` is the focused
window's inner root-pixel rectangle (negative or partly offscreen values are
valid). `none` and `unknown` omit both fields. Raw window identifiers and titles
are never returned.

Copy `focus_token` into `expected_focus` on a v2 `type`, `keyTap`, `click` or
`right_click` only while that observation still applies. Focus tokens are
returned only to authorised focus clients and are never logged. The token
changes when the observed state, window, focused bounds or display generation
changes and is cleared on restart; it is not authentication and does not
validate that a pointer target belongs to the focused window or guarantee
delivery to a browser. Display loss faults the executor, and timeout or
cancellation keeps its typed unavailable/execution-timeout path.

### 7. Handle outcomes

`GET /v2/requests/{request_id}` returns `202 in_progress` while queued or
executing, then the terminal status/effect/completed prefix, stable error code
and the originating instance/lease/generation. It is scoped to the owning
principal. V2 execution responses carry the same typed outcome; inspect it
rather than assuming a 2xx response means successful input. Audit logs omit
the request identifier itself, so this route (or your own caller-side
correlation table) is the supported reconciliation path.

### 8. Optional metrics scrape and idle probe

Metrics are opt-in. To expose the fixed Prometheus 0.0.4 schema, add
`"observability": {"enable_metrics": true}` to configuration (or set
`RBEE_OBSERVABILITY_ENABLE_METRICS=true`) and provision a dedicated principal
with `metrics.read` and the configured desktop grant. Scrape with the active
security profile (bearer on `local_token`/`tls_token`, or a verified mapped
client certificate on `mtls`):

```http
GET /metrics
Authorization: Bearer <scraper token>
```

The route is bodyless/queryless `GET` only, does not need a lease, does not call
the native backend, charges no native work and creates no request outcome
record. It remains available while faulted or draining. It uses a small
separate scrape budget (2/s burst 2 per principal; 5/s burst 5 global; 2 scrape
handler slots) sharing pre-authentication admission and the TCP connection cap.
Payloads use the fixed schema documented in [metrics.md](metrics.md); metrics
are aggregates, not audit logs or delivery proof, and reset on restart.

Periodic idle probing is enabled by default at `desktop.probe_interval: "15s"`
and runs `backend.Info` only on the idle serial worker, skipping busy, release,
cleanup, drain, fault and invalid-lease states. Set `"probe_interval": "0s"` to
disable periodic probing only; the startup display probe remains mandatory.

## Go client migration

Current client:

```go
base, err := client.New(client.Config{
    BaseURL:     "http://127.0.0.1:3000",
    BearerToken: token,
})
lease, err := base.AcquireLease(ctx)
leased, err := base.WithLease(lease.LeaseID)
result, err := leased.ExecuteV2(ctx, api.Command{Action: api.ActionClick})
focus, err := base.Focus(ctx)
if focus.FocusToken != nil {
    guarded := api.Command{Action: api.ActionType, Value: "hello"}
    guarded.SetExpectedFocus(*focus.FocusToken)
    result, err = leased.ExecuteV2(ctx, guarded)
}
_, err = leased.ReleaseLease(ctx, lease.LeaseID)
```

The previous `Execute` and `ExecuteBatch` methods remain v1 helpers and require
`api.enable_v1=true`. They do not acquire leases automatically and reject
`expected_focus` locally. Neither helper automatically discovers or sets focus
guards.

## Legacy consumer migration

A legacy consumer that only knows v1 must, at minimum:

1. enable `api.enable_v1=true`;
2. authenticate with a configured profile;
3. acquire a lease through `/v2/sessions`;
4. send `X-RBee-Lease-ID` on every v1 command and batch;
5. handle `409 lease_*` responses and renew before expiry;
6. keep the management port private.

The unmodified CROWler client does none of these and receives
`409 lease_required` or `404 not_found` depending on v1 configuration. It falls
back to Selenium in its current code, but that is not a supported long-term
integration. Legacy clients do not need focus guards to remain compatible on v1;
`expected_focus` is v2-only and rejected on v1 with `400 invalid_request`.

## CROWler/VDI migration

The downstream checklist is:

- pin the RBee revision instead of cloning an unpinned branch;
- build with Go 1.26.12 and verified archives using the complete source tree
  (including `internal/`, `pkg/`, `cmd/`, `deploy/`, `docs/` and module files)
  or the pinned `deploy/build.sh`/container recipe;
- install both `rbee` and `rbee-deploy`, invoke RBee through the trusted
  per-display `rbee-deploy launch` guard under one process per isolated display,
  and use `rbee-deploy wait-ready` with explicit `-config`/`DISPLAY`/
  `XAUTHORITY`;
- provision separate per-VDI/per-role credentials in protected generations
  (lab script only for labs; platform secret manager for production) with
  restricted runtime mounts and client/CA material kept off the RBee runtime;
- start from the strict validated loopback examples in `deploy/configs/` and
  keep `server.allow_remote:false`, `api.enable_v1:false`, explicit desktop ID
  and metrics opt-in; remote activation remains refused and is a separate
  future approval;
- use an owned authenticated X11 display with owner-only socket/Xauthority and
  no host X mount/display, `xhost +`, `-ac` or TCP X11; isolate browser and RBee
  identities where feasible and enforce VDI/namespace network separation from
  browser traffic to management loopback (including IPv6/aliases);
- acquire leases and send request IDs from the Engine, not browser page context;
- remove browser-originated XHR to the management port;
- keep the management port private; no published ports, proxies/tunnels or
  host networking;
- use the Supervisor example/equivalents with `autostart=false`,
  `autorestart=false`, `startretries=0`, restricted local control, bounded logs
  and stop budget covering drain/cleanup; `RUNNING` is not readiness;
- reset/recreate the display/VDI/Xauthority after any fault, signalled exit,
  non-quiescent shutdown or kill; lock availability is not reset confirmation;
- size capacity/metrics from [../deploy/README.md](../deploy/README.md), use a
  dedicated `metrics.read` scraper with bounded backoff, and treat metrics/logs
  as monitoring/diagnostics rather than audit/delivery proof;
- run sequential token/mTLS rotation and rollback drills with known-safe
  material only, revoking old credentials and never overlapping processes;
- run CROWler integration tests against the pinned RBee before claiming
  compatibility, keeping D07/D08 deployment/browser/native-arm64 work separate.

CROWler was not modified by this repository. Its current fallback paths remain in
place.

## Rollback

To return to the previous RBee revision, use the same sequential
maintenance-window rules as [../deploy/README.md](../deploy/README.md), not an
overlapping same-display start or credential rollback that resurrects revoked
material:

1. freeze scheduling, reconcile accepted request IDs while the original process
   is available, release the lease safely and stop with bounded `SIGTERM`,
   requiring confirmed exit 0; if abnormal or unconfirmed, quarantine and reset
   the display/Xauthority before continuing;
2. verify the old process is actually gone, select the known-safe pinned
   binary/config generation and compatible non-revoked credentials atomically,
   preserving the protected per-display lock; stage fresh material if the old
   credential was compromised or revoked (or remain unavailable);
3. start one replacement through the trusted launcher/Supervisor and wait with
   a bounded readiness helper verified for TLS/mTLS;
4. verify authenticated capabilities/fresh instance/lease and a non-input
   readiness check before resuming automation; do not use legacy v1
   unauthenticated mode, weakened TLS, public bind or automatic replay as a
   rollback path.

Leases, outcomes, focus tokens and metric counters/histograms are process-local,
so a rollback or restart also clears them. Do not reuse request IDs or focus
tokens across incompatible deployments expecting the old outcome or observation
to survive. Reset or recreate any scraper state that assumes per-process metric
counters; metrics are aggregates and reset on every restart.
