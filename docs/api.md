# RBee command API

The management surface exposes desktop lease management, live geometry,
idempotent command and batch submission, authoritative outcome lookup, a
capability document and two public health probes. API v2 is the primary command
surface. The legacy v1 routes are registered only when `api.enable_v1=true`.
The management routes are protected by the configured security profile.

## Desktop leases

Every command executes under one exclusive desktop lease. A principal acquires
a lease with `POST /v2/sessions` and proves ownership on each command with the
`X-RBee-Lease-ID` header. Acquisition requires the `lease.manage` scope and a
grant for the configured `desktop.id`.

```http
POST /v2/sessions
Authorization: Bearer <token>
Content-Type: application/json

{}
```

A successful acquisition returns `201 Created`:

```json
{
  "lease_id": "f1c2...",
  "desktop_id": "vdi-1",
  "instance_id": "9a3e...",
  "generation": 1,
  "state": "leased",
  "expires_at": "2026-12-11T15:04:05Z"
}
```

| Method | Path | Scope | Meaning |
|---|---|---|---|
| `POST` | `/v2/sessions` | `lease.manage` | Acquire the desktop when no lease is active |
| `GET` | `/v2/sessions/{lease_id}` | `lease.manage` | Read an active or recently released lease |
| `PUT` | `/v2/sessions/{lease_id}/lease` | `lease.manage` | Extend the expiry by `execution.lease_duration` |
| `DELETE` | `/v2/sessions/{lease_id}` | `lease.manage` | Release after native quiescence and cleanup |
| `GET` | `/v2/capabilities` | `desktop.read` | Read the instance, desktop, enabled API versions and supported features |
| `GET` | `/v2/geometry` | `desktop.read` | Read the live display geometry and generation |

Lease management request bodies must be `{}` with the same JSON media-type rules
as commands. Only the owning principal can read, renew or release a lease;
another principal receives `404 not_found`. The lease ID is a random 256-bit
value and is not accepted from a path or body other than the documented route.

Acquisition fails with `409 lease_conflict` while another lease exists. Release
marks the lease `releasing`, cancels queued work, waits for the active native
call to finish and runs desktop cleanup. The lease becomes `released` only after
cleanup succeeds; until then no new principal can acquire the desktop. A
release that cannot confirm quiescence or cleanup returns `503 unavailable`,
faults the executor and requires supervised recovery. Releasing an already
released lease is idempotent; a failed lease remains `failed` and is reported
as unconfirmed.

Lease expiry uses the same cleanup path. Renewal must happen before
`expires_at`; otherwise the lease is rejected with `409 lease_expired`.

## Request IDs and outcomes

A command or batch may carry an idempotency key in `X-RBee-Request-ID`. The
identifier is 1-128 ASCII characters, must start with a letter or digit, and may
contain letters, digits, `.`, `_`, `-` and `:`. Invalid identifiers receive
`400 invalid_request_id` before native execution.

When a valid identifier is supplied:

- the same principal may resubmit the same identifier with the same request
  shape and receive the recorded outcome without a second native execution;
- a duplicate that arrives while the original is queued or executing waits for
  that original result instead of starting another job;
- reusing the identifier with different commands, a different command order, a
  different request kind or a different originating lease receives
  `409 request_id_conflict`;
- the acceptance is detached from the client connection, so a lost response
  does not abort an accepted idempotent job;
- records belonging to the live lease are never expired or evicted, even after
  the retention time or under capacity pressure;
- terminal records of a closed lease remain available for
  `execution.outcome_retention`, measured from release/failure or terminal
  completion, whichever is later;
- `execution.outcome_capacity` is a hard bound: if no closed-lease record has
  expired, a new identifier is rejected with `503 unavailable` before any
  side effect. Protected records are never silently evicted.

A closed-lease record past retention may be forgotten; after that, or after a
restart, the identifier can execute again under a fresh lease. The SDK and
engine must never treat a missing outcome as permission to repeat ambiguous
work. The registry is process-local and there is no cross-restart exactly-once
guarantee.

`GET /v2/requests/{request_id}` returns the authoritative outcome. It requires
`desktop.read` and only exposes outcomes owned by the authenticated principal.
An accepted request that is still queued or executing returns `202 Accepted`
with `status` `in_progress` and `Retry-After: 1`. A terminal result returns:

```json
{
  "request_id": "request-123",
  "status": "completed",
  "effect": "dispatched",
  "completed": 1,
  "total": 1,
  "failed_index": -1,
  "instance_id": "9a3e...",
  "lease_id": "f1c2...",
  "lease_generation": 1
}
```

`status` is one of `completed`, `failed`, `timeout`, `cancelled` or
`unavailable`. `effect` is `dispatched`, `not_started`, `partial` or `unknown`.
The counts preserve a known completed prefix. A non-completed terminal record
also carries a stable `error_code`. Identity fields bind the outcome to the
process instance, lease and generation that produced it. Unknown or expired
identifiers return `404 not_found`; a missing outcome is not evidence that no
side effect occurred.

## API versions

| Version | Command routes | Availability |
|---|---|---|
| v2 | `POST /v2/commands`, `POST /v2/commands/batch` | always registered |
| v1 | `POST /v1/rb`, `POST /v1/rb/batch` | only when `api.enable_v1=true` |

Both versions require a lease and accept an optional `X-RBee-Request-ID`. Both
enforce the same authentication, body-size, concurrency and authorization
policy. V2 returns typed execution outcomes; v1 keeps its historical response
shapes. When v1 is disabled, `/v1/rb` and `/v1/rb/batch` return `404 not_found`.
`GET /v2/capabilities` reports the registered versions in `api_versions`.
It also reports the supported action names and, for wheel scrolling, the
`scroll_unit: "wheel_detent"` unit and the effective `max_scroll_magnitude`.
Older clients can ignore those fields; an older server that does not advertise
scroll remains usable for the five historical actions.

## v2 commands

```http
POST /v2/commands
Authorization: Bearer <token>
X-RBee-Lease-ID: <lease_id>
X-RBee-Request-ID: <optional idempotency key>
Content-Type: application/json

{"action":"click","x":640,"y":480,"expected_generation":2}
```

The v2 command schema is the v1 schema plus targeted clicks, wheel scrolling and
an explicit display-generation guard:

| Action | Target behaviour |
|---|---|
| `moveMouse` | Requires explicit `x`, `y` and `expected_generation`; moves the pointer. A v2 move without both coordinates is rejected even though `0,0` is valid when present. |
| `click` | Both `x` and `y` move and click; `expected_generation` is required. Neither coordinate clicks at the current pointer without a generation |
| `right_click` | Same target rules as `click`, using the right button |
| `scroll` | Requires explicit signed `dx` and `dy` wheel detents; acts at the current pointer and rejects coordinates, `value` and `expected_generation` |
| `type` | Sends `value` to the current focus; coordinates and generation are rejected |
| `keyTap` | Presses the allow-listed key in `value`; coordinates and generation are rejected |

`expected_generation` must be the `geometry_generation` observed from
`GET /v2/geometry`. The executor reads live geometry through the serial worker
immediately before the move and again before a targeted click. A mismatch
returns `409 stale_geometry`; a missing generation returns
`400 geometry_generation_required`. Coordinate bounds are checked against the
live display before input. External resize/focus changes between OS operations
cannot be perfectly eliminated; do not convert browser viewport coordinates with
guessed offsets.

A targeted click is one command: the move and click execute contiguously on the
serial worker. A move failure prevents the click. If the lease, context or
geometry changes after the move but before the click, the click is not
dispatched and the outcome reports the known partial effect.

### Scroll

```json
{"action":"scroll","dx":0,"dy":3}
```

`dx` and `dy` are signed discrete wheel detents. Positive `dx` scrolls right and
negative `dx` left; positive `dy` scrolls down and negative `dy` up. Both fields
are required explicitly, including an explicit zero on one axis. `abs(dx)+abs(dy)`
must be between 1 and `execution.max_scroll_magnitude` (hard ceiling 10000).
Scroll acts at the current pointer, does not move the pointer and does not
change focus. The worker dispatches horizontal detents first and then vertical
detents. A scroll command costs one native work unit per detent, not one unit
per command. Scroll is v2-only; v1 rejects `scroll` and scroll fields.

A successful native wheel dispatch does not prove that the focused application
handled it. A cancellation or lease loss between detents stops further input and
reports the known dispatched prefix; a failed scroll is not counted as a
completed logical command.

CSV batch example: each coordinate-dependent command needs its own generation:

```json
{"commands":[
  {"action":"moveMouse","x":640,"y":480,"expected_generation":2},
  {"action":"click"}
]}
```

V1 keeps its historical batch error shape. A v1 batch timeout, cancellation or
unavailable result returns the plain error envelope and never carries the v2
typed `outcome`.

The v2 batch route is:

```http
POST /v2/commands/batch
Authorization: Bearer <token>
X-RBee-Lease-ID: <lease_id>
X-RBee-Request-ID: <optional idempotency key>
Content-Type: application/json

{"commands":[
  {"action":"moveMouse","x":640,"y":480,"expected_generation":2},
  {"action":"click"}
]}
```

Batch length, whole-batch authorization, sequential execution, stop-on-failure
and result ordering follow the v1 batch contract. The batch is charged against
the per-principal and global rate budgets as the sum of its logical costs: one
unit per non-scroll command and one unit per scroll detent. Example:
`click` + `scroll(0,3)` + `click` costs 5 units. Batch `total`, `completed` and
`failed_index` remain logical command counts, not detent counts.

A v2 batch is accepted as a whole, so a command that fails after admission does
not change the HTTP status. A stale generation fails that command with
`stale_geometry` in its per-command result and in the overall typed outcome;
later commands are reported as `skipped`. A single v2 stale-geometry command
returns `409 stale_geometry` with the same typed outcome. Clients must inspect
the per-command code and the overall outcome rather than assuming HTTP 200 means
every command ran.

## Live geometry

```http
GET /v2/geometry
Authorization: Bearer <token>
```

`GET /v2/geometry` requires `desktop.read` and a grant for the configured
desktop. It reads the live display through the serial executor rather than
returning a cached startup value:

```json
{
  "desktop_id": "vdi-1",
  "instance_id": "9a3e...",
  "display_bounds": {"x":0,"y":0,"width":800,"height":600},
  "geometry_generation": 2
}
```

The generation increases when the detected screen size changes. A geometry
read never requires a lease and cannot overlap a command, probe or cleanup. A
display-unavailable result faults the executor and makes `/readyz` return 503.

## V2 typed outcomes

A v2 success response includes a typed `outcome` in addition to `status`:

```json
{
  "status": "ok",
  "outcome": {
    "status": "completed",
    "effect": "dispatched",
    "completed": 1,
    "total": 1,
    "failed_index": -1,
    "request_id": "request-123",
    "instance_id": "9a3e...",
    "lease_id": "f1c2...",
    "lease_generation": 1
  }
}
```

When an accepted v2 execution fails after admission, the error envelope carries
the same `outcome` and a stable `error.code`; transport-level or pre-admission
rejections do not carry an outcome. A v2 batch response carries an overall
`outcome` together with per-command results. A 2xx status alone is not proof of
execution success; clients must inspect the typed outcome.

`status` is `completed`, `failed`, `timeout`, `cancelled` or `unavailable`;
`effect` is `dispatched`, `not_started`, `partial` or `unknown`. A non-completed
outcome carries `error_code`. Identity fields make a missing or stale outcome
detectable; they do not turn a missing outcome into proof of no side effect.

Index and count rules:

- a completed outcome has `total > 0`, `completed == total`,
  `failed_index == -1`, effect `dispatched` and no error code;
- a `not_started` outcome has `completed == 0`;
- a normal worker failure, cancellation after a known prefix or timeout reports
  `failed_index == completed`, the index of the command that did not complete;
- a fenced or stuck native call reports `failed_index == -1` with effect
  `unknown`, because the failing step cannot be attributed safely;
- `partial` may have `completed == 0` when a targeted move succeeded but the
  click was prevented, or when some wheel detents were dispatched but the
  scroll command did not complete; it still preserves the exact dispatched
  prefix and never counts a partial scroll as a completed logical command.

When an error envelope carries a typed outcome, its `error.code` equals the
outcome `error_code`, and the HTTP status follows the outcome: `504` for
`execution_timeout`, `503` for `unavailable` or cancellation, `409` for
`stale_geometry` or `lease_expired`, `400` for `invalid_request` and `500` for
the remaining internal failures.

## v1 command request (opt-in)

```http
POST /v1/rb
Authorization: Bearer <token>
X-RBee-Lease-ID: <lease_id>
X-RBee-Request-ID: <optional idempotency key>
Content-Type: application/json
```

`Authorization` is required for `local_token` and `tls_token`. The `mtls`
profile uses the verified client certificate instead. The lease header is
required for every command and batch; the authenticated principal must own the
lease. The request must carry `Content-Type: application/json` with no charset
or a UTF-8 charset; anything else receives 415 `unsupported_media_type`.

`/v1/rb` and `/v1/rb/batch` are only registered when `api.enable_v1=true`. V1
retains its original click contract: `x` and `y` are ignored by `click` and
`right_click`, so the pointer does not move. Use the v2 targeted click when the
coordinates must be applied.

```json
{
  "action": "moveMouse",
  "x": 640,
  "y": 480
}
```

| Field | Type | Meaning |
|---|---|---|
| `action` | string | Command name; required |
| `value` | string | Text for `type`, key name for `keyTap` |
| `x`, `y` | integer | Pointer coordinates for mouse commands |

Supported actions and their required scopes:

| Action | Scope | Notes |
|---|---|---|
| `moveMouse` | `input.mouse` | Uses `x` and `y` |
| `click` | `input.mouse` | Acts at the current pointer position |
| `right_click` | `input.mouse` | Acts at the current pointer position |
| `type` | `input.keyboard` | Types `value` |
| `keyTap` | `input.keyboard` | Presses the key named by `value` |

The configured `desktop.id` must also be granted to the authenticated
principal.

### Strictness

- Field names are matched case-insensitively, so `Action`, `X` and `Y` remain
  accepted for compatibility with the original client.
- Action values are case-sensitive.
- Unknown fields, duplicate fields (including case variants), more than one
  JSON value and trailing non-whitespace data are rejected.
- The complete request body is bounded by `server.max_body_bytes`.
- Explicit `null` values, invalid UTF-8 and unpaired surrogate escapes are
  rejected.
- `moveMouse` coordinates must fit native signed 32-bit integers and the current
  display rectangle.
- `type` text is limited by `execution.max_text_bytes`. This Linux X11 build
  accepts printable ASCII only; unsupported characters are rejected before any
  native input.
- `keyTap` accepts a conservative key allow-list (letters, digits, F1-F12,
  Enter/Return, Tab, Escape, Space, Backspace, Delete, arrows, Home, End,
  PageUp and PageDown). Modifiers and chords are not accepted.
- The lease header is required. Missing, malformed, expired or foreign lease
  identifiers receive `409 lease_required` or `409 lease_expired` before any
  native input.
- Scroll fields are v2-only. V1 rejects the `scroll` action with
  `400 invalid_action`; explicit scroll fields on any v1 command are rejected
  as `400 invalid_request`. Scroll fields on non-scroll v2 actions are also
  rejected.

## Success response

```http
HTTP/1.1 200 OK
Content-Type: application/json

{"status":"ok"}
```

## Error response

Every failed command request returns a JSON body:

```json
{"error":{"code":"invalid_action","message":"unknown action"}}
```

`code` is stable and intended for clients. `message` is informational and may
change.

| HTTP status | Code | Meaning |
|---:|---|---|
| 400 | `invalid_request` | Malformed, duplicated or trailing JSON |
| 400 | `invalid_action` | Unknown or missing action |
| 400 | `invalid_request_id` | Malformed request identifier |
| 401 | `unauthorized` | Missing or invalid credentials |
| 403 | `forbidden` | Desktop or scope not granted |
| 404 | `not_found` | Unknown path or unknown/expired request identifier |
| 405 | `method_not_allowed` | Unsupported method; `Allow` names the method |
| 409 | `lease_required` | Missing, malformed or foreign lease |
| 409 | `lease_conflict` | Another lease already owns the desktop |
| 409 | `lease_expired` | The lease is no longer valid |
| 409 | `request_id_conflict` | Identifier reused for a different request or lease |
| 409 | `stale_geometry` | Caller's expected display generation is stale |
| 400 | `geometry_generation_required` | Coordinate command omitted expected generation |
| 413 | `request_too_large` | Body exceeds the configured limit |
| 415 | `unsupported_media_type` | Missing or non-JSON content type |
| 429 | `rate_limited` | Admission or rate limit exceeded |
| 500 | `internal_error` | Command execution failed |
| 503 | `unavailable` | Queue full, desktop unavailable or shutting down |
| 504 | `execution_timeout` | The whole-job deadline expired |

`503` responses caused by the queue or handler concurrency limit include
`Retry-After: 1`.
Authentication failures also include `WWW-Authenticate: Bearer` on the token
profiles.

## v1 batch request (opt-in)

```http
POST /v1/rb/batch
Authorization: Bearer <token>
X-RBee-Lease-ID: <lease_id>
X-RBee-Request-ID: <optional idempotency key>
Content-Type: application/json

{"commands":[
  {"action":"moveMouse","x":640,"y":480,"expected_generation":2},
  {"action":"click"}
]}
```

The batch object must contain exactly one `commands` array, bounded by
`execution.max_batch_commands`. Each command follows the same strict schema, and
the complete body is bounded by `server.max_body_bytes`. The same lease header
and ownership rules apply: the whole batch is admitted under one lease.

Validation and authorization cover the whole batch before any command runs. If
one command is malformed or names an unknown action, or if the principal lacks
the desktop grant or a required scope for any constituent command, the request
is rejected with the normal error envelope and no command executes.

The batch consumes one queue slot and one absolute execution budget that starts
at request handling. Once admitted, its commands execute contiguously; another
request cannot interleave between batch steps. A deadline before execution
returns 504 `execution_timeout`; a deadline after native input has begun does not
prove that no side effect occurred.

Accepted batches execute sequentially. A successful batch returns:

```json
{"status":"ok","results":[
  {"index":0,"status":"ok"},
  {"index":1,"status":"ok"}
]}
```

If a command fails during execution, it is reported with an `internal_error`
detail, remaining commands are marked `skipped`, and the overall status is
`failed`. The HTTP status remains 200 because the batch was accepted and
processed:

```json
{"status":"failed","results":[
  {"index":0,"status":"failed","error":{"code":"internal_error","message":"internal error"}},
  {"index":1,"status":"skipped"}
]}
```

Batch execution is not transactional; a later failure does not undo commands
that already ran. Clients must treat the per-command results as authoritative.

## Go client

`pkg/client` implements the v2 lease, command, batch, geometry, capability and
outcome contracts. The v1 helpers remain available for deployments that set
`api.enable_v1=true`.

```go
base, err := client.New(client.Config{
	BaseURL:     "http://127.0.0.1:3000",
	BearerToken: token,
})
lease, err := base.AcquireLease(ctx)
leased, err := base.WithLease(lease.LeaseID)

result, err := leased.ExecuteV2(ctx, api.Command{Action: api.ActionClick})
geometry, err := leased.Geometry(ctx)
move := api.NewMoveCommand(640, 480, geometry.GeometryGeneration)
batch, err := leased.ExecuteBatchV2(ctx, []api.Command{
	move,
	{Action: api.ActionClick},
})
_, err = leased.ReleaseLease(ctx, lease.LeaseID)
```

A v2 `moveMouse` must be built with `SetTarget` or `NewMoveCommand`;
a bare `api.Command{Action: api.ActionMoveMouse}` is rejected because the
coordinates are not present. A targeted v2 click is built explicitly:

```go
command := api.Command{Action: api.ActionClick}
command.SetTarget(640, 480)
command.SetExpectedGeneration(geometry.GeometryGeneration)
result, err := leased.ExecuteV2(ctx, command)
```

For TLS or mTLS, build a transport configuration and pass it to the client:

```go
tlsConfig, err := client.NewTLSConfig("ca.pem", "client.crt", "client.key")
c, err := client.New(client.Config{
	BaseURL:   "https://rbee.example:3000",
	TLSConfig: tlsConfig,
})
```

Client properties:

- `AcquireLease`, `RenewLease`, `ReleaseLease` and `LeaseStatus` manage the
  exclusive desktop lease. The acquired descriptor includes the lease ID,
  desktop, instance, generation, state and expiry.
- `WithLease` returns a copy of the client bound to the lease; the original is
  unchanged and remains safe for concurrent use across sessions.
- `NewScrollCommand(dx, dy)` builds a v2 wheel-detent command with explicit
  deltas. `ExecuteV2` and `ExecuteBatchV2` accept it directly; the legacy v1
  helpers reject it locally. Use `Capabilities` to discover the deployment's
  `max_scroll_magnitude` before choosing a magnitude.
- `WithLeaseBinding` accepts the full lease descriptor and additionally records
  the desktop, process instance and lease generation. Command and batch
  responses must match the bound lease identity; geometry and capability
  responses must match the bound instance and desktop. This detects a restarted
  process or a different desktop. `Outcome` is intentionally principal-wide:
  it validates the record's own identity and request ID but does not require
  the record to belong to the client's current lease, so a principal can
  reconcile a record from an earlier lease. `WithLease` remains the lighter
  backward-compatible binding.
- `ExecuteV2` and `ExecuteBatchV2` use the primary v2 routes and require a
  bound lease. Coordinate commands require
  `SetExpectedGeneration(geometry.GeometryGeneration)`; `moveMouse` also
  requires explicit coordinates through `SetTarget` or `NewMoveCommand`. The
  `...WithRequestID` variants validate and send `X-RBee-Request-ID`. `Outcome`
  reads the authoritative recorded result and validates identity, counts,
  effect, status and error codes.
- Typed outcomes are bound to the client's lease and to the submitted command
  count. A completed outcome must report `completed == total`, effect
  `dispatched` and `failed_index == -1`; a non-completed outcome must report the
  stable error code, a consistent failed index and an effect other than
  `dispatched`.
  Batch per-command results are cross-checked against the typed outcome before
  they are returned; the failed command's stable code must equal the outcome
  `error_code`. Error envelopes are also checked for code/outcome agreement and
  the documented HTTP status mapping. A response with no submitted request ID
  must not invent one.
- `Geometry` reads live display bounds and generation. `Capabilities` reports
  the enabled API versions and feature flags. Both require a non-empty
  instance/desktop identity; geometry also requires a positive generation and
  valid bounds, and capabilities must advertise v2. A descriptor-bound client
  checks them against its bound identity.
- `Execute`, `ExecuteBatch`, `ExecuteWithRequestID` and
  `ExecuteBatchWithRequestID` remain the v1 helpers and require
  `api.enable_v1=true` on the server.
- Plaintext HTTP is accepted only on loopback, with or without a token.
- Redirects are disabled even when a caller supplies an HTTP client; the
  caller's client value is copied and not mutated.
- Internally constructed transports do not use environment HTTP proxies.
- `TLSConfig.InsecureSkipVerify` is rejected.
- The default request timeout is 20 seconds, leaving response headroom beyond
  the default 10-second command timeout and 15-second lease-release budget.
  Callers with custom server budgets must set a suitable timeout.
- `*client.APIError` exposes the HTTP status, stable error code, message and
  `Retry-After` delay when present.
- `client.ErrProtocol` marks a response that violates this contract.
- `ExecuteBatchV2` validates batch result ordering: an `ok` prefix, at most one
  failed command with a stable error code, then only skipped commands. It
  returns the per-command outcomes with a nil error for an accepted batch,
  including a batch whose overall status is `failed`.
- Responses are capped at 1 MiB.
- `NewTLSConfig` sets TLS 1.2 as the minimum, uses system roots when no CA file
  is given, and loads a client certificate/key pair for mTLS when both are
  provided.

## Health probes

`GET` and `HEAD` are accepted on `/healthz` and `/readyz`. Successful probes
return an empty body. `readyz` returns 503 while the service is not ready.

## Compatibility

The original CROWler client sends upper-case `Action`, `X`, `Y` and `Value`
fields and treats any 2xx response as success. That field casing remains
accepted, but the unmodified client does not acquire or send a lease or a
request identifier. Its commands now receive `409 lease_required` and remain
eligible for the existing Selenium fallback. CROWler must acquire a lease, send
`X-RBee-Lease-ID` and use a deployment with `api.enable_v1=true` before RBee
compatibility can be claimed; it still has no replay protection until it also
sends `X-RBee-Request-ID`. The historical CROWler scroll selector/value is not
a wheel-detent command and still receives `invalid_action`; v2 scroll is
detent-based and v2-only. CROWler DOM/pixel scroll conversion remains a separate
downstream design.
