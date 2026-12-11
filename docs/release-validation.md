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
| full suite/race/build/vet/scanners | PARTIAL | Suite/race/vet/build pass; staticcheck clean; govulncheck has pinned-Go findings; shellcheck unavailable |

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
  1.26.11. They require a maintainer decision to move to Go 1.26.12 or accept
  the risk. The affected traces are in the loopback HTTP client/server; remote
  exposure is refused and the service remains loopback-only.
- `shellcheck` was not installed in the verified toolchain. No shell script
  scanner result is claimed.
- GitHub Actions were not executed from this environment. The reported push
  workflow run was not independently confirmed.

## Unverified conditions and blockers

- Standard-library vulnerabilities fixed only in Go 1.26.12 remain. This is a
  release-risk decision, not a pass.
- arm64 CGO-native RobotGo/XTEST runtime and a real VDI image were not
  available. The no-CGO cross-build is not native evidence.
- CROWler was not modified or executed against this revision.
- Remote listeners remain refused by design; TLS/mTLS over a real management
  network and multi-container deployment were not exercised.
- Fault injection uses the fake backend; real display hot-unplug and supervisor
  reset were not exercised.
- Request IDs remain optional. Missing/retained-expired outcomes are not proof
  of no side effect, and there is no cross-restart exactly-once guarantee.

## Release decision

The P0 release blockers are fixed and the regression matrix passes for the
tested loopback amd64 environment. The protocol and SDK now agree on typed
reconciliation, lease identity, live geometry and work admission. The candidate
is not a production release until the Go 1.26.12 vulnerability decision,
arm64/native VDI evidence, CROWler migration and external CI are resolved by
the maintainer.
