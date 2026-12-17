# RBee supervisor runbook

This runbook describes how a VDI or service supervisor should observe and
recover an RBee process. RBee manages one isolated X11 desktop. It never
reconnects to a lost display, never unfences itself and never retries ambiguous
native input automatically. The supervisor owns process restart and display/VDI
reset.

See [operations.md](operations.md) for deployment, [metrics.md](metrics.md) for
the optional scrape schema, and [api.md](api.md) for outcome reconciliation.

## Signals

| Signal | Meaning | Supervisor action |
|---|---|---|
| `GET /healthz` (or `HEAD`) | Process liveness. Health probes bypass authentication and never call the native backend. | Restart only when the process cannot answer or has exited. A 200 does not mean the desktop is usable. |
| `GET /readyz` (or `HEAD`) | 200 only in `ready`; 503 in `draining` or `faulted` (in-process `starting` also reports 503, but normally the listener is not open yet during startup). | Use as the startup gate. A 503 after readiness means draining or faulted; inspect state/logs and do not send new commands. |
| `GET /metrics` (optional) | Authenticated Prometheus text exposition when `observability.enable_metrics=true`; requires `metrics.read` and the configured desktop grant. It is reachable on the open management listener while ready, faulted or draining on existing handlers; it is not reachable during pre-listener startup because the listener opens only after startup probing succeeds. | Scrape with a dedicated principal. Use `rbee_executor_state`, `rbee_executor_faulted`, `rbee_executor_faults_total`, `rbee_desktop_observation_known` and both startup/periodic probe age series. `rbee_desktop_probe_age_seconds` is the periodic-age series only; check the known flag to distinguish "not yet observed/disabled" from a fresh age, and use `rbee_desktop_startup_probe_age_seconds` for the mandatory startup observation. Never make a lease or command call from the scraper. |
| Structured logs | Fixed-field JSON or text `slog` records. Executor transitions emit `executor state transition` with `from`, `to` and a fixed `reason`; fault transitions are error-level and emit once per actual transition. | Alert on `to=faulted`, `to=draining` and process exit status. Do not parse payloads or expect per-tick idle probe logs. |
| Process exit status | 0 only after confirmed HTTP/native drain and cleanup on normal shutdown; non-zero means shutdown, native drain or cleanup could not be confirmed. | Treat non-zero as a fenced display outcome: reset the display/VDI before reuse. |
| `SIGTERM` / `SIGINT` | Requests graceful shutdown: readiness cleared, admission stopped, queued jobs cancelled, shutdown sockets closed, active work drained, then cleanup. | Send once, wait for the configured shutdown/cleanup budget and exit status, then reset the display if exit was non-zero or timed out. |

Example readiness gate with bounded attempts and per-request deadlines:

```sh
ready=0
for _ in $(seq 1 100); do
  if curl -fsS --connect-timeout 1 --max-time 2 \
      http://127.0.0.1:3000/readyz >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.1
done
[ "$ready" -eq 1 ] || { echo "RBee did not become ready" >&2; exit 1; }
```

Example optional metrics scrape (token supplied on stdin, bounded timeouts, no
token in process arguments):

```sh
printf 'header = "Authorization: Bearer %s"\n' "$RBEE_METRICS_TOKEN" |
  curl -fsS --connect-timeout 2 --max-time 5 \
    --proto '=http,https' --config - \
    http://127.0.0.1:3000/metrics
```

For TLS or mTLS, verify against the deployment CA and hostname, present the
mapped client certificate for mTLS, and never use `--insecure`/`-k`:

```sh
printf 'header = "Authorization: Bearer %s"\n' "$RBEE_METRICS_TOKEN" |
  curl -fsS --connect-timeout 2 --max-time 5 \
    --proto '=https' --tlsv1.2 --cacert /etc/rbee/tls/ca.crt \
    --cert /run/rbee/client.crt --key /run/rbee/client.key \
    --config - https://rbee.example:3000/metrics
```

## State and action matrix

| Executor state | Signals | Required supervisor action |
|---|---|---|
| `starting` | Process usually not listening yet: configuration, credentials, TLS, listener setup and the serial startup display probe occur before HTTP is opened, so probes receive connection refusal during early startup. The internal `starting` state exists before `ready`, but it is normally not scrapable over the network. If startup fails, the process exits non-zero before a listener exists. | Poll `/readyz` with the bounded startup loop above and treat connection refusal as expected only while the process is alive and starting. Do not submit commands or lease requests. If the process exits non-zero or the bounded timeout expires, inspect structured startup/fault logs and fix configuration/credentials/TLS/display readiness before restarting. Connection refusal here is distinct from a reachable `faulted` process. |
| `ready` | `/healthz` 200; `/readyz` 200; state gauge `ready` 1; optional metrics show queue/lease/outcome-registry/probe gauges and counters. Saturation is a request-level distinction: `/readyz` remains 200 while native/control/scrape handler slots or the client queue are full; excess requests receive 429 or 503 with `Retry-After` and fixed `rbee_admission_denials_total`/`rbee_http_requests_total` accounting. | Normal operation. Scrape metrics with the dedicated `metrics.read` principal; watch executor fault/state, queue depth and waiting breakdown, handler slots in use/capacity, admission denials, lease ownership, outcome-registry records/capacity, and startup/periodic probe known flags, ages, outcomes and skips. Use probe metrics and `/readyz` together: saturation does not mean unready, and probe metrics are not proof that an application acted on input. Release leases cleanly at safe boundaries. |
| `draining` | SIGTERM/SIGINT has begun graceful shutdown: `/readyz` 503 and state gauge `draining` 1 while existing connections/handlers drain; log transition `to=draining reason=shutdown_requested`; new command admission is rejected. The listener stops accepting new connections and new management scrapes may receive connection refusal even though existing handlers still finish. | Stop sending new commands, leases, geometry/focus reads and commands. Wait for graceful process exit within `execution.shutdown_timeout` plus `execution.cleanup_timeout`. Exit 0 means drain and cleanup were confirmed; non-zero or timeout means reset the isolated display/VDI before starting a new process. Do not interpret draining connection refusal as startup or fault. |
| `faulted` | Reachable listener: `/healthz` 200; `/readyz` 503; state gauge `faulted` 1; `rbee_executor_faulted` 1; `rbee_executor_faults_total{reason=...}` increased; error-level log transition `to=faulted` emitted once; new work and lease acquisition rejected; optional `/metrics` remains reachable. | Treat the desktop as fenced. Stop automation and do not automatically retry ambiguous commands. If needed, reconcile already-known request IDs through `GET /v2/requests/{id}`; a missing outcome is not proof of no side effect. Terminate the RBee process, reset the isolated X server/VDI (restart the display or recreate the VDI session and its Xauthority), start a fresh RBee process and wait for `/readyz`. Never attempt to reuse a lease, request-ID guarantee or focus token across the reset/restart. |

## Fault reasons and what they mean

The fixed `reason` values in the error-level transition log and
`rbee_executor_faults_total` are:

| Reason | Trigger | Recovery |
|---|---|---|
| `startup_probe_failure` | Startup display/XTEST probe failed or a pre-ready probe failed. | Fix display/XAUTHORITY/XTEST environment; startup already fails closed. |
| `display_unavailable` | Input, geometry or focus observation reported the display unavailable. | Reset display/VDI, restart process. |
| `native_uncertain` | Native input result was explicitly uncertain. | Treat input effect as unknown; reset/restart; do not retry blindly. |
| `execution_timeout` | Active command/job was fenced at its absolute deadline. | Input may have occurred; reset/restart; reconcile only safely. |
| `cancellation_fence` | Active native call did not return within the cancellation grace after cancel. | Quiescence is unconfirmed; terminate/reset display. |
| `cleanup_failure` | Cleanup job failed or returned late after its deadline. | Release cannot be confirmed; reset/restart; no lease handover. |
| `release_unconfirmed` | The bounded release observer could not confirm quiescence/cleanup. | Reset/restart; the lease remains failed in the old process. |
| `maintenance_probe_failure` | Periodic idle display probe returned a genuine error. | Treat the idle desktop as unavailable; reset/restart before resuming. |
| `maintenance_probe_timeout` | Periodic idle probe timed out or a non-cooperative call was fenced. | Treat the desktop as unavailable/fenced; reset/restart. |
| `other` | Defensive fallback for an unclassified fault path. | Inspect logs/context and reset/restart. |

Cooperative cancellation of an in-flight idle probe during shutdown or lease
release is **not** a fault: it does not produce a fault log/counter, does not
update geometry or probe age, and does not prevent clean cleanup and handover.

## Periodic idle probe operations

- Startup always runs the serial display/XTEST/root-geometry probe before
  readiness. `desktop.probe_interval: "0s"` disables only the periodic idle
  probe; it never skips startup probing.
- Default `desktop.probe_interval` is `15s`; legal non-zero range is `1s..10m`.
- Each tick runs on the same single serial worker and only when the executor is
  `ready`, idle and has no queued/active work, no release/cleanup reservation,
  and either no lease or a valid unexpired `leased` state. Busy, releasing,
  cleanup, draining, faulted, starting and invalid-lease ticks are skipped
  without calling the backend or logging.
- The only backend call is `Info`. It does not mutate lease state, focus state
  or tokens, input state or request outcomes. Geometry and probe age update only
  while the observation is still current.
- There is no probe accumulation: at most one maintenance job can be pending or
  active, and a tick never calls the backend directly.
- A genuine failure, timeout or non-cooperative call uses the existing fault and
  fence machinery. A cooperative stop cancellation during shutdown/release is
  classified as cancelled without faulting a healthy desktop.
- `rbee_desktop_observation_known{source}` reports whether a confirmed timestamp
  exists for `startup` and `periodic`. `rbee_desktop_startup_probe_age_seconds`
  tracks the mandatory startup observation; `rbee_desktop_probe_age_seconds`
  (and `rbee_desktop_probe_last_success_timestamp_seconds`) track the periodic
  idle probe only. A periodic age of 0 with known=0 means no successful periodic
  probe yet (or periodic probing disabled), not a fresh observation. Probe age
  can grow while the executor is busy, releasing or cleaning; check
  `rbee_desktop_probe_outcomes_total`, `rbee_desktop_probe_duration_seconds`,
  `rbee_maintenance_probe_skips_total` and state rather than assuming every
  interval ticks on a busy service.
- Startup and periodic probe outcomes/durations are committed once at the
  authoritative terminal point. An invalid nil-error display observation faults
  once without updating cached geometry or probe age; a cancelled, shutdown,
  lease-invalid or late-returned observation never revives the cache.

## Supervisor startup procedure

1. Validate configuration, credentials and TLS material on a restricted local
   path. Keep the management listener loopback-only; remote access remains
   refused by the shipped CLI.
2. Start the isolated X server/VDI first and ensure its display and Xauthority
   remain available for the RBee process lifetime.
3. Start RBee with the explicit configuration, `DISPLAY` and `XAUTHORITY`.
4. Poll `/readyz` with a bounded timeout. If the process exits non-zero before
   ready, inspect the structured startup error and do not assume a retry will
   fix an invalid display/configuration.
5. Acquire a fresh lease from the management client, verify `/v2/capabilities`
   and geometry, and only then resume automation.
6. If metrics are enabled, configure the scraper with a dedicated principal
   holding `metrics.read` and the configured desktop grant. Scrape rate limits
   are small and separate from command work; do not retry `429` in a tight loop.

## Planned shutdown

1. Stop submitting new work and release active leases through the authenticated
   management client at a safe boundary.
2. Send `SIGTERM` once. Readiness clears, queued work is cancelled, new and idle
   sockets close and the listener stops accepting. Active work drains within the
   shutdown budget before serial cleanup runs.
3. Wait for process exit with a bound exceeding the configured shutdown and
   cleanup budgets.
4. Exit 0: the old process confirmed drain and cleanup and a new process may be
   started against the same still-healthy display. Exit non-zero or timed-out:
   treat the display as fenced, reset the isolated X server/VDI before starting
   a replacement, and never reuse old process-local leases, outcomes or focus
   tokens as evidence of state in the new instance.

## Monitoring and alert guidance

Use these metrics and logs without treating them as audit or proof of delivery:

- `/readyz` 503 while `/healthz` is 200 means draining or fenced; check state,
  logs and exit status. During pre-listener startup both are unreachable, and
  during draining new connections may be refused; distinguish those from a
  reachable faulted process.
- Native/control/scrape saturation does not make `/readyz` fail: watch
  `rbee_handler_slots_in_use`, `rbee_handler_slots_capacity`,
  `rbee_admission_denials_total`, `rbee_http_requests_total` and
  `rbee_executor_queue_depth`/`rbee_executor_waiting_jobs`. Rate denial is 429;
  full slots/queue or shutdown/fault admission is 503 (often with
  `Retry-After`).
- `rbee_executor_faulted` transitions to 1 and the error-level state transition
  log appears once. Alert on either and follow the `faulted` action row.
- `rbee_executor_faults_total{reason}` identifies the fixed fault class.
- `rbee_executor_queue_depth` / `rbee_executor_queue_capacity`,
  `rbee_executor_waiting_jobs`, `rbee_executor_active_job` and latency
  histograms indicate saturation/backpressure; they do not prove application
  receipt.
- `rbee_lease_active`, `rbee_lease_ownership_state`, `rbee_lease_transitions_total`
  and `rbee_lease_operations_total` track exclusive lease lifecycle;
  `rbee_cleanup_outcomes_total` distinguishes confirmed, unconfirmed and late
  cleanup results by startup/shutdown versus lease cleanup. Recovery still
  requires clean release or display reset.
- `rbee_maintenance_probes_total`,
  `rbee_desktop_probe_outcomes_total{source="..."}` and the startup/periodic
  probe age series with `rbee_desktop_observation_known{source="..."}` track
  display observations; `rbee_maintenance_probe_skips_total` explains skipped
  periodic ticks.
- `rbee_request_replays_total` (with
  `rbee_request_replay_terminal_total`/`rbee_request_replay_coalescing_total`),
  `rbee_request_conflicts_total`, `rbee_executor_terminal_correlations_total`
  and `rbee_executor_completed_logical_commands_total` summarize deduplication
  and committed outcomes; use request outcomes and logs for individual cases.
- Process restart resets all metric counters, gauges, leases, outcomes and focus
  tokens. Size scrape intervals to the small fixed scrape budgets.

## Recovery checklist after a fault or failed shutdown

1. Stop client automation and record the fault reason, exit status and any
   in-progress request identifiers.
2. Do not assume an absent or failed outcome means no side effect occurred; do
   not automatically retry ambiguous input.
3. Terminate the RBee process if it has not exited. Do not attempt to send a
   command, lease release or focus guard to a faulted executor to "clear" it;
   there is no automatic unfencing and a stuck CGO call can terminate the
   process.
4. Reset the isolated display/VDI: restart the X server or recreate the VDI
   session, including its Xauthority/socket state, before reuse. Bare Xvfb resets
   when its last client disconnects; production supervisors should keep the
   owned display lifecycle deterministic as documented in [operations.md](operations.md).
5. Start a fresh RBee process with the same validated configuration, wait for
   `/readyz`, verify capabilities/geometry and acquire a fresh lease. Old
   instance IDs, lease IDs, request outcomes and focus tokens are invalid.
6. Reconcile external state separately before resuming automation; metrics are
   aggregates and cannot prove whether a target application acted on input.
