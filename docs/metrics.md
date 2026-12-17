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
| Payload bound | fixed schema; typical payload is about 17 KiB with 259 lines and 203 metric series; a defensive guard rejects anything over 256 KiB |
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

The collector lives in `internal/metrics`. Every executor owns its own collector
instance; there is no global singleton state. Metric families, label names,
label values and histogram buckets are fixed at compile time and held in
fixed-size arrays, not maps. No request payload, credential, token, desktop ID,
instance ID, lease ID, focus token, path, raw error or other high-cardinality
value is ever used as a metric label.

All samples are unprefixed by build or process metadata and use `rbee_`
families. The exporter emits every fixed series, including zero-valued ones,
so the schema and series count do not depend on traffic.

### Runtime gauges

| Metric | Description |
|---|---|
| `rbee_executor_state{state="starting\|ready\|draining\|faulted"}` | Current lifecycle state; exactly one series is 1 |
| `rbee_executor_ready` | 1 when the executor is ready to admit work, otherwise 0 |
| `rbee_executor_faulted` | 1 when the executor is faulted, otherwise 0 |
| `rbee_executor_queue_depth` | Waiting jobs currently in the bounded queue |
| `rbee_executor_queue_capacity` | Configured waiting queue capacity |
| `rbee_executor_queue_peak_depth` | Peak waiting depth observed by this process |
| `rbee_executor_active_job` | 1 when the serial worker owns an active job |
| `rbee_lease_active` | 1 when an active exclusive lease record exists |
| `rbee_desktop_geometry_loaded` | 1 when current display geometry is cached |
| `rbee_desktop_probe_interval_seconds` | Configured periodic idle probe interval; 0 when disabled |
| `rbee_desktop_probe_last_success_timestamp_seconds` | Unix timestamp of the last successful periodic idle probe, or 0 |
| `rbee_desktop_probe_age_seconds` | Age of the last successful periodic idle probe, or 0 when none |
| `rbee_tcp_connections_active` | Accepted TCP connections currently holding a bounded listener slot |
| `rbee_tcp_connections_capacity` | Configured `server.max_connections` |
| `rbee_tcp_connections_accepted_total` | TCP connections accepted by the bounded listener |
| `rbee_tcp_connections_rejected_total` | Accept attempts rejected while the bounded listener was closing |

### Counters

| Metric | Labels and fixed values |
|---|---|
| `rbee_executor_jobs_admitted_total` | `kind`: `startup_probe`, `command_single`, `command_batch`, `geometry`, `focus`, `cleanup`, `maintenance_probe` |
| `rbee_executor_work_units_admitted_total` | `kind`: `command_single`, `command_batch`, `geometry`, `focus` |
| `rbee_executor_jobs_terminal_total` | `kind` as above; `status`: `completed`, `failed`, `timeout`, `cancelled`, `unavailable` |
| `rbee_executor_job_effects_total` | `effect`: `not_started`, `dispatched`, `partial`, `unknown` |
| `rbee_lease_transitions_total` | `state`: `leased`, `releasing`, `released`, `failed` |
| `rbee_cleanup_runs_total` | `result`: `completed`, `failed` |
| `rbee_maintenance_probes_total` | `result`: `success`, `failure`, `timeout`, `cancelled` |
| `rbee_maintenance_probe_skips_total` | `reason`: `busy`, `releasing`, `cleanup`, `draining`, `faulted`, `starting`, `lease_invalid` |
| `rbee_executor_faults_total` | `reason`: `startup_probe_failure`, `display_unavailable`, `native_uncertain`, `execution_timeout`, `cancellation_fence`, `cleanup_failure`, `release_unconfirmed`, `maintenance_probe_failure`, `maintenance_probe_timeout`, `other` |
| `rbee_request_replays_total` | Deduplicated request admissions observed by this process |
| `rbee_request_conflicts_total` | Conflicting request-ID reuse rejections observed by this process |

### Histogram

`rbee_executor_job_duration_seconds{kind="..."}` is a histogram with `kind`
values `startup_probe`, `command_single`, `command_batch`, `geometry`, `focus`,
`cleanup` and `maintenance_probe`. Buckets are fixed at:

```text
0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, +Inf
```

The histogram observes started jobs only. A queued job cancelled before the
worker began it contributes to admitted/terminal/effect counters but not to the
duration count or buckets. A fenced job observes its duration to the terminal
fence once; a late native return cannot add a second observation or alter its
committed status.

## Accounting semantics

Accounting happens at authoritative executor points, not at HTTP response
boundaries:

- jobs are admitted once when accepted for enqueue, after deduplication, lease,
  queue and capacity checks and in the same critical section as any atomic work
  charge; replays, coalesced duplicates and rejected submissions do not consume
  work budget or increment admitted counters;
- native work units are recorded only after the atomic charge accepts a job;
  scroll detents and focus-guard units follow the existing weighted cost rules;
- terminal status, effect and duration are committed once in the single
  `commitJobLocked` linearisation point; queued cancellation, queue draining,
  fault fencing and a late worker return cannot double-count;
- lease transitions are counted on the lock-protected state mutation;
- cleanup results are counted when the cleanup job reaches its authoritative
  terminal commit;
- fault transitions increment once for the actual non-faulted-to-faulted
  transition; repeated fault calls while already faulted do not add another
  count;
- periodic idle probes have their own `maintenance_probe` job kind, result
  counters and skip counters, separate from client work, and never consume work
  units;
- the metrics snapshot copies executor gauges and fixed collector arrays under
  their locks and releases all locks before the response bytes are rendered or
  written to the client.

A restart resets all metric counters and gauges because metrics, like leases and
outcomes, are process-local.

## Scrape example

```sh
curl -fsS \
  -H "Authorization: Bearer $RBEE_METRICS_TOKEN" \
  http://127.0.0.1:3000/metrics
```

On an mTLS deployment, present a verified client certificate mapped to a
principal with `metrics.read` and the configured desktop grant instead of a
bearer token. A minimal sample from the exposition looks like:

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
