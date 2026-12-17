# RBee metrics

RBee can expose one optional Prometheus text exposition endpoint on its
management listener. Metrics are disabled by default; enable them explicitly
with `observability.enable_metrics=true` or
`RBEE_OBSERVABILITY_ENABLE_METRICS=true`.

Metrics are bounded process-local aggregates for operations. They are not an
audit log and not proof that a focused application received or acted on input.
Use the structured logs, request outcomes and lease records for security and
reconciliation decisions.

## Endpoint contract

| Property | Value |
|---|---|
| Method and path | `GET /metrics` on the existing management listener |
| Registration | only when `observability.enable_metrics=true`; otherwise 404 |
| Authentication | the active `local_token`, `tls_token` or `mtls` profile |
| Authorization | explicit `metrics.read` scope and the configured desktop grant |
| Lease | not required and never acquired or modified |
| Query string or request body | rejected with `400 invalid_request` |
| Other methods | `405 method_not_allowed` with `Allow: GET` |
| Success content type | `text/plain; version=0.0.4; charset=utf-8` |
| Payload bound | fixed schema of **51 families, 1,220 series and 1,322 lines**; typical payload is about 97 KiB; the worst-case in-schema finite payload width is **120,339 bytes**; rendering refuses anything over 256 KiB (262,144 bytes) |
| Native calls | none; a scrape never calls the backend, charges native work or creates a request outcome record |
| Readiness | available while the executor is ready, faulted or draining |

The endpoint shares the raw TCP connection cap and pre-authentication admission
stage with the rest of the management surface. It has a separate small
handler-concurrency budget of 2 scrapes and separate fixed rate budgets:

- per principal: 2 scrapes/s, burst 2;
- global: 5 scrapes/s, burst 5.

A scrape never consumes the per-principal or global native-work budget used by
commands, geometry or focus reads. Control routes retain their own separate
budget. A rate-limit denial is `429 rate_limited`.

Unauthenticated scrapes receive `401 unauthorized` (with
`WWW-Authenticate: Bearer` on token profiles); a missing `metrics.read` scope
or desktop grant receives `403 forbidden`. Configure a dedicated scraping
principal with the `metrics.read` scope and the configured desktop grant rather
than adding the scope to interactive clients.

## Fixed schema

The collector lives in `internal/metrics`. Every executor owns its own
collector instance and every HTTP server owns a separate fixed-size
HTTP/admission/slot collector; there is no global singleton state. Metric
families, label names, label values and histogram buckets are fixed at compile
time and held in fixed-size arrays, not maps. No request payload, credential,
token, desktop ID, instance ID, lease ID, focus token, path, raw error, request
ID or other high-cardinality value is ever used as a metric label.

All samples are unprefixed by build or process metadata and use `rbee_`
families. The exporter emits every fixed series, including zero-valued ones,
so the schema and series count do not depend on traffic. HELP/TYPE headers,
label order, bucket bounds and sample ordering are deterministic. The HTTP
request counter grows to a fixed cross-product of finite route categories and
finite status classes (including zero-valued series); arbitrary paths and
unrecognised status codes collapse to `unknown` and `other`.

### Runtime gauges

| Metric | Description |
|---|---|
| `rbee_executor_state{state="starting\|ready\|draining\|faulted"}` | Current lifecycle state; exactly one series is 1 |
| `rbee_executor_ready` | 1 when the executor is ready to admit work, otherwise 0 |
| `rbee_executor_faulted` | 1 when the executor is faulted, otherwise 0 |
| `rbee_executor_queue_depth` | Waiting jobs currently in the bounded queue, including reserved cleanup/maintenance jobs |
| `rbee_executor_queue_capacity` | Configured client waiting queue capacity |
| `rbee_executor_queue_peak_depth` | Peak waiting depth observed by this process |
| `rbee_executor_waiting_jobs{kind="..."}` | Waiting jobs by exact fixed kind (`startup_probe`, `command_single`, `command_batch`, `geometry`, `focus`, `cleanup`, `maintenance_probe`); reserved cleanup/maintenance are distinct from client queue capacity |
| `rbee_executor_active_job` | 1 when the serial worker owns an active job |
| `rbee_outcome_registry_records` | Currently retained request outcome records, copied without purging or scanning |
| `rbee_outcome_registry_capacity` | Configured request outcome registry record capacity |
| `rbee_lease_active` | 1 when an active exclusive lease record exists |
| `rbee_lease_ownership_state{state="none\|leased\|releasing\|failed"}` | Current active lease ownership state; exactly one series is 1 |
| `rbee_desktop_geometry_loaded` | 1 when current display geometry is cached |
| `rbee_desktop_probe_interval_seconds` | Configured periodic idle probe interval; 0 when disabled |
| `rbee_desktop_probe_last_success_timestamp_seconds` | Unix timestamp of the last successful periodic idle probe, or 0 |
| `rbee_desktop_probe_age_seconds` | Age of the last successful periodic idle probe, or 0 when none; check `rbee_desktop_observation_known{source="periodic"}` to distinguish "no successful probe yet" from a real age near zero |
| `rbee_desktop_startup_probe_last_success_timestamp_seconds` | Unix timestamp of the last successful startup display probe, or 0 |
| `rbee_desktop_startup_probe_age_seconds` | Age of the last successful startup display probe, or 0 when none |
| `rbee_desktop_observation_known{source="startup\|periodic"}` | 1 when a confirmed timestamp is known for that observation source, otherwise 0 |
| `rbee_tcp_connections_active` | Accepted TCP connections currently holding a bounded listener slot |
| `rbee_tcp_connections_capacity` | Configured `server.max_connections` |
| `rbee_tcp_connections_accepted_total` | TCP connections accepted by the bounded listener |
| `rbee_tcp_connections_rejected_total` | Accept attempts rejected while the bounded listener was closing |
| `rbee_handler_slots_in_use{scope="native\|control\|metrics"}` | Currently acquired HTTP handler slots by fixed scope |
| `rbee_handler_slots_capacity{scope="native\|control\|metrics"}` | Configured HTTP handler slot capacity by fixed scope |

Startup and periodic observations are intentionally separate. Startup probing is
mandatory before readiness; periodic probing can be disabled with
`desktop.probe_interval: "0s"`, skipped while busy, or not yet run. The periodic
timestamp/age series retain the original D05 names and semantics for
compatibility; use the known flags and the startup series to avoid treating
"not yet observed" as a fresh or stale periodic observation.

### Counters

| Metric | Labels and fixed values |
|---|---|
| `rbee_executor_jobs_admitted_total` | `kind`: `startup_probe`, `command_single`, `command_batch`, `geometry`, `focus`, `cleanup`, `maintenance_probe` |
| `rbee_executor_work_units_admitted_total` | `kind`: `command_single`, `command_batch`, `geometry`, `focus` |
| `rbee_executor_jobs_terminal_total` | `kind` as above; `status`: `completed`, `failed`, `timeout`, `cancelled`, `unavailable` |
| `rbee_executor_terminal_correlations_total` | `kind` as above; `status` as above; `effect`: `not_started`, `dispatched`, `partial`, `unknown`; command single/batch use the actual request kind (an HTTP one-command batch is `command_batch`) |
| `rbee_executor_job_effects_total` | `effect`: `not_started`, `dispatched`, `partial`, `unknown` |
| `rbee_executor_completed_logical_commands_total` | `kind`: `command_single`, `command_batch`; sums the committed logical `completed` prefix for input jobs only (wheel detents and uncommitted steps are not counted) |
| `rbee_lease_transitions_total` | `state`: `leased`, `releasing`, `released`, `failed` |
| `rbee_lease_operations_total` | `operation`: `acquire_success`, `renew_success`, `expire`, `release_initiated`, `release_completed`, `release_failed`, `release_unconfirmed` |
| `rbee_cleanup_runs_total` | `result`: `completed`, `failed` |
| `rbee_cleanup_outcomes_total` | `kind`: `startup_shutdown`, `lease`; `outcome`: `confirmed_success`, `confirmed_failure`, `unconfirmed`, `late_return` |
| `rbee_maintenance_probes_total` | `result`: `success`, `failure`, `timeout`, `cancelled` (started periodic probes only) |
| `rbee_maintenance_probe_skips_total` | `reason`: `busy`, `releasing`, `cleanup`, `draining`, `faulted`, `starting`, `lease_invalid` |
| `rbee_desktop_probe_outcomes_total` | `source`: `startup`, `periodic`; `result`: `success`, `failure`, `timeout`, `cancelled` |
| `rbee_executor_faults_total` | `reason`: `startup_probe_failure`, `display_unavailable`, `native_uncertain`, `execution_timeout`, `cancellation_fence`, `cleanup_failure`, `release_unconfirmed`, `maintenance_probe_failure`, `maintenance_probe_timeout`, `other` |
| `rbee_request_replays_total` | Deduplicated request admissions observed by this process (legacy total = terminal + coalescing) |
| `rbee_request_replay_terminal_total` | Deduplicated request admissions served from a terminal recorded outcome |
| `rbee_request_replay_coalescing_total` | In-flight duplicate requests coalesced onto an existing accepted job |
| `rbee_request_conflicts_total` | Conflicting request-ID reuse rejections observed by this process |
| `rbee_http_requests_total` | `route`: `health`, `ready`, `metrics`, `v1_commands`, `v1_batch`, `v2_commands`, `v2_batch`, `v2_geometry`, `v2_focus`, `v2_sessions`, `v2_capabilities`, `v2_request_outcome`, `unknown`; `status`: `200`, `201`, `202`, `400`, `401`, `403`, `404`, `405`, `409`, `413`, `415`, `429`, `431`, `500`, `503`, `504`, `other` |
| `rbee_admission_denials_total` | Fixed `stage`/`reason` pairs: `pre_auth`/`rate`; `auth`/`duplicate_authorization`, `unauthenticated`; `authz`/`forbidden`; `request`/`method`, `media_type`, `body_too_large`, `invalid_request`, `invalid_action`, `geometry_generation_required`, `invalid_request_id`, `not_found`, `unsupported`, `cancelled_before_admission`, `request_id_conflict`; `lease`/`conflict`, `expired`, `required`, `not_found`; `concurrency`/`native`, `control`, `metrics`; `rate`/`native_principal`, `native_global`, `control`, `metrics`; `queue`/`full`; `outcome_registry`/`capacity`; `state`/`shutdown_or_fault`; `other`/`other` |

`rbee_executor_jobs_admitted_total`, `rbee_executor_jobs_terminal_total` and
`rbee_executor_job_duration_seconds` retain the historical command-count-based
`command_single`/`command_batch` accounting for compatibility. The new
`rbee_executor_terminal_correlations_total`, `rbee_executor_completed_logical_commands_total`,
`rbee_executor_waiting_jobs` and latency histograms classify command jobs by
their actual request kind (HTTP single/batch, including a one-command batch),
falling back to command count only for direct executor submissions without a
request kind.

### Histograms

Histogram buckets are fixed and cumulative, ending at `+Inf`, with
non-negative finite sums.

The original legacy histogram
`rbee_executor_job_duration_seconds{kind="..."}` retains its established 12
bucket bounds for compatibility:

```text
0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, +Inf
```

The following new histograms use the extended 13-bound set with an additional
`30` second bucket:

```text
0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, +Inf
```

| Metric | Labels and meaning |
|---|---|
| `rbee_executor_job_duration_seconds` | `kind` (7 kinds); legacy started-job duration observed at terminal commit |
| `rbee_executor_job_queue_wait_seconds` | `kind`; admission-to-start wait for started jobs, including cleanup/maintenance/startup probe jobs |
| `rbee_executor_job_admission_to_terminal_seconds` | `kind`; admission-to-authoritative-terminal latency for any admitted job, including queued cancellation before start |
| `rbee_executor_job_worker_duration_seconds` | `kind`; actual start-to-native-worker-return duration observed once for started jobs, including a worker that returns after a timeout fence committed the terminal outcome |
| `rbee_desktop_probe_duration_seconds` | `source` (`startup`, `periodic`); started observation duration committed with the observation outcome |
| `rbee_http_request_duration_seconds` | `route` (13 route categories); HTTP handling duration from middleware entry to attempted response completion |

The legacy job-duration histogram observes started jobs only. A queued job
cancelled before the worker began contributes to admitted/terminal/effect
counters but not to its count or buckets. A fenced job observes its legacy
duration to the terminal fence once; the separate worker-duration histogram
observes the actual worker return once when it later occurs. A late native
return cannot add a second terminal observation or alter committed status.

HTTP duration and HTTP request count use finite route categories and are
recorded by middleware wrapping the whole server handler, including pre-auth,
authentication, concurrency, validation and not-found paths. The counter's
`status` is the HTTP result status RBee attempted to return, not execution
success, outcome status or client delivery/acknowledgement. A scrape does not
include its own HTTP request observation in its own rendered body because the
middleware records it after the handler returns; it appears in later scrapes.

### Saturation policy

All counters and histogram observation counts use saturating unsigned 64-bit
arithmetic with ceiling `18446744073709551615`; they never wrap. Histogram
buckets remain cumulative and monotonic and the `+Inf` bucket equals the
observation count. Histogram sums are non-negative and saturate to the finite
ceiling `1e300` rather than becoming `+Inf` or `NaN`. Non-finite values are
never rendered. The maximum fixed-schema payload width under these saturation
ceilings and the fixed labels is 120,339 bytes (1,220 series, 1,322 lines),
well below the 256 KiB guard.

## Accounting semantics

Accounting happens at authoritative executor or HTTP admission points, not at
speculative or retry sites:

- jobs are admitted once when accepted for enqueue, after deduplication, lease,
  queue and capacity checks and in the same critical section as any atomic work
  charge; replays, coalesced duplicates and rejected submissions do not consume
  work budget or increment admitted counters;
- terminal status, effect, duration and exact-kind correlation are committed
  once in the single `commitJobLocked` linearisation point; queued
  cancellation, queue draining, fault fencing and a late worker return cannot
  double-count; the completed logical-prefix counter uses the same committed
  outcome;
- queue wait is observed at start; admission-to-terminal is observed at the
  first authoritative commit; worker duration is observed once at actual worker
  return, even if a fence already committed a terminal timeout;
- native work units are recorded only after the atomic charge accepts a job;
  scroll detents and focus-guard units follow the existing weighted cost rules;
- the outcome registry gauges copy the current retained record count without
  purging, scanning or mutating records; retention cleanup happens only at its
  existing admission/lookup points;
- lease transitions are counted on the lock-protected state mutation; lease
  operations are counted once at their authoritative lifecycle transition:
  `release_initiated` for explicit release, shutdown release or expiry,
  `release_completed` only for confirmed cleanup success, `release_failed` for
  confirmed cleanup failure, and `release_unconfirmed` when cleanup/quiescence
  cannot be confirmed;
- cleanup outcomes distinguish `startup_shutdown` from lease-bound cleanup and
  count `confirmed_success`/`confirmed_failure` only from a physical result
  accepted within its deadline, `unconfirmed` when the deadline or release
  observer cannot confirm cleanup, and `late_return` once if a previously
  unconfirmed physical cleanup returns later; a late return never converts the
  outcome to confirmed success or enables lease handover;
- fault transitions increment once for the actual non-faulted-to-faulted
  transition; repeated fault calls while already faulted do not add another
  count;
- periodic idle probes have their own `maintenance_probe` job kind, result
  counters and skip counters, separate from client work, and never consume work
  units; started startup and periodic observations also record their fixed
  `source` outcome and duration once at authoritative commit;
- validated maintenance `Info` observations are staged in the job outcome and
  applied to cached geometry/age only at the first authoritative commit, after
  current-state, stop/cancellation, context deadline and lease checks. Invalid
  nil-error observations fault once with a bounded fixed reason, never update
  geometry or probe age, and a fenced or cancelled late return cannot revive;
- HTTP request counts/durations are recorded once by the outer middleware after
  the handler returns (panic paths record the 500 attempted status once);
- handler-slot in-use gauges increment on actual slot acquisition and decrement
  exactly once on release; a shed request records a concurrency denial but
  never acquires or releases a slot;
- admission denials are recorded once at the first decisive rejection stage
  and reason; post-admission execution failures and terminal outcomes are
  counted by executor outcome metrics, not as rejection denials;
- lifecycle transition logs are captured into a bounded channel under the
  executor lock and written by a single consumer goroutine only after the lock
  is released. A stalled structured-log handler cannot block executor
  transitions, admission, native work or shutdown/wait; overflow drops only
  diagnostic log events from the fixed buffer, never state/fault accounting.
  Wait flushes healthy logs with a bounded grace and never blocks on a stalled
  sink;
- the metrics snapshot copies executor/HTTP/TCP source state under their own
  locks and releases all locks before response bytes are rendered or written to
  the client. Separate executor and HTTP snapshots can show slight
  cross-subsystem skew during concurrent traffic, but no nested lock order is
  introduced and no lock is held during response I/O.

A restart resets all metric counters and gauges because metrics, like leases and
outcomes, are process-local.

## Scrape example

Keep bearer tokens out of process argument lists. Feed the header through
curl's stdin configuration and bound connect/transfer time:

```sh
printf 'header = "Authorization: Bearer %s"\n' "$RBEE_METRICS_TOKEN" |
  curl -fsS --connect-timeout 2 --max-time 5 \
    --proto '=http,https' --config - \
    http://127.0.0.1:3000/metrics
```

For `tls_token` or `mtls`, verify the server against the deployment CA and
hostname, never disable verification, and present the mapped client certificate
for `mtls`:

```sh
printf 'header = "Authorization: Bearer %s"\n' "$RBEE_METRICS_TOKEN" |
  curl -fsS --connect-timeout 2 --max-time 5 \
    --proto '=https' --tlsv1.2 --cacert /etc/rbee/tls/ca.crt \
    --cert /run/rbee/client.crt --key /run/rbee/client.key \
    --config - https://rbee.example:3000/metrics
```

Do not use `--insecure`/`-k`, and do not place token literals or `Authorization`
header values directly in shell command arguments. A minimal sample from the
exposition looks like:

```text
# HELP rbee_executor_ready Whether the executor is ready to admit client work (1 or 0).
# TYPE rbee_executor_ready gauge
rbee_executor_ready 1
# HELP rbee_executor_faulted Whether the executor is faulted and requires supervised reset (1 or 0).
# TYPE rbee_executor_faulted gauge
rbee_executor_faulted 0
```

The exact families, labels and histogram buckets are described above and
checked by the test suite. Metrics are aggregates for monitoring and supervised
fault detection; retain structured logs and the supervisor runbook in
[supervisor-runbook.md](supervisor-runbook.md) for recovery decisions.
