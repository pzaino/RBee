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
	"strings"
	"sync"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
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

const cancelGrace = 100 * time.Millisecond

// Effect classifies whether native side effects may have occurred.
type Effect string

const (
	EffectNotStarted Effect = "not_started"
	EffectDispatched Effect = "dispatched"
	EffectPartial    Effect = "partial"
	EffectUnknown    Effect = "unknown"
)

// Outcome is the internal, non-wire result of a job.
type Outcome struct {
	Status      Status
	Effect      Effect
	Completed   int
	Total       int
	FailedIndex int
	Err         error
	Info        desktop.Info
	Replayed    bool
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
	QueueCapacity    int
	CommandTimeout   time.Duration
	DesktopID        string
	LeaseDuration    time.Duration
	CleanupTimeout   time.Duration
	OutcomeRetention time.Duration
	OutcomeCapacity  int
}

// Snapshot is a point-in-time executor state for tests and diagnostics.
type Snapshot struct {
	State           State
	QueueLen        int
	Active          bool
	Geometry        desktop.Info
	GeometryLoaded  bool
	LeaseID         string
	LeaseState      LeaseState
	LeaseGeneration uint64
}

type job struct {
	ctx             context.Context
	commands        []api.Command
	principalID     string
	leaseID         string
	leaseGeneration uint64
	request         *requestRecord
	probe           bool
	geometry        bool
	result          chan Outcome
	once            sync.Once
	cancelled       bool
	started         bool
	completed       bool
	progress        int
	cancel          context.CancelFunc
}

func (j *job) finish(outcome Outcome) {
	j.once.Do(func() {
		select {
		case j.result <- outcome:
		default:
		}
	})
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
	cleanupDone    bool
	cleanupMu      sync.Mutex
	releaseCount   int

	commandTimeout   time.Duration
	desktopID        string
	leaseDuration    time.Duration
	cleanupTimeout   time.Duration
	instanceID       string
	lease            *leaseRecord
	leaseTimer       *time.Timer
	leaseGeneration  uint64
	releasedLeases   map[string]Lease
	releasedOrder    []string
	outcomeRetention time.Duration
	outcomeCapacity  int
	requests         map[requestKey]*requestRecord
	now              func() time.Time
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
	instanceID, err := randomHex(16)
	if err != nil {
		return nil, fmt.Errorf("generate instance id: %w", err)
	}

	e := &Executor{
		backend:          backend,
		queueCapacity:    cfg.QueueCapacity,
		state:            StateStarting,
		workerDone:       make(chan struct{}),
		commandTimeout:   cfg.CommandTimeout,
		desktopID:        cfg.DesktopID,
		leaseDuration:    cfg.LeaseDuration,
		cleanupTimeout:   cfg.CleanupTimeout,
		instanceID:       instanceID,
		releasedLeases:   make(map[string]Lease),
		outcomeRetention: cfg.OutcomeRetention,
		outcomeCapacity:  cfg.OutcomeCapacity,
		requests:         make(map[requestKey]*requestRecord),
		now:              time.Now,
	}
	e.cond = sync.NewCond(&e.mu)
	go e.worker()
	return e, nil
}

// Probe runs the initial desktop probe on the serial worker and becomes ready
// only when it succeeds.
func (e *Executor) Probe(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("probe: nil context")
	}
	j := &job{ctx: ctx, probe: true, result: make(chan Outcome, 1)}

	e.mu.Lock()
	if e.state != StateStarting || e.probeRequested {
		e.mu.Unlock()
		return ErrUnavailable
	}
	e.probeRequested = true
	e.queue = append(e.queue, j)
	e.cond.Signal()
	e.mu.Unlock()

	select {
	case outcome := <-j.result:
		if outcome.Status == StatusCompleted && outcome.Err == nil {
			return nil
		}
		if outcome.Err != nil {
			return outcome.Err
		}
		return ErrUnavailable
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Geometry reads the live display geometry through the serial worker. It does
// not require a desktop lease and cannot overlap a command or probe.
func (e *Executor) Geometry(ctx context.Context) (desktop.Info, error) {
	if ctx == nil {
		return desktop.Info{}, fmt.Errorf("geometry: nil context")
	}
	jobCtx, cancel := context.WithTimeout(ctx, e.commandTimeout)
	j := &job{ctx: jobCtx, geometry: true, result: make(chan Outcome, 1)}

	e.mu.Lock()
	state := e.state
	if state != StateReady {
		e.mu.Unlock()
		cancel()
		if state == StateDraining {
			return desktop.Info{}, ErrShuttingDown
		}
		return desktop.Info{}, ErrUnavailable
	}
	if len(e.queue) >= e.queueCapacity {
		e.mu.Unlock()
		cancel()
		return desktop.Info{}, ErrQueueFull
	}
	e.queue = append(e.queue, j)
	e.cond.Signal()
	e.mu.Unlock()

	select {
	case outcome := <-j.result:
		cancel()
		if outcome.Status == StatusCompleted {
			return outcome.Info, nil
		}
		return desktop.Info{}, geometryError(outcome, jobCtx)
	case <-jobCtx.Done():
		e.cancelQueuedOrActive(j)
		outcome := <-j.result
		cancel()
		if outcome.Status == StatusCompleted {
			return outcome.Info, nil
		}
		return desktop.Info{}, geometryError(outcome, jobCtx)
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

func (e *Executor) cancelQueuedOrActive(j *job) {
	e.mu.Lock()
	if j.completed {
		e.mu.Unlock()
		return
	}
	if !j.started {
		if e.removeQueuedLocked(j) {
			j.cancelled = true
			e.cond.Broadcast()
			status := StatusCancelled
			if errors.Is(j.ctx.Err(), context.DeadlineExceeded) {
				status = StatusTimeout
			}
			outcome := Outcome{
				Status:      status,
				Effect:      EffectNotStarted,
				Total:       len(j.commands),
				FailedIndex: -1,
				Err:         j.ctx.Err(),
			}
			e.completeRequestLocked(j, outcome)
			e.mu.Unlock()
			j.finish(outcome)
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
		State:          e.state,
		QueueLen:       len(e.queue),
		Active:         e.active != nil,
		Geometry:       e.geometry,
		GeometryLoaded: e.geometrySet,
	}
	if e.lease != nil {
		snapshot.LeaseID = e.lease.ID
		snapshot.LeaseState = e.lease.State
		snapshot.LeaseGeneration = e.lease.Generation
	}
	return snapshot
}

// BeginShutdown stops admission, cancels queued jobs and leaves the active job
// to finish or fault. It does not wait for the worker.
func (e *Executor) BeginShutdown() {
	e.mu.Lock()
	if e.state == StateStarting || e.state == StateReady {
		e.state = StateDraining
	}
	if e.leaseTimer != nil {
		e.leaseTimer.Stop()
		e.leaseTimer = nil
	}
	if e.lease != nil {
		e.lease.State = LeaseStateReleasing
	}
	e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrShuttingDown)
	active := e.active
	e.cond.Broadcast()
	e.mu.Unlock()

	if active != nil && active.cancel != nil {
		active.cancel()
	}
}

// Wait waits for the native worker to terminate or for the context deadline.
func (e *Executor) Wait(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("wait: nil context")
	}
	select {
	case <-e.workerDone:
	default:
		select {
		case <-e.workerDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return e.waitReleases(ctx)
}

func (e *Executor) waitReleases(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.releaseCount == 0 {
		return nil
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			e.mu.Lock()
			e.cond.Broadcast()
			e.mu.Unlock()
		case <-stop:
		}
	}()
	for e.releaseCount > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		e.cond.Wait()
	}
	return nil
}

// Cleanup runs only after the worker has terminated, so it cannot overlap a
// native operation.
func (e *Executor) Cleanup(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("cleanup: nil context")
	}
	e.mu.Lock()
	state := e.state
	e.mu.Unlock()
	if state == StateReady || state == StateStarting {
		return fmt.Errorf("executor cleanup requires shutdown")
	}
	select {
	case <-e.workerDone:
	default:
		return fmt.Errorf("executor worker is still active")
	}
	if err := e.waitReleases(ctx); err != nil {
		return err
	}

	e.cleanupMu.Lock()
	defer e.cleanupMu.Unlock()
	e.mu.Lock()
	if e.cleanupDone {
		e.mu.Unlock()
		return nil
	}
	e.mu.Unlock()

	if err := e.backend.Cleanup(ctx); err != nil {
		return err
	}
	e.mu.Lock()
	e.cleanupDone = true
	e.mu.Unlock()
	return nil
}

func (e *Executor) worker() {
	defer close(e.workerDone)

	for {
		e.mu.Lock()
		for len(e.queue) == 0 && (e.state == StateStarting || e.state == StateReady) {
			e.cond.Wait()
		}
		if e.state == StateFaulted || (e.state == StateDraining && len(e.queue) == 0) {
			e.mu.Unlock()
			return
		}
		if len(e.queue) == 0 {
			e.mu.Unlock()
			return
		}

		j := e.queue[0]
		e.queue = e.queue[1:]
		if j.cancelled || j.ctx.Err() != nil {
			status := StatusCancelled
			if errors.Is(j.ctx.Err(), context.DeadlineExceeded) {
				status = StatusTimeout
			}
			outcome := Outcome{Status: status, Effect: EffectNotStarted, Total: len(j.commands), FailedIndex: -1, Err: j.ctx.Err()}
			e.completeRequestLocked(j, outcome)
			e.mu.Unlock()
			j.finish(outcome)
			continue
		}
		if !j.probe && !j.geometry && !e.leaseValidForJobLocked(j) {
			outcome := Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, Total: len(j.commands), FailedIndex: -1, Err: ErrLeaseExpired}
			e.completeRequestLocked(j, outcome)
			e.mu.Unlock()
			j.finish(outcome)
			continue
		}
		j.started = true
		e.active = j
		e.mu.Unlock()

		outcome := e.runJob(j)

		e.mu.Lock()
		j.completed = true
		e.active = nil
		e.completeRequestLocked(j, outcome)
		e.cond.Broadcast()
		e.mu.Unlock()
		j.finish(outcome)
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

	if j.geometry {
		info, err := e.backend.Info(j.ctx)
		if err != nil {
			if errors.Is(err, desktop.ErrUnavailable) {
				e.fault()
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
		e.geometry = info
		e.geometrySet = true
		e.mu.Unlock()
		return Outcome{Status: StatusCompleted, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Info: info}
	}

	if j.probe {
		info, err := e.backend.Info(j.ctx)
		if err != nil {
			e.fault()
			return Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		if err := j.ctx.Err(); err != nil {
			e.fault()
			return Outcome{Status: StatusTimeout, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		e.mu.Lock()
		if e.state == StateStarting {
			e.geometry = info
			e.geometrySet = true
			e.state = StateReady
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

		dispatched, err := executeCommand(j.ctx, command, e.backend)
		if err != nil {
			outcome.Completed = i
			outcome.FailedIndex = i
			outcome.Err = err
			unknownEffect := dispatched
			switch {
			case errors.Is(err, desktop.ErrUnavailable):
				e.fault()
				outcome.Status = StatusUnavailable
			case errors.Is(err, desktop.ErrInvalidInput), errors.Is(err, desktop.ErrUnsupported):
				outcome.Status = StatusFailed
			case errors.Is(err, desktop.ErrUncertain):
				e.fault()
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
	if e.active != j || j.completed {
		e.mu.Unlock()
		return
	}
	progress := j.progress
	if e.state != StateFaulted {
		e.state = StateFaulted
		e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrUnavailable)
		e.cond.Broadcast()
	}
	outcome := Outcome{
		Status:      status,
		Effect:      effect,
		Completed:   progress,
		Total:       len(j.commands),
		FailedIndex: -1,
		Err:         err,
	}
	e.completeRequestLocked(j, outcome)
	e.mu.Unlock()
	j.finish(outcome)
}

func (e *Executor) fault() {
	e.mu.Lock()
	if e.state != StateFaulted {
		e.state = StateFaulted
		if e.leaseTimer != nil {
			e.leaseTimer.Stop()
			e.leaseTimer = nil
		}
		if e.lease != nil {
			e.lease.State = LeaseStateFailed
		}
		e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrUnavailable)
		e.cond.Broadcast()
	}
	e.mu.Unlock()
}

func (e *Executor) drainQueueLocked(status Status, effect Effect, err error) {
	for _, queued := range e.queue {
		outcome := Outcome{Status: status, Effect: effect, Total: len(queued.commands), FailedIndex: -1, Err: err}
		e.completeRequestLocked(queued, outcome)
		queued.finish(outcome)
	}
	e.queue = nil
}

// executeCommand runs one logical command. The boolean reports whether a
// native call in the command already returned successfully, which is possible
// for a targeted click that moved but then failed to click.
func executeCommand(ctx context.Context, command api.Command, backend desktop.Backend) (bool, error) {
	if command.HasPartialTarget() {
		return false, fmt.Errorf("%w: target requires both x and y", desktop.ErrInvalidInput)
	}
	switch command.Action {
	case api.ActionMoveMouse:
		return false, backend.Move(ctx, desktop.Point{X: command.X, Y: command.Y})
	case api.ActionClick:
		if command.HasTarget() {
			if err := backend.Move(ctx, desktop.Point{X: command.X, Y: command.Y}); err != nil {
				return false, err
			}
			return true, backend.Click(ctx, desktop.ButtonLeft)
		}
		return false, backend.Click(ctx, desktop.ButtonLeft)
	case api.ActionRightClick:
		if command.HasTarget() {
			if err := backend.Move(ctx, desktop.Point{X: command.X, Y: command.Y}); err != nil {
				return false, err
			}
			return true, backend.Click(ctx, desktop.ButtonRight)
		}
		return false, backend.Click(ctx, desktop.ButtonRight)
	case api.ActionType:
		return false, backend.Type(ctx, command.Value)
	case api.ActionKeyTap:
		return false, backend.KeyTap(ctx, command.Value)
	default:
		return false, api.ErrUnknownAction
	}
}
