# RBee command API

The management surface currently exposes one command route plus two public
health probes. The route is protected by the configured security profile.

## Command request

```http
POST /v1/rb
Authorization: Bearer <token>
Content-Type: application/json
```

`Authorization` is required for `local_token` and `tls_token`. The `mtls`
profile uses the verified client certificate instead.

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
| 405 | `method_not_allowed` | Method other than POST |
| 413 | `request_too_large` | Body exceeds the configured limit |
| 429 | `rate_limited` | Admission or rate limit exceeded |
| 500 | `internal_error` | Command execution failed |
| 503 | `unavailable` | Shutting down or concurrency limit reached |

`503` responses caused by the concurrency limit include `Retry-After: 1`.
Authentication failures also include `WWW-Authenticate: Bearer` on the token
profiles.

## Health probes

`GET` and `HEAD` are accepted on `/healthz` and `/readyz`. Successful probes
return an empty body. `readyz` returns 503 while the service is not ready.

## Compatibility

The original CROWler client sends upper-case `Action`, `X`, `Y` and `Value`
fields and treats any 2xx response as success. That request shape remains
acceptable. Actions not implemented by RBee, such as `scroll`, receive
`invalid_action` and remain eligible for the client's fallback path.
