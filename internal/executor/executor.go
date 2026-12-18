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

// Package executor owns all native desktop calls for one desktop. It provides
// a bounded FIFO queue, one serial worker, an absolute whole-job deadline and
// fail-closed fault handling when a native call cannot be confirmed.
package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/pkg/api"
)

// State is the executor lifecycle state.
type State string

const (
	StateStarting State = "starting"
	StateReady    State = "ready"
	StateDraining State = "draining"
	StateFaulted  State = "faulted"
)

// Status is the terminal result of a job.
type Status string

const (
	StatusCompleted   Status = "completed"
	StatusFailed      Status = "failed"
	StatusTimeout     Status = "timeout"
	StatusCancelled   Status = "cancelled"
	StatusUnavailable Status = "unavailable"
)

// CancellationGrace bounds cooperative cancellation of an active native call.
const CancellationGrace = 100 * time.Millisecond

const cancelGrace = CancellationGrace

// Effect classifies whether native side effects may have occurred.
type Effect string

const (
	EffectNotStarted Effect = "not_started"
	EffectDispatched Effect = "dispatched"
	EffectPartial    Effect = "partial"
	EffectUnknown    Effect = "unknown"
)

type preDispatchError struct {
	err           error
	afterDispatch bool
}

func (e *preDispatchError) Error() string { return e.err.Error() }
func (e *preDispatchError) Unwrap() error { return e.err }

// Outcome is the internal, non-wire result of a job.
type Outcome struct {
	Status          Status
	Effect          Effect
	Completed       int
	Total           int
	FailedIndex     int
	Err             error
	Info            desktop.Info
	Focus           *desktop.FocusObservation
	FocusToken      string
	Replayed        bool
	RequestID       string
	InstanceID      string
	LeaseID         string
	LeaseGeneration uint64
}

var (
	// ErrQueueFull reports that the bounded waiting queue is full.
	ErrQueueFull = errors.New("executor queue full")
	// ErrUnavailable reports that the executor cannot accept jobs.
	ErrUnavailable = errors.New("executor unavailable")
	// ErrShuttingDown reports that shutdown has begun.
	ErrShuttingDown = errors.New("executor shutting down")
	// ErrExecutionTimeout reports that a job's absolute deadline expired.
	ErrExecutionTimeout = errors.New("execution timeout")
)

// Config configures one executor.
type Config struct {
	QueueCapacity      int
	CommandTimeout     time.Duration
	DesktopID          string
	LeaseDuration      time.Duration
	CleanupTimeout     time.Duration
	OutcomeRetention   time.Duration
	OutcomeCapacity    int
	MaxScrollMagnitude int
	ProbeInterval      time.Duration
	Logger             *slog.Logger
	// Now optionally supplies the executor clock for deterministic tests.
	// Nil preserves the production time.Now clock.
	Now func() time.Time
}

// Snapshot is a point-in-time executor state for tests and diagnostics.
type Snapshot struct {
	State             State
	QueueLen          int
	QueuePeak         int
	QueueCapacity     int
	Active            bool
	Geometry          desktop.Info
	GeometryLoaded    bool
	LeaseID           string
	LeaseState        LeaseState
	LeaseGeneration   uint64
	ProbeInterval     time.Duration
	LastProbeSuccess  time.Time
	MaintenanceActive bool
}

type job struct {
	ctx                    context.Context
	commands               []api.Command
	principalID            string
	leaseID                string
	leaseGeneration        uint64
	request                *requestRecord
	requestID              string
	probe                  bool
	geometry               bool
	focus                  bool
	maintenance            bool
	maintenanceStopped     bool
	cleanup                bool
	cleanupLeaseID         string
	cleanupGeneration      uint64
	cleanupUnconfirmed     bool
	cleanupDeadlineExpired bool
	cleanupLateRecorded    bool
	done                   chan struct{}
	outcome                Outcome
	committed              bool
	cancelled              bool
	started                bool
	startedAt              time.Time
	admittedAt             time.Time
	workerReturned         bool
	progress               int
	cancel                 context.CancelFunc
	requestKind            string
}

// Executor serialises native work for one desktop.
type Executor struct {
	backend desktop.Backend

	mu             sync.Mutex
	cond           *sync.Cond
	queue          []*job
	queueCapacity  int
	state          State
	active         *job
	geometry       desktop.Info
	geometrySet    bool
	workerDone     chan struct{}
	probeRequested bool
	cleanupPending bool
	cleanupRunning bool
	cleanupDone    bool
	cleanupErr     error
	cleanupJob     *job

	commandTimeout     time.Duration
	desktopID          string
	leaseDuration      time.Duration
	cleanupTimeout     time.Duration
	maxScrollMagnitude int
	instanceID         string
	focusObserver      desktop.FocusObserver
	focusKey           [32]byte
	focusRevision      uint64
	focusObserved      bool
	focusState         desktop.FocusState
	focusInfo          desktop.Info
	focusWindowID      uint32
	focusBounds        desktop.Rect
	focusToken         string
	lease              *leaseRecord
	leaseTimer         *time.Timer
	leaseGeneration    uint64
	releasedLeases     map[string]Lease
	releasedOrder      []string
	outcomeRetention   time.Duration
	outcomeCapacity    int
	requests           map[requestKey]*requestRecord
	now                func() time.Time

	metrics              *metrics.Collector
	logger               *slog.Logger
	probeInterval        time.Duration
	queuePeak            int
	maintenanceJob       *job
	maintenanceStop      chan struct{}
	maintenanceDone      chan struct{}
	maintenanceStopOne   sync.Once
	lastProbeSuccess     time.Time
	startupProbeKnown    bool
	lastStartupProbe     time.Time
	lifecycleEvents      chan lifecycleEvent
	lifecycleStop        chan struct{}
	lifecycleDone        chan struct{}
	lifecycleStopOnce    sync.Once
	maintenanceCommitBar func()
}

// New validates its dependencies and starts the serial worker.
func New(backend desktop.Backend, cfg Config) (*Executor, error) {
	if backend == nil {
		return nil, fmt.Errorf("nil desktop backend")
	}
	if cfg.QueueCapacity < 1 {
		return nil, fmt.Errorf("queue capacity must be positive")
	}
	if cfg.CommandTimeout <= 0 {
		return nil, fmt.Errorf("command timeout must be positive")
	}
	if strings.TrimSpace(cfg.DesktopID) == "" {
		return nil, fmt.Errorf("desktop id must not be empty")
	}
	if cfg.LeaseDuration <= 0 {
		return nil, fmt.Errorf("lease duration must be positive")
	}
	if cfg.CleanupTimeout <= 0 {
		return nil, fmt.Errorf("cleanup timeout must be positive")
	}
	if cfg.OutcomeRetention <= 0 {
		return nil, fmt.Errorf("outcome retention must be positive")
	}
	if cfg.OutcomeCapacity < 1 {
		return nil, fmt.Errorf("outcome capacity must be positive")
	}
	if cfg.ProbeInterval < 0 {
		return nil, fmt.Errorf("probe interval must not be negative")
	}
	instanceID, err := randomHex(16)
	if err != nil {
		return nil, fmt.Errorf("generate instance id: %w", err)
	}
	focusKey, err := generateFocusKey()
	if err != nil {
		return nil, fmt.Errorf("generate focus token key: %w", err)
	}
	now := time.Now
	if cfg.Now != nil {
		now = cfg.Now
	}
	focusObserver, _ := backend.(desktop.FocusObserver)

	e := &Executor{
		backend:            backend,
		queueCapacity:      cfg.QueueCapacity,
		state:              StateStarting,
		workerDone:         make(chan struct{}),
		commandTimeout:     cfg.CommandTimeout,
		desktopID:          cfg.DesktopID,
		leaseDuration:      cfg.LeaseDuration,
		cleanupTimeout:     cfg.CleanupTimeout,
		maxScrollMagnitude: api.EffectiveScrollLimit(cfg.MaxScrollMagnitude),
		instanceID:         instanceID,
		focusObserver:      focusObserver,
		focusKey:           focusKey,
		releasedLeases:     make(map[string]Lease),
		outcomeRetention:   cfg.OutcomeRetention,
		outcomeCapacity:    cfg.OutcomeCapacity,
		requests:           make(map[requestKey]*requestRecord),
		now:                now,
		metrics:            metrics.NewCollector(),
		logger:             cfg.Logger,
		probeInterval:      cfg.ProbeInterval,
		maintenanceStop:    make(chan struct{}),
		maintenanceDone:    make(chan struct{}),
		lifecycleStop:      make(chan struct{}),
		lifecycleDone:      make(chan struct{}),
	}
	if cfg.Logger != nil {
		e.lifecycleEvents = make(chan lifecycleEvent, lifecycleEventBuffer)
	}
	e.cond = sync.NewCond(&e.mu)
	e.startLifecycleLogger()
	go e.worker()
	if cfg.ProbeInterval > 0 {
		go e.maintenanceLoop()
	} else {
		close(e.maintenanceDone)
	}
	return e, nil
}

// Probe runs the initial desktop probe on the serial worker and becomes ready
// only when it succeeds.
func (e *Executor) Probe(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("probe: nil context")
	}
	j := &job{ctx: ctx, probe: true, done: make(chan struct{})}

	e.mu.Lock()
	if e.state != StateStarting || e.probeRequested {
		e.mu.Unlock()
		return ErrUnavailable
	}
	e.probeRequested = true
	e.queue = append(e.queue, j)
	e.recordJobAdmittedLocked(j)
	e.cond.Signal()
	e.mu.Unlock()

	select {
	case <-j.done:
		outcome := j.outcome
		if outcome.Status == StatusCompleted && outcome.Err == nil {
			return nil
		}
		if outcome.Err != nil {
			return outcome.Err
		}
		return ErrUnavailable
	case <-ctx.Done():
		e.cancelQueuedOrActive(j, ctx.Err())
		return ctx.Err()
	}
}

// WorkCharger reserves server-side work admission for one accepted job. It is
// invoked exactly once, under the executor lock, after deduplication, lease,
// queue and capacity checks have passed, and immediately before the job is
// enqueued. Returning an error rejects the job without charging any budget.
type WorkCharger func(work int) error

// Geometry reads the live display geometry through the serial worker. It does
// not require a desktop lease and cannot overlap a command or probe.
func (e *Executor) Geometry(ctx context.Context) (desktop.Info, error) {
	return e.runGeometryJob(ctx, nil)
}

// GeometryWithCharge reads live geometry after atomically reserving one work
// unit. The charge is skipped when the read is rejected before admission.
func (e *Executor) GeometryWithCharge(ctx context.Context, charge WorkCharger) (desktop.Info, error) {
	return e.runGeometryJob(ctx, charge)
}

func (e *Executor) runGeometryJob(ctx context.Context, charge WorkCharger) (desktop.Info, error) {
	if ctx == nil {
		return desktop.Info{}, fmt.Errorf("geometry: nil context")
	}
	if err := ctx.Err(); err != nil {
		return desktop.Info{}, wrapAdmission(err)
	}
	jobCtx, cancel := context.WithTimeout(ctx, e.commandTimeout)
	j := &job{ctx: jobCtx, geometry: true, done: make(chan struct{}), cancel: cancel}

	e.mu.Lock()
	state := e.state
	if state != StateReady || e.cleanupPending || e.cleanupRunning ||
		(e.lease != nil && e.lease.State == LeaseStateReleasing) {
		e.mu.Unlock()
		cancel()
		if state == StateDraining {
			return desktop.Info{}, wrapAdmission(ErrShuttingDown)
		}
		return desktop.Info{}, wrapAdmission(ErrUnavailable)
	}
	if len(e.queue) >= e.queueCapacity {
		e.mu.Unlock()
		cancel()
		return desktop.Info{}, wrapAdmission(ErrQueueFull)
	}
	if err := jobCtx.Err(); err != nil {
		e.mu.Unlock()
		cancel()
		return desktop.Info{}, wrapAdmission(err)
	}
	if charge != nil {
		if err := charge(1); err != nil {
			e.mu.Unlock()
			cancel()
			return desktop.Info{}, wrapAdmission(err)
		}
		e.metrics.WorkUnitsAdmitted(metrics.WorkGeometry, 1)
	}
	e.queue = append(e.queue, j)
	e.recordJobAdmittedLocked(j)
	e.cond.Signal()
	e.mu.Unlock()

	select {
	case <-j.done:
		cancel()
		if j.outcome.Status == StatusCompleted {
			return j.outcome.Info, nil
		}
		return desktop.Info{}, geometryError(j.outcome, jobCtx)
	case <-jobCtx.Done():
		e.cancelQueuedOrActive(j, jobCtx.Err())
		<-j.done
		cancel()
		if j.outcome.Status == StatusCompleted {
			return j.outcome.Info, nil
		}
		return desktop.Info{}, geometryError(j.outcome, jobCtx)
	}
}

func geometryError(outcome Outcome, ctx context.Context) error {
	switch outcome.Status {
	case StatusUnavailable:
		return ErrUnavailable
	case StatusTimeout:
		return ErrExecutionTimeout
	case StatusCancelled:
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	default:
		if outcome.Err != nil {
			return outcome.Err
		}
		return ErrUnavailable
	}
}

// Submit admits one validated job. The queue capacity counts waiting jobs and
// excludes the active one. A returned error means no native call was made for
// this job.
func (e *Executor) SubmitLease(ctx context.Context, commands []api.Command, principalID, leaseID string) (Outcome, error) {
	return e.SubmitLeaseRequest(ctx, commands, principalID, leaseID, RequestMeta{})
}

// SubmitLeaseRequestWithCharge admits one identified job after atomically
// reserving its work budget. Deduplication, lease, queue and capacity checks
// run before the charge, so a replay or rejected submission never consumes
// native-work budget.
func (e *Executor) SubmitLeaseRequestWithCharge(ctx context.Context, commands []api.Command, principalID, leaseID string, meta RequestMeta, charge WorkCharger) (Outcome, error) {
	return e.submitLeaseRequest(ctx, commands, principalID, leaseID, meta, charge)
}

func (e *Executor) cancelQueuedOrActive(j *job, cause error) {
	e.mu.Lock()
	if j.committed {
		e.mu.Unlock()
		return
	}
	if !j.started {
		if e.removeQueuedLocked(j) {
			j.cancelled = true
			e.cond.Broadcast()
			// The caller's context is authoritative when it is already done:
			// a child job context may not have observed parent cancellation
			// yet. Fall back to the job context when no cause is supplied.
			jobErr := j.ctx.Err()
			if cause == nil {
				cause = jobErr
			}
			status := StatusCancelled
			if errors.Is(cause, context.DeadlineExceeded) || errors.Is(jobErr, context.DeadlineExceeded) {
				status = StatusTimeout
			}
			outcome := Outcome{
				Status:      status,
				Effect:      EffectNotStarted,
				Total:       len(j.commands),
				FailedIndex: -1,
				Err:         cause,
			}
			e.commitJobLocked(j, outcome)
			e.mu.Unlock()
			return
		}
		e.mu.Unlock()
		return
	}
	cancel := j.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	time.AfterFunc(cancelGrace, func() {
		e.fenceJob(j, StatusCancelled, EffectUnknown, context.Canceled)
	})
}

func (e *Executor) removeQueuedLocked(j *job) bool {
	for i, queued := range e.queue {
		if queued == j {
			e.queue = append(e.queue[:i], e.queue[i+1:]...)
			return true
		}
	}
	return false
}

// Ready reports whether the executor can accept jobs.
func (e *Executor) Ready() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state == StateReady
}

// InstanceID returns the process-local executor identity.
func (e *Executor) InstanceID() string { return e.instanceID }

// DesktopID returns the configured desktop identity.
func (e *Executor) DesktopID() string { return e.desktopID }

// Snapshot returns the current state.
func (e *Executor) Snapshot() Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	snapshot := Snapshot{
		State:             e.state,
		QueueLen:          len(e.queue),
		QueuePeak:         e.queuePeak,
		QueueCapacity:     e.queueCapacity,
		Active:            e.active != nil,
		Geometry:          e.geometry,
		GeometryLoaded:    e.geometrySet,
		ProbeInterval:     e.probeInterval,
		LastProbeSuccess:  e.lastProbeSuccess,
		MaintenanceActive: e.maintenanceJob != nil,
	}
	if e.lease != nil {
		snapshot.LeaseID = e.lease.ID
		snapshot.LeaseState = e.lease.State
		snapshot.LeaseGeneration = e.lease.Generation
	}
	return snapshot
}

func (e *Executor) currentTime() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

func nonNegativeDuration(duration time.Duration) time.Duration {
	if duration < 0 {
		return 0
	}
	return duration
}

// MetricsSnapshot copies fixed runtime gauges and counter state. The caller
// renders and writes exposition bytes only after this method has released the
// executor mutex, so no executor lock is held during response I/O.
func (e *Executor) MetricsSnapshot() metrics.Snapshot {
	e.mu.Lock()
	now := e.currentTime()
	var waiting [metrics.JobKindCount]int
	for _, queued := range e.queue {
		kind := e.jobKindExactForJob(queued)
		if int(kind) >= 0 && int(kind) < len(waiting) {
			waiting[kind]++
		}
	}
	ownership := metrics.LeaseOwnershipNone
	if e.lease != nil {
		switch e.lease.State {
		case LeaseStateLeased:
			ownership = metrics.LeaseOwnershipLeased
		case LeaseStateReleasing:
			ownership = metrics.LeaseOwnershipReleasing
		case LeaseStateFailed:
			ownership = metrics.LeaseOwnershipFailed
		default:
			ownership = metrics.LeaseOwnershipNone
		}
	}
	snapshot := metrics.Snapshot{
		Runtime: metrics.Runtime{
			State:               string(e.state),
			Ready:               e.state == StateReady,
			Faulted:             e.state == StateFaulted,
			QueueDepth:          len(e.queue),
			QueueCapacity:       e.queueCapacity,
			QueuePeak:           e.queuePeak,
			QueueWaiting:        waiting,
			ActiveJob:           e.active != nil,
			LeaseActive:         e.lease != nil,
			LeaseOwnership:      ownership,
			GeometryLoaded:      e.geometrySet,
			ProbeInterval:       e.probeInterval,
			LastProbeSuccess:    e.lastProbeSuccess,
			StartupProbeKnown:   e.startupProbeKnown,
			StartupProbeSuccess: e.lastStartupProbe,
			OutcomeRecords:      len(e.requests),
			OutcomeCapacity:     e.outcomeCapacity,
			Now:                 now,
		},
		Counters: e.metrics.Snapshot(),
	}
	e.mu.Unlock()
	return snapshot
}

// jobKindForJob preserves the historical legacy classifier used by existing
// metric families (command count for single vs batch).
func (e *Executor) jobKindForJob(j *job) metrics.JobKind {
	switch {
	case j == nil:
		return metrics.JobCommandSingle
	case j.cleanup:
		return metrics.JobCleanup
	case j.maintenance:
		return metrics.JobMaintenanceProbe
	case j.probe:
		return metrics.JobStartupProbe
	case j.geometry:
		return metrics.JobGeometry
	case j.focus:
		return metrics.JobFocus
	case len(j.commands) == 1:
		return metrics.JobCommandSingle
	default:
		return metrics.JobCommandBatch
	}
}

func requestKindIsBatch(kind string) bool {
	return kind == api.RequestKindBatch || kind == api.RequestKindV2Batch
}

func requestKindIsSingle(kind string) bool {
	return kind == api.RequestKindSingle || kind == api.RequestKindV2Single
}

// jobKindExactForJob classifies command jobs by their actual request kind
// (including a one-command HTTP batch), falling back to command count only for
// direct executor submissions with no request kind.
func (e *Executor) jobKindExactForJob(j *job) metrics.JobKind {
	switch {
	case j == nil:
		return metrics.JobCommandSingle
	case j.cleanup:
		return metrics.JobCleanup
	case j.maintenance:
		return metrics.JobMaintenanceProbe
	case j.probe:
		return metrics.JobStartupProbe
	case j.geometry:
		return metrics.JobGeometry
	case j.focus:
		return metrics.JobFocus
	case requestKindIsBatch(j.requestKind):
		return metrics.JobCommandBatch
	case requestKindIsSingle(j.requestKind):
		return metrics.JobCommandSingle
	case len(j.commands) == 1:
		return metrics.JobCommandSingle
	default:
		return metrics.JobCommandBatch
	}
}

func isInputJob(j *job) bool {
	if j == nil {
		return false
	}
	return !j.cleanup && !j.maintenance && !j.probe && !j.geometry && !j.focus
}

func probeSourceForJob(j *job) (metrics.ProbeSource, bool) {
	if j == nil {
		return 0, false
	}
	switch {
	case j.probe:
		return metrics.ProbeSourceStartup, true
	case j.maintenance:
		return metrics.ProbeSourcePeriodic, true
	default:
		return 0, false
	}
}

func probeResultForStatus(status Status) metrics.MaintenanceResult {
	switch status {
	case StatusCompleted:
		return metrics.MaintenanceResultSuccess
	case StatusTimeout:
		return metrics.MaintenanceResultTimeout
	case StatusCancelled:
		return metrics.MaintenanceResultCancelled
	default:
		return metrics.MaintenanceResultFailure
	}
}

func commandWorkKind(commandCount int) metrics.WorkKind {
	if commandCount == 1 {
		return metrics.WorkCommandSingle
	}
	return metrics.WorkCommandBatch
}

func jobStatusMetric(status Status) metrics.JobStatus {
	switch status {
	case StatusCompleted:
		return metrics.JobStatusCompleted
	case StatusFailed:
		return metrics.JobStatusFailed
	case StatusTimeout:
		return metrics.JobStatusTimeout
	case StatusCancelled:
		return metrics.JobStatusCancelled
	case StatusUnavailable:
		return metrics.JobStatusUnavailable
	default:
		return metrics.JobStatusFailed
	}
}

func jobEffectMetric(effect Effect) metrics.JobEffect {
	switch effect {
	case EffectNotStarted:
		return metrics.JobEffectNotStarted
	case EffectDispatched:
		return metrics.JobEffectDispatched
	case EffectPartial:
		return metrics.JobEffectPartial
	case EffectUnknown:
		return metrics.JobEffectUnknown
	default:
		return metrics.JobEffectUnknown
	}
}

func leaseStateMetric(state LeaseState) (metrics.LeaseState, bool) {
	switch state {
	case LeaseStateLeased:
		return metrics.LeaseStateLeased, true
	case LeaseStateReleasing:
		return metrics.LeaseStateReleasing, true
	case LeaseStateReleased:
		return metrics.LeaseStateReleased, true
	case LeaseStateFailed:
		return metrics.LeaseStateFailed, true
	default:
		return 0, false
	}
}

func (e *Executor) recordJobAdmittedLocked(j *job) {
	if len(e.queue) > e.queuePeak {
		e.queuePeak = len(e.queue)
	}
	if j.admittedAt.IsZero() {
		j.admittedAt = e.currentTime()
	}
	e.metrics.JobAdmitted(e.jobKindForJob(j))
}

func (e *Executor) markJobStartedLocked(j *job) {
	j.started = true
	j.startedAt = e.currentTime()
	if !j.admittedAt.IsZero() {
		e.metrics.JobQueueWait(e.jobKindExactForJob(j), nonNegativeDuration(j.startedAt.Sub(j.admittedAt)))
	}
}

func (e *Executor) recordWorkerReturnLocked(j *job, returnedAt time.Time) {
	if j == nil || j.workerReturned {
		return
	}
	j.workerReturned = true
	if !j.startedAt.IsZero() {
		e.metrics.JobWorkerDuration(e.jobKindExactForJob(j), nonNegativeDuration(returnedAt.Sub(j.startedAt)))
	}
}

func (e *Executor) transitionStateLocked(next State, reason string) {
	if e.state == next {
		return
	}
	from := e.state
	e.state = next
	e.enqueueLifecycleEventLocked(from, next, reason)
}

func (e *Executor) transitionLeaseStateLocked(lease *leaseRecord, next LeaseState) {
	if lease == nil || lease.State == next {
		return
	}
	lease.State = next
	if state, ok := leaseStateMetric(next); ok {
		e.metrics.LeaseTransition(state)
	}
}

// BeginShutdown stops admission, cancels queued jobs and leaves the active job
// to finish or fault. It does not wait for the worker.
func (e *Executor) BeginShutdown() {
	e.mu.Lock()
	if e.state == StateStarting || e.state == StateReady {
		e.transitionStateLocked(StateDraining, "shutdown_requested")
	}
	if e.leaseTimer != nil {
		e.leaseTimer.Stop()
		e.leaseTimer = nil
	}
	var active *job
	if e.state != StateFaulted {
		if e.lease != nil {
			if e.lease.State == LeaseStateLeased {
				e.transitionLeaseStateLocked(e.lease, LeaseStateReleasing)
				e.metrics.LeaseOperation(metrics.LeaseOpReleaseInitiated)
				active = e.active
				e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrShuttingDown)
				e.enqueueCleanupLocked(e.lease.ID, e.lease.Generation)
			} else if e.lease.State == LeaseStateReleasing && e.cleanupJob == nil {
				active = e.active
				e.enqueueCleanupLocked(e.lease.ID, e.lease.Generation)
			}
		} else if !e.cleanupDone && (e.cleanupJob == nil || e.cleanupJob.committed) {
			e.enqueueCleanupLocked("", 0)
		}
		if e.active != nil && e.active.maintenance && active == nil {
			active = e.active
		}
		if active != nil && active.maintenance {
			active.maintenanceStopped = true
		}
	}
	e.stopMaintenance()
	e.cond.Broadcast()
	e.mu.Unlock()

	if active != nil && active.cancel != nil {
		active.cancel()
	}
}

// Wait waits for the native worker to terminate or for the context deadline.
// Cleanup jobs execute on the same worker, so worker termination implies that
// no cleanup, geometry, probe or command call remains active.
func (e *Executor) Wait(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("wait: nil context")
	}
	waitChan := func(done <-chan struct{}) error {
		select {
		case <-done:
			return nil
		default:
		}
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := waitChan(e.workerDone); err != nil {
		return err
	}
	if err := waitChan(e.maintenanceDone); err != nil {
		return err
	}
	e.flushLifecycle(ctx)
	return nil
}

func (e *Executor) stopMaintenance() {
	if e.maintenanceStop == nil {
		return
	}
	e.maintenanceStopOne.Do(func() {
		close(e.maintenanceStop)
	})
}

// Cleanup reports the result of the cleanup job that BeginShutdown enqueued on
// the serial worker. It never calls the backend directly.
func (e *Executor) Cleanup(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("cleanup: nil context")
	}
	e.mu.Lock()
	state := e.state
	done := e.cleanupDone
	err := e.cleanupErr
	e.mu.Unlock()
	if state == StateReady || state == StateStarting {
		return fmt.Errorf("executor cleanup requires shutdown")
	}
	select {
	case <-e.workerDone:
	default:
		return fmt.Errorf("executor worker is still active")
	}
	if !done {
		return fmt.Errorf("executor cleanup was not confirmed")
	}
	return err
}

func (e *Executor) worker() {
	defer func() {
		e.stopMaintenance()
		e.stopLifecycleLogger()
		close(e.workerDone)
	}()

	for {
		e.mu.Lock()
		for len(e.queue) == 0 && (e.state == StateStarting || e.state == StateReady) {
			e.cond.Wait()
		}
		if e.state == StateFaulted {
			e.failPendingCleanupLocked(ErrUnavailable)
			e.mu.Unlock()
			return
		}
		if len(e.queue) == 0 {
			e.mu.Unlock()
			return
		}

		j := e.queue[0]
		e.queue = e.queue[1:]
		if j.cleanup {
			e.markJobStartedLocked(j)
			e.active = j
			e.cleanupPending = false
			e.cleanupRunning = true
			e.mu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), e.cleanupTimeout)
			cleanupErr := e.backend.Cleanup(ctx)
			deadlineExpired := false
			if cleanupCtxErr := ctx.Err(); cleanupCtxErr != nil &&
				(cleanupErr == nil || errors.Is(cleanupErr, context.DeadlineExceeded)) {
				deadlineExpired = true
				if cleanupErr == nil {
					cleanupErr = cleanupCtxErr
				}
			}
			returnedAt := e.currentTime()
			cancel()

			e.mu.Lock()
			j.cleanupDeadlineExpired = deadlineExpired
			e.recordWorkerReturnLocked(j, returnedAt)
			e.finishCleanupLocked(j, cleanupErr)
			e.active = nil
			e.cond.Broadcast()
			e.mu.Unlock()
			continue
		}
		if j.cancelled || j.ctx.Err() != nil {
			status := StatusCancelled
			if errors.Is(j.ctx.Err(), context.DeadlineExceeded) {
				status = StatusTimeout
			}
			outcome := Outcome{Status: status, Effect: EffectNotStarted, Total: len(j.commands), FailedIndex: -1, Err: j.ctx.Err()}
			e.commitJobLocked(j, outcome)
			e.mu.Unlock()
			continue
		}
		if (j.focus || j.maintenance) && (e.state != StateReady || e.cleanupPending || e.cleanupRunning ||
			(e.lease != nil && e.lease.State == LeaseStateReleasing)) {
			errOut := ErrUnavailable
			if e.state == StateDraining {
				errOut = ErrShuttingDown
			}
			outcome := Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: errOut}
			e.commitJobLocked(j, outcome)
			e.mu.Unlock()
			continue
		}
		if !j.probe && !j.geometry && !j.focus && !j.maintenance && !j.cleanup && !e.leaseValidForJobLocked(j) {
			outcome := Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, Total: len(j.commands), FailedIndex: -1, Err: ErrLeaseExpired}
			e.commitJobLocked(j, outcome)
			e.mu.Unlock()
			continue
		}
		e.markJobStartedLocked(j)
		e.active = j
		e.mu.Unlock()

		outcome := e.runJob(j)
		returnedAt := e.currentTime()
		if j.maintenance && e.maintenanceCommitBar != nil {
			e.maintenanceCommitBar()
		}

		e.mu.Lock()
		e.recordWorkerReturnLocked(j, returnedAt)
		e.commitJobLocked(j, outcome)
		e.active = nil
		e.cond.Broadcast()
		e.mu.Unlock()
	}
}

func (e *Executor) runJob(j *job) Outcome {
	deadline, ok := j.ctx.Deadline()
	var timer *time.Timer
	if ok {
		timer = time.AfterFunc(time.Until(deadline), func() {
			e.fenceJob(j, StatusTimeout, EffectUnknown, ErrExecutionTimeout)
		})
		defer timer.Stop()
	}

	if j.focus {
		if e.focusObserver == nil {
			return Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: desktop.ErrUnsupported}
		}
		obs, err := e.focusObserver.ObserveFocus(j.ctx)
		if err != nil {
			if errors.Is(err, desktop.ErrUnavailable) {
				e.faultWithReason(metrics.FaultDisplayUnavailable)
				return Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
			}
			status := StatusFailed
			if errors.Is(err, context.DeadlineExceeded) {
				status = StatusTimeout
			} else if errors.Is(err, context.Canceled) {
				status = StatusCancelled
			}
			return Outcome{Status: status, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		if err := j.ctx.Err(); err != nil {
			status := StatusCancelled
			if errors.Is(err, context.DeadlineExceeded) {
				status = StatusTimeout
			}
			return Outcome{Status: status, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		e.mu.Lock()
		if e.state != StateReady || e.cleanupPending || e.cleanupRunning ||
			(e.lease != nil && e.lease.State == LeaseStateReleasing) {
			state := e.state
			e.mu.Unlock()
			if state == StateDraining {
				return Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: ErrShuttingDown}
			}
			return Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: ErrUnavailable}
		}
		e.mu.Unlock()
		return Outcome{Status: StatusCompleted, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Focus: &obs}
	}

	if j.geometry {
		info, err := e.backend.Info(j.ctx)
		if err != nil {
			if errors.Is(err, desktop.ErrUnavailable) {
				e.faultWithReason(metrics.FaultDisplayUnavailable)
				return Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
			}
			status := StatusFailed
			if errors.Is(err, context.DeadlineExceeded) {
				status = StatusTimeout
			} else if errors.Is(err, context.Canceled) {
				status = StatusCancelled
			}
			return Outcome{Status: status, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		if err := j.ctx.Err(); err != nil {
			status := StatusCancelled
			if errors.Is(err, context.DeadlineExceeded) {
				status = StatusTimeout
			}
			return Outcome{Status: status, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		e.mu.Lock()
		if !j.committed && e.active == j {
			e.geometry = info
			e.geometrySet = true
		}
		e.mu.Unlock()
		return Outcome{Status: StatusCompleted, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Info: info}
	}

	if j.maintenance {
		return e.runMaintenanceProbe(j)
	}

	if j.probe {
		info, err := e.backend.Info(j.ctx)
		if err != nil {
			e.faultWithReason(metrics.FaultStartupProbeFailure)
			return Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		if err := j.ctx.Err(); err != nil {
			e.faultWithReason(metrics.FaultStartupProbeFailure)
			return Outcome{Status: StatusTimeout, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		if err := validateDesktopObservation(info); err != nil {
			e.faultWithReason(metrics.FaultStartupProbeFailure)
			return Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		e.mu.Lock()
		if e.state == StateStarting {
			e.geometry = info
			e.geometrySet = true
			e.startupProbeKnown = true
			e.lastStartupProbe = e.currentTime()
			e.transitionStateLocked(StateReady, "startup_probe_succeeded")
			e.mu.Unlock()
			return Outcome{Status: StatusCompleted, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Info: info}
		}
		state := e.state
		e.mu.Unlock()
		if state == StateDraining {
			return Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: ErrShuttingDown}
		}
		return Outcome{Status: StatusTimeout, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: ErrExecutionTimeout}
	}

	outcome := Outcome{
		Status:      StatusCompleted,
		Effect:      EffectDispatched,
		Total:       len(j.commands),
		FailedIndex: -1,
	}
	for i, command := range j.commands {
		if err := j.ctx.Err(); err != nil {
			outcome.Completed = i
			outcome.FailedIndex = i
			outcome.Err = err
			if i == 0 {
				outcome.Effect = EffectNotStarted
			} else {
				outcome.Effect = EffectPartial
			}
			if errors.Is(err, context.DeadlineExceeded) {
				outcome.Status = StatusTimeout
			} else {
				outcome.Status = StatusCancelled
			}
			e.recordProgress(j, i)
			return outcome
		}
		if !e.jobLeaseValid(j) {
			outcome.Status = StatusUnavailable
			outcome.Completed = i
			outcome.FailedIndex = i
			outcome.Err = ErrLeaseExpired
			if i == 0 {
				outcome.Effect = EffectNotStarted
			} else {
				outcome.Effect = EffectPartial
			}
			e.recordProgress(j, i)
			return outcome
		}

		dispatched, err := e.executeCommand(j, command)
		if err != nil {
			var preDispatch *preDispatchError
			if errors.As(err, &preDispatch) {
				outcome.Completed = i
				outcome.FailedIndex = i
				outcome.Err = preDispatch.err
				if preDispatch.afterDispatch || i > 0 {
					outcome.Effect = EffectPartial
				} else {
					outcome.Effect = EffectNotStarted
				}
				switch {
				case errors.Is(preDispatch.err, desktop.ErrUnavailable):
					e.faultWithReason(metrics.FaultDisplayUnavailable)
					outcome.Status = StatusUnavailable
				case errors.Is(preDispatch.err, ErrLeaseExpired), errors.Is(preDispatch.err, ErrUnavailable):
					outcome.Status = StatusUnavailable
				case errors.Is(preDispatch.err, context.DeadlineExceeded):
					outcome.Status = StatusTimeout
				case errors.Is(preDispatch.err, context.Canceled):
					outcome.Status = StatusCancelled
				default:
					outcome.Status = StatusFailed
				}
				e.recordProgress(j, i)
				return outcome
			}
			outcome.Completed = i
			outcome.FailedIndex = i
			outcome.Err = err
			unknownEffect := dispatched
			switch {
			case errors.Is(err, desktop.ErrUnavailable):
				e.faultWithReason(metrics.FaultDisplayUnavailable)
				outcome.Status = StatusUnavailable
			case errors.Is(err, desktop.ErrStaleGeometry), errors.Is(err, desktop.ErrStaleFocus), errors.Is(err, desktop.ErrInvalidInput), errors.Is(err, desktop.ErrUnsupported):
				outcome.Status = StatusFailed
			case errors.Is(err, desktop.ErrUncertain):
				e.faultWithReason(metrics.FaultNativeUncertain)
				outcome.Status = StatusFailed
				unknownEffect = true
			case errors.Is(err, context.Canceled):
				outcome.Status = StatusCancelled
				unknownEffect = true
			case errors.Is(err, context.DeadlineExceeded):
				outcome.Status = StatusTimeout
				unknownEffect = true
			default:
				outcome.Status = StatusFailed
				unknownEffect = true
			}
			if unknownEffect {
				outcome.Effect = EffectUnknown
			} else if i == 0 {
				outcome.Effect = EffectNotStarted
			} else {
				outcome.Effect = EffectPartial
			}
			e.recordProgress(j, i)
			return outcome
		}
		outcome.Completed = i + 1
		e.recordProgress(j, i+1)
	}
	return outcome
}

func (e *Executor) recordProgress(j *job, completed int) {
	e.mu.Lock()
	if e.active == j && completed > j.progress {
		j.progress = completed
	}
	e.mu.Unlock()
}

func (e *Executor) fenceJob(j *job, status Status, effect Effect, err error) {
	e.mu.Lock()
	if e.active != j || j.committed {
		e.mu.Unlock()
		return
	}
	progress := j.progress
	reason := metrics.FaultCancellationFence
	if errors.Is(err, ErrExecutionTimeout) || status == StatusTimeout {
		reason = metrics.FaultExecutionTimeout
	}
	if j.maintenance && errors.Is(err, ErrExecutionTimeout) {
		reason = metrics.FaultMaintenanceProbeTimeout
	}
	e.faultLocked(reason)
	outcome := Outcome{
		Status:      status,
		Effect:      effect,
		Completed:   progress,
		Total:       len(j.commands),
		FailedIndex: -1,
		Err:         err,
	}
	e.commitJobLocked(j, outcome)
	e.mu.Unlock()
}

func (e *Executor) faultWithReason(reason metrics.FaultReason) {
	e.mu.Lock()
	e.faultLocked(reason)
	e.mu.Unlock()
}

// faultLocked applies the single fault transition. The active native call, if
// any, is not cleared until the worker actually returns; its terminal outcome
// is committed separately by the fence or worker.
func (e *Executor) faultLocked(reason metrics.FaultReason) {
	if e.state == StateFaulted {
		return
	}
	e.transitionStateLocked(StateFaulted, metrics.FaultReasonName(reason))
	e.stopMaintenance()
	e.metrics.Fault(reason)
	if e.leaseTimer != nil {
		e.leaseTimer.Stop()
		e.leaseTimer = nil
	}
	if e.lease != nil {
		e.transitionLeaseStateLocked(e.lease, LeaseStateFailed)
		e.closeLeaseRequestsLocked(e.lease.ID, e.lease.Generation, e.now())
	}
	e.focusObserved = false
	e.focusState = desktop.FocusStateUnknown
	e.focusInfo = desktop.Info{}
	e.focusWindowID = 0
	e.focusBounds = desktop.Rect{}
	e.focusToken = ""
	e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrUnavailable)
	e.cond.Broadcast()
}

func (e *Executor) failPendingCleanupLocked(err error) {
	e.cleanupPending = false
	e.cleanupRunning = false
	e.cleanupDone = true
	if e.cleanupErr == nil {
		e.cleanupErr = err
	}
	leaseUnconfirmedRecorded := false
	for _, queued := range e.queue {
		if queued.cleanup {
			kind := cleanupKindForJob(queued)
			if !queued.cleanupUnconfirmed {
				queued.cleanupUnconfirmed = true
				e.metrics.CleanupOutcome(kind, metrics.CleanupOutcomeUnconfirmed)
			}
			if kind == metrics.CleanupKindLease && !leaseUnconfirmedRecorded {
				e.metrics.LeaseOperation(metrics.LeaseOpReleaseUnconfirmed)
				leaseUnconfirmedRecorded = true
			}
			e.commitJobLocked(queued, Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err})
		}
	}
	if !leaseUnconfirmedRecorded && e.lease != nil {
		e.metrics.CleanupOutcome(metrics.CleanupKindLease, metrics.CleanupOutcomeUnconfirmed)
		e.metrics.LeaseOperation(metrics.LeaseOpReleaseUnconfirmed)
	}
	e.queue = nil
	e.failLeaseLocked(LeaseStateFailed)
}

func (e *Executor) drainQueueLocked(status Status, effect Effect, err error) {
	remaining := e.queue[:0]
	for _, queued := range e.queue {
		if queued.cleanup {
			remaining = append(remaining, queued)
			continue
		}
		outcome := Outcome{Status: status, Effect: effect, Total: len(queued.commands), FailedIndex: -1, Err: err}
		e.commitJobLocked(queued, outcome)
	}
	e.queue = remaining
}

func (e *Executor) checkExpectedGeometry(j *job, command api.Command) error {
	if command.ExpectedGeneration == nil {
		return nil
	}
	info, err := e.backend.Info(j.ctx)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.geometry = info
	e.geometrySet = true
	e.mu.Unlock()
	if info.GeometryGeneration != *command.ExpectedGeneration {
		return fmt.Errorf("%w: expected %d, got %d", desktop.ErrStaleGeometry, *command.ExpectedGeneration, info.GeometryGeneration)
	}
	if command.RequiresGeometry() {
		target := desktop.Point{X: command.X, Y: command.Y}
		bounds := info.DisplayBounds
		if target.X < bounds.X || target.Y < bounds.Y ||
			target.X >= bounds.X+bounds.Width || target.Y >= bounds.Y+bounds.Height {
			return fmt.Errorf("%w: target %d,%d outside display", desktop.ErrInvalidInput, target.X, target.Y)
		}
	}
	return nil
}

// executeCommand runs one logical command. Before every native call it checks
// the job context and the originating lease generation. The boolean reports
// whether a native call already returned successfully.
func (e *Executor) executeCommand(j *job, command api.Command) (bool, error) {
	if command.HasPartialTarget() {
		return false, fmt.Errorf("%w: target requires both x and y", desktop.ErrInvalidInput)
	}
	hasFocusGuard := command.HasExpectedFocus()
	if hasFocusGuard {
		if err := command.ValidateV2WithLimits(api.Limits{MaxScrollMagnitude: e.maxScrollMagnitude}); err != nil {
			return false, &preDispatchError{err: err}
		}
	}
	checkJobState := func() error {
		if err := j.ctx.Err(); err != nil {
			return err
		}
		if !e.jobLeaseValid(j) {
			return ErrLeaseExpired
		}
		return nil
	}
	check := func() error {
		if err := checkJobState(); err != nil {
			return err
		}
		if err := e.checkExpectedGeometry(j, command); err != nil {
			return err
		}
		if hasFocusGuard {
			if err := e.checkFocusGuard(j, command, checkJobState); err != nil {
				return err
			}
		}
		// The generation/focus checks perform blocking native reads. A release,
		// expiry or cancellation may occur while a call is in flight, so the job
		// state must be rechecked before any input.
		return checkJobState()
	}
	if err := check(); err != nil {
		return false, &preDispatchError{err: err}
	}
	switch command.Action {
	case api.ActionMoveMouse:
		return false, e.backend.Move(j.ctx, desktop.Point{X: command.X, Y: command.Y})
	case api.ActionClick:
		if command.HasTarget() {
			if err := e.backend.Move(j.ctx, desktop.Point{X: command.X, Y: command.Y}); err != nil {
				return false, err
			}
			if err := check(); err != nil {
				return true, &preDispatchError{err: err, afterDispatch: true}
			}
			return true, e.backend.Click(j.ctx, desktop.ButtonLeft)
		}
		return false, e.backend.Click(j.ctx, desktop.ButtonLeft)
	case api.ActionRightClick:
		if command.HasTarget() {
			if err := e.backend.Move(j.ctx, desktop.Point{X: command.X, Y: command.Y}); err != nil {
				return false, err
			}
			if err := check(); err != nil {
				return true, &preDispatchError{err: err, afterDispatch: true}
			}
			return true, e.backend.Click(j.ctx, desktop.ButtonRight)
		}
		return false, e.backend.Click(j.ctx, desktop.ButtonRight)
	case api.ActionScroll:
		return e.executeScroll(j, command, checkJobState)
	case api.ActionType:
		return false, e.backend.Type(j.ctx, command.Value)
	case api.ActionKeyTap:
		return false, e.backend.KeyTap(j.ctx, command.Value)
	default:
		return false, api.ErrUnknownAction
	}
}

// executeScroll dispatches one wheel detent per native call, horizontal then
// vertical. Each detent is preceded by the same context/lease check used by
// other commands; a partial scroll does not count as a completed logical
// command.
func (e *Executor) executeScroll(j *job, command api.Command, checkJobState func() error) (bool, error) {
	if err := command.ValidateV2WithLimits(api.Limits{MaxScrollMagnitude: e.maxScrollMagnitude}); err != nil {
		return false, &preDispatchError{err: err}
	}
	dispatched := false
	dispatch := func(dx, dy int) error {
		if err := checkJobState(); err != nil {
			return &preDispatchError{err: err, afterDispatch: dispatched}
		}
		if err := e.backend.Scroll(j.ctx, dx, dy); err != nil {
			if errors.Is(err, desktop.ErrInvalidInput) || errors.Is(err, desktop.ErrUnavailable) ||
				errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				// The native backend returns these only before a wheel event.
				return &preDispatchError{err: err, afterDispatch: dispatched}
			}
			return err
		}
		dispatched = true
		return nil
	}
	horizontal := detentSign(command.DX)
	for i := 0; i < detentCount(command.DX); i++ {
		if err := dispatch(horizontal, 0); err != nil {
			return dispatched, err
		}
	}
	vertical := detentSign(command.DY)
	for i := 0; i < detentCount(command.DY); i++ {
		if err := dispatch(0, vertical); err != nil {
			return dispatched, err
		}
	}
	return dispatched, nil
}

func detentCount(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func detentSign(value int) int {
	if value < 0 {
		return -1
	}
	return 1
}
