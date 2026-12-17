// Copyright 2023 Paolo Fabio Zaino
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package metrics

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func renderTestSnapshot(t *testing.T, collector *Collector, runtime Runtime) string {
	t.Helper()
	payload, err := Render(Snapshot{
		Runtime:  runtime,
		Counters: collector.Snapshot(),
		TCP: TCPStats{
			Active:   1,
			Capacity: 128,
			Accepted: 3,
			Rejected: 1,
		},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if len(payload) > MaxPayloadBytes {
		t.Fatalf("payload size = %d, exceeds %d", len(payload), MaxPayloadBytes)
	}
	return string(payload)
}

func sampleValue(t *testing.T, payload, sample string) string {
	t.Helper()
	prefix := sample + " "
	for _, line := range strings.Split(payload, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	t.Fatalf("sample %q not found in payload:\n%s", sample, payload)
	return ""
}

func TestRenderFixedSchemaFamiliesAndHistogramSemantics(t *testing.T) {
	collector := NewCollector()
	collector.JobAdmitted(JobCommandSingle)
	collector.WorkUnitsAdmitted(WorkCommandSingle, 1)
	collector.JobTerminal(JobCommandSingle, JobStatusCompleted, JobEffectDispatched, 1500*time.Millisecond, true)
	collector.JobAdmitted(JobGeometry)
	collector.JobTerminal(JobGeometry, JobStatusCancelled, JobEffectNotStarted, 0, false)
	collector.LeaseTransition(LeaseStateLeased)
	collector.LeaseTransition(LeaseStateReleasing)
	collector.LeaseTransition(LeaseStateReleased)
	collector.MaintenanceSkipped(MaintenanceSkipBusy)
	collector.Fault(FaultDisplayUnavailable)
	collector.RequestReplayed()
	collector.RequestConflict()

	runtime := Runtime{
		State:            "ready",
		Ready:            true,
		QueueDepth:       2,
		QueueCapacity:    16,
		QueuePeak:        5,
		ActiveJob:        true,
		LeaseActive:      true,
		GeometryLoaded:   true,
		ProbeInterval:    15 * time.Second,
		LastProbeSuccess: time.Unix(100, 0),
		Now:              time.Unix(103, 0),
	}
	payload := renderTestSnapshot(t, collector, runtime)

	expectedFamilies := []string{
		"rbee_executor_state",
		"rbee_executor_ready",
		"rbee_executor_faulted",
		"rbee_executor_queue_depth",
		"rbee_executor_queue_capacity",
		"rbee_executor_queue_peak_depth",
		"rbee_executor_active_job",
		"rbee_lease_active",
		"rbee_desktop_geometry_loaded",
		"rbee_desktop_probe_interval_seconds",
		"rbee_desktop_probe_last_success_timestamp_seconds",
		"rbee_desktop_probe_age_seconds",
		"rbee_tcp_connections_active",
		"rbee_tcp_connections_capacity",
		"rbee_tcp_connections_accepted_total",
		"rbee_tcp_connections_rejected_total",
		"rbee_executor_jobs_admitted_total",
		"rbee_executor_work_units_admitted_total",
		"rbee_executor_jobs_terminal_total",
		"rbee_executor_job_effects_total",
		"rbee_executor_job_duration_seconds",
		"rbee_lease_transitions_total",
		"rbee_cleanup_runs_total",
		"rbee_maintenance_probes_total",
		"rbee_maintenance_probe_skips_total",
		"rbee_executor_faults_total",
		"rbee_request_replays_total",
		"rbee_request_conflicts_total",
		"rbee_request_replay_terminal_total",
		"rbee_request_replay_coalescing_total",
		"rbee_executor_completed_logical_commands_total",
		"rbee_executor_terminal_correlations_total",
		"rbee_executor_waiting_jobs",
		"rbee_outcome_registry_records",
		"rbee_outcome_registry_capacity",
		"rbee_executor_job_queue_wait_seconds",
		"rbee_executor_job_admission_to_terminal_seconds",
		"rbee_executor_job_worker_duration_seconds",
		"rbee_lease_ownership_state",
		"rbee_lease_operations_total",
		"rbee_cleanup_outcomes_total",
		"rbee_desktop_observation_known",
		"rbee_desktop_startup_probe_last_success_timestamp_seconds",
		"rbee_desktop_startup_probe_age_seconds",
		"rbee_desktop_probe_outcomes_total",
		"rbee_desktop_probe_duration_seconds",
		"rbee_http_requests_total",
		"rbee_http_request_duration_seconds",
		"rbee_admission_denials_total",
		"rbee_handler_slots_in_use",
		"rbee_handler_slots_capacity",
	}
	for _, family := range expectedFamilies {
		if !strings.Contains(payload, "# HELP "+family+" ") || !strings.Contains(payload, "# TYPE "+family+" ") {
			t.Fatalf("payload missing HELP/TYPE for %q", family)
		}
	}
	if len(payload) > MaxPayloadBytes {
		t.Fatalf("fixed-schema payload exceeds %d bytes: %d", MaxPayloadBytes, len(payload))
	}
	if lines := strings.Count(payload, "\n"); lines != 1322 {
		t.Fatalf("fixed-schema payload has %d lines, want exact fixed schema of 1322 lines", lines)
	}
	series := 0
	for _, line := range strings.Split(strings.TrimSuffix(payload, "\n"), "\n") {
		if !strings.HasPrefix(line, "# ") {
			series++
		}
	}
	if series != 1220 {
		t.Fatalf("fixed-schema series = %d, want exact 1220 series", series)
	}

	if got := sampleValue(t, payload, `rbee_executor_state{state="ready"}`); got != "1" {
		t.Fatalf("ready state gauge = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_state{state="faulted"}`); got != "0" {
		t.Fatalf("faulted state gauge = %s", got)
	}
	if got := sampleValue(t, payload, "rbee_executor_queue_depth"); got != "2" {
		t.Fatalf("queue depth = %s", got)
	}
	if got := sampleValue(t, payload, "rbee_executor_queue_peak_depth"); got != "5" {
		t.Fatalf("queue peak = %s", got)
	}
	if got := sampleValue(t, payload, "rbee_tcp_connections_active"); got != "1" {
		t.Fatalf("tcp active = %s", got)
	}
	if got := sampleValue(t, payload, "rbee_desktop_probe_interval_seconds"); got != "15" {
		t.Fatalf("probe interval = %s", got)
	}
	if got := sampleValue(t, payload, "rbee_desktop_probe_last_success_timestamp_seconds"); got != "100" {
		t.Fatalf("last probe timestamp = %s", got)
	}
	if got := sampleValue(t, payload, "rbee_desktop_probe_age_seconds"); got != "3" {
		t.Fatalf("probe age = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_jobs_admitted_total{kind="command_single"}`); got != "1" {
		t.Fatalf("admitted single = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_work_units_admitted_total{kind="command_single"}`); got != "1" {
		t.Fatalf("work single = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`); got != "1" {
		t.Fatalf("terminal completed = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_job_effects_total{effect="dispatched"}`); got != "1" {
		t.Fatalf("effect dispatched = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_job_effects_total{effect="not_started"}`); got != "1" {
		t.Fatalf("effect not_started = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_job_duration_seconds_bucket{kind="command_single",le="1"}`); got != "0" {
		t.Fatalf("duration bucket le=1 = %s, want 0", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_job_duration_seconds_bucket{kind="command_single",le="2.5"}`); got != "1" {
		t.Fatalf("duration bucket le=2.5 = %s, want 1", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_job_duration_seconds_bucket{kind="command_single",le="+Inf"}`); got != "1" {
		t.Fatalf("duration bucket +Inf = %s, want 1", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_job_duration_seconds_count{kind="command_single"}`); got != "1" {
		t.Fatalf("duration count = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_job_duration_seconds_sum{kind="command_single"}`); got != "1.5" {
		t.Fatalf("duration sum = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_job_duration_seconds_count{kind="geometry"}`); got != "0" {
		t.Fatalf("unstarted geometry duration count = %s, want 0", got)
	}
	if got := sampleValue(t, payload, `rbee_lease_transitions_total{state="released"}`); got != "1" {
		t.Fatalf("lease released transitions = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_maintenance_probe_skips_total{reason="busy"}`); got != "1" {
		t.Fatalf("maintenance busy skips = %s", got)
	}
	if got := sampleValue(t, payload, `rbee_executor_faults_total{reason="display_unavailable"}`); got != "1" {
		t.Fatalf("faults display_unavailable = %s", got)
	}
	if got := sampleValue(t, payload, "rbee_request_replays_total"); got != "1" {
		t.Fatalf("request replays = %s", got)
	}
	if got := sampleValue(t, payload, "rbee_request_conflicts_total"); got != "1" {
		t.Fatalf("request conflicts = %s", got)
	}
}

func TestCollectorInstancesAreIndependentAndBoundsAreFixed(t *testing.T) {
	first := NewCollector()
	second := NewCollector()
	for i := 0; i < 1000; i++ {
		first.JobAdmitted(JobCommandSingle)
		first.JobTerminal(JobCommandSingle, JobStatusCompleted, JobEffectDispatched, time.Millisecond, true)
		first.WorkUnitsAdmitted(WorkCommandSingle, 1)
	}
	runtime := Runtime{State: "ready", Ready: true, QueueCapacity: 16, ProbeInterval: time.Second, Now: time.Unix(10, 0)}
	firstPayload := renderTestSnapshot(t, first, runtime)
	secondPayload := renderTestSnapshot(t, second, runtime)

	if got := sampleValue(t, firstPayload, `rbee_executor_jobs_admitted_total{kind="command_single"}`); got != "1000" {
		t.Fatalf("first admitted = %s", got)
	}
	if got := sampleValue(t, secondPayload, `rbee_executor_jobs_admitted_total{kind="command_single"}`); got != "0" {
		t.Fatalf("second admitted = %s, instances share state", got)
	}
	if strings.Count(firstPayload, "\n") != strings.Count(secondPayload, "\n") {
		t.Fatal("rendered line count changed with values, schema is not fixed")
	}
	if len(firstPayload) > MaxPayloadBytes || len(secondPayload) > MaxPayloadBytes {
		t.Fatal("rendered payload exceeds fixed-schema limit")
	}
	again := renderTestSnapshot(t, first, runtime)
	if !bytes.Equal([]byte(firstPayload), []byte(again)) {
		t.Fatal("Render is not deterministic for the same snapshot")
	}
}

func TestNilCollectorMethodsAreSafe(t *testing.T) {
	var collector *Collector
	collector.JobAdmitted(JobCommandSingle)
	collector.WorkUnitsAdmitted(WorkCommandSingle, 1)
	collector.JobTerminal(JobCommandSingle, JobStatusCompleted, JobEffectDispatched, time.Second, true)
	collector.LeaseTransition(LeaseStateLeased)
	collector.MaintenanceSkipped(MaintenanceSkipBusy)
	collector.Fault(FaultDisplayUnavailable)
	collector.RequestReplayed()
	collector.RequestConflict()
	var server *ServerCollector
	server.ObserveHTTPRequest(RouteHealth, HTTPStatus200, time.Second)
	server.AdmissionDenied(DenialPreAuthRate)
	server.SlotAcquired(SlotNative)
	server.SlotReleased(SlotNative)
	collector.JobTerminalCorrelation(JobCommandBatch, JobStatusCompleted, JobEffectDispatched)
	collector.JobCompletedLogical(JobCommandBatch, 1)
	collector.JobQueueWait(JobCommandBatch, time.Second)
	collector.JobAdmissionToTerminal(JobCommandBatch, time.Second)
	collector.JobWorkerDuration(JobCommandBatch, time.Second)
	collector.LeaseOperation(LeaseOpAcquireSuccess)
	collector.CleanupOutcome(CleanupKindLease, CleanupOutcomeConfirmedSuccess)
	collector.ProbeOutcome(ProbeSourceStartup, MaintenanceResultSuccess)
	collector.ProbeDuration(ProbeSourceStartup, time.Second)
	collector.RequestReplayTerminal()
	collector.RequestReplayCoalescing()
	if snapshot := collector.Snapshot(); snapshot != (Counters{}) {
		t.Fatalf("nil collector snapshot = %#v, want zero", snapshot)
	}
	if snapshot := server.Snapshot(); snapshot != (ServerCounters{}) {
		t.Fatalf("nil server snapshot = %#v, want zero", snapshot)
	}
	payload, err := Render(Snapshot{Counters: collector.Snapshot()})
	if err != nil || len(payload) == 0 {
		t.Fatalf("Render zero snapshot = %d bytes, %v", len(payload), err)
	}
}

func TestRenderBoundedLabelsAndZeroValues(t *testing.T) {
	collector := NewCollector()
	payload := renderTestSnapshot(t, collector, Runtime{State: "draining", ProbeInterval: 0, Now: time.Unix(1, 0)})
	if got := sampleValue(t, payload, `rbee_executor_state{state="draining"}`); got != "1" {
		t.Fatalf("draining gauge = %s", got)
	}
	if got := sampleValue(t, payload, "rbee_desktop_probe_age_seconds"); got != "0" {
		t.Fatalf("probe age without success = %s, want 0", got)
	}
	if got := sampleValue(t, payload, "rbee_desktop_probe_last_success_timestamp_seconds"); got != "0" {
		t.Fatalf("probe timestamp without success = %s, want 0", got)
	}
	// Fixed label values are the only labels emitted; arbitrary runtime state
	// or other input strings are never placed into labels.
	if strings.Contains(payload, "secret") || strings.Contains(payload, "desktop-id") {
		t.Fatal("payload contains dynamic or sensitive text")
	}
	// Every sample line has a numeric value and uses one of the fixed families.
	for _, line := range strings.Split(strings.TrimSpace(payload), "\n") {
		if line == "" || strings.HasPrefix(line, "# ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			t.Fatalf("malformed sample line %q", line)
		}
		if !strings.HasPrefix(fields[0], "rbee_") {
			t.Fatalf("unexpected metric family in %q", line)
		}
	}
}

func TestExpandedMetricsFamiliesAndAccountingValues(t *testing.T) {
	collector := NewCollector()
	collector.RequestReplayTerminal()
	collector.RequestReplayCoalescing()
	collector.JobCompletedLogical(JobCommandSingle, 2)
	collector.JobCompletedLogical(JobCommandBatch, 3)
	collector.JobTerminalCorrelation(JobCommandBatch, JobStatusFailed, JobEffectPartial)
	collector.JobQueueWait(JobCommandBatch, 1500*time.Millisecond)
	collector.JobAdmissionToTerminal(JobCommandBatch, 2*time.Second)
	collector.JobWorkerDuration(JobCommandBatch, 500*time.Millisecond)
	collector.LeaseOperation(LeaseOpAcquireSuccess)
	collector.LeaseOperation(LeaseOpRenewSuccess)
	collector.LeaseOperation(LeaseOpExpire)
	collector.LeaseOperation(LeaseOpReleaseInitiated)
	collector.LeaseOperation(LeaseOpReleaseCompleted)
	collector.LeaseOperation(LeaseOpReleaseFailed)
	collector.LeaseOperation(LeaseOpReleaseUnconfirmed)
	collector.CleanupOutcome(CleanupKindLease, CleanupOutcomeConfirmedSuccess)
	collector.CleanupOutcome(CleanupKindStartupShutdown, CleanupOutcomeUnconfirmed)
	collector.ProbeOutcome(ProbeSourceStartup, MaintenanceResultSuccess)
	collector.ProbeOutcome(ProbeSourcePeriodic, MaintenanceResultTimeout)
	collector.ProbeDuration(ProbeSourceStartup, time.Second)
	collector.ProbeDuration(ProbeSourcePeriodic, 2*time.Second)

	server := NewServerCollector(4, 2, 2)
	server.ObserveHTTPRequest(RouteV2Commands, HTTPStatus200, 120*time.Millisecond)
	server.ObserveHTTPRequest(RouteMetrics, HTTPStatus429, 250*time.Millisecond)
	server.AdmissionDenied(DenialPreAuthRate)
	server.AdmissionDenied(DenialQueueFull)
	server.SlotAcquired(SlotNative)
	server.SlotAcquired(SlotNative)
	server.SlotReleased(SlotNative)
	server.SlotAcquired(SlotControl)

	runtime := Runtime{
		State:               "ready",
		Ready:               true,
		QueueDepth:          3,
		QueueCapacity:       16,
		QueuePeak:           4,
		QueueWaiting:        [JobKindCount]int{0, 1, 2, 0, 0, 1, 0},
		LeaseActive:         true,
		LeaseOwnership:      LeaseOwnershipReleasing,
		GeometryLoaded:      true,
		ProbeInterval:       15 * time.Second,
		LastProbeSuccess:    time.Unix(210, 0),
		StartupProbeKnown:   true,
		StartupProbeSuccess: time.Unix(200, 0),
		OutcomeRecords:      3,
		OutcomeCapacity:     64,
		Now:                 time.Unix(215, 0),
	}
	payloadBytes, err := Render(Snapshot{
		Runtime:  runtime,
		Counters: collector.Snapshot(),
		Server:   server.Snapshot(),
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	payload := string(payloadBytes)

	checks := map[string]string{
		"rbee_request_replays_total":                                                                       "2",
		"rbee_request_replay_terminal_total":                                                               "1",
		"rbee_request_replay_coalescing_total":                                                             "1",
		`rbee_executor_completed_logical_commands_total{kind="command_single"}`:                            "2",
		`rbee_executor_completed_logical_commands_total{kind="command_batch"}`:                             "3",
		`rbee_executor_terminal_correlations_total{kind="command_batch",status="failed",effect="partial"}`: "1",
		`rbee_executor_waiting_jobs{kind="command_single"}`:                                                "1",
		`rbee_executor_waiting_jobs{kind="command_batch"}`:                                                 "2",
		`rbee_executor_waiting_jobs{kind="cleanup"}`:                                                       "1",
		"rbee_outcome_registry_records":                                                                    "3",
		"rbee_outcome_registry_capacity":                                                                   "64",
		`rbee_executor_job_queue_wait_seconds_count{kind="command_batch"}`:                                 "1",
		`rbee_executor_job_queue_wait_seconds_sum{kind="command_batch"}`:                                   "1.5",
		`rbee_executor_job_queue_wait_seconds_bucket{kind="command_batch",le="2.5"}`:                       "1",
		`rbee_executor_job_admission_to_terminal_seconds_count{kind="command_batch"}`:                      "1",
		`rbee_executor_job_worker_duration_seconds_count{kind="command_batch"}`:                            "1",
		`rbee_executor_job_worker_duration_seconds_bucket{kind="command_batch",le="0.5"}`:                  "1",
		`rbee_lease_ownership_state{state="none"}`:                                                         "0",
		`rbee_lease_ownership_state{state="leased"}`:                                                       "0",
		`rbee_lease_ownership_state{state="releasing"}`:                                                    "1",
		`rbee_lease_ownership_state{state="failed"}`:                                                       "0",
		`rbee_lease_operations_total{operation="acquire_success"}`:                                         "1",
		`rbee_lease_operations_total{operation="renew_success"}`:                                           "1",
		`rbee_lease_operations_total{operation="expire"}`:                                                  "1",
		`rbee_lease_operations_total{operation="release_initiated"}`:                                       "1",
		`rbee_lease_operations_total{operation="release_completed"}`:                                       "1",
		`rbee_lease_operations_total{operation="release_failed"}`:                                          "1",
		`rbee_lease_operations_total{operation="release_unconfirmed"}`:                                     "1",
		`rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_success"}`:                            "1",
		`rbee_cleanup_outcomes_total{kind="startup_shutdown",outcome="unconfirmed"}`:                       "1",
		`rbee_desktop_observation_known{source="startup"}`:                                                 "1",
		`rbee_desktop_observation_known{source="periodic"}`:                                                "1",
		"rbee_desktop_startup_probe_last_success_timestamp_seconds":                                        "200",
		"rbee_desktop_startup_probe_age_seconds":                                                           "15",
		"rbee_desktop_probe_last_success_timestamp_seconds":                                                "210",
		"rbee_desktop_probe_age_seconds":                                                                   "5",
		`rbee_desktop_probe_outcomes_total{source="startup",result="success"}`:                             "1",
		`rbee_desktop_probe_outcomes_total{source="periodic",result="timeout"}`:                            "1",
		`rbee_desktop_probe_duration_seconds_count{source="startup"}`:                                      "1",
		`rbee_desktop_probe_duration_seconds_count{source="periodic"}`:                                     "1",
		`rbee_http_requests_total{route="v2_commands",status="200"}`:                                       "1",
		`rbee_http_requests_total{route="metrics",status="429"}`:                                           "1",
		`rbee_http_request_duration_seconds_count{route="v2_commands"}`:                                    "1",
		`rbee_http_request_duration_seconds_count{route="metrics"}`:                                        "1",
		`rbee_http_request_duration_seconds_bucket{route="metrics",le="0.25"}`:                             "1",
		`rbee_admission_denials_total{stage="pre_auth",reason="rate"}`:                                     "1",
		`rbee_admission_denials_total{stage="queue",reason="full"}`:                                        "1",
		`rbee_handler_slots_in_use{scope="native"}`:                                                        "1",
		`rbee_handler_slots_in_use{scope="control"}`:                                                       "1",
		`rbee_handler_slots_in_use{scope="metrics"}`:                                                       "0",
		`rbee_handler_slots_capacity{scope="native"}`:                                                      "4",
		`rbee_handler_slots_capacity{scope="control"}`:                                                     "2",
		`rbee_handler_slots_capacity{scope="metrics"}`:                                                     "2",
	}
	for sample, want := range checks {
		if got := sampleValue(t, payload, sample); got != want {
			t.Fatalf("sample %s = %s, want %s", sample, got, want)
		}
	}
	if strings.Contains(payload, `rbee_executor_job_duration_seconds_bucket{kind="command_single",le="30"}`) {
		t.Fatal("legacy job duration histogram gained the extended 30s bucket")
	}
	if !strings.Contains(payload, `rbee_http_request_duration_seconds_bucket{route="health",le="30"}`) {
		t.Fatal("new HTTP duration histogram missing the extended 30s bucket")
	}
}

func TestCounterAndHistogramSaturationNeverWrapOrBecomeNonFinite(t *testing.T) {
	collector := NewCollector()
	collector.jobsAdmitted[JobCommandSingle] = MaxCounterValue
	collector.JobAdmitted(JobCommandSingle)
	if got := collector.jobsAdmitted[JobCommandSingle]; got != MaxCounterValue {
		t.Fatalf("saturated admitted counter = %d, want %d", got, MaxCounterValue)
	}
	collector.workUnits[WorkCommandSingle] = MaxCounterValue - 1
	collector.WorkUnitsAdmitted(WorkCommandSingle, 5)
	if got := collector.workUnits[WorkCommandSingle]; got != MaxCounterValue {
		t.Fatalf("saturated work counter = %d, want %d", got, MaxCounterValue)
	}
	collector.terminalCorrelations[JobCommandBatch][JobStatusFailed][JobEffectPartial] = MaxCounterValue
	collector.JobTerminalCorrelation(JobCommandBatch, JobStatusFailed, JobEffectPartial)
	if got := collector.terminalCorrelations[JobCommandBatch][JobStatusFailed][JobEffectPartial]; got != MaxCounterValue {
		t.Fatalf("saturated correlation = %d, want %d", got, MaxCounterValue)
	}
	collector.completedLogical[1] = MaxCounterValue - 2
	collector.JobCompletedLogical(JobCommandBatch, 10)
	if got := collector.completedLogical[1]; got != MaxCounterValue {
		t.Fatalf("saturated completed logical = %d, want %d", got, MaxCounterValue)
	}
	collector.leaseOperations[LeaseOpExpire] = MaxCounterValue
	collector.LeaseOperation(LeaseOpExpire)
	if got := collector.leaseOperations[LeaseOpExpire]; got != MaxCounterValue {
		t.Fatalf("saturated lease operations = %d, want %d", got, MaxCounterValue)
	}
	collector.faults[FaultOther] = MaxCounterValue
	collector.Fault(FaultOther)
	if got := collector.faults[FaultOther]; got != MaxCounterValue {
		t.Fatalf("saturated fault counter = %d, want %d", got, MaxCounterValue)
	}

	h := &collector.jobDurations[JobCommandSingle]
	h.count = MaxCounterValue - 1
	h.buckets = [histogramBucketCount]uint64{MaxCounterValue, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1, MaxCounterValue - 1}
	h.sum = MaxHistogramSum
	h.observe(time.Nanosecond)
	if h.count != MaxCounterValue || h.buckets[0] != MaxCounterValue {
		t.Fatalf("saturated histogram count=%d bucket0=%d, want %d", h.count, h.buckets[0], MaxCounterValue)
	}
	if h.sum != MaxHistogramSum || h.sum < 0 {
		t.Fatalf("saturated histogram sum = %v, want finite %v", h.sum, MaxHistogramSum)
	}
	for i := 1; i < len(h.buckets); i++ {
		if h.buckets[i] < h.buckets[i-1] {
			t.Fatalf("histogram buckets not monotonic at %d: %v", i, h.buckets)
		}
	}
	if h.buckets[len(h.buckets)-1] > h.count {
		t.Fatalf("finite bucket exceeds +Inf count: %d > %d", h.buckets[len(h.buckets)-1], h.count)
	}

	large := NewCollector()
	large.jobDurations[JobCommandBatch].sum = MaxHistogramSum - 1
	large.jobDurations[JobCommandBatch].observe(time.Duration(1<<63 - 1))
	if sum := large.jobDurations[JobCommandBatch].sum; sum != MaxHistogramSum {
		t.Fatalf("large duration sum = %v, want capped %v", sum, MaxHistogramSum)
	}

	server := NewServerCollector(1, 1, 1)
	server.httpRequests[RouteHealth][HTTPStatus200] = MaxCounterValue
	server.ObserveHTTPRequest(RouteHealth, HTTPStatus200, time.Second)
	if got := server.httpRequests[RouteHealth][HTTPStatus200]; got != MaxCounterValue {
		t.Fatalf("saturated HTTP requests = %d, want %d", got, MaxCounterValue)
	}
	server.denials[DenialPreAuthRate] = MaxCounterValue
	server.AdmissionDenied(DenialPreAuthRate)
	if got := server.denials[DenialPreAuthRate]; got != MaxCounterValue {
		t.Fatalf("saturated denials = %d, want %d", got, MaxCounterValue)
	}
	server.SlotReleased(SlotNative)
	server.SlotAcquired(SlotNative)
	server.SlotReleased(SlotNative)
	server.SlotReleased(SlotNative)
	if got := server.slotInUse[SlotNative]; got != 0 {
		t.Fatalf("slot in-use underflowed: %d", got)
	}

	payload, err := Render(Snapshot{Runtime: Runtime{State: "ready", Now: time.Unix(100, 0)}, Counters: collector.Snapshot(), Server: server.Snapshot()})
	if err != nil {
		t.Fatalf("Render saturated snapshot: %v", err)
	}
	if got := sampleValue(t, string(payload), `rbee_executor_jobs_admitted_total{kind="command_single"}`); got != "18446744073709551615" {
		t.Fatalf("saturated rendered counter = %s", got)
	}
	if got := sampleValue(t, string(payload), `rbee_executor_job_duration_seconds_sum{kind="command_single"}`); got != "1e+300" {
		t.Fatalf("saturated rendered sum = %s", got)
	}
}

func TestMaximumFixedSchemaPayloadWidthUnderLimit(t *testing.T) {
	collector := NewCollector()
	for i := range collector.jobsAdmitted {
		collector.jobsAdmitted[i] = MaxCounterValue
	}
	for i := range collector.workUnits {
		collector.workUnits[i] = MaxCounterValue
	}
	for i := range collector.jobsTerminal {
		for j := range collector.jobsTerminal[i] {
			collector.jobsTerminal[i][j] = MaxCounterValue
		}
	}
	for i := range collector.jobEffects {
		collector.jobEffects[i] = MaxCounterValue
	}
	for i := range collector.jobDurations {
		fillMaxHistogram(&collector.jobDurations[i])
		fillMaxHistogram(&collector.jobQueueWait[i])
		fillMaxHistogram(&collector.jobAdmissionTerminal[i])
		fillMaxHistogram(&collector.jobWorkerDuration[i])
	}
	for i := range collector.leaseTransitions {
		collector.leaseTransitions[i] = MaxCounterValue
	}
	for i := range collector.cleanupRuns {
		collector.cleanupRuns[i] = MaxCounterValue
	}
	for i := range collector.maintenanceResults {
		collector.maintenanceResults[i] = MaxCounterValue
	}
	for i := range collector.maintenanceSkips {
		collector.maintenanceSkips[i] = MaxCounterValue
	}
	for i := range collector.faults {
		collector.faults[i] = MaxCounterValue
	}
	collector.requestReplays = MaxCounterValue
	collector.requestReplayTerminal = MaxCounterValue
	collector.requestReplayCoalesce = MaxCounterValue
	collector.requestConflicts = MaxCounterValue
	for i := range collector.completedLogical {
		collector.completedLogical[i] = MaxCounterValue
	}
	for i := range collector.terminalCorrelations {
		for j := range collector.terminalCorrelations[i] {
			for k := range collector.terminalCorrelations[i][j] {
				collector.terminalCorrelations[i][j][k] = MaxCounterValue
			}
		}
	}
	for i := range collector.leaseOperations {
		collector.leaseOperations[i] = MaxCounterValue
	}
	for i := range collector.cleanupOutcomes {
		for j := range collector.cleanupOutcomes[i] {
			collector.cleanupOutcomes[i][j] = MaxCounterValue
		}
	}
	for i := range collector.probeOutcomes {
		for j := range collector.probeOutcomes[i] {
			collector.probeOutcomes[i][j] = MaxCounterValue
		}
	}
	for i := range collector.probeDurations {
		fillMaxHistogram(&collector.probeDurations[i])
	}

	server := NewServerCollector(int(^uint(0)>>1), int(^uint(0)>>1), int(^uint(0)>>1))
	for i := range server.httpRequests {
		for j := range server.httpRequests[i] {
			server.httpRequests[i][j] = MaxCounterValue
		}
		fillMaxHistogram(&server.httpDurations[i])
	}
	for i := range server.denials {
		server.denials[i] = MaxCounterValue
	}
	for i := range server.slotInUse {
		server.slotInUse[i] = MaxCounterValue
		server.slotCapacity[i] = MaxCounterValue
	}

	maxInt := int(^uint(0) >> 1)
	var waiting [JobKindCount]int
	for i := range waiting {
		waiting[i] = maxInt
	}
	timestamp := time.Unix(9223372036, 854000000)
	runtime := Runtime{
		State:               "ready",
		Ready:               true,
		Faulted:             true,
		QueueDepth:          maxInt,
		QueueCapacity:       maxInt,
		QueuePeak:           maxInt,
		QueueWaiting:        waiting,
		ActiveJob:           true,
		LeaseActive:         true,
		LeaseOwnership:      LeaseOwnershipFailed,
		GeometryLoaded:      true,
		ProbeInterval:       time.Duration(1<<63 - 1),
		LastProbeSuccess:    timestamp,
		StartupProbeKnown:   true,
		StartupProbeSuccess: timestamp,
		OutcomeRecords:      maxInt,
		OutcomeCapacity:     maxInt,
		Now:                 timestamp,
	}
	payload, err := Render(Snapshot{
		Runtime:  runtime,
		Counters: collector.Snapshot(),
		Server:   server.Snapshot(),
		TCP:      TCPStats{Active: 1, Capacity: maxInt, Accepted: MaxCounterValue, Rejected: MaxCounterValue},
	})
	if err != nil {
		t.Fatalf("Render maximum snapshot: %v", err)
	}
	if len(payload) > MaxPayloadBytes {
		t.Fatalf("maximum fixed-schema payload = %d bytes, exceeds %d", len(payload), MaxPayloadBytes)
	}
	if lines := strings.Count(string(payload), "\n"); lines != 1322 {
		t.Fatalf("maximum payload lines = %d, want 1322", lines)
	}
	series := 0
	for _, line := range strings.Split(strings.TrimSuffix(string(payload), "\n"), "\n") {
		if !strings.HasPrefix(line, "# ") {
			series++
		}
	}
	if series != 1220 {
		t.Fatalf("maximum payload series = %d, want 1220", series)
	}
	const maxFixedSchemaPayloadBytes = 120339
	if len(payload) != maxFixedSchemaPayloadBytes {
		t.Fatalf("maximum fixed-schema payload width = %d bytes, want exact %d", len(payload), maxFixedSchemaPayloadBytes)
	}
	t.Logf("maximum fixed-schema payload width = %d bytes, series = %d, lines = 1322", len(payload), series)
	for _, line := range strings.Split(strings.TrimSpace(string(payload)), "\n") {
		if line == "" || strings.HasPrefix(line, "# ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("malformed maximum sample line %q", line)
		}
		if strings.Contains(fields[1], "Inf") || strings.Contains(fields[1], "NaN") {
			t.Fatalf("non-finite maximum sample line %q", line)
		}
	}
}

func fillMaxHistogram(h *histogram) {
	h.count = MaxCounterValue
	h.sum = 1.2345678901234567e299
	for i := range h.buckets {
		h.buckets[i] = MaxCounterValue
	}
}
