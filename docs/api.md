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
It also reports the supported action names, for wheel scrolling the
`scroll_unit: "wheel_detent"` unit and effective `max_scroll_magnitude`, and
the optional `focus_observation` and `focus_guard` feature flags. Older clients
can ignore those fields; an older server that does not advertise scroll or
focus remains usable for the historical actions. `focus_guard` is never
advertised without `focus_observation`.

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
serial worker. A move failure prevents the click. If the lease, context,
geometry or guarded focus changes after the move but before the click, the click
is not dispatched and the outcome reports the known partial effect.

### Focus guards

`type`, `keyTap`, `click` and `right_click` accept an optional `expected_focus`
token copied from a `known` response to `GET /v2/focus`:

```json
{"action":"click","x":640,"y":480,"expected_generation":2,"expected_focus":"6f1c...64 lowercase hex characters"}
```

The token is exactly 64 lowercase hexadecimal characters. Before dispatching a
guarded command, the serial worker observes live focus and compares it with the
expected token. A targeted `click` or `right_click` checks before the move and
again before the click. A mismatch fails with `stale_focus` in the per-command
result and typed outcome: a single command returns `409 stale_focus`; an accepted
batch keeps HTTP 200, marks the guarded item `failed`, skips the suffix and
reports `stale_focus` in the overall outcome. A failure before any input reports
effect `not_started`; a failure after an earlier dispatch reports `partial`.
There is no automatic retry or fallback.

A token is a process-local observation precondition, not authentication or a
permanent window identity. Focus tokens are returned only to authorised
`desktop.read` focus clients and are never logged. Unchanged observations keep
the same token; any observed state, window, focused bounds or display-generation
change invalidates older tokens. A token from another process, a restarted
instance, or a stale observation is rejected. Focus guards verify the observed
focused window/token; they do not validate that a pointer target belongs to the
focused window and do not guarantee that an application or browser receives or
acts on input. `expected_focus` is v2-only: `moveMouse`, `scroll`, all v1
commands and deployments whose backend does not advertise `focus_guard` reject
it with `400 invalid_request`. Display loss, timeout and cancellation retain
their `unavailable`/`execution_timeout` paths.

A guarded command adds guard work units to its logical cost: one for a
single-step command and two for a targeted `click` or `right_click` (checked
before the move and before the click). A batch sums its logical and guard costs.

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
unit per non-scroll command, one unit per scroll detent and the guard units
described above. Example: `click` + `scroll(0,3)` + `click` costs 5 units, and a
guarded `type` adds one unit. Batch `total`, `completed` and `failed_index`
remain logical command counts, not detent counts.

A v2 batch is accepted as a whole, so a command that fails after admission does
not change the HTTP status. A stale generation fails that command with
`stale_geometry`, and a stale focus guard with `stale_focus`, in the per-command
result and in the overall typed outcome; later commands are reported as
`skipped`. A single v2 stale-geometry or stale-focus command returns `409` with
the same typed outcome. Clients must inspect the per-command code and the
overall outcome rather than assuming HTTP 200 means every command ran.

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

## Live focus observation

```http
GET /v2/focus
Authorization: Bearer <token>
```

`GET /v2/focus` requires `desktop.read` and a grant for the configured desktop.
It is read-only, does not require a lease, consumes one native work unit and
runs on the same serial worker, queue and command concurrency budget as geometry
and input. The method must be `GET`; a query string or request body receives
`400 invalid_request`, and other methods receive `405 method_not_allowed` with
`Allow: GET`.

```json
{
  "desktop_id": "vdi-1",
  "instance_id": "9a3e...",
  "display_bounds": {"x":0,"y":0,"width":800,"height":600},
  "geometry_generation": 2,
  "focus_state": "known",
  "focus_token": "6f1c...64 lowercase hex characters",
  "focused_window_bounds": {"x":-10,"y":20,"width":300,"height":200}
}
```

`focus_state` is one of:

- `known`: X11 input focus is a viewable Input/Output window on the observed
  root. `focus_token` and `focused_window_bounds` are present; bounds are the
  window's inner content rectangle in root pixels and may be negative or extend
  outside the display.
- `none`: X11 input focus is `None`. `focus_token` and `focused_window_bounds`
  are omitted.
- `unknown`: focus is `PointerRoot`, the root window itself, an unviewable or
  non-client window, or a window that changed during observation.
  `focus_token` and `focused_window_bounds` are omitted.

Raw window identifiers, titles, URLs, selection and window enumeration are never
returned. A display, transport or root-geometry failure faults the executor and
returns `503 unavailable`; a timed-out or cancelled read returns `504
execution_timeout`. A target-window race is a healthy `unknown`, not a fault.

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
  click was prevented by a failed focus, geometry, lease or context recheck, or
  when some wheel detents were dispatched but the scroll command did not
  complete; it still preserves the exact dispatched prefix and never counts a
  partial scroll as a completed logical command.

When an error envelope carries a typed outcome, its `error.code` equals the
outcome `error_code`, and the HTTP status follows the outcome: `504` for
`execution_timeout`, `503` for `unavailable` or cancellation, `409` for
`stale_geometry`, `stale_focus` or `lease_expired`, `400` for `invalid_request`
and `500` for the remaining internal failures.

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
- Focus guards are v2-only, and only `type`, `keyTap`, `click` and `right_click`
  accept `expected_focus`. V1 rejects the field with `400 invalid_request`;
  `moveMouse`, `scroll` and unsupported backends reject it as well.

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
| 409 | `stale_focus` | Caller's expected focus observation is stale |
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

`pkg/client` implements the v2 lease, command, batch, geometry, focus,
capability and outcome contracts. The v1 helpers remain available for deployments
that set `api.enable_v1=true`.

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
focus, err := leased.Focus(ctx)
if focus.FocusToken != nil {
	guarded := api.Command{Action: api.ActionType, Value: "hello"}
	guarded.SetExpectedFocus(*focus.FocusToken)
	result, err = leased.ExecuteV2(ctx, guarded)
}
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
  responses must match the bound lease identity; geometry, focus and capability
  responses must match the bound instance and desktop, and renew, status and
  release responses for the bound lease must match its desktop, instance and
  generation. This detects a restarted process or a different desktop. `Outcome`
  is intentionally principal-wide:
  it validates the record's own identity and request ID but does not require
  the record to belong to the client's current lease, so a principal can
  reconcile a record from an earlier lease. `WithLease` remains the lighter
  backward-compatible binding.
- `ExecuteV2` and `ExecuteBatchV2` use the primary v2 routes and require a
  bound lease. Coordinate commands require
  `SetExpectedGeneration(geometry.GeometryGeneration)`; `moveMouse` also
  requires explicit coordinates through `SetTarget` or `NewMoveCommand`.
  Guarded v2 commands attach a token with `SetExpectedFocus` or the public
  `ExpectedFocus` field. The `...WithRequestID` variants validate and send
  `X-RBee-Request-ID`. `Outcome` reads the authoritative recorded result and
  validates identity, counts, effect, status and error codes, including
  `stale_focus`.
- `Focus` reads one live observation and validates its identity, display and
  window bounds, state, optional token shape and bound desktop/instance. It does
  not require or consume a lease. `Capabilities` reports `focus_observation` and
  `focus_guard`; a response that advertises `focus_guard` without
  `focus_observation` is rejected as a protocol error. Servers that omit both
  fields remain usable for non-focus operations.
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
  the enabled API versions and feature flags. `Geometry`, `Focus` and
  `Capabilities` require a non-empty instance/desktop identity; geometry and
  focus also require a positive generation and valid bounds, and capabilities
  must advertise v2. A descriptor-bound client checks them against its bound
  identity.
- `Execute`, `ExecuteBatch`, `ExecuteWithRequestID` and
  `ExecuteBatchWithRequestID` remain the v1 helpers and require
  `api.enable_v1=true` on the server.
- Plaintext HTTP is accepted only on loopback, with or without a token.
  Supplying a custom `HTTPClient`/RoundTripper is a trusted infrastructure
  boundary that can bypass the internal transport's proxy, redirect and TLS
  assurances; management callers must use the secure default or an
  independently verified equivalent. Credentials are never attached to proxy or
  redirect targets.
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

## Metrics endpoint (optional)

When `observability.enable_metrics=true` (default `false`), the management
listener also registers:

```http
GET /metrics
Authorization: Bearer <token>
```

`GET /metrics` requires the active security profile (`local_token`,
`tls_token` or `mtls`) and an explicit `metrics.read` scope plus the configured
desktop grant. `desktop.read` alone is not sufficient. On `mtls`, present a
verified mapped client certificate; bearer fallback does not apply. The route
does not require a lease and never acquires or modifies one, calls the native
desktop, charges native work or creates a request outcome record. It remains
available while the executor is faulted or draining.

The method must be `GET`; other methods return `405 method_not_allowed` with
`Allow: GET`. A query string, `ForceQuery` empty query or any request body
returns `400 invalid_request`. A successful response uses
`Content-Type: text/plain; version=0.0.4; charset=utf-8` and a fixed,
bounded Prometheus text exposition schema (51 families, 1,220 series, 1,322
lines; about 97 KiB typical and 120,339 bytes worst-case fixed-schema width;
rendering rejects payloads over 256 KiB). Failures use the normal JSON error
envelope. When metrics are disabled, `/metrics` returns `404 not_found`.

The endpoint shares pre-authentication admission and the raw TCP connection
cap. It has its own small scrape budget (2 scrapes/s, burst 2 per principal;
5 scrapes/s, burst 5 global), a separate 2-slot scrape concurrency budget and
does not consume native-work or control budgets. Scrape rate exhaustion returns
`429 rate_limited`. The fixed families, labels, histogram buckets and accounting
points are listed in [metrics.md](metrics.md). Metrics are process-local
aggregates, not audit logs or proof that an application received input; they
reset on restart.

## Health probes

`GET` and `HEAD` are accepted on `/healthz` and `/readyz`. Successful probes
return an empty body. `readyz` returns 503 while the service is not ready.
These probes are intentionally unauthenticated liveness/readiness endpoints on
the private management listener; they expose no privileged output and never
call the native desktop.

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
downstream design. Focus observation and guards are additive v2 features: an
older client that does not call `GET /v2/focus` or send `expected_focus` keeps
its existing command behaviour and cost.
