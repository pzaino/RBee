# RBee security profiles

RBee selects one explicit security profile from `security.mode`. The service
fails startup if the selected profile's required files are missing, empty, not
regular files, or, for credential files, accessible by group or other users.

## Profiles

| Mode | Transport | Client identity |
|---|---|---|
| `local_token` | loopback HTTP only | Bearer token from the credentials file |
| `tls_token` | TLS 1.2 or newer | Bearer token from the credentials file |
| `mtls` | TLS | client certificate from the configured CA |

`local_token` is never accepted on a non-loopback listener. `tls_token` and
`mtls` require TLS. In this revision, remote listeners are refused at startup
until the remaining authorization and lease work is complete; mTLS is accepted
on loopback with verified client certificates.

## Listener checks

Loopback is determined from the actual bound listener address, not from the
request `Host` header or forwarding headers. A wildcard or non-loopback address
requires `server.allow_remote=true` and TLS. A `local_token` listener must be
loopback.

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

- unknown fields, extra documents and trailing data are rejected;
- version must be `1`;
- at least one principal is required;
- principal IDs must be unique within each section and match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`;
- token digests must be unique, and certificate digests must be unique;
- every certificate principal follows the same desktop and scope rules as a
  token principal;
- each desktop list and scope list must be non-empty and free of duplicates;
- the only accepted scopes are `desktop.read`, `lease.manage`, `input.mouse`
  and `input.keyboard`;
- the file must be restricted from group and other users (`0600` or stricter on
  Unix-like systems);
- files over 1 MiB are rejected.

Only the SHA-256 digest of a bearer token is stored. Bearer tokens must be at
least 32 bytes. Generate a token with a cryptographic random source and compute
its digest without placing the token in the configuration file:

```sh
token="$(openssl rand -base64 48 | tr -d '\n')"
printf '%s' "$token" | sha256sum | cut -d' ' -f1
```

Deliver the token to the authorised client over a trusted channel. Do not place
it in configuration, command-line flags, browser page context or logs.

## Authentication

`local_token` and `tls_token` require `Authorization: Bearer <token>` on the
command route. Missing, malformed or unknown credentials receive 401 with
`WWW-Authenticate: Bearer`. Authentication errors are deliberately generic and
never echo the token.

Health endpoints stay public and never call the native backend.

## Authorization

Every authenticated command is checked against the principal's provisioned
desktop grants and scopes. The configured `desktop.id` must appear in the
principal's `desktops` list, and the action's scope must appear in its `scopes`
list. A missing grant or scope is refused with 403 before any native call.

| Action | Required scope |
|---|---|
| `moveMouse`, `click`, `right_click` | `input.mouse` |
| `type`, `keyTap` | `input.keyboard` |

`desktop.read` and `lease.manage` belong to the read and lease endpoints and
are enforced there once those endpoints exist. The batch route checks every
constituent command as a whole, so one denied command denies the entire batch
before any command executes. Unknown actions are rejected without a native
call.

Denied requests are logged with the principal identifier and action. Credential
material is never logged.

## Rate limiting

The command route is admitted in three stages. A source-keyed limiter is applied
before authentication, an independent per-principal budget follows
authentication, and a shared global budget caps authenticated commands. A
rejected request receives 429 and never reaches the desktop backend.

The source key is the TCP peer address. `X-Forwarded-For`, `X-Real-IP` and
similar forwarding headers are not trusted, because the listener is not placed
behind a trusted proxy. Keyed limiter state is held in memory and bounded to
4096 keys per stage; entries idle for ten minutes are reclaimed when the table
reaches capacity, so source churn cannot grow it without limit. Health probes
are exempt from all three stages.

## Request limits

The command route enforces `server.max_body_bytes` over the complete
request body, including trailing data after the first JSON value. A body that
exceeds the limit receives 413 before authorization or execution.

`server.max_concurrent_requests` bounds command handlers in flight. A request
that cannot acquire a slot is shed with 503 and `Retry-After: 1` instead of
queueing. Health probes do not consume command slots.

Both limits are applied after authentication and rate admission, so
unauthenticated or rate-limited traffic cannot occupy command capacity.

## Response policy

Every response, including health probes, unknown paths and admission failures,
carries `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`,
`Content-Security-Policy: default-src 'self'` and `Cache-Control: no-store`.

Command responses follow the JSON contract in `docs/api.md`. Failures carry a
stable `error.code`; messages are informational. Malformed bodies return
`invalid_request`, oversized bodies `request_too_large`, unknown actions
`invalid_action`, and backend failures `internal_error`. Decoder and native
error details are logged server-side, with the principal and action where
available, and are not returned to clients. Authentication, authorization,
rate-limit and concurrency failures use their own stable codes.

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

The credentials file is read at startup; there is no hot reload.

To rotate a token:

1. add a new principal with a new token digest, or replace the existing
   principal's digest;
2. restart the service;
3. distribute the new token through the trusted management channel;
4. remove the old principal or digest and restart again.

To revoke a token, remove its principal from the file and restart. Certificate
mappings and trust roots follow the same restart-based model; replacing
`ca_file` or a `certificates` entry requires a restart. A process restart
terminates existing connections; there is no separate token-expiry or
online-revocation mechanism yet.

## Current limitations

- The command route enforces desktop grants and input scopes.
  `desktop.read` and `lease.manage` have no endpoints yet, so they are not
  exercised.
- Batch execution is sequential and stops at the first execution failure;
  earlier commands are not rolled back and remaining commands are skipped.
- Remote access is refused at startup; mTLS is currently loopback-only.
- No lease binding exists yet.
- Token and certificate mapping rotation/revocation are restart-based; there is
  no hot reload or token-expiry field.
- Client certificate chain and expiry are enforced by TLS. `pkg/client` verifies
  the server against system roots or a configured CA and can present a client
  certificate for mTLS.
- The service must remain loopback-only and is not a production security
  boundary until the remaining admission, lease and read-endpoint work is
  complete.
