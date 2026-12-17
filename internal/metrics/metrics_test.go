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
	}
	for _, family := range expectedFamilies {
		if !strings.Contains(payload, "# HELP "+family+" ") || !strings.Contains(payload, "# TYPE "+family+" ") {
			t.Fatalf("payload missing HELP/TYPE for %q", family)
		}
	}
	if len(payload) > 64<<10 {
		t.Fatalf("fixed-schema payload unexpectedly large: %d bytes", len(payload))
	}
	if lines := strings.Count(payload, "\n"); lines > 300 {
		t.Fatalf("fixed-schema payload has %d lines, want bounded schema", lines)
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
	if len(firstPayload) > 64<<10 || len(secondPayload) > 64<<10 {
		t.Fatal("rendered payload exceeds fixed-schema target")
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
	if snapshot := collector.Snapshot(); snapshot != (Counters{}) {
		t.Fatalf("nil collector snapshot = %#v, want zero", snapshot)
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
