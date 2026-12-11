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
	StatusUnavailable Status = "unavailable"
)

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
	FailedIndex int
	Err         error
	Info        desktop.Info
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
	QueueCapacity  int
	CommandTimeout time.Duration
}

// Snapshot is a point-in-time executor state for tests and diagnostics.
type Snapshot struct {
	State          State
	QueueLen       int
	Active         bool
	Geometry       desktop.Info
	GeometryLoaded bool
}

type job struct {
	ctx         context.Context
	commands    []api.Command
	principalID string
	probe       bool
	result      chan Outcome
	once        sync.Once
	cancelled   bool
	started     bool
	cancel      context.CancelFunc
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

	mu            sync.Mutex
	cond          *sync.Cond
	queue         []*job
	queueCapacity int
	state         State
	active        *job
	geometry      desktop.Info
	geometrySet   bool
	workerDone    chan struct{}
	cleanupDone   bool
	cleanupMu     sync.Mutex

	commandTimeout time.Duration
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

	e := &Executor{
		backend:        backend,
		queueCapacity:  cfg.QueueCapacity,
		state:          StateStarting,
		workerDone:     make(chan struct{}),
		commandTimeout: cfg.CommandTimeout,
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
	if e.state != StateStarting {
		e.mu.Unlock()
		return ErrUnavailable
	}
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

// Submit admits one validated job. The queue capacity counts waiting jobs and
// excludes the active one. A returned error means no native call was made for
// this job.
func (e *Executor) Submit(ctx context.Context, commands []api.Command, principalID string) (Outcome, error) {
	if ctx == nil {
		return Outcome{}, fmt.Errorf("submit: nil context")
	}
	if len(commands) == 0 {
		return Outcome{}, fmt.Errorf("submit: empty command set")
	}

	jobCtx, cancel := context.WithTimeout(ctx, e.commandTimeout)
	defer cancel()
	j := &job{
		ctx:         jobCtx,
		commands:    append([]api.Command(nil), commands...),
		principalID: principalID,
		result:      make(chan Outcome, 1),
		cancel:      cancel,
	}

	e.mu.Lock()
	state := e.state
	if state != StateReady {
		e.mu.Unlock()
		if state == StateDraining {
			return Outcome{}, ErrShuttingDown
		}
		return Outcome{}, ErrUnavailable
	}
	if len(e.queue) >= e.queueCapacity {
		e.mu.Unlock()
		return Outcome{}, ErrQueueFull
	}
	e.queue = append(e.queue, j)
	e.cond.Signal()
	e.mu.Unlock()

	select {
	case outcome := <-j.result:
		if outcome.Status == StatusUnavailable && outcome.Err != nil {
			return outcome, outcome.Err
		}
		return outcome, nil
	case <-jobCtx.Done():
		e.mu.Lock()
		j.cancelled = true
		started := j.started
		e.mu.Unlock()
		effect := EffectNotStarted
		if started {
			effect = EffectUnknown
		}
		return Outcome{
			Status:      StatusTimeout,
			Effect:      effect,
			FailedIndex: -1,
			Err:         jobCtx.Err(),
		}, jobCtx.Err()
	}
}

// Ready reports whether the executor can accept jobs.
func (e *Executor) Ready() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state == StateReady
}

// Snapshot returns the current state.
func (e *Executor) Snapshot() Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return Snapshot{
		State:          e.state,
		QueueLen:       len(e.queue),
		Active:         e.active != nil,
		Geometry:       e.geometry,
		GeometryLoaded: e.geometrySet,
	}
}

// BeginShutdown stops admission, cancels queued jobs and leaves the active job
// to finish or fault. It does not wait for the worker.
func (e *Executor) BeginShutdown() {
	e.mu.Lock()
	if e.state == StateStarting || e.state == StateReady {
		e.state = StateDraining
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
		return nil
	default:
	}
	select {
	case <-e.workerDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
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
			e.mu.Unlock()
			j.finish(Outcome{Status: StatusTimeout, Effect: EffectNotStarted, FailedIndex: -1, Err: j.ctx.Err()})
			continue
		}
		j.started = true
		e.active = j
		e.mu.Unlock()

		outcome := e.runJob(j)

		e.mu.Lock()
		e.active = nil
		e.mu.Unlock()
		j.finish(outcome)
	}
}

func (e *Executor) runJob(j *job) Outcome {
	deadline, ok := j.ctx.Deadline()
	var timer *time.Timer
	if ok {
		timer = time.AfterFunc(time.Until(deadline), func() {
			e.fence(j)
		})
		defer timer.Stop()
	}

	if j.probe {
		info, err := e.backend.Info(j.ctx)
		if err != nil {
			e.fault()
			return Outcome{Status: StatusFailed, Effect: EffectNotStarted, FailedIndex: -1, Err: err}
		}
		if err := j.ctx.Err(); err != nil {
			e.fault()
			return Outcome{Status: StatusTimeout, Effect: EffectNotStarted, FailedIndex: -1, Err: err}
		}
		e.mu.Lock()
		if e.state == StateStarting {
			e.geometry = info
			e.geometrySet = true
			e.state = StateReady
			e.mu.Unlock()
			return Outcome{Status: StatusCompleted, Effect: EffectNotStarted, FailedIndex: -1, Info: info}
		}
		state := e.state
		e.mu.Unlock()
		if state == StateDraining {
			return Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, FailedIndex: -1, Err: ErrShuttingDown}
		}
		return Outcome{Status: StatusTimeout, Effect: EffectNotStarted, FailedIndex: -1, Err: ErrExecutionTimeout}
	}

	outcome := Outcome{
		Status:      StatusCompleted,
		Effect:      EffectNotStarted,
		FailedIndex: -1,
	}
	for i, command := range j.commands {
		if err := j.ctx.Err(); err != nil {
			outcome.Status = StatusTimeout
			outcome.FailedIndex = i
			outcome.Completed = i
			outcome.Err = err
			if i == 0 {
				outcome.Effect = EffectNotStarted
			} else {
				outcome.Effect = EffectPartial
			}
			return outcome
		}

		if err := executeCommand(j.ctx, command, e.backend); err != nil {
			outcome.Completed = i
			outcome.FailedIndex = i
			outcome.Err = err
			switch {
			case errors.Is(err, desktop.ErrUnavailable):
				e.fault()
				outcome.Status = StatusUnavailable
				outcome.Effect = EffectNotStarted
			case errors.Is(err, desktop.ErrUncertain),
				errors.Is(err, context.Canceled),
				errors.Is(err, context.DeadlineExceeded):
				outcome.Status = StatusTimeout
				outcome.Effect = EffectUnknown
			default:
				outcome.Status = StatusFailed
				if i == 0 {
					outcome.Effect = EffectDispatched
				} else {
					outcome.Effect = EffectPartial
				}
			}
			return outcome
		}
		outcome.Completed = i + 1
		if i == 0 {
			outcome.Effect = EffectDispatched
		} else {
			outcome.Effect = EffectPartial
		}
	}
	return outcome
}

func (e *Executor) fence(j *job) {
	e.mu.Lock()
	if e.active != j {
		e.mu.Unlock()
		return
	}
	if e.state != StateFaulted {
		e.state = StateFaulted
		e.drainQueueLocked(StatusTimeout, EffectNotStarted, ErrExecutionTimeout)
		e.cond.Broadcast()
	}
	e.mu.Unlock()
	j.finish(Outcome{
		Status:      StatusTimeout,
		Effect:      EffectUnknown,
		FailedIndex: -1,
		Err:         ErrExecutionTimeout,
	})
}

func (e *Executor) fault() {
	e.mu.Lock()
	if e.state != StateFaulted {
		e.state = StateFaulted
		e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrUnavailable)
		e.cond.Broadcast()
	}
	e.mu.Unlock()
}

func (e *Executor) drainQueueLocked(status Status, effect Effect, err error) {
	for _, queued := range e.queue {
		queued.finish(Outcome{Status: status, Effect: effect, FailedIndex: -1, Err: err})
	}
	e.queue = nil
}

func executeCommand(ctx context.Context, command api.Command, backend desktop.Backend) error {
	switch command.Action {
	case api.ActionMoveMouse:
		return backend.Move(ctx, desktop.Point{X: command.X, Y: command.Y})
	case api.ActionClick:
		return backend.Click(ctx, desktop.ButtonLeft)
	case api.ActionRightClick:
		return backend.Click(ctx, desktop.ButtonRight)
	case api.ActionType:
		return backend.Type(ctx, command.Value)
	case api.ActionKeyTap:
		return backend.KeyTap(ctx, command.Value)
	default:
		return api.ErrUnknownAction
	}
}
