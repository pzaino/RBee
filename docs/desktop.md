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
removed. A final-position mismatch is reported as an uncertain outcome.

`click` and `right_click` keep the v1 contract: they act at the current pointer
position and ignore supplied coordinates. Use a `moveMouse` followed by `click`
in one batch when an atomic move-and-click sequence is required.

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
