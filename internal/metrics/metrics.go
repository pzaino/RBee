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
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MaxPayloadBytes is the upper bound for one rendered exposition response.
// The fixed schema is far smaller; the limit is a defensive guard.
const MaxPayloadBytes = 256 << 10

const (
	// JobKindCount is the number of fixed executor job categories.
	JobKindCount = 7
	jobKindCount = JobKindCount

	jobStatusCount = 5
	effectCount    = 4
	workKindCount  = 4

	leaseStateCount     = 4
	cleanupResultCount  = 2
	maintResultCount    = 4
	maintSkipCount      = 7
	faultReasonCount    = 10
	maxLabelValueLength = 32

	// HTTPRouteCount and HTTPStatusCount bound the HTTP result schema.
	HTTPRouteCount  = 13
	HTTPStatusCount = 17
	// DenialKindCount bounds the fixed admission-denial pair schema.
	DenialKindCount = 30
	// SlotScopeCount bounds the three handler-slot scopes.
	SlotScopeCount = 3
	// LeaseOwnershipCount bounds the one-hot ownership schema.
	LeaseOwnershipCount = 4
	// LeaseOperationCount bounds the fixed lease operation schema.
	LeaseOperationCount = 7
	// CleanupKindCount and CleanupOutcomeCount bound cleanup result series.
	CleanupKindCount    = 2
	CleanupOutcomeCount = 4
	// ProbeSourceCount distinguishes startup and periodic observations.
	ProbeSourceCount = 2
	// probeResultCount reuses the fixed success/failure/timeout/cancelled set.
	probeResultCount = maintResultCount

	existingHistogramBucketCount = 12
	histogramBucketCount         = 13

	// MaxCounterValue is the saturation ceiling for all counters and histogram
	// counts/buckets. Counters never wrap.
	MaxCounterValue uint64 = ^uint64(0)
	// MaxHistogramSum is the finite ceiling for histogram sum values.
	MaxHistogramSum = 1e300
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

// HTTPRoute identifies one finite management HTTP route category.
type HTTPRoute int

const (
	RouteHealth HTTPRoute = iota
	RouteReady
	RouteMetrics
	RouteV1Commands
	RouteV1Batch
	RouteV2Commands
	RouteV2Batch
	RouteV2Geometry
	RouteV2Focus
	RouteV2Sessions
	RouteV2Capabilities
	RouteV2RequestOutcome
	RouteUnknown
)

var httpRouteNames = [HTTPRouteCount]string{
	"health",
	"ready",
	"metrics",
	"v1_commands",
	"v1_batch",
	"v2_commands",
	"v2_batch",
	"v2_geometry",
	"v2_focus",
	"v2_sessions",
	"v2_capabilities",
	"v2_request_outcome",
	"unknown",
}

// HTTPStatus identifies one finite HTTP result status class. It reports the
// HTTP response result, not execution success or client delivery.
type HTTPStatus int

const (
	HTTPStatus200 HTTPStatus = iota
	HTTPStatus201
	HTTPStatus202
	HTTPStatus400
	HTTPStatus401
	HTTPStatus403
	HTTPStatus404
	HTTPStatus405
	HTTPStatus409
	HTTPStatus413
	HTTPStatus415
	HTTPStatus429
	HTTPStatus431
	HTTPStatus500
	HTTPStatus503
	HTTPStatus504
	HTTPStatusOther
)

var httpStatusNames = [HTTPStatusCount]string{
	"200", "201", "202", "400", "401", "403", "404", "405",
	"409", "413", "415", "429", "431", "500", "503", "504", "other",
}

// HTTPStatusFromCode maps an HTTP response status to a fixed label value.
func HTTPStatusFromCode(code int) HTTPStatus {
	switch code {
	case 200:
		return HTTPStatus200
	case 201:
		return HTTPStatus201
	case 202:
		return HTTPStatus202
	case 400:
		return HTTPStatus400
	case 401:
		return HTTPStatus401
	case 403:
		return HTTPStatus403
	case 404:
		return HTTPStatus404
	case 405:
		return HTTPStatus405
	case 409:
		return HTTPStatus409
	case 413:
		return HTTPStatus413
	case 415:
		return HTTPStatus415
	case 429:
		return HTTPStatus429
	case 431:
		return HTTPStatus431
	case 500:
		return HTTPStatus500
	case 503:
		return HTTPStatus503
	case 504:
		return HTTPStatus504
	default:
		return HTTPStatusOther
	}
}

// DenialKind identifies one decisive admission rejection stage/reason pair.
type DenialKind int

const (
	DenialPreAuthRate DenialKind = iota
	DenialAuthDuplicateAuthorization
	DenialAuthUnauthenticated
	DenialAuthzForbidden
	DenialRequestMethod
	DenialRequestMediaType
	DenialRequestBodyTooLarge
	DenialRequestInvalidRequest
	DenialRequestInvalidAction
	DenialRequestGeometryGenerationRequired
	DenialRequestInvalidRequestID
	DenialRequestNotFound
	DenialRequestUnsupported
	DenialRequestCancelledBeforeAdmission
	DenialRequestRequestIDConflict
	DenialLeaseConflict
	DenialLeaseExpired
	DenialLeaseRequired
	DenialLeaseNotFound
	DenialConcurrencyNative
	DenialConcurrencyControl
	DenialConcurrencyMetrics
	DenialRateNativePrincipal
	DenialRateNativeGlobal
	DenialRateControl
	DenialRateMetrics
	DenialQueueFull
	DenialOutcomeRegistryCapacity
	DenialStateShutdownOrFault
	DenialOther
)

var denialStageNames = [DenialKindCount]string{
	"pre_auth",
	"auth", "auth", "authz",
	"request", "request", "request", "request", "request", "request", "request", "request", "request", "request", "request",
	"lease", "lease", "lease", "lease",
	"concurrency", "concurrency", "concurrency",
	"rate", "rate", "rate", "rate",
	"queue", "outcome_registry", "state", "other",
}

var denialReasonNames = [DenialKindCount]string{
	"rate",
	"duplicate_authorization", "unauthenticated", "forbidden",
	"method", "media_type", "body_too_large", "invalid_request", "invalid_action",
	"geometry_generation_required", "invalid_request_id", "not_found", "unsupported",
	"cancelled_before_admission", "request_id_conflict",
	"conflict", "expired", "required", "not_found",
	"native", "control", "metrics",
	"native_principal", "native_global", "control", "metrics",
	"full", "capacity", "shutdown_or_fault", "other",
}

// SlotScope identifies a bounded HTTP handler-slot pool.
type SlotScope int

const (
	SlotNative SlotScope = iota
	SlotControl
	SlotMetrics
)

var slotScopeNames = [SlotScopeCount]string{"native", "control", "metrics"}

// LeaseOwnershipState identifies the current active ownership state.
type LeaseOwnershipState int

const (
	LeaseOwnershipNone LeaseOwnershipState = iota
	LeaseOwnershipLeased
	LeaseOwnershipReleasing
	LeaseOwnershipFailed
)

var leaseOwnershipNames = [LeaseOwnershipCount]string{"none", "leased", "releasing", "failed"}

// LeaseOperation identifies one authoritative lease lifecycle event.
type LeaseOperation int

const (
	LeaseOpAcquireSuccess LeaseOperation = iota
	LeaseOpRenewSuccess
	LeaseOpExpire
	LeaseOpReleaseInitiated
	LeaseOpReleaseCompleted
	LeaseOpReleaseFailed
	LeaseOpReleaseUnconfirmed
)

var leaseOperationNames = [LeaseOperationCount]string{
	"acquire_success",
	"renew_success",
	"expire",
	"release_initiated",
	"release_completed",
	"release_failed",
	"release_unconfirmed",
}

// CleanupKind distinguishes lease-bound cleanup from startup/shutdown cleanup.
type CleanupKind int

const (
	CleanupKindStartupShutdown CleanupKind = iota
	CleanupKindLease
)

var cleanupKindNames = [CleanupKindCount]string{"startup_shutdown", "lease"}

// CleanupOutcome distinguishes physical cleanup result and unconfirmed/late
// return states.
type CleanupOutcome int

const (
	CleanupOutcomeConfirmedSuccess CleanupOutcome = iota
	CleanupOutcomeConfirmedFailure
	CleanupOutcomeUnconfirmed
	CleanupOutcomeLateReturn
)

var cleanupOutcomeNames = [CleanupOutcomeCount]string{
	"confirmed_success",
	"confirmed_failure",
	"unconfirmed",
	"late_return",
}

// ProbeSource distinguishes the mandatory startup observation from periodic
// idle observations.
type ProbeSource int

const (
	ProbeSourceStartup ProbeSource = iota
	ProbeSourcePeriodic
)

var probeSourceNames = [ProbeSourceCount]string{"startup", "periodic"}

var histogramBounds = [histogramBucketCount]float64{
	0.001, 0.005, 0.01, 0.025, 0.05, 0.1,
	0.25, 0.5, 1, 2.5, 5, 10, 30,
}

var existingHistogramBoundLabels = [existingHistogramBucketCount]string{
	"0.001", "0.005", "0.01", "0.025", "0.05", "0.1",
	"0.25", "0.5", "1", "2.5", "5", "10",
}

var extendedHistogramBoundLabels = [histogramBucketCount]string{
	"0.001", "0.005", "0.01", "0.025", "0.05", "0.1",
	"0.25", "0.5", "1", "2.5", "5", "10", "30",
}

type histogram struct {
	count   uint64
	sum     float64
	buckets [histogramBucketCount]uint64
}

func saturatingIncrement(value uint64) uint64 {
	if value == MaxCounterValue {
		return MaxCounterValue
	}
	return value + 1
}

func saturatingAdd(value, delta uint64) uint64 {
	if value >= MaxCounterValue-delta {
		return MaxCounterValue
	}
	return value + delta
}

func saturatingDurationSeconds(duration time.Duration) float64 {
	seconds := duration.Seconds()
	if seconds < 0 || math.IsNaN(seconds) {
		return 0
	}
	if math.IsInf(seconds, 0) || seconds > MaxHistogramSum {
		return MaxHistogramSum
	}
	return seconds
}

func saturatingFloatAdd(current, delta float64) float64 {
	if math.IsNaN(current) || current < 0 {
		current = 0
	}
	if math.IsNaN(delta) || delta < 0 {
		delta = 0
	}
	if math.IsInf(delta, 0) || delta > MaxHistogramSum || current > MaxHistogramSum-delta {
		return MaxHistogramSum
	}
	sum := current + delta
	if math.IsInf(sum, 0) || math.IsNaN(sum) || sum > MaxHistogramSum {
		return MaxHistogramSum
	}
	return sum
}

func (h *histogram) observe(duration time.Duration) {
	seconds := saturatingDurationSeconds(duration)
	h.count = saturatingIncrement(h.count)
	h.sum = saturatingFloatAdd(h.sum, seconds)
	for i, bound := range histogramBounds {
		if seconds <= bound {
			h.buckets[i] = saturatingIncrement(h.buckets[i])
		}
	}
}

// Collector owns fixed-size counters and histograms for one process instance.
// It is safe for concurrent use.
type Collector struct {
	mu sync.Mutex

	jobsAdmitted          [jobKindCount]uint64
	workUnits             [workKindCount]uint64
	jobsTerminal          [jobKindCount][jobStatusCount]uint64
	jobEffects            [effectCount]uint64
	jobDurations          [jobKindCount]histogram
	leaseTransitions      [leaseStateCount]uint64
	cleanupRuns           [cleanupResultCount]uint64
	maintenanceResults    [maintResultCount]uint64
	maintenanceSkips      [maintSkipCount]uint64
	faults                [faultReasonCount]uint64
	requestReplays        uint64
	requestReplayTerminal uint64
	requestReplayCoalesce uint64
	requestConflicts      uint64

	completedLogical     [2]uint64
	terminalCorrelations [jobKindCount][jobStatusCount][effectCount]uint64
	jobQueueWait         [jobKindCount]histogram
	jobAdmissionTerminal [jobKindCount]histogram
	jobWorkerDuration    [jobKindCount]histogram
	leaseOperations      [LeaseOperationCount]uint64
	cleanupOutcomes      [CleanupKindCount][CleanupOutcomeCount]uint64
	probeOutcomes        [ProbeSourceCount][probeResultCount]uint64
	probeDurations       [ProbeSourceCount]histogram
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
	c.jobsAdmitted[kind] = saturatingIncrement(c.jobsAdmitted[kind])
	c.mu.Unlock()
}

// WorkUnitsAdmitted records charged native work accepted atomically with a
// job's enqueue admission.
func (c *Collector) WorkUnitsAdmitted(kind WorkKind, units int) {
	if c == nil || int(kind) < 0 || int(kind) >= workKindCount || units < 0 {
		return
	}
	c.mu.Lock()
	c.workUnits[kind] = saturatingAdd(c.workUnits[kind], uint64(units))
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
	c.jobsTerminal[kind][status] = saturatingIncrement(c.jobsTerminal[kind][status])
	c.jobEffects[effect] = saturatingIncrement(c.jobEffects[effect])
	if kind == JobCleanup {
		if status == JobStatusCompleted {
			c.cleanupRuns[cleanupResultCompleted] = saturatingIncrement(c.cleanupRuns[cleanupResultCompleted])
		} else {
			c.cleanupRuns[cleanupResultFailed] = saturatingIncrement(c.cleanupRuns[cleanupResultFailed])
		}
	}
	if kind == JobMaintenanceProbe && started {
		switch status {
		case JobStatusCompleted:
			c.maintenanceResults[MaintenanceResultSuccess] = saturatingIncrement(c.maintenanceResults[MaintenanceResultSuccess])
		case JobStatusTimeout:
			c.maintenanceResults[MaintenanceResultTimeout] = saturatingIncrement(c.maintenanceResults[MaintenanceResultTimeout])
		case JobStatusCancelled:
			c.maintenanceResults[MaintenanceResultCancelled] = saturatingIncrement(c.maintenanceResults[MaintenanceResultCancelled])
		default:
			c.maintenanceResults[MaintenanceResultFailure] = saturatingIncrement(c.maintenanceResults[MaintenanceResultFailure])
		}
	}
	if started {
		c.jobDurations[kind].observe(duration)
	}
}

// JobTerminalCorrelation records one terminal job by exact job kind, status
// and effect. For command jobs the caller supplies the actual request kind
// (including one-command batches), unlike the historical legacy aggregates.
func (c *Collector) JobTerminalCorrelation(kind JobKind, status JobStatus, effect JobEffect) {
	if c == nil || int(kind) < 0 || int(kind) >= jobKindCount ||
		int(status) < 0 || int(status) >= jobStatusCount ||
		int(effect) < 0 || int(effect) >= effectCount {
		return
	}
	c.mu.Lock()
	c.terminalCorrelations[kind][status][effect] = saturatingIncrement(c.terminalCorrelations[kind][status][effect])
	c.mu.Unlock()
}

// JobCompletedLogical records the outcome.Completed logical prefix once for an
// input job at its first immutable commit. Only command_single and
// command_batch kinds are accepted; scroll detents are not counted.
func (c *Collector) JobCompletedLogical(kind JobKind, completed int) {
	if c == nil || completed <= 0 || (kind != JobCommandSingle && kind != JobCommandBatch) {
		return
	}
	index := 0
	if kind == JobCommandBatch {
		index = 1
	}
	c.mu.Lock()
	c.completedLogical[index] = saturatingAdd(c.completedLogical[index], uint64(completed))
	c.mu.Unlock()
}

// JobQueueWait observes admission-to-start wait for a started job.
func (c *Collector) JobQueueWait(kind JobKind, duration time.Duration) {
	if c == nil || int(kind) < 0 || int(kind) >= jobKindCount {
		return
	}
	c.mu.Lock()
	c.jobQueueWait[kind].observe(duration)
	c.mu.Unlock()
}

// JobAdmissionToTerminal observes admission-to-authoritative-terminal latency
// for any admitted job, including queued cancellation.
func (c *Collector) JobAdmissionToTerminal(kind JobKind, duration time.Duration) {
	if c == nil || int(kind) < 0 || int(kind) >= jobKindCount {
		return
	}
	c.mu.Lock()
	c.jobAdmissionTerminal[kind].observe(duration)
	c.mu.Unlock()
}

// JobWorkerDuration observes actual start-to-native-worker-return duration
// once for a started job, even when a fence committed earlier.
func (c *Collector) JobWorkerDuration(kind JobKind, duration time.Duration) {
	if c == nil || int(kind) < 0 || int(kind) >= jobKindCount {
		return
	}
	c.mu.Lock()
	c.jobWorkerDuration[kind].observe(duration)
	c.mu.Unlock()
}

// LeaseTransition records one authoritative lease state transition.
func (c *Collector) LeaseTransition(state LeaseState) {
	if c == nil || int(state) < 0 || int(state) >= leaseStateCount {
		return
	}
	c.mu.Lock()
	c.leaseTransitions[state] = saturatingIncrement(c.leaseTransitions[state])
	c.mu.Unlock()
}

// LeaseOperation records one authoritative lease lifecycle event.
func (c *Collector) LeaseOperation(operation LeaseOperation) {
	if c == nil || int(operation) < 0 || int(operation) >= LeaseOperationCount {
		return
	}
	c.mu.Lock()
	c.leaseOperations[operation] = saturatingIncrement(c.leaseOperations[operation])
	c.mu.Unlock()
}

// CleanupOutcome records one cleanup outcome at its authoritative transition.
func (c *Collector) CleanupOutcome(kind CleanupKind, outcome CleanupOutcome) {
	if c == nil || int(kind) < 0 || int(kind) >= CleanupKindCount ||
		int(outcome) < 0 || int(outcome) >= CleanupOutcomeCount {
		return
	}
	c.mu.Lock()
	c.cleanupOutcomes[kind][outcome] = saturatingIncrement(c.cleanupOutcomes[kind][outcome])
	c.mu.Unlock()
}

// ProbeOutcome records one started startup/periodic observation outcome.
func (c *Collector) ProbeOutcome(source ProbeSource, result MaintenanceResult) {
	if c == nil || int(source) < 0 || int(source) >= ProbeSourceCount ||
		int(result) < 0 || int(result) >= maintResultCount {
		return
	}
	c.mu.Lock()
	c.probeOutcomes[source][result] = saturatingIncrement(c.probeOutcomes[source][result])
	c.mu.Unlock()
}

// ProbeDuration observes one started startup/periodic observation duration at
// its authoritative terminal commit.
func (c *Collector) ProbeDuration(source ProbeSource, duration time.Duration) {
	if c == nil || int(source) < 0 || int(source) >= ProbeSourceCount {
		return
	}
	c.mu.Lock()
	c.probeDurations[source].observe(duration)
	c.mu.Unlock()
}

// MaintenanceSkipped records one skipped periodic maintenance probe tick.
func (c *Collector) MaintenanceSkipped(reason MaintenanceSkip) {
	if c == nil || int(reason) <= int(MaintenanceSkipNone) || int(reason) > maintSkipCount {
		return
	}
	c.mu.Lock()
	c.maintenanceSkips[reason-1] = saturatingIncrement(c.maintenanceSkips[reason-1])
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
	c.faults[reason] = saturatingIncrement(c.faults[reason])
	c.mu.Unlock()
}

// RequestReplayed records one deduplicated request observed during admission
// in the legacy aggregate only.
func (c *Collector) RequestReplayed() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.requestReplays = saturatingIncrement(c.requestReplays)
	c.mu.Unlock()
}

// RequestReplayTerminal records one terminal recorded-outcome replay.
func (c *Collector) RequestReplayTerminal() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.requestReplays = saturatingIncrement(c.requestReplays)
	c.requestReplayTerminal = saturatingIncrement(c.requestReplayTerminal)
	c.mu.Unlock()
}

// RequestReplayCoalescing records one in-flight duplicate joining/awaiting the
// original accepted job.
func (c *Collector) RequestReplayCoalescing() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.requestReplays = saturatingIncrement(c.requestReplays)
	c.requestReplayCoalesce = saturatingIncrement(c.requestReplayCoalesce)
	c.mu.Unlock()
}

// RequestConflict records one request identifier conflict during admission.
func (c *Collector) RequestConflict() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.requestConflicts = saturatingIncrement(c.requestConflicts)
	c.mu.Unlock()
}

// Runtime is a point-in-time copy of executor and process runtime gauges.
type Runtime struct {
	State               string
	Ready               bool
	Faulted             bool
	QueueDepth          int
	QueueCapacity       int
	QueuePeak           int
	QueueWaiting        [JobKindCount]int
	ActiveJob           bool
	LeaseActive         bool
	LeaseOwnership      LeaseOwnershipState
	GeometryLoaded      bool
	ProbeInterval       time.Duration
	LastProbeSuccess    time.Time
	StartupProbeKnown   bool
	StartupProbeSuccess time.Time
	OutcomeRecords      int
	OutcomeCapacity     int
	Now                 time.Time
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
	jobsAdmitted          [jobKindCount]uint64
	workUnits             [workKindCount]uint64
	jobsTerminal          [jobKindCount][jobStatusCount]uint64
	jobEffects            [effectCount]uint64
	jobDurations          [jobKindCount]histogram
	leaseTransitions      [leaseStateCount]uint64
	cleanupRuns           [cleanupResultCount]uint64
	maintenanceResults    [maintResultCount]uint64
	maintenanceSkips      [maintSkipCount]uint64
	faults                [faultReasonCount]uint64
	requestReplays        uint64
	requestReplayTerminal uint64
	requestReplayCoalesce uint64
	requestConflicts      uint64

	completedLogical     [2]uint64
	terminalCorrelations [jobKindCount][jobStatusCount][effectCount]uint64
	jobQueueWait         [jobKindCount]histogram
	jobAdmissionTerminal [jobKindCount]histogram
	jobWorkerDuration    [jobKindCount]histogram
	leaseOperations      [LeaseOperationCount]uint64
	cleanupOutcomes      [CleanupKindCount][CleanupOutcomeCount]uint64
	probeOutcomes        [ProbeSourceCount][probeResultCount]uint64
	probeDurations       [ProbeSourceCount]histogram
}

// ServerCounters is an immutable copy of HTTP/admission/slot collector state.
type ServerCounters struct {
	httpRequests  [HTTPRouteCount][HTTPStatusCount]uint64
	httpDurations [HTTPRouteCount]histogram
	denials       [DenialKindCount]uint64
	slotInUse     [SlotScopeCount]uint64
	slotCapacity  [SlotScopeCount]uint64
}

// Snapshot is the bounded input to one exposition render. Callers copy the
// runtime gauges and counters under their own locks and render after releasing
// them, so no lock is held while response bytes are produced or written.
type Snapshot struct {
	Runtime  Runtime
	Counters Counters
	Server   ServerCounters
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
	counters.requestReplayTerminal = c.requestReplayTerminal
	counters.requestReplayCoalesce = c.requestReplayCoalesce
	counters.requestConflicts = c.requestConflicts
	counters.completedLogical = c.completedLogical
	counters.terminalCorrelations = c.terminalCorrelations
	counters.jobQueueWait = c.jobQueueWait
	counters.jobAdmissionTerminal = c.jobAdmissionTerminal
	counters.jobWorkerDuration = c.jobWorkerDuration
	counters.leaseOperations = c.leaseOperations
	counters.cleanupOutcomes = c.cleanupOutcomes
	counters.probeOutcomes = c.probeOutcomes
	counters.probeDurations = c.probeDurations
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
	if math.IsNaN(value) || math.IsInf(value, 0) { // Non-finite values are never emitted.
		return "0"
	}
	return strconv.FormatFloat(value, 'g', -1, 64)
}

func (e *exposition) histogram(name string, baseLabels []sampleLabel, h histogram, bounds int, boundLabels []string) {
	for j := 0; j < bounds; j++ {
		labels := append(append([]sampleLabel(nil), baseLabels...), sampleLabel{"le", boundLabels[j]})
		e.sample(name+"_bucket", labels, uintValue(h.buckets[j]))
	}
	infLabels := append(append([]sampleLabel(nil), baseLabels...), sampleLabel{"le", "+Inf"})
	e.sample(name+"_bucket", infLabels, uintValue(h.count))
	e.sample(name+"_sum", baseLabels, floatValue(h.sum))
	e.sample(name+"_count", baseLabels, uintValue(h.count))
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
		e.histogram("rbee_executor_job_duration_seconds", []sampleLabel{{"kind", kind}}, snapshot.Counters.jobDurations[i], existingHistogramBucketCount, existingHistogramBoundLabels[:])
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

	e.helpAndType("rbee_request_replay_terminal_total", "Deduplicated request admissions served from a terminal recorded outcome.", "counter")
	e.sample("rbee_request_replay_terminal_total", nil, uintValue(snapshot.Counters.requestReplayTerminal))

	e.helpAndType("rbee_request_replay_coalescing_total", "In-flight duplicate requests coalesced onto an existing accepted job.", "counter")
	e.sample("rbee_request_replay_coalescing_total", nil, uintValue(snapshot.Counters.requestReplayCoalesce))

	e.helpAndType("rbee_executor_completed_logical_commands_total", "Sum of committed completed logical-command prefixes for input jobs by exact request kind (wheel detents and incomplete commands excluded).", "counter")
	e.sample("rbee_executor_completed_logical_commands_total", []sampleLabel{{"kind", "command_single"}}, uintValue(snapshot.Counters.completedLogical[0]))
	e.sample("rbee_executor_completed_logical_commands_total", []sampleLabel{{"kind", "command_batch"}}, uintValue(snapshot.Counters.completedLogical[1]))

	e.helpAndType("rbee_executor_terminal_correlations_total", "Terminal executor jobs by exact job kind (actual request kind for single/batch), status and effect.", "counter")
	for i, kind := range jobKindNames {
		for j, status := range jobStatusNames {
			for k, effect := range jobEffectNames {
				e.sample("rbee_executor_terminal_correlations_total",
					[]sampleLabel{{"kind", kind}, {"status", status}, {"effect", effect}},
					uintValue(snapshot.Counters.terminalCorrelations[i][j][k]))
			}
		}
	}

	e.helpAndType("rbee_executor_waiting_jobs", "Waiting jobs by fixed job kind (reserved cleanup/maintenance are distinct from client queue capacity).", "gauge")
	for i, kind := range jobKindNames {
		e.sample("rbee_executor_waiting_jobs", []sampleLabel{{"kind", kind}}, intValue(snapshot.Runtime.QueueWaiting[i]))
	}

	e.helpAndType("rbee_outcome_registry_records", "Currently retained request outcome records (copied without purge or mutation).", "gauge")
	e.sample("rbee_outcome_registry_records", nil, intValue(snapshot.Runtime.OutcomeRecords))

	e.helpAndType("rbee_outcome_registry_capacity", "Configured request outcome registry record capacity.", "gauge")
	e.sample("rbee_outcome_registry_capacity", nil, intValue(snapshot.Runtime.OutcomeCapacity))

	e.helpAndType("rbee_executor_job_queue_wait_seconds", "Admission-to-start duration in seconds for started jobs by exact job kind.", "histogram")
	for i, kind := range jobKindNames {
		e.histogram("rbee_executor_job_queue_wait_seconds", []sampleLabel{{"kind", kind}}, snapshot.Counters.jobQueueWait[i], histogramBucketCount, extendedHistogramBoundLabels[:])
	}

	e.helpAndType("rbee_executor_job_admission_to_terminal_seconds", "Admission-to-authoritative-terminal latency in seconds for admitted jobs, including queued cancellation.", "histogram")
	for i, kind := range jobKindNames {
		e.histogram("rbee_executor_job_admission_to_terminal_seconds", []sampleLabel{{"kind", kind}}, snapshot.Counters.jobAdmissionTerminal[i], histogramBucketCount, extendedHistogramBoundLabels[:])
	}

	e.helpAndType("rbee_executor_job_worker_duration_seconds", "Actual start-to-native-worker-return duration in seconds for started jobs, observed once even after a fence.", "histogram")
	for i, kind := range jobKindNames {
		e.histogram("rbee_executor_job_worker_duration_seconds", []sampleLabel{{"kind", kind}}, snapshot.Counters.jobWorkerDuration[i], histogramBucketCount, extendedHistogramBoundLabels[:])
	}

	e.helpAndType("rbee_lease_ownership_state", "Current active lease ownership state (one-hot fixed state series).", "gauge")
	for i, state := range leaseOwnershipNames {
		value := 0
		if int(snapshot.Runtime.LeaseOwnership) == i {
			value = 1
		}
		e.sample("rbee_lease_ownership_state", []sampleLabel{{"state", state}}, intValue(value))
	}

	e.helpAndType("rbee_lease_operations_total", "Authoritative lease lifecycle events by fixed operation.", "counter")
	for i, operation := range leaseOperationNames {
		e.sample("rbee_lease_operations_total", []sampleLabel{{"operation", operation}}, uintValue(snapshot.Counters.leaseOperations[i]))
	}

	e.helpAndType("rbee_cleanup_outcomes_total", "Cleanup outcomes by fixed cleanup kind and physical/unconfirmed result.", "counter")
	for i, kind := range cleanupKindNames {
		for j, outcome := range cleanupOutcomeNames {
			e.sample("rbee_cleanup_outcomes_total",
				[]sampleLabel{{"kind", kind}, {"outcome", outcome}},
				uintValue(snapshot.Counters.cleanupOutcomes[i][j]))
		}
	}

	e.helpAndType("rbee_desktop_observation_known", "Whether a confirmed startup or periodic desktop observation timestamp is known (1 or 0).", "gauge")
	startupKnown := snapshot.Runtime.StartupProbeKnown && !snapshot.Runtime.StartupProbeSuccess.IsZero()
	periodicKnown := !snapshot.Runtime.LastProbeSuccess.IsZero()
	e.sample("rbee_desktop_observation_known", []sampleLabel{{"source", "startup"}}, boolValue(startupKnown))
	e.sample("rbee_desktop_observation_known", []sampleLabel{{"source", "periodic"}}, boolValue(periodicKnown))

	e.helpAndType("rbee_desktop_startup_probe_last_success_timestamp_seconds", "Unix timestamp of the last successful startup display probe (0 if none).", "gauge")
	startupTimestamp := 0.0
	if startupKnown {
		startupTimestamp = float64(snapshot.Runtime.StartupProbeSuccess.UnixNano()) / 1e9
	}
	e.sample("rbee_desktop_startup_probe_last_success_timestamp_seconds", nil, floatValue(startupTimestamp))

	e.helpAndType("rbee_desktop_startup_probe_age_seconds", "Age in seconds of the last successful startup display probe (0 if none).", "gauge")
	startupAge := 0.0
	if startupKnown && !now.IsZero() && !now.Before(snapshot.Runtime.StartupProbeSuccess) {
		startupAge = now.Sub(snapshot.Runtime.StartupProbeSuccess).Seconds()
	}
	e.sample("rbee_desktop_startup_probe_age_seconds", nil, floatValue(startupAge))

	e.helpAndType("rbee_desktop_probe_outcomes_total", "Started startup/periodic display observation outcomes by fixed source and result.", "counter")
	for i, source := range probeSourceNames {
		for j, result := range maintenanceResultNames {
			e.sample("rbee_desktop_probe_outcomes_total",
				[]sampleLabel{{"source", source}, {"result", result}},
				uintValue(snapshot.Counters.probeOutcomes[i][j]))
		}
	}

	e.helpAndType("rbee_desktop_probe_duration_seconds", "Startup/periodic display observation duration in seconds at authoritative terminal commit (started probes only).", "histogram")
	for i, source := range probeSourceNames {
		e.histogram("rbee_desktop_probe_duration_seconds", []sampleLabel{{"source", source}}, snapshot.Counters.probeDurations[i], histogramBucketCount, extendedHistogramBoundLabels[:])
	}

	e.helpAndType("rbee_http_requests_total", "HTTP requests handled by RBee by fixed route category and HTTP result status (not execution success or delivery confirmation).", "counter")
	for i, route := range httpRouteNames {
		for j, status := range httpStatusNames {
			e.sample("rbee_http_requests_total",
				[]sampleLabel{{"route", route}, {"status", status}},
				uintValue(snapshot.Server.httpRequests[i][j]))
		}
	}

	e.helpAndType("rbee_http_request_duration_seconds", "HTTP request handling duration in seconds by fixed route category (attempted response lifecycle, not client acknowledgement).", "histogram")
	for i, route := range httpRouteNames {
		e.histogram("rbee_http_request_duration_seconds", []sampleLabel{{"route", route}}, snapshot.Server.httpDurations[i], histogramBucketCount, extendedHistogramBoundLabels[:])
	}

	e.helpAndType("rbee_admission_denials_total", "Decisive pre-admission request rejections counted once by fixed stage and reason.", "counter")
	for i := 0; i < DenialKindCount; i++ {
		e.sample("rbee_admission_denials_total",
			[]sampleLabel{{"stage", denialStageNames[i]}, {"reason", denialReasonNames[i]}},
			uintValue(snapshot.Server.denials[i]))
	}

	e.helpAndType("rbee_handler_slots_in_use", "Currently acquired HTTP handler slots by fixed scope.", "gauge")
	for i, scope := range slotScopeNames {
		e.sample("rbee_handler_slots_in_use", []sampleLabel{{"scope", scope}}, uintValue(snapshot.Server.slotInUse[i]))
	}

	e.helpAndType("rbee_handler_slots_capacity", "Configured HTTP handler slot capacity by fixed scope.", "gauge")
	for i, scope := range slotScopeNames {
		e.sample("rbee_handler_slots_capacity", []sampleLabel{{"scope", scope}}, uintValue(snapshot.Server.slotCapacity[i]))
	}

	if e.b.Len() > MaxPayloadBytes {
		return nil, fmt.Errorf("metrics payload exceeds %d bytes", MaxPayloadBytes)
	}
	return e.b.Bytes(), nil
}
