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
`mtls` require TLS. In this revision, remote listeners and `mtls` are refused at
startup until the remaining authorization and peer-verification work is
complete.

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
  ]
}
```

Rules:

- unknown fields, extra documents and trailing data are rejected;
- version must be `1`;
- at least one principal is required;
- principal IDs and token digests must be unique;
- each desktop list and scope list must be non-empty and free of duplicates;
- the only accepted scopes are `desktop.read`, `lease.manage`, `input.mouse`
  and `input.keyboard`;
- the file must be restricted from group and other users (`0600` or stricter on
  Unix-like systems);
- files over 1 MiB are rejected.

Only the SHA-256 digest of a bearer token is stored. Generate a token with a
cryptographic random source and compute its digest without placing the token in
the configuration file:

```sh
token="$(openssl rand -base64 48 | tr -d '\n')"
printf '%s' "$token" | sha256sum | cut -d' ' -f1
```

Deliver the token to the authorised client over a trusted channel. Do not place
it in configuration, command-line flags, browser page context or logs.

## Authentication

`local_token` and `tls_token` require `Authorization: Bearer <token>` on the
legacy command route. Missing, malformed or unknown credentials receive 401 with
`WWW-Authenticate: Bearer`. Authentication errors are deliberately generic and
never echo the token.

Health endpoints stay public and never call the native backend.

## Current limitations

- The credentials file records desktop grants and scopes, but scope and desktop
  authorization checks are not yet enforced. A valid token can currently invoke
  the legacy command route.
- Remote access and `mtls` are refused at startup.
- No lease binding exists yet.
- TLS certificate trust, expiry and client-peer verification are not complete.
- The service must remain loopback-only and is not a production security
  boundary until the remaining authentication, authorization and lease work is
  complete.
