# Release validation

This document records the release-gate remediation performed on top of the
reviewed baseline. It separates executed evidence from unverified conditions.
The original checkout was not modified; all work and evidence are in an isolated
clone.

## Baseline and environment

| Item | Value |
|---|---|
| Reviewed baseline | `fa8ff21cdec0de2893b55c4f1864c5617a34a6ff` (`develop`) |
| Prior reviewed revision | `e5df85a4ded3910c2caf42faa19f5d49d15c52ab` |
| Toolchain | Go 1.26.11, `GOTOOLCHAIN=go1.26.11` |
| Host | Linux amd64, CGO enabled |
| Native libraries | X11/XTest development files, Xvfb, xdotool |
| Original checkout | clean at baseline before and after this work |
| CROWler checkout | read-only, not modified |

The repository-reported release validation at `4099a67` was treated as prior
evidence, not as proof of the reviewed revision. The full baseline was rerun in
the isolated worktree before edits.

## Baseline evidence

- Baseline `go test ./...`, `go test -race ./...`,
  `CGO_ENABLED=0 go test ./...`, `go vet ./...` and `go mod verify` passed.
- The executor, request registry, lease lifecycle, server admission, API,
  native adapter, client and lifecycle call graph were inspected.
- The unsafe expectation in the former
  `TestRequestOutcomeRetentionAndCapacityBounds` was replaced with tests that
  protect live-lease records and retain closed-lease records.
- Deterministic tests were added for cleanup/native mutual exclusion,
  non-cooperative cleanup, concurrent release, expiry/release deduplication,
  terminal outcome commitment, wrong-lease replay, live-lease TTL/capacity,
  stale lease after purge, cancelled admission, targeted move/click checks,
  stale geometry, duplicate headers, key permissions and typed outcomes.

## Remediation summary

| Finding | Status | Resolution |
|---|---|---|
| Live-lease registry protection | fixed | Records are bound to lease/generation/instance. Live-lease records are never expired or evicted. Closed-lease retention starts at max(release/failure, completion). Capacity rejection occurs before side effects; no protected eviction. |
| Lease-bound replay validation | fixed | Replay/coalescing requires the originating lease ID and fingerprint. Different lease/kind/payload returns conflict. Original lease may reconcile after release; no stale execution. |
| Serial cleanup exclusion | fixed | Cleanup is a privileged job on the serial worker. Geometry is rejected during release; no native operation overlaps cleanup. Probe, input, geometry and cleanup peak concurrency is one. |
| Cleanup authority and bounded release | fixed | One cleanup authority; observer wait and cleanup deadline are separate. Non-cooperative cleanup yields a bounded unconfirmed result and fault; no handover or second cleanup. Concurrent release callers share the terminal result. |
| Single terminal outcome commitment | fixed | `commitJobLocked` is the single terminal linearisation point. Original caller, registry, retries and fence observe one immutable outcome; late worker return cannot overwrite it. Fault transition stops timers, marks the lease failed, drains queued work and preserves active native ownership until return. |
| Admission and dispatch rechecks | fixed | Already-cancelled/deadline-exhausted requests are rejected before record creation. Only accepted identified jobs detach cancellation. Lease/context are rechecked before every native call, including before the click of move+click. |
| Coordinate generation guard | fixed | V2 coordinate commands require `expected_generation`. The worker reads live geometry immediately before move and again before click, validates bounds and rejects stale generations with `409 stale_geometry`. V1 rejects the v2-only field. |
| SDK semantic validation | fixed | Lease responses validate requested ID, state, instance, generation and RFC3339 expiry. Outcomes validate status/effect/counts/index/identity/error code and HTTP 200/202 semantics. Retry-After overflow is clamped to 24h. |
| Work reservation and control fairness | fixed | Native-work reservations are cancellable and rolled back on executor rejection or replay. Control operations use an independent bounded budget. Pre-authentication has a global cap; keyed tables fail closed when full rather than evicting active buckets. |
| Secret and header hardening | fixed | Credentials and private keys are checked through opened descriptors, including Unix permissions and size. TLS PEM is read through validated descriptors. Duplicate Authorization/lease/request-ID headers are rejected. |
| Typed v2 reconciliation | fixed | V2 success, accepted failure and batch responses carry typed outcomes with stable error code and instance/lease/generation identity. GET outcome carries the same identity. V1 response shapes are unchanged. Request IDs remain optional; a missing ID is explicitly non-reconcilable. |

## Regression matrix

| Scenario | Result | Evidence |
|---|---|---|
| geometry during cleanup | PASS | `TestGeometryRejectedDuringRelease` |
| geometry flood during release | PASS | `TestGeometryFloodDuringReleaseDoesNotStarveCleanup` |
| non-cooperative cleanup | PASS | `TestNonCooperativeCleanupFailsReleaseClosed` |
| shutdown during non-cooperative cleanup | PASS | `TestShutdownDuringCleanupDoesNotStartSecondCleanup` |
| concurrent release cleanup failure | PASS | `TestConcurrentReleaseCleanupFailureIsConsistent` |
| expiry/release deduplication | PASS | `TestExpiryAndExplicitReleaseDoNotDuplicateCleanup`; timer/state checks |
| fence vs worker completion | PASS | `TestFencedOutcomeIsSingleAndReplayable` |
| late worker return | PASS | same fence test and non-cooperative cleanup tests |
| faulted lease renewal | PASS | `TestDisplayLossFaultsExecutor` checks renew denial |
| cancelled context before admission | PASS | `TestCancelledContextIsRejectedBeforeRecordCreation` |
| disconnect after accepted submit | PASS | `TestIdempotentRequestCompletesAfterCallerCancellation` |
| lease change between move and click | PASS | `TestTargetedClickRechecksLeaseBeforeClick` |
| shutdown/release/expiry interleave | PASS | shutdown cleanup and expiry tests |
| retry same ID after TTL with live lease | PASS | `TestRequestProtectionUnderLiveLeaseAndClosedRetention` |
| full registry live records | PASS | same test; new ID rejected, protected record retained |
| renewal extends protection | PASS by invariant | Live-lease records are protected independent of TTL; no renewal-specific purge |
| full registry all in-flight | PASS | `TestInFlightRequestProtectsCapacity` |
| closed-lease retained retry | PASS | `TestRequestReplayAfterLeaseRelease` |
| same principal/new lease same ID | PASS | `TestReplayWithDifferentLeaseIsConflict` |
| wrong nonempty lease replay | PASS | same test |
| different principal query/replay | PASS | `TestRequestOutcomeIsScopedToPrincipal` |
| expired record and stale lease | PASS | `TestStaleLeaseCannotExecuteAfterRecordPurge` |
| concurrent identical retries | PASS | `TestInFlightRequestCoalesces`, reservation cancellation tests |
| invalid lease/full queue/work failure | PASS | `TestRejectedExecutorSubmissionCancelsWorkReservation`; queue rejection cancels reservation |
| work saturation/control traffic | PASS | `TestControlBudgetSurvivesWorkSaturation` |
| v2 coordinate presence/origin | PASS | API target tests, `TestV2OriginTargetedClick` |
| stale generation | PASS | `TestStaleExpectedGeometryRejectsCoordinateInput`, server stale tests |
| geometry change after move | PASS | `TestTargetedClickRechecksGeometryBeforeClick` |
| v1 coordinates and opt-in | PASS | `TestV1ClickStillIgnoresCoordinates`, v1 registration tests |
| malformed lease responses | PASS | `TestLeaseDescriptorValidation`, client lifecycle tests |
| invalid outcome fields | PASS | `TestOutcomeValidationRejectsInconsistentFields` |
| timeout reconciliation | PASS | fenced outcome/read tests and typed v2 failure tests |
| restart/missing outcome | PARTIAL | Process-local semantics documented; no restart-outcome persistence by design |
| Retry-After overflow | PASS | `TestRetryAfterOverflowIsClamped` |
| pre-auth churn/concurrent reservations | PASS | fail-closed key table and global pre-auth tests |
| unsafe key/credential mode, duplicate headers | PASS | security permission tests and `TestDuplicateSecurityHeadersAreRejected` |
| authz scopes across v1/v2/read/lease/outcome | PASS | Existing authorization/integration suites; no input on denial |
| remote listener refusal | PASS | `startupPolicyError` tests; remote still refused |
| native fixture/live smoke | PASS | Xvfb fixture and live v2 client run |
| full suite/race/build/vet/scanners | PASS with pinned-Go findings | Suite/race/vet/build pass; staticcheck and shellcheck clean; govulncheck reports three standard-library findings fixed only in Go 1.26.12 |

## Final commands and results

All commands used `GOTOOLCHAIN=go1.26.11` unless marked otherwise.

| Command | Result |
|---|---|
| `go version` | `go1.26.11 linux/amd64` |
| `go env GOVERSION GOOS GOARCH CGO_ENABLED` | `go1.26.11 linux amd64 1` |
| `git diff --check` | clean |
| `gofmt -l cmd internal pkg integration` | clean |
| `go mod verify` | all modules verified |
| `go mod tidy` | only committed `golang.org/x/image` security upgrade; no unrelated dependency changes |
| `go build ./...` | pass |
| `./autobuild.sh all` | pass, `./bin/rbee` |
| `go test ./...` | pass |
| `go test -race ./...` | pass |
| `go test -race -count=20 -timeout=10m ./internal/executor ./internal/server ./integration ./pkg/client ./internal/ratelimit` | pass |
| `CGO_ENABLED=0 go test ./...` | pass |
| `go vet ./...` and `CGO_ENABLED=0 go vet ./...` | pass |
| Windows amd64 and linux/arm64 no-CGO builds | pass |
| Native X11 fixture | pass on amd64 Xvfb |
| Live v2 client | lease, geometry, targeted click, stale-generation rejection, batch, request-ID outcome, release, post-release rejection, SIGTERM 0 |

Final test count: **347 top-level tests and 268 subtests**.

Coverage:

| Package | Statement coverage |
|---|---:|
| `internal/config` | 97.8% |
| `internal/executor` | 79.1% |
| `internal/ratelimit` | 88.1% |
| `internal/security` | 79.8% |
| `internal/server` | 83.5% |
| `internal/strictjson` | 82.8% |
| `pkg/api` | 83.8% |
| `pkg/client` | 86.3% |
| **Total** | **79.8%** |

Coverage is not proof of native correctness or concurrency invariants; the
controlled-channel tests provide the release-gate evidence.

## Patch applicability

The remediation patch was generated from the isolated worktree against the
reviewed baseline `fa8ff21cdec0de2893b55c4f1864c5617a34a6ff` with
`git diff --binary --full-index --no-ext-diff`. It was applied to a fresh clone
of that baseline with `git apply --check` and `git apply`. The full test, race,
CGO-free, vet, build, autobuild and module verification suite passed in the
applied tree, and the applied tree matched the worktree outside ignored build
artifacts and local progress notes.

## Security scanning

- `staticcheck ./...` with a Go 1.26.11-built scanner: clean.
- `govulncheck ./...` found four reachable findings at the baseline:
  three standard-library `net/http` issues fixed in Go 1.26.12, and one
  `golang.org/x/image` TIFF issue fixed in `v0.38.0`. The x/image dependency was
  upgraded to `v0.38.0`; tests pass.
- The three standard-library findings remain because the assignment pins Go
  1.26.11. The toolchain migration was subsequently CLOSED at Go 1.26.11 and
  the 1.26.12 security upgrade deferred until coordinated CROWler migration
  (see Toolchain status). The affected traces are in the loopback HTTP
  client/server; remote exposure is refused and the service remains
  loopback-only.
- `shellcheck` 0.10.0 is now available under
  `/media/data/opencode/rbee/tools/bin` and reports no findings for the tracked
  shell scripts.
- GitHub Actions were not executed from this environment. Maintainer-provided
  status reports workflow run 48981324953 succeeded for `e88e6cb`; this
  environment did not independently retrieve that run.

## Unverified conditions and blockers

- Standard-library vulnerabilities fixed only in Go 1.26.12 remain as an
  OPEN/DEFERRED risk. The migration is closed at Go 1.26.11; this is not a pass
  and not an implementation blocker for the loopback core.
- arm64 CGO-native RobotGo/XTEST runtime and a real VDI image were not
  available. The no-CGO cross-build is not native evidence.
- CROWler was not modified or executed against this revision.
- Remote listeners remain refused by design; TLS/mTLS over a real management
  network and multi-container deployment were not exercised.
- Fault injection uses the fake backend; real display hot-unplug and supervisor
  reset were not exercised.
- Request IDs remain optional. Missing/retained-expired outcomes are not proof
  of no side effect, and there is no cross-restart exactly-once guarantee.

## C01–C04 final gate

This gate revalidated the reviewed `develop` revision and closed the remaining
loopback-core lifecycle, SDK and admission findings without changing the
accepted lease, executor, v2 outcome or security architecture.

| Item | Value |
|---|---|
| Reviewed baseline | `f0d2546fd565c0f3f4f76455365ecb4239035333` (`develop`) |
| Current checkout base | `e88e6cb7cba8debce70755bc01158c2153f9f1ed` (first-round remediation committed) |
| Prior baseline | `fa8ff21cdec0de2893b55c4f1864c5617a34a6ff` |
| Toolchain | Go 1.26.11; migration CLOSED; 1.26.12 security upgrade deferred pending coordinated CROWler migration |
| Isolated workspace | `/media/data/opencode/rbee/worktree-c01c04` |
| Test count | 375 top-level tests, 292 subtests |
| Total coverage | 80.5% |

### Findings and fixes

| Finding | Status | Resolution |
|---|---|---|
| C02a stale release observer | fixed | The cleanup job records the originating lease ID and generation. A timed-out observer can only fault or fail that exact lease/job; a later lease is never faulted. `TestStaleReleaseObserverDoesNotFaultNewLease`. |
| C02b late cleanup success | fixed | The cleanup context deadline is rechecked after the backend returns; a late `nil` result is treated as unconfirmed and faults the executor. `TestCleanupDeadlineRejectsLateNilReturn`. |
| C02c post-geometry dispatch | fixed | The worker repeats the job context and lease checks after the blocking live geometry read, before any move or click. A lease lost during the read reports `not_started` with no input. `TestTargetedClickRechecksLeaseAfterGeometryRead`. |
| C02d v2 move presence | fixed | `moveMouse` requires explicit `x` and `y` presence in v2. A bare move is rejected instead of silently moving to `0,0`; `0,0` remains valid when the fields are present. `NewMoveCommand` and `SetTarget` provide explicit construction. |
| C03a SDK invariants | fixed | Command and batch outcomes are bound to the client lease, the submitted command count and the request identifier. Completed outcomes require `total > 0`, `completed == total`, `failed_index == -1`, effect `dispatched` and no error code; non-completed outcomes require a stable code, a consistent index and a non-dispatched effect. `WithLeaseBinding` additionally binds the desktop, process instance and lease generation; geometry and capability responses are checked for identity, positive generation and valid bounds; error envelopes must agree with the typed outcome code and HTTP status; an unsolicited request ID is rejected. `Outcome` remains principal-wide and may reconcile a record from an earlier lease. Batch results are cross-checked against the typed outcome, including the failed command's stable code. |
| C03b v1 batch errors | fixed | A v1 batch timeout, cancellation or unavailable result returns the plain error envelope and never exposes the typed v2 outcome. A v2 batch failure now reports the same stable code in the per-command result and the typed outcome. `TestV1BatchTimeoutErrorHasNoTypedOutcome`, `TestV2BatchStaleGeometryCarriesTypedCode`. |
| C03c atomic admission | fixed | The work charge runs inside the executor's acceptance critical section after deduplication, lease, queue and capacity validation, immediately before enqueue. Replays, coalesced duplicates and rejected submissions never consume budget; an accepted charge cannot be leaked. Server tests cover a concurrent replay under a one-unit burst. |
| C03d control concurrency | fixed | Lease, capability and outcome routes have a separate bounded handler-concurrency budget. Native command slots can be saturated while a control request still completes. `TestControlConcurrencySurvivesNativeSaturation`, `TestControlStatusSurvivesNativeSaturation`. |
| C03 replay admission | fixed | Replays and coalesced duplicates never charge native work; a replay still succeeds after the per-principal burst is exhausted. `TestConcurrentReplayChargesWorkOnce`, `TestReplayAfterNativeBudgetExhausted`, executor charged-admission tests. |

### Toolchain status

The Go toolchain migration is **CLOSED** at Go 1.26.11. The Go 1.26.12
security upgrade is **OPEN/DEFERRED** until The CROWler is migrated. The pins
in `go.mod`, both workflows and the documentation are unchanged. The three
reachable standard-library findings remain documented deferred risk:

- `GO-2026-7052`, fixed in Go 1.26.12;
- `GO-2026-7051`, fixed in Go 1.26.12;
- `GO-2026-7049`, fixed in Go 1.26.12.

`govulncheck` was rebuilt and run with Go 1.26.11. It reports exactly those
three reachable findings and no reachable dependency finding; the earlier
`golang.org/x/image` TIFF finding remains fixed by `v0.38.0`. The deferred
security upgrade is not an implementation blocker for the loopback core.

### Validation executed at this gate

All commands used Go 1.26.11 unless stated otherwise.

| Command | Result |
|---|---|
| `go test -count=1 ./...` | pass; 375 top-level tests, 292 subtests |
| `go test -race -count=1 ./...` | pass |
| `CGO_ENABLED=0 go test -count=1 ./...` | pass |
| `go vet ./...` and `CGO_ENABLED=0 go vet ./...` | pass |
| `go build ./...` and `./autobuild.sh all` | pass; `./bin/rbee` |
| `go mod tidy` and `go mod verify` | no `go.mod`/`go.sum` change; all modules verified |
| `go test -race -count=20 -timeout=15m ./internal/executor ./internal/server ./integration ./pkg/client ./internal/ratelimit` | pass |
| `staticcheck ./...` (v0.6.1, built with Go 1.26.11) | clean |
| `shellcheck -x` over every tracked `*.sh` (v0.10.0) | clean |
| `govulncheck ./...` (v1.1.4, built with Go 1.26.11) | 3 reachable standard-library findings, all fixed only in 1.26.12 |
| Native X11 fixture on Xvfb amd64 | pass |
| Live v2 smoke on Xvfb amd64 | pass: capabilities, lease, geometry, targeted click, move, batch, request-ID replay, outcome lookup, release, post-release rejection, SIGTERM exit 0 |
| `gofmt -l cmd internal pkg integration` | clean |

The live smoke was attempted twice: the first attempt hit a transient Xvfb/XGB
display failure on its first targeted click and faulted the executor; a clean
Xvfb rerun passed every step and exited 0. The failure was not reproducible and
is recorded rather than hidden.

### Patch

The review baseline was `f0d2546fd565c0f3f4f76455365ecb4239035333`. The
first-round lifecycle, SDK and admission remediation was committed as
`e88e6cb7cba8debce70755bc01158c2153f9f1ed` (`fix: closed lifecycle, SDK and
admission residuals`). This increment was generated against that current
checkout base with `git diff --binary --full-index --no-ext-diff`. It applied
cleanly to a fresh clone of `e88e6cb` with `git apply --check`, and the applied
tree passed the full test, race, CGO-free, vet, staticcheck and build checks.
The reconciled candidate is generated against `e88e6cb` after final review.
The full-series patch against `f0d2546` remains historical reference only and
must not be applied to `e88e6cb`.

### Remaining blockers

- The Go 1.26.11 advisory risk remains OPEN/DEFERRED; the 1.26.12 upgrade is
  deferred until coordinated CROWler migration. It is a documented risk, not
  an implementation blocker for the loopback core.
- arm64 CGO-native input, a real VDI native fixture, CROWler integration and
  external GitHub CI were not executed in this environment.
- Remote listeners remain refused by design.

## Release decision

The C02/C03 lifecycle, SDK and admission findings are fixed and the regression
matrix passes for the tested loopback amd64 environment. The protocol and SDK
agree on lease identity, live geometry, typed reconciliation and atomic work
admission. The toolchain migration is CLOSED at Go 1.26.11 and the known
advisory risk is OPEN/DEFERRED pending coordinated CROWler migration. The
candidate remains a loopback-core candidate, not a production release; remote
access stays disabled until the separate deployment gates, arm64/native VDI
evidence, CROWler migration and external CI are resolved.

## D02 native scrolling

This section records the bounded v2 wheel-scroll implementation on top of the
published core. It does not alter the earlier C01–C04 evidence.

| Item | Value |
|---|---|
| Reviewed baseline | `654795661ad9f83e0ddbc20cdfc50ee01af0109e` (`develop`) |
| Prior published baseline | `e88e6cb7cba8debce70755bc01158c2153f9f1ed` |
| Toolchain | Go 1.26.11, `GOTOOLCHAIN=local`; pins and modules unchanged |
| Isolated workspace | `/media/data/opencode/rbee/d02-scroll-6547956-20261214` |
| Test count | 409 top-level tests, 312 subtests, 0 skipped |
| Total coverage | 80.8% |

### Contract

- V2-only `scroll` with signed wheel detents: positive `dx` right, negative
  `dx` left, positive `dy` down, negative `dy` up.
- Both `dx` and `dy` are required explicitly; explicit zero is valid, both zero
  is rejected. `abs(dx)+abs(dy)` is bounded by the configured
  `execution.max_scroll_magnitude` and the shared 10000 hard ceiling.
- Horizontal detents run before vertical detents, one detent per native call.
  Each detent rechecks context and exact lease generation. The pointer does not
  move and focus does not change.
- Scroll costs one work unit per detent; batch cost is the sum of logical costs.
  A `click` + `scroll(0,3)` + `click` batch costs 5 units.
- V1 rejects `scroll` and scroll fields. Non-scroll v2 actions reject scroll
  fields. `GET /v2/capabilities` advertises `scroll`, `scroll_unit` and
  `max_scroll_magnitude`; older servers without those fields remain usable.
- `api.NewScrollCommand(dx, dy)` provides explicit SDK construction.
  `ExecuteV2`/`ExecuteBatchV2` accept it; legacy v1 helpers reject it locally.

### Native and outcome behavior

- The Linux X11 adapter translates API signs to X11 buttons: `+dx` button 7,
  `-dx` button 6, `+dy` button 5, `-dy` button 4.
- The native fixture verifies exact press/release pairs for all four directions,
  mixed horizontal-then-vertical order, unchanged pointer position, invalid and
  cancelled requests producing no wheel events.
- A partial scroll is not counted as a completed logical command. Cancellation
  or lease loss between detents stops further input and preserves the known
  dispatched prefix; an ambiguous detent failure is classified conservatively.
- Workflow housekeeping removes the external Go Report Card action and its
  `goreportcard.com` egress entry while keeping all existing pinned actions,
  permissions, build/test/vet and native jobs.

### Validation executed

| Command | Result |
|---|---|
| `go test -count=1 ./...` | pass; 409 top-level tests, 312 subtests |
| `go test -race -count=1 ./...` | pass |
| `CGO_ENABLED=0 go test -count=1 ./...` | pass |
| `go vet ./...` and `CGO_ENABLED=0 go vet ./...` | pass |
| `go test -race -count=20 -timeout=15m ./internal/executor ./internal/server ./integration ./pkg/client ./internal/ratelimit` | pass |
| `go build ./...` and `./autobuild.sh all` | pass |
| `go mod tidy` and `go mod verify` | no module changes; all modules verified |
| `staticcheck ./...` | clean |
| `shellcheck -x` over tracked scripts | clean |
| `govulncheck ./...` | 3 known reachable standard-library findings; no new reachable finding |
| Native X11 fixture on isolated Xvfb amd64 | pass; exact wheel press/release pairs |
| Live v2 SDK smoke on isolated Xvfb | pass; capabilities, lease binding, scroll, replay, mixed batch, outcome, release, post-release rejection, SIGTERM 0 |
| Workflow YAML parse | `go.yml` and `codeql.yml` valid; no Go Report Card references remain |

The native fixture was run under a manually owned Xvfb because `xvfb-run` is not
installed in the development environment; CI retains the `xvfb-run` fixture
command. The live smoke observed seven intended button presses and exactly one
`replayed=true` scroll log event, with no duplicate replay input.

A coverage run first hit `TestDeadlineConsumedInQueue` once: the queued job
observed parent cancellation before the child context reported
`DeadlineExceeded`, producing `cancelled` instead of `timeout`. The test then
passed 50 consecutive runs and the full coverage rerun passed at 80.8% (the
first failed run reported 80.0% before aborting). This is recorded as a rare
pre-existing timing/context-propagation flake, not a D02 scroll failure.

### D02 limitations and deferred gates

- GitHub CI and CodeQL for this candidate were not run; publication is pending.
  The reported workflow `49306373743` applies to the published `6547956`
  baseline, not this patch, and its build job failed only at the external Go
  Report Card step (goreportcard.com unreachable).
- Native arm64, a real VDI image, browser/DPI qualification and CROWler
  conversion from DOM/pixel scroll semantics remain deferred to later packages.
- A successful X11 wheel dispatch is not application acknowledgement; the
  native adapter cannot observe whether the focused application processed it.

## D02-R native X11 validation closure

This section records the closure of the native X11 test lifecycle after the
published D02 increment failed its external native job. Earlier C01-C04, D00
and D02 sections remain historical evidence.

| Item | Value |
|---|---|
| Reviewed baseline | `4b2d2ea9dd428dca6218c8e64df962e7da8e7574` (`develop`, `improved native mouse scrolling`) |
| Previous baseline | `654795661ad9f83e0ddbc20cdfc50ee01af0109e` |
| Toolchain | Go 1.26.11, `GOTOOLCHAIN=local`; pins and modules unchanged |
| Isolated workspace | `/media/data/opencode/rbee/d02r-scroll-4b2d2ea-20261215` |
| Test count | 417 top-level tests, 314 subtests, 0 skipped |
| Total coverage | 80.9% |

### External failure evidence

GitHub Actions run `49408041929` for `4b2d2ea` had overall failure:

- `build` job `152075447617` completed successfully (toolchain, modules, build,
  full tests, race, CGO-free, vet; Go Report Card and its egress entry were
  absent).
- `native-x11` job `152075447105` failed in `Native X11 fixture` at line 53 of
  `native_x11_test.go`: `Move: desktop unavailable: read unix
  @->/tmp/.X11-unix/X99: read: connection reset by peer`, immediately after a
  successful `Info`. The failure was the first `Move`, not a wheel-direction,
  event-count, admission, SDK or scrolling assertion.

### Controlled reproduction and diagnosis

All local reproduction used fresh, owned, authenticated Xvfb instances with
isolated Xauthority files and `-nolisten tcp`; the host `DISPLAY` was untouched.
`xvfb-run` is not installed in this environment, so the exact CI command was
reproduced with an equivalent manual Xvfb and a compiled test binary, plus
direct `go test` invocations.

| Experiment | Runs | Failures | Failure stage / observation |
|---|---:|---:|---|
| Plain fresh Xvfb (no `-noreset`), compiled fixture | 20 | 15 | 13 display-reset/auth failures ending in SIGSEGV; 2 `Move: desktop unavailable: EOF` at line 53. Failed Xvfb logs showed 3 XKEYBOARD initialisations (server resets) versus 1 in passes. |
| Plain fresh Xvfb, exact `go test` invocation | 5 | 4 | SIGSEGV after `XOpenDisplay` failure during reset; 1 pass. |
| Fresh Xvfb with `-noreset` | 20 | 0 | All passed; `XKEYBOARD` count 1. |
| Plain fresh Xvfb with persistent test keeper connection | 20 | 0 | All passed; keeper held the server alive. |
| Revised fixture, fresh plain Xvfb | 20 | 0 | Keeper connection holds the server; all passed. |
| Revised fixture, fresh `-noreset` Xvfb | 20 | 0 | All passed. |
| Revised fixture, 20 repeats on one `-noreset` server | 1 server / 20 runs | 0 | All passed; root child windows 0 before and after; `XKEYBOARD` count 1. |
| Revised exact `go test` with `-noreset -nolisten tcp` | 3 | 0 | All passed. |

**Root cause (high confidence):** Xvfb without `-noreset` resets when its last
client disconnects. The fixture's `Info` probe opens and closes an XGB
connection; with no other client, that disconnect starts a server reset. The
subsequent `Move` connection (or RobotGo's Xlib `XOpenDisplay`) then races the
reset and receives a connection reset/EOF or fails authentication, producing the
observed failure or a RobotGo main-display null dereference. The failed Xvfb
logs' repeated XKEYBOARD startups and the `-noreset`/keeper experiments support
this; no scroll implementation defect was found.

The reset race also exposes a pre-existing RobotGo limitation: if `XOpenDisplay`
fails after the XGB probe succeeded, RobotGo's null `mainDisplay` dereference
signals SIGSEGV. The fixture correction prevents that reset race. Production VDI
supervision must keep the owned X server ready; a genuine display loss before
dispatch remains a typed `unavailable` failure and faults the executor.

### Correction and rejected alternatives

- **Test fixture:** hold a test-only authenticated XGB keeper connection opened
  before the first `Info` for the whole fixture lifetime; verify keeper setup and
  a synchronous round trip; close on cleanup. The keeper does not hide a dead
  display: a failed connection or round trip fails the test.
- **Fixture setup:** use checked X11 requests for window creation, attributes,
  mapping and focus; verify the focus reply; fail and close the connection on
  partial setup.
- **Event assertions:** move wheel-event helpers to an untagged test helper file
  with a narrow event-source interface. Polling errors are errors, never
  "no event"; positive waits require the exact press/release order and a bounded
  quiet interval with no extra button events; negative checks require a live
  receiver and report poll failures; draining reports poll errors and bounded
  non-quiet failure. Deterministic fake-event tests cover each case.
- **CI/workflow:** add `-noreset -nolisten tcp` to the `xvfb-run` native job
  arguments. Keep the mandatory native job, all pinned actions, permissions,
  toolchain checks and egress policies; do not restore Go Report Card.
- **Documentation:** update the manual fixture command to use the same isolation
  flags and private Xauthority assumptions, and document that the production
  isolated X server is owned by the VDI lifecycle and must stay ready for the
  service lifetime. RBee never reconnects or unfences a lost display.

Rejected: blind retries or longer sleeps (mask timing without removing reset),
`continue-on-error` or removing the native job (weakens the gate),
`-ac`/X TCP exposure (security regression), a permanent production keepalive
connection (unnecessary for the demonstrated test lifecycle), and suppressing
poll errors or SIGSEGV (hides real failure).

### Queue deadline observation

The previously documented rare `TestDeadlineConsumedInQueue` discrepancy was
investigated separately. It did not reproduce in 50 plain or 50 race targeted
attempts, 100 targeted coverage attempts, or 20 full-package coverage attempts,
but reproduced once under `go test -race -cover -count=10
./internal/executor`: the queued job observed parent cancellation before its
child context reported `DeadlineExceeded`, publishing `cancelled` instead of
`timeout`.

The cancellation path now passes the caller's context error into the queued-job
classification; the caller's cause is authoritative when the parent is already
done, with the job context as fallback. This preserves the absolute deadline,
no-dispatch and immutable terminal outcome invariants. A deterministic
regression `TestQueuedCancellationUsesCallerDeadlineCause` covers both deadline
and explicit cancellation with a nil child error. After the fix:
`-race -cover -count=10 ./internal/executor` and 50 targeted attempts passed.

### Validation executed at this gate

| Command | Result |
|---|---|
| `go test -count=1 ./...` | pass; 417 top-level tests, 314 subtests, 0 skipped |
| `go test -race -count=1 ./...` | pass |
| `CGO_ENABLED=0 go test -count=1 ./...` | pass |
| `go vet ./...` and `CGO_ENABLED=0 go vet ./...` | pass |
| `go test -race -count=20 -timeout=15m ./internal/executor ./internal/server ./integration ./pkg/client ./internal/ratelimit` | pass |
| `go test -race -cover -count=10 ./internal/executor` | pass |
| `go test -count=50 -timeout=10m -run '^TestDeadlineConsumedInQueue$' ./internal/executor` | pass |
| `go build ./...` and `./autobuild.sh all` | pass |
| `go mod tidy` and `go mod verify` | no module changes; all modules verified |
| Coverage | 80.9% total |
| `staticcheck ./...` | clean |
| `shellcheck -x` over tracked scripts | clean |
| `govulncheck ./...` | exit 3; only the three known deferred standard-library findings |
| Native fixture (revised) fresh `-noreset`/plain and same-server repetitions | pass (20/20, 20/20, 20 same-server, 3 exact) |
| Controlled display loss (owned Xvfb killed before a new scroll) | post-loss command 503 `unavailable`, health 200, ready 503, new lease 503, no false success; SIGTERM exit 1 because cleanup was unconfirmed, requiring supervisor reset |
| Live v2 SDK smoke | pass; capabilities, lease binding, geometry, scroll, replay, mixed batch, outcome, release, post-release, SIGTERM 0; 7 button presses and one replay log event |

### Remaining limitations

- GitHub CI for this unpublished candidate is pending; R16 remains PENDING until
  the maintainer publishes and the reviewer confirms both `build` and
  `native-x11` on the exact successor commit.
- `xvfb-run` is unavailable locally; the equivalent manual authenticated Xvfb
  was used and CI retains the `xvfb-run` job.
- The reset-race SIGSEGV from RobotGo when `XOpenDisplay` fails after a
  successful XGB probe is a pre-existing library limitation; it is avoided in
  tests by the keeper/`-noreset` lifecycle and is not treated as scroll success.
  Controlled loss before dispatch fails closed as above. A mid-CGO display kill
  may terminate the process and requires supervisor reset; no recovery or retry
  is added.
- Native arm64, real VDI/browser/DPI and CROWler conversion remain deferred to
  later packages. Known Go 1.26.11 advisory risk remains OPEN/DEFERRED.

## D03 native focus observation and guards

This section records the bounded native focus observation and pre-dispatch focus
guard increment on top of the published D02-R baseline. It does not alter the
earlier C01–C04, D00, D02 or D02-R evidence.

| Item | Value |
|---|---|
| Reviewed baseline | `6c34336db43b96df987855bd6893b254504aafcb` (`develop`) |
| Toolchain | Go 1.26.11, `GOTOOLCHAIN=local`; pins and modules unchanged |
| Isolated workspace | `/media/data/opencode/rbee/d03-focus-6c34336-20261216` |
| Test count | 457 top-level tests, 325 subtests, 0 skipped |
| Total coverage | 77.9% (tagged native fixture coverage is separate; native package default coverage 9.9%) |

### Contract and native behavior

- `GET /v2/focus` is read-only, requires `desktop.read` and the configured
  desktop grant, rejects query strings and bodies, does not require a lease, and
  consumes one native work unit on the shared serial queue and command
  concurrency slots.
- The observer uses one short-lived authenticated XGB connection with checked
  root `GetGeometry` (origin `0,0`, positive dimensions, same root),
  `GetInputFocus`, `GetWindowAttributes` and `TranslateCoordinates`, plus one
  bounded confirmation pass over focus, root geometry, window attributes,
  window geometry and translated bounds.
- `known` requires a viewable `InputOutput` window on the observed root and
  reports its inner content rectangle in root pixels, including negative or
  partly offscreen bounds. `none` is X11 focus `None`. `PointerRoot`, root,
  unviewable/non-client windows and changing windows report `unknown`. Target
  window races are healthy `unknown`; transport, setup or root failures return
  `unavailable` and fault the executor.
- Focus tokens are process-local HMAC values bound to instance, desktop, the
  observed state/window/bounds tuple, geometry generation and revision.
  Unchanged observations retain the token; any observed state, window, bounds or
  generation change invalidates old tokens, including A→B→A. The executor keeps
  only the single current observation tuple, clears it on fault and keeps no
  token registry or historical window IDs. Focus tokens are returned only to
  authorised `desktop.read` focus clients and are never logged; raw window IDs
  are neither returned nor logged.
- Optional `expected_focus` guards are v2-only on `type`, `keyTap`, `click` and
  `right_click`, with a 64-character lowercase hexadecimal token shape. They are
  rejected on `moveMouse`, `scroll`, v1, unsupported backends and malformed
  tokens. Guard checks run on the serial worker before each relevant native
  call; targeted `click`/`right_click` checks before the move and again before
  the click. Context/lease loss after a blocking read wins first, then stale
  geometry, then stale focus; display loss faults through unavailable, and
  cancellation/timeout retain their typed paths.
- Stale focus returns stable `stale_focus` (409 for a single command; failed
  batch item with skipped suffix and overall typed outcome). Effect is
  `not_started` before input or `partial` after a dispatched prefix, including
  `completed == 0` for a prevented click after a successful targeted move.
- Guard work cost is the existing logical cost plus one unit for a single-step
  command and plus two units for a targeted `click`/`right_click`. Replays and
  coalesced duplicates are not charged again; request fingerprints preserve
  historical unguarded encodings while separating guarded tokens.
- `GET /v2/capabilities` advertises `focus_observation` and `focus_guard` (guard
  never without observation). SDK capabilities reject incoherent flags; focus
  responses validate identity, bounds, state and optional token shape without
  echoing bad tokens; descriptor-bound clients validate desktop/instance for
  focus, geometry, capabilities and bound lease lifecycle responses.

### Validation executed

All commands used Go 1.26.11 with `GOTOOLCHAIN=local` in the isolated workspace.

| Command | Result |
|---|---|
| `go version` and `go env GOVERSION GOOS GOARCH CGO_ENABLED` | `go1.26.11 linux amd64 1` |
| `gofmt -l cmd internal pkg integration` | clean |
| `go mod tidy` and `go mod verify` | no module changes; all modules verified |
| `go test -count=1 -v ./...` | pass; 457 top-level tests, 325 subtests |
| `go test -race -count=1 ./...` | pass |
| `CGO_ENABLED=0 go test -count=1 ./...` | pass |
| `go vet ./...` and `CGO_ENABLED=0 go vet ./...` | pass |
| `go build ./...` and `./autobuild.sh all` | pass; `./bin/rbee` |
| `go test -count=1 -coverprofile=... ./...` | pass; 77.9% total statements |
| `go test -race -count=20 -timeout=15m ./internal/executor ./internal/server ./integration ./pkg/client ./internal/ratelimit` | pass |
| `staticcheck ./...` | clean |
| `shellcheck -x` over tracked scripts | clean |
| `govulncheck ./...` | exit 3; only the three known deferred standard-library findings (`GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049`); no new reachable finding |
| Exact native invocation under owned authenticated Xvfb | pass; `TestNativeX11Fixture` and `TestNativeX11FocusFixture` |
| Native repetitions on final code | pass; 20/20 fresh owned authenticated Xvfb servers and 20/20 same-server `-noreset` repetitions for both fixtures |
| Live v2 SDK smoke on owned Xvfb | pass; capabilities, lease binding, geometry, pointer move, known focus token, guarded type and replay, focus change to second owned window, stale guarded type/click with no extra key/button events, fresh guarded type/click events, release, post-release rejection and focus read, SIGTERM exit 0 |
| Controlled display loss before a guarded command | post-loss guarded command 503 `unavailable`/`not_started`, health 200, ready 503, new lease 503, no false success; SIGTERM exit 1 because cleanup was unconfirmed, requiring supervisor reset |

Native latency/descriptor observation on the exact final fixture run (10
samples): info median 150.657µs, p95 175.995µs; focus median 383.66µs, p95
1.083793ms; `/proc/self/fd` count 15 before and 15 after. Fresh and same-server
repetition runs also logged bounded per-observation latency and no file
descriptor growth beyond the test's tolerance.

### Patch and applied-tree validation

The increment was generated from the isolated workspace against
`6c34336db43b96df987855bd6893b254504aafcb` with
`git diff --binary --full-index --no-ext-diff`, including new focus source and
test files. It was validated with `git apply --check` and applied to a fresh
clone of that baseline; the applied tree passed the full, race, CGO-free and vet
checks and matched the workspace source set. No commit, tag, push or publication
was performed; the original checkout remained unmodified at the baseline.

### Limitations and deferred gates

- GitHub CI and CodeQL for this unpublished candidate are pending; publication
  must confirm both `build` and `native-x11` jobs on the exact successor commit.
- `xvfb-run` is unavailable in the local validation environment, so an equivalent
  manually owned authenticated Xvfb with `-noreset -nolisten tcp` was used. CI
  retains the `xvfb-run` job and its filter now covers both native fixtures.
- Native arm64 CGO input, a real VDI/browser/DPI fixture and CROWler changes were
  not executed and remain deferred. Known Go 1.26.11 advisory risk stays
  OPEN/DEFERRED.
- An external focus or window change between the final serial-worker
  observation and the OS input call cannot be eliminated; the bounded
  confirmation pass reduces observation races but X11 provides no transaction
  with input dispatch. Focus observation remains limited to one root and input
  focus and never exposes titles, URLs, selection or window enumeration.
- A mid-CGO display kill remains able to terminate the process and requires
  supervisor reset; no production reconnect or keepalive is added.

## D04 private management transport and security hardening

This section records the bounded TCP admission, validated future private bind
policy, descriptor-safe secret loading, lifecycle integration and isolated
end-to-end TLS/mTLS qualification on top of the published D03 baseline. It does
not alter the earlier C01–C04, D00, D02, D02-R or D03 evidence. The shipped CLI
still refuses `server.allow_remote=true`; this is not remote activation.

| Item | Value |
|---|---|
| Reviewed baseline | `bfd9ecbdda52bfbdf90a36a035614845e4f09d4a` (`develop`) |
| Baseline CI | GitHub Actions run `49882661791` completed `success` on `bfd9ecb`: `build` job `153722173253` and `native-x11` job `153722173953` both `success` |
| Toolchain | Go 1.26.11, `GOTOOLCHAIN=local`; RobotGo v0.110.8, XGB v0.10.0, x/image v0.38.0; no new dependencies |
| Isolated workspace | `/media/data/opencode/rbee/d04-bfd9ecb-20261216` |
| Ordinary test count | 490 top-level tests, 454 subtests, 1 conditional skip in the default loopback run (the private-namespace test is executed separately below) |
| Ordinary coverage | 78.5% total statements (tagged native fixture coverage is separate; default native package 9.9%) |

### Implementation summary

- `internal/netpolicy` is the shared intended/actual bind policy. Loopback
  IPv4/IPv6 (including canonicalised IPv4-mapped forms) and `localhost` are
  accepted for loopback operation. Non-loopback listeners require
  `server.allow_remote=true`, TLS, and an explicit numeric RFC1918 IPv4 or IPv6
  ULA literal; wildcard/unspecified, broadcast, multicast, link-local/IPv6
  zone-bearing, public non-private and DNS hostnames are rejected. Unknown modes
  are rejected independently; `local_token` requires loopback plaintext and
  cannot be combined with `allow_remote`.
- `security.ValidateBindTarget` validates the intended host before any socket;
  `security.ValidateBind` verifies the actual bound TCP address and closes the
  listener on mismatch. The shipped CLI keeps `startupPolicyError` refusing
  `server.allow_remote=true` for all profiles/config/env/flag paths; no bypass
  flag, environment escape hatch, hidden build tag or production constructor was
  added.
- `server.max_connections` (`RBEE_SERVER_MAX_CONNECTIONS`, default 128, range
  1..4096) is validated with checked config/env parsing and added to the example
  config. The raw TCP listener (`cmd/rbee/listener.go`) reserves one slot before
  `Accept`, wraps connections before TLS, releases exactly once on
  Close/Accept-error/TLS failure/shutdown, wakes blocked accept/capacity waiters
  on Close and keeps excess clients in the OS backlog without waiter goroutines.
  Handler concurrency, native queue and TLS/HTTP limits remain separate.
- Go 1.26.11 `http.Server` through `tls.NewListener` + `Serve` negotiates
  HTTP/1.1 with empty ALPN (no HTTP/2 advertisement) and bounds TLS handshakes by
  the minimum positive of `ReadHeaderTimeout`, `ReadTimeout` and `WriteTimeout`.
  The existing timeout constraints were kept with checked duration arithmetic,
  and `server.write_timeout` now also covers `server.read_timeout +` the
  detached lease-release upper bound `execution.command_timeout +
  execution.cleanup_timeout + 100ms` cancellation grace.
- `serve` tracks HTTP connection state: on shutdown it closes new/handshaking
  and idle sockets, closes the listener (waking blocked accepts/waiters), drains
  active handlers/native work within budget and never forcibly interrupts a CGO
  call. Cleanup remains after native quiescence with its independent deadline.
- Startup now validates remote-refusal policy, credentials, authentication and
  TLS material before creating the serial worker/listener, validates intended
  host before bind, verifies actual bind and closes on failure; listener accept
  errors release reserved slots.
- `internal/security` opens secret/private-key material on Linux with
  `O_NONBLOCK|O_CLOEXEC|O_NOCTTY` and validates the same opened descriptor via
  `fstat` before bounded reads (1 MiB credentials, 4 MiB certificate/key/CA,
  including files growing after stat). FIFOs, symlinks to FIFOs, directories,
  sockets, devices, dangling symlinks and pre-stat-to-open path swaps are
  rejected promptly; trusted secret-manager symlinks to restricted regular files
  continue to work. Non-Linux secret reads fail closed. No production secret
  content is printed or logged.
- The SDK remains on its secure default direct transport (no environment proxy,
  no redirects, TLS verification enforced, plaintext only loopback). A
  caller-supplied `HTTPClient`/RoundTripper is documented as a trusted boundary
  that can bypass those internal assurances; migration/operations guidance
  requires the secure default or an independently verified equivalent for
  management traffic.

### Test-case matrix

| ID | Result | Evidence |
|---|---|---|
| T01 | PASS | Baseline `bfd9ecb` clean; run `49882661791` both jobs `success`; Go 1.26.11; isolated clone from baseline with no historical patch reapplied. |
| T02 | PASS | `TestD04ShippedCLIRefusesRemoteForAllProfilesAndPaths`; live shipped binary `run-cli-checks.sh` config/env/flag paths for `local_token`, `tls_token`, `mtls` exit 1 with selected port closed. |
| T03 | PASS | `TestDefaults`, `TestMaxConnectionsDefaultsAndPrecedence`, `TestEnvironmentErrors` overflow, validation cases zero/negative/4097; example config loads with 128. |
| T04 | PASS | `internal/netpolicy` `TestValidateHostPolicy`/`TestValidateTCPAddrPolicy`; `security` `TestValidateBind`/`TestValidateBindTarget`; config validation matrix covers loopback IPv4/IPv6/mapped, RFC1918, ULA, wildcard, public, multicast, broadcast, link-local/zone, invalid mode and TLS false. |
| T05 | PASS | `TestD04ListenBoundRejectsMismatchAndClosesListener`: intended DNS rejected before listen; mismatched wildcard actual listener rejected and closed. `TestValidateHostPolicy` rejects DNS/wildcard. |
| T06 | PASS | `TestD04TLSAndMTLSHandshakeMatrix/tls_token`, `/wrong_san_server`, `/expired_server_cert`; wrong CA, plaintext-to-TLS and remote plaintext SDK refusal; `TestD04ProtocolNegotiationStaysHTTP11`. |
| T07 | PASS | `TestD04TLSAndMTLSHandshakeMatrix/mtls`: mapped cert works; absent/untrusted/expired/wrong-EKU fail at handshake; unmapped cert reaches HTTP 401 and bearer fallback is rejected; zero native input on denials. Existing mTLS integration tests also pass. |
| T08 | PASS | `TestD04LoadTLSConfigRejectsBadMaterialsAndRedactsMarker`; existing profile/credential tests; live `t08-*` shipped-binary checks for missing/malformed/FIFO credentials, missing/mismatched/malformed key, empty/malformed CA, bad key mode all exit 1 with port closed and no key/CA marker leaked. |
| T09 | PASS | Existing `pkg/client` tests `TestNewRejectsInvalidConfig`, `TestInternalTransportDisablesProxy`, `TestExecuteRejectsRedirectWithoutFollowing`, `TestProvidedHTTPClientRedirectsAreDisabled`, `TestNewTLSConfig`, `TestExecuteWithTLSConfig`, `TestMTLSClientPresentsCertificate`; new private plaintext SDK refusal assertions. |
| T10 | PASS | `TestD04TLSAndMTLSHandshakeMatrix/tls_token` keyboard-only principal 403 before click; `TestD04TwoDesktopsIsolationAndContention` wrong desktop 403 before backend input; existing authorization/forwarded-header tests pass. |
| T11 | PASS | `TestD04BoundedListenerCapsAcceptedConnections` and `TestD04ConnectionCapWithLoopbackTLSAndMTLSProfiles`: max 2, third TCP connect entered OS backlog while accepted=2 active=2 handler max=2, no waiter goroutine growth; only accepted after slot release. |
| T12 | PASS | `TestD04TLSHandshakeTimeoutAndInvalidHandshakesReleaseSlot`: stalled ClientHello closed by Go handshake deadline (short test config), repeated invalid handshakes release single slot, subsequent valid TLS works; `TestD04BoundedListenerCloseAcceptErrorsAndIdempotentRelease` covers repeated Close/idempotency. |
| T13 | PASS | `TestD04SlowHeadersBodyOversizedHeaderAndIdleKeepalive`, `TestD04OversizedBodyAndHeaderOverTLSAreBounded`, plus existing declared/streamed/trailing body limit tests; slow header/body, 431 header and 413 body release slots and subsequent valid client works. |
| T14 | PASS | `TestD04PersistentConnectionCountsOnceAndLeaksNoSlot` (3 keepalive requests accepted=1 active=1; abrupt reset releases); `TestD04RepeatedListenerShutdownNoDescriptorOrGoroutineLeak` 20 cycles fds 7→7, goroutines 2→2; protocol remains HTTP/1.1. |
| T15 | PASS | `TestD04BoundedListenerCloseAcceptErrorsAndIdempotentRelease` (capacity waiter woken, blocked inner Accept woken, accept error reservation released, no polling); `TestD04ListenBoundRejectsMismatchAndClosesListener`; existing `TestServeReturnsServeError`. |
| T16 | PASS | `TestD04ShutdownWithIdleAndHandshakingSockets` (2/2 slots idle+handshaking closed promptly, events begin/wait/cleanup, cleanup context valid); `TestD04ShutdownDrainsActiveHandlerWithoutClosingItEarly`; 20-cycle repeat. |
| T17 | PASS | Existing `TestShutdownCancelsActiveCooperativeJob`, `TestShutdownDrainsQueueAndCleanupRunsLast`, `TestNonCooperativeCleanupFailsReleaseClosed`, `TestShutdownDuringCleanupDoesNotStartSecondCleanup`, `TestConcurrentReleaseCleanupFailureIsConsistent`, `TestCleanupDeadlineRejectsLateNilReturn`, `TestReleaseWaitsForCleanupBeforeNewOwner` all pass and remain fenced/serialised. |
| T18 | PASS | `TestD04ControlLivenessUnderNativeSaturationAndTCPExhaustion`: control succeeds on established authenticated TLS connection with native handler slot occupied; new connection times out while TCP cap 2/2 saturated and succeeds after slot release. Existing control-budget tests pass. |
| T19 | PASS | `TestSecretFileRejectsFIFOWithBoundedSubprocess` direct FIFO and symlink-to-FIFO children exit quickly with non-regular rejection, never block/kill; `TestSecretFileDescriptorValidationAfterPreStatReplacement` proves pre-stat regular then swap to FIFO is rejected via fstat; live FIFO credentials startup check. |
| T20 | PASS | `TestSecretFileRejectsNonRegularEmptyOverlargeAndPermissions` (directory, Unix socket, `/dev/null` symlink/device, dangling symlink, empty, sparse 1 MiB+1, permissions); `TestSecretFileTrustedRegularSymlinkWorks`; `TestSecretFileGrowAfterStatIsBounded`. |
| T21 | PASS | Existing token/mTLS credentials/digest/duplicate-key tests and `TestLoadTokenAuthenticatorFileErrors`; `TestNewTLSConfig` malformed/missing cert/key/CA; new `TestD04LoadTLSConfig...` mismatched key pair/malformed PEM/bad CA; bounded reads retain semantics. |
| T22 | PASS | `TestD04TwoDesktopsIsolationAndContention`: distinct desktop/instance IDs, two engines contend on `vdi-a` (409 lease_conflict), engine1 operates `vdi-b` independently while A is leased, wrong desktop 403 and foreign lease 409 with zero cross-desktop native input. |
| T23 | PASS (isolated netns) | `TestD04PrivateNetworkTransportOutsideLoopback` executed inside `unshare -Urn` with dummy interface `10.77.0.1/24` and `fd77::1/64`: `tls_token` and `mtls` both pass over RFC1918 IPv4 and IPv6 ULA with no host port mapping or public ingress, ephemeral PKI/credentials, fake desktop and owned teardown. Reproducer script: `/media/data/opencode/rbee/evidence/d04/final-validation/run-private-network.sh`; log `private-network.log`. |
| T24 | PASS | `TestD04TransportFocusGeometryGuardsScrollAndWorkCosts`: TLS end-to-end capabilities/focus/geometry, guarded type cost 2, stale focus 409 no input, targeted guarded click cost 3, scroll cost 2/detents, oversized scroll 400 no charge/input, mixed batch click+scroll+guarded type cost 4 and order, v1 disabled 404. |
| T25 | PASS | `TestD04ResponseLossReplayConflictAndCoalescing`: raw authenticated request response dropped after native start, outcome reconciled and SDK replay returns completed with exactly one click and one charge; different body/lease conflicts; two concurrent duplicates coalesce to one click/charge. Existing replay/expiry/conflict tests pass. |
| T26 | PASS | `TestD04RestartInvalidatesIdentityLeaseFocusTokenAndOutcome`: restarted instance ID differs, old outcome 404 without auto-retry/input, old bound client identity protocol error, old lease rejected 409, old focus token stale_focus 409 before input, fresh focus token token differs and guard works. |
| T27 | PASS | `TestD04LogsRedactBearerFocusTextWindowIDAndKeyMarkers` with JSON debug logs and dummy markers: no valid/wrong bearer, focus token, typed text, raw window ID, lease ID or private-key marker in logs; audit/debug events still emitted. |
| T28 | PASS | Exact `go test -count=1 -tags nativex11 -run '^TestNativeX11(Focus)?Fixture$' -v ./internal/desktop/native` under owned authenticated Xvfb `-noreset -nolisten tcp` passed both fixtures without changing keeper/strict assertions. Log `native/exact-go-test.log`. |
| T29 | PASS | Full/race/CGO-free/vet/build/autobuild/module verify/repeated race20/staticcheck/shellcheck pass; Windows amd64 and linux/arm64 no-CGO cross-builds pass; 20-cycle listener shutdown fds 7→7 goroutines 2→2; race20 pass. |
| T30 | PASS | One incremental patch generated against `bfd9ecb`, applied with `git apply --check`/`git apply` to a fresh baseline clone; file hashes match; applied tree passes full/race/CGO-free/vet/build/module verify. Existing CI YAML retained and YAML-parsed valid. |

### Validation executed

All commands used Go 1.26.11 with `GOTOOLCHAIN=local` in the isolated workspace:

| Command | Result |
|---|---|
| `go version` and `go env GOVERSION GOOS GOARCH CGO_ENABLED` | `go1.26.11 linux amd64 1` |
| `git diff --check` and `gofmt -l cmd internal pkg integration` | clean |
| `go mod tidy` and `go mod verify` | no module changes; all modules verified |
| `go test -count=1 -v ./...` | pass; 490 top-level tests, 454 subtests, 1 conditional skip (private-netns gated) |
| `go test -race -count=1 ./...` | pass |
| `CGO_ENABLED=0 go test -count=1 ./...` | pass |
| `go vet ./...` and `CGO_ENABLED=0 go vet ./...` | pass |
| `go test -race -count=20 -timeout=15m ./cmd/rbee ./internal/security ./internal/executor ./internal/server ./integration ./pkg/client ./internal/ratelimit` | pass |
| `go build ./...`, `./autobuild.sh all`, Windows amd64 CGO=0 and linux/arm64 CGO=0 builds | pass |
| `go test -count=1 -coverprofile=... ./...` | pass; 78.5% total statements |
| `staticcheck ./...` | clean (staticcheck 2025.1.1 / 0.6.1) |
| `shellcheck -x` tracked scripts | clean (0.10.0) |
| `govulncheck ./...` | exit 3; only known deferred standard-library findings `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049`; no new reachable finding (govulncheck v1.1.4) |
| Live isolated private-network qualification | pass; tls_token + mTLS over `10.77.0.1` and `fd77::1` inside `unshare -Urn` |
| Native fixture invocation | pass; both fixtures under owned authenticated Xvfb |
| Shipped binary CLI/startup checks | pass; 9 remote-refusal cases, 9 startup-material failure cases with closed ports, redaction, valid startup/health/SIGTERM exit 0 |

Measured listener/shutdown evidence:
- connection cap test: third TCP connect succeeded in the OS backlog while
  `accepted=2`, `active=2`, handler peak `max=2`; third handler started only
  after slot release;
- 20-cycle shutdown repetitions: file descriptors `7` before/after, goroutines
  `2` before/after;
- lease-release validation formula: `command_timeout + cleanup_timeout + 100ms`
  (default 15.1s), checked against write timeout with overflow rejection;
- Go TLS handshake bound verified as minimum positive of
  `ReadHeaderTimeout/ReadTimeout/WriteTimeout` (short test config released
  stalled handshake and invalid handshakes).

### Recorded validation first-attempt failures

The following failures occurred during development/validation and were fixed
and rerun; none were suppressed:
- Initial D04 transport test run had harness/expectation defects: raw TLS test
  helper omitted `ServerName`; oversized-header test payload was below Go's 4 KiB
  header slack; wrong-SAN/expired checks counted the startup probe `Info`
  operation as native input; old bound-client restart check targeted the stopped
  server URL; TCP-cap test counted the health connection in cumulative accepted
  count; timed-out third client needed idle-connection cleanup before asserting
  release. Tests were corrected and rerun; production code did not need a fix
  from these failures.
- First final-matrix rerun failed `TestD04BoundedListenerCapsAcceptedConnections`
  (and the same ordering assumption in the profile-cap test under race/coverage)
  because two concurrent handlers can start in either order; tests now compare
  the started-ID set. Full matrix rerun passed cleanly.
- No production implementation defect was found by these test failures; the
  final candidate and applied-tree matrix are green.

### Patch and applied-tree validation

The increment was generated from the isolated workspace against
`bfd9ecbdda52bfbdf90a36a035614845e4f09d4a` with
`git diff --binary --full-index --no-ext-diff`, including new policy, listener,
test and documentation files. It includes no secrets, logs, binaries or
temporary files. It was validated with `git apply --check` and applied to a
fresh clone of that baseline; the applied tree's changed-file hashes match the
isolated workspace and it passed full, race, CGO-free, vet, build, module
verification and the relevant new D04 tests. No commit, tag, push or publication
was performed; the original checkout remained unmodified at the baseline.

### Limitations and deferred gates

- External CI and CodeQL for this successor candidate remain PENDING until the
  maintainer publishes; run `49882661791` applies to baseline `bfd9ecb`, not
  this patch. GitHub build and native-X11 jobs must pass on the successor before
  D05.
- Production remote access remains prohibited. The shared future private-bind
  policy and isolated netns qualification do not enable remote listeners; the
  shipped CLI still refuses `server.allow_remote=true` and later activation
  requires separate review/approval and deployment gates.
- `xvfb-run` was unavailable locally; the documented equivalent owned
  authenticated Xvfb with `-noreset -nolisten tcp` was used. CI retains its
  `xvfb-run` job and existing mandatory checks.
- Native arm64 CGO input, real VDI/browser/DPI qualification, CROWler changes
  and D05+ work were not executed. Known Go 1.26.11 advisories remain
  OPEN/DEFERRED. Only HTTP/1.1 is negotiated on TLS in this revision; no
  HTTP/2 feature was added.
- Private-network qualification used a test-owned user/network namespace with a
  dummy private interface and no host port mapping or public ingress; it is a
  development qualification, not a production deployment approval.

## D05 observability and supervised recovery

This section records the optional bounded metrics, periodic idle display probe,
geometry admission accounting correction, redacted lifecycle/fault events,
supervisor runbook and validation on top of the published D04 baseline. Earlier
C01–C04, D00, D02, D02-R, D03 and D04 sections remain historical evidence.

| Item | Value |
|---|---|
| Reviewed baseline | `5018a13d629c567e58ca874bd4a915180f357cd3` (`develop`, `feat: add bounded TCP admission and harden private transport policy`) |
| Baseline CI | GitHub Actions run `49913679630` completed `success` on `5018a13`; `build` and `native-x11` jobs both `success` |
| Toolchain | Go 1.26.11, `GOTOOLCHAIN=local`; linux/amd64, CGO=1 |
| Dependency pins | RobotGo v0.110.8, XGB v0.10.0, x/image v0.38.0; no module/toolchain changes; `go mod verify` passes, `go mod tidy` produces no diff, module graph 133 edges |
| Isolated workspace | `/media/data/opencode/rbee/d05-observability-5018a13-20261217` |
| Original checkout | Clean before and after; never modified; no staging or commits in the original checkout |
| Ordinary test count | **531 top-level pass, 1 conditional skip, 0 fail; 500 subtests pass** (532 top-level total; 1 skip is the private-namespace-gated D04 transport test) |
| Ordinary coverage | **79.8% total statements** (ordinary loopback tests; tagged native fixture coverage is separate) |
| Conditional private-netns run | `TestD04PrivateNetworkTransportOutsideLoopback` **1 top-level pass, 4 subtests pass, 0 skip** inside `unshare -Urn` with RFC1918 IPv4 and IPv6 ULA dummy interfaces; coverage is reported by the ordinary runs, not inferred from this single-test run |
| Native tagged run | Exact fixture command **2 top-level tests pass, 2 subtests pass, 0 skip**; native package tagged coverage **60.5%**; 20/20 fresh owned Xvfb and 20/20 same-server repetitions pass |
| Govulncheck | Exit 3: only the three known deferred standard-library findings `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049`, all fixed in Go 1.26.12; no new reachable finding. This is not a clean-scan claim; the pins remain closed at Go 1.26.11. |

### Implementation summary

- Added `internal/metrics`: per-executor collector with fixed-size arrays (no
  global singleton), fixed family/label enums and histogram buckets, and a
  Prometheus text exposition 0.0.4 renderer. No request payload, credential,
  token, desktop/instance/lease identifier, path, raw error or dynamic label is
  representable. The fixed schema has 28 families, 203 series, 259 exposition
  lines in ordinary format, typical 17.2 KiB payloads and a defensive `<256 KiB`
  render guard. Snapshot copies executor gauges and collector state under locks,
  then releases all locks before rendering/writing response bytes.
- Added `observability.enable_metrics` / `RBEE_OBSERVABILITY_ENABLE_METRICS`
  default `false`; old configurations load disabled. Added strict JSON rejection
  for `null`/non-boolean switches and `null` observability objects; malformed and
  overflow duration handling remains strict. Updated `configs/rbee.example.json`
  and configuration documentation.
- Added optional `GET /metrics` on the existing management listener only when
  enabled. It shares pre-auth admission and the TCP connection cap, uses the
  active `local_token`, `tls_token` or `mtls` profile, requires explicit
  `metrics.read` plus desktop grant, rejects query strings/bodies/other methods,
  and uses a separate 2-handler scrape budget with fixed 2/s burst 2 per-principal
  and 5/s burst 5 global rate limits. It requires no lease, never calls the
  backend, charges no native work and creates no request outcome record; it
  remains available while faulted or draining. Successful responses are
  `text/plain; version=0.0.4; charset=utf-8` under the common security headers.
- Added `desktop.probe_interval` / `RBEE_DESKTOP_PROBE_INTERVAL` default `15s`;
  `0s` disables periodic probing only and the startup probe remains mandatory;
  legal non-zero range is `1s..10m`. A non-blocking scheduler offers at most one
  uncommitted maintenance job on the serial worker only when `ready` and idle
  (empty queue, no active job, no release/cleanup, no lease or valid unexpired
  leased idle state). Starting, busy, releasing, cleanup, draining, faulted and
  invalid-lease ticks skip without backend calls or logs. The probe calls only
  `Info`, never mutates lease/focus/token/input/request state, updates
  geometry/probe age only while current, preserves a healthy desktop on
  cooperative stop cancellation during shutdown/release, and uses existing
  fault/fence machinery for genuine failure, timeout or non-cooperative calls.
- Corrected geometry admission accounting in `runGeometryJob`: pre-cancelled
  contexts are rejected before job-context creation and child-context checks are
  repeated under the executor lock before charging/queueing, matching focus
  admission. Accepted jobs remain charged and consume one geometry work unit.
- Instrumented authoritative accounting points: accepted jobs/work at enqueue
  admission after atomic charge; terminal status/effect/duration once at
  `commitJobLocked`; lease transitions at lock-protected state changes; cleanup
  results at cleanup job commit; maintenance probe results/skips separately;
  actual fault transitions once; request replay/conflict counters at duplicate
  detection. Queued cancellation records no duration; late fenced returns cannot
  double-count or update geometry/age.
- Added bounded redacted `executor state transition` lifecycle/fault slog events
  with fixed `from`, `to` and `reason` fields in both JSON and text formats. They
  emit once per actual transition, fault transitions are error-level without
  duplicate logs/raw backend errors, and successful periodic probes emit no
  per-tick logs. Added the full metrics reference and supervisor state/action
  runbook and updated README/configuration/operations/security/architecture/
  desktop/api/migration/release-notes documentation while preserving historical
  sections.

### T01–T32 evidence matrix

| ID | Result | Named tests and evidence |
|---|---|---|
| T01 | PASS | Baseline `5018a13` clean; CI run `49913679630` `success` on that SHA for `build` and `native-x11`; Go 1.26.11/CGO=1; pins/module graph/verify/tidy logs in `final-validation/version.log`, `mod-verify.log`, `mod-tidy.log`, `mod-diff-after-tidy.log`. |
| T02 | PASS | Defaults, example config and old config disabled metrics/probe default: `TestObservabilityAndProbeDefaults`, `TestExistingConfigLoadsMetricsDisabledAndProbeDefault`, `TestExampleConfigContainsObservabilityDefaults`, existing `TestDefaults`/`TestExampleConfig`. |
| T03 | PASS | File/env precedence, 0s/1s/10m acceptance and invalid ranges/overflow: `TestObservabilityFileAndEnvironmentPrecedence`, `TestProbeIntervalValidation`, `TestObservabilityEnvironmentErrors`. |
| T04 | PASS | Strict null/unknown/duplicate/overflow JSON: `TestObservabilityStrictJsonValidation`, existing strict config/credential tests, example config validation. |
| T05 | PASS | Fixed schema/families/labels/histograms, zero-valued fixed series, independent collector instances and bounded payload: `TestRenderFixedSchemaFamiliesAndHistogramSemantics`, `TestCollectorInstancesAreIndependentAndBoundsAreFixed`, `TestRenderBoundedLabelsAndZeroValues`, `TestNilCollectorMethodsAreSafe`; `docs/metrics.md`. |
| T06 | PASS | Accounting at authoritative admissions/commit/lease mutation, queued cancellation and late fence no double-count: `TestExecutorMetricsAccountingAndQueuePeak`, `TestQueuedCancellationMetricsAreCountedOnceWithoutDuration`, `TestFencedLateReturnDoesNotDoubleCountMetrics`. |
| T07 | PASS | `/metrics` absent/404 by default: `TestMetricsDisabledByDefaultIsNotFound`, `TestD05MetricsEndpointProfilesAndAuthorization/metrics_disabled_default`; live smoke enabled route; config docs. |
| T08 | PASS | Active profiles plus explicit `metrics.read` and desktop grant (token + certificate provisioning, bearer/TLS/mTLS): `TestMetricsRequiresAuthenticationScopeAndDesktopGrant`, `TestD05MetricsEndpointProfilesAndAuthorization/{local_token,tls_token,mtls}`, `TestMetricsReadScopeIsProvisionableForTokensAndCertificates`, existing credential loader tests. |
| T09 | PASS | Method/query/body rejection and auth-context guard: `TestMetricsRejectsMethodQueryAndBody`, `TestMetricsRequiresAuthenticatedContextIfCalledDirectly`. |
| T10 | PASS | No lease/native call/work charge/request record/mutation and redaction: `TestMetricsNoSideEffectsRedactionAndFixedSchema`, `TestMetricsAccessibleUnderNativeSaturationAndWhenFaultedOrDraining/faulted` request-ID check, live smoke asserts payload excludes tokens/desktop/instance/lease IDs. |
| T11 | PASS | Accessible while native handlers saturated, faulted and draining through completed cleanup: `TestMetricsAccessibleUnderNativeSaturationAndWhenFaultedOrDraining` (all three subtests), controlled display-loss live metrics while faulted. |
| T12 | PASS | Separate small scrape rate and concurrency budgets, shared preauth/TCP: `TestMetricsBudgetIsSmallIndependentAndBounded`, `TestMetricsBudgetIsIndependentOfNativeWork`, `TestMetricsPreAuthAndRateAdmission`, `TestMetricsHasSeparateSmallConcurrencyBudget`, `TestD05PeriodicIdleProbeWiringAndMetrics`/live TCP gauges; existing D04 listener cap tests. |
| T13 | PASS | Bounded fixed payload measured in test/live: 17,218 bytes/259 lines/203 series test; 17,260 bytes/259 lines live; 256 KiB render guard test; lazy snapshot render after unlock exercised while native work blocked. |
| T14 | PASS | Geometry pre-cancel/lock-cancel zero charge/queue and accepted charge: `TestGeometryReadChargesOnlyAcceptedReads`, `TestGeometryChargeRejectsReleasingLease`. |
| T15 | PASS | Probe default 15s/0s disable-periodic/startup always probed/ticker runs and stops: `TestObservabilityAndProbeDefaults`, `TestExistingConfigLoadsMetricsDisabledAndProbeDefault`, `TestMaintenanceProbeDisabledByZeroInterval`, `TestMaintenanceProbePeriodicTickerRunsAndStops`. |
| T16 | PASS | Idle eligible and valid leased-idle probe updates current geometry/age only, no lease/focus/token/input/request mutation: `TestMaintenanceProbeIdleUpdatePreservesLeaseFocusAndState`; live smoke leased-idle maintenance success. |
| T17 | PASS | Skip busy/releasing/cleanup/draining/faulted/starting/lease-invalid with fixed skip metrics: `TestMaintenanceProbeSkipsIneligibleStates`, `TestMaintenanceProbeSkipsFaultedState`; no backend call on skipped ticks. |
| T18 | PASS | Single-flight serial worker, no overlap/queued accumulation, serialised backend peak 1: `TestMaintenanceProbeSingleFlightAndSerialised` (skip reason `busy`, queue empty, one Info, max active 1). |
| T19 | PASS | Cooperative shutdown/release cancellation does not fault or update geometry/age: `TestMaintenanceProbeCooperativeStopCancellationDoesNotFault/{shutdown,release}`. |
| T20 | PASS | Genuine failure, cooperative/non-cooperative timeout fence, late return no geometry/age update and single terminal count: `TestMaintenanceProbeGenuineFailureAndTimeoutFault/{failure,timeout_noncooperative,timeout_cooperative}`. |
| T21 | PASS | Redacted JSON/text lifecycle/fault logs, no per-tick spam or duplicate fault logs: `TestMaintenanceProbeLoggingBoundedRedactedTextAndJson`, `TestD05LifecycleEventsRedactedInProcessLogs/{json,text}`; live log redaction check. |
| T22 | PASS | Composition wiring of config, executor probe/metrics logger, listener TCP stats, API route and client profiles: `TestD05PeriodicIdleProbeWiringAndMetrics`, `TestMetricsNoSideEffectsRedactionAndFixedSchema` TCP gauges, `TestD05MetricsEndpointProfilesAndAuthorization`; `cmd/rbee` helper composition mirrors `main`. |
| T23 | PASS | Repeated 20-scrape cycles fixed payload shape, fds 8→8, goroutines 5→5, avg 1,006.5 µs/max 2,071 µs: `TestD05RepeatedMetricsScrapesNoDescriptorOrGoroutineGrowth`. |
| T24 | PASS | Live loopback SDK smoke (real binary + owned Xvfb + 1s periodic idle probe + loopback local_token): capabilities, lease bind, leased-idle maintenance success before client work, geometry, targeted move/click, mixed move+scroll batch, replay, outcome identity, release, post-release 409, metrics after release; output `live/smoke-summary.json`, exit 0, log redaction markers absent. |
| T25 | PASS | Controlled display loss while idle: health 200, ready 503, lease acquisition 503, metrics faulted gauge 1 and `maintenance_probe_failure` 1, one error-level fault transition log, SIGTERM exit 1 requiring supervisor reset. Evidence `display-loss/state-summary.txt`, `rbee.log`, `metrics-before.txt`, `metrics-after.txt`. |
| T26 | PASS | Exact native fixture command under owned `-noreset -nolisten tcp` authenticated Xvfb: 2 top-level tests/2 subtests pass, native tagged coverage 60.5%, Info median 234.266 µs/p95 304.951 µs, focus median 516.013 µs/p95 1.639881 ms, fds 15→15; evidence `native/exact-go-test.log`, `native-cover-total.txt`. |
| T27 | PASS | Native repetitions: 20/20 fresh owned authenticated Xvfb servers and 20/20 same-server repetitions pass both fixtures; summaries `native/fresh-summary.log`, `native/same-summary.log`. |
| T28 | PASS | Private-netns conditional rerun: 1 top-level pass/4 subtests (IPv4 RFC1918 + IPv6 ULA, tls_token + mTLS), 0 skips; ordinary suite retains exactly 1 conditional skip; evidence `private-network.log`. |
| T29 | PASS with documented govuln risk | Full ordinary/race/CGO-free/vet/vet-CGO0/build/autobuild/mod verify/tidy/staticcheck/shellcheck/cross-build logs pass; repeated race `-count=20` passes; govulncheck exits 3 with only the three known deferred Go 1.26.11 standard-library findings, no new reachable finding. |
| T30 | PASS | Shipped CLI checks rerun against D05 binary: 9 remote-refusal config/env/flag cases and 9 startup material failure cases exit non-zero with closed ports; no key/CA marker leak; valid local_token startup health 200 and SIGTERM 0. Evidence `cli-checks.log`. |
| T31 | PASS | Documentation set updated and historical sections preserved: `README.md`, `configs/rbee.example.json`, `docs/{metrics,supervisor-runbook,configuration,operations,security,architecture,desktop,api,migration,release-notes,release-validation}.md`; markdown links checked by file inspection. |
| T32 | PASS | One incremental patch generated against `5018a13` with `git diff --binary --full-index --no-ext-diff` including new files; `git apply --check`/apply and independent fresh-clone applied-tree validation passed with matching changed-file hashes, full/race/CGO-free/vet/build/module/staticcheck/D05 checks; no commit/tag/push/merge/publication; external D05 report records hash/stat and checkout integrity. |

### Validation executed

All commands used Go 1.26.11 and `GOTOOLCHAIN=local` from the isolated clone
unless stated otherwise. Evidence is under
`/media/data/opencode/rbee/evidence/d05/final-validation/`.

| Command | Result |
|---|---|
| `go version` / `go env GOVERSION GOOS GOARCH CGO_ENABLED` | `go1.26.11 linux amd64 1` |
| `git diff --check` / `gofmt -l cmd internal pkg integration` | clean |
| `go mod verify` / `go mod tidy` | all modules verified; no module diff |
| `go test -count=1 -v ./...` | pass; 531 top-level pass, 1 conditional skip, 0 fail; 500 subtests pass |
| `go test -count=1 -coverprofile=... ./...` | pass; total statements 79.8% |
| `go test -race -count=1 ./...` | pass |
| `go test -race -count=20 -timeout=20m ./cmd/rbee ./internal/config ./internal/executor ./internal/metrics ./internal/ratelimit ./internal/security ./internal/server ./integration ./pkg/client` | pass (`RACE20_OK`) |
| `CGO_ENABLED=0 go test -count=1 ./...` | pass |
| `go vet ./...` / `CGO_ENABLED=0 go vet ./...` | pass (no diagnostics) |
| `go build ./...` / `./autobuild.sh all` | pass; `./bin/rbee` built |
| `CGO_ENABLED=1 go build -trimpath -o .../rbee-linux-amd64 ./cmd/rbee` | pass |
| Windows amd64 CGO=0 build / Linux arm64 CGO=0 build | pass |
| `staticcheck ./...` | clean |
| `shellcheck -x` over tracked `*.sh` | clean |
| `govulncheck ./...` | exit 3; only known deferred standard-library findings `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049`, all fixed in Go 1.26.12; no new reachable finding |
| Exact native fixture invocation under owned Xvfb (`go test -count=1 -tags nativex11 -run '^TestNativeX11(Focus)?Fixture$' -v ./internal/desktop/native`) | pass; 2 top-level tests/2 subtests; latency/fds as above |
| Native tagged coverage (`-coverprofile ... -cover`) | pass; `60.5%` native package statements |
| Native 20 fresh owned authenticated Xvfb servers | pass 20/20 (`fresh-summary.log`) |
| Native 20 same-server repetitions on owned `-noreset` Xvfb | pass 20/20 (`same-summary.log`) |
| `unshare -Urn` private-network rerun (`TestD04PrivateNetworkTransportOutsideLoopback`) | pass; 1 top-level/4 subtests; `private-network.log` |
| Live loopback SDK smoke (real binary, owned Xvfb, `live-smoke` Go program) | pass: `active_metrics_bytes=17260`, `active_metrics_lines=259`, `active_scrape_us=3045`, `after_scrape_us=1974`, `maintenance_success=1`, `lease_released=released`, `replay_metric=1`, `faulted=false`, `RBEE_EXIT=0` |
| Controlled display-loss live run | pass: `health_http=200`, `ready_http=503`, `lease_http=503`, faulted gauge `1`, `maintenance_probe_failure` count `1`, one fault transition log, `RBEE_EXIT=1` |
| Shipped CLI checks | pass: 9 remote-refusal cases, 9 startup-material failure cases, valid startup health 200/SIGTERM 0 (`cli-checks.log`) |
| Repeated 20-scrape descriptor/goroutine test | pass log: payload 17,218 bytes, 259 lines, 203 series; fds 8→8; goroutines 5→5; avg scrape 1,006.5 µs; max 2,071 µs |
| Native fixture log measurements | Info median 234.266 µs/p95 304.951 µs; focus median 516.013 µs/p95 1.639881 ms; fds 15→15 |
| Live metric queue/TCP observations | `rbee_executor_queue_peak_depth 1`; `rbee_tcp_connections_accepted_total` 2→5 across metrics/lease requests, capacity 128, active 1 during scrape; native saturation test proves metrics succeeds while the only native slot is blocked |

### Recorded validation first-attempt failures and fixes

The following failures occurred during implementation/validation and were fixed
and rerun; none were suppressed:
- Executor test harness expectations initially counted the setup focus
  operation as extra input after maintenance and expected waiting-queue peak `2`
  for one active plus one queued job. The tests were corrected to compare
  before/after input operation counts and to assert the actual waiting queue
  peak (`1`, documented as waiting depth excluding the active job); production
  accounting was unchanged.
- Server metrics test first compile failed on a mistyped target slice literal;
  a draining subtest then observed the legitimate asynchronous cleanup backend
  call when capturing a pre-metrics baseline. Tests were corrected to use a
  blocked cleanup operation and verify the metrics scrape itself makes no
  additional backend call.
- Staticcheck reported possible nil dereference in `Collector.Fault` because
  the nil check also assigned the fallback reason before dereferencing; fixed by
  returning early for nil receiver and adding `TestNilCollectorMethodsAreSafe`.
- First full validation run failed `TestMaintenanceProbeSkipsIneligibleStates`:
  the production skip-metric guard rejected reason value 7 (`lease_invalid`)
  because it compared `>= maintSkipCount` against a names array of length 7
  while enum values start after `None`. Fixed guard to `> maintSkipCount` and
  added assertions for every skip reason; the full matrix rerun passed.
- The repeated-scrape test initially hit intentional scrape `429` responses on
  cycle 1 and assumed identical byte length when numeric timestamp/age values
  changed digit width. The test was adjusted to use a test admission wrapper
  unlimited only for the leak-cycle test (production scrape budget unchanged)
  and to assert fixed line/series schema and byte bound instead of exact bytes.
- The display-loss validation script first attempt used `curl -o` to write an
  evidence file and hit environment curl error 23 on that path; switched the
  script to shell capture for the lease response and reran successfully. No
  product implementation defect was involved.
- No other product failures were found; the final ordinary/race/CGO-free/vet/
  build/staticcheck/shellcheck/native/private-network/live/display-loss/CLI
  matrix is green except for the documented Go 1.26.11 standard-library
  advisory report.

### Patch and applied-tree validation

The increment was generated from the isolated workspace against
`5018a13d629c567e58ca874bd4a915180f357cd3` with
`git diff --binary --full-index --no-ext-diff`, including new source, test and
documentation files via an isolated temporary index/intent-to-add without
staging the original checkout. The patch contains no secrets, logs, binaries or
temporary files. It was validated with `git apply --check` and applied to a
fresh clone of that baseline; changed-file hashes match the isolated workspace,
and the applied tree passed full, race, CGO-free, vet, build, module
verification, staticcheck and the relevant D05 tests. No commit, tag, push,
merge or publication was performed; the original checkout remained unmodified.
The external D05 delivery report records the final patch path, SHA-256, byte/line
counts and changed-file inventory.

### Limitations and deferred gates

- CI for this successor candidate is pending until the maintainer publishes;
  the green CI run `49913679630` applies to the baseline `5018a13`, not this
  unpublished patch. GitHub `build` and `native-x11` jobs must pass on the
  successor.
- Native arm64 CGO input, a real VDI/browser/DPI fixture, CROWler downstream
  migration and remote activation were not executed and remain deferred. The
  shipped CLI still refuses `server.allow_remote=true` for every profile and
  path; private-network qualification is an isolated development test, not a
  production deployment approval.
- Known Go 1.26.11 standard-library advisories remain OPEN/DEFERRED until a
  coordinated Go 1.26.12/CROWler migration; govulncheck is not a clean-scan
  claim.
- Metrics are optional, pull-only process-local aggregates for monitoring; they
  are not an audit log or proof that an application acted on input, reset on
  restart, and use deliberately small scrape budgets. The optional periodic idle
  probe runs only `Info` while ready and idle/eligible; it cannot probe during
  active work, does not eliminate X11 focus/display time-of-check/time-of-use
  races, and a mid-CGO display loss can still terminate the process and require
  supervisor reset. Xvfb with a test keeper/`-noreset -nolisten tcp` is a local
  fixture lifecycle, not a production keepalive; `xvfb-run` was unavailable and
  the equivalent owned authenticated Xvfb was used locally while CI retains its
  job.

## D05-R observability acceptance and lifecycle closure

This section records the incremental D05-R closure on top of the published D05
baseline. The historical D05 section above is preserved unchanged as historical
evidence; it is not rewritten or retroactively re-scoped.

| Item | Value |
|---|---|
| Reviewed baseline | `b8258d32c44411d41b62f8350c7a4c5a3b03e8e1` (`develop`, accepted/published D05) |
| Baseline CI | GitHub Actions run `49955774263` completed `success` on `b8258d3`; `build` and `native-x11` jobs both `success` |
| Toolchain | Go 1.26.11, `GOTOOLCHAIN=local`; linux/amd64, CGO_ENABLED=1 |
| Dependency pins | RobotGo v0.110.8, XGB v0.10.0, x/image v0.38.0; unchanged; module graph 133 edges; `go mod verify` passes and `go mod tidy` produces no module diff |
| Isolated workspace | `/media/data/opencode/rbee/d05r-b8258d3-20261217` (detached clean clone at `b8258d3`) |
| Original checkout | `/home/pzaino/workspace/github/RBee` clean before and after; never used for edits, staging or builds |
| Ordinary tests | **550 top-level pass, 1 conditional skip, 0 fail; 544 subtests pass** (551 top-level total; the skip is the private-namespace-gated D04 transport test) |
| Ordinary coverage | **80.5% total statements** (ordinary loopback tests; native tagged coverage is separate) |
| Conditional private-netns run | `TestD04PrivateNetworkTransportOutsideLoopback` **1 top-level pass, 4 subtests pass, 0 skip** inside `unshare -Urn` with RFC1918 IPv4 and IPv6 ULA dummy interfaces |
| Native tagged run | Exact fixture invocation **2 top-level tests pass, 2 subtests pass, 0 skip**; native tagged coverage **60.5%**; **20/20** fresh owned authenticated Xvfb servers and **20/20** same-server repetitions pass |
| Govulncheck | Exit 3: only the three known deferred standard-library findings `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049`, all fixed in Go 1.26.12; no new reachable finding. This is not a clean-scan claim; the pins remain closed at Go 1.26.11. |
| Local status | **LOCAL PASS / PUBLICATION PENDING** — successor CI is pending until the maintainer publishes; no commit, tag, push, merge or publication performed |

### Implementation summary

- Expanded the fixed metrics schema to **51 families, 1,220 series and 1,322
  lines**. Typical payload is about 97 KiB (97,478 bytes in the repeated-scrape
  check); the worst-case finite saturated fixed-schema width is **120,339
  bytes**, enforced by the existing 256 KiB render guard. HELP/TYPE headers,
  fixed labels, fixed bucket bounds and deterministic sample order are
  preserved; legacy families retain their names, meanings and 12-bucket job
  duration set.
- Added saturating unsigned counter/histogram count and bucket arithmetic
  (`MaxCounterValue`) and finite non-negative histogram sum saturation
  (`MaxHistogramSum = 1e300`); bucket monotonicity and `+Inf == count` are
  preserved. Tests cover near-ceiling counters, buckets, sums and rendered
  values.
- Added a separate bounded server collector and outer HTTP middleware recording
  request count by finite route category and finite status class plus duration
  by route. It wraps all server handlers, including pre-auth, auth, slots,
  validation and not-found paths, while preserving response-writer capabilities.
  Status is the attempted HTTP response result, not execution success or client
  delivery. The scrape does not include its own request in its own rendered
  body because the middleware records it after the handler returns.
- Added fixed admission-denial stage/reason accounting for pre-auth, auth, authz,
  request, lease, concurrency, native/control/scrape rate, queue, outcome
  registry, state and fallback paths, counted once at the first decisive
  rejection. Added the explicit executor admission-rejection marker for
  geometry/focus pre-admission failures and pass request kind through even when
  no request ID is present. Terminal execution failures are not counted as
  admission denials.
- Added handler-slot in-use/capacity gauges for native, control and scrape
  scopes with exactly-once release ordering so in-use cannot exceed capacity or
  underflow; shed requests record concurrency denials without acquiring slots.
- Added replay terminal versus coalescing breakdown, conflicts, request-kind
  exact terminal correlation (`kind`/`status`/`effect`) and committed completed
  logical-command prefix counter. A one-command HTTP batch is classified as
  `command_batch` in the new exact-kind families while legacy length-based
  aggregates remain compatible. Scroll detents and incomplete commands are not
  counted as completed logical commands.
- Added outcome-registry gauges copied without purging or scanning, queue
  waiting breakdown by fixed job kind (including reserved cleanup/maintenance),
  queue-wait, admission-to-terminal and actual worker-return duration
  histograms. The worker-return histogram observes once even when a fence
  already committed a timeout outcome.
- Added one-hot lease ownership and fixed lease operation counters
  (acquire/renew/expire/release initiated/completed/failed/unconfirmed), plus
  cleanup outcomes distinguishing `startup_shutdown` from `lease` and
  `confirmed_success`, `confirmed_failure`, `unconfirmed` and one-time
  `late_return`. Late returns cannot confirm success or permit lease handover.
- Added explicit startup versus periodic probe known flags, startup timestamp
  and age, probe outcomes and duration histograms while preserving the original
  periodic probe timestamp/age names and semantics.
- Moved lifecycle transition logging off the executor mutex into a bounded
  16-event channel consumed by a single goroutine that invokes normal JSON/text
  `slog` handlers. Enqueue is non-blocking, diagnostic overflow is dropped
  without touching state/fault accounting, and Wait has a bounded flush grace so
  a stalled log sink cannot block native work or shutdown. Fault transitions and
  error counters still emit/count once.
- Fixed maintenance observation validation and commit semantics: nil-error
  observations must have positive width/height/generation and root origin
  `(0,0)` with overflow-safe bounds; invalid observations fault once with a
  bounded reason and never update cached geometry or probe age. Valid `Info` is
  staged in the job outcome and applied only at the first authoritative commit
  after current-state, stop/cancellation, context-deadline and lease checks. A
  deterministic pre-commit seam test crosses shutdown, lease invalidation and
  deadline expiry, and fenced/cancelled late returns cannot revive an
  observation or double-count outcomes/durations.
- Stopped the maintenance scheduler from `faultLocked` so `maintenanceDone`
  closes independently of a blocked serial worker stuck in a non-cooperative
  native call.
- Updated `docs/metrics.md`, `docs/supervisor-runbook.md`, `docs/operations.md`,
  `docs/configuration.md`, `docs/api.md`, `docs/release-notes.md` and this
  validation record: exact schema/sizes/accounting, probe known/startup/periodic
  distinctions, corrected runbook metric references, startup-unreachable versus
  saturation/draining/faulted handling, bounded readiness polling, safe curl
  examples with token headers on stdin, bounded timeouts, TLS verification and
  no `--insecure`/`-k`. The credential/TLS rotation ordering limitation is
  explicitly recorded in `docs/operations.md` as outstanding D06 deployment work
  only; no D06 implementation or remote activation was added.

### Original D05 T01–T32 traceability reconciliation and evidence gap

The original D05-specific assignment/evidence document was not present in the
targeted maintainer or evidence searches; the only available related general
document covers D02–D08 capabilities and its T01–T32 matrix is the overall
deployment/regression matrix, not D05-specific wording. The original D05-specific
T01–T32 text therefore cannot be independently recovered or line-for-line
re-mapped.

| Evidence source | Disposition |
|---|---|
| Historical published D05 T01–T32 matrix above | Preserved unchanged as historical self-reported evidence; not rewritten or relabelled |
| Original D05 T01–T07, T09–T32 | **EVIDENCE GAP (original source unavailable)** — no fabricated PASS under original numbering; current D05-R R01–R15 closure evidence below is independently executed |
| Original D05 T08 (rejection accounting) | **MISMATCH / EVIDENCE GAP** — published D05 T08 covers credentials/scope, not rejection accounting; original T08 is not marked PASS by inheritance and is independently covered by D05-R R03 |

### D05-R closure test matrix (R01–R15)

| ID | Result | Scenario and named tests/evidence |
|---|---|---|
| R01 | PASS | Fixed schema, deterministic HELP/TYPE/labels, saturation and maximum width: `TestRenderFixedSchemaFamiliesAndHistogramSemantics`, `TestCollectorInstancesAreIndependentAndBoundsAreFixed`, `TestExpandedMetricsFamiliesAndAccountingValues`, `TestCounterAndHistogramSaturationNeverWrapOrBecomeNonFinite`, `TestMaximumFixedSchemaPayloadWidthUnderLimit` (51 families, 1,220 series, 1,322 lines, max 120,339 bytes), `TestRenderBoundedLabelsAndZeroValues`, `TestNilCollectorMethodsAreSafe`; historical legacy families/buckets preserved. |
| R02 | PASS | HTTP request count by finite route/status and duration by route, response-writer behavior and self-scrape timing: `TestHTTPRequestMetricsByRouteStatusAndDuration`, `TestServerMetricsJSONResponseStillValidWithMetricsMiddleware`, existing `TestMetricsNoSideEffectsRedactionAndFixedSchema`, `TestMetricsAccessibleUnderNativeSaturationAndWhenFaultedOrDraining`. |
| R03 | PASS | One decisive admission denial per attempt across fixed stages/reasons and admission marker: `TestAdmissionDenialsCountedOnceByFixedStageAndReason` (pre_auth, duplicate/unauthenticated auth, authz, method/media/body/invalid/action/geometry/request-id/not-found/unsupported/cancelled/conflict request, required/not-found/conflict lease, native/control/scrape concurrency, native principal/global, control/metrics rate, queue full, outcome-registry capacity, state), `TestGeometryAndFocusAdmissionErrorsCarryMarker`, `TestHTTPRequestMetricsByRouteStatusAndDuration`. Covers original T08 rejection-accounting intent independently. |
| R04 | PASS | Handler-slot in-use/capacity gauges for native/control/scrape and independent saturation/release: `TestAdmissionDenialsCountedOnceByFixedStageAndReason/concurrency_native`, `/concurrency_control`, `/concurrency_metrics`, `TestServerMetricsSlotsCapacityAndReleaseAllScopes`, `TestMetricsHasSeparateSmallConcurrencyBudget`, existing `TestMetricsAccessibleUnderNativeSaturationAndWhenFaultedOrDraining/native_saturation`. |
| R05 | PASS | Replay terminal/coalescing breakdown, conflicts, actual request-kind correlation (including one-command HTTP batch) and completed logical prefix: `TestReplayTerminalCoalescingAndExactKindMetrics`, `TestServerMetricsReplayActualKindAndTimingBreakdown`, existing replay/conflict tests (`TestCommandRequestReplayIsIdempotent`, `TestBatchRequestReplayIsIdempotent`, `TestRequestIDConflictOverHTTP`, `TestRequestReplayAvoidsSecondExecution`). |
| R06 | PASS | Outcome registry gauges without purge/scan, queue waiting breakdown including reserved cleanup and timing histograms/worker return: `TestOutcomeRegistryGaugesDoNotPurgeOrScan`, `TestQueueWaitingBreakdownReservedCleanupAndLeaseGauges`, `TestReplayTerminalCoalescingAndExactKindMetrics`, `TestMaintenanceLateReturnAfterFenceCannotReviveOrRecount`; live smoke checks schema and completed/correlation/replay metrics. |
| R07 | PASS | One-hot lease ownership, acquire/renew/expire/release operations and confirmed/unconfirmed/late cleanup outcomes for startup/shutdown vs lease: `TestLeaseOperationsAndCleanupOutcomeMetrics` (confirmed release, startup/shutdown success and failure, unconfirmed+late return, confirmed cleanup failure, lease expiry), `TestMaintenanceSchedulerStopsOnFaultWhileWorkerBlocked` (faulted ownership/cleanup reconciliation), existing lease lifecycle tests. |
| R08 | PASS | Explicit startup/periodic probe known flags, ages, outcomes and durations: `TestProbeKnownFlagsStartupPeriodicOutcomesAndDurations`, `TestMaintenanceObservationValidationRejectsInvalidNilError/startup_probe_invalid_observation`, `TestMaintenanceProbeGenuineFailureAndTimeoutFault`, `TestMaintenanceProbeCooperativeStopCancellationDoesNotFault`, `TestD05PeriodicIdleProbeWiringAndMetrics`, live smoke known/success checks. |
| R09 | PASS | Lifecycle logging outside executor lock with bounded buffer, single consumer, bounded Wait/join, JSON/text redaction and once-per-transition fault counting: `TestLifecycleLoggingNeverBlocksCriticalPathAndWaitIsBounded` (blocking `slog.Handler` with channels, saturated buffer, bounded Wait, unblocked consumer join, exactly one fault log and no duplicate fault counter), `TestMaintenanceProbeLoggingBoundedRedactedTextAndJson`, `TestD05LifecycleEventsRedactedInProcessLogs/{json,text}`. |
| R10 | PASS | Maintenance nil-error observation validation, root-origin/overflow-safe bounds, bounded single fault and no cache/age update: `TestMaintenanceObservationValidationRejectsInvalidNilError` (zero generation, zero/negative dimensions, non-root/negative origin, startup invalid, root max valid), `docs/metrics.md` accounting. |
| R11 | PASS | Valid `Info` staged and applied only at authoritative first commit with state/stop/context/lease checks; deterministic pre-commit seam and late return: `TestMaintenanceCommitSeamChecksCurrentStateStopContextAndLease/{shutdown_before_commit,lease_invalid_before_commit,deadline_expires_during_pre-commit_seam}`, `TestMaintenanceLateReturnAfterFenceCannotReviveOrRecount`, existing `TestMaintenanceProbeGenuineFailureAndTimeoutFault/timeout_noncooperative`. |
| R12 | PASS | Fault stops maintenance scheduler so `maintenanceDone` closes while serial worker remains blocked in non-cooperative call: `TestMaintenanceSchedulerStopsOnFaultWhileWorkerBlocked`, `TestMaintenanceProbePeriodicTickerRunsAndStops`. |
| R13 | PASS | Documentation/schema/runbook/example closure: `docs/metrics.md` (51 families/1,220 series/1,322 lines, legacy/extended buckets, saturation, accounting, safe scrape/TLS examples), `docs/supervisor-runbook.md` (startup-unreachable vs saturation/draining/faulted, corrected startup/periodic probe references, bounded poll, safe token header on stdin, no `-k`), `docs/operations.md` (bounded poll, probe troubleshooting, D06 rotation-ordering deferral only), `docs/{api,configuration,release-notes}.md`; search confirms no curl `-H "Authorization` token argv examples and no `-k`/insecure examples. |
| R14 | PASS | Native owned authenticated Xvfb validation (local `xvfb-run` unavailable; equivalent manually owned `Xvfb :860/:861/:862/:871..890 -screen 0 800x600x24 -noreset -nolisten tcp -auth <private xauth>` with fixture keeper connection, never host display): exact fixture 2 top-level/2 subtests pass, native tagged coverage 60.5%, 20/20 fresh servers and 20/20 same-server repetitions pass; logs under `native/`. CI retains its own `native-x11` runner job. |
| R15 | PASS | Incremental patch generated from actual baseline files, `git apply --check` and applied to a fresh baseline clone, changed-file hashes match isolated workspace, applied tree reruns full/race/CGO-free/vet/build/staticcheck and focused D05-R/native checks; no commit/tag/push/merge/publication; original checkout unchanged. Details recorded under “Patch and applied-tree validation” below. |

### Validation executed

All Go commands used Go 1.26.11 and `GOTOOLCHAIN=local` from the isolated clone
unless stated otherwise; evidence is under
`/media/data/opencode/rbee/evidence/d05r/final-validation/`.

| Command | Result |
|---|---|
| `go version` / `go env GOVERSION GOOS GOARCH CGO_ENABLED` | `go1.26.11 linux amd64 1` |
| `git diff --check` / `gofmt -l cmd internal pkg integration` | clean |
| `go mod verify` / `go mod tidy` | all modules verified; `go.mod` and `go.sum` unchanged |
| `go test -count=1 -v ./...` | pass; 550 top-level pass, 1 conditional skip, 0 fail; 544 subtests pass (`test-full-v.log`, `test-counts.txt`) |
| `go test -count=1 -coverprofile=... ./...` | pass; total statements 80.5% (`coverage.log`, `coverage-summary.txt`) |
| `go test -race -count=1 ./...` | pass (`test-race.log`) |
| `go test -race -count=20 -timeout=20m ./cmd/rbee ./internal/config ./internal/executor ./internal/metrics ./internal/ratelimit ./internal/security ./internal/server ./integration ./pkg/client` | pass across all 9 packages; `RACE20_OK` (`race-repeat20.log`) |
| `CGO_ENABLED=0 go test -count=1 ./...` | pass (`test-cgo0.log`) |
| `go vet ./...` / `CGO_ENABLED=0 go vet ./...` | pass, no diagnostics (`vet.log`, `vet-cgo0.log`) |
| `go build ./...` / `./autobuild.sh all` | pass; `./bin/rbee` built (`build.log`, `autobuild.log`) |
| `CGO_ENABLED=1 go build -trimpath -o .../rbee-linux-amd64 ./cmd/rbee` | pass (`rbee-linux-amd64`) |
| Windows amd64 CGO=0 build / Linux arm64 CGO=0 build | pass (`rbee-windows-amd64.exe`, `rbee-linux-arm64`) |
| `staticcheck ./...` | clean (`staticcheck.log`) |
| `shellcheck -x` over tracked `*.sh` | clean (`shellcheck.log`) |
| `govulncheck ./...` | exit 3; only the three known deferred standard-library findings `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049`, all fixed in Go 1.26.12; no new reachable finding (`govulncheck.log`, `govulncheck-exit.txt`) |
| Exact native fixture under owned Xvfb (`go test -count=1 -tags nativex11 -run '^TestNativeX11(Focus)?Fixture$' -v ./internal/desktop/native`) | pass; 2 top-level tests/2 subtests; Info median 387.908 µs/p95 511.904 µs, focus median 987.689 µs/p95 1.875999 ms, fds 15→16 (`native/exact-go-test.log`) |
| Native tagged coverage (`-coverprofile ... -cover`) | pass; 60.5% native package statements; Info median 218.285 µs/p95 252.971 µs, focus median 495.262 µs/p95 1.911677 ms, fds 15→16 (`native/native-cover.log`) |
| Native 20 fresh owned authenticated Xvfb servers | pass 20/20 (`native/fresh-summary.log`) |
| Native 20 same-server repetitions on owned `-noreset` Xvfb | pass 20/20 (`native/same-summary.log`) |
| `unshare -Urn` private-network rerun (`TestD04PrivateNetworkTransportOutsideLoopback`) | pass; 1 top-level/4 subtests; IPv4 RFC1918 + IPv6 ULA, tls_token + mTLS; `private-network.log` |
| Shipped CLI checks | pass: 9 remote-refusal cases, 9 startup-material failure cases, valid startup health 200/SIGTERM 0, no key/CA marker leaks (`cli-checks.log`) |
| Live loopback SDK smoke (real binary, owned Xvfb :863, 1s periodic idle probe) | pass: `active_metrics_bytes=97584`, `active_metrics_lines=1322`, `active_metrics_series=1220`, `active_scrape_us=28343`, `after_scrape_us=35562`, `maintenance_success=1`, `lease_released=released`, `replay_metric=1`, `faulted=false`, `RBEE_EXIT=0`; known flags, terminal/coalescing replay, completed logical batch, terminal correlation, slot capacity, lease ops and cleanup outcome assertions passed (`live-smoke.log`) |
| Controlled display-loss live run (owned Xvfb :864) | pass: `health_http=200`, `ready_http=503`, `lease_http=503`, faulted gauge `1`, `maintenance_probe_failure` count `1`, one `to=faulted` transition log, `RBEE_EXIT=1`; startup/periodic known flags present before loss (`display-loss.log`, `display-loss/state-summary.txt`) |
| Repeated 20-scrape descriptor/goroutine test | pass: payload 97,478 bytes, 1,322 lines, 1,220 series; fds 8→8; goroutines 6→6; avg 19,788.8 µs; max 24,400 µs (`test-full-v.log`) |
| New schema/focused tests | pass: saturation/max-width (`TestMaximumFixedSchemaPayloadWidthUnderLimit`: 120,339 bytes), HTTP route/status/duration, all admission-denial stages, slots, replay/coalescing/exact-kind, registry gauges/no purge, queue breakdown/timings, lease/cleanup outcomes, probe known/startup/periodic, lifecycle stalled-handler bounded Wait/join, maintenance validation/seam/fence-late-return/scheduler-stop, R01–R14 named tests in `test-full-v.log` |
| Patch apply-check and fresh applied-tree validation | pass: patch applied cleanly to fresh clone at `b8258d3`; 23/23 changed-file hashes matched isolated workspace; applied tree passed diff-check/gofmt, module verify/tidy unchanged, full ordinary tests, race tests, CGO-free tests, both vet modes, build/autobuild, staticcheck, shellcheck, focused D05-R tests and exact native fixture on owned Xvfb (:865) (`applied-validation/`, `applied-apply-summary.txt`, `applied-hash-compare.txt`) |

### Recorded first-attempt failures and fixes

All failures observed during D05-R implementation/validation were investigated
and addressed; none were suppressed:
- Initial `internal/metrics` and server metrics tests retained the D05
  `64 KiB`/`300 line` assertions and failed on the expanded fixed schema
  (97,382 bytes observed). The tests were intentionally updated to the exact
  new fixed schema (1,220 series/1,322 lines), the 256 KiB bound, saturation
  cases and exact maximum-width assertion; the schema expansion was the
  requirement, not a product failure.
- First run of the new server observability tests had two test-harness defects:
  the HTTP metrics test accidentally constructed its server with metrics
  enabled instead of default-disabled, and the concurrency-control/scrape
  denials filled one slot rather than the configured full capacity. Both were
  corrected and the failed subtests reran pass; production accounting was not
  weakened.
- First run of `TestQueueWaitingBreakdownReservedCleanupAndLeaseGauges` timed out
  waiting for a queued cleanup observation because a cooperative backend block
  returned immediately on lease-release cancellation, letting cleanup finish too
  quickly to observe. The test now blocks the active native call
  non-cooperatively until explicitly released, deterministically observing the
  reserved cleanup queue and ownership transitions; it reran pass.
- The maximum-payload-width test initially used an out-of-range UnixNano
  timestamp (overflowing into a negative timestamp string) and an initial
  expected width of 120,333 bytes. It was corrected to the maximum non-overflowing
  timestamp and the measured exact valid in-schema width of **120,339 bytes**;
  documentation was updated to match.
- No product-code test/race failure remained after these corrections; see the
  validation table for the complete green matrix except the known Go 1.26.11
  standard-library advisory report.

### Patch and applied-tree validation

The increment was generated from the isolated D05-R workspace against
`b8258d32c44411d41b62f8350c7a4c5a3b03e8e1` with the repository's Git diff
facility including new source/test/documentation files via an isolated
temporary index (no staging or edits in the original checkout), producing
`rbee-d05r-b8258d3.patch` under `/media/data/opencode/rbee/evidence/d05r/`.
The patch contains no secrets, logs, binaries or temporary files. It was
validated with `git apply --check` and applied to a fresh clone of the baseline;
changed-file hashes match the isolated workspace. The applied tree was rerun
through `git diff --check`, gofmt, module verification/tidy, full ordinary
tests, race tests, CGO-free tests, both vet modes, build/autobuild, staticcheck,
shellcheck, focused D05-R observability/lifecycle tests and the exact native
fixture on an owned authenticated Xvfb server. Evidence logs are under
`/media/data/opencode/rbee/evidence/d05r/applied-validation/`. No commit, tag,
push, merge, PR or publication was performed; the original checkout remained
unmodified. The external `D05-R-REPORT.md` records the final patch path,
SHA-256, byte/line counts, changed-file inventory, applied-tree hash comparison
and exact validation outcomes.

### Limitations and deferred gates

- CI for this successor candidate is pending until the maintainer publishes;
  green CI run `49955774263` applies to baseline `b8258d3`, not this unpublished
  patch. GitHub `build` and `native-x11` jobs must pass on the successor.
- The original D05-specific assignment/evidence document was unavailable in
  targeted searches; original T01–T32 numbering is therefore not re-claimed
  PASS, and the published D05 T08 credentials/scope row is explicitly not used
  as evidence for original T08 rejection accounting (independently covered by
  D05-R R03). Published historical D05 evidence and prior validation sections
  are preserved.
- Known Go 1.26.11 standard-library advisories `GO-2026-7052`, `GO-2026-7051`
  and `GO-2026-7049` remain OPEN/DEFERRED until a coordinated Go 1.26.12/CROWler
  migration; govulncheck is not a clean-scan claim.
- No D06–D08 deployment/rotation implementation, CROWler edit, remote activation,
  commit/tag/push/merge/PR or publication was performed. The operations rotation
  ordering limitation is documented as outstanding D06 work only.
- `xvfb-run` was unavailable locally; the equivalent manually owned,
  authenticated `Xvfb -noreset -nolisten tcp -auth <private>` fixture (with test
  keeper connection) was used and never touched the host display. CI retains its
  native X11 job. Native arm64 CGO input, real VDI/browser/DPI testing and remote
  activation remain deferred.
- Metrics remain optional pull-only process-local aggregates, not audit logs or
  proof of application receipt/delivery. Separate executor and HTTP collector
  snapshots can show slight cross-subsystem skew; no nested lock order or lock
  during response rendering/I/O was introduced.

## D06 deployment and per-VDI credential isolation

This section records the incremental D06 deployment, credential-isolation and
restored D05/D05-R traceability work on top of published baseline
`baed0ff9cc17647a349f92435f90c390152a3d5f` (`develop`, accepted D05-R). The
historical D05 and D05-R sections above are preserved unchanged as historical
evidence; they are not rewritten or retroactively re-scoped.

| Item | Value |
|---|---|
| Reviewed baseline | `baed0ff9cc17647a349f92435f90c390152a3d5f` (`develop`, `feat(observability): completed bounded metrics and lifecycle closure`) |
| Baseline CI | GitHub Actions run `50075032375` completed `success` on exact `baed0ff`; `build` (`154380317513`) and `native-x11` (`154380318095`) both `success` |
| Toolchain | Go 1.26.11, `GOTOOLCHAIN=local`; linux/amd64, `CGO_ENABLED=1`; host gcc 16.2.1, glibc 2.44, openSUSE Tumbleweed 20261119 |
| Dependency pins | RobotGo v0.110.8, XGB v0.10.0, x/image v0.38.0; unchanged; `go mod verify` passes and `go mod tidy` leaves `go.mod`/`go.sum` unchanged (hashes `0cedb890…`/`706a4148…`) |
| Isolated workspace | `/media/data/opencode/rbee/d06-baed0ff-20261217` (detached clean clone at `baed0ff`) |
| Original checkout | `/home/pzaino/workspace/github/RBee` clean before and after (HEAD `baed0ff`, 0 status entries); never edited, staged, built or used for scratch |
| Ordinary tests | **575 top-level pass, 1 conditional skip, 0 fail; 578 subtests pass** (576 top-level total; the skip is the private-namespace-gated D04 transport test) |
| Ordinary coverage | **78.4% total statements** across all packages (ordinary loopback tests; new standalone `cmd/rbee-deploy` 0.0% package and `internal/deployment` 62.1% included; native tagged coverage reported separately) |
| Conditional private-netns run | `TestD04PrivateNetworkTransportOutsideLoopback` **1 top-level pass, 4 subtests pass, 0 skip** inside owned `unshare -Urn` with dummy RFC1918 IPv4 `10.200.0.1` and IPv6 ULA `fd06:1234::1` |
| Native tagged run | Exact fixture invocation **2 top-level tests pass, 2 subtests pass, 0 skip**; native tagged package coverage **60.5%**; **20/20** fresh owned authenticated Xvfb servers and **20/20** same-server repetitions pass |
| Deployment lab tests | Opt-in owned-Xvfb lab suite: **7 top-level tests pass**, 2 permission/network subtests pass; 6 build/start/stop/token-rotation cycles recorded fds 7→7 and goroutines 7→7 |
| Govulncheck | Exit 3: only the three known deferred standard-library findings `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049`, all fixed in Go 1.26.12; no new reachable finding. This is not a clean-scan claim; pins remain closed at Go 1.26.11. |
| Local status | **LOCAL PASS / PUBLICATION PENDING** — real Supervisor execution in the authoring environment is BLOCKED (no `supervisord`/`supervisorctl`); successor CI is pending until the maintainer publishes; no commit, tag, push, merge, PR or publication performed |

### Implementation summary

- Added `deploy/`: `build.sh` release/candidate complete-tree build recipe with
  exact revision/Go/module-pin verification, `go mod verify`, read-only native
  builds, source manifest, `go version -m`, `file`/`ldd` closure, artifact
  SHA-256 and atomic output; `Dockerfile`/`Dockerfile.dockerignore`/
  `build-container.sh`/`container-package-lock.txt` for a linux/amd64 native
  Alpine 3.20 musl multi-stage image with immutable digest inputs, verified
  official Go 1.26.11 archive SHA-256, exact APK package locks, explicit
  source allowlist rejecting sensitive-looking files, unprivileged UID/GID
  10001 runtime with no build toolchain/network install/EXPOSE/port
  publication, no host X access and ldd/help/fail-closed smokes; strict
  loopback config examples for `local_token`, `tls_token` and `mtls`;
  lab-only `provision-lab.sh` protected ephemeral generation; and
  `supervisord-rbee.conf.example` with restricted Unix-only control,
  `[rpcinterface:supervisor]`, `autostart=false`, `autorestart=false`,
  `startretries=0`, `startsecs=2`, `stopsignal=TERM`, `stopwaitsecs=45`,
  `stopasgroup=false`/`killasgroup=false`, bounded rotated logs, service user
  and only non-secret `DISPLAY`/`XAUTHORITY` environment paths.
- Added `cmd/rbee-deploy` and `internal/deployment`: bounded readiness/
  lifecycle helper (`wait-ready`) with finite monotonic deadline, bounded
  per-request HTTP timeouts, optional PID liveness, verified TLS/mTLS CA/SAN/
  client certificate loading, protected metrics token file, redirect and
  loopback-plaintext enforcement, and distinct exit statuses for
  ready/unreachable/faulted/draining/process exit/unready/setup error; plus
  canonical `:N` display validation, owner-only real lock directory,
  owner-only nonempty Xauthority, owner-only socket, explicit regular binary/
  non-secret config, protected nonblocking exclusive Remove-on-exec-cleared
  `flock` inherited across `syscall.Exec` and inode verification (`launch`).
  No stale-PID kill, automatic restart or lock-as-health inference is
  provided; direct `rbee` invocation outside trusted orchestration bypasses
  the guard and is documented as an external supervisor responsibility.
- Added `deploy/README.md` covering supported Linux/X11/CGO matrix, build and
  container recipes, strict config examples, lab-only vs production secret
  provisioning and lifecycle/revocation/retention, trust boundaries and
  same-X11-display shared-trust limitation, browser/management network-plane
  separation, launch/readiness contracts, Supervisor preconditions, safe
  sequential token/mTLS rotation and rollback, capacity/fleet-bandwidth sizing
  with actual defaults and exact metric names, and acceptance checklist.
  Updated `README.md`, `docs/operations.md`, `docs/configuration.md`,
  `docs/security.md`, `docs/architecture.md`, `docs/migration.md`,
  `docs/supervisor-runbook.md` and `docs/release-notes.md`; replaced the
  unsafe overlapping `docs/operations.md`/`security.md` rotation guidance
  while preserving historical validation sections.
- Added strict config-example tests; deployment provisioning tests covering
  all profiles, token digest/fingerprint mapping, CA/leaf key separation,
  SAN/EKU/validity, ownership/modes/parent safety, symlink/FIFO/dangling/
  malformed/mismatched fail-closed paths and no raw secret in output; readiness
  tests for classification/validation/TLS/mTLS/PID/process exit; asset policy
  tests for Supervisor/Dockerfile/scripts/lock; and opt-in real owned
  authenticated Xvfb lab tests for two VDI identities/launch guard/SDK native
  event stream/metrics/role and cross-VDI isolation, token and mTLS sequential
  rotation/rollback, invalid replacement fail-closed, display-loss/reset/
  killed-process quarantine, six repeated build/start/stop/rotation cycles,
  idle-probe pointer/focus/event stability, untrusted-UID file denial and
  separate-namespace loopback isolation.
- Added focused D05/D05-R reconciliation regressions: metrics-enabled remote
  refusal across all profiles/paths, thousands of unique traffic/principal cap
  stability, HTTP-200 failed-batch accounting, metrics denial body
  non-leakage, terminal/effect/logical-prefix accounting, maintenance geometry/
  focus guard refresh, cancelled duplicate waiter, post-acceptance
  cancellation charge, and client work after queued maintenance.

### D06-T01–T28 evidence matrix

| ID | Result | Named tests / evidence |
|---|---|---|
| D06-T01 | PASS | Baseline `baed0ff` verified in isolated clone; original checkout clean before/after; baseline CI run `50075032375` jobs `build` and `native-x11` success; Go 1.26.11/CGO=1, host/runtime/tool inventory `final-validation/env.log`, CI/task preflight evidence. |
| D06-T02 | PASS | Original D05 T01–T32 and D05-R R01–R15 tables restored from maintainer documents with verified SHA-256 hashes and reconciled below; historical D05/D05-R sections above unchanged (`release-validation-historical.sha256`). |
| D06-T03 | PASS | `deploy/build.sh` candidate build passed with complete source manifest/checksum/build-info (`host-build/candidate/build-manifest.txt`, `build-info.txt`, `SHA256SUMS`); release mode rejected dirty tree, wrong expected revision, missing/symlink/mismatched patch and wrong Go version (`host-build/rejections.log`); `go.mod`/`go.sum` hashes unchanged. |
| D06-T04 | PASS | `deploy/Dockerfile`/`build-container.sh`: pinned Alpine 3.20 digest, pinned Go archive URL/SHA-256, exact build/runtime package lock; actual final image build/smoke and image config/history/layer-file inspection recorded under `final-validation/container` and `applied-validation`; no byte-reproducibility claim without repeated identical-input evidence. |
| D06-T05 | PASS (linux/amd64) | Host and container native binaries inspected with `file`/`ldd`/package inventories: matching X11/XTest/libxcb/musl ABI closure and no `not found`; container runs as UID 10001 and fail-closed smoke; CGO-free cross-build tests kept distinct; native arm64 CGO execution remains external/unqualified. |
| D06-T06 | PASS | `TestDeployExampleConfigsLoadWithStrictLoader`, `TestDeployExampleConfigsRejectUnknownAndMalformedFields` validate all three `deploy/configs` examples through real loader/profile paths, loopback/allow_remote=false/v1=false/metrics opt-in/default probe 15s/omitted defaults. |
| D06-T07 | PASS | `TestD04ShippedCLIRefusesRemoteForAllProfilesAndPaths`, `TestD06ReconciliationRemoteRefusalWithMetricsEnabled`, `TestStartupPolicyError`, and actual 18-case shipped binary CLI refusal (`final-validation/cli/cli-checks.log`, 9 paths × metrics off/on); all exit nonzero and port 39999 stayed closed; no wildcard/public/private production listener or proxy bypass. |
| D06-T08 | PASS | `TestProvisionLabAllProfilesAndMaterialIsolation`, `TestProvisionLabProbeIntervalAndClearProbeDisable` validate token digest/leaf DER mapping, unique per-VDI/role material, SAN/EKU/CA/key pair, modes/owners, parent safety, short lifetimes and no secret in output/argv/env; lab logs checked secret-free. |
| D06-T09 | PASS | `verifyMaterialFailClosed`/bad-mode/FIFO/dangling/symlink/mismatch tests, invalid replacement lab tests fail before listener, no stale generation mixing; trusted restricted regular-file symlink accepted; `TestProvisionLabRejectsUnsafeOrInvalidInvocation`. |
| D06-T10 | PASS | `TestMetricsRequiresAuthenticationScopeAndDesktopGrant`, `TestD05MetricsEndpointProfilesAndAuthorization`, `TestD04TLSAndMTLSHandshakeMatrix`, `TestMTLSHandshakeRequiresTrustedClientCertificate`, `TestDuplicateSecurityHeadersAreRejected`, `TestD06ReconciliationMetricsAuthDenialsDoNotExposePayload`, D06 lab metrics-only/reader/engine role denial and cross-VDI wrong-token/foreign-lease checks; no bearer fallback for mTLS. |
| D06-T11 | PASS | `TestD04TwoDesktopsIsolationAndContention` (fake backend) plus real owned-Xvfb `TestD06LabNativeSDKTwoDisplaysAndLaunchGuard` (A and B independent identities, leases, geometry/focus, native click/key/scroll/replay/outcome, no cross-display input); lab tests distinguish real X11 from fake evidence. |
| D06-T12 | PASS | `TestD06LabPermissionAndNetworkIsolation` (untrusted UID denied credential files in isolated Docker container; separate network namespace cannot reach management loopback); config/Dockerfile/Supervisor policy tests; runtime has no host X socket/DISPLAY/port/privileged mode; network separation remains external VDI policy for production topology. |
| D06-T13 | BLOCKED (real Supervisor tool execution) / PASS static policy | `supervisord`/`supervisorctl`/Python Supervisor module absent in authoring environment; official configuration documentation fetched and directive semantics verified; `TestDeploySupervisorExampleSecurityPolicy` verifies restricted local Unix control, rpcinterface, no inet server, `autorestart=false`, `startretries=0`, `autostart=false`, stop budget/log bounds/env/command; real parse/start/stop must be run on a Supervisor-equipped VDI and is recorded BLOCKED here. |
| D06-T14 | PASS | `TestD06LabNativeSDKTwoDisplaysAndLaunchGuard` second same-display launch with different port/credentials refused by flock, independent display allowed, clean exit releases lock/replacement starts, Display aliases/mismatch rejected; `TestPrepareLaunchRejectsDisplayAliasesAndMismatch`, `TestCanonicalDisplayAndSocketMapping`, `TestValidateLockDirectoryRequiresOwnerOnlyRealDirectory`; no direct-binary bypass claim. |
| D06-T15 | PASS | `TestWaitReadyClassifiesHealthReadyAndMetricsStates`, `TestWaitReadyDistinguishesUnreachableSaturationAndProcessExit`, `TestWaitReadyValidationBoundsAndErrorClassification`, `TestWaitReadyInvalidMaterialAndTLSMTLSVerification`; no token argv, no native work/lease for health, bounded finite polling, distinct exit statuses. |
| D06-T16 | PASS | Graceful SIGTERM exit 0 then same-display replacement in lab SDK test; `TestD06LabSequentialTokenRotationAndRollback`/mTLS rotation confirm old process gone before replacement, no overlap/no duplicate worker/input, bounded owned child signalling; `TestD06LabRepeatedCycles...` repeated clean exits. |
| D06-T17 | PASS | `TestD06LabDisplayLossFaultResetAndKilledProcess` (owned display loss, maintenance probe fault, ready/metrics/lease/command rejection, nonzero exit, fresh reset display/process/new lease, SIGKILL scenario no auto-restart/no listener, fresh display required), plus `TestMaintenanceProbeGenuineFailureAndTimeoutFault`, `TestMaintenanceSchedulerStopsOnFaultWhileWorkerBlocked`. |
| D06-T18 | PASS | `TestD06LabSequentialTokenRotationAndRollback` old token denied/new succeeds, staged generation overlap refused, big-endian sequential stop/start, old instance/lease/outcome invalid, bad replacement fail-closed, known-safe rollback; token rotation docs/tests. |
| D06-T19 | PASS | `TestD06LabMTLSRotationTrustAndRollback` stale client cert/CA failed, old leaf rejected by new server trust, new leaf with old CA fails identity, no-cert+bearer rejected at TLS, fresh identity/lease/outcome, bad replacement fail-closed, rollback known-safe; `TestMTLSHandshakeRequiresTrustedClientCertificate`, D04 transport tests. |
| D06-T20 | PASS | Invalid replacement generation/mode/key lab tests fail closed before listener; rollback uses only nonrevoked gen2 in token/mTLS lab tests; no v1/weak-TLS/public-bind/auto-replay path; `TestD06LabSequentialTokenRotationAndRollback`, `TestD06LabMTLSRotationTrustAndRollback`. |
| D06-T21 | PASS | Real shipped binary + owned authenticated Xvfb lab SDK smoke: v2 capabilities, lease binding, live geometry/focus, guarded type/click/keyTap, scroll wheel sequence, mixed batch, terminal replay, authoritative outcome, release/post-release rejection, metrics schema/redaction, graceful SIGTERM exit 0; exact native event assertions; no real browser claim. |
| D06-T22 | PASS | Under owned `unshare -Urn` with dummy private IPv4/IPv6, `TestD04PrivateNetworkTransportOutsideLoopback` 1 top-level/4 subtests pass 0 skip (`private-network/private-network.log`); ordinary suite retains exactly 1 conditional skip; no production remote activation. |
| D06-T23 | PASS | Existing `TestExecutorMetricsAccountingAndQueuePeak`, `TestMetricsAccessibleUnderNativeSaturationAndWhenFaultedOrDraining`, admission-denial/slot/rate tests, D06 lab live metrics schema/forbidden-value checks; deployment sizing/bandwidth/budget guidance in `deploy/README.md`; no automatic uncertain-command retry; failed scrape does not imply fault. |
| D06-T24 | PASS | `TestD06LabRepeatedCyclesResourceAndSecretCleanup`: 6 full build/start/stop/token-rotation cycles, fds 7→7 with types `anon_inode:3 file:2 pipe:2` unchanged, goroutines 7→7, every owned child exit 0, lock released for each cycle, generation dirs removed, logs secret-free; native fixture repetitions 20/20 fresh and 20/20 same server; no growing leak observed. |
| D06-T25 | PASS with documented govuln result | Full ordinary/race/CGO-free/vet/CGO0-vet/build/autobuild/race20/staticcheck/`shellcheck -x`/module verify/tidy, exact native fixture/coverage/repetitions, private-netns and D06 lab tests pass; govulncheck exits 3 with only known deferred Go 1.26.11 `GO-2026-7052`/`7051`/`7049`, no new reachable finding. |
| D06-T26 | PASS | Docs/example security review: unsafe overlapping rotation removed from `docs/operations.md`/`security.md`, sequential procedure in `deploy/README.md`; no raw token/key/cookie in examples/repo; no `-k`/`--insecure` usage, browser-page credential transport, host X socket or public management; D05 metric names/schema correct; deployment/trust/rotation limitations stated honestly; no production qualification claim. |
| D06-T27 | PASS | One final machine-generated patch `rbee-d06-baed0ff.patch` against exact `baed0ff` created from actual files via isolated temporary index; `git apply --check` and fresh clone application pass; changed-file hashes match; candidate and applied-tree full/race/CGO-free/vet/build/module/focused deployment tests and container build/smoke executed (details in `D06-REPORT.md` and `applied-validation/`); no secrets/logs/binaries/temp fixtures in patch. |
| D06-T28 | PASS (local delivery) / PUBLICATION PENDING | Final evidence table, report path/hash/stat/inventory, first failures/fixes, external gates and original-checkout integrity recorded in `D06-REPORT.md`; real arm64 CGO, real browser/VDI, external CodeQL, real Supervisor execution and remote activation distinguished as external/BLOCKED; original checkout unchanged; no downstream edits; STOP after D06. |

### Original D05 T01–T32 reconciliation (restored wording)

Restored from the maintainer's original D05 assignment
(`RBee-OpenCode-D05-Observability-and-Supervised-Recovery.md`, SHA-256
`b1babc2002be550c2196cc516859cc2a8bbf27cfa290837dc43dc8b2ad550f9f`). The
published D05/D05-R tables above remain historical evidence; this table maps
the original wording independently. Accepted design deviations documented: the
maintenance ticker is created in `New` and skips `StateStarting` without
pre-ready native work; current scrape budgets are 2 slots, 2/s burst 2 per
principal and 5/s burst 5 global; legacy command-count metrics are preserved
alongside exact-kind families; a queued single-flight bounded maintenance job
may precede an arriving client (client work still runs without starvation);
server command audit records intentionally include validated request IDs per
existing `security.md`/audit tests while lifecycle/fault logs and metrics do
not contain request/lease IDs.

| Original D05 | Disposition | Actual source/tests and evidence |
|---|---|---|
| T01 | PASS | Baseline/CI/pins verification plus `TestD04ShippedCLIRefusesRemoteForAllProfilesAndPaths`, `TestStartupPolicyError`, `TestD06ReconciliationRemoteRefusalWithMetricsEnabled` (metrics enabled per profile/path) and D06 18-case shipped CLI check. |
| T02 | PASS | `TestObservabilityAndProbeDefaults`, `TestExistingConfigLoadsMetricsDisabledAndProbeDefault`, `TestObservabilityFileAndEnvironmentPrecedence`, `TestObservabilityStrictJsonValidation`, `TestObservabilityEnvironmentErrors`, `TestMetricsDisabledByDefaultIsNotFound`, `TestD05MetricsEndpointProfilesAndAuthorization/metrics_disabled_default`. |
| T03 | PASS | `TestMetricsRequiresAuthenticationScopeAndDesktopGrant`, `TestD05MetricsEndpointProfilesAndAuthorization`, `TestDuplicateSecurityHeadersAreRejected`, `TestMTLSHandshakeRequiresTrustedClientCertificate`, `TestD04TLSAndMTLSHandshakeMatrix`, `TestD06ReconciliationMetricsAuthDenialsDoNotExposePayload`, D06 mTLS no-bearer-fallback lab test. |
| T04 | PASS | `TestMetricsRequiresAuthenticationScopeAndDesktopGrant` (missing scope/wrong desktop/authorized), `TestMetricsReadScopeIsProvisionableForTokensAndCertificates`, D06 lab metrics-only principal denied lease/input/focus and reader/engine denied scrape, existing token/certificate profile tests. |
| T05 | PASS | `TestMetricsRejectsMethodQueryAndBody` (methods/query/body/chunked unknown length/Allow), `TestMetricsDisabledByDefaultIsNotFound`, `TestResponseHeadersApplyToEveryRoute`/`TestResponseHeadersApplyToAdmissionFailures` (content type/no-store/security headers), no-work/native assertions, unknown/disabled route bounds. |
| T06 | PASS | `TestRenderFixedSchemaFamiliesAndHistogramSemantics`, `TestExpandedMetricsFamiliesAndAccountingValues`, `TestRenderBoundedLabelsAndZeroValues` (initial zero/unknown age), `TestMaximumFixedSchemaPayloadWidthUnderLimit` (51 families/1,220 series/1,322 lines/120,339 bytes), saturation/HELP/TYPE/bounded payload/no dynamic labels tests. |
| T07 | PASS | Full/race and race20 runs; new `TestD06ReconciliationThousandsUniqueTrafficKeepsFixedMetricsSchema` (3,000 unique paths/tokens/principals/request IDs leaves exact schema/series unchanged and no dynamic values), `TestD06ReconciliationThousandsUniquePrincipalsStayBounded` (4,096 key cap), fixed-array collector and bounded keyed limiter tests; no separate heap-allocation benchmark was run (fixed schema/cap structural evidence). |
| T08 | PASS | `TestAdmissionDenialsCountedOnceByFixedStageAndReason`, `TestHTTPRequestMetricsByRouteStatusAndDuration`, new `TestD06ReconciliationHTTP200FailedBatchNotExecutionSuccess` (HTTP 200 failed batch counted as HTTP 200 and terminal failed, not execution success, zero admission denials); historical published D05 T08 row (credentials/scope) is not used as substitute. |
| T09 | PASS | D04 listener tests (`TestD04BoundedListenerCapsAcceptedConnections` cap-2/backlog, `TestD04TLSHandshakeTimeoutAndInvalidHandshakesReleaseSlot`, `TestD04PersistentConnectionCountsOnceAndLeaksNoSlot`, `TestD04ShutdownWithIdleAndHandshakingSockets`, `TestD04ShutdownDrainsActiveHandlerWithoutClosingItEarly`, `TestD04RepeatedListenerShutdownNoDescriptorOrGoroutineLeak`) plus D05 TCP gauge live/configured observations; no backlog counter metric. |
| T10 | PASS | `TestMetricsBudgetIsSmallIndependentAndBounded`, `TestMetricsHasSeparateSmallConcurrencyBudget`, `TestMetricsBudgetIsIndependentOfNativeWork`, `TestMetricsPreAuthAndRateAdmission`, `TestD04ControlLivenessUnderNativeSaturationAndTCPExhaustion`, `TestControlConcurrencySurvivesNativeSaturation`, `TestControlStatusSurvivesNativeSaturation`. |
| T11 | PASS | `TestMetricsAccessibleUnderNativeSaturationAndWhenFaultedOrDraining` (blocked active/cleanup/fault), `TestMetricsNoSideEffectsRedactionAndFixedSchema`, `TestHealthEndpoints`/`TestHealthEndpointsBypassAdmission` (cached no native calls), snapshot released before render/I-O. |
| T12 | PASS | `TestD06ReconciliationTerminalAccountingAndLogicalPrefixes/mixed_scroll_batch_counts_logical_commands_and_detents_once` (mixed batch work 5/logical 3), `TestFocusGuardSuccessStaleAndWorkCost` (guarded type 2, guarded targeted click 3), `TestExecutorMetricsAccountingAndQueuePeak` (observation/queue/registry consistency), scroll detent charge tests. |
| T13 | PASS | `TestRejectedRequestDoesNotConsumeWork`, `TestRejectedExecutorSubmissionCancelsWorkReservation`, `TestGeometryReadChargesOnlyAcceptedReads`, `TestFocusObservationChargesOnlyAcceptedReads`, `TestScrollInvalidMagnitudeDoesNotChargeOrDispatch`, `TestScrollBatchOverLimitCreatesNoRecordOrCharge`, `TestGeometryAndFocusAdmissionErrorsCarryMarker`, `TestChargedAdmission*`, new `TestD06ReconciliationPostAcceptanceCancellationRemainsCharged` (accepted cancellation charges once and work metric 1). |
| T14 | PASS | `TestReplayAfterNativeBudgetExhausted`, `TestConcurrentReplayChargesWorkOnce`, `TestReplayTerminalCoalescingAndExactKindMetrics`, `TestRequestConflictRejectsDifferentRequest`, `TestReplayWithDifferentLeaseIsConflict`, `TestScrollReplayDoesNotChargeOrDispatchAgain`, `TestD04ResponseLossReplayConflictAndCoalescing` (raw closed response reconciles original record/one dispatch/work), new `TestD06ReconciliationCancelledDuplicateWaiterDoesNotAffectOriginal`. |
| T15 | PASS | `TestD06ReconciliationTerminalAccountingAndLogicalPrefixes` (completed mixed batch logical 3/no detent overcount, failed/partial/stale-focus completed=0, unavailable/partial scroll, unavailable/unknown targeted click, failed/unknown first-step; terminal correlation/effect/terminal exactly once), `TestQueuedCancellationMetricsAreCountedOnceWithoutDuration`, `TestFencedLateReturnDoesNotDoubleCountMetrics`, existing outcome/status prefix tests (`TestDisplayUnavailableAfterPrefixPreservesCompletedCount`, scroll partial/unknown tests). |
| T16 | PASS | `TestFencedLateReturnDoesNotDoubleCountMetrics`, `TestFencedOutcomeIsSingleAndReplayable`, `TestMaintenanceLateReturnAfterFenceCannotReviveOrRecount`, `TestMaintenanceSchedulerStopsOnFaultWhileWorkerBlocked` (worker Active true until late release; maintenanceDone closes on fault), `TestStuckBackendFaultsAndDoesNotStartAnotherCall`, bounded wait/cleanup fenceless. |
| T17 | PASS | `TestQueueWaitingBreakdownReservedCleanupAndLeaseGauges`, `TestQueuedCancellationMetricsAreCountedOnceWithoutDuration`, `TestOutcomeRegistryGaugesDoNotPurgeOrScan`, `TestRequestProtectionUnderLiveLeaseAndClosedRetention`, `TestInFlightRequestProtectsCapacity`; queue depth/capacity/wait histogram and live-lease retention/no-snapshot-eviction verified. |
| T18 | PASS | `TestLeaseOperationsAndCleanupOutcomeMetrics` (acquire/renew/expiry/release/confirmed/unconfirmed/late/failure/state gauges), `TestConcurrentReleaseIsIdempotent`, `TestExpiryAndExplicitReleaseDoNotDuplicateCleanup`, `TestStaleReleaseObserverDoesNotFaultNewLease`, `TestNonCooperativeCleanupFailsReleaseClosed`, `TestCleanupDeadlineRejectsLateNilReturn`, `TestConcurrentReleaseCleanupFailureIsConsistent`, `TestLeaseAcquireRenewReleaseAndReacquire`. |
| T19 | PASS | `TestObservabilityAndProbeDefaults`, `TestExistingConfigLoadsMetricsDisabledAndProbeDefault`, `TestProbeIntervalValidation`, `TestObservabilityFileAndEnvironmentPrecedence`, `TestObservabilityEnvironmentErrors`, `TestMaintenanceProbeDisabledByZeroInterval`, `TestMaintenanceProbePeriodicTickerRunsAndStops`, `TestProbeMakesExecutorReady`, `TestProbeFailureFaultsExecutor`, `TestOnlyOneStartupProbeIsAdmitted`; accepted design deviation ticker created in New/skip Starting documented. |
| T20 | PASS | `TestMaintenanceProbeIdleUpdatePreservesLeaseFocusAndState` (only Info, geometry/age update, lease/focus/token/request/input unchanged, valid leased idle allowed), `TestMaintenanceProbeSingleFlightAndSerialised`, `TestExecutorMetricsAccountingAndQueuePeak` maintenance accounting. |
| T21 | PASS | `TestMaintenanceProbeSkipsIneligibleStates` (busy/releasing/lease_invalid/cleanup/draining/starting), `TestMaintenanceProbeSkipsFaultedState`, `TestMaintenanceProbeSingleFlightAndSerialised` (rapid ticks busy/no queue/max active 1), new `TestD06ReconciliationClientWorkAfterQueuedMaintenanceNotStarved` (client runs after active maintenance, max active ≤1); accepted bounded single-flight ordering deviation documented. |
| T22 | PASS | New `TestD06ReconciliationMaintenanceGeometryAndFocusGuards` (idle probe updates geometry generation with no input; old geometry guard rejected; live focus change makes old focus guard stale before input; fresh observation token succeeds), existing `TestFocusGuardSuccessStaleAndWorkCost`/geometry tests. |
| T23 | PASS | `TestMaintenanceProbeGenuineFailureAndTimeoutFault`, `TestMaintenanceObservationValidationRejectsInvalidNilError`, `TestD06LabDisplayLossFaultResetAndKilledProcess` (real owned display loss: health 200/ready 503/metrics faulted/lease 503/command rejected/nonzero exit), metrics faulted route test `TestMetricsAccessibleUnderNativeSaturationAndWhenFaultedOrDraining/faulted`; render snapshots never mutate/reset failed/unknown probe age. |
| T24 | PASS | `TestMaintenanceLateReturnAfterFenceCannotReviveOrRecount`, `TestMaintenanceProbeGenuineFailureAndTimeoutFault` (failure/timeout noncooperative/cooperative), `TestMaintenanceSchedulerStopsOnFaultWhileWorkerBlocked`, `TestMaintenanceCommitSeamChecksCurrentStateStopContextAndLease`, late-return no geometry/age mutation, single fault/terminal counts, cleanup overlap none. |
| T25 | PASS | `TestMaintenanceProbeCooperativeStopCancellationDoesNotFault/{shutdown,release}`, `TestMaintenanceCommitSeamChecksCurrentStateStopContextAndLease/{shutdown_before_commit,lease_invalid_before_commit,deadline_expires_during_pre-commit_seam}`, `TestGeometryFloodDuringReleaseDoesNotStarveCleanup`, `TestShutdownDuringCleanupDoesNotStartSecondCleanup`, lease expiry/stale observer/cleanup tests; generation-bound cleanup unchanged. |
| T26 | PARTIAL (noted evidence gap) | Scheduler/worker shutdown and join: `TestMaintenanceProbePeriodicTickerRunsAndStops`, `TestMaintenanceSchedulerStopsOnFaultWhileWorkerBlocked`, `TestLifecycleLoggingNeverBlocksCriticalPathAndWaitIsBounded`, `TestD04RepeatedListenerShutdownNoDescriptorOrGoroutineLeak`, D06 lab 6 full-process start/stop/rotation cycles (fds/goroutines unchanged, locks/temp cleaned). A separate in-process repeated executor start/probe/release/shutdown timer/slot leak repetition test was not identified; recorded as minor evidence-only gap, not a demonstrated defect. |
| T27 | PASS (with documented audit deviation) | `TestMaintenanceProbeLoggingBoundedRedactedTextAndJson/{json,text}`, `TestD05LifecycleEventsRedactedInProcessLogs/{json,text}`, `TestD04LogsRedactBearerFocusTextWindowIDAndKeyMarkers` (valid/wrong bearer, focus token, typed text, raw window ID, lease ID, private-key marker; JSON debug/info), `TestFocusLogsRedactTokenAndWindowID`, `TestScrollLogsDoNotContainPayload`, `TestBackendExecutionErrorIsLoggedAndRedacted`; metrics fixed labels/forbidden dynamic tests. Documented deviation: command audit records intentionally include validated request IDs (per existing security/audit contract), while lifecycle/fault logs and metrics omit request/lease IDs. |
| T28 | PASS | Exact owned authenticated Xvfb fixtures **2 top-level/2 subtests pass**, native tagged coverage 60.5%, 20/20 fresh + 20/20 same-server repetitions; new `TestD06LabIdleProbeLeavesNativeStateUnchanged` (probe_seconds=1, live real Info/periodic known + success outcome, pointer/focus unchanged, no button/key events) plus owned fixture keeper/-noreset/-nolisten tcp from harness/runner. |
| T29 | PASS | `TestD06LabDisplayLossFaultResetAndKilledProcess` (real owned Xvfb idle/loss path, fault metrics once, no false input completion/rejection, no reconnect, nonzero exit requiring reset; fresh reset display/process/new lease, SIGKILL no auto-restart/no listener) plus D05 historical live display-loss evidence; never used host display. |
| T30 | PASS | `TestD06LabNativeSDKTwoDisplaysAndLaunchGuard` (real shipped binary on owned Xvfb: lease binding, geometry/focus, guarded type/click/keyTap, wheel scroll sequence, mixed batch, replay, outcome, release/post-release rejection, metrics, graceful SIGTERM 0) and `TestD06LabIdleProbeLeavesNativeStateUnchanged` (periodic probe); D05 live smoke evidence; logs secret-free. |
| T31 | PASS | Full/race/CGO-free/vet/build/race20/staticcheck/shellcheck/module checks pass; D04 transport/private-netns 1/4 subtests pass separately; exact native fixtures/coverage/repetitions pass; auth/CI/native fixture security unchanged; no remote activation. |
| T32 | PASS (local) / publication pending | Final incremental patch generated/applied/validated on fresh baseline clone, changed-file hashes matched, applied-tree full/race/CGO-free/vet/build/module/focused deployment checks passed; docs/examples/source inventory/patch digest in `D06-REPORT.md`; external gates explicit; original checkout clean; no publication/commit/push/tag. |

### Original D05-R R01–R15 reconciliation (restored wording)

Restored from `RBee-OpenCode-D05-R-Observability-Closure.md`, SHA-256
`ed85697125202eb8699552a26cc841054ff78dd2fd955707cda0c115e45a1b25`. The
published D05-R closure rows above remain historical; this table maps the
original clause wording independently.

| Original D05-R | Disposition | Actual source/tests and evidence |
|---|---|---|
| R01 | PASS | Exact baseline `baed0ff`/Go pins/prior CI 50075032375 verified; no remote bypass (D04/D06 CLI refusal tests); original D05 T01–T32 traceability restored in this section (the historical D05-R gap is closed by D06-A); no unrelated changes beyond D06 docs/tests/examples. |
| R02 | PASS | Fixed names/labels, finite values, old families preserved, concurrent update/scrape race in full/race20; max counter payload exact 120,339 bytes/1,220 series/1,322 lines (`TestMaximumFixedSchemaPayloadWidthUnderLimit`); new 3,000-request unique traffic test leaves schema/series unchanged and no dynamic values; 4,096 key cap tested; no allocation benchmark separately profiled (structural fixed arrays/bounds). |
| R03 | PASS | `TestHTTPRequestMetricsByRouteStatusAndDuration`, `TestAdmissionDenialsCountedOnceByFixedStageAndReason`, `TestServerMetricsReplayActualKindAndTimingBreakdown`, new `TestD06ReconciliationHTTP200FailedBatchNotExecutionSuccess` (HTTP 200 failed batch has failed terminal effect `not_started` and zero completed logical/admission denials, never execution success); fixed labels/no raw data. |
| R04 | PARTIAL (minor evidence gap) | Queue/outcome capacity, native/control/scrape rate and concurrency denials counted once/no accepted work verified by `TestAdmissionDenialsCountedOnceByFixedStageAndReason` and slot tests; lease required/not-found/conflict and wrong-lease/no-work tests cover stale/foreign rejection semantics, but an explicit admission-denial counter assertion for an expired lease (and stale observer) was not individually identified. No safety defect observed; recorded as evidence-only gap. |
| R05 | PASS | `TestReplayTerminalCoalescingAndExactKindMetrics`, `TestConcurrentReplayChargesWorkOnce`, `TestReplayAfterNativeBudgetExhausted`, `TestRequestConflictRejectsDifferentRequest`, `TestReplayWithDifferentLeaseIsConflict`, `TestD04ResponseLossReplayConflictAndCoalescing`, new `TestD06ReconciliationCancelledDuplicateWaiterDoesNotAffectOriginal` (cancelled duplicate waiter does not affect original; one dispatch/charge/terminal). |
| R06 | PASS | `TestServerMetricsReplayActualKindAndTimingBreakdown` (one-command HTTP batch exact kind vs legacy), `TestFocusGuardBatchPrefixAndCharges`, `TestScrollChargedPerDetentInMixedBatch`, `TestScrollMixedBatchPreservesCompletedPrefix`, `TestScrollPartialAfterLeaseRevocationBetweenDetents`, `TestScrollUnknownEffectAfterPriorDetent`, `TestFocusGuardTargetedClickStaleAfterMove`, new `TestD06ReconciliationTerminalAccountingAndLogicalPrefixes` (mixed scroll batch logical 3 vs work 5, stale focus after targeted move failed/partial completed 0, unavailable partial scroll, unknown effects, failed unknown) and server 200-failed-batch admission-denial-zero test. |
| R07 | PASS | `TestOutcomeRegistryGaugesDoNotPurgeOrScan`, `TestQueueWaitingBreakdownReservedCleanupAndLeaseGauges`, `TestQueuedCancellationMetricsAreCountedOnceWithoutDuration`, `TestD06ReconciliationTerminalAccountingAndLogicalPrefixes`, `TestFencedLateReturnDoesNotDoubleCountMetrics`, `TestMaintenanceSchedulerStopsOnFaultWhileWorkerBlocked` (worker active while fenced; one worker-return measurement; no second terminal); registry/queue/waits/timings exact. |
| R08 | PASS | `TestLeaseOperationsAndCleanupOutcomeMetrics` (acquire/renew/expire/explicit/concurrent/fault/unconfirmed/late/confirmed failure, one-hot state gauges, stale cleanup observer test), `TestLeaseAcquireRenewReleaseAndReacquire`, `TestConcurrentReleaseIsIdempotent`, `TestStaleReleaseObserverDoesNotFaultNewLease`, `TestExpiryAndExplicitReleaseDoNotDuplicateCleanup`. |
| R09 | PASS | `TestProbeKnownFlagsStartupPeriodicOutcomesAndDurations`, `TestMaintenanceObservationValidationRejectsInvalidNilError` (invalid nil-error/startup invalid faults once without cache/age update), `TestMaintenanceProbeGenuineFailureAndTimeoutFault`, `TestMaintenanceProbeIdleUpdatePreservesLeaseFocusAndState`, `TestD05PeriodicIdleProbeWiringAndMetrics`, new `TestD06LabIdleProbeLeavesNativeStateUnchanged` (no pointer/focus/input/event changes); no new lease after fault. |
| R10 | PASS | `TestMaintenanceCommitSeamChecksCurrentStateStopContextAndLease/{shutdown_before_commit,lease_invalid_before_commit,deadline_expires_during_pre-commit_seam}`, `TestMaintenanceLateReturnAfterFenceCannotReviveOrRecount`, `TestD06ReconciliationMaintenanceGeometryAndFocusGuards`; stale geometry/focus updates cannot publish after stop/release/fence/deadline. |
| R11 | PASS | `TestLifecycleLoggingNeverBlocksCriticalPathAndWaitIsBounded` (blocking slog handler, saturating buffer, bounded Wait/join, exact fault count/log, cleanup), `TestMaintenanceProbeLoggingBoundedRedactedTextAndJson` (JSON/text), `TestD05LifecycleEventsRedactedInProcessLogs/{json,text}`; bounded event buffer and cleanup verified. |
| R12 | PASS | `TestMaintenanceSchedulerStopsOnFaultWhileWorkerBlocked` (`maintenanceDone` closes while worker blocked; Active true until release; ownership/cleanup reconciliation), `TestMaintenanceProbePeriodicTickerRunsAndStops`; healthy cooperative shutdown/release cases `TestMaintenanceProbeCooperativeStopCancellationDoesNotFault`. |
| R13 | PASS | `TestMetricsDisabledByDefaultIsNotFound`, `TestD05MetricsEndpointProfilesAndAuthorization` (local/tls/mTLS credentials/scope/desktop/rate/no native work/redaction), `TestMetricsBudgetIsSmallIndependentAndBounded`, `TestMetricsNoSideEffectsRedactionAndFixedSchema`, existing D04 TCP/listener bound tests, D06 lab metrics/role/cross-VDI denials. |
| R14 | PASS | Owned authenticated Xvfb exact fixtures 2 top-level/2 subtests pass; live idle probe test (`TestD06LabIdleProbeLeavesNativeStateUnchanged`), display-loss test (`TestD06LabDisplayLossFaultResetAndKilledProcess`), real SDK smoke (`TestD06LabNativeSDKTwoDisplaysAndLaunchGuard`), metrics schema/redaction checks; native tagged coverage 60.5%; 20/20 fresh and 20/20 same-server repetitions; private-netns 1/4 subtests pass; host display never used. |
| R15 | PASS | Full candidate validation and final applied-tree validation recorded below; real first failures/fixes (lab Xvfb socket/cleanup ordering, display-loss test classification/metrics rate poll, provision test staticcheck) recorded; original D05 T01–T32 and D05-R R01–R15 mapping complete in this section; no fabricated PASS. |

### Validation executed

All Go commands used Go 1.26.11 and `GOTOOLCHAIN=local` from the isolated clone
unless stated otherwise. Evidence is under
`/media/data/opencode/rbee/evidence/d06/final-validation/` unless a specific
path is named.

| Command | Result |
|---|---|
| `go version` / `go env GOVERSION GOOS GOARCH CGO_ENABLED` / host inventory | `go1.26.11 linux amd64 1`; gcc 16.2.1, glibc 2.44, openSUSE Tumbleweed 20261119; Docker 29.9.2-ce; `env.log` |
| `git diff --check` / `gofmt -l cmd internal pkg integration` | clean; `module-format.log` |
| `go mod verify` / `go mod tidy` / module hash diff | all modules verified; `go.mod`/`go.sum` unchanged (`0cedb890…`/`706a4148…`); `module-format.log`, `mod-tidy.log`, `mod-diff.log` |
| `go test -count=1 -v -timeout 15m ./...` | pass; 575 top-level pass, 1 conditional skip, 0 fail; 578 subtests pass (`test-full-v.log`, `test-counts.txt`) |
| `go test -count=1 -coverprofile=... -timeout 15m ./...` + `go tool cover -func` | pass; total statements 78.4% (`coverage.log`, `coverage-summary.txt`, `coverage-func.txt`) |
| `go test -count=1 -race -timeout 20m ./...` | pass (`test-race.log`, `test-race-status.txt`) |
| `go test -count=20 -race -timeout 20m ./cmd/rbee ./internal/config ./internal/executor ./internal/metrics ./internal/ratelimit ./internal/security ./internal/server ./integration ./pkg/client` | pass across all 9 packages (`test-race20.log`, `test-race20-status.txt`: `race20_exit=0`) |
| `CGO_ENABLED=0 go test -count=1 -timeout 15m ./...` | pass (`test-cgo0.log`, `test-cgo0-status.txt`) |
| `go vet ./...` / `CGO_ENABLED=0 go vet ./...` | pass, no diagnostics (`vet.log`) |
| `go build ./...` / `./autobuild.sh all` | pass; `./bin/rbee` built (`build.log`) |
| `staticcheck ./...` (explicit `/home/pzaino/go/bin/staticcheck` 2026.2.2/0.8.2) | clean after fixing two S1024 `time.Until` findings in new `provision_test.go` (`staticcheck.log`, `staticcheck-status.txt`) |
| `shellcheck -x` (explicit `.runtime/tmp/shellcheck-v0.10.0/shellcheck`, ShellCheck 0.10.0) over all tracked `*.sh` + new deploy scripts | clean; `bash -n` also clean (`shellcheck.log`, `shellcheck-tracked.log`) |
| `govulncheck ./...` (explicit `/home/pzaino/go/bin/govulncheck`, DB updated 2026-12-16) | exit 3; only known `GO-2026-7052`/`7051`/`7049` fixed in Go 1.26.12; no new reachable finding (`govulncheck.log`, `govulncheck-status.txt`) |
| Exact native fixture under owned authenticated Xvfb (`owned-xvfb-run.sh ... go test -count=1 -tags nativex11 -run '^TestNativeX11(Focus)?Fixture$' -v ./internal/desktop/native`) | pass; 2 top-level tests/2 subtests; Info median 159.774 µs/p95 229.126 µs, focus median 488.78 µs/p95 1.598992 ms, fds 16→16 (`native/exact-go-test.log`) |
| Native tagged coverage (`-coverprofile ... -cover`) | pass; 60.5% native package statements (`native/native-cover.log`, `native/native-cover-total.txt`) |
| Native 20 fresh owned Xvfb servers | pass 20/20 (`native/fresh-summary.log`, `native/fresh-1..20.log`) |
| Native 20 same-server repetitions on owned `-noreset` Xvfb | pass 20/20 (`native/same-summary.log`, `native/same-1..20.log`) |
| Owned `unshare -Urn` private-network rerun with dummy RFC1918 IPv4 `10.200.0.1` + IPv6 ULA `fd06:1234::1` | pass; 1 top-level/4 subtests, 0 skip (`private-network/private-network.log`) |
| `TMPDIR=/media/data/opencode/.runtime/tmp RBEE_DEPLOY_LAB_TEST=1 go test -count=1 -v -timeout 10m -tags nativex11 ./internal/desktop/native -run '^TestD06Lab'` | pass; 7 top-level lab tests + 2 permission/network subtests; cycles log fds 7→7 types unchanged/goroutines 7→7 (`lab-tests.log`) |
| `deploy/build.sh` candidate build with snapshot applied patch | pass; manifest/build-info/SHA256SUMS recorded (`host-build/candidate/`); 153 source files; rbee SHA-256 `1d580c05…` (snapshot; final manifest in applied-tree/report evidence) |
| `deploy/build.sh` negative input cases | 6/6 rejected: wrong expected revision, dirty release mode, missing patch, symlink patch, mismatched candidate patch, wrong Go version (`host-build/rejections.log`) |
| Shipped CLI 18 remote-refusal cases (9 profile/path cases × metrics off/on) | all exit nonzero with port 39999 closed; `local_token` refused at config validation, `tls_token`/`mtls` refused by `startupPolicyError` (`cli/cli-checks.log`) |
| Final container recipe build/smoke and image inspection | executed on the final applied tree; exact manifest/image ID/package logs/history/layer-file inspection under `final-validation/container` and `applied-validation/container` (see `D06-REPORT.md`; no byte-reproducibility claim) |
| Final patch apply-check/fresh application and applied-tree validation | one final patch generated against `baed0ff`; `git apply --check` + application pass; changed-file hashes match; applied tree reruns full ordinary/race/CGO-free/vet/build/module/focused deployment tests/container smoke/native focused check (`applied-validation/`, exact results in `D06-REPORT.md`) |

### Recorded validation failures and fixes

- First D06 lab smoke attempts exposed `Xvfb` creating a `0777` X11 socket;
  the launch guard was tightened to require an owner-only socket, the owned lab
  harness hardens only its exact per-display socket to `0600`, and the test was
  rerun. This is an intentional fail-closed requirement, not a weakened check.
- An initial lab cleanup killed the owned Xvfb before test XGB receivers had
  closed, producing an XGB `close of closed channel` panic during teardown. The
  harness now gives receiver cleanup a bounded short interval before terminating
  the owned server; all lab tests reran pass.
- The display-loss lab test initially called `wait-ready` before the 1s
  maintenance probe had observed display loss, so `ready` was observed while it
  was still true; a first polling fix then hit the intentional `/metrics`
  rate-limit budget. The test now polls the local owned server log for the
  `to=faulted` transition (no metrics rate pressure), then performs one
  `WaitReady` metrics class check and one authenticated scrape; the test passes.
- `staticcheck` reported two S1024 findings in the new `provision_test.go`
  (`t.Sub(time.Now())`); changed to `time.Until` and reran staticcheck clean.
- During applied-tree validation, running the focused deployment tests
  concurrently with other heavy test commands exposed a timing-boundary
  misclassification in `WaitReady`: the final pre-bind `connection_refused`
  detail could be overwritten by the overall deadline timeout. The helper now
  preserves a previously observed concrete classification when the overall
  polling deadline expires during the last request (while still reporting a
  genuine timeout when no concrete error was observed); the applied-tree
  focused deployment test was rerun clean and the patch regenerated/reapplied.
- Earlier D06 readiness unit-test iteration had compile/initialization fixes
  (unused variables, test PKI return construction and timeout/interval
  validation order) and lab harness ownership/cleanup fixes; all final tests
  pass. No product security or production behavior was weakened to obtain a
  pass.
- Known environment limitation: `supervisord`/`supervisorctl` and the Python
  Supervisor package were absent; real Supervisor parse/start/stop execution is
  BLOCKED and recorded as the D06-T13 tool-execution blocker, while official
  configuration documentation and static policy tests were run.

### Limitations and deferred gates

- Real Supervisor parse/start/stop execution was not possible in this
  environment (`D06-T13` tool-execution BLOCKED); static directive/policy
  checks and official documentation verification passed. No host service was
  modified.
- CI for this successor candidate is pending until the maintainer publishes;
  green run `50075032375` applies to baseline `baed0ff`, not this unpublished
  patch. GitHub `build` and `native-x11` must pass on the successor.
- Native arm64 CGO build/execution, real browser/VDI qualification, external
  CodeQL and real production image/secret-scanner qualification were not
  executed here and remain external/D07 gates. `CGO_ENABLED=0` cross-builds
  and the amd64 container smoke are not arm64 native qualification.
- Go 1.26.11 advisories `GO-2026-7052`, `GO-2026-7051` and `GO-2026-7049`
  remain OPEN/DEFERRED until coordinated Go 1.26.12/CROWler migration;
  govulncheck exit 3 is reported, not suppressed, and is not a clean-scan claim.
- The container recipe pins immutable inputs and was actually built/smoked on
  linux/amd64, but no byte-for-byte image reproducibility claim is made without
  repeated identical-input evidence; image history/config/source allowlist and
  layer-file inspection are reported explicitly, not a general secret scanner
  guarantee.
- X11 is a shared trust domain; per-display isolation is required because
  UID/Xauthority/RBee leases cannot isolate untrusted X clients on the same
  display. Browser-to-management network separation remains an external VDI
  policy/namespace requirement; examples are lab-only if unavailable.
- RobotGo mid-CGO display loss can still terminate the process; no in-process
  recovery/native retry is added. Trusted supervisor/orchestrator must reset
  display/Xauthority after fault, non-zero/signalled exit or kill; lock
  availability is not reset evidence, and direct `rbee` invocation outside the
  trusted launcher/supervisor bypasses the per-display guard.
- Metrics are optional process-local aggregates with small scrape budgets,
  reset on restart and are not audit or delivery proof; outcomes/leases/focus
  tokens are process-local. No production remote activation, CROWler edits or
  D07/D08 implementation were performed.

## D06-R deployment safety and qualification closure

This appended closure applies to the exact published baseline
`47282da31ee0fc0667cdb485821ed182f7d3c33d` (`develop`,
`feat(deploy): add isolated VDI deployment recipes, credential provisioning,
launch guard, and sequential rotation`). GitHub Actions run
`50106356350` completed `success` on that exact SHA (`build` job
`154491250990`, `native-x11` job `154491247837`). All historical D06, D05 and
D05-R sections above are preserved unchanged: the old D06 patch SHA-256
`83923d096e3d2bf8000b82d0ad8235d8b548a82a8918de884c3977c3a7b16fba` and its
Alpine 3.20 lab image remain historical lab evidence, D05 T26 and D05-R R04
remain historical PARTIAL entries closed below, and no D07 browser/VDI or D08
CROWler work was started. Remote activation remains refused by the shipped CLI.

| Item | Value |
|---|---|
| Baseline | `47282da31ee0fc0667cdb485821ed182f7d3c33d` (`develop`, exact baseline CI `50106356350` success) |
| Toolchain and pins | Go 1.26.11, `GOTOOLCHAIN=local`; linux/amd64 native CGO; RobotGo v0.110.8, XGB v0.10.0, x/image v0.38.0 unchanged; `go mod verify` passed and `go mod tidy` left `go.mod`/`go.sum` unchanged (`0cedb890…`/`706a4148…`) |
| Supported container base | Alpine Linux 3.24.4 (`v3.24` normally supported stable branch, end 2028-06-01), linux/amd64 immutable digest `alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b`; exact package lock `deploy/container-package-lock.txt` (70 build / 24 runtime packages) |
| Candidate workspace | `/media/data/opencode/rbee/d06r-47282da-20261217` (isolated clone; original checkout untouched) |
| Applied workspace | `/media/data/opencode/rbee/d06r-47282da-applied-20261217` (fresh baseline clone with final patch applied once) |
| Candidate evidence | `/media/data/opencode/rbee/evidence/d06r/candidate-validation/` |
| Applied evidence | `/media/data/opencode/rbee/evidence/d06r/applied-validation/` |
| Preflight evidence | `/media/data/opencode/rbee/evidence/d06r/preflight/` (baseline CI JSON/text, Alpine release table/API/image/package inventories, PyPI Supervisor metadata, tool availability) |
| Local status | **LOCAL PASS / PUBLICATION PENDING**; successor GitHub CI is pending until the maintainer publishes the candidate; no commit, push, merge, tag, PR or release performed |

### Findings F1–F7 corrections

| Finding | Correction | Regression evidence |
|---|---|---|
| F1 | `WaitReady` now uses one absolute shared parent deadline (`context.WithDeadline`) with health/ready/metrics child contexts capped by the remaining parent deadline and per-request timeout, including bounded body reads. No request starts after exhaustion and late ready/fault/drain results are rejected; a partial attempt cannot mix stale health/ready fields. | `TestD06RWaitReadySharedAbsoluteDeadlineNoLateReady` (slow health/ready/body, no post-deadline request), existing `TestWaitReady*` classifications; candidate validation first exposed a partial-observation/load timing issue in the unready classification and was fixed before rerun. |
| F2 | Added shared descriptor-safe bounded reader in `internal/security/profile.go` (`ValidateBoundedRegularFile`, `ReadBoundedRegularFile`), reused by readiness token loading and launcher Xauthority/config preflight. The same nonblocking `O_RDONLY|O_CLOEXEC|O_NONBLOCK|O_NOCTTY` descriptor is fstat-validated for regular/nonempty/private/size, read with `LimitReader(limit+1)` and growth checked; FIFO/device/symlink-to-special/invalid token/control/whitespace/mode failures reject without logging secrets. Trusted restricted regular symlinks remain accepted. | `TestD06RProtectedMetricsTokenFIFOAndSymlinkToFIFO`, `TestD06RProtectedMetricsTokenMaterial`, `TestD06RReadBoundedRegularFileReplacementAndGrowth`, existing D04 security/profile tests. |
| F3 | Standalone readiness helper accepts only literal loopback bases (`127.0.0.1`/`::1`; rejects `localhost`, DNS, userinfo, non-root path, query/fragment) and requires optional metrics URL to match canonical scheme/host/effective port with exact `/metrics` before token/cert load; rejects plaintext+TLS material and mTLS+bearer mixtures; nonloopback HTTPS rejected. Metrics state uses strict fixed-schema parsing requiring exactly one active known state; malformed/conflicting/duplicate/unknown/oversized bodies are unknown and failed scrapes never imply fault. | `TestD06RWaitReadySameOriginLoopbackAndProfileValidation`, `TestD06RParseMetricsStateAndAmbiguity`, `TestWaitReadyInvalidMaterialAndTLSMTLSVerification`, redirect test. |
| F4 | `deploy/snapshot.sh` materialises the exact expected commit via `git archive` into a private temp directory, validates Git tree modes (rejects symlink/gitlink/special entries), required paths, relative paths and sensitive-looking names, applies an optional candidate patch once to the clean snapshot (never the caller worktree), and writes mode/SHA-256/path manifests. `deploy/build.sh` and `deploy/build-container.sh` consume only this snapshot, enforce controlled Go env, refuse unsafe outputs, and build-container assembles an allowlisted context and validates before Docker metadata/cache/build access; failure cleanup removes only uniquely owned tags and writes `FAILED` without a receipt. | `TestD06RSnapshotExactIsolationAndRejections`, `TestD06RSnapshotContextAllowlistAndMarkerIsolation`, `TestD06RBuildScriptSnapshotIsolationAndNegatives`, `TestD06RBuildContainerRejectsBeforeDockerAndFailureReceipt`; synthetic safe markers prove ignored/untracked secret-like files never enter snapshot/context/build failure receipt. |
| F5 | Container recipe updated to Alpine 3.24.4 immutable amd64 digest with explicit v3.24 main/community signed repositories and exact observed package lock; Go archive URL/SHA-256 and module pins unchanged; runtime route is linux/amd64 UID 10001 with no EXPOSE/ports and fail-closed startup. Old Alpine 3.20 image is historical lab-only evidence. | `TestDeployDockerfileAndScriptSecurityPolicy`, actual container build/smoke/inspection under `/media/data/opencode/rbee/evidence/d06r/applied-validation/container/image/`; scanner tools/databases absent → explicit scanner gate BLOCKED. |
| F6 | Added opt-in `TestD06RSupervisorLabLifecycleAndPolicy` (`RBEE_SUPERVISOR_LAB_TEST=1`) using actual disposable Supervisor 4.2.5 parser and `supervisord`/`supervisorctl`, generated config based on `deploy/supervisord-rbee.conf.example`, owned authenticated Xvfb displays, protected lock dir and dedicated credentials; exercises parsed directives, no autostart, readiness independent of `RUNNING`, explicit start, competing/distinct displays, graceful exit 0/old process gone, restart identity/old lease/outcome/focus invalidation, post-kill no auto-restart, explicit reset/restart, startup-failure no retry, bounded rotation/redaction and timeout-only SIGKILL escalation. | Real local execution evidence `/media/data/opencode/rbee/evidence/d06r/applied-validation/supervisor/`; target VDI Supervisor/user policy remains external and is not claimed as production approval. |
| F7 | Added repeated in-process executor lifecycle/join tests and HTTP-level expired/foreign/stale lease denial accounting tests, preserving documented validated request-ID audit semantics. | `TestD06RRepeatedExecutorProbeLeaseShutdownCycles` (12 healthy periodic-cycle, 3 fault, 2 blocked-logger cycles; all worker/maintenance/lifecycle channels joined; resource observation `fds 6→6, goroutines 2→2, types unchanged`), `TestD06RRepeatedHTTPHandlerSlotCycles`, `TestD06RHTTPExpiredStaleForeignLeaseDenialAccounting` (clock-expired typed `lease_expired`; expiry-cleanup `lease_not_found`; foreign/stale commands and foreign status each exactly one denial, no input; accepted replay/outcome stable), `TestD06RStaleReleaseObserverDoesNotFaultOrCountLaterLease`. |

### Original gate mapping (corrected rows)

| Gate | Historical record | D06-R result and correction |
|---|---|---|
| D06-T03 | PASS using candidate reverse-apply against live worktree | Corrected: exact verified snapshot only; caller dirty/ignored/ancestor workspaces cannot affect build; negative snapshot/patch/symlink/output tests pass; actual candidate host snapshot build recorded under `/media/data/opencode/rbee/evidence/d06r/candidate-validation/` and `/media/data/opencode/rbee/evidence/d06r/applied-validation/`; source manifest is exact snapshot content, not a Git commit or byte-identical reproducibility proof. |
| D06-T04 | PASS with Alpine 3.20 container recipe | Corrected: supported Alpine 3.24.4 amd64 digest and exact package lock; snapshot allowlist context and image inspect/config/history/rootfs recorded; actual smoke passes; OS/image-secret scanners unavailable → BLOCKED; container-native Xvfb event smoke remains D07/blocked; initial D06 image is historical only. |
| D06-T13 | BLOCKED (Supervisor tool absent) | Local D06-R real isolated Supervisor 4.2.5 test passes; target VDI Supervisor/account policy remains external; no host service modified. |
| D06-T15 | PASS with finite deadline/loopback readiness | Corrected shared absolute deadline/no late results, literal loopback same-origin metrics, strict state parser, descriptor-safe bounded token reader and mixed-profile rejection; existing exit status contract 0..6 retained; readiness is not ownership/reset proof. |
| D05 T26 | PARTIAL (separate in-process repetition gap) | Closed in-process coverage by `TestD06RRepeatedExecutorProbeLeaseShutdownCycles` and `TestD06RRepeatedHTTPHandlerSlotCycles`; original D05 T26 evidence remains historical and mapped. |
| D05-R R04 | PARTIAL (expired/stale observer denial accounting gap) | Closed HTTP denial accounting by `TestD06RHTTPExpiredStaleForeignLeaseDenialAccounting` and observer metric invariance by `TestD06RStaleReleaseObserverDoesNotFaultOrCountLaterLease`; existing `TestStaleReleaseObserverDoesNotFaultNewLease` retained. Expired lease observed through deterministic clock seam returns typed `lease_expired`; real expiry cleanup yields `lease_not_found`/`lease_required` and is documented/tested separately. Validated request-ID command audit logging deviation (original T27) preserved. |

### Required closure matrix C01–C18

| ID | Result | Evidence / named verification |
|---|---|---|
| C01 | PASS | Exact baseline `47282da…`, CI `50106356350` success (`baseline-ci-runs-50106356350*.json`), toolchain/pins verified, original checkout clean before/after. |
| C02 | PASS | `TestD06RWaitReadySharedAbsoluteDeadlineNoLateReady` shared deadline/no late ready; elapsed bounded. |
| C03 | PASS | Slow health/ready/body/metrics and expired-parent no-later-request tests; coherent paired observation; earlier concrete error retained for genuinely failed attempts. |
| C04 | PASS | Existing `TestWaitReadyClassifiesHealthReadyAndMetricsStates`, `TestWaitReadyDistinguishesUnreachableSaturationAndProcessExit`, `TestWaitReadyInvalidMaterialAndTLSMTLSVerification`, new parser/same-origin tests; no native work/lease/restart from probe. |
| C05 | PASS | `TestD06RWaitReadySameOriginLoopbackAndProfileValidation` rejects cross-port/nonloopback/scheme/query/path before credentials, accepts valid TLS/token/mTLS, no redirect following/proxy. |
| C06 | PASS | `TestD06RParseMetricsStateAndAmbiguity`: strict one-active-known state; ambiguous/malformed/oversized unknown; no raw response/token leak. |
| C07 | PASS | Token FIFO/symlink-to-FIFO/device/growth/mode/empty/control tests and D04 credential/profile regressions; descriptor-safe reader shared; no secret output. |
| C08 | PASS | Snapshot exact isolation/rejection tests and host build negatives: dirty/staged/untracked caller changes, ignored `go.work`, ancestor workspace, wrong SHA/toolchain, missing path, symlink/gitlink/sensitive/disallowed/binary patch, output symlink/inside/nonempty reject; candidate snapshot builds new files only. |
| C09 | PASS | `TestD06RBuildContainerRejectsBeforeDockerAndFailureReceipt`, context marker isolation tests; actual container manifest records source/context hashes, patch SHA, image ID/platform/user/config/history/rootfs; failed build leaves `FAILED`, no receipt, removes only owned tags. |
| C10 | PASS (linux/amd64 local) | Supported Alpine 3.24.4 digest verified via official release metadata/Docker Hub and local inspect; actual image build/smoke passes with exact lock and unchanged Go/module pins; arm64 remains external. |
| C11 | BLOCKED/PARTIAL (external scanners/container-native); image inspection PASS | `image-inspect.json`, `image-history.json`, `rootfs-inventory.txt`, package/repository inventories recorded; approved OS/package vulnerability and image-secret scanners absent (recorded BLOCKED, no clean-scan claim); container-native Xvfb event smoke separately BLOCKED/D07. |
| C12 | PASS (local isolated Supervisor 4.2.5) / external target VDI | `TestD06RSupervisorLabLifecycleAndPolicy` real parse/start/stop/kill/startup-failure/escalation evidence under `/media/data/opencode/rbee/evidence/d06r/applied-validation/supervisor/`; target VDI Supervisor/account policy remains external; static policy test remains. |
| C13 | PASS | `TestD06RRepeatedExecutorProbeLeaseShutdownCycles` and `TestD06RRepeatedHTTPHandlerSlotCycles`; channels joined, queues/timers cleared, resource observations stable, race-clean; D05 T26 mapped. |
| C14 | PASS | `TestD06RHTTPExpiredStaleForeignLeaseDenialAccounting`, `TestD06RStaleReleaseObserverDoesNotFaultOrCountLaterLease`, existing stale observer/lease tests; exactly-once denial and no input; replay/outcome preserved; R04 mapped. |
| C15 | PASS | Shipped CLI refusal matrix 18/18 (`cli/cli-checks.log`), strict config/profiles/scopes, token/mTLS sequential rotation/rollback, independent owned displays, crash/reset, live SDK/native smoke and metrics redaction tests; no unsafe deployment option. |
| C16 | PASS (host/native/lab/private-net/Supervisor) / container-native external | Native fixture/coverage/repetitions, D06 lab and D04 private-netns rerun evidence under `candidate-validation/native/` and `applied-validation/native/` and `private-network/`; no real browser or arm64 claim. |
| C17 | PASS (known Go advisories deferred) | Full candidate/applied ordinary/race/CGO0/vet/build/module/static/race20 matrix and focused tests recorded; historical evidence preserved; D06-T03/T04/T13/T15 and T26/R04 mapped; no secrets/logs/binaries/evidence in patch; govulncheck exit 3 known three deferred Go 1.26.12 findings only. |
| C18 | PASS (local delivery) / PUBLICATION PENDING | Final incremental patch `rbee-d06r-47282da.patch` (SHA-256, bytes, lines and file inventory recorded in the external `D06-R-REPORT.md`) generated from actual files; `git apply --check` and fresh baseline application pass; changed-file hashes/modes match; applied-tree validation evidence `/media/data/opencode/rbee/evidence/d06r/applied-validation/`; successor CI pending publication; original checkout unchanged; STOP before D07/D08. |

### Validation executed

All commands ran in the isolated candidate or fresh applied tree with Go
1.26.11 and `GOTOOLCHAIN=local` under `/media/data/opencode/`. Evidence for the
candidate is under `/media/data/opencode/rbee/evidence/d06r/candidate-validation/`;
evidence for the applied tree is under `/media/data/opencode/rbee/evidence/d06r/applied-validation/`;
preflight evidence is under `/media/data/opencode/rbee/evidence/d06r/preflight/`.

| Check | Candidate result | Applied-tree result |
|---|---|---|
| `git diff --check`; `gofmt -l cmd internal pkg integration` | exit 0; no format output (`diff-check.log`, `gofmt.log`) | exit 0; no format output (`diff-check.log`, `gofmt.log`) |
| `go mod verify`; `go mod tidy`; module hash diff | exit 0; `all modules verified`; module files unchanged (`go.mod`/`go.sum.before` vs after) | exit 0; `all modules verified`; module files unchanged (`go.mod`/`go.sum.before` vs after) |
| `go test -count=1 -v -timeout 15m ./...` | exit 0; **590 top-level pass, 1 conditional skip (private-netns-gated), 0 fail; 645 subtests pass** (`test-full-v.log`) | exit 0; **590 top-level pass, 1 conditional skip (private-netns-gated), 0 fail; 645 subtests pass** (`test-full-v.log`) |
| Ordinary coverage (`go test -count=1 -coverprofile=... ./...` + `go tool cover -func`) | exit 0; **78.6% total statements** (`coverage-summary.txt`, `coverage-func.txt`) | exit 0; **78.6% total statements** (`coverage-summary.txt`, `coverage-func.txt`) |
| `go test -race -count=1 -timeout 20m ./...` | exit 0 on rerun; first full run hit one timing-sensitive existing `TestMetricsBudgetIsIndependentOfNativeWork` assertion under concurrent package load; standalone race 10/10 passed and full race rerun passed (`test-race.log`, `test-race-server-rerun.log`) | exit 0; full race suite pass (`test-race.log`, `test-race-status.txt`) |
| `CGO_ENABLED=0 go test -count=1 -timeout 15m ./...` | exit 0 (`test-cgo0.log`) | exit 0 (`test-cgo0.log`) |
| `go vet ./...`; `CGO_ENABLED=0 go vet ./...`; `go build ./...`; `./autobuild.sh all` | all exit 0 (`vet.log`, `vet-cgo0.log`, `build.log`, `autobuild.log`) | all exit 0 (`vet.log`, `vet-cgo0.log`, `build.log`, `autobuild.log`) |
| `staticcheck ./...` (2026.2.2/0.8.2); `shellcheck -x` (0.10.0 on tracked scripts + `deploy/snapshot.sh`) | both exit 0 with no findings (`staticcheck.log`, `shellcheck.log`) | both exit 0 with no findings (`staticcheck.log`, `shellcheck.log`) |
| `govulncheck ./...` | exit 3: only known reachable Go 1.26.11 standard-library findings `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049` (fixed in Go 1.26.12; deferred); no new reachable finding (`govulncheck.log`, `govulncheck-status.txt`) | exit 3: only known reachable `GO-2026-7052`/`7051`/`7049` (deferred; fixed in Go 1.26.12); no new reachable finding (`govulncheck.log`) |
| Focused repeated `go test -race -count=20 -timeout 20m ./cmd/rbee ./cmd/rbee-deploy ./internal/deployment ./internal/config ./internal/executor ./internal/metrics ./internal/ratelimit ./internal/security ./internal/server ./integration ./pkg/client` | exit 0 across all listed packages (`cmd/rbee`, `internal/deployment`, `internal/executor`, `internal/server`, etc.; repeated 20 iterations each under race) (`test-race20.log`, `test-race20-status.txt`) | exit 0 across all listed packages; repeated 20 iterations under race pass (`test-race20.log`, `test-race20-status.txt`) |
| Native fixture under owned authenticated Xvfb (`owned-xvfb-run.sh ... go test -count=1 -tags nativex11 -run '^TestNativeX11(Focus)?Fixture$' -v ./internal/desktop/native`) | exit 0; 2 top-level tests/2 subtests pass; FD observations recorded (`native/exact-go-test.log`) | exit 0; 2 top-level tests/2 subtests pass (`native/exact-go-test.log`) |
| Native 20 fresh / 20 same-server repetitions and native tagged coverage | native tagged coverage 60.5%; 20/20 fresh and 20/20 same-server repetitions pass (`native/fresh-summary.log`, `native/same-summary.log`) | native tagged coverage 60.5%; 20/20 fresh and 20/20 same-server repetitions pass (`native/fresh-summary.log`, `native/same-summary.log`) |
| `RBEE_DEPLOY_LAB_TEST=1 go test -count=1 -tags nativex11 -run '^TestD06Lab' -v ./internal/desktop/native` | exit 0; `TestD06Lab*` own-display suite passes with repeated cycles and stable observations (`lab/lab-tests.log`) | exit 0; `TestD06Lab*` own-display suite passes with repeated cycles and stable observations (`lab/lab-tests.log`) |
| Private-netns `run-private-network.sh` (`unshare -Urn` with dummy private IPv4/IPv6) | exit 0; 1 top-level/4 subtests pass, 0 skip under `unshare -Urn` with dummy RFC1918 `10.200.0.1` and IPv6 `fd06:1234::1` (`private-network/private-network.log`) | exit 0; 1 top-level/4 subtests pass, 0 skip (`private-network/private-network.log`) |
| Real isolated Supervisor (`RBEE_SUPERVISOR_LAB_TEST=1 go test -count=1 -tags nativex11 -run '^TestD06RSupervisorLabLifecycleAndPolicy$' -v ./internal/desktop/native`) | exit 0; real isolated Supervisor 4.2.5 parse/start/stop/kill/startup/escalation test passes (`supervisor/supervisor-lab.log` + persistent artifacts) | exit 0; real isolated Supervisor 4.2.5 test passes (`supervisor/supervisor-lab.log` + persistent artifacts) |
| Shipped binary CLI remote-refusal matrix (`scripts/cli-refusal.sh`) | exit 0; 18/18 refusal cases exit nonzero with port 39999 closed (`cli/cli-checks.log`) | exit 0; 18/18 refusal cases exit nonzero with port 39999 closed (`cli/cli-checks.log`) |
| Actual candidate host snapshot build (`deploy/build.sh --expected-rev 47282da... --candidate-patch ...`) and snapshot negative tests | exit 0; candidate snapshot host build succeeds; snapshot/negative matrix passes (`host-build-rbee/`, `host-build.log`, `host-build-status.txt`) | exit 0; applied candidate snapshot host build succeeds (`host-build-rbee/`, `host-build.log`, `host-build-status.txt`) |
| Actual container build/smoke/inspection (`deploy/build-container.sh --expected-rev 47282da... --candidate-patch ...`) under Alpine 3.24.4 | exit 0; Alpine 3.24.4 image build/smoke/inspection passes; exact source/context/image manifests under `container/image/`; scanner/container-native gates BLOCKED as documented | exit 0; Alpine 3.24.4 image build/smoke/inspection passes; exact manifests/history/rootfs under `container/image/` |
| Fresh applied-tree patch check/application/changed-file hash comparison | `git apply --check` and fresh application pass; changed-file hashes/modes match candidate tree; applied validation run recorded | — |

### Supervisor, container, scanner and external gate status

- **Real Supervisor:** Local opt-in test passed (`supervisor/supervisor-lab.log`, persistent `parsed-main-config.json`, `main-supervisord.log`, child logs and `observations.txt`): Supervisor reported `STARTING` while independent readiness returned ready (~0.6s), then `RUNNING`; graceful stop logged `stopped: rbee (exit status 0)` (~0.55s) with old PID gone before replacement; post-kill logs showed no auto-restart (spawn count stable 2→2) until explicit reset/restart; startup failure logged exit status 1 and `gave up ... FATAL` with spawn count 1 and no retry; stubborn owned process ignored TERM and Supervisor escalated to SIGKILL only after `stopwaitsecs=1` (~1.56s). The disposable Supervisor 4.2.5
  environment is in `/media/data/opencode/rbee/d06r-supervisor-4.2.5-venv`
  (verified PyPI metadata cached under preflight; no host packages/accounts or
  host supervisord changed). Parsed configuration evidence verifies one Unix
  control socket `chmod=0700`, no inet HTTP server, `autostart=false`,
  `autorestart=false`, `startretries=0`, `startsecs=2`, `stopwaitsecs=45`,
  `stopsignal=TERM`, `stopasgroup=false`, `killasgroup=false`, configured
  owned `user`, bounded rotated logs and non-secret `DISPLAY`/`XAUTHORITY`
  paths. Target VDI Supervisor/user policy remains an external operator gate.
- **Container:** Final applied snapshot was built with `docker build --pull=false --platform linux/amd64` from the verified allowlisted context and Alpine 3.24.4 digest; exact package lock, image inspect/config/history, rootfs inventory and smoke logs are recorded under `applied-validation/container/image/`. Runtime user is `10001:10001`, no ports are exposed, `ldd` reports no missing libraries and startup without mounted config/display fails closed. Old Alpine 3.20 image remains historical
  lab evidence only and is not recommended for new deployment. The runtime
  smoke verifies UID 10001, no exposed ports, ldd closure, helper help and
  fail-closed startup without mounted config/display. A small authenticated
  Xvfb native event smoke inside the updated image is BLOCKED for this run
  because it requires an owned display/container-native fixture without host
  socket/mount/network-policy weakening; this is a separate D07/container-native
  gate. Actual browser, real VDI, native arm64 CGO and external CodeQL remain
  external/blocked.
- **Scanners:** no approved `trivy`, `grype`, `syft`, `docker scout`,
  `osv-scanner`, image secret scanner binary/database is installed in the
  authoring environment (availability recorded under `candidate-validation/container/scanner-availability.log` and `applied-validation/container/scanner-availability.log`).
  OS/package vulnerability and image-secret scanning are therefore explicitly
  **BLOCKED**, not reported clean. Source manifest/allowlist checks and grep
  inspection are not scanner substitutes. Only Go stdlib reachable advisories
  are the already documented deferred `GO-2026-7052`/`7051`/`7049`; no new
  reachable finding was reported; `govulncheck` exit 3 is preserved.
- **Publication:** **LOCAL PASS / PUBLICATION PENDING** — successor GitHub Actions CI must pass after the maintainer publishes this offered patch; baseline CI `50106356350` applies to `47282da` only. No commit, push, merge, tag, PR, release or production deployment was performed.

### Recorded first failures and fixes

- First deterministic/new readiness test iteration exposed a test handler
  cancellation synchronization gap (`readyDone` channel added) and full-suite
  load exposed a real partial-observation bug: a deadline-expired later health
  or ready request cleared a previously completed coherent unready pair and
  produced `timeout_timeout`/`unreachable` instead of `unready`. `WaitReady`
  was corrected to keep only complete same-attempt health/ready pairs and never
  publish a partial pair; tests were rerun repeatedly clean.
- First full ordinary run on the candidate failed those two readiness tests
  (590 pass/2 fail/1 skip); after the correction the rerun passed **590 top
  level pass/1 conditional skip/0 fail, 645 subtests pass**.
- First full race run hit one timing-sensitive existing
  `TestMetricsBudgetIsIndependentOfNativeWork` assertion under concurrent
  package load (third scrape got refilled token); standalone race
  `-count=10` and full race rerun passed. A later applied-tree repeated race
  run hit the same wall-clock-dependent assertion, so the root test
  nondeterminism was removed with an optional nil-default `Now` clock seam in
  `internal/ratelimit.Config` and a fixed test clock; all rate-limiter
  semantics remain unchanged under production `time.Now`, and repeated race
  validation was rerun on the final applied patch. This was recorded rather
  than hidden and did not require weakening any assertion.
- Applied repeated race validation also exposed an existing
  `TestFocusLogsRedactTokenAndWindowID` false positive when the nanosecond JSON
  log timestamp happened to contain `7777`; the test now strips only the
  uncontrolled `time` field from decoded log records before asserting that
  neither the focus token nor the window ID appears, preserving the redaction
  assertion (race 50/50 rerun clean).
- A load-constrained candidate focused rerun exposed the Supervisor lab test
  reusing one fixed 20-second context across its multi-stage lifecycle (more
  than 50 seconds wall time under shared host load); the test context now uses
  a two-minute upper bound while each `supervisorctl` operation and
  `stopwaitsecs` remains individually bounded. Focused validation was rerun
  clean after this test-only fix.
- First Supervisor lab attempt exposed AF_UNIX path length >108 bytes when
  using long `t.TempDir` names, then a parsed-`nodaemon` CLI/effective option
  mismatch and a native focus observation before receiver window creation;
  test config/temp paths and receiver ordering/parser assertions were corrected.
  A later log-rotation load step hit the bounded 429 rate limit, which is
  accepted alongside 401 while still asserting redaction/rotation. The final
  real Supervisor test passed with actual graceful exit status 0, no auto-
  restart/retry, and timeout-only escalation logs.
- Static check fixes: ShellCheck SC2015/SC2034/SC2317 in new snapshot/build
  scripts were corrected (explicit `if` checks, SC2034 annotations for sourced
  snapshot outputs, cleanup return rather than unreachable echo) and rerun
  clean; no production security check was weakened.
- The first applied-tree container build reached the post-smoke inspection but
  failed because the runtime BusyBox `find` does not implement GNU `-printf`;
  the script had already preserved the failed attempt evidence (`FAILED`, logs,
  package/image inspection) and removed only its owned tags. Rootfs inventory
  was changed to BusyBox-supported `find ... -exec stat -c "%A %a %u:%g %n"`,
  the patch reapplied to a fresh clone and container/static validation rerun.

### Remaining limitations and deferred gates

- Go 1.26.11 advisories `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049`
  remain OPEN/DEFERRED pending coordinated Go 1.26.12/CROWler migration;
  `govulncheck` exit 3 is not a clean-scan claim.
- No approved OS/package vulnerability or image-secret scanner/DB was available;
  those gates are BLOCKED. No byte-identical container reproducibility claim is
  made without repeated identical-input evidence; image manifests/history/
  rootfs inventories are provenance records, not signatures.
- Real native arm64 CGO execution, real browsers/VDIs, container-native Xvfb
  event smoke, external CodeQL and production target VDI Supervisor/user policy
  are not qualified here (D07/external). X11 same-display clients remain a
  shared trust domain; the per-display launcher only enforces cooperation of
  processes sharing the trusted lock namespace. Readiness is not ownership or
  reset proof; RobotGo mid-CGO display loss requires supervisor reset; no
  automatic restart/retry or unsafe overlapping rotation is provided.
- Successor CI on the published candidate is pending maintainer publication;
  baseline CI `50106356350` is not candidate CI. No remote activation,
  CROWler edits or D07/D08 work was performed.


## D07 baseline restoration, deployment safety closure and native qualification

This section records the incremental D07 gate on the exact published baseline
`73bfeb5afb39579abedbe9a21157741c32da5f3a` (`develop`, `minor code clean up`).
All historical C01–C04, D00, D02, D02-R, D03, D04, D05, D05-R, D06 and D06-R
sections above are preserved unchanged as historical evidence; no historical
prose, patch hash or earlier lab claim was rewritten or re-scoped. The original
checkout `/home/pzaino/workspace/github/RBee` was inspected once and remained
clean at that baseline before and after the work. All source edits, builds,
test evidence and temporary resources were kept in the isolated workspace
`/media/data/opencode/rbee/d07-73bfeb5-20261218` and under
`/media/data/opencode/`; no commit, tag, push, merge, PR, production deployment
or CROWler edit was performed. Remote activation remains refused by the shipped
CLI (`server.allow_remote=false`, `api.enable_v1=false` by default).

### Baseline failure and P0 restoration

GitHub Actions run `50313770658` on exact baseline `73bfeb5afb39579abedbe9a21157741c32da5f3a`
failed in the `build` job (`155198444729`) at the `Test` step; the `native-x11`
job (`155198443986`) succeeded. The failure was reproduced locally:
`go test ./internal/deployment` failed to compile `internal/deployment/readiness_test.go`
with undefined `fastReadiness`, `writeTokenFile`, `generateReadinessPKI` and
`caCertFile` after four `TestWaitReady...` tests and their helpers were removed
from the D06-R closure. Baseline preflight logs and job JSON are recorded under
`/media/data/opencode/rbee/evidence/d07/preflight/` (`run.json`,
`jobs-50313770658.json`, `baseline.log`, `baseline-deploy-test.log`).

P0 restored the four historical `TestWaitReady...` tests and all helpers from
`740dc55` into `internal/deployment/readiness_test.go` without weakening any
D06-R/D07 coverage. The D06-R readiness tests that had occupied that filename
were preserved in `internal/deployment/readiness_d06r_test.go`; the existing
Linux-specific test remains `internal/deployment/readiness_linux_test.go`. The
baseline ordinary suite then passed. Test inventory reconciliation
(`preflight/test-inventory.txt`) counts: D06-R `740dc55` 598 tests, baseline
`73bfeb5` 594 tests (the four restored tests were the missing delta), current
candidate 610 tests; tests missing versus `73bfeb5` and versus D06-R are both
zero. The historical named-test reference `TestRequestOutcomeRetentionAndCapacityBounds`
at line 31 above is explicitly historical replacement prose, not a missing
current test; `preflight/test-doc-resolution.txt` records that resolution.

### P1 deployment/runtime/observability closure F2–F6

| Gap | Pre-fix reproduction | Implemented correction | Regression tests |
|---|---|---|---|
| F2 exact snapshot provenance | A tree containing an `export-ignore` attribute had 160 canonical Git tree paths but `git archive` materialised 159 files; caller Git configuration/attributes/replace refs could alter the result. | `deploy/snapshot.sh` materialises directly from the canonical Git object database with a scrubbed environment and disabled replace refs/attributes/filters/hooks; validates entry modes/paths/sensitive names; compares every materialised file's mode and SHA-256 with the tree manifest. Candidate patches are parsed and full-index/mode/path/rename metadata validated, applied once against an exact temporary candidate repo/tree, and the resulting changed-path set compared with the patch; the caller worktree/index is never patched. | `TestD07SnapshotCanonicalTreeIgnoresAttributesAndReplacementRefs`, `TestD07SnapshotCandidatePatchValidationRejectsMetadataAndPathAbuse`, `TestD07SnapshotCopyContextAllowlist`, `TestD07SnapshotRejectsMalformedInventory` and existing D06-R snapshot tests. |
| F3 controlled host build | An inherited `CGO_CFLAGS=-DHOSTILE_D07_F3_MARKER=1` reached 146 gcc invocations and an inherited `GOAMD64=v3` appeared in build info; the old manifest recorded neither. | `deploy/build.sh` clears inherited CGO/compiler/pkg-config/CXX/tool/experiment/cache overrides, pins `GOAMD64=v1` and private `GOTMPDIR`, verifies effective `go env`/tool identity, checks ELF/ABI with `readelf`, dependency closure/static-or-dynamic handling with `ldd`, and module/tool/flags in `go version -m`; writes manifest schema 3. | `TestD07BuildScriptControlledEnvironmentAndToolIdentity`, `TestD07BuildScriptRejectsHostileEnvironment`, existing D06-R build isolation tests. |
| F4 container classification/ownership | A fake Docker exiting 125 was accepted as an expected negative, wrote a manifest and skipped cleanup; per-tag concurrent builds could race. | `deploy/build-container.sh` holds an owner-only per-tag `flock` and refuses pre-existing tags; negative smokes require exact RBee exit 1 and exact bounded expected diagnostics for missing display, missing config and invalid profile (Docker engine statuses/signals/exit 0/unrelated diagnostics fail); image ID is re-inspected unchanged after smoke; failed attempts write `FAILED`, keep no valid manifest and remove only owned tags; manifest schema 4; rootfs inventory uses a disposable container plus `docker export` and is labelled as metadata, not a security scan. | `TestD07BuildContainerNegativeSmokeClassification`, `TestD07BuildContainerTagLockOwnershipAndCleanup`, existing D06-R container rejection/receipt tests. |
| F5 descriptor-safe bounded config load | Config FIFO opens blocked until subprocess timeout; `/dev/null` was processed as an ordinary empty config and a `0620` group-writable config was accepted. | Shared `internal/regularfile` opener (`O_NONBLOCK|O_CLOEXEC|O_NOCTTY` on Linux; explicit non-Linux fallback) is reused by `internal/security` and `internal/config`. Config loader validates the same opened descriptor with `fstat` (regular, non-empty, bounded size, not group/other writable), reads boundedly and rejects growth/replacement; no import cycle. | `TestD07ConfigLoadRejectsNonRegularMaterialWithBoundedSubprocess` (FIFO, symlink-to-FIFO, path replacement, device/directory, empty/oversize/mode, trusted-regular compatibility), `TestD07ConfigLoadRejectsGrowthAfterStat`, existing D04/D06-R security reader tests. |
| F6 readiness deadline | A deadline crossing between metrics response and parsing could publish a fault/drain classification from stale metrics. | `WaitReady` rechecks the absolute shared deadline after metrics parsing and discards late metrics; the nil-default test hook is limited to injecting the crossing. | `TestD07WaitReadyDeadlineCrossingDuringMetricsParsingCannotClassify` and existing `TestD06RWaitReady*` tests. |
| F6 observability/audit | Needed explicit concurrency/retained-heap/render-allocation proof and audit redaction/adversarial coverage for all JSON/text debug/info paths. | Added concurrent metrics mutation/render and retained-heap vs cumulative-allocation observations; verified request-ID audit field policy explicitly instead of silently changing audit semantics. | `TestD07ReconciliationConcurrentMetricsTrafficAndBoundedAllocations`, `TestD07AuditRedactionFormatsLevelsAndOpenRequestIDPolicyDeviation`. |

The audit behavior is an explicit **OPEN POLICY DECISION**: validated opaque
request IDs are intentionally included in command outcome/conflict/rejection
audit records and request-outcome reads, while credentials, tokens, typed text,
raw backend errors, lease IDs, focus tokens and raw X11 window IDs remain
redacted and metrics contain no dynamic identifiers. This preserves the
established audit contract and records the deviation from the original D05 T27
wording for maintainer decision; it is not silently claimed as full text
compliance. Historical D05 T26 (repeated in-process lifecycle/join coverage) and
D05-R R04 (expired/stale/foreign denial accounting) evidence remains preserved
and is supplemented by the D06-R repeated lifecycle/HTTP denial tests and D07
traceability tests.

### D07 qualification gate ledger (G01–G22)

| Gate | Result | Evidence |
|---|---|---|
| G01 baseline/pre-flight | PASS | Exact baseline clean, CI failure/job evidence and local compile failure reproduced (`preflight/run.json`, `jobs-50313770658.json`, `baseline-deploy-test.log`). |
| G02 P0 readiness restoration | PASS | Four historical `TestWaitReady...` tests and all helpers restored from `740dc55`; D06-R tests preserved separately; missing tests versus `73bfeb5`/D06-R = 0 (`preflight/test-inventory.txt`, `p0-restored-deploy-test.log`). |
| G03 F2 canonical snapshot | PASS | Canonical Git-object materialisation with exact mode/hash equality, isolated Git/attributes/replace refs, full patch metadata/tree validation; before/after reproduction and safety tests pass (`preflight/f2-*`). |
| G04 F3 controlled host build | PASS | Inherited hostile CGO/GOAMD64/compiler/cache environment cleared and verified; ELF/readelf/ldd/build-info checks; schema 3 manifest (`preflight/f3-*`, host build evidence). |
| G05 F4 container safety | PASS | Exact negative classification, owned-tag flock/cleanup, post-smoke image-ID re-check, disposable-export rootfs inventory, schema 4 manifest; pre-fix fake Docker exit 125 reproduced and corrected (`preflight/f4-*`). |
| G06 F5 config loader | PASS | Shared descriptor-safe opener, fstat/bounds/mode/regular checks, no FIFO block or path growth; security/config tests pass (`preflight/f5-*`). |
| G07 F6 readiness deadline | PASS | Post-parse absolute deadline recheck prevents stale metrics fault/drain classification (`p1-readiness-parse-test.log`). |
| G08 F6 metrics allocation/heap observation | PASS | Concurrent metrics mutation/render, bounded render allocations and retained heap observed separately from cumulative allocation (`p1-d07-server-tests*.log`, candidate/applied traceability tests). |
| G09 F6 audit/redaction policy | PASS with open policy decision | JSON/text debug/info redaction tests cover credential/error/typed/focus/lease/backend/request-ID separation; request-ID audit inclusion recorded as **OPEN POLICY DECISION** (`d07_audit_test.go`, `d07_traceability_test.go`). |
| G10 P1 regression and full baseline | PASS | New safety/observability tests pass; ordinary full suite restored and passing; no weakened assertion or skipped failure (`preflight/p1-*`, candidate/applied validation evidence). |
| G11 native owned Xvfb fixtures | PASS | Exact owned Xvfb fixture 2 top-level/2 subtests pass (60.5% native tagged coverage); 20/20 fresh and 20/20 same-server repetitions pass with stable descriptors (`candidate/native/`, applied evidence). |
| G12 D06 lab + real Supervisor 4.2.5 | PASS (local lab) | Seven D06 lab tests pass with 6-cycle fd/goroutine stability (7→7); real isolated Supervisor 4.2.5 parse/start/stop/startup-failure/SIGKILL policy passes (parsed `stopwaitsecs=45`, `startsecs=2`, `startretries=0`, autostart/autorestart false; graceful exit 0; startup failure FATAL single spawn; escalation ~1.17s) (`candidate/lab/`, `candidate/supervisor/`). |
| G13 private-netns + shipped CLI refusal | PASS | Owned `unshare -Urn` IPv4 RFC1918 and IPv6 ULA `tls_token` + `mtls` transport pass; 18/18 shipped CLI remote-refusal cases exit 1 and leave the probe port closed (`candidate/private-network/`, `candidate/cli/`). |
| G14 actual host and container builds | PASS on final candidate/applied trees | `deploy/build.sh` candidate host build records schema 3, the complete canonical snapshot source manifest and verified ELF/ldd/build-info; `deploy/build-container.sh` builds the final pinned Alpine 3.24.4 amd64 image with exact context/package locks, schema 4, allowlisted context manifest, recorded image ID/config/history/rootfs inventory and classified negative smokes. Exact final identifiers/hashes/counts are in the final candidate and applied evidence manifests and the external D07 report. |
| G15 container-native Xvfb event smoke | PASS (local container lab) | Opt-in `TestD07ContainerNativeX11Smoke` ran the verified runtime binaries in a temporary derived image with owned Xvfb under `--network none`, read-only rootfs, UID 10001, `--cap-drop ALL`, no-new-privileges and isolated tmpfs; all 23 checks passed, 48 exact window-A events, 0 window-B/foreign/replay events, authoritative outcomes, release denial, graceful SIGTERM exit 0 and redacted logs (`candidate/container-lab-test*`, final/applied evidence). |
| G16 Chromium local browser fixture | PASS (controlled local fixture) | Real Chromium default and 1.25 display-scale variants pass: controlled fixture under owned Xvfb/bubblewrap, CDP, measured pointer mapping/window geometry, click, guarded type/keyTap, vertical/horizontal scroll, focus/stale guards, replay, authoritative outcome, release denial, restart and management-port unreachability (`candidate/browser-lab-test/browser-chromium-*.json`). |
| G17 Firefox local browser fixture | PASS (controlled local fixture) | Real Firefox default and 1.25 display-scale variants pass using the same controlled fixture via Marionette; both restarts and two-startup-attempt diagnostic handling verified (`candidate/browser-lab-test/browser-firefox-*.json`). |
| G18 target CROWler-compatible VDI | BLOCKED (external operator image) | No approved or disposable target VDI image/profile was available; existing unrelated host/CROWler images were not touched. Safe procedure: provision an isolated target VDI with dedicated unprivileged account/display/network namespace, run the shipped deployment qualification there, record external evidence; do not substitute host/container lab fixtures for target VDI qualification. |
| G19 real native arm64 | BLOCKED (platform) | Host is x86_64 with no arm64 hardware or `aarch64-linux-gnu-gcc`; QEMU emulation is not native qualification. CGO-free arm64 cross-build is a separate portability check only. |
| G20 two-Engine/two-VDI denial/resource coverage | PASS | Existing `TestD04TwoDesktopsIsolationAndContention` plus D06 lab dual-display/launch-guard, D06-R real Supervisor distinct-display/lease/outcome/focus invalidation, repeated-cycle resource stability and D07 config/container/resource tests cover independent identities, foreign/stale denials, no cross-display input and stable descriptors/goroutines. |
| G21 scanners/CodeQL/vulnerability scan | BLOCKED except govulncheck | `trivy`, `grype`, `syft`, `osv-scanner`, `gitleaks`, `semgrep`, `checkov`, `clair`, `aqua`, `dockle`, `hadolint`, `cosign`, `codeql` and Docker Scout are absent; OS/package/image-secret scanning and external CodeQL are BLOCKED, not clean. `staticcheck` exits 0; `govulncheck` exits 3 with only reachable Go 1.26.11 stdlib advisories `GO-2026-7052`/`7051`/`7049`, all fixed in Go 1.26.12, retained as a known deferred release risk pending coordinated migration (pin unchanged). |
| G22 final incremental patch and applied validation | PASS (local delivery) / publication pending | One final machine-generated incremental patch from actual baseline/candidate files, checked against the exact baseline with `git apply --check`, applied to a fresh baseline clone, changed-file modes/SHA-256 verified equal, and required validation rerun on the applied tree; exact patch hash/stat/inventory and evidence are recorded in `/media/data/opencode/rbee/evidence/d07/D07-REPORT.md`. Original checkout remains unchanged; successor CI/publishing pending maintainer action. |

### D07 validation commands and limitations

Validation used pinned Go `1.26.11` (`GOTOOLCHAIN=local`) with caches/temp under
`/media/data/opencode/.runtime/`. Candidate and applied validation included
`gofmt -l`, `git diff --check`, `go mod verify`, `go mod tidy` byte-diff,
`go test -count=1 -v ./...`, `go test -race ./...`, `CGO_ENABLED=0 go test ./...`,
`go vet ./...`, `CGO_ENABLED=0 go vet ./...`, `go build ./...`, `./autobuild.sh all`,
`staticcheck ./...`, `govulncheck ./...`, focused race repetitions, `shellcheck -x`
on deployment shell scripts, opt-in native Xvfb fixtures and coverage, D06 lab,
real isolated Supervisor 4.2.5, private-network-namespace transport, shipped CLI
refusal, host/container builds, container-native smoke, Chromium/Firefox local
fixtures, and a separate CGO-free arm64 cross-build. Exact commands, exit codes
and logs are in the candidate/applied evidence directories and the external D07
report; the final applied-tree run is the delivery evidence.

Limitations and open decisions remain explicit:

- **Browser page zoom limitation:** the local browser fixtures verify measured
  DPR/display scaling (1.0 and 1.25), window move/resize and pointer coordinate
  mapping, but browser UI page-zoom shortcuts are intentionally not exercised
  because RBee `keyTap` excludes modifier chords. Page zoom is therefore not
  qualified; no claim is made for arbitrary browser zoom or non-default browser
  UI geometry beyond the measured fixtures. Chromium/Firefox qualification is
  local controlled-fixture evidence, not target VDI/browser approval.
- **Target VDI / external gates:** target CROWler-compatible VDI, target
  Supervisor/account/browser policy, external CodeQL and approved OS/package/
  image-secret scanner binaries/databases remain BLOCKED/external. No clean-scan
  claim, byte-identical reproducibility claim or production deployment approval
  is made.
- **Go advisory risk:** `GO-2026-7052`, `GO-2026-7051` and `GO-2026-7049`
  remain reachable through Go 1.26.11 stdlib paths and fixed in Go 1.26.12;
  upgrading Go requires maintainer decision and coordinated CROWler validation
  and was not performed in D07.
- **Arm64/native:** only a CGO-free arm64 cross-build portability check is
  recorded; real native arm64 CGO/X11 execution remains BLOCKED.
- **Shared X11/trust boundary:** the per-display launcher lock remains
  cooperative among trusted orchestration; direct `rbee` invocation and
  arbitrary same-display X11 clients are outside its enforcement. Readiness is
  observation, not ownership or reset proof; mid-CGO display loss still needs
  supervisor reset. D07 did not activate remote management or v1 API.

### Appendix A: historical increment and test-ledger reconciliation

Historical delivery/test ledgers were reconciled against actual current source
and tests without changing historical prose. `preflight/test-inventory.txt`
records Git-tree test counts from D05 base through D06-R/D07 baseline and the
current candidate: D05 base `b8258d3` 531, D05-R `baed0ff` 550, D06 `47282da`
582, D06-R `740dc55` 598, D07 baseline `73bfeb5` 594, D07 candidate 610; no
historical test name is missing from the current tree. `preflight/test-doc-resolution.txt`
shows only the historical replaced-test prose `TestRequestOutcomeRetentionAndCapacityBounds`
(and the generic word `Tests`) as non-current names; all other named tests in
the historical sections resolve to current source tests.

| Historical increment | Published/evidence baseline | Preserved disposition and current reconciliation |
|---|---|---|
| C01–C04 | `e88e6cb...` current checkout base on reviewed `f0d2546...` | Historical section above unchanged; core security/SDK/executor/lease tests retained and exercised by D07 ordinary/race/full suite. |
| D00 | `e88e6cb7cba8debce70755bc01158c2153f9f1ed` | Historical reconciliation report preserved; no current test removal; D07 inventory and full suite include its baseline tests. |
| D02 | `654795661ad9f83e0ddbc20cdfc50ee01af0109e` | Historical native scroll/outcome tests preserved; D07 browser fixtures exercise v2 scroll plus replay/outcome semantics. |
| D02-R | `4b2d2ea9dd428dca6218c8e64df962e7da8e7574` | Historical Xvfb keeper/event/focus tests preserved; D07 owned native fixtures and 20/20 repetitions rerun them on current tree. |
| D03 | `6c34336db43b96df987855bd6893b254504aafcb` | Historical focus observation/guard tests preserved; D06 lab, D07 container-native and browser fixtures exercise focus guards/stale denial. |
| D04 | `bfd9ecbdda52bfbdf90a36a035614845e4f09d4a` | Historical transport/TLS/mTLS/listener/security tests preserved; D07 reruns private-netns and CLI refusal, and config reader hardening keeps D04 security fail-closed tests passing. |
| D05 | `5018a13d629c567e58ca874bd4a915180f357cd3` | Historical D05 T01–T32 table and restored wording above preserved; D05 T26 is mapped to D06-R repeated in-process lifecycle tests; T27 request-ID wording is explicitly an **OPEN POLICY DECISION** in D07; T08 historical wording remains not substituted. |
| D05-R | `b8258d32c44411d41b62f8350c7a4c5a3b03e8e1` | Historical R01–R15 table preserved; R04 historical partial is closed by D06-R HTTP denial accounting and D07 traceability/audit tests; D07 metrics concurrency/allocation tests add retained-heap/render evidence. |
| D06 | `baed0ff9cc17647a349f92435f90c390152a3d5f` | Historical D06-T01–T28 evidence preserved; corrected rows/T26/T27/T08 wording are not retroactively rewritten; D06 container schema 2 has been superseded by D06-R/D07 schemas 3/4 while historical Alpine 3.20/image evidence remains historical only. |
| D06-R | `47282da31ee0fc0667cdb485821ed182f7d3c33d` closure published at `73bfeb5...` | Historical F1–F7/C01–C18 and Supervisor evidence preserved; P0 restored four accidentally removed `TestWaitReady...` tests/helpers from `740dc55` while retaining D06-R tests; F2–F6 D07 safety/observability closure above adds new regression tests on top without weakening D06-R assertions. |
| D07 | `73bfeb5afb39579abedbe9a21157741c32da5f3a` | This section and the external `D07-REPORT.md` record baseline failure/P0 restoration, F2–F6 closure, G01–G22 local qualifications, blockers/open decisions, final patch and applied-tree evidence; D08/CROWler work was not started. |

## D08 release safety closure, traceability restoration and downstream security review

This appended section records the incremental D08 gate on exact published D07
baseline `e728cd27569842e4d9b245bc837203aa9006c9cf` (`develop`, parent
`73bfeb5afb39579abedbe9a21157741c32da5f3a`). The remote `develop` head and the
original checkout `/home/pzaino/workspace/github/RBee` were both verified at
that exact SHA and clean before work; the original checkout remained clean and
unmodified after all local validation. Every historical section above
(209,238 bytes, 1,969 lines, SHA-256
`af5bb9ff5a000921ac99a31d3b69a881ffbc3941a388db27bfde9ec333aa15bc`) is
preserved byte-for-byte as historical evidence, including D07's historical
schema 4 receipts and shifted-appendix prose; no historical text was edited or
retroactively certified. All work, caches, temporary clones and raw evidence
remain outside the source checkout under `/media/data/opencode/`; no commit,
tag, push, merge, PR, workflow/CI rerun, production deployment, D08 downstream
implementation or The CROWler change was created.

### D08 baseline, CI scope and restoration traceability (D08-01..04)

- **Exact-SHA CI:** GitHub Actions run `50345558819` on
  `e728cd27569842e4d9b245bc837203aa9006c9cf` completed `success` (push):
  `build` job `155309085265` passed Verify toolchain/modules, Build, Test,
  Test with race detector, Test without CGO and Vet; `native-x11` job
  `155309084400` passed the exact native X11 fixture with owned Xvfb
  (`-noreset -nolisten tcp`). This is exact-SHA public CI for the D07 commit,
  not evidence for D07 opt-in browser/container/Supervisor/scanner gates and
  not candidate CI.
- **CodeQL availability:** API query for CodeQL runs at the exact SHA returned
  `total_count=0`; repository workflow listing reports CodeQL workflow
  `disabled_inactivity`. Public unauthenticated code-scanning alerts API
  returned `401` (no access). No CodeQL scan or alert disposition is claimed.
- **Restored test bytes:** `internal/deployment/readiness_test.go` at D07
  (`e728cd`) is byte-identical to `740dc556c2dbef19b9b2aa39630ca104b85da808`
  (SHA-256 `aadf2f4cedc97251100570093de978bb4b986962f053ce67f7de15c4fe65c50f`).
  The displaced D06-R material in `internal/deployment/readiness_d06r_test.go`
  is byte-identical to the pre-restoration `73bfeb5` `readiness_test.go`
  (SHA-256 `175f98718994da859fe7ff51747a8ed96c55a6c3a604e492f6c99666ab799963`);
  `readiness_linux_test.go` is identical to `73bfeb5` (SHA-256
  `f896d8cc3c1e8cf385300e6880eb7bd237e836251ad78880e7cd14f6059e8496`). The
  four restored tests (`TestWaitReadyClassifiesHealthReadyAndMetricsStates`,
  `TestWaitReadyDistinguishesUnreachableSaturationAndProcessExit`,
  `TestWaitReadyValidationBoundsAndErrorClassification`,
  `TestWaitReadyInvalidMaterialAndTLSMTLSVerification`) plus helpers were
  restored alongside D06-R tests and the Linux FIFO test
  `TestD06RProtectedMetricsTokenFIFOAndSymlinkToFIFO`.
- **Inventory method/discrepancy solved:** D07 counts (598/594/610) were
  Git-tree `func Test...` counts, not all ordinary discovered top-level tests:
  the count includes helper subprocess functions, build-tagged/opt-in tests
  (`nativex11`), and Linux-conditional tests. Baseline `e728cd` has 610
  `func Test...` functions; current D08 has 613 (four added, one replaced:
  `TestD08BuildContainerOwnershipImmutableIDsAndReceipts`,
  `TestD08ContainerLabFakeQualificationIntegrity`,
  `TestD08ContainerLabFakeErrorMatrix`, `TestD08BrowserExecutableAvailability`,
  replacing `TestD07BuildContainerNegativeSmokeClassification`). Exact
  ordinary/tagged execution counts are reported with the command evidence
  below; no test was deleted or weakened. `docs/release-validation.md`'s
  earlier named-test errors are corrected in the crosswalk below without
  editing historical prose.
- **Published D07 gate-name correction (original semantics preserved):**
  original G01–G22 meanings are restored in the following crosswalk. In
  particular, D07's published G03–G09 had shifted original meanings; Appendix
  A below records the original IDs and actual existing tests/commands without
  renumbering them. The published D07 references
  `TestD07SnapshotCandidatePatchValidationRejectsMetadataAndPathAbuse`,
  `TestD07SnapshotCopyContextAllowlist`, `TestD07SnapshotRejectsMalformedInventory`,
  `TestD07BuildScriptRejectsHostileEnvironment` and
  `TestD07BuildContainerTagLockOwnershipAndCleanup` were not real top-level Go
  test functions; their actual assertions are covered by
  `TestD07SnapshotPatchMetadataAndPreimageSafety`,
  `TestD06RSnapshotContextAllowlistAndMarkerIsolation`,
  `TestD07SnapshotCanonicalTreeIgnoresAttributesAndReplacementRefs` subtests,
  `TestD07BuildScriptControlledEnvironmentAndToolIdentity` and D08's
  `TestD08BuildContainerOwnershipImmutableIDsAndReceipts` (including
  `shared_per-user_lock_rejects_same_tag_despite_TMPDIR_differences` and
  `final_and_legacy-stage-like_names_do_not_collide` subtests).

#### Original D07 G01–G22 crosswalk (audit correction; original IDs retained)

| Original ID | Original subject | Actual current source / test / command and status |
|---|---|---|
| G01 | Exact baseline/source checkout/CI failure reproduction | PASS: D07 preflight `d07/preflight/run.json` (run 50313770658), `baseline-deploy-test.log` compile failure; D08 baseline `preflight/baseline-state.txt`, original checkout clean and remote exact `e728cd`. |
| G02 | Restore four readiness tests/helpers plus D06-R/Linux tests | PASS: byte comparisons above; `TestWaitReadyClassifiesHealthReadyAndMetricsStates` etc; `TestD06RProtectedMetricsTokenFIFOAndSymlinkToFIFO`. |
| G03 | Historical per-ID reconciliation (original Appendix A) | CORRECTED / PARTIAL historically: D07 published shifted G03–G09 and nonexistent names; D08 crosswalk below plus 217-row retrospective table `evidence/d08/HISTORICAL-217-RECONCILIATION.md`; historical prose left unchanged. |
| G04 | Canonical snapshot materialisation/attributes/path/mode/patch negatives | PASS: `TestD07SnapshotCanonicalTreeIgnoresAttributesAndReplacementRefs`, `TestD07SnapshotPatchMetadataAndPreimageSafety`, `TestD06RSnapshotExactIsolationAndRejections`; `deploy/snapshot.sh`. |
| G05 | Controlled host build environment/ABI/toolchain/ldd/readelf | PASS: `TestD07BuildScriptControlledEnvironmentAndToolIdentity`, `TestD06RBuildScriptSnapshotIsolationAndNegatives`, final host build schema 3; `deploy/build.sh`. |
| G06 | Container negative smoke classification/ownership/cleanup | PASS: `TestD08BuildContainerOwnershipImmutableIDsAndReceipts` (negative 125/126/127/signal/0/unrelated, label/ID, lock, cleanup ownership), `TestD06RBuildContainerRejectsBeforeDockerAndFailureReceipt`; schema 5 final build. |
| G07 | Safe config/material reader (FIFO/replacement/limits/mode) | PASS: `TestD07ConfigLoadRejectsNonRegularMaterialWithBoundedSubprocess`, `TestD07ConfigLoadRejectsGrowthAfterStat`, `TestD06RProtectedMetricsTokenMaterial`, `TestSecretFileRejectsFIFOWithBoundedSubprocess`; `internal/regularfile` shared opener. |
| G08 | Readiness deadline/parity/transport/metrics/material | PASS: `TestD07WaitReadyDeadlineCrossingDuringMetricsParsingCannotClassify`, four `TestWaitReady...`, D06-R readiness tests; D07 and D08 applied runs. |
| G09 | Historical D05/D05-R observability/lifecycle/denial/audit scenarios | PASS with explicit PARTIAL/open policy: D05/D05-R mapped tests plus D07 `TestD07ReconciliationConcurrentMetricsTrafficAndBoundedAllocations`, `TestD07AuditRedactionFormatsLevelsAndOpenRequestIDPolicyDeviation`; D05 T27 request-ID field remains an open policy decision (details below). |
| G10 | Full core regression and unsupported-native semantics | PASS: final candidate/applied `go test -count=1 -v ./...`, race, CGO-free, vet, build, module checks; `TestNewReportsUnsupportedTarget`, `TestNativeX11Fixture`, etc. |
| G11 | Owned exact native fixtures + 20 fresh + 20 same-server repetitions | PASS local: D07/D08 owned Xvfb fixture evidence, 60.5% native tagged coverage; repetitions/evidence in candidate/applied native logs. |
| G12 | D06 security lab and real isolated Supervisor 4.2.5 | PASS local: seven `TestD06Lab*` tests; `TestD06RSupervisorLabLifecycleAndPolicy`; target VDI policy remains external. |
| G13 | Private-netns IPv4/IPv6 and 18/18 CLI refusal | PASS local: `TestD04PrivateNetworkTransportOutsideLoopback` (4 subtests, `unshare -Urn`), shipped CLI 18/18 exit 1/port closed; no remote activation. |
| G14 | Actual final host/container build/smoke/inspection | PASS local: final candidate/applied `deploy/build.sh` schema 3 and `deploy/build-container.sh` schema 5 with immutable IDs, negative smokes, rootfs metadata inventory; exact IDs/hashes in evidence manifests. |
| G15 | Container-native authenticated owned-Xvfb event smoke | PASS local: corrected `TestD07ContainerNativeX11Smoke` plus fake preflight tests; final container-native smoke report and derived-package comparison recorded under candidate/applied evidence. |
| G16 | Chromium local controlled native-input fixture | PASS local controlled fixture: Chromium default/1.25 reports; click/text/key/scroll/focus/stale/replay/outcome/release/restart; no page zoom or Google Chrome/target VDI claim. |
| G17 | Firefox local controlled native-input fixture | PASS local controlled fixture: Firefox default/1.25 reports; minimal sanitized `/etc` and env allowlist regression; no page zoom/target VDI claim. |
| G18 | Actual target CROWler-compatible VDI qualification | BLOCKED external: no approved disposable target VDI image/account/network policy; procedures/blockers in report; no target provisioning or production change. |
| G19 | Real native arm64 CGO/ABI qualification | BLOCKED platform: x86_64 host, no arm64 hardware/gcc; CGO-free arm64 cross-build kept distinct and not called native qualification. |
| G20 | Two-Engine/two-VDI ownership, denial/resource coverage | PASS: `TestD04TwoDesktopsIsolationAndContention`, D06 lab dual-display/launch guard, repeated cycles and D08 container ownership tests; local/fake boundaries explicit. |
| G21 | Approved scanners/CodeQL/vulnerability evidence | PARTIAL/BLOCKED: `govulncheck` exit 3 with only deferred `GO-2026-7052`/`7051`/`7049`; approved OS/package/image-secret scanners absent and CodeQL workflow disabled/no exact-SHA run (no clean claim). |
| G22 | One incremental patch + fresh applied validation + report | PASS local delivery: final patch generated from actual files, apply-check/applied-tree validation on exact `e728cd`, original checkout pristine; publication/successor CI pending maintainer. |

### D08 P1 safety corrections

#### F1/F2 container ownership, immutable identity and provenance

- `deploy/build-container.sh` now:
  - refuses `DOCKER_HOST`, `DOCKER_CONTEXT` and non-default Docker contexts;
    documents the supported cooperative boundary (one trusted operator UID,
    default local Docker daemon; multi-user/shared-daemon/multi-host use
    requires an isolated daemon);
  - locks the caller tag in a fixed per-operator lock directory
    `/tmp/rbee-container-build-locks-<uid>` (mode/owner checked, symlink and
    truncation guarded) independent of caller `TMPDIR`; no predictable
    `-build` image tag is created, so final-tag overlap and `-build` suffix
    names cannot collide or force-remove another invocation's image;
  - distinguishes confirmed Docker "No such image" from daemon/permission/
    inspection errors; rejects ambiguous absence and existing tags before
    output creation;
  - builds build/runtime stages with `--iidfile` and immediately validates full
    canonical `sha256:<64hex>` IDs; labels images with invocation/source/
    context/patch/base labels and verifies labels and immutable ID resolution;
  - uses immutable IDs for package/repository inventories, image config/history
    inspection, positive/negative smokes and disposable-export rootfs
    inventory; exact JSON entrypoint array, exact user/arch, and zero exposed
    ports are checked;
  - records build-stage/runtime IDs, invocation ID, base IDs, published tag ID,
    container ID/removal and concurrency scope in `container-manifest.txt`
    schema 5 (schema 4 receipts are historical and not rewritten);
  - publishes the final tag only after all validation and a fresh absence
    check, verifies the tag resolves to the immutable runtime ID before receipt
    finalization, and never force-deletes images/tags on failure. Failed builds
    write `FAILED` with created IDs and leave unverified image objects for
    operator review; cleanup removes only the recorded inspection container by
    full ID and, if publication occurred, only the final tag while it still
    resolves to our runtime ID.
- Deterministic fake-daemon tests (`TestD08BuildContainerOwnershipImmutableIDsAndReceipts`,
  plus updated D06-R/delivery tests) cover same tag/same and different
  `TMPDIR` barriers, both final/legacy-stage-like name orders, independent
  tags, pre-existing/absent/malformed/daemon-error inspection, symlink/invalid
  lock-root paths, build/runtime failures, tag injection during build,
  retag/tag reassignment, malformed IDs, wrong entrypoint containing the right
  substring, wrong architecture/user/exposed ports/packages, inventory
  container image mismatch and cleanup failure. They assert no unrelated
  sentinel/tag removal, no false receipt, and immutable-ID-only operations.
  No unsafe destructive Docker test was run against shared resources.

#### F3 container-native lab qualification integrity

- `internal/desktop/native/container_lab_test.go` now resolves and validates
  full immutable runtime ID; requires an existing runtime tag so a uniquely
  generated binding alias can be removed without deleting the runtime image;
  verifies the alias and Dockerfile bind verified runtime ID, uses `--iidfile`
  plus labels for derived ID, verifies full runtime/derived IDs and tags,
  compares runtime and derived package closure exactly (rejecting changed/
  removed runtime packages and requiring pinned fixture additions
  `xauth-1.1.5-r0`, `xorg-server-common-21.1.26-r0`, `xvfb-21.1.26-r0`,
  `xkeyboard-config-2.47-r0`), verifies binary hashes separately, runs positive/negative
  smokes by immutable IDs, records runtime/derived/additions evidence, and
  cleans only verified owned containers/tags/images by recorded IDs with
  retag/ownership guards. Fake tests
  `TestD08ContainerLabFakeQualificationIntegrity` and
  `TestD08ContainerLabFakeErrorMatrix` exercise valid flow and
  malformed-ID/no-tag/retag/alias-reassignment/package-change/pin/hash/report/
  cleanup failures before any real Docker run. Real container-native smoke
  regression is recorded separately (local synthetic only; not target VDI
  approval).

#### Lab confidentiality and accurate browser boundaries

- `internal/desktop/native/browser_lab_test.go` now launches `bwrap` with
  `--clearenv` and an explicit minimal process environment, mounts only a
  fixture-owned sanitized `/etc` (passwd/group/nsswitch/hosts/resolv/os-release/
  fontconfig; no broad host `/etc`), while `browser_runner.mjs` uses an
  explicit browser child environment allowlist and checks runner/child
  synthetic marker absence without logging values. The sanitized `/etc`
  exposes no host `/etc/hostname`; the synthetic env/file markers are absent
  from runner/child probes and reports. Missing requested browser targets are
  reported individually as `BLOCKED` subtests by `TestD07LocalBrowserNativeInputFixture`;
  `TestD08BrowserExecutableAvailability` covers availability classification.
  Chromium/Firefox reports remain controlled local fixtures at display scale
  default/1.25; page zoom via UI modifier chords is explicitly unqualified and
  Google Chrome/target VDI are not claimed.

- **Applied validation timing/collision corrections:** the first fresh
  applied-tree D08 validation run passed all functional/static/security steps
  but three deterministic lock-barrier subtests inside
  `full-test`/`focused-d08` timed out at their original short 5-second helper
  wait while unrelated host load delayed snapshot preparation. The wait/release
  barriers in `internal/deployment/container_safety_test.go` were raised to a
  bounded 120-second timeout (still deterministic ready-file/FIFO barriers, not
  sleep-based race ordering). A subsequent diagnostic attempt ran candidate and
  applied validations concurrently and exposed that deterministic test tag
  names plus the lock-root mode-mutation subtest could interfere across
  processes through the fixed shared lock domain; test tags are now unique per
  process/subtest and the lock-root path safety check runs sequentially as the
  first non-parallel subtest before parallel subtests begin. No production lock, ownership, security assertion or receipt
  rule was weakened; failed logs are preserved, and final candidate/applied
  validations were run sequentially with per-subtest deterministic barriers
  (the lock tests now complete in seconds).

### Security release decisions and audit policy (D08-10/11)

- **Go patch decision:** Official Go release history fetched at execution time
  records `go1.26.12 (released 2026-12-08)` with security fixes to
  `mime`, `mime/multipart` and `net/http`; official download metadata records
  `go1.26.12.linux-amd64.tar.gz` SHA-256
  `625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f`.
  The active pin remains Go `1.26.11` in `go.mod`, `.github/workflows/go.yml`,
  `.github/workflows/codeql.yml`, `deploy/Dockerfile`,
  `deploy/build.sh`, `deploy/build-container.sh`, docs/examples and pinned
  host toolchain. **BLOCKED pending explicit maintainer approval:** the
  previous requirement reserves the toolchain upgrade for the maintainer;
  recommended decision is a coordinated verified upgrade to a supported
  1.26.x patch (1.26.12 at review date), not an unreviewed minor jump.
  Current `govulncheck ./...` exits 3 with only reachable stdlib advisories
  `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7049` (fixed in 1.26.12); this is
  not a clean scan. Pin inventory is in
  `evidence/d08/preflight/go-pin-inventory.txt`.
- **D05 T27 request-ID audit policy:** current validation bounds identifiers
  and tests show credentials/tokens, typed text, raw backend/auth errors,
  focus tokens, lease IDs and raw window IDs remain redacted from logs and
  metrics; validated opaque request IDs intentionally appear in command
  outcome/conflict/rejection audit records and outcome reads. This remains
  **PARTIAL / OPEN POLICY DECISION** relative to original D05 T27 wording.
  Maintainer choices: retain a strictly documented non-secret identifier
  contract with operational controls, or adopt privacy-preserving redaction/
  correlation in a separate authorised change (recommended if callers cannot
  guarantee identifiers are non-sensitive). D08 does not change public
  identifiers, SDK reconciliation or audit semantics.

### External assurance and downstream read-only assessment

- **External gates (separate from local pass):** approved OS/package/image-
  secret scanner binaries/databases are absent (`trivy`, `grype`, `syft`,
  `osv-scanner`, `gitleaks`, `semgrep`, `checkov`, `clair`, `aqua`, `dockle`,
  `hadolint`, `cosign`, `codeql`, Docker Scout all absent) → **BLOCKED**, no
  clean-scan claim; CodeQL workflow `disabled_inactivity` with zero exact-SHA
  runs and unauthenticated alerts API 401 → **BLOCKED**; real native arm64
  CGO/native hardware → **BLOCKED**; target CROWler-compatible VDI, target
  browser/account/network/Supervisor policy → **BLOCKED/external**. Local
  container-native/browser/Supervisor fixtures are synthetic evidence only.
- **Read-only CROWler review:** full source-based assessment is recorded at
  `evidence/d08/CROWLER-READONLY-ASSESSMENT.md`. Branches resolved read-only:
  `develop` `c37d6b4e280e9e4ec30226a57ec88fe2014e6451`, `main`
  `c7d78f4853dc9df81c558fda7381c4e457453cfc`. Verified components include
  `pkg/browser/actions/runtime.go` (`RbeeEndpoints`, `HBSOptions`,
  `hbsEndpoint`), `executor.go` (`executeHBS` document-context synchronous XHR,
  no auth, status-only success), `action_rules.go` (defaults enable HBS,
  Selenium fallback and legacy `http://localhost:3000/v1/rb`; planned/success
  accounting conflation), `web.go` (`moveMouseRandomly` document-context
  legacy endpoint and CDP log filtering for `rbee`), and
  `selenium-patches/browserAutomation.conf` (`/opt/bin/rbee` as `seluser` with
  unconditional `autorestart=true`). These are incompatible with RBee's
  authenticated private management boundary and deployment policy; no
  CROWler patch/implementation/activation was made. Any later downstream
  security-focused task requires separate authorisation and must be fail-closed
  with truthful outcome categories, no fallback ambiguity/auto-retry, no
  weakened browser controls or access/challenge bypass, and explicit human
  review for access challenges/rate limits.

### D08 acceptance ledger (D08-01..16)

| ID | Status | Evidence / exact source or command / remaining gap |
|---|---|---|
| D08-01 | PASS | Baseline `e728cd` local/remote and pristine original checkout (`preflight/baseline-state.txt`); exact-SHA CI run `50345558819` jobs `155309085265`/`155309084400` success; no mismatch. |
| D08-02 | PASS | Restored readiness file byte hashes above; historical `docs/release-validation.md` prefix preserved byte-for-byte; inventory method discrepancy resolved. |
| D08-03 | PASS (correction) | Original G01–G22 crosswalk above; published nonexistent D07 names mapped to actual functions/subtests; historical prose untouched. |
| D08-04 | PASS (retrospective) | 217-row matrix `evidence/d08/HISTORICAL-217-RECONCILIATION.md` (212 PASS, 4 PARTIAL, 1 NOT APPLICABLE); every cited test token validated against current source; no new automation capability created. |
| D08-05 | PASS | `TestD08BuildContainerOwnershipImmutableIDsAndReceipts` fake barriers cover same/different `TMPDIR`, final/legacy overlap both orders, independent tags, lock symlink/mode; `deploy/build-container.sh` fixed lock domain/no `-build` alias. |
| D08-06 | PASS | Fake daemon errors/existing tags/pre-build failures/tag appearance/retag/cleanup failure tests reject ambiguous inspection and prove no false receipt/unrelated removal; failure leaves IDs in `FAILED` for operator review. |
| D08-07 | PASS | Full immutable IDs from `--iidfile`, labels verified, all run/inspect/export checks use IDs, exact entrypoint/user/arch/ports, final tag publication/verification after validation; tests above. |
| D08-08 | PASS local | Container lab alias/ID/label/package-closure/pin/hash/cleanup fake matrix; real container-native smoke rerun evidence (local synthetic only; target VDI remains BLOCKED); runtime binary hash equality separated from runtime package closure. |
| D08-09 | PASS local | Browser lab `--clearenv`, explicit `cmd.Env`, minimal sanitized fixture `/etc`, runner/child synthetic marker absence and host `/etc` probe; test evidence under candidate/applied browser-lab-test; missing target availability test; page zoom/target VDI explicitly unqualified. |
| D08-10 | BLOCKED (decision pending) | Official Go 1.26.12 release/security metadata and download checksum verified; pin inventory recorded; pins intentionally unchanged pending maintainer approval; govulncheck exit 3 known advisories; not a clean scan. |
| D08-11 | PARTIAL (open policy) | D05 T27 request-ID field policy explicitly retained as open policy decision; current redaction/replay/metrics regressions pass; no unapproved audit/public contract changes. |
| D08-12 | BLOCKED / PARTIAL | Govulncheck exit 3 findings recorded; CodeQL exact-SHA runs 0/disabled_inactivity, alerts API 401; all approved scanner binaries/databases absent; no clean-scan or CodeQL claim. |
| D08-13 | PASS local | Final candidate/applied snapshot/host/container safety builds and tests; owned native/lab/Supervisor/private-netns/browser synthetic regressions; native arm64/target VDI/page zoom explicitly not qualified. |
| D08-14 | PASS (read-only) | CROWler assessment above and `CROWLER-READONLY-ASSESSMENT.md`; exact branch SHAs, source citations, trust boundaries, incompatible defaults and approval prerequisites; no implementation. |
| D08-15 | PASS | Final candidate/applied `go test -count=1 -v ./...`, race, CGO-free, vet/CGO0 vet, build, autobuild, module verify/tidy, staticcheck, shellcheck, focused/race repetitions; exact counts/logs in `D08-REPORT.md` and applied evidence. |
| D08-16 | PASS local / publication pending | One final incremental patch from exact `e728cd`, apply-check/fresh clone application, changed-file mode/hash/tree equality, applied-tree validation, original checkout unchanged; successor CI/maintainer publication pending; STOP before any later milestone. |

## D09 release assurance, receipt isolation and audit/security decisions

### D09 baseline, published failure and traceability (D09-00..02)

- **Published baseline:** exact `2b3e4ff181f7424aedde5a75b2230ffb73979684`
  (D08; parent `e728cd27569842e4d9b245bc837203aa9006c9cf`) verified clean
  locally and at `origin/develop`. The original checkout was never modified.
  Published GitHub Actions run `50400509926` on that exact SHA is recorded as
  **FAILURE**: job `build` `155501464160` failed step `Test without CGO` with
  `TestD04ResponseLossReplayConflictAndCoalescing` and
  `transport_test.go:706: ReleaseLease second: rbee api: status 429
  rate_limited: too many requests`; job `native-x11` `155501464847` succeeded;
  `Vet` was skipped after the failure. Maintainer-reported local ordinary/vet
  passes are recorded separately and are not treated as a green exact-SHA CI
  result. No CI rerun, workflow change, commit or push was performed.
- **F0 deterministic root cause and repair:** the test's HTTP outcome
  reconciliation loop could consume a second/third control token while the
  native click was still in progress; the production control budget is a
  correctly enforced five-request burst per principal (`controlPerPrincipal=5`,
  `controlPrincipalBurst=5`, rate 5/s; a sixth request is denied at scope
  `control`/principal, independent of native work). Baseline Go 1.26.11
  evidence is in `evidence/d09/preflight/`: 50 CGO-free and 20 race natural
  repetitions passed (showing schedule dependence), while a bounded barrier
  reproduction holding the native click block during one legitimate
  in-progress outcome read deterministically reproduced the sixth-request
  denial at `ReleaseLease second` with logged `scope=control principal=engine`.
  The fixture now waits for the in-process terminal outcome without HTTP
  control-budget polling, proves concurrent coalescing via the executor
  coalescing metric before releasing the barrier (no sleep-based ordering), and
  asserts exactly five control charges. The production caps were not relaxed;
  the limiter's injected-clock seam now compares `DelayFrom(now)` rather than
  real-time `Delay()`, fixing the nil-default test clock path without changing
  production limits. A deterministic fake-clock control-budget regression
  (`TestControlBudgetFiniteBurstRefillAndWorkIndependence`) proves finite burst,
  denial, rate refill and global cap independent of saturated native work;
  existing pre-auth/authz/metrics barriers remain. Focused 50 CGO-free/20 race
  repetitions were also run after the fixture fix on Go 1.26.11 and rerun on
  final Go 1.26.12 candidate/applied evidence; no assertion was skipped or
  weakened.
- **Historical traceability:** the existing `docs/release-validation.md`
  prefix (234,120 bytes, 2,252 lines, SHA-256
  `f973db057ed363d9d6bc4f78ade7d843fb75fd3ccd49f9628664588a1f7ab68d`) is
  preserved byte-for-byte; this D09 section is appended only. Prior readiness
  byte comparisons remain as recorded (D08-02). The accessible D08 external
  historical matrix
  `/media/data/opencode/rbee/evidence/d08/HISTORICAL-217-RECONCILIATION.tsv`
  (SHA-256 `aa0aedadda9ed6d984bcf262421b157d258835c32ccd7b83e1f177e299fd1ca2`;
  Markdown companion SHA-256
  `32628ed6c08a6bb212781e38aeccbfacc624a606059b3d00e9b79d5dfc35a2cc`) was
  audited: **217 rows = 212 PASS, 4 PARTIAL, 1 NOT APPLICABLE**. Exact non-PASS
  IDs and dispositions: `D02-R-R13` PARTIAL (external scanners/CodeQL
  unavailable; Go 1.26.12 upgrade was not approved at D08 time and is now
  implemented by D09), `D02-R-R16` NOT APPLICABLE (maintainer publication and
  external successor CI cannot be performed by the agent), `D03-F02` PARTIAL
  (root resize limitation on fixed-size Xvfb), `D05-T27` PARTIAL (raw
  request-ID audit policy remains explicitly OPEN/PARTIAL; no audit contract
  change was made), and `D06-R-C11` PARTIAL (approved OS/package/image-secret
  scanners/databases unavailable; image/rootfs inventory is not a
  vulnerability/secret scan). Historical rows were not retroactively converted to PASS
  merely because later local checks passed. D08's published 697-vs-698 subtest
  note was a reporting transcription discrepancy: both recorded D08
  candidate/applied raw full-test logs contain 698 subtest PASS lines, with no
  missing test or assertion. Prior D08 acceptance IDs remain unchanged in the
  historical table above; D09 closes the local/Go/traceability items while
  external CI, scanner, T27, arm64 and target VDI gates remain separately
  reported.
- **Test inventory and source contract:** final tree adds D09 regression files
  `internal/deployment/d09_output_backend_test.go`,
  `internal/deployment/d09_host_output_test.go`,
  `internal/desktop/native/container_lab_d09_test.go` and helper
  `internal/desktop/native/container_lab_receipt_test.go`, plus
  `deploy/output.sh`; all existing published test names/cases remain except
  where D09 tests extend the deterministic matrices. Exact final test counts
  and logs are in the D09 consolidated report and candidate/applied evidence.

### D09 F1/F2 atomic output ownership, private publication and local backend

- `deploy/output.sh` is now the shared output contract used by host and
  container recipes. It validates canonical paths and trustworthy parents,
  rejects symlink components/aliases/non-directories/late path replacement,
  acquires a fixed per-UID path-keyed lock independent of `TMPDIR`, atomically
  claims a fresh directory by exclusive `mkdir` (container always requires a
  new path; host retains existing-empty support only for owner-only `0700`
  directories owned by the invoking user), writes a `0600`
  `.rbee-output-owner` marker, keeps directories `0700`, and publishes files
  through no-replace atomic links with the completed manifest last. Refusal
  never modifies a competing directory, receipt, log, sentinel or tag.
- Host build failures before claim leave output untouched; failures after claim
  remove only this invocation's published files and leave `FAILED` with no
  success manifest. Container failure cleanup removes only owned partial
  receipt files, records container/tag cleanup status (removed/preserved/
  uncertain) in `FAILED`, never claims unconfirmed removal, and never
  force-removes unverified images or unrelated tags. Host `build-manifest.txt`
  schema 3 remains compatible; container `container-manifest.txt` remains
  schema 5 with added Docker backend provenance fields.
- The container recipe and container lab runner refuse non-empty
  `DOCKER_HOST`, `DOCKER_CONTEXT`, `BUILDX_BUILDER`, `BUILDKIT_HOST`,
  `BUILDX_CONFIG`, `DOCKER_CONFIG` and `DOCKER_BUILDKIT` selectors before any
  Docker context transfer, and validate effective context/client/server/
  buildx/builder driver/endpoint/node/status/BuildKit through CLI inspection.
  Both image stages and the derived lab build explicitly bind `--builder
  default`; inspection errors, remote/alternate names, non-`docker` drivers,
  non-`default` endpoints, extra nodes, non-running status and malformed
  versions fail closed. Non-secret backend/driver/version provenance is
  recorded. Tested CLI behaviour is Docker 29.9.2-ce, buildx 0.38.1 (v0.38.1),
  BuildKit v0.34.0. D08 per-tag locks, immutable IDs, package/ABI/entrypoint/
  port checks, tag-publication relationship and unrelated-sentinel protections
  are retained and covered by deterministic fake barriers/errors.
- Local deployed evidence/trust boundary: ownership guarantees apply to
  cooperating jobs under one trusted operator UID on a trustworthy local
  parent filesystem; they do not defend against arbitrary malicious same-UID
  code or separate mount namespaces, and are not a remote-builder authorization
  mechanism.

### D09 F3 lab lifecycle, bounded cleanup and receipt-bound evidence

- Container lab/driver/support Docker execution is context-aware with bounded
  per-command duration and bounded captured output, explicit truncation, and
  distinct timeout/cancellation/signal/transport classification. Cleanup has
  an independent bounded budget, stops destructive operations on ambiguous
  ownership, distinguishes unambiguous Docker absence (`No such image`/
  `No such container` with the supported exit/status) from permission/engine/
  malformed/timed-out errors, inspects cleanup results, and retains known
  container/tag/image IDs in errors/`FAILED` instead of claiming removal.
  Timeout/signal/engine refusal matrices use only synthetic fake executables
  and owned temporary paths.
- Release-qualified qualification requires an exact schema 5 source build
  manifest, expected runtime image ID and validated source HEAD/source/context/
  patch identity, evidence file hashes, tree-manifest structure, package/
  repository inventories against the pinned lock, image config/inspect/history,
  rootfs inventory and actual runtime image labels; derived identities and
  evidence are bound to that receipt. Ad hoc developer mode remains available
  only with explicit `ad_hoc_not_release_qualified`/`release_receipt_verified=
  false` labels and no receipt binding. Evidence directories are private,
  exclusive, new paths under a trustworthy parent; stale existing evidence is
  refused before Docker, success summary is written only after complete
  verification and confirmed cleanup, and failures leave `FAILED` with no
  success summary and retain uncertain IDs. Tamper, duplicate/missing/malformed
  metadata, unexpected revision, wrong image/labels, changed inventory, stale
  path and cleanup-ambiguity fake tests pass.

### D09 Go 1.26.12 approved upgrade, audit policy and assurance (D09-10..13)

- **Go 1.26.12 is APPROVED by the maintainer (18 December 2026) and
  implemented as mandatory D09 scope:** official metadata/release history and
  archive hashes were captured (`625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f`
  linux-amd64; `f9d17b1a3568a74cf5ff519f43de64dd6b90460fb0fc875324b3df8aba991428`
  linux-arm64), archives verified, and active pins/checks updated in `go.mod`,
  `.github/workflows/go.yml`, `.github/workflows/codeql.yml`,
  `deploy/Dockerfile`, `deploy/build.sh`, `deploy/build-container.sh`,
  tests/fixtures and current deployment/operations/security/configuration/
  migration/readme/release-notes docs. Historical baseline/release-validation
  prose and earlier receipts retain historical versions. Module versions are
  unchanged and `go mod tidy` is byte-identical. Linux native release builds
  retain `CGO_ENABLED=1` for RobotGo/X11; CGO-free execution remains a separate
  portability/control-mode test matrix and does not claim working native input
  without RobotGo. Go 1.26.11 was used only for baseline reproduction and the
  pre-upgrade fixture correction evidence; final candidate and fresh applied
  validation use exact Go 1.26.12 with `GOTOOLCHAIN=local`.
- **Vulnerability and external assurance:** on exact final source/toolchain and
  the current official vulnerability database, `govulncheck ./...` exits 0 with
  no reachable vulnerabilities (historical `GO-2026-7052`/`7051`/`7049` are no
  longer reported reachable; the output still notes non-reachable imported-
  package/module findings). This is not a clean-scan claim for unavailable
  external tools. Approved OS/package/image-secret scanner binaries/databases
  remain absent/blocked; CodeQL workflow remains unavailable/disabled with no
  exact-SHA analysis and unauthenticated alerts API unavailable (401), so
  CodeQL and external scanner coverage are explicitly **BLOCKED**, not clean.
  Real native arm64 CGO execution/toolchain and target CROWler-compatible
  VDI/account/network/Supervisor/browser policy remain external **BLOCKED/
  unqualified**; CGO-free arm64 cross-build is portability only. No real
  integration/deployment, downstream implementation or production readiness is
  claimed; read-only CROWler assessment remains historical source evidence.
- **D05 T27 audit privacy remains OPEN/PARTIAL:** the maintainer approved only
  the Go patch upgrade. Raw validated request IDs remain in existing
  command/outcome/conflict/rejection/outcome-read audit records and their
  existing assertions/documentation; API/SDK request IDs, replay fingerprints,
  idempotency, redaction and log/metric contracts are unchanged. No new
  audit-correlation/key scheme or public contract change is inferred.

### D09 acceptance ledger (D09-00..15)

| ID | Status | Evidence / exact source, command or remaining gap |
|---|---|---|
| D09-00 | PASS local | Deterministic Go 1.26.11 barrier reproduction of control-budget sixth-request denial (`preflight/f0-deterministic-repro-baseline.log`); fixture repair uses in-process terminal wait, metric-proven coalescing and exact 5 control charges; finite fake-clock burst/refill/work-independence regression; focused 50 CGO-free/20 race repetitions before/after on 1.26.11 and final 1.26.12 candidate/applied; no production cap relaxation or skipped assertions. |
| D09-01 | PASS | Exact D08 baseline/remote/clean original checkout; CI run `50400509926` `build` failure `Test without CGO` and `native-x11` success recorded; no rerun; 234,120-byte prefix preserved; readiness hashes unchanged. |
| D09-02 | PASS (audited local evidence) | 217-row external matrix identity/count verified (212 PASS/4 PARTIAL/1 NOT APPLICABLE); all five non-PASS IDs/dispositions (four PARTIAL + one NOT APPLICABLE) above; D08 ledger/G crosswalk preserved; 697/698 transcription discrepancy resolved from raw logs; final test inventory logged. |
| D09-03 | PASS | Deterministic A/B shared-output fake barrier regressions prove refused/blocked invocation cannot remove/mark winner; winner receipt/artifact bytes preserved; reverse/claimed-first and failure-before-claim cases covered (`internal/deployment/d09_output_backend_test.go`). |
| D09-04 | PASS | Host/host, host/container both orders, distinct tags, different TMPDIR-independent shared output lock, canonical alias, symlink component/final, non-directory, invalid/non-owner/group-writable parent, late directory/symlink/sentinel and independent concurrent outputs covered; host existing-empty contract retained only for owner-only `0700`. |
| D09-05 | PASS | `deploy/output.sh` atomic claim/no-replace publication and private modes tested on host and container; manifest published last after hashes/verification; host copy/manifest/checksum failures leave no success manifest and only owned cleanup; container failure/cleanup status in `FAILED`; schema 3/5 compatibility retained. |
| D09-06 | PASS | Alternate selector/context/daemon/builder env rejections, builder inspect/version/error/mismatch negatives stop before build/tag/context use; default local path binds `--builder default` for both stages/derived build and records provenance; no real remote contact. |
| D09-07 | PASS | Existing D08 fake barriers/immutable-ID/package/ABI/entrypoint/ports/tag-lock/sentinel tests retained and passing with new output ownership/backend fields. |
| D09-08 | PASS | Bounded fake executable timeout/output/cancel/signal/engine tests; independent cleanup budget; confirmed absence vs permission/engine/malformed/timeout tests; destructive cleanup skipped for uncertainty with known IDs retained; malformed cid/iid negative coverage. |
| D09-09 | PASS local | Release-qualified fake receipt binding/tamper/duplicate/missing/wrong-revision/wrong-image/labels/changed-inventory/stale/cleanup-ambiguity tests and ad hoc label separation; final candidate/applied approved local container-native lab regression uses exact schema 5 receipt, expected image ID and private new evidence dir (target VDI remains unqualified). |
| D09-10 | PASS local | Maintainer-approved Go 1.26.12 upgrade implemented/verified across active pins/scripts/workflows/Dockerfile/tests/current docs; official archive hashes verified; full regression/build on 1.26.12; `CGO_ENABLED=1` native release and separate CGO-free evidence; no dependency upgrades. |
| D09-11 | PARTIAL (OPEN POLICY) | Explicit approval for raw request-ID audit removal was not given; existing behavior/tests/redaction/API/SDK contracts preserved; decision remains OPEN/PARTIAL pending maintainer audit policy approval. |
| D09-12 | BLOCKED / PARTIAL | `govulncheck` exact final source/toolchain/current DB exit 0 with no reachable vulnerabilities recorded; approved external scanner binaries/DBs absent and CodeQL disabled/no exact-SHA analysis/alert API 401 -> BLOCKED, not clean; final image digest-binding is recorded per actual candidate/applied build. |
| D09-13 | PASS local boundary / BLOCKED external | External native arm64 CGO, target VDI/Supervisor/browser/account/network qualification and downstream implementation remain unqualified/not performed; no new capabilities/proxy/remote activation/CROWler changes; local synthetic evidence only. |
| D09-14 | PASS local | Final candidate and fresh applied-tree ordinary/race/CGO-free/coverage/vet/build/autobuild/staticcheck/ShellCheck/module verify/tidy/focused repetitions and available owned native/lab/build/container regressions executed; exact commands/counts/results and any unavailable external checks recorded in D09 consolidated report/evidence. |
| D09-15 | PASS local / publication pending | One machine-generated patch against exact `2b3e4ff`, fresh apply-check/application, changed-file bytes/modes/tree equality, applied validation, pristine original checkout, preserved validation prefix, D09 report/evidence; successor CI and publication require maintainer action; stop after D09, no D10/CROWler implementation. |

## D10 receipt evidence hardening, release-qualified source provenance and assurance

### D10 baseline, published D09 state and preserved historical record (D10-01)

- **Published baseline:** exact D09 published commit
  `335ed1c0e9ac1ebdd9b66ecf9c9b30b93d8b055c` (parent
  `2b3e4ff181f7424aedde5a75b2230ffb73979684`) was verified clean in the
  original checkout and at `origin/develop`; the published D09 commit diff is
  byte-identical to the D09 generated patch (SHA-256
  `ee071d5fd54d15b9e542d81f813af815be7abcf6493f8e2fdc963736a169cd3f`). No
  commit, tag, push, CI rerun, workflow activation, deployment or D11/CROWler
  implementation was performed.
- **Published D09 CI:** exact-SHA GitHub Actions run `50429656496` is
  `completed/success` on attempt 1: build job `155599662787` succeeded (all 17
  steps including CGO-free tests and Vet) and native-x11 job `155599662686`
  succeeded (12 steps). Job-log API access remained unavailable (HTTP 403);
  run/job metadata is preserved under the D10 preflight evidence. No CI log or
  result was fabricated and no rerun was requested.
- **Preservation:** the complete D09 `docs/release-validation.md` prefix
  **251,723 bytes / 2,453 lines**, SHA-256
  `5d60a3f6aa1b25a4830b7dd678a666a83a81a4a3845957d46abef439bd8808ff`, is
  unchanged byte-for-byte; this is the only appended D10 section. Active Go
  pins remain exact Go `1.26.12` (`GOTOOLCHAIN=local`), module versions and
  `go.mod`/`go.sum` are unchanged, Linux native release remains
  `CGO_ENABLED=1` for RobotGo/X11, and CGO-free remains a separate
  portability/control check. No dependency, package, image or base-digest
  upgrade is included.

### D10 F1 fail-closed container receipt evidence (D10-02)

- **Baseline reproduction:** on the published D09 `deploy/build-container.sh`,
  a controlled fake Docker fixture with a `sha256sum` wrapper failing on
  `image-config.json` exited 0 with a success message and published final tag
  while writing an empty `image_config_sha256=` and no `FAILED` marker
  (`evidence/d10/preflight/f1-repro-baseline.*`). The defect was a missing
  hash assignment followed by command substitution inside the receipt heredoc
  and publication checks that did not reject the incomplete receipt.
- **Correction:** `deploy/build-container.sh` now uses checked receipt helpers
  (`receipt_digest_file`, `receipt_count_file`, `receipt_manifest_count`, and
  checked `verify_*` variants) that assign canonical lowercase 64-hex SHA-256
  digests and positive bounded counts only after validating the producer
  output, compare counts against actual inventory/manifest line counts,
  re-verify every required evidence file immediately before construction, and
  validate the complete generated schema 5 receipt (exact field set, no
  duplicates/missing/malformed values, fixed Go/Docker/runtime/backend/smoke
  fields, canonical IDs/digests/counts and cross-field identity relationships)
  before `check_tag_absent`/`docker tag`. The heredoc contains no command
  substitution or unchecked producer output. The final tag is verified against
  the immutable runtime ID, source/context manifests and the completed
  `container-manifest.txt` are published last, and existing owner-aware
  cleanup/tag rules/private modes are preserved. New
  `internal/deployment/d10_container_receipt_test.go` covers pre/post-claim
  evidence hash failures, late package-lock failure, disappearance between
  compute and verification, malformed/empty/zero/mismatched counts, final
  manifest publication failure with owned-tag cleanup, and complete successful
  receipt acceptance; focused test exit 0.

### D10 F2 verified release-qualified source and driver provenance (D10-03, D10-04)

- `internal/desktop/native/container_lab_verified_source_test.go` and the
  updated `container_lab_test.go` bind release-qualified lab evidence to the
  caller's verified source. The lab reconstructs the exact source through
  `deploy/snapshot.sh` from receipt base revision/patch, compares generated
  source/context manifests to receipt evidence bytes/hashes/counts, verifies
  the current working tree files/modes/hashes against the verified manifest,
  rejects extra Go/workspace/environment/native-helper files, requires no patch
  for `release-clean` committed trees and the exact patch bytes/SHA-256 for
  `candidate-snapshot`, and fails closed before Docker or cleanup on drift.
  The static lab driver is built from the verified snapshot with a controlled
  Go `1.26.12` environment (`GOTOOLCHAIN=local`, `GOWORK=off`, `GOENV=off`,
  empty `GOFLAGS`, `GOPROXY=off`, `GOSUMDB=sum.golang.org`, `CGO_ENABLED=0`,
  `GOOS=linux`, `GOARCH=amd64`, `GOAMD64=v1`, private `GOTMPDIR`/`TMPDIR`,
  `go mod verify`, unchanged `go.mod`/`go.sum`, bounded timeout/output), then
  copied into the lab context. Ambient `GOFLAGS`/`GOWORK`/`GOENV`/unsupported
  `GOTOOLCHAIN`, missing/different/malformed patches, source/working-tree mode
  or path mismatch, unexpected candidate-snapshot metadata, stale evidence,
  wrong immutable ID/labels and unsupported toolchain fail before mutations.
  Derived evidence/binding records `verified_source_*`, verified manifest
  hashes/counts, verified candidate patch digest and `lab_driver_build_*`
  fields; ad hoc D07/D08 mode remains explicitly labelled
  `ad_hoc_not_release_qualified`/`release_receipt_verified=false`.
- `internal/desktop/native/container_lab_d10_test.go` covers positive
  release-clean and exact-patch candidate-snapshot paths, controlled driver
  metadata, candidate patch mandatory/exact behavior, changed tracked driver
  and qualification-helper source with unchanged HEAD, evidence manifest byte
  mutation with refreshed receipt hash, working-tree mode/path mismatch,
  ambient environment contamination, unsupported toolchain, extra
  `go.work`/`go.env`/`.env`/native-helper files, ancestor workspace, wrong
  expected/immutable ID/labels and stale evidence. Existing D08/D09 receipt,
  lab fake, cleanup, backend and tamper matrices remain passing; D09 native
  fixture helpers now construct exact committed source/context snapshots from
  the real snapshot helper instead of synthetic manifest placeholders.

### D10 F3 TLS timeout test investigation (D10-05)

- The preserved D09 candidate first-attempt race failure
  (`TestD04TLSHandshakeTimeoutAndInvalidHandshakesReleaseSlot`,
  `cmd/rbee/listener_test.go:578`, broken pipe under unrelated host load) and
  D09 diagnosis are copied/hash-recorded under the D10 F3 evidence. The
  failure occurred after a server-side `read tcp ... i/o timeout` on the same
  client port: the test configures a 150 ms `ReadHeaderTimeout`/300 ms read
  timeout and, under scheduler starvation, a legitimate client handshake or
  request exceeded the short test deadline; this is not a production data race
  or protocol/policy defect, and no `go test -race` data-race report was
  emitted.
- Repeated focused investigation on exact Go `1.26.12`: ordinary `-count=100`
  passed, race `-count=100` passed, race with `GOMAXPROCS=2 -count=200` passed,
  and ordinary with `GOMAXPROCS=1 -count=200` passed (all exit 0 under the
  existing loaded host; logs preserved in the D10 F3 evidence). No production
  timeout, TLS/security default, test assertion or fixture timing was relaxed
  or changed; the historical D09 first-failure evidence remains preserved.

### D10 audit policy, assurance and historical non-PASS dispositions (D10-06..10)

- **D05 T27 audit privacy remains OPEN/PARTIAL:** no maintainer approval for
  removing/replacing raw request-ID audit fields was given. Existing raw
  validated request-ID audit records/assertions, redaction, replay/idempotency/
  outcome contracts, API/SDK identifiers and metrics behavior are unchanged;
  no new correlation/key scheme or policy change is inferred.
- **Fresh assurance:** exact candidate source with Go `1.26.12` and current
  official vulnerability database (`govulncheck v1.11.0`, DB updated
  2026-12-16 21:59:06 UTC) exits 0 with `No vulnerabilities found.` and
  `Your code is affected by 0 vulnerabilities.` (non-reachable notes: 4
  imported-package/5 module findings); this is not a clean-scan claim for
  unavailable external tools. Approved external scanner binaries/databases
  (`trivy`, `grype`, `syft`, `osv-scanner`, `gitleaks`, `semgrep`, `checkov`,
  `clair`, `aqua`, `dockle`, `hadolint`, `cosign`, `codeql`, Docker Scout)
  remain absent and are **BLOCKED**. Read-only GitHub API checks record CodeQL
  workflow `disabled_inactivity`, zero workflow runs overall and for baseline
  `335ed1c...`, no CodeQL check-run among commit checks, and code-scanning
  alerts API HTTP 401 (`Requires authentication`) -> **BLOCKED**, not clean.
- **Historical five non-PASS rows/dispositions preserved:** `D02-R-R13`
  PARTIAL (Go 1.26.12 upgrade now completed in D09; approved external
  scanners/CodeQL separately BLOCKED), `D02-R-R16` NOT APPLICABLE (maintainer
  publication/successor CI, not agent action; D10 publication pending),
  `D03-F02` PARTIAL (fixed-size Xvfb root resize limitation), `D05-T27`
  PARTIAL (open raw request-ID audit policy), `D06-R-C11` PARTIAL (approved
  external scanners/databases unavailable; image/rootfs inventory is not a
  vulnerability/secret scan). Historical rows were not retroactively converted
  to PASS.
- **Unchanged security and scope boundaries:** v1 remains disabled by default;
  remote startup remains refused and listener examples loopback-only;
  authentication/authorization, leases/fencing, rate limits, replay/
  idempotency/outcome contracts, bounded input/resources, redaction and private
  evidence/output modes are unchanged; no endpoint, capability, proxy/fallback
  or CROWler/downstream code was added. Native arm64 CGO/hardware/toolchain,
  target CROWler-compatible VDI/account/network/Supervisor/browser
  qualification and real external scanner/CodeQL assurance remain
  external/unqualified.

### D10 acceptance ledger (D10-01..12)

| ID | Status | Evidence / exact source, command or remaining gap |
|---|---|---|
| D10-01 | PASS | Exact published D09 base `335ed1c...` verified clean; D09 commit diff equals published patch hash; published CI run `50429656496` success metadata and job statuses recorded with log API 403; full 251,723-byte/2,453-line validation prefix preserved; Go 1.26.12/module/security pins unchanged. |
| D10-02 | PASS | Baseline F1 false-success receipt reproduced; checked hash/count helpers, complete schema 5 validation before tag, manifest-last publication and owned cleanup/private modes implemented; `TestD10ContainerReceiptEvidenceIsFatal` and existing D08/D09 container/ownership tests passing. |
| D10-03 | PASS | Release-qualified lab reconstructs source via `deploy/snapshot.sh`, validates receipt/source/context/working-tree parity, exact candidate patch or clean commit, and controlled Go 1.26.12 driver build; evidence/binding fields record verified source/patch/driver provenance; positive candidate/release tests pass. |
| D10-04 | PASS | Fail-closed negative coverage for missing/different candidate patch, changed tracked/helper source, evidence/mode/path mismatch, ambient env contamination, unsupported toolchain, extra workspace/env/helper files, ancestor workspace, wrong IDs/labels and stale evidence; failures occur before Docker mutation/cleanup where required; ad hoc label separation retained. |
| D10-05 | PASS (investigation) | Preserved D09 TLS test first-failure log/diagnosis, cause analysis and focused ordinary/race repeats on exact Go 1.26.12 (100 ordinary, 100 race, 200 race GOMAXPROCS=2, 200 ordinary GOMAXPROCS=1) all exit 0; no production timeout, security default or test assertion changed. |
| D10-06 | PARTIAL (OPEN POLICY) | Maintainer approval for raw request-ID audit removal absent; existing audit behavior/tests/redaction/API/SDK/replay/outcome contracts preserved and documented; separate explicit policy decision required. |
| D10-07 | PASS | Fresh `govulncheck ./...` on exact candidate source with Go 1.26.12/current DB exits 0 with no reachable vulnerabilities; candidate/applied validation reruns recorded; not a clean-scan claim. |
| D10-08 | BLOCKED / PARTIAL | Approved external scanners/databases absent and CodeQL disabled/0 exact-SHA runs/alerts API 401 -> BLOCKED; five historical non-PASS rows/dispositions preserved above; no installation, activation or upload. |
| D10-09 | PASS (boundary) | Defaults/remote refusal/authn/authz/leases/rate/replay/bounds/redaction/private modes unchanged; no endpoint/capability/proxy/fallback/CROWler changes; native arm64 and target VDI/browser/account/network/Supervisor remain external/unqualified. |
| D10-10 | PASS | Current deployment/release-notes/security/operations/README documentation updated narrowly; historical D09 validation prefix preserved byte-for-byte and one D10 section appended; D10 report and raw evidence stored outside source tree under `/media/data/opencode/rbee/evidence/d10/`. |
| D10-11 | PASS local | Candidate full offline validation (format/shell/module, ordinary/race/CGO-free/coverage/vet/build/autobuild/static/govulncheck, F1/F2/F3 focused repeats, native/lab/Supervisor/private-netns/CLI/browser fixtures, host/container builds and release-qualified container lab) executed on exact tree; exact commands/results recorded in D10 report/evidence. |
| D10-12 | PASS local / publication pending | One machine-generated patch against exact `335ed1c`, fresh applied clone apply-check/application/reverse-check and full applied validation, candidate/applied changed-file hashes/modes/tree equality, pristine original checkout; no commit/tag/push/CI rerun/D11/publication performed. |

## D11 release readiness, ambiguous tag reconciliation and bounded closure

### D11 baseline, exact CI reconciliation and historical traceability (D11-01)

- **Published D10 baseline:** exact commit
  `04ed3bda5761c7fac7483b2067b50cf8731802f5` (parent
  `335ed1c0e9ac1ebdd9b66ecf9c9b30b93d8b055c`, subject
  `fix(deploy): harden container receipt evidence and lab source provenance`)
  was verified clean in the original checkout and at `origin/develop`; the
  published incremental diff is 12 files (9 modified, 3 added), 2,617
  insertions, 151 deletions, `git diff --check` clean. The D10
  `docs/release-validation.md` prefix is **265,402 bytes / 2,620 lines**,
  SHA-256 `4086daff69cb7c2c2c9e338be16b1d3fdbad5437c1668e8b058e54df36442080`,
  and is preserved byte-for-byte; only this D11 section is appended. The earlier
  D09 prefix (251,723 bytes / 2,453 lines, SHA-256
  `5d60a3f6aa1b25a4830b7dd678a666a83a81a4a3845957d46abef439bd8808ff`) remains
  intact inside it.
- **Exact D10 CI read-only reconciliation:** run `50519957164` (attempt 1) on
  exact SHA `04ed3bd...` is `completed/success` (created
  2026-12-19T17:53:08Z, updated 2026-12-19T18:04:02Z): `build` job
  `155882866095` completed/success with 17/17 steps including ordinary tests,
  race detector, `Test without CGO` and `Vet`; `native-x11` job `155882866302`
  completed/success with 12/12 steps. Job-log API requests returned HTTP 403;
  metadata was captured and no log content was fabricated or CI rerun. The
  earlier D09 run `50429656496` applies to D09 only.
- **Original D10 assignment crosswalk (appended; prior ledger records not
  rewritten):**

  | Original D10 assignment | Published D10 evidence reconciled |
  |---|---|
  | D10-01 baseline, inventory, prefix | Published D10-01 |
  | D10-02 exact CI reconciliation | Published D10-01 (D09 CI in D10; D10 CI is now tracked in D11-01) |
  | D10-03/04 F1 fix and tests | Published D10-02 plus independent reproducer and D10-11/12 |
  | D10-05/06 F2 source/runner and negative evidence | Published D10-03/04 plus D10-11/12; outer-test runner limitation scoped in D11-04 |
  | D10-07 TLS investigation | Published D10-05 |
  | D10-08 audit policy | Published D10-06, PARTIAL |
  | D10-09 scanner and CodeQL assurance | Published D10-07/08; govulncheck PASS distinguished from external BLOCKED |
  | D10-10 historical residuals, scope | Published D10-08/09/10 |
  | D10-11/12 full validation and applied delivery | Published D10-11/12 |

- **Unchanged pins/contracts:** Go `1.26.12` (`GOTOOLCHAIN=local`), RobotGo
  v0.110.8, module versions, `go.mod`/`go.sum`, package locks, base image and
  all security defaults are unchanged. Native release retains `CGO_ENABLED=1`;
  CGO-free testing and arm64 cross-build remain separate portability checks.

### D11 ambiguous container tag publication and bounded cleanup (D11-02, D11-03)

- **Root cause and baseline reproduction:** at D10 the cleanup handler only
  inspected/reconciled the final tag when `tag_publish_attempted=1`, which was
  assigned only after `docker tag` returned success. A side-effecting daemon
  request that mutates the tag and then returns a client error therefore left
  the final tag behind without reconciliation or tag disposition in `FAILED`.
  The D11 private fake-Docker copy reproduced this on published D10: tag
  mutation followed by synthetic exit 37 left the fake final tag pointing at
  the runtime ID, emitted exit 1/no success manifest, and `FAILED` contained
  only stage/runtime IDs (`preflight/d11-tag-baseline-mutate-leak.log`,
  `preflight/d11-tag-baseline-failing-v2.log`).
- **Correction:** `deploy/build-container.sh` records
  `tag_publish_attempted=1` after the successful absence/ownership check and
  immediately before the side-effecting `docker tag`, while the existing
  per-tag lock remains held through cleanup. Failure cleanup inspects the tag
  and classifies confirmed absence (`No such image` with supported exit),
  verified own runtime-image tag, other/retagged target, malformed output, or
  unconfirmed inspection (permission/engine/timeout error). Only a verified own
  tag is untagged; a post-removal inspection must confirm absence before any
  removed status is claimed. Other/retagged targets are preserved; unconfirmed
  states trigger no destructive action and are retained for review. `FAILED`
  now records `image_tag`, `tag_publication_attempted=true`, precise
  `tag_cleanup`, observed canonical `tag_cleanup_observed_id` when available,
  and stage/runtime IDs; no success receipt is written on failure. No immutable
  image is force-removed and no unrelated/preexisting tag is touched. Schema 5,
  checked receipt digest/count validation, F1 fail-closed behavior and output
  ownership/no-replace policies are unchanged.
- **Analogous side-effect review:** the lab temporary base-alias tag had the
  same ordering defect (`aliasCreated` set after the side-effecting tag);
  `container_lab_test.go` now records the attempt before `tag` so existing
  ownership-checked cleanup reconciles and removes only its verified alias
  (`TestD11LabAliasAttemptCleanup`). The derived-tag path already records
  `derivedAttempt` before build and cleanup already inspects/classifies it;
  the inventory-container path has no equivalent evidenced mutation+error
  reproduction and was assessed without broad rewrite (its create/cleanup
  ownership behavior remains unchanged).
- **Regression tests:** `TestD11AmbiguousContainerTagPublication` in
  `internal/deployment/d11_container_tag_test.go` preserves a private copy of
  the existing fake Docker fixture and covers: tag error without mutation
  (confirmed absent, no `rmi`); mutation followed by error (owned tag
  reconciled, removal re-inspected and confirmed, no success receipt/`FAILED`
  fields exact); unrelated retag preserved with observed ID; permission,
  engine, timeout and malformed inspection uncertainty with no destructive
  action; own-tag removal failure retained with runtime ID; remove-command error
  only claimed removed when absence is confirmed; post-remove unconfirmed
  inspection retained as uncertain; normal success and pre-tag F1 hash failure
  (no tag attempt/cleanup); unrelated sentinel preserved throughout. Existing
  D08/D09/D10 ownership, backend, late-claim, F1 receipt and manifest
  publication failure tests remain passing. Documentation now describes
  verified owned cleanup and retained uncertainty instead of the categorical
  claim that failures never leave a tag.

### D11 qualified invocation and provenance scope (D11-04)

- `deploy/README.md` now documents the exact supported outer invocation:
  `go test -count=1 -tags nativex11 -run '^TestD07ContainerNativeX11Smoke$'
  -v -timeout 12m ./internal/desktop/native` from the byte-verified isolated
  source with pinned Go 1.26.12, `CGO_ENABLED=1`, `GOTOOLCHAIN=local`,
  `GOENV=off`, `GOWORK=off`, empty `GOFLAGS`, `GOPROXY=off`,
  `GOSUMDB=sum.golang.org`, external `GOCACHE`/`GOMODCACHE`/`GOPATH`/
  `GOTMPDIR`/`TMPDIR`, and the actual environment variables including
  `RBEE_CONTAINER_NATIVE_X11_TEST=1`,
  `RBEE_D07_CONTAINER_RUNTIME_IMAGE`, `RBEE_CONTAINER_LAB_EVIDENCE_DIR`,
  `RBEE_CONTAINER_LAB_SOURCE_MANIFEST`, `RBEE_CONTAINER_LAB_RUNTIME_IMAGE_ID`
  and the required `RBEE_CONTAINER_LAB_CANDIDATE_PATCH` for candidate-snapshot
  receipts. Release-clean runs omit the patch and require a clean committed
  tree at the receipt revision; candidate runs require exact patch bytes/SHA
  from the receipt. No precompiled outer test binary from another checkout is
  supported (`labRepoRoot` uses `runtime.Caller`).
- The documented scope binds verified source/context manifests, working-tree
  files/modes/hashes, the controlled fixture driver build and immutable runtime
  image evidence. It explicitly does not claim standalone cryptographic
  attestation of the already-compiled outer test binary or arbitrary malicious
  toolchain/host protection. D11 validation records the outer command,
  controlled environment/toolchain, source manifest/receipt identity and
  test/driver distinction in the container-lab invocation evidence. Existing
  D10 F2 verified-source/driver and D08/D09 backend/receipt tests are preserved
  unchanged.

### D11 audit privacy decision and assurance gates (D11-05, D11-06, D11-07)

- **D05 T27 audit privacy remains OPEN/PARTIAL:** no explicit maintainer approval
  for removing/replacing raw caller request IDs from audit records was supplied
  for D11. No production code, audit assertions, redaction, replay/idempotency/
  outcome contracts, API/SDK identifiers or metrics behavior were changed. The
  existing validated-request-ID audit behavior and open policy decision remain
  documented; a separate explicit approval is required before any privacy
  change.
- **D11 vulnerability evidence:** fresh `govulncheck ./...` on exact candidate
  and applied source with verified Go `1.26.12` and official DB updated
  2026-12-16 21:59:06 UTC exits 0 with `No vulnerabilities found.` /
  `Your code is affected by 0 vulnerabilities.` (non-reachable 4
  imported-package/5 module findings noted). This is not a clean-scan claim for
  OS packages, native libraries, image secrets or other scanners.
- **Bounded local scanner plan (not approved/installed):** proposed minimal
  supported tool for maintainer approval is a single version-pinned Trivy
  release with official release checksum/signature verification, operator-
  controlled private binary/cache outside the repository, local-only scan of
  the exact final immutable image ID verified by receipt/labels, `--image-src
  docker` with no remote registry fallback/cloud upload, explicit OS/native/
  language scope and separate image-secret coverage of layers/config/history
  (or explicit gap reporting), redacted private output and recorded
  version/DB identity/update time/exit status/triage. No tool or database was
  installed/fetched and no third-party upload occurred; exact release/version,
  checksum, DB freshness/traffic and approval remain **BLOCKED** pending
  maintainer authorization. Absence of findings only has meaning for a
  completed stated scope.
- **CodeQL (maintainer-owned) remains BLOCKED:** read-only GitHub API check at
  exact baseline `04ed3bd...` records workflow `disabled_inactivity`, zero
  workflow runs overall and for that SHA, commit checks only `build` and
  `native-x11` (both success), and code-scanning alerts HTTP 401
  (`Requires authentication`); no CodeQL CLI/analysis is present. Maintainer
  next sequence: review Settings/code scanning and the pinned workflow
  (`.github/workflows/codeql.yml`, v3.25.3/Go 1.26.12) plus default-vs-advanced
  setup conflicts; only with approval re-enable the existing appropriate
  workflow, then require an actual successful exact-SHA CodeQL analysis and
  accessible alert triage. No workflow/config change, activation or run was
  performed.

### D11 release-readiness table and residual dispositions (D11-08)

| Gate | Status | Owner / exact evidence or next action |
|---|---|---|
| Local standalone validation | PASS local (final candidate/applied) | D11 validation runner on exact tree; exact commands/statuses/logs in D11 report/evidence. |
| Exact published D10 CI | PASS (metadata) | Run `50519957164` attempt 1 completed/success; build 17/17 and native-x11 12/12 steps success; logs API 403. |
| Audit policy D05 T27 | PARTIAL / OPEN POLICY | Maintainer explicit decision required; implementation unchanged. |
| Reachable Go vulnerabilities | PASS (bounded) | Fresh `govulncheck ./...` exit 0, no reachable vulnerabilities; not general security clearance. |
| OS/package/image-secret findings | BLOCKED | Approved scanner/database absent; maintainer approval required for the bounded pinned local scanner plan. |
| CodeQL | BLOCKED | Workflow disabled_inactivity, zero exact-SHA runs, alerts API 401; maintainer-owned enablement/analysis/triage required. |
| Platform/sandbox qualification | BLOCKED / external-unqualified | Native arm64 CGO hardware/toolchain and target CROWler-compatible VDI/browser/account/network/Supervisor policies not qualified; local synthetic owned tests and CGO-free cross-build are not target qualification. |
| Explicit production authorization | PENDING | Maintainer approval/publication and deployment; no production readiness or D12 claimed. |

- **Prior residual rows preserved:** `D02-R-R13` PARTIAL (Go upgrade completed;
  external scanners/CodeQL separately blocked), `D02-R-R16` NOT APPLICABLE
  (maintainer publication/successor CI; D11 publication pending), `D03-F02`
  PARTIAL (fixed-size Xvfb root resize limitation; no display feature added),
  `D05-T27` PARTIAL (open request-ID audit policy), `D06-R-C11` PARTIAL
  (approved scanner/databases unavailable; rootfs/package inventory is not a
  scan). Historical meanings are not changed or converted to PASS.
- **Readiness recommendation:** local code can be accepted for the measured
  standalone scope once D11 local validation passes; global security approval
  and target production deployment remain **BLOCKED/PENDING** while the
  maintainer-owned scanner, CodeQL, privacy, CI/publication and target
  qualification prerequisites remain incomplete. Stop after this bounded D11
  closure; no D12 or further implementation is started.

### D11 validation and delivery (D11-09, D11-10)

- Final candidate and fresh applied trees were validated sequentially with the
  pinned Go `1.26.12` toolchain (`GOTOOLCHAIN=local`, `GOFLAGS`/`GOWORK`/`GOENV`
  unset globally, `CGO_ENABLED=1` native), including targeted D11 tag/alias
  regressions, D10 F1/F2, D08/D09 ownership/backend/receipt tests, full
  ordinary/race/CGO-free/coverage/vet/vet-CGO0/build/autobuild/staticcheck/
  ShellCheck/module verify/tidy/gofmt/diff checks, fresh `govulncheck`, owned
  native Xvfb, D06 lab, Supervisor, private-netns, CLI refusal, browser lab,
  host/container builds and receipt-bound release-qualified container lab.
  Exact command statuses/logs/skips and image identities are recorded in the
  D11 consolidated report and raw evidence; no artificial retry loop was used.
- The D11 patch is generated from the actual candidate tree against exact
  `04ed3bd...`, checked/applied/reverse-checked on a fresh applied clone, with
  changed-file byte/mode/tree equality, D10+D09 validation prefix preservation
  and original checkout integrity verified. No commit, tag, push, PR, CI
  rerun, workflow activation, deployment, dependency change or D11/CROWler
  production integration was performed. Successor CI/publication remain
  PENDING maintainer action.

### D11 acceptance ledger (D11-01..10)

| ID | Status | Evidence / exact source, command or remaining gap |
|---|---|---|
| D11-01 | PASS (metadata; CI logs blocked) | Exact D10 baseline `04ed3bd...` clean original/remote; published diff/prefix hashes verified; exact D10 CI run `50519957164` attempt 1 completed/success with both jobs/steps success and log API 403 recorded; D10 prefix 265,402 bytes/2,620 lines preserved and original-assignment crosswalk appended; D09 prefix intact. |
| D11-02 | PASS | Ambiguous tag mutation+error reproduced on published D10 with preserved baseline log; attempt recorded before `docker tag`, cleanup reconciles under held lock with confirmed/own/other/unconfirmed classification, removes only verified own tag and confirms absence, retains uncertainty and records tag/IDs/status in `FAILED`, no false success; docs corrected; schema/receipt/output contracts preserved. |
| D11-03 | PASS | `TestD11AmbiguousContainerTagPublication` covers all requested success/error/retag/inspection-uncertainty/removal-confirmation/sentinel/F1 cases; `TestD11LabAliasAttemptCleanup` covers analogous alias attempt; existing D08/D09/D10 deployment tests pass; first baseline failure and final pass logs preserved. |
| D11-04 | PASS | Exact clean/candidate outer invocation, env variables (including `RBEE_CONTAINER_LAB_CANDIDATE_PATCH`), build tags and prerequisites documented; D11 validation records controlled outer command/env/toolchain/source receipt/test-driver distinction; outer binary attestation limitation explicit; D10 F2/D08/D09 tests preserved. |
| D11-05 | PARTIAL (OPEN POLICY) | No explicit approval supplied for raw request-ID audit removal; existing code/tests/redaction/API/SDK/replay/outcome contracts unchanged; separate explicit policy decision required. |
| D11-06 | PARTIAL / BLOCKED external | Fresh exact-source/toolchain `govulncheck` exit 0 with no reachable vulnerabilities recorded; approved OS/package/image-secret scanner/database prerequisites absent and not installed/fetched; minimal pinned local scanner approval/scope/DB/coverage checklist recorded; no clean-scan claim. |
| D11-07 | BLOCKED | Read-only CodeQL state `disabled_inactivity`, zero workflow runs overall/exact SHA, commit checks only build/native-x11, alerts API 401; no CodeQL CLI/analysis; maintainer-owned enablement/exact-SHA analysis/triage sequence documented; no config/activation/run. |
| D11-08 | PASS (readiness reconciled) | Compact readiness table with PASS/PARTIAL/BLOCKED/PENDING states, owners/evidence/next actions, five historical residual dispositions preserved, native arm64/target VDI/sandbox/production boundaries explicit; no further implementation task created. |
| D11-09 | PASS local | Final candidate and fresh applied applicable targeted/full ordinary/race/CGO-free/coverage/vet/vet-CGO0/build/autobuild/static/shell/module/fresh-govulncheck/native/lab/Supervisor/private-netns/CLI/browser/host/container/release-qualified lab checks executed with exact logs/statuses; explicit external/privacy blockers recorded; no artificial green retry. |
| D11-10 | PASS local / successor CI PENDING | One machine-generated D11 patch against exact `04ed3bd...`; fresh applied clone apply-check/application/reverse-check and equality; applied validation; D10 validation prefix preserved; original checkout clean; one consolidated report/raw evidence outside source tree; no commit/tag/push/CI rerun/workflow activation/deployment; publication and successor CI PENDING maintainer action. |

## D12 inventory container ownership cleanup and final local release gates

### D12 baseline, exact CI and preserved history (D12-01)

- **Published D11 baseline:** exact commit
  `3bd3e47586511b51dd6051304f2ca91ef70dc342` (parent
  `04ed3bda5761c7fac7483b2067b50cf8731802f5`, subject
  `fix(deploy): reconcile ambiguous tag publication and document lab invocation`)
  was verified clean in the original checkout and at `origin/develop`;
  published diff is 10 files (8 modified, 2 added), 1,046 insertions, 98
  deletions, `git diff --check` clean. The D11
  `docs/release-validation.md` prefix is **283,547 bytes / 2,847 lines**,
  SHA-256 `3b4b3449d43a2a1c6ca7de2b59154721c4b5c0cff373dd4e7f51df99558d483a`,
  and is preserved byte-for-byte; only this D12 section is appended. Earlier
  D10/D09 validation prefixes remain intact inside it.
- **Exact D11 CI read-only reconciliation:** run `50554616304`, attempt 1, on
  exact SHA `3bd3e475...` is `completed/success` (created
  2026-12-19T23:36:35Z, updated 2026-12-19T23:52:16Z): `native-x11` job
  `155991108856` completed/success with 12/12 steps; `build` job `155991109053`
  completed/success with 17/17 steps (including race, CGO-free and Vet). No CI
  rerun, workflow change or log fabrication occurred.
- **Unchanged pins/contracts:** Go `1.26.12` (`GOTOOLCHAIN=local`), RobotGo
  v0.110.8, module versions, `go.mod`/`go.sum`, package locks and base image
  are unchanged; native release retains `CGO_ENABLED=1`, CGO-free testing and
  arm64 cross-build remain separate portability evidence. D11-01..10 and D10
  crosswalk meanings remain unchanged.

### D12 disposable inventory-container ownership and ambiguous create cleanup (D12-02, D12-03)

- **Reproduced D11 defect:** D11 assumed a syntactically valid returned
  container ID established ownership and its cleanup force-removed the
  recorded ID; ambiguous create mutation/error with no returned ID left a
  container with only stage/runtime/image_tag in `FAILED`. A private
  fake-Docker create fixture writing state then returning exit 37 without an ID
  reproduced this on published D11: exit 1/no success manifest, one fake
  disposable container left, no `inspection_container_name`, attempted flag,
  observed ID or cleanup disposition in `FAILED`, and no reconciliation call
  after create (`preflight/d12-inventory-baseline-repro.log`). The fake-only
  fault injection used no real daemon mutation.
- **Correction:** `deploy/build-container.sh` now records the intended
  invocation-specific name, expected immutable runtime image ID and attempt
  before the side-effecting `docker create`; prechecks the exact intended name
  read-only and refuses an existing or ambiguous name without claiming
  ownership. Create passes `--name`, an invocation ownership label
  (`rbee.container.invocation`), a private `--cidfile`, `--network none` and the
  verified runtime ID. Full canonical returned ID, private CID-file canonical
  ID and subsequent typed container inspect must agree; inspect verifies full
  canonical container ID, exact `/name`, immutable image ID, invocation label
  and never-started `created`/`false` running state together before export or
  cleanup. Export uses only the verified full ID. Removal uses one ordinary
  non-forced `docker rm` of that verified ID and a subsequent exact-ID inspect;
  `rootfs_inventory_container_removed=true`, schema 5 receipt creation and tag
  publication occur only after confirmed absence. A removal error remains a
  build failure even if absence can later be confirmed. Unverified, mismatched,
  malformed, ambiguous, unrelated or uncertain objects are never removed by
  name/image guess/force flag; cleanup retains them and `FAILED` records
  intended name, attempted flag, expected image ID, safely observed IDs
  (including differing CID evidence), precise `inspection_container_cleanup`
  disposition, removal-attempted marker when applicable and review requirement.
- **Analogous/dependent paths:** D11 tag reconciliation and lab alias attempt
  behavior, D10 receipt evidence/source provenance and existing output
  ownership/no-replace/private modes are preserved. The existing D08
  image-mismatch test previously expected forced removal of a syntax-only ID;
  it was corrected to the stronger fail-closed assertion: build fails before
  export/tag/receipt, no `rm`/`rmi` occurs, the observed container file and name
  pointer remain, and `FAILED` records unverified retained-for-review
  disposition plus review marker. The D12 normal path retains schema 5 exact
  digests/counts and manifest-last publication, with additional failure-only
  evidence fields.
- **Tests:** `TestD12InventoryContainerAttemptCleanup` covers confirmed no
  mutation create error; mutation-then-error with and without returned ID;
  malformed/missing returned ID; malformed/missing/conflicting CID evidence
  preserving unrelated seeded containers; pre-existing same-name refusal;
  wrong image/label/name/running state preservation; precheck/post-create
  inspection permission/engine/timeout/malformed/no-such classification; normal
  removal failure, mutation-then-error, success-but-unconfirmed, and post-remove
  permission/engine/timeout/malformed confirmation; export failure cleanup;
  normal success verified schema 5 receipt; and unrelated sentinel
  container/name-pointer/tag/file immutability. `TestD12RealInventoryContainerSmoke`
  is an opt-in normal real-Docker smoke of exact create/ownership-inspect/
  ordinary-rm/confirmed-absence using a full immutable image ID and no ambiguous
  daemon fault injection.

### D12 audit policy, assurance and final readiness (D12-04..07)

- **D05 T27 audit privacy:** no explicit approval to remove raw caller-supplied
  request IDs from audit records was supplied with D12; code, audit assertions,
  redaction, API/SDK identifiers, replay/idempotency/outcome and metrics
  behavior remain unchanged. Status remains **PARTIAL / OPEN POLICY**;
  separate explicit maintainer decision required.
- **D12-05 vulnerability/scanner assurance:** fresh exact-source Go `1.26.12`/
  current official DB `govulncheck ./...` exits 0 with `No vulnerabilities
  found.` / `Your code is affected by 0 vulnerabilities.` (non-reachable 4
  imported-package/5 module findings noted); this is bounded Go reachability
  evidence, not OS/package/image-secret clearance. D11's bounded single
  version-pinned local scanner plan remains unapproved; scanner binaries/DBs
  remain absent and **BLOCKED** with no install/fetch/upload. Maintainer action
  is to approve exact tool/release/checksum/DB scope or supply owned scan
  evidence for the exact image ID.
- **D12-06 CodeQL:** read-only GitHub API at baseline `3bd3e475...` records
  workflow `disabled_inactivity`, zero runs overall and for exact SHA, commit
  checks only `build` and `native-x11` (both success), alerts API HTTP 401 and
  no CodeQL CLI/analysis; **BLOCKED**. Maintainer sequence remains: check
  Settings/code scanning for default-vs-advanced setup conflicts, independently
  approve re-enabling the existing pinned workflow, obtain actual successful
  exact-SHA CodeQL analysis and accessible alert triage. No configuration,
  activation or CI run is performed.
- **D12-07 readiness table and residuals:** local code readiness is limited to
  measured local validation; exact published D11 CI is PASS (metadata),
  privacy policy PARTIAL/OPEN, fresh Go reachability PASS (bounded), external
  scanner/DB findings BLOCKED, CodeQL BLOCKED, platform/sandbox/native arm64/
  target VDI/browser/account/network/Supervisor qualification BLOCKED/external-
  unqualified and production authorization PENDING maintainer. Historical
  residual meanings `D02-R-R13` PARTIAL, `D02-R-R16` NOT APPLICABLE,
  `D03-F02` PARTIAL, `D05-T27` PARTIAL and `D06-R-C11` PARTIAL are preserved
  without rewriting. No UI/browser/native capability, remote activation,
  dependency/image/toolchain change, downstream implementation or D13 task is
  created. Once local validation passes, local code is acceptable for the
  measured standalone scope; external gates remain owned/blocked/pending.

### D12 validation and delivery (D12-08, D12-09)

- Final candidate and fresh applied trees were validated sequentially using
  exact pinned Go `1.26.12` (`GOTOOLCHAIN=local`, `GOFLAGS`/`GOWORK`/`GOENV`
  unset globally, native `CGO_ENABLED=1`) for targeted D12 inventory/tag/alias/
  receipt regressions, D08/D09/D10/D11 preservation, ordinary/race/CGO-free/
  coverage/vet/build/autobuild/static/shell/module checks, fresh govulncheck,
  owned local native/lab/Supervisor/private-netns/CLI/browser regressions,
  host/container builds, normal real-Docker inventory smoke and
  release-qualified container lab with the documented controlled outer
  invocation. Exact commands/statuses/logs/IDs/skips are recorded in the D12
  consolidated report and private evidence; no artificial retry or unsupported
  black-box Docker fault injection is claimed.
- One machine-generated D12 patch against exact `3bd3e475...` was applied and
  reverse-checked on a fresh clone; candidate/applied inventories, modes and
  tree equality and the preserved D11+D10+D09 validation prefix were verified;
  the original checkout remains clean. No commit, tag, push, PR, merge, CI
  rerun, workflow activation, deployment or production integration was
  performed; publication and D12 successor CI remain PENDING maintainer action.

### D12 acceptance ledger (D12-01..09)

| ID | Status | Evidence / exact source, command or remaining gap |
|---|---|---|
| D12-01 | PASS (metadata; CI logs blocked) | Exact D11 base `3bd3e475...` clean original/remote; published diff and 283,547-byte/2,847-line prefix hash `3b4b...` verified; exact D11 CI run `50554616304` attempt 1 completed/success with build 17/17 and native-x11 12/12 steps; no original/GitHub mutation or rerun. |
| D12-02 | PASS | Published D11 inventory create mutation/error reproduced with fake-only injection; pre-create name/attempt expected image recorded, ownership label/private CID/network-none create, typed full ID/name/label/image/never-started verification, export by verified ID, ordinary non-forced removal with confirmed absence and truthful retained uncertainty/unverified evidence in FAILED; no false success or canonical-syntax deletion authority. |
| D12-03 | PASS | `TestD12InventoryContainerAttemptCleanup` matrix and corrected stronger D08 image-mismatch preservation assertion pass with unrelated sentinels unchanged; D11 tag/alias, D10 receipt/source and existing ownership/backend tests pass; opt-in normal real-Docker inventory smoke passes on exact immutable image ID. |
| D12-04 | PARTIAL (OPEN POLICY) | No explicit approval for raw caller request-ID audit removal; existing implementation/tests/redaction/API/SDK/replay/outcome/metrics contracts unchanged; separate maintainer decision required. |
| D12-05 | PASS (bounded) / BLOCKED external | Fresh exact-source govulncheck exit 0/no reachable Go vulnerabilities recorded; approved external OS/package/image-secret scanner/database prerequisites absent and uninstalled; bounded plan/checklist retained, no clean clearance claimed. |
| D12-06 | BLOCKED | Read-only CodeQL state disabled_inactivity, zero runs overall/exact SHA, checks only build/native-x11, alerts API 401, no CLI/analysis; maintainer-owned enablement/analysis/triage sequence documented; no config/activation/run. |
| D12-07 | PASS (readiness reconciled) | Current local-vs-external readiness table with owners/actions; five historical residual dispositions preserved; native arm64/target VDI/sandbox/production boundaries and no expanded capability/D13 claims explicit. |
| D12-08 | PASS local | Final candidate/applied targeted and full applicable checks actually executed once per tree with exact statuses/logs/skips and explicit blocked prerequisites; no fabricated tool/result or extra repetitions without cause. |
| D12-09 | PASS local / successor CI PENDING | Machine-generated D12 patch against exact `3bd3e475...`, fresh clone apply/check/reverse and tree/mode/hash equality, preserved D11 validation prefix, one appended section/report/evidence outside source, original checkout pristine; no publication or D13 started. |

## D14 audit privacy implementation and security assurance preparation

### D14 approved policy and source change (D14-01..03)

- **Approved audit privacy:** D14 implements the maintainer-approved decision
  to remove caller-supplied request identifiers from RBee audit logs only,
  while preserving HTTP API/SDK validation and identifiers, lease binding,
  request fingerprints, conflict detection, at-most-once execution,
  coalescing/replay, authorization and authoritative outcome lookup. The
  correction removes the `request_id` structured field from command and batch
  terminal outcome logs, submission rejection/replay/conflict logs and
  outcome-read/not-found logs across JSON and text formats and all levels. It
  does not replace the identifier with a hash, truncation, alias, path or new
  correlation field, does not suppress audit events and does not add a
  configuration switch. Event messages, severity, principal, action, effect,
  completed/total counts, replay flags and stable error classifications
  (including `request_id_conflict`) remain.
- **Regression coverage:** focused D14 tests were added and the existing D05/
  D07 audit tests were updated rather than deleted, with stronger negative
  assertions after reproducing the raw-ID leak on the exact baseline.
  Coverage includes synthetic `ValidateRequestID`-valid IDs, prefix/suffix
  markers, JSON and text handlers at debug/info/warn/error thresholds, V1/V2
  single and batch terminal outcome writer branches, first completion, replay,
  concurrent coalescing, different-payload conflicts, submission rejection,
  outcome in-flight/terminal/missing/foreign-principal reads, maximum-valid-
  length IDs in header and path, invalid/duplicate headers, redaction canaries,
  metric exposition and work-charge-once behavior. Detailed commands,
  baseline failure evidence, race repetitions and full candidate/applied
  results are recorded in the external D14 report.
- **Historical policy preserved:** D12 and earlier `docs/release-validation.md`
  sections and residual dispositions remain byte-for-byte historical records.
  The D05 T27 row previously recorded PARTIAL/open policy; D14 closes that
  policy prospectively only if the final audit privacy and behaviour matrix
  passes. Historical residuals `D02-R-R13` PARTIAL, `D02-R-R16` NOT APPLICABLE,
  `D03-F02` PARTIAL, `D05-T27` PARTIAL (historical) and `D06-R-C11` PARTIAL are
  not rewritten or converted to PASS retroactively. D13 remains external
  report-only evidence; D13 release-clean artifacts and the historical
  release-qualified lab run do not qualify changed D14 source.

### D14 scanner and CodeQL preparation (D14-04..06)

- **Verified local scanner scope:** D14 authorises acquiring and verifying the
  pinned official Trivy `v0.77.0` Linux/amd64 distribution (release tarball
  SHA-256 `c9504e6ff8184b91e8e7266c84ad8538f76347f1e5488e07cb083855883cd9a6`,
  checksums asset SHA-256 `8bae635124385ea8e63dfbf5308ea30df8de6326a01be38368360b67de65977a`)
  and its Sigstore/Cosign verification identity against official release
  instructions, using only private local paths and no unverified executable.
  The official vulnerability database must be verified by observed scanner
  metadata/freshness. Scans bind exact local immutable image IDs with
  `--image-src docker`, explicit vulnerability and secret scanning including
  image-config secrets, no implicit ignore-file suppressions and redacted
  evidence. The D13 release-clean runtime image
  `sha256:6015888baaa3036cd991364a290750aff34705ab9b7df4c532acac2f43877754`
  is comparison evidence only when retained; the final fresh-applied D14
  runtime image is mandatory. Scanner version/binary hash, database identity/
  age, commands, findings/triage, image/receipt binding and coverage gaps
  (including unregistered native libraries, historical layers and build-stage
  content not covered) are reported externally. No image contents or findings
  are uploaded and no dependency/base/Go/runtime-package upgrade is authorised.
  Rootfs/package inventory and path checks are not scanner clearance.
- **CodeQL compatibility preparation:** the D12 baseline
  `.github/workflows/codeql.yml` pinned `github/codeql-action`
  `d39d31e687223d841ef683f52467bd88e9b21c14` (`v3.25.3`, Node 20 and an old
  default bundle), plus older Node 20 action pins, which are incompatible with
  current runner runtime expectations and affected by the published CodeQL
  Action advisory. D14 updates only that workflow to immutable full-SHA pins
  for current compatible releases (`github/codeql-action` v4.39.7, checkout
  v7.0.1, setup-go v7.1.0 and harden-runner v2.24.1, all Node 24), keeps Go
  `1.26.12`, the Go/JavaScript matrix including owned JS fixtures and
  least-privilege permissions/event scope, and uses language-specific build
  paths (Go manual `CGO_ENABLED=1 go build -trimpath ./...` with native X11
  dependency setup; JavaScript build-mode `none`, with no redundant Go build
  or autobuild step). Enabling an existing compatible workflow is permitted
  only if repository permissions and state confirm it is safe; no push is
  made. Historical D12/D13 remote state (workflow `disabled_inactivity`, zero
  exact-SHA runs and alerts API 401) is distinguished from D14 preparation,
  any accessible exact-SHA analysis, and successor analysis for the published
  D14 SHA (pending maintainer publication). Workflow syntax or an unrelated
  successful CI run is not CodeQL analysis, and exact findings/alert triage
  remain in the external D14 report.

### D14 documentation, validation and delivery scope (D14-07..10)

- **Documentation:** current audit contract in `docs/security.md`,
  `docs/operations.md`, README, release notes, migration, architecture,
  supervisor runbook and deployment guidance now states that caller request
  IDs are omitted from audit logs while API/SDK/replay/outcome semantics stay
  unchanged, and documents scanner/CodeQL split states and evidence
  restrictions. Historical D05-D13 sections retain their original meanings.
  This D14 section is appended without changing the exact 295,809-byte /
  3,001-line D12 prefix (SHA-256
  `429a4efd40c76036e1f91d45bec8e2808adb46a2a542ef03c9eb9acb031a45c3`).
- **Validation scope:** candidate and fresh applied trees are validated
  sequentially under pinned Go `1.26.12` with controlled `GOTOOLCHAIN=local`,
  `GOENV=off`, `GOWORK=off`, empty `GOFLAGS` and native `CGO_ENABLED=1`:
  diff/gofmt/module verify/tidy byte equality, shell syntax and ShellCheck,
  staticcheck, toolchain/native linkage checks, ordinary/race/CGO-free/
  coverage/full tests, vet both modes, build/autobuild, focused D14 audit/
  replay/ownership/race repetitions, D08-D12 deployment/lab regressions, owned
  Xvfb/native, two-display lab, Supervisor, private-netns, CLI remote-refusal
  and synthetic local browser fixtures where supported, fresh govulncheck,
  exact-patch host/container builds with receipt verification, release-
  qualified container lab bound to the final candidate receipt/patch and real
  inventory smoke. Actual results, skips, failures and evidence hashes are
  recorded in the external D14 report; unavailable platform/native ARM64 CGO/
  target VDI/account/network/Supervisor qualification and production
  authorization remain external/unqualified and are not inferred from local
  checks.
- **Delivery and D14 ledger scope:** the final machine-generated patch is
  generated from actual files against exact D12 base
  `9aae4f89011ede339a712c61dd4025779e9de929`, checked/applied/reverse-checked
  on a fresh clone, with source/tree/mode equality verified and the original
  checkout left pristine. The patch, report, scanner binaries/databases,
  private scan JSON, SARIF and receipts remain outside tracked source. Final
  `D14-01..D14-10` statuses (`PASS`/`PARTIAL`/`FAIL`/`BLOCKED`/`PENDING`/
  `NOT APPLICABLE`), exact artifact/receipt/scan identities, CodeQL state,
  remaining owner actions and local-vs-release GO/NO-GO are recorded once in
  the external D14 validation report kept outside the repository. No commit,
  push, PR, merge, tag, image publication, deployment, CROWler change or D15
  task is performed; local code acceptance is separate from global security
  clearance and production release.
