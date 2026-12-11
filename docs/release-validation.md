# Release validation

This document records the validation performed for the current RBee release. It
separates executed evidence from unverified conditions. The source revision is
the committed baseline `4099a67db4bb71648e282594228637b829b82cd5` plus the
documentation patch produced for this release.

The original checkout was not modified. Validation ran in an isolated clone.

## Environment

- Platform: Linux amd64.
- Go: 1.26.11, selected with `GOTOOLCHAIN=go1.26.11`.
- CGO: enabled for the full and race suites.
- X11: Xvfb 800x600x24 plus XTest development libraries.
- No GitHub Actions execution from this environment.
- No arm64 CGO-native or real VDI environment.
- `govulncheck`, `staticcheck` and `shellcheck` were not installed.

## Build and static checks

| Command | Result |
|---|---|
| `gofmt -l cmd internal pkg integration` | clean |
| `GOTOOLCHAIN=go1.26.11 go build ./...` | pass |
| `GOTOOLCHAIN=go1.26.11 ./autobuild.sh all` | pass, produced `./bin/rbee` |
| `GOTOOLCHAIN=go1.26.11 go mod tidy` | no changes |
| `GOTOOLCHAIN=go1.26.11 go mod verify` | all modules verified |
| `GOTOOLCHAIN=go1.26.11 go vet ./...` | pass |
| `GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 go vet ./...` | pass |
| `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./cmd/rbee` | pass |
| `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build ./cmd/rbee` | pass |

The cross-builds validate the unsupported-target adapter only. They do not prove
CGO-native arm64 input.

## Test suites

| Command | Result |
|---|---|
| `GOTOOLCHAIN=go1.26.11 go test ./...` | pass |
| `GOTOOLCHAIN=go1.26.11 go test -race ./...` | pass |
| `GOTOOLCHAIN=go1.26.11 CGO_ENABLED=0 go test ./...` | pass |
| `go test -race -count=10` on executor, server, integration, client, ratelimit, strictjson, security and config | pass |

Final test count: 316 top-level tests and 264 subtests.

## Coverage

`go test -coverprofile=... ./...` produced:

| Package | Statement coverage |
|---|---:|
| `internal/config` | 97.8% |
| `internal/ratelimit` | 96.8% |
| `pkg/api` | 92.8% |
| `pkg/client` | 92.0% |
| `internal/security` | 89.1% |
| `internal/server` | 85.5% |
| `internal/strictjson` | 82.8% |
| `internal/executor` | 79.8% |
| **Total** | **82.2%** |

Coverage is evidence of exercised code, not proof of native correctness. The
executor and native packages retain paths that require a real display or fault
injection.

## Cross-boundary tests

The integration suite uses the real server, client, security loaders, rate
limiter, HTTP/TLS/mTLS listeners and a fake desktop backend. It covers:

- command and batch execution;
- lease acquisition, conflict, release and post-release rejection;
- request-ID replay, in-flight coalescing and conflict;
- v2 targeted clicks, geometry and capabilities;
- TLS bearer and mTLS certificate lifecycles;
- authorization, authentication and rate admission failures.

## Native X11 fixture

```sh
Xvfb :99 -screen 0 800x600x24 &
DISPLAY=:99 RBEE_NATIVE_X11_TEST=1 \
  GOTOOLCHAIN=go1.26.11 go test -tags nativex11 \
  -run TestNativeX11Fixture -v ./internal/desktop/native
```

Result: pass on amd64. The fixture verifies display geometry, pointer movement,
position verification, click delivery, map bounds rejection, exact printable
ASCII typing and Enter delivery.

One earlier Xvfb invocation failed during display startup with an EOF before the
fixture ran; rerunning on a fresh display passed. The failure was environmental,
not a source failure.

## Live Xvfb smoke test

A temporary credentials file and a v2-only configuration were used with an
isolated Xvfb display. The real `pkg/client` performed:

1. lease acquisition;
2. targeted v2 click at `220,240`;
3. geometry read;
4. capabilities read;
5. request-ID replay and outcome query;
6. lease renewal;
7. lease release;
8. post-release command rejection.

Observed:

```text
lease=<id> state=released generation=1
geometry=800x600 generation=1
api_versions=[v2] targeted=true
outcome=completed effect=dispatched completed=1/1
post_release=lease_required
pointer=x:220 y:240
v1-disabled=404 {"error":{"code":"not_found","message":"not found"}}
rbee-exit=0
```

This verifies the v2 client, lease lifecycle, live geometry, targeted click,
idempotency, post-release fencing and graceful `SIGTERM` exit.

## Admission and strict parsing smoke test

A live run with per-client burst 3 and a two-command batch:

- lease acquisition consumed one work unit;
- the two-command batch consumed two units and succeeded;
- the next command returned 429;
- the audit log recorded `scope=principal`, `work=1`.

A credentials file with a duplicate `version` key and a configuration file with
a duplicate `port` key both failed startup with `duplicate object key` and exit
status 1.

## Patch applicability

The documentation patch was generated from the isolated worktree against the
committed base `4099a67db4bb71648e282594228637b829b82cd5`. It was applied to a
fresh clone of that base with `git apply --check` and `git apply`; the full build,
test, race, CGO-free, vet and module checks passed in the applied tree. The
applied tree matched the worktree outside ignored build artifacts and the local
progress record.

## Unverified conditions

- **GitHub CI:** workflows were syntax-checked in earlier increments but not
  executed on GitHub from this environment.
- **arm64 CGO-native input:** the no-CGO arm64 build links the unsupported-target
  adapter. RobotGo/XTEST runtime behaviour on arm64 was not exercised.
- **Real VDI image:** the downstream CROWler/VDI image was not built or run.
- **CROWler integration:** CROWler was not modified or executed against this
  release.
- **Remote deployment:** remote listeners are refused by design; remote TLS and
  mTLS networking were not exercised beyond loopback.
- **Security tooling:** `govulncheck`, `staticcheck` and `shellcheck` were
  unavailable and are not reported as passing.
- **Fault injection:** non-cooperative native calls, display hot-unplug and
  supervisor recovery were covered by unit/fake tests, not a real VDI failure.
- **Unicode input:** intentionally unsupported; printable ASCII only.

## Release decision

The release is validated for loopback Linux X11 operation on amd64 with the
documented security and operational limits. It is not validated for remote
exposure, arm64 CGO-native operation or production VDI deployment without the
downstream checks listed above.
