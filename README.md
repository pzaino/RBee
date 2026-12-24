# RBee

RBee is a loopback management service for one Linux X11 desktop. It provides an
authenticated command API for pointer, keyboard and text input, with exclusive
desktop leases, bounded idempotent request execution, live geometry and focus
observation, periodic idle display probing, structured operational logging and
optional bounded Prometheus metrics.

RBee is designed for isolated VDI desktops. It is not a remote-access gateway,
does not provide screen reading, and is not yet a production security boundary.
Wayland, multi-monitor coordinate spaces, multiple X screens and non-ASCII text
input are not supported.

## Current capabilities

- Linux X11 input through XTEST and CGO.
- API v2 command, batch, lease, geometry, focus observation, capability and
  outcome routes.
- Optional v1 compatibility routes for legacy clients.
- Exclusive desktop leases with renewal, expiry, cleanup-before-handover and
  generation fencing.
- Bounded request-ID deduplication with authoritative outcome retention.
- Target clicks that move and click as one logical command.
- V2 wheel-detent scrolling with explicit signed deltas and configured limits.
- Optional v2 focus guards on `type`, `keyTap`, `click` and `right_click` using
  process-local observed focus tokens.
- Bounded TCP connection admission (`server.max_connections`) separate from
  HTTP handler concurrency, with TLS handshake and shutdown socket discipline.
- Bearer-token, TLS bearer-token and mTLS security profiles.
- Three-stage admission with per-principal and global work budgets.
- Optional periodic idle display probe on the serial worker (`desktop.probe_interval`,
  default `15s`; `0s` disables periodic only, never the startup probe).
- Optional `GET /metrics` Prometheus text exposition 0.0.4 with a fixed,
  bounded schema, explicit `metrics.read` scope and a separate small scrape
  budget. Metrics are disabled by default.
- Strict configuration and credential parsing, including duplicate-key rejection.
- Redacted structured audit and lifecycle/fault events with fixed fields and no
  caller-supplied request IDs in audit logs.
- The deployment blueprint adds verified snapshot-based host/container build
  recipes, strict loopback config examples for all security profiles, lab-only
  protected credential provisioning, a Supervisor example, a bounded
  `rbee-deploy launch`/`wait-ready` helper, per-display cross-process launch
  guard, capacity/threat-model guidance and safe sequential rotation/rollback.
  The D06-R closure uses exact Git snapshots (isolated from caller/ignored/
  ancestor workspaces), controlled Go build environments, an allowlisted
  container context and supported Alpine 3.24.4 immutable amd64 inputs with
  exact package locks; it is local deployment evidence, not a production PKI
  or deployment approval.

## Build

Requirements:

- Go 1.26.12.
- CGO enabled.
- X11 and XTest development libraries (`libx11-dev`, `libxtst-dev`,
  `libxext-dev` on Debian-like systems).
- A Linux X11 display for runtime.

```sh
GOTOOLCHAIN=go1.26.12 ./autobuild.sh rb
```

The binary is written to `./bin/rbee`. For a pinned complete-tree build with
source/module verification and build manifest/checksum output use
`deploy/build.sh` (release-clean or explicit candidate-patch mode). See
[deploy/README.md](deploy/README.md) for the verified container recipe,
matching linux/amd64 runtime library closure, Supervisor example, lab
provisioning and deployment safety requirements.

## Run

Create a restricted credentials file and a configuration file:

```json
{
  "version": 1,
  "principals": [
    {
      "id": "engine-1",
      "token_sha256": "<sha256 of a token of at least 32 bytes>",
      "desktops": ["vdi-1"],
      "scopes": ["desktop.read", "lease.manage", "input.mouse", "input.keyboard"]
    }
  ]
}
```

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
chmod 600 /etc/rbee/credentials.json
DISPLAY=:0 GOTOOLCHAIN=go1.26.12 ./bin/rbee -config /etc/rbee/config.json
```

For isolated per-VDI deployments prefer the validated examples in
`deploy/configs/` and launch through the protected cross-process helper:

```sh
DISPLAY=:99 XAUTHORITY=/run/rbee/xauthority \
  rbee-deploy launch -binary /opt/rbee/bin/rbee \
    -config /etc/rbee/rbee/config.json -lock-dir /run/rbee/locks -display :99
```

See [deploy/README.md](deploy/README.md) for `wait-ready` status classification,
secret generation/mount rules, Supervisor preconditions, capacity sizing and
the sequential rotation/rollback procedure. The helper enforces one canonical
display owner; it does not replace trusted orchestration and lock availability
after a crash is not health evidence.

Periodic idle display probing defaults to `15s`; set `desktop.probe_interval`
to a value between `1s` and `10m`, or `0s` to disable periodic probing only.
The startup probe is always required.

The optional metrics endpoint is disabled unless
`observability.enable_metrics=true`. When enabled, `GET /metrics` requires the
active security profile, an explicit `metrics.read` scope and the configured
desktop grant. It never requires a lease, charges native work or creates a
request outcome record. See [docs/metrics.md](docs/metrics.md) and the
[supervisor runbook](docs/supervisor-runbook.md).

The command route is API v2 by default. Acquire a lease, bind a client to it and
submit work:

```go
base, err := client.New(client.Config{
    BaseURL:     "http://127.0.0.1:3000",
    BearerToken: token,
})
lease, err := base.AcquireLease(ctx)
leased, err := base.WithLease(lease.LeaseID)
geometry, err := leased.Geometry(ctx)
command := api.Command{Action: api.ActionClick}
command.SetTarget(640, 480)
command.SetExpectedGeneration(geometry.GeometryGeneration)
result, err := leased.ExecuteV2(ctx, command)

focus, err := leased.Focus(ctx)
if focus.FocusToken != nil {
    guarded := api.Command{Action: api.ActionType, Value: "hello"}
    guarded.SetExpectedFocus(*focus.FocusToken)
    result, err = leased.ExecuteV2(ctx, guarded)
}
_, err = leased.ReleaseLease(ctx, lease.LeaseID)
```

Focus observation is read-only, requires `desktop.read` and does not require a
lease. A guard token is a process-local observation precondition, not
authentication or a permanent window identity.

Raw HTTP examples and the complete error contract are in
[docs/api.md](docs/api.md).

## Documentation

- [API contract](docs/api.md)
- [Configuration](docs/configuration.md)
- [Security profiles and limitations](docs/security.md)
- [Native desktop behaviour](docs/desktop.md)
- [Architecture](docs/architecture.md)
- [Operations and deployment](docs/operations.md)
- [Deployment and credential isolation](deploy/README.md)
- [Metrics schema and scrape contract](docs/metrics.md)
- [Supervisor state/action runbook](docs/supervisor-runbook.md)
- [Migration from legacy RBee and v1](docs/migration.md)
- [Release notes](docs/release-notes.md)
- [Release validation](docs/release-validation.md)
- [Pre-refactor baseline](docs/baseline.md) — historical evidence

## Development

```sh
GOTOOLCHAIN=go1.26.12 go test ./...
GOTOOLCHAIN=go1.26.12 go test -race ./...
GOTOOLCHAIN=go1.26.12 CGO_ENABLED=0 go test ./...
GOTOOLCHAIN=go1.26.12 go vet ./...
```

Native X11 tests are opt-in and require an isolated display:

```sh
xvfb-run -a -s '-screen 0 800x600x24 -noreset -nolisten tcp' \
  env RBEE_NATIVE_X11_TEST=1 GOTOOLCHAIN=go1.26.12 \
  go test -count=1 -tags nativex11 \
  -run '^TestNativeX11(Focus)?Fixture$' -v ./internal/desktop/native
```

## Security status

The service remains loopback-only and is not a production security boundary
until separately reviewed remote activation and later deployment gates are
complete. Start from the strict loopback examples in `deploy/configs/`, use the
trusted per-display launcher/Supervisor example and read
[deploy/README.md](deploy/README.md) for per-VDI credential isolation, secret
lifecycle, trust boundaries, same-X11-display limitations, network separation,
capability/capacity sizing and safe sequential rotation/rollback. Known
limitations and deferred gates include native arm64 CGO execution, real
browser/VDI qualification, external production authorization, and RobotGo
mid-CGO crash requiring supervisor reset. D09 completed the approved Go 1.26.12
patch upgrade; `govulncheck ./...` on that toolchain/current vulnerability
database exits 0 with no reachable vulnerabilities (bounded Go reachability, not
an OS/package/image-secret or CodeQL clearance). D10 validates complete
container receipt evidence before final tag/manifest publication and binds
release-qualified lab qualification to verified snapshot source/context/patch
and controlled Go 1.26.12 driver provenance. D11 reconciles ambiguous final-tag
mutation/CLI errors with confirmed/uncertain cleanup dispositions in `FAILED`
and documents the precise release-qualified lab invocation and provenance
scope. D12 verifies full inventory-container ownership/never-started state
before export or ordinary removal and retains unverified/uncertain resources
with precise `FAILED` evidence. D14 implements the approved audit privacy
policy: caller-supplied request IDs are omitted from all command, batch,
replay, rejection, conflict and outcome-read audit logs in JSON and text at
every level, while HTTP API/SDK validation, deduplication, replay, conflict
responses and authoritative outcome lookup are unchanged. Earlier D05-D13
open-policy text is historical; no old records are rewritten. D14 also
authorises verified local Trivy image scanning and compatible CodeQL
preparation; exact scanner/CodeQL results, coverage gaps and remaining external
blockers are recorded in the external D14 validation evidence and are not
blanket security clearance. Do not expose the management port to an untrusted
network.
