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
  token registry or historical window IDs. Tokens and raw window IDs are never
  returned to HTTP clients or logged.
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
