# Native desktop support

RBee targets one Linux X11 screen with the XTEST input extension and CGO. The
native adapter is built only for `linux && cgo`; other targets fail startup with
an explicit unsupported-backend error.

Wayland, multiple X screens, multi-monitor coordinate spaces and arbitrary
keyboard layouts are not supported in this revision.

## Startup probe

Before serving, the executor opens an XGB connection to `DISPLAY`, verifies the
XTEST extension, and reads the root-window dimensions. A missing, inaccessible
or extension-less display fails startup; readiness is never claimed from a
nonempty `DISPLAY` alone.

The probe runs on the same serial worker that owns all later native calls. It
does not run concurrently with command execution or cleanup.

## Geometry and movement

Pointer coordinates are X11 root-window pixels with origin `0,0`. The backend
rejects targets outside the current screen rectangle and coordinates outside the
native signed 32-bit range. The geometry generation increases when the detected
screen size changes.

`moveMouse` uses direct pointer movement, then verifies the final pointer
position. Legacy jitter, random circular detours and unchecked sleeps have been
removed. A final-position mismatch is reported as an uncertain outcome. In v2,
`moveMouse` must carry both coordinates explicitly; a bare move is rejected
rather than silently moving to `0,0`.

V2 `click` and `right_click` with both coordinates move the pointer and then
click at that point as one command; the move and click execute contiguously on
the serial worker. The worker repeats the lease and context checks immediately
before each native call. A release that lands after the final check but before
the OS call cannot retroactively prevent that call; the outcome is classified
conservatively and the release waits for the worker to return. X11 focus,
window and resize changes between operations remain external time-of-check /
time-of-use effects and cannot be eliminated by the service. A partial target is rejected before native input and a move
failure prevents the click. V2 clicks without coordinates act at the current
pointer.

V1 keeps its historical contract: `click` and `right_click` ignore supplied
coordinates and act at the current pointer.

## Live geometry

`GET /v2/geometry` enqueues a geometry read on the same serial worker as every
native call. It does not require a lease, cannot overlap a command, probe or
cleanup, and updates the cached geometry and generation. A display-unavailable
result faults the executor and changes readiness to 503.

## Text and keys

`type` sends exact printable ASCII (bytes `0x20` through `0x7e`) one rune at a
time, checking cancellation between runes. Unsupported characters are rejected
before any native dispatch. There is no clipboard fallback and no deliberate
typo injection.

`keyTap` accepts a conservative allow-list: letters, digits, F1-F12,
Enter/Return, Tab, Escape, Space, Backspace, Delete, arrows, Home, End, PageUp
and PageDown. Modifiers, chords and arbitrary key names are rejected.

A successful native dispatch does not prove that the focused application
received or acted on the input.

## Outcome semantics

The executor separates status, effect and known progress:

- a completed job with every command dispatched reports effect `dispatched`;
- an input, lease recheck or geometry recheck rejected before dispatch reports
  `not_started`;
- a known successful prefix followed by a pre-dispatch failure reports
  `partial` with the exact completed count;
- cancellation between steps reports `cancelled` and the known prefix;
- a lease or generation lost while a live geometry read is blocked is rechecked
  before input and reports `not_started` when nothing was dispatched;
- a native call that may have had effects but did not return a definite result
  reports `unknown`;
- `ErrUncertain` faults the executor immediately, rejects new admission and
  preserves the known prefix;
- `ErrUnavailable` faults the executor and preserves a known prefix;
- a client cancellation while a native call is active gets a bounded 100ms
  cooperative grace, after which the executor faults rather than remaining
  ready indefinitely.

Accepted jobs always publish an authoritative internal outcome; pre-admission
rejection remains a separate error. A timer for a completed job cannot fence a
later job.

When an idempotent request carries `X-RBee-Request-ID`, the job context is
detached from the client connection and runs under the absolute command
deadline instead. Its terminal outcome is recorded under the authenticated
principal and request identifier before the result is delivered. A duplicate
request with the same fingerprint waits for or reads that outcome; a different
request under the same identifier is rejected. The registry is bounded by
`execution.outcome_capacity` and `execution.outcome_retention`.


## Desktop leases

One executor owns one desktop. A principal acquires an exclusive lease before
submitting commands, and the same principal must present the lease on every
command or batch. Acquisition fails while another lease exists.

Release marks the lease `releasing`, cancels queued work and requests
cancellation of the active native call. The lease is cleared only after the
worker is idle and cleanup succeeds, so a new owner cannot inherit native state
from the previous one. Expiry follows the same cleanup path. A release that
cannot confirm quiescence or cleanup faults the executor and retains a `failed`
lease record; it does not return the desktop to the available pool.

Leases are process-local. The instance ID and lease generation are regenerated
after restart, and a previous lease ID is never valid in a new process.

## Readiness, faults and cleanup

`/healthz` stays available while native work is blocked. `/readyz` follows the
executor state. A startup probe failure, a display-unavailable result or an
ambiguous stuck native call faults the executor and rejects new commands.

When a native call remains active past its absolute deadline, RBee marks the
desktop faulted, cancels waiting jobs and never starts a replacement call. The
stuck worker is not forcibly cancelled by Go; CGO cannot provide that guarantee.
After the worker eventually returns, cleanup may run, but RBee does not
automatically unfence the desktop.

Shutdown drains HTTP work, waits for native quiescence and only then invokes
cleanup with its own deadline. Failure to confirm quiescence exits non-zero and
requires the supervisor to reset the isolated display or VDI before reuse.

## Native fixture

Native tests are opt-in and build-tagged to avoid input on a developer desktop:

```sh
Xvfb :99 -screen 0 800x600x24 &
DISPLAY=:99 RBEE_NATIVE_X11_TEST=1 \
  go test -tags nativex11 -run TestNativeX11Fixture -v ./internal/desktop/native
```

The fixture creates and focuses its own X11 window, verifies pointer movement
and clicks, and checks exact ASCII text and Enter delivery. It does not use a
user's active desktop.
