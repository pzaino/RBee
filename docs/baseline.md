# RBee baseline and preflight

- **Status:** completed baseline
- **Date:** 8 December 2026
- **Patch base:** `eb4908862c47da940349f4136a135f125cab96ca` (`develop`)
- **Purpose:** record the source, toolchain, behaviour and downstream dependencies that the modernisation work starts from. This is evidence, not a design document.
- **Scope:** this document describes the reviewed pre-refactor baseline. It is not a claim about the current working tree.

## 1. Working trees and revisions

| Repository | Location | Branch | HEAD | Working tree |
|---|---|---|---|---|
| RBee | `/home/pzaino/workspace/github/RBee` | `develop` | `eb4908862c47da940349f4136a135f125cab96ca` | clean (`## develop`) |
| CROWler (read-only inventory) | `/home/pzaino/workspace/github/thecrowler` | `develop` | `fbd65a0f4f1c383184e45ba173e21290a9411e3f` | clean |

The RBee revision matches the reviewed source revision. The CROWler checkout is newer than the reviewed downstream revision (`34a0a161b65d6051aea1399c85976beecbe95b94`); the downstream findings below were rechecked against the newer checkout and are still present. No CROWler files were modified.

The RBee checkout contains no repository-local `AGENTS.md`, `CONTRIBUTING.md`, `TESTING.md`, `SECURITY.md` or `docs/` directory. The only repository guidance is the code, `README.md` and the workflow/script configuration listed below.

## 2. Tracked file inventory

```text
.github/ISSUE_TEMPLATE/bug_report.md
.github/ISSUE_TEMPLATE/custom.md
.github/ISSUE_TEMPLATE/feature_request.md
.github/dependabot.yml
.github/workflows/codacy.yml
.github/workflows/codeql.yml
.github/workflows/dependency-review.yml
.github/workflows/go.yml
.github/workflows/scorecard.yml
.gitignore
.pre-commit-config.yaml
LICENSE
README.md
autobuild.sh
cmd/rbee/rb.go
cmd/rbee/types.go
go.mod
go.sum
integration_tests/generic/test0001-MouseMove.sh
integration_tests/generic/test0002-MouseClick.sh
integration_tests/generic/test0003-TypeText.sh
```

There are no Go tests, no fuzz tests, no native integration fixtures and no API schema.

## 3. Toolchain and module state

The host default toolchain is Go 1.27.4. The requested release toolchain, Go 1.26.11, is not installed system-wide, but the Go toolchain switcher downloaded and ran it successfully:

```text
$ GOTOOLCHAIN=go1.26.11 go version
go version go1.26.11 linux/amd64
```

```text
$ GOTOOLCHAIN=go1.26.11 go env GOOS GOARCH CGO_ENABLED GOTOOLCHAIN GOVERSION
linux
amd64
1
go1.26.11
go1.26.11
```

Module state before any source change:

```text
$ GOTOOLCHAIN=go1.26.11 go mod verify
all modules verified

$ GOTOOLCHAIN=go1.26.11 go mod graph | wc -l
164
```

`go.mod` declared module `gotests/RBee`, Go 1.24.11, and these direct requirements:

- `github.com/go-vgo/robotgo v0.110.8`
- `github.com/pzaino/thecrowler v0.9.4`
- `golang.org/x/time v0.12.0`

`go mod why` shows that The CROWler is imported only through `github.com/pzaino/thecrowler/pkg/common`, and only for debug logging. The module graph therefore pulls a large crawler dependency set into a desktop input service.

The native build environment provides:

- `gcc` and `pkg-config`;
- X11 and XTest development files (`pkg-config --exists x11 xtst` succeeds, `pkg-config --libs x11 xtst` → `-lXtst -lX11`);
- `Xvfb` and `xdotool`;
- Docker 29.9.2 with `qemu-aarch64` binfmt support.

There is no `aarch64-linux-gnu-gcc` cross-compiler and no `sudo` access. arm64 evidence is therefore produced inside an arm64 `golang:1.26.11-bookworm` container under QEMU, not with a host cross-compiler.

## 4. Baseline verification commands

All commands were run in an isolated copy at `/media/data/opencode/rbee/worktree`, with `GOTOOLCHAIN=go1.26.11`. The original checkout was not built in place.

| Command | Exit | Result |
|---|---:|---|
| `go build ./...` | 0 | completed |
| `go test ./...` | 0 | `? gotests/RBee/cmd/rbee [no test files]` |
| `go vet ./...` | 0 | no diagnostics |
| `go test -race ./...` | 0 | `[no test files]`; the race detector therefore proves nothing yet |
| `go mod verify` | 0 | `all modules verified` |
| `CGO_ENABLED=1 go build -trimpath -o .../rbee-baseline-amd64 ./cmd/rbee` | 0 | binary produced |
| `ldd .../rbee-baseline-amd64` | 0 | see below |

The baseline binary is dynamically linked against:

```text
libm.so.6
libX11.so.6
libXtst.so.6
libresolv.so.2
libc.so.6
libxcb.so.1
libXext.so.6
libXau.so.6
```

`file` identifies it as an ELF 64-bit x86-64 executable for GNU/Linux 4.3.0, dynamically linked, with debug information and not stripped.

The baseline has no unit tests. A green `go test` result is not evidence of functional correctness.

`shellcheck` is not installed on the host, so the shell scripts could not be checked locally for this baseline. `autobuild.sh` was manually reviewed instead. This limitation is recorded rather than reported as a pass.

## 5. Verified legacy behaviour

These checks deliberately avoided all native input calls. A 1 MiB request and an unknown action exercise the HTTP and decoding paths without touching the desktop. `DISPLAY` was unset during the test.

### 5.1 Malformed rate limit panics

```text
$ ./rbee-baseline-amd64 -ratelimit 10
panic: runtime error: index out of range [1] with length 1

goroutine 1 [running]:
main.main()
    gotests/RBee/cmd/rbee/rb.go:97 +0x593
```

Exit status: 2.

### 5.2 Host and port are concatenated

```text
$ ./rbee-baseline-amd64 -host ::1 -port 39002
2026/12/08 22:53:12 Starting server on port 39002
2026/12/08 22:53:12 listen tcp: address ::1:39002: too many colons in address
```

Exit status: 1. The server builds `host + ":" + port` instead of using `net.JoinHostPort`.

### 5.3 Non-`enable` TLS modes silently serve plaintext

Started with `-sslmode bogus`; the process logged `Starting server on port 39003` and accepted plaintext HTTP on `127.0.0.1:39003`.

### 5.4 No authentication, raw errors, permissive JSON

```text
GET /v1/rb (no credentials)
HTTP/1.1 405 Method Not Allowed
Content-Type: text/plain; charset=utf-8
...
Only POST method is accepted

POST /v1/rb {"action":"nope"} (no credentials)
HTTP/1.1 500 Internal Server Error
Content-Type: text/plain; charset=utf-8
...
unknown action: nope

POST /v1/rb {"action":"nope","action":"nope2"} trailing
HTTP/1.1 500 Internal Server Error
...
unknown action: nope2
```

The last response shows that duplicate object keys are accepted (last value wins) and trailing data after the first JSON value is ignored. No content-type check is performed.

### 5.5 Body size is not bounded

A 1,048,604-byte request body was uploaded and processed; the response was HTTP 500 for the unknown action, not 413. There is no `http.MaxBytesReader` or equivalent in the handler.

### 5.6 Startup does not verify desktop readiness

The process started and served HTTP with `DISPLAY` unset. There is no readiness endpoint and no desktop probe. A lease cannot exist, so this is not a lease bypass; it demonstrates that process liveness and desktop readiness are currently the same thing.

### 5.7 Native calls were not executed

`moveMouse`, `click`, `right_click`, `type` and `keyTap` all reach RobotGo directly. They were not invoked in this preflight because doing so would move or type into the reviewer's desktop. The source path is sufficient to establish that the calls are unauthenticated and unserialised.

## 6. Finding verification

| Finding | Status | Current evidence |
|---|---|---|
| Module and dependency baseline | confirmed | `go.mod` uses module `gotests/RBee`, `go 1.24.11`, RobotGo 0.110.8, CROWler 0.9.4, `x/time` 0.12.0. |
| Transport and startup | confirmed | `cmd/rbee/rb.go:41-112`: default host is `localhost`, default SSL mode is `disable`, only a case-insensitive `enable` selects TLS, host and port are concatenated, and there is no signal handling. |
| Rate-limit parsing | confirmed | `rb.go:92-101`: `strings.Split(rtLmt, ",")[1]` panics for `-ratelimit 10`; parse failures silently fall back to 10. |
| HTTP admission | confirmed | `rb.go:114-167`: no authentication, no body limit, no content-type check, package-global limiter, raw decoder/native errors returned to the client. |
| Native execution ownership | confirmed | `rb.go:144-188`: handlers call `executeCommand` directly; there is no queue, lease or desktop ownership. |
| Action surface | confirmed | `rb.go:170-188`, `types.go:18-24`: five actions; `click` ignores `X`/`Y`; there is no scroll action; `int` fields cannot distinguish omitted from zero. |
| Pointer movement | confirmed | `rb.go:190-254`: jitter and optional circular movement, `MoveSmooth` return value ignored, sleeps ignore cancellation/deadlines, no screen-bounds or final-position check. |
| Typing | confirmed | `rb.go:256-273`: 5% deliberate typo path indexes `str[typo]` by byte and can corrupt UTF-8; sleeps ignore cancellation. RobotGo `TypeStr` returns no error (`key.go:666`). |
| CROWler dependency | confirmed | `rb.go:31,124`: The CROWler is imported only for `cmn.DebugMsg`. `go mod why` resolves through `github.com/pzaino/thecrowler/pkg/common`. |
| Lifecycle | confirmed | `rb.go:57-112`: no readiness probe and no `signal.NotifyContext`; startup and shutdown are `ListenAndServe`/`log.Fatal`. |
| Legacy integration scripts | confirmed | The three `integration_tests/generic/*.sh` scripts POST anonymously to `http://localhost:3000/v1/rb` and assert nothing about native effects. |
| CI ordering | confirmed | `.github/workflows/go.yml:38-59` runs Harden-Runner after build/test. `.pre-commit-config.yaml:20-33` pipes test/scanner output to the terminal and ends with `echo`, masking the tool exit status. |
| Page-context XHR | confirmed | CROWler `pkg/browser/actions/executor.go:691-719` builds a synchronous `XMLHttpRequest` and runs it with `WebDriver.ExecuteScript` in the page context. |
| Raw coordinates and fallback | confirmed | CROWler `executor.go:429-572` uses raw `element.Location()` coordinates, issues separate move/click/type requests, sends the scroll selector expression as `Value`, and falls back to Selenium on any HBS error (except cancellation). |
| Hard-coded endpoint and fallback | confirmed | CROWler `pkg/crawler/action_rules.go:33-36,133-137` hard-codes `http://localhost:3000/v1/rb`, `Enabled: true` and `SeleniumFallback: true`; `pkg/crawler/web.go:2279-2303,2988-2992,3067,3112` contains the browser XHR helper and RBee URL filtering. |
| Unpinned build inputs | confirmed | CROWler `scripts/build-vdi.sh:694-698` and `docker-build.sh:168-175` run `git clone https://github.com/pzaino/RBee.git` with no tag, commit or verification. |
| VDI supervisor and toolchain | confirmed | CROWler `selenium-patches/browserAutomation.conf:3` runs `command=/opt/bin/rbee` without arguments; the 4.28.1 patch uses Go 1.24.11, downloads a tarball without a checksum comparison, and copies only `cmd/`, `pkg/`, `go.mod`, `go.sum` and `autobuild.sh`. |

## 7. Contract and interface inventory

### 7.1 Command line

| Flag | Default | Current behaviour |
|---|---|---|
| `-host` | `localhost` | Passed to `host + ":" + port`; IPv6 breaks. |
| `-port` | `3000` | String, concatenated. |
| `-sslmode` | `disable` | Only case-insensitive `enable` starts TLS; every other value falls through to plaintext. |
| `-certfile` | empty | Used only in TLS mode. |
| `-keyfile` | empty | Used only in TLS mode. |
| `-ratelimit` | `10,10` | First value is requests/second, second is burst. Missing or malformed fields either panic or silently default. |

There are no subcommands and no runtime environment variables. The process name in build scripts is `rbee`; the Go package is `cmd/rbee`.

### 7.2 HTTP surface

| Method | Path | Current response |
|---|---|---|
| `POST` | `/v1/rb` | 200 and body `Command executed` on success; 400 with raw decoder error; 500 with raw native/unknown-action error; 429 with `Too Many Requests`. |
| anything else | `/v1/rb` | 405 with `Only POST method is accepted`. |
| anything | any other path | Default `http.NotFound` 404. |

Security headers currently set on the single route: `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Content-Security-Policy: default-src 'self'`. There is no CORS header. The route can be targeted from page JavaScript when the page's origin and mixed-content rules permit it; CSP and CORS do not authenticate the caller.

### 7.3 JSON shape and casing

`Command` has fields `Action`, `Value`, `X`, `Y`. Encoding is case-insensitive during decoding, so both `action`/`Action` and `x`/`X` work. The CROWler sends `Action`, `X`, `Y` and `Value`. Unknown fields are ignored, duplicate keys are accepted, and trailing JSON is ignored.

### 7.4 Actions

| Action | Native call | Notes |
|---|---|---|
| `moveMouse` | `MouseMove` → jittered `MoveSmooth` | Uses `X`, `Y`; no bounds check. |
| `click` | `robotgo.Click()` | Ignores `X`, `Y`; always current pointer position. |
| `right_click` | `robotgo.Click("right")` | Ignores `X`, `Y`. |
| `type` | `TypeStr` | Byte-indexed typo branch; no UTF-8 validation. |
| `keyTap` | `robotgo.KeyTap` | Error returned to caller. |
| anything else | none | 500 with `unknown action: ...`. |

There is no scroll, no double click, no drag, no held input and no cleanup action.

### 7.5 Build, CI and packaging

- `autobuild.sh` accepts `all`, empty or `rb`. It deletes `./bin`, runs `go build ./cmd/rbee` in the repository root, then moves the binary into `bin/`.
- `.github/workflows/go.yml` builds and tests on `ubuntu-latest` using `actions/setup-go` with `go-version-file: go.mod`; Harden-Runner runs last.
- `.github/workflows/codeql.yml` analyses Go and JavaScript and calls `./autobuild.sh` after CodeQL autobuild.
- `.github/workflows/codacy.yml`, `dependency-review.yml` and `scorecard.yml` are third-party security workflows; none builds the Go binary.
- `.pre-commit-config.yaml` includes formatting, unit tests, coverage, OSV scanning, gitleaks, eslint and shellcheck hooks.
- RBee itself has no container definition. CROWler builds VDI images for Selenium 4.18.1 through 4.28.1 and copies a fresh RBee clone into the image.
- The only external consumer found in the workspace is CROWler. It consumes RBee over HTTP, not as a Go module. Two local build copies exist under CROWler (`Rbee/` and `docker-selenium/Standalone/Rbee/`) and are generated artefacts, not another source consumer.
- A workspace-wide search found no Go import of `gotests/RBee` or `github.com/pzaino/RBee`. Matches outside RBee are the generated CROWler build copies and the HTTP endpoint references listed above.

## 8. Native dependencies and platform limits

RobotGo v0.110.8 advertises Linux X11, amd64 and arm64. Its README lists Wayland support only as a future plan; the `wayland_n.go` file is an empty package with a misspelled build tag. Wayland is therefore unsupported for this release.

Relevant RobotGo signatures verified in the module source:

- `MoveSmooth(x, y int, args ...interface{}) bool` — the current RBee code discards the bool.
- `TypeStr(str string, args ...int)` — no error result.
- `KeyTap(key string, args ...interface{}) error`.
- `Click(args ...interface{})` — no error result.
- `Location() (int, int)`.
- `Scroll(x, y int, args ...int)` — no error result.

Linux `TypeStr` converts text with `ToUC` and iterates `len(strUc)` bytes. Non-ASCII handling therefore needs dedicated validation and an isolated X11 fixture before it can be advertised. The baseline does not claim Unicode support.

## 9. Threat model and trust boundaries

Assets: control of the VDI keyboard and pointer, typed text, lease exclusivity, desktop availability, management credentials and the integrity of test results.

| Boundary | Current state | Required state |
|---|---|---|
| Management client → RBee HTTP | Anonymous plaintext by default; loopback is the only restriction. | Authenticated principal, authorised desktop and action scope, TLS for remote traffic. |
| Browser page → RBee | A page in the VDI can issue same-machine XHR to the management port; CSP/CORS do not stop it and it may expose credentials if they were placed in page context. | No RBee traffic from page context; the Engine uses the authenticated management plane. |
| RBee → X11 display | X11 has no per-client input isolation; anything on the display can inject input and read the screen. | One isolated display per service; supervisor fencing and reset. |
| VDI container → credentials | No credentials exist yet. Future same-UID browser/RBee processes could read each other's files. | Restricted mounts, service identity, documented residual same-UID risk. |
| Network attacker → VDI port | Plaintext HTTP if published; no client identity. | Private management network, verified peer identity, no public port. |
| Operator/supervisor → recovery | No readiness, lease or fault state to observe. | Fenced generation, cleanup confirmation, explicit fault and recovery. |

The current controls (loopback default, security headers, a global rate limiter) do not satisfy the security invariants for the refactor. They are recorded as baseline weaknesses, not accepted design.

## 10. Known baseline limitations

- No unit, integration, fuzz or native desktop tests exist.
- `go test -race ./...` passes only because there are no tests.
- The legacy server starts without a display and has no readiness concept.
- Native input paths were not exercised against a real display during this baseline; doing so would have touched the reviewer's desktop. Controlled X11 fixtures belong to the later native-desktop and CI work.
- The Go 1.26.11 toolchain was fetched by the Go toolchain switcher; the repository itself did not pin a toolchain before the toolchain update.
- `shellcheck`, `govulncheck`, `staticcheck` and `gosec` were not available or not run for this baseline. They are not reported as passing.
- CROWler was inspected read-only at a newer revision than the reviewed downstream revision. Its working tree was not modified.

## 11. Reproduction notes

The isolated worktree used for these checks is `/media/data/opencode/rbee/worktree`. The original checkout at `/home/pzaino/workspace/github/RBee` remained clean and was never used as a build directory. Baseline binaries and logs are under `/media/data/opencode/rbee/artifacts` and `/media/data/opencode/rbee/evidence`.

## Appendix A: baseline module list

`GOTOOLCHAIN=go1.26.11 go list -m all` returned:

```text
gotests/RBee
github.com/BurntSushi/freetype-go v0.0.0-20160129220410-b763ddbfe298
github.com/BurntSushi/graphics-go v0.0.0-20160129215708-b43f31a4a966
github.com/PuerkitoBio/goquery v1.9.2
github.com/Ullaakut/nmap/v3 v3.0.3
github.com/abadojack/whatlanggo v1.0.1
github.com/andybalholm/cascadia v1.3.2
github.com/antchfx/htmlquery v1.3.1
github.com/antchfx/xpath v1.3.0
github.com/aws/aws-sdk-go v1.54.6
github.com/blang/semver v3.5.1+incompatible
github.com/davecgh/go-spew v1.1.1
github.com/dblohm7/wingoes v0.0.0-20250611174154-e3e096948d18
github.com/ebitengine/purego v0.8.4
github.com/gen2brain/shm v0.1.1
github.com/go-ole/go-ole v1.3.0
github.com/go-vgo/robotgo v0.110.8
github.com/godbus/dbus/v5 v5.1.0
github.com/golang/groupcache v0.0.0-20210331224755-41bb18bfe9da
github.com/google/go-cmp v0.7.0
github.com/jezek/xgb v1.1.1
github.com/jmespath/go-jmespath v0.4.0
github.com/jmoiron/sqlx v1.4.0
github.com/kr/pretty v0.3.0
github.com/lib/pq v1.10.9
github.com/likexian/whois v1.15.3
github.com/lufia/plan9stats v0.0.0-20250317134145-8bc96cf8fc35
github.com/nfnt/resize v0.0.0-20180221191011-83c6a9932646
github.com/oschwald/maxminddb-golang v1.13.0
github.com/otiai10/gosseract v2.2.1+incompatible
github.com/otiai10/gosseract/v2 v2.4.1
github.com/otiai10/mint v1.6.3
github.com/pmezard/go-difflib v1.0.0
github.com/power-devops/perfstat v0.0.0-20240221224432-82ca36839d55
github.com/pzaino/thecrowler v0.9.4
github.com/qri-io/jsonpointer v0.1.1
github.com/qri-io/jsonschema v0.2.1
github.com/robertkrimen/otto v0.4.0
github.com/robotn/xgb v0.10.0
github.com/robotn/xgbutil v0.10.0
github.com/shirou/gopsutil/v4 v4.25.7
github.com/spaolacci/murmur3 v1.1.0
github.com/stretchr/testify v1.10.0
github.com/tailscale/win v0.0.0-20250627215312-f4da2b8ee071
github.com/tc-hib/winres v0.2.1
github.com/tebeka/selenium v0.9.9
github.com/tklauser/go-sysconf v0.3.15
github.com/tklauser/numcpus v0.10.0
github.com/vcaesar/gops v0.41.0
github.com/vcaesar/imgo v0.41.0
github.com/vcaesar/keycode v0.10.1
github.com/vcaesar/screenshot v0.11.1
github.com/vcaesar/tt v0.20.1
github.com/yusufpapurcu/wmi v1.2.4
golang.org/x/crypto v0.24.0
golang.org/x/exp v0.0.0-20250808145144-a408d31f581a
golang.org/x/image v0.30.0
golang.org/x/mod v0.27.0
golang.org/x/net v0.26.0
golang.org/x/sync v0.16.0
golang.org/x/sys v0.35.0
golang.org/x/text v0.28.0
golang.org/x/time v0.12.0
golang.org/x/tools v0.36.0
golang.org/x/tools/go/expect v0.1.1-deprecated
golang.org/x/tools/go/packages/packagestest v0.1.1-deprecated
gopkg.in/check.v1 v1.0.0-20201130134442-10cb98267c6c
gopkg.in/sourcemap.v1 v1.0.5
gopkg.in/yaml.v2 v2.4.0
gopkg.in/yaml.v3 v3.0.1
```
