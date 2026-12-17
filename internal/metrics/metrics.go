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

// Package metrics implements a bounded, process-local metrics collector and a
// Prometheus text exposition (version 0.0.4) renderer. Metric families, label
// values and histogram buckets are fixed at compile time: no request payloads,
// identifiers, paths, raw errors or unbounded maps are ever used as metric
// labels. Each collector belongs to one service instance; there is no global
// singleton state.
package metrics

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MaxPayloadBytes is the upper bound for one rendered exposition response.
// The fixed schema is far smaller; the limit is a defensive guard.
const MaxPayloadBytes = 256 << 10

const (
	jobKindCount = 7

	jobStatusCount = 5
	effectCount    = 4
	workKindCount  = 4

	leaseStateCount     = 4
	cleanupResultCount  = 2
	maintResultCount    = 4
	maintSkipCount      = 7
	faultReasonCount    = 10
	maxLabelValueLength = 32
)

// JobKind identifies one category of executor job.
type JobKind int

const (
	JobStartupProbe JobKind = iota
	JobCommandSingle
	JobCommandBatch
	JobGeometry
	JobFocus
	JobCleanup
	JobMaintenanceProbe
)

var jobKindNames = [jobKindCount]string{
	"startup_probe",
	"command_single",
	"command_batch",
	"geometry",
	"focus",
	"cleanup",
	"maintenance_probe",
}

// JobStatus is the terminal status of one executor job.
type JobStatus int

const (
	JobStatusCompleted JobStatus = iota
	JobStatusFailed
	JobStatusTimeout
	JobStatusCancelled
	JobStatusUnavailable
)

var jobStatusNames = [jobStatusCount]string{
	"completed",
	"failed",
	"timeout",
	"cancelled",
	"unavailable",
}

// JobEffect classifies whether native side effects may have occurred.
type JobEffect int

const (
	JobEffectNotStarted JobEffect = iota
	JobEffectDispatched
	JobEffectPartial
	JobEffectUnknown
)

var jobEffectNames = [effectCount]string{
	"not_started",
	"dispatched",
	"partial",
	"unknown",
}

// WorkKind identifies the kind of charged native work admitted by the
// executor.
type WorkKind int

const (
	WorkCommandSingle WorkKind = iota
	WorkCommandBatch
	WorkGeometry
	WorkFocus
)

var workKindNames = [workKindCount]string{
	"command_single",
	"command_batch",
	"geometry",
	"focus",
}

// LeaseState identifies one authoritative lease state transition.
type LeaseState int

const (
	LeaseStateLeased LeaseState = iota
	LeaseStateReleasing
	LeaseStateReleased
	LeaseStateFailed
)

var leaseStateNames = [leaseStateCount]string{
	"leased",
	"releasing",
	"released",
	"failed",
}

const (
	cleanupResultCompleted = iota
	cleanupResultFailed
)

// MaintenanceResult identifies one started maintenance probe result.
type MaintenanceResult int

const (
	MaintenanceResultSuccess MaintenanceResult = iota
	MaintenanceResultFailure
	MaintenanceResultTimeout
	MaintenanceResultCancelled
)

var maintenanceResultNames = [maintResultCount]string{
	"success",
	"failure",
	"timeout",
	"cancelled",
}

// MaintenanceSkip identifies why a periodic idle probe tick was skipped.
type MaintenanceSkip int

const (
	MaintenanceSkipNone MaintenanceSkip = iota
	MaintenanceSkipBusy
	MaintenanceSkipReleasing
	MaintenanceSkipCleanup
	MaintenanceSkipDraining
	MaintenanceSkipFaulted
	MaintenanceSkipStarting
	MaintenanceSkipLeaseInvalid
)

var maintenanceSkipNames = [maintSkipCount]string{
	"busy",
	"releasing",
	"cleanup",
	"draining",
	"faulted",
	"starting",
	"lease_invalid",
}

// FaultReason identifies the authoritative reason for one fault transition.
type FaultReason int

const (
	FaultStartupProbeFailure FaultReason = iota
	FaultDisplayUnavailable
	FaultNativeUncertain
	FaultExecutionTimeout
	FaultCancellationFence
	FaultCleanupFailure
	FaultReleaseUnconfirmed
	FaultMaintenanceProbeFailure
	FaultMaintenanceProbeTimeout
	FaultOther
)

var faultReasonNames = [faultReasonCount]string{
	"startup_probe_failure",
	"display_unavailable",
	"native_uncertain",
	"execution_timeout",
	"cancellation_fence",
	"cleanup_failure",
	"release_unconfirmed",
	"maintenance_probe_failure",
	"maintenance_probe_timeout",
	"other",
}

// FaultReasonName returns the fixed, bounded string for a fault reason.
func FaultReasonName(reason FaultReason) string {
	if int(reason) < 0 || int(reason) >= faultReasonCount {
		return faultReasonNames[FaultOther]
	}
	return faultReasonNames[reason]
}

const (
	histogramBucketCount = 12
)

var histogramBounds = [histogramBucketCount]float64{
	0.001, 0.005, 0.01, 0.025, 0.05, 0.1,
	0.25, 0.5, 1, 2.5, 5, 10,
}

var histogramBoundLabels = [histogramBucketCount]string{
	"0.001", "0.005", "0.01", "0.025", "0.05", "0.1",
	"0.25", "0.5", "1", "2.5", "5", "10",
}

type histogram struct {
	count   uint64
	sum     float64
	buckets [histogramBucketCount]uint64
}

func (h *histogram) observe(duration time.Duration) {
	seconds := duration.Seconds()
	if seconds < 0 {
		seconds = 0
	}
	h.count++
	h.sum += seconds
	for i, bound := range histogramBounds {
		if seconds <= bound {
			h.buckets[i]++
		}
	}
}

// Collector owns fixed-size counters and histograms for one process instance.
// It is safe for concurrent use.
type Collector struct {
	mu sync.Mutex

	jobsAdmitted       [jobKindCount]uint64
	workUnits          [workKindCount]uint64
	jobsTerminal       [jobKindCount][jobStatusCount]uint64
	jobEffects         [effectCount]uint64
	jobDurations       [jobKindCount]histogram
	leaseTransitions   [leaseStateCount]uint64
	cleanupRuns        [cleanupResultCount]uint64
	maintenanceResults [maintResultCount]uint64
	maintenanceSkips   [maintSkipCount]uint64
	faults             [faultReasonCount]uint64
	requestReplays     uint64
	requestConflicts   uint64
}

// NewCollector returns an empty collector with fixed-size state.
func NewCollector() *Collector {
	return &Collector{}
}

// JobAdmitted records one accepted executor job at enqueue admission.
func (c *Collector) JobAdmitted(kind JobKind) {
	if c == nil || int(kind) < 0 || int(kind) >= jobKindCount {
		return
	}
	c.mu.Lock()
	c.jobsAdmitted[kind]++
	c.mu.Unlock()
}

// WorkUnitsAdmitted records charged native work accepted atomically with a
// job's enqueue admission.
func (c *Collector) WorkUnitsAdmitted(kind WorkKind, units int) {
	if c == nil || int(kind) < 0 || int(kind) >= workKindCount || units < 0 {
		return
	}
	c.mu.Lock()
	c.workUnits[kind] += uint64(units)
	c.mu.Unlock()
}

// JobTerminal records one terminal job at the single authoritative commit
// point. started is false for queued jobs that never began execution; duration
// is observed only for started jobs.
func (c *Collector) JobTerminal(kind JobKind, status JobStatus, effect JobEffect, duration time.Duration, started bool) {
	if c == nil || int(kind) < 0 || int(kind) >= jobKindCount ||
		int(status) < 0 || int(status) >= jobStatusCount ||
		int(effect) < 0 || int(effect) >= effectCount {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.jobsTerminal[kind][status]++
	c.jobEffects[effect]++
	if kind == JobCleanup {
		if status == JobStatusCompleted {
			c.cleanupRuns[cleanupResultCompleted]++
		} else {
			c.cleanupRuns[cleanupResultFailed]++
		}
	}
	if kind == JobMaintenanceProbe && started {
		switch status {
		case JobStatusCompleted:
			c.maintenanceResults[MaintenanceResultSuccess]++
		case JobStatusTimeout:
			c.maintenanceResults[MaintenanceResultTimeout]++
		case JobStatusCancelled:
			c.maintenanceResults[MaintenanceResultCancelled]++
		default:
			c.maintenanceResults[MaintenanceResultFailure]++
		}
	}
	if started {
		c.jobDurations[kind].observe(duration)
	}
}

// LeaseTransition records one authoritative lease state transition.
func (c *Collector) LeaseTransition(state LeaseState) {
	if c == nil || int(state) < 0 || int(state) >= leaseStateCount {
		return
	}
	c.mu.Lock()
	c.leaseTransitions[state]++
	c.mu.Unlock()
}

// MaintenanceSkipped records one skipped periodic maintenance probe tick.
func (c *Collector) MaintenanceSkipped(reason MaintenanceSkip) {
	if c == nil || int(reason) <= int(MaintenanceSkipNone) || int(reason) > maintSkipCount {
		return
	}
	c.mu.Lock()
	c.maintenanceSkips[reason-1]++
	c.mu.Unlock()
}

// Fault records one actual executor fault-state transition.
func (c *Collector) Fault(reason FaultReason) {
	if c == nil {
		return
	}
	if int(reason) < 0 || int(reason) >= faultReasonCount {
		reason = FaultOther
	}
	c.mu.Lock()
	c.faults[reason]++
	c.mu.Unlock()
}

// RequestReplayed records one deduplicated request observed during admission.
func (c *Collector) RequestReplayed() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.requestReplays++
	c.mu.Unlock()
}

// RequestConflict records one request identifier conflict during admission.
func (c *Collector) RequestConflict() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.requestConflicts++
	c.mu.Unlock()
}

// Runtime is a point-in-time copy of executor and process runtime gauges.
type Runtime struct {
	State            string
	Ready            bool
	Faulted          bool
	QueueDepth       int
	QueueCapacity    int
	QueuePeak        int
	ActiveJob        bool
	LeaseActive      bool
	GeometryLoaded   bool
	ProbeInterval    time.Duration
	LastProbeSuccess time.Time
	Now              time.Time
}

// TCPStats is a point-in-time copy of bounded listener counters.
type TCPStats struct {
	Active   int64
	Capacity int
	Accepted uint64
	Rejected uint64
}

// Counters is an immutable copy of collector state.
type Counters struct {
	jobsAdmitted       [jobKindCount]uint64
	workUnits          [workKindCount]uint64
	jobsTerminal       [jobKindCount][jobStatusCount]uint64
	jobEffects         [effectCount]uint64
	jobDurations       [jobKindCount]histogram
	leaseTransitions   [leaseStateCount]uint64
	cleanupRuns        [cleanupResultCount]uint64
	maintenanceResults [maintResultCount]uint64
	maintenanceSkips   [maintSkipCount]uint64
	faults             [faultReasonCount]uint64
	requestReplays     uint64
	requestConflicts   uint64
}

// Snapshot is the bounded input to one exposition render. Callers copy the
// runtime gauges and counters under their own locks and render after releasing
// them, so no lock is held while response bytes are produced or written.
type Snapshot struct {
	Runtime  Runtime
	Counters Counters
	TCP      TCPStats
}

// Snapshot copies the collector's fixed-size state.
func (c *Collector) Snapshot() Counters {
	var counters Counters
	if c == nil {
		return counters
	}
	c.mu.Lock()
	counters.jobsAdmitted = c.jobsAdmitted
	counters.workUnits = c.workUnits
	counters.jobsTerminal = c.jobsTerminal
	counters.jobEffects = c.jobEffects
	counters.jobDurations = c.jobDurations
	counters.leaseTransitions = c.leaseTransitions
	counters.cleanupRuns = c.cleanupRuns
	counters.maintenanceResults = c.maintenanceResults
	counters.maintenanceSkips = c.maintenanceSkips
	counters.faults = c.faults
	counters.requestReplays = c.requestReplays
	counters.requestConflicts = c.requestConflicts
	c.mu.Unlock()
	return counters
}

type sampleLabel struct {
	name  string
	value string
}

type exposition struct {
	b bytes.Buffer
}

func (e *exposition) helpAndType(name, help, metricType string) {
	e.b.WriteString("# HELP ")
	e.b.WriteString(name)
	e.b.WriteByte(' ')
	e.b.WriteString(help)
	e.b.WriteByte('\n')
	e.b.WriteString("# TYPE ")
	e.b.WriteString(name)
	e.b.WriteByte(' ')
	e.b.WriteString(metricType)
	e.b.WriteByte('\n')
}

func (e *exposition) sample(name string, labels []sampleLabel, value string) {
	e.b.WriteString(name)
	if len(labels) > 0 {
		e.b.WriteByte('{')
		for i, label := range labels {
			if i > 0 {
				e.b.WriteByte(',')
			}
			e.b.WriteString(label.name)
			e.b.WriteString(`="`)
			e.b.WriteString(escapeLabel(label.value))
			e.b.WriteByte('"')
		}
		e.b.WriteByte('}')
	}
	e.b.WriteByte(' ')
	e.b.WriteString(value)
	e.b.WriteByte('\n')
}

func escapeLabel(value string) string {
	if len(value) > maxLabelValueLength {
		value = value[:maxLabelValueLength]
	}
	replacer := strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
	return replacer.Replace(value)
}

func boolValue(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

func uintValue(value uint64) string {
	return strconv.FormatUint(value, 10)
}

func intValue(value int) string {
	return strconv.FormatInt(int64(value), 10)
}

func floatValue(value float64) string {
	if value != value { // NaN is never emitted.
		return "0"
	}
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// Render serialises one snapshot as Prometheus text exposition 0.0.4.
// Families, labels and histograms are fixed; the output is bounded by
// MaxPayloadBytes.
func Render(snapshot Snapshot) ([]byte, error) {
	var e exposition

	e.helpAndType("rbee_executor_state", "Current executor lifecycle state (one series is 1).", "gauge")
	for _, state := range []string{"starting", "ready", "draining", "faulted"} {
		value := 0
		if snapshot.Runtime.State == state {
			value = 1
		}
		e.sample("rbee_executor_state", []sampleLabel{{"state", state}}, intValue(value))
	}

	e.helpAndType("rbee_executor_ready", "Whether the executor is ready to admit client work (1 or 0).", "gauge")
	e.sample("rbee_executor_ready", nil, boolValue(snapshot.Runtime.Ready))

	e.helpAndType("rbee_executor_faulted", "Whether the executor is faulted and requires supervised reset (1 or 0).", "gauge")
	e.sample("rbee_executor_faulted", nil, boolValue(snapshot.Runtime.Faulted))

	e.helpAndType("rbee_executor_queue_depth", "Current number of waiting executor jobs.", "gauge")
	e.sample("rbee_executor_queue_depth", nil, intValue(snapshot.Runtime.QueueDepth))

	e.helpAndType("rbee_executor_queue_capacity", "Configured waiting executor queue capacity.", "gauge")
	e.sample("rbee_executor_queue_capacity", nil, intValue(snapshot.Runtime.QueueCapacity))

	e.helpAndType("rbee_executor_queue_peak_depth", "Peak waiting executor queue depth observed by this process.", "gauge")
	e.sample("rbee_executor_queue_peak_depth", nil, intValue(snapshot.Runtime.QueuePeak))

	e.helpAndType("rbee_executor_active_job", "Whether the serial worker currently owns an active job (1 or 0).", "gauge")
	e.sample("rbee_executor_active_job", nil, boolValue(snapshot.Runtime.ActiveJob))

	e.helpAndType("rbee_lease_active", "Whether an active exclusive lease record exists (1 or 0).", "gauge")
	e.sample("rbee_lease_active", nil, boolValue(snapshot.Runtime.LeaseActive))

	e.helpAndType("rbee_desktop_geometry_loaded", "Whether the executor holds a current display geometry result (1 or 0).", "gauge")
	e.sample("rbee_desktop_geometry_loaded", nil, boolValue(snapshot.Runtime.GeometryLoaded))

	e.helpAndType("rbee_desktop_probe_interval_seconds", "Configured periodic idle display probe interval (0 when disabled).", "gauge")
	e.sample("rbee_desktop_probe_interval_seconds", nil, floatValue(snapshot.Runtime.ProbeInterval.Seconds()))

	e.helpAndType("rbee_desktop_probe_last_success_timestamp_seconds", "Unix timestamp of the last successful periodic idle display probe (0 if none).", "gauge")
	lastSuccess := 0.0
	if !snapshot.Runtime.LastProbeSuccess.IsZero() {
		lastSuccess = float64(snapshot.Runtime.LastProbeSuccess.UnixNano()) / 1e9
	}
	e.sample("rbee_desktop_probe_last_success_timestamp_seconds", nil, floatValue(lastSuccess))

	e.helpAndType("rbee_desktop_probe_age_seconds", "Age in seconds of the last successful periodic idle display probe (0 if none).", "gauge")
	age := 0.0
	now := snapshot.Runtime.Now
	if !snapshot.Runtime.LastProbeSuccess.IsZero() && !now.IsZero() && !now.Before(snapshot.Runtime.LastProbeSuccess) {
		age = now.Sub(snapshot.Runtime.LastProbeSuccess).Seconds()
	}
	e.sample("rbee_desktop_probe_age_seconds", nil, floatValue(age))

	e.helpAndType("rbee_tcp_connections_active", "Currently accepted TCP connections holding a bounded listener slot.", "gauge")
	e.sample("rbee_tcp_connections_active", nil, intValue(int(snapshot.TCP.Active)))

	e.helpAndType("rbee_tcp_connections_capacity", "Configured maximum accepted TCP connections.", "gauge")
	e.sample("rbee_tcp_connections_capacity", nil, intValue(snapshot.TCP.Capacity))

	e.helpAndType("rbee_tcp_connections_accepted_total", "Total TCP connections accepted by the bounded listener.", "counter")
	e.sample("rbee_tcp_connections_accepted_total", nil, uintValue(snapshot.TCP.Accepted))

	e.helpAndType("rbee_tcp_connections_rejected_total", "Total accepts rejected because the bounded listener was closing.", "counter")
	e.sample("rbee_tcp_connections_rejected_total", nil, uintValue(snapshot.TCP.Rejected))

	e.helpAndType("rbee_executor_jobs_admitted_total", "Accepted executor jobs at enqueue admission by fixed kind.", "counter")
	for i, kind := range jobKindNames {
		e.sample("rbee_executor_jobs_admitted_total", []sampleLabel{{"kind", kind}}, uintValue(snapshot.Counters.jobsAdmitted[i]))
	}

	e.helpAndType("rbee_executor_work_units_admitted_total", "Charged native work units accepted atomically at executor admission by fixed kind.", "counter")
	for i, kind := range workKindNames {
		e.sample("rbee_executor_work_units_admitted_total", []sampleLabel{{"kind", kind}}, uintValue(snapshot.Counters.workUnits[i]))
	}

	e.helpAndType("rbee_executor_jobs_terminal_total", "Terminal executor jobs committed once at the authoritative outcome point by fixed kind and status.", "counter")
	for i, kind := range jobKindNames {
		for j, status := range jobStatusNames {
			e.sample("rbee_executor_jobs_terminal_total",
				[]sampleLabel{{"kind", kind}, {"status", status}},
				uintValue(snapshot.Counters.jobsTerminal[i][j]))
		}
	}

	e.helpAndType("rbee_executor_job_effects_total", "Terminal executor jobs by fixed effect classification.", "counter")
	for i, effect := range jobEffectNames {
		e.sample("rbee_executor_job_effects_total", []sampleLabel{{"effect", effect}}, uintValue(snapshot.Counters.jobEffects[i]))
	}

	e.helpAndType("rbee_executor_job_duration_seconds", "Executor job execution duration in seconds for started jobs by fixed kind.", "histogram")
	for i, kind := range jobKindNames {
		h := snapshot.Counters.jobDurations[i]
		for j, bound := range histogramBoundLabels {
			e.sample("rbee_executor_job_duration_seconds_bucket",
				[]sampleLabel{{"kind", kind}, {"le", bound}},
				uintValue(h.buckets[j]))
		}
		e.sample("rbee_executor_job_duration_seconds_bucket",
			[]sampleLabel{{"kind", kind}, {"le", "+Inf"}},
			uintValue(h.count))
		e.sample("rbee_executor_job_duration_seconds_sum", []sampleLabel{{"kind", kind}}, floatValue(h.sum))
		e.sample("rbee_executor_job_duration_seconds_count", []sampleLabel{{"kind", kind}}, uintValue(h.count))
	}

	e.helpAndType("rbee_lease_transitions_total", "Authoritative exclusive lease state transitions by fixed state.", "counter")
	for i, state := range leaseStateNames {
		e.sample("rbee_lease_transitions_total", []sampleLabel{{"state", state}}, uintValue(snapshot.Counters.leaseTransitions[i]))
	}

	e.helpAndType("rbee_cleanup_runs_total", "Cleanup jobs committed by fixed authoritative result.", "counter")
	e.sample("rbee_cleanup_runs_total", []sampleLabel{{"result", "completed"}}, uintValue(snapshot.Counters.cleanupRuns[cleanupResultCompleted]))
	e.sample("rbee_cleanup_runs_total", []sampleLabel{{"result", "failed"}}, uintValue(snapshot.Counters.cleanupRuns[cleanupResultFailed]))

	e.helpAndType("rbee_maintenance_probes_total", "Started periodic idle display probe results by fixed result.", "counter")
	for i, result := range maintenanceResultNames {
		e.sample("rbee_maintenance_probes_total", []sampleLabel{{"result", result}}, uintValue(snapshot.Counters.maintenanceResults[i]))
	}

	e.helpAndType("rbee_maintenance_probe_skips_total", "Periodic idle display probe ticks skipped by fixed reason.", "counter")
	for i, reason := range maintenanceSkipNames {
		e.sample("rbee_maintenance_probe_skips_total", []sampleLabel{{"reason", reason}}, uintValue(snapshot.Counters.maintenanceSkips[i]))
	}

	e.helpAndType("rbee_executor_faults_total", "Actual executor fault-state transitions by fixed reason.", "counter")
	for i, reason := range faultReasonNames {
		e.sample("rbee_executor_faults_total", []sampleLabel{{"reason", reason}}, uintValue(snapshot.Counters.faults[i]))
	}

	e.helpAndType("rbee_request_replays_total", "Deduplicated request admissions observed by this process.", "counter")
	e.sample("rbee_request_replays_total", nil, uintValue(snapshot.Counters.requestReplays))

	e.helpAndType("rbee_request_conflicts_total", "Conflicting request identifier reuse rejections observed by this process.", "counter")
	e.sample("rbee_request_conflicts_total", nil, uintValue(snapshot.Counters.requestConflicts))

	if e.b.Len() > MaxPayloadBytes {
		return nil, fmt.Errorf("metrics payload exceeds %d bytes", MaxPayloadBytes)
	}
	return e.b.Bytes(), nil
}
