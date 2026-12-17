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

// runMaintenanceProbe performs the only backend call a periodic idle probe is
// allowed to make: Info. It never mutates lease, focus/token or request state.
// A cooperative stop cancellation (shutdown or lease release while the probe is
// in flight) is classified as cancelled without faulting a healthy desktop.
// Genuine failures and timeouts use the established fault machinery.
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

	e.mu.Lock()
	current := !j.committed && e.active == j && !j.maintenanceStopped &&
		e.state == StateReady && !e.cleanupPending && !e.cleanupRunning &&
		(e.lease == nil || (e.lease.State == LeaseStateLeased && e.now().Before(e.lease.ExpiresAt)))
	if current {
		e.geometry = info
		e.geometrySet = true
		e.lastProbeSuccess = e.now()
	}
	e.mu.Unlock()
	if !current {
		return Outcome{Status: StatusCancelled, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: context.Canceled}
	}
	return Outcome{Status: StatusCompleted, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Info: info}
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
