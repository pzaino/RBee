# RBee refactor progress

- **Last updated:** 8 December 2026
- **Original baseline:** `eb4908862c47da940349f4136a135f125cab96ca`
- **P02.1 patch base:** `6ceaa5d1c1566134c02db5e64665e383e720e216`
- **Current isolated workspace:** `/media/data/opencode/rbee/worktree-p02`

This file records what was actually executed. A task is only `passed` when its acceptance evidence exists; an unexecuted check is not marked passed.

## Gate summary

| Gate | Status | Notes |
|---|---|---|
| G00 | passed | Baseline revision, inventory, toolchain, module state, native linkage and legacy behaviour recorded in `docs/baseline.md`. |
| G01 | passed | Exact Go 1.26.11 build and checks pass on amd64; the arm64 binary was built in an arm64 container with native X11 libraries and its dynamic linkage was inspected. CI workflow changes are syntax-checked but have not run on GitHub from this workspace. |
| G02 | pending | P02.1 passed; P02.2-P02.6 not started. |
| G03-G11 | pending | Not started. |

## Task status

| Task | Status | Evidence |
|---|---|---|
| P00.1 | passed | Revisions, branch, clean status and file inventory recorded in `docs/baseline.md`. |
| P00.2 | passed | CLI, environment, routes, JSON casing, actions, native dependencies, CI, scripts, container variants and downstream consumers inventoried. |
| P00.3 | passed | `go version`, `go env`, `go list -m all`, `go mod graph` and `go mod verify` recorded. |
| P00.4 | passed | Baseline build/test/vet/race run under Go 1.26.11; no tests exist. |
| P00.5 | passed | X11/XTest linkage, RobotGo signatures, platform limits and threat boundaries recorded. |
| P01.1 | passed | `go.mod` requires Go 1.26.11; CI installs exactly 1.26.11 with `GOTOOLCHAIN=local` and asserts `go env GOVERSION`. |
| P01.2 | passed | `go mod tidy` produced no `go.sum` change; `go mod verify` passes; dependency versions unchanged. |
| P01.3 | passed | `autobuild.sh` now writes `./bin/rbee` with `-trimpath`, preserves other artefacts and rejects unknown selections with exit 2. |
| P01.4 | passed | `go.yml` and `codeql.yml` pin Go 1.26.11, set `GOTOOLCHAIN=local`, retain SHA-pinned actions and install the X11 native libraries. Both official archives were streamed through `sha256sum` and matched the published values recorded in `docs/toolchain-migration.md`. |
| P01.5 | passed | amd64 binary built and `ldd` inspected on the host; arm64 binary built in `golang:1.26.11-bookworm` under QEMU with `libx11-dev`, `libxtst-dev` and `libxext-dev`, then inspected with host `file` and `readelf -d` (NEEDED: `libX11.so.6`, `libXtst.so.6`, `libc.so.6`). Final VDI runtime-image linkage is a P11 check. |
| P01.6 | passed | `docs/toolchain-migration.md` prepared for P11; CROWler was not modified. |
| P02.1 | passed | Fake-backend tests characterise the v1 success body, all five recognised actions, legacy field casing, security headers, rejection paths and native error propagation. Unsafe legacy expectations are isolated in `legacy_unsafe_test.go`. |

## P00 evidence

Baseline commands and results are in `docs/baseline.md`. In summary:

- RBee HEAD `eb49088`, branch `develop`, clean.
- CROWler inventory HEAD `fbd65a0`, clean, read-only.
- Go 1.26.11 downloaded and used explicitly; host default is 1.27.4.
- `go build ./...`, `go test ./...`, `go vet ./...`, `go test -race ./...` and `go mod verify` all exited 0.
- There are no tests, so the test and race passes are structural only.
- Legacy plaintext fallback, missing authentication, panic on `-ratelimit 10`, IPv6 concatenation failure, permissive JSON and a 1 MiB accepted body were reproduced without invoking native input.
- RobotGo 0.110.8 is X11-only in practice; Wayland remains a future upstream plan.

## P01 changes

The Go 1.25 and 1.26 release notes were reviewed before changing the build. The relevant changes are the Go 1.25 rule that the go command no longer adds a `toolchain` line automatically, the new `hostport` vet analyzer (useful when the listener code is rewritten in P03), and Go 1.26's `go mod init` default and cgo/runtime changes. None required a dependency change or a language-version workaround. The Go 1.26 bootstrap requirement (Go 1.24.6 or later) applies to building the toolchain, not to projects that use it; the pinned CI installation and the downloaded toolchain already provide the compiler.

Files changed:

- `go.mod` — `go 1.24.11` → `go 1.26.11`.
- `autobuild.sh` — explicit `bin/rbee` output, no `bin` deletion, unknown selection rejection.
- `.github/workflows/go.yml` — exact Go 1.26.11, `GOTOOLCHAIN=local`, toolchain assertion, module verification, script build, vet.
- `.github/workflows/codeql.yml` — exact Go 1.26.11, `GOTOOLCHAIN=local`, toolchain assertion.
- `docs/baseline.md`, `docs/refactor-progress.md`, `docs/toolchain-migration.md` — new documentation.

Commands actually run in the isolated worktree:

| Command | Exit | Result |
|---|---:|---|
| `GOTOOLCHAIN=go1.26.11 go mod tidy` | 0 | no `go.sum` diff; dependency versions unchanged |
| `GOTOOLCHAIN=go1.26.11 go mod verify` | 0 | `all modules verified` |
| `curl -fsSL <go1.26.11 archive> | sha256sum` (amd64 and arm64) | 0 | both matched the published SHA-256 values |
| `GOTOOLCHAIN=go1.26.11 ./autobuild.sh all` | 0 | built `./bin/rbee`; pre-existing `bin/keep.txt` preserved |
| `GOTOOLCHAIN=go1.26.11 ./autobuild.sh rb` | 0 | built `./bin/rbee` |
| `GOTOOLCHAIN=go1.26.11 ./autobuild.sh` | 0 | built `./bin/rbee` |
| `./autobuild.sh bogus` | 2 | rejected unknown selection |
| `GOTOOLCHAIN=go1.26.11 go build ./...` | 0 | completed |
| `GOTOOLCHAIN=go1.26.11 go test ./...` | 0 | `[no test files]` |
| `GOTOOLCHAIN=go1.26.11 go vet ./...` | 0 | no diagnostics |
| `GOTOOLCHAIN=go1.26.11 go test -race ./...` | 0 | `[no test files]` |
| `GOTOOLCHAIN=local <go1.26.11-GOROOT>/bin/go env GOVERSION` | 0 | `go1.26.11`, matching the CI assertion |
| `GOTOOLCHAIN=local <go1.26.11-GOROOT>/bin/go build/test/vet ./...` | 0 | all passed with the pinned toolchain |
| `GOTOOLCHAIN=go1.26.11 CGO_ENABLED=1 go build -trimpath -o .../rbee-p01-amd64 ./cmd/rbee` | 0 | amd64 binary produced |
| `ldd .../rbee-p01-amd64` | 0 | links `libX11`, `libXtst`, `libxcb`, `libXext`, `libXau`, `libc` |
| arm64 container build via `/media/data/opencode/rbee/evidence/build-arm64.sh` | 0 | `go1.26.11 linux/arm64`; `file` confirms ARM aarch64; `readelf -d` shows `libX11`, `libXtst`, `libc` |
| `gofmt -l .` | 0 | no output |
| PyYAML parse of both changed workflows | 0 | valid YAML documents |
| `shellcheck autobuild.sh` | 127 | tool not installed; not reported as a pass |

The arm64 evidence required two environment workarounds: the disposable container copy had to drop its `.git` directory because Go's VCS stamping failed on the copied ownership, and dynamic linkage was inspected with host-side `readelf -d` because `ldd` is unreliable under QEMU. Neither workaround changes the source under test.

The GitHub Actions workflows were not run in this environment. Local YAML parsing does not prove that `actions/setup-go`, CodeQL or the runners behave as expected.

## P02.1 characterisation tests

P02.1 added a deliberately small seam in `cmd/rbee` so the legacy v1 dispatcher can be exercised without touching a real desktop. `inputBackend` carries the current native operations; `robotGoInputBackend` is the production adapter, and `fakeInputBackend` records calls in tests. This is not the final desktop package: P02.2/P02.3 replace it with the extracted server, executor and desktop boundary.

Files changed:

- `cmd/rbee/backend.go` — temporary `inputBackend` interface and RobotGo adapter.
- `cmd/rbee/rb.go` — handler and dispatcher now accept an injected backend.
- `cmd/rbee/rb_test.go` — deterministic fake-backend characterisation tests.
- `cmd/rbee/legacy_unsafe_test.go` — descriptive tests for behaviour that P04/P07 deliberately changes.
- `docs/refactor-progress.md` — this record.

Covered behaviour:

- HTTP 200 with the exact body `Command executed` (no trailing newline).
- All five legacy actions: `moveMouse`, `click`, `right_click`, `type` and `keyTap`.
- Both lower-case JSON fields and the upper-case field casing used by CROWler.
- The three security headers set by `SecurityHeadersMiddleware`.
- 405 for non-POST, 400 for malformed JSON, and rejection of unknown actions.
- No native backend call on rejected methods, malformed JSON or unknown actions.
- Backend error propagation as a legacy 500 without a success body.
- Descriptive-only legacy behaviour: click ignores supplied coordinates; duplicate JSON keys and trailing data are accepted.

Commands actually run in `worktree-p02`:

| Command | Exit | Result |
|---|---:|---|
| `GOTOOLCHAIN=go1.26.11 go test -v ./...` | 0 | 8 top-level tests and 10 subtests passed |
| `GOTOOLCHAIN=go1.26.11 go test -race ./...` | 0 | passed |
| `GOTOOLCHAIN=go1.26.11 go vet ./...` | 0 | no diagnostics |
| `GOTOOLCHAIN=go1.26.11 go build ./...` | 0 | completed |
| `GOTOOLCHAIN=go1.26.11 ./autobuild.sh all` | 0 | built `./bin/rbee` |
| `GOTOOLCHAIN=go1.26.11 go test -coverprofile=... ./...` | 0 | total 22.9%; `commandHandler` 94.1%, `executeCommand` 100%, `SecurityHeadersMiddleware` 100% |
| `gofmt -l cmd/rbee` | 0 | no output |

The tests use only the fake backend. They do not require an X11 display and do not send native input.

## Outstanding risks

- CI changes are syntactically valid but not executed on GitHub; first push/PR will provide the real runner evidence.
- The arm64 build ran under QEMU in a container, not on arm64 hardware. It proves compilation and linkage, not runtime desktop behaviour.
- Final VDI runtime-image linkage is not verified. The image is built by CROWler and P11 is not authorised; only the build-environment binaries were inspected.
- P02.1 tests cover only the legacy v1 dispatcher with a fake backend; they do not prove native input, authentication, body limits or lease ownership.
- The `inputBackend` seam is temporary and has no queue, serialisation or lease semantics. P02.2/P02.3 replace it with the extracted server/executor/desktop boundary.
- `cmd/rbee/legacy_unsafe_test.go` intentionally asserts behaviour that P04/P07 removes. Those tests must be rewritten, not preserved as acceptance requirements.
- `shellcheck` is unavailable locally; the rewritten script was reviewed manually.
- P01 does not remove The CROWler dependency; that is P02.5 work.
- The build script does not itself force `GOTOOLCHAIN=local`; CI and downstream pinned environments must set it as documented.

## Next eligible task

P02.2 — extract dependency composition into `cmd/rbee/main.go`, introduce a dedicated mux and injectable server dependencies, and remove reliance on `http.DefaultServeMux` and the package-global limiter. P02.1 is complete; G02 remains pending until P02.2-P02.6 pass.
