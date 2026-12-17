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

package executor

import (
	"context"
	"errors"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/internal/metrics"
)

// maintenanceLoop wakes at the configured interval and offers one idle display
// probe to the serial worker. A slow or blocked worker cannot accumulate probe
// jobs: scheduleMaintenanceLocked admits at most one uncommitted maintenance
// job and only when the executor is idle.
func (e *Executor) maintenanceLoop() {
	defer close(e.maintenanceDone)
	interval := e.probeInterval
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-e.maintenanceStop:
			return
		case <-ticker.C:
			e.tickMaintenance()
		}
	}
}

func (e *Executor) tickMaintenance() {
	e.mu.Lock()
	e.scheduleMaintenanceLocked()
	e.mu.Unlock()
}

// scheduleMaintenance admits one periodic maintenance probe only when the
// executor is ready and completely idle. It returns the fixed skip reason (or
// MaintenanceSkipNone when a job was enqueued). Skipped ticks never call the
// backend and never log.
func (e *Executor) scheduleMaintenance() metrics.MaintenanceSkip {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.scheduleMaintenanceLocked()
}

func (e *Executor) scheduleMaintenanceLocked() metrics.MaintenanceSkip {
	var reason metrics.MaintenanceSkip
	switch {
	case e.state == StateFaulted:
		reason = metrics.MaintenanceSkipFaulted
	case e.state == StateDraining:
		reason = metrics.MaintenanceSkipDraining
	case e.state != StateReady:
		reason = metrics.MaintenanceSkipStarting
	case e.cleanupPending || e.cleanupRunning:
		reason = metrics.MaintenanceSkipCleanup
	case e.lease != nil && e.lease.State == LeaseStateReleasing:
		reason = metrics.MaintenanceSkipReleasing
	case e.lease != nil && (e.lease.State != LeaseStateLeased || !e.now().Before(e.lease.ExpiresAt)):
		reason = metrics.MaintenanceSkipLeaseInvalid
	case e.active != nil || len(e.queue) > 0 || e.maintenanceJob != nil:
		reason = metrics.MaintenanceSkipBusy
	}
	if reason != metrics.MaintenanceSkipNone {
		e.metrics.MaintenanceSkipped(reason)
		return reason
	}

	jobCtx, cancel := context.WithTimeout(context.Background(), e.commandTimeout)
	j := &job{
		ctx:         jobCtx,
		maintenance: true,
		done:        make(chan struct{}),
		cancel:      cancel,
	}
	e.maintenanceJob = j
	e.queue = append(e.queue, j)
	e.recordJobAdmittedLocked(j)
	e.cond.Signal()
	return metrics.MaintenanceSkipNone
}

var errInvalidDesktopObservation = errors.New("invalid desktop observation")

// validateDesktopObservation enforces the executor contract for a nil-error
// Info result: root origin 0,0, positive dimensions and generation, and
// overflow-safe rectangle arithmetic. It never places raw data in the error.
func validateDesktopObservation(info desktop.Info) error {
	if info.GeometryGeneration == 0 {
		return errInvalidDesktopObservation
	}
	bounds := info.DisplayBounds
	if bounds.X != 0 || bounds.Y != 0 || bounds.Width <= 0 || bounds.Height <= 0 {
		return errInvalidDesktopObservation
	}
	maxInt := int(^uint(0) >> 1)
	if bounds.Width > maxInt-bounds.X || bounds.Height > maxInt-bounds.Y {
		return errInvalidDesktopObservation
	}
	return nil
}

// runMaintenanceProbe performs the only backend call a periodic idle probe is
// allowed to make: Info. It validates the staged observation but applies
// geometry/age only at the authoritative first commit under e.mu.
func (e *Executor) runMaintenanceProbe(j *job) Outcome {
	info, err := e.backend.Info(j.ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) && e.maintenanceStopped(j) {
			return Outcome{Status: StatusCancelled, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: context.Canceled}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			e.faultWithReason(metrics.FaultMaintenanceProbeTimeout)
			return Outcome{Status: StatusTimeout, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		e.faultWithReason(metrics.FaultMaintenanceProbeFailure)
		status := StatusFailed
		if errors.Is(err, context.Canceled) {
			status = StatusCancelled
		}
		return Outcome{Status: status, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
	}
	if err := j.ctx.Err(); err != nil {
		if errors.Is(err, context.Canceled) && e.maintenanceStopped(j) {
			return Outcome{Status: StatusCancelled, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: context.Canceled}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			e.faultWithReason(metrics.FaultMaintenanceProbeTimeout)
			return Outcome{Status: StatusTimeout, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
		}
		e.faultWithReason(metrics.FaultMaintenanceProbeFailure)
		return Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
	}
	if err := validateDesktopObservation(info); err != nil {
		e.faultWithReason(metrics.FaultMaintenanceProbeFailure)
		return Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
	}
	return Outcome{
		Status:      StatusCompleted,
		Effect:      EffectNotStarted,
		Total:       0,
		FailedIndex: -1,
		Info:        info,
	}
}

// finalizeMaintenanceOutcomeLocked stages the observation result and applies
// geometry/age only at the first immutable commit if the maintenance job is
// still current. A deadline/timeout faults once; a cooperative stop or lost
// lease/state yields a cancelled/unavailable terminal outcome without updating
// cached geometry/age.
func (e *Executor) finalizeMaintenanceOutcomeLocked(j *job, outcome Outcome) Outcome {
	if outcome.Status != StatusCompleted {
		return outcome
	}
	if err := j.ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			e.faultLocked(metrics.FaultMaintenanceProbeTimeout)
			return Outcome{Status: StatusTimeout, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: ErrExecutionTimeout}
		}
		return Outcome{Status: StatusCancelled, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: context.Canceled}
	}
	current := !j.committed && e.active == j && !j.maintenanceStopped &&
		e.state == StateReady && !e.cleanupPending && !e.cleanupRunning &&
		(e.lease == nil || (e.lease.State == LeaseStateLeased && e.now().Before(e.lease.ExpiresAt)))
	if !current {
		if e.state == StateFaulted {
			return Outcome{Status: StatusUnavailable, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: ErrUnavailable}
		}
		return Outcome{Status: StatusCancelled, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: context.Canceled}
	}
	if err := validateDesktopObservation(outcome.Info); err != nil {
		e.faultLocked(metrics.FaultMaintenanceProbeFailure)
		return Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: err}
	}
	e.geometry = outcome.Info
	e.geometrySet = true
	e.lastProbeSuccess = e.now()
	return outcome
}

func (e *Executor) maintenanceStopped(j *job) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if j.maintenanceStopped || j.committed {
		return true
	}
	if e.state == StateDraining || e.cleanupPending || e.cleanupRunning {
		return true
	}
	return e.lease != nil && e.lease.State == LeaseStateReleasing
}
