# RBee command API

The management surface exposes a single-command route, a batch route and two
public health probes. The command routes are protected by the configured
security profile.

## Command request

```http
POST /v1/rb
Authorization: Bearer <token>
Content-Type: application/json
```

`Authorization` is required for `local_token` and `tls_token`. The `mtls`
profile uses the verified client certificate instead. The request must carry
`Content-Type: application/json` with no charset or a UTF-8 charset; anything
else receives 415 `unsupported_media_type`.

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
| 401 | `unauthorized` | Missing or invalid credentials |
| 403 | `forbidden` | Desktop or scope not granted |
| 404 | `not_found` | Unknown path |
| 405 | `method_not_allowed` | Method other than POST; `Allow: POST` is set |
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

## Batch request

```http
POST /v1/rb/batch
Authorization: Bearer <token>
Content-Type: application/json

{"commands":[
  {"action":"moveMouse","x":640,"y":480},
  {"action":"click"}
]}
```

The batch object must contain exactly one `commands` array, bounded by
`execution.max_batch_commands`. Each command follows the same strict schema, and
the complete body is bounded by `server.max_body_bytes`.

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

`pkg/client` implements this contract:

```go
c, err := client.New(client.Config{
	BaseURL:     "http://127.0.0.1:3000",
	BearerToken: token,
})
result, err := c.Execute(ctx, api.Command{Action: api.ActionClick})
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

- Plaintext HTTP is accepted only on loopback, with or without a token.
- Redirects are disabled even when a caller supplies an HTTP client; the
  caller's client value is copied and not mutated.
- Internally constructed transports do not use environment HTTP proxies.
- `TLSConfig.InsecureSkipVerify` is rejected.
- The default request timeout is 15 seconds, leaving response headroom beyond
  the default 10-second server command timeout. Callers with custom server
  budgets must set a suitable timeout.
- `*client.APIError` exposes the HTTP status, stable error code, message and
  `Retry-After` delay when present.
- `client.ErrProtocol` marks a response that violates this contract.
- `ExecuteBatch` validates batch result ordering: an `ok` prefix, at most one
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
fields and treats any 2xx response as success. That request shape remains
acceptable. Actions not implemented by RBee, such as `scroll`, receive
`invalid_action` and remain eligible for the client's fallback path.
