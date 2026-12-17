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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/pzaino/RBee/internal/metrics"
)

var (
	// ErrLeaseRequired reports a command submission without a lease.
	ErrLeaseRequired = errors.New("lease required")
	// ErrLeaseConflict reports an existing or non-transferable lease.
	ErrLeaseConflict = errors.New("lease conflict")
	// ErrLeaseExpired reports a lease that is no longer valid.
	ErrLeaseExpired = errors.New("lease expired")
	// ErrLeaseNotFound reports an unknown or other-owner lease.
	ErrLeaseNotFound = errors.New("lease not found")
	// ErrLeaseReleaseUnconfirmed reports that quiescence or cleanup could not
	// be confirmed before the release budget expired.
	ErrLeaseReleaseUnconfirmed = errors.New("lease release not confirmed")
)

// LeaseState is the state of one desktop lease.
type LeaseState string

const (
	LeaseStateLeased    LeaseState = "leased"
	LeaseStateReleasing LeaseState = "releasing"
	LeaseStateReleased  LeaseState = "released"
	LeaseStateFailed    LeaseState = "failed"
)

// Lease is an exclusive desktop ownership record.
type Lease struct {
	ID          string
	DesktopID   string
	InstanceID  string
	PrincipalID string
	Generation  uint64
	State       LeaseState
	ExpiresAt   time.Time
}

type leaseRecord struct {
	Lease
}

const recentLeaseCapacity = 16

// AcquireLease grants exclusive desktop ownership when available.
func (e *Executor) AcquireLease(principalID string) (Lease, error) {
	if strings.TrimSpace(principalID) == "" {
		return Lease{}, fmt.Errorf("lease principal must not be empty")
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state != StateReady {
		return Lease{}, ErrUnavailable
	}
	if e.lease != nil {
		return Lease{}, ErrLeaseConflict
	}
	if e.cleanupPending || e.cleanupRunning {
		return Lease{}, ErrUnavailable
	}
	if e.leaseGeneration == math.MaxUint64 {
		return Lease{}, fmt.Errorf("lease generation exhausted")
	}

	id, err := randomHex(32)
	if err != nil {
		return Lease{}, fmt.Errorf("generate lease id: %w", err)
	}
	e.leaseGeneration++
	now := e.now()
	lease := &leaseRecord{
		Lease: Lease{
			ID:          id,
			DesktopID:   e.desktopID,
			InstanceID:  e.instanceID,
			PrincipalID: principalID,
			Generation:  e.leaseGeneration,
			ExpiresAt:   now.Add(e.leaseDuration),
		},
	}
	e.transitionLeaseStateLocked(lease, LeaseStateLeased)
	e.lease = lease
	e.cleanupDone = false
	e.cleanupErr = nil
	e.leaseTimer = time.AfterFunc(e.leaseDuration, func() {
		e.expireLease(lease.ID, lease.Generation)
	})
	e.metrics.LeaseOperation(metrics.LeaseOpAcquireSuccess)
	return lease.Lease, nil
}

// RenewLease extends a matching unexpired lease.
func (e *Executor) RenewLease(principalID, leaseID string) (Lease, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state != StateReady || e.cleanupPending || e.cleanupRunning {
		return Lease{}, ErrUnavailable
	}
	lease, err := e.matchingLeaseLocked(principalID, leaseID)
	if err != nil {
		return Lease{}, err
	}
	if lease.State != LeaseStateLeased {
		return Lease{}, ErrLeaseExpired
	}
	now := e.now()
	if !now.Before(lease.ExpiresAt) {
		return Lease{}, ErrLeaseExpired
	}
	lease.ExpiresAt = now.Add(e.leaseDuration)
	if e.leaseTimer != nil {
		e.leaseTimer.Stop()
	}
	e.leaseTimer = time.AfterFunc(e.leaseDuration, func() {
		e.expireLease(lease.ID, lease.Generation)
	})
	e.metrics.LeaseOperation(metrics.LeaseOpRenewSuccess)
	return lease.Lease, nil
}

// ReleaseLease reserves cleanup and returns only after the cleanup job has
// completed or the bounded observer deadline expires. The backend call itself
// runs on the serial worker; no caller can start another cleanup.
func (e *Executor) ReleaseLease(ctx context.Context, principalID, leaseID string) (Lease, error) {
	if ctx == nil {
		return Lease{}, fmt.Errorf("release: nil context")
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.releaseBudget())
	defer cancel()

	e.mu.Lock()
	lease := e.lease
	if lease == nil || lease.ID != leaseID || lease.PrincipalID != principalID {
		if retained, ok := e.releasedLeases[leaseID]; ok && retained.PrincipalID == principalID {
			e.mu.Unlock()
			return retainedForRelease(retained)
		}
		e.mu.Unlock()
		return Lease{}, ErrLeaseNotFound
	}
	if lease.State == LeaseStateFailed {
		failed := lease.Lease
		e.mu.Unlock()
		return failed, ErrLeaseReleaseUnconfirmed
	}
	if lease.State == LeaseStateReleasing {
		cleanup := e.cleanupJob
		e.mu.Unlock()
		return e.waitReleaseCleanup(releaseCtx, principalID, leaseID, cleanup)
	}

	e.transitionLeaseStateLocked(lease, LeaseStateReleasing)
	e.metrics.LeaseOperation(metrics.LeaseOpReleaseInitiated)
	if e.leaseTimer != nil {
		e.leaseTimer.Stop()
		e.leaseTimer = nil
	}
	active := e.active
	if active != nil && active.maintenance {
		active.maintenanceStopped = true
	}
	e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrLeaseExpired)
	cleanup := e.enqueueCleanupLocked(lease.ID, lease.Generation)
	e.cond.Broadcast()
	e.mu.Unlock()

	if active != nil && active.cancel != nil {
		active.cancel()
	}
	return e.waitReleaseCleanup(releaseCtx, principalID, leaseID, cleanup)
}

func (e *Executor) waitReleaseCleanup(ctx context.Context, principalID, leaseID string, cleanup *job) (Lease, error) {
	if cleanup == nil {
		return e.failCleanupIfCurrent(principalID, leaseID, nil, ErrLeaseReleaseUnconfirmed)
	}
	select {
	case <-cleanup.done:
		if cleanup.outcome.Err != nil {
			return e.releaseResult(principalID, leaseID, cleanup.outcome.Err)
		}
		return e.releaseResult(principalID, leaseID, nil)
	case <-ctx.Done():
		return e.failCleanupIfCurrent(principalID, leaseID, cleanup, ctx.Err())
	}
}

func (e *Executor) failCleanupIfCurrent(principalID, leaseID string, cleanup *job, cause error) (Lease, error) {
	e.mu.Lock()
	if cleanup != nil && cleanup.committed {
		outcome := cleanup.outcome
		e.mu.Unlock()
		return e.releaseResult(principalID, leaseID, outcome.Err)
	}
	if cleanup == nil || cleanup.cleanupLeaseID == "" || e.cleanupJob != cleanup ||
		e.lease == nil || e.lease.ID != cleanup.cleanupLeaseID ||
		e.lease.Generation != cleanup.cleanupGeneration {
		e.mu.Unlock()
		return e.releaseResult(principalID, leaseID, cause)
	}
	e.cleanupErr = fmt.Errorf("%w: %v", ErrLeaseReleaseUnconfirmed, cause)
	if !cleanup.cleanupUnconfirmed {
		cleanup.cleanupUnconfirmed = true
		e.metrics.CleanupOutcome(cleanupKindForJob(cleanup), metrics.CleanupOutcomeUnconfirmed)
		if cleanupKindForJob(cleanup) == metrics.CleanupKindLease {
			e.metrics.LeaseOperation(metrics.LeaseOpReleaseUnconfirmed)
		}
	}
	e.faultLocked(metrics.FaultReleaseUnconfirmed)
	if e.lease != nil && e.lease.ID == leaseID {
		e.failLeaseLocked(LeaseStateFailed)
	}
	e.mu.Unlock()
	return e.releaseResult(principalID, leaseID, cause)
}

func (e *Executor) releaseResult(principalID, leaseID string, cause error) (Lease, error) {
	lease, err := e.LeaseStatus(principalID, leaseID)
	if err != nil {
		return Lease{}, err
	}
	if lease.State == LeaseStateFailed {
		return lease, fmt.Errorf("%w: %v", ErrLeaseReleaseUnconfirmed, cause)
	}
	return lease, nil
}

func retainedForRelease(lease Lease) (Lease, error) {
	if lease.State == LeaseStateFailed {
		return lease, ErrLeaseReleaseUnconfirmed
	}
	return lease, nil
}

// LeaseStatus returns an active or retained released lease to its owner.
func (e *Executor) LeaseStatus(principalID, leaseID string) (Lease, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lease != nil && e.lease.ID == leaseID && e.lease.PrincipalID == principalID {
		return e.lease.Lease, nil
	}
	if retained, ok := e.releasedLeases[leaseID]; ok && retained.PrincipalID == principalID {
		return retained, nil
	}
	return Lease{}, ErrLeaseNotFound
}

func (e *Executor) expireLease(leaseID string, generation uint64) {
	e.mu.Lock()
	lease := e.lease
	if lease == nil || lease.ID != leaseID || lease.Generation != generation || lease.State != LeaseStateLeased {
		e.mu.Unlock()
		return
	}
	if e.now().Before(lease.ExpiresAt) {
		e.mu.Unlock()
		return
	}
	e.transitionLeaseStateLocked(lease, LeaseStateReleasing)
	e.metrics.LeaseOperation(metrics.LeaseOpExpire)
	e.metrics.LeaseOperation(metrics.LeaseOpReleaseInitiated)
	e.leaseTimer = nil
	active := e.active
	if active != nil && active.maintenance {
		active.maintenanceStopped = true
	}
	e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrLeaseExpired)
	cleanup := e.enqueueCleanupLocked(lease.ID, lease.Generation)
	e.cond.Broadcast()
	e.mu.Unlock()

	if active != nil && active.cancel != nil {
		active.cancel()
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), e.releaseBudget())
		defer cancel()
		_, _ = e.waitReleaseCleanup(ctx, lease.PrincipalID, leaseID, cleanup)
	}()
}

// enqueueCleanupLocked reserves the only cleanup job for this executor. The job
// runs on the serial worker after the current native call returns.
func (e *Executor) enqueueCleanupLocked(leaseID string, generation uint64) *job {
	if e.cleanupJob != nil && !e.cleanupJob.committed {
		return e.cleanupJob
	}
	cleanup := &job{
		cleanup:           true,
		cleanupLeaseID:    leaseID,
		cleanupGeneration: generation,
		done:              make(chan struct{}),
	}
	e.cleanupJob = cleanup
	e.cleanupPending = true
	e.queue = append([]*job{cleanup}, e.queue...)
	e.recordJobAdmittedLocked(cleanup)
	e.cond.Signal()
	return cleanup
}

func cleanupKindForJob(cleanup *job) metrics.CleanupKind {
	if cleanup != nil && cleanup.cleanupLeaseID != "" {
		return metrics.CleanupKindLease
	}
	return metrics.CleanupKindStartupShutdown
}

func (e *Executor) recordCleanupLateReturnLocked(cleanup *job) {
	if cleanup == nil || !cleanup.cleanupUnconfirmed || cleanup.cleanupLateRecorded {
		return
	}
	cleanup.cleanupLateRecorded = true
	e.metrics.CleanupOutcome(cleanupKindForJob(cleanup), metrics.CleanupOutcomeLateReturn)
}

// finishCleanupLocked publishes the cleanup job result and the terminal lease
// state. It is called by the worker while holding e.mu.
func (e *Executor) finishCleanupLocked(cleanup *job, cleanupErr error) {
	cleanupKind := cleanupKindForJob(cleanup)
	if cleanup.cleanupLeaseID != "" &&
		(e.lease == nil || e.lease.ID != cleanup.cleanupLeaseID || e.lease.Generation != cleanup.cleanupGeneration) {
		// The originating lease already reached a terminal state, or a later
		// lease now owns the executor. Never fault or release that later lease.
		switch {
		case cleanup.cleanupUnconfirmed:
			e.recordCleanupLateReturnLocked(cleanup)
		case cleanup.cleanupDeadlineExpired:
			e.metrics.CleanupOutcome(cleanupKind, metrics.CleanupOutcomeUnconfirmed)
		case cleanupErr != nil:
			e.metrics.CleanupOutcome(cleanupKind, metrics.CleanupOutcomeConfirmedFailure)
		default:
			e.metrics.CleanupOutcome(cleanupKind, metrics.CleanupOutcomeConfirmedSuccess)
		}
		if cleanupErr != nil {
			e.commitJobLocked(cleanup, Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: cleanupErr})
		} else {
			e.commitJobLocked(cleanup, Outcome{Status: StatusCompleted, Effect: EffectNotStarted, Total: 0, FailedIndex: -1})
		}
		e.cond.Broadcast()
		return
	}
	e.cleanupPending = false
	e.cleanupRunning = false
	e.cleanupDone = true
	if cleanupErr != nil || e.state == StateFaulted {
		if e.cleanupErr == nil {
			if cleanupErr != nil {
				e.cleanupErr = cleanupErr
			} else {
				e.cleanupErr = ErrLeaseReleaseUnconfirmed
			}
		}
		switch {
		case cleanup.cleanupUnconfirmed:
			e.recordCleanupLateReturnLocked(cleanup)
		case cleanup.cleanupDeadlineExpired:
			cleanup.cleanupUnconfirmed = true
			e.metrics.CleanupOutcome(cleanupKind, metrics.CleanupOutcomeUnconfirmed)
			if cleanupKind == metrics.CleanupKindLease {
				e.metrics.LeaseOperation(metrics.LeaseOpReleaseUnconfirmed)
			}
		case cleanupErr != nil:
			e.metrics.CleanupOutcome(cleanupKind, metrics.CleanupOutcomeConfirmedFailure)
			if cleanupKind == metrics.CleanupKindLease {
				e.metrics.LeaseOperation(metrics.LeaseOpReleaseFailed)
			}
		default:
			e.metrics.CleanupOutcome(cleanupKind, metrics.CleanupOutcomeConfirmedSuccess)
			if cleanupKind == metrics.CleanupKindLease {
				e.metrics.LeaseOperation(metrics.LeaseOpReleaseFailed)
			}
		}
		e.faultLocked(metrics.FaultCleanupFailure)
		e.failLeaseLocked(LeaseStateFailed)
		e.commitJobLocked(cleanup, Outcome{Status: StatusFailed, Effect: EffectNotStarted, Total: 0, FailedIndex: -1, Err: cleanupErr})
		return
	}
	if cleanup.cleanupUnconfirmed {
		e.recordCleanupLateReturnLocked(cleanup)
	} else {
		e.metrics.CleanupOutcome(cleanupKind, metrics.CleanupOutcomeConfirmedSuccess)
	}
	e.cleanupErr = nil
	lease := e.lease
	if lease != nil {
		e.closeLeaseRequestsLocked(lease.ID, lease.Generation, e.now())
		e.transitionLeaseStateLocked(lease, LeaseStateReleased)
		if cleanupKind == metrics.CleanupKindLease {
			e.metrics.LeaseOperation(metrics.LeaseOpReleaseCompleted)
		}
		released := lease.Lease
		e.lease = nil
		e.leaseTimer = nil
		e.retainLeaseLocked(released)
	}
	e.commitJobLocked(cleanup, Outcome{Status: StatusCompleted, Effect: EffectNotStarted, Total: 0, FailedIndex: -1})
	e.cond.Broadcast()
}

func (e *Executor) failLeaseLocked(state LeaseState) {
	if e.lease == nil {
		return
	}
	e.transitionLeaseStateLocked(e.lease, state)
	failed := e.lease.Lease
	e.closeLeaseRequestsLocked(failed.ID, failed.Generation, e.now())
	e.lease = nil
	e.leaseTimer = nil
	e.retainLeaseLocked(failed)
}

func (e *Executor) releaseBudget() time.Duration {
	budget, ok := LeaseReleaseBudget(e.commandTimeout, e.cleanupTimeout)
	if !ok {
		return time.Duration(1<<63 - 1)
	}
	return budget
}

// LeaseReleaseBudget returns the upper bound for a detached lease release:
// the active command timeout plus the cleanup timeout and cancellation grace.
// The boolean is false when the sum would overflow.
func LeaseReleaseBudget(commandTimeout, cleanupTimeout time.Duration) (time.Duration, bool) {
	const maxDuration = time.Duration(1<<63 - 1)
	if commandTimeout < 0 || cleanupTimeout < 0 ||
		commandTimeout > maxDuration-cleanupTimeout {
		return 0, false
	}
	sum := commandTimeout + cleanupTimeout
	if sum > maxDuration-CancellationGrace {
		return 0, false
	}
	return sum + CancellationGrace, true
}

func (e *Executor) retainLeaseLocked(lease Lease) {
	if e.releasedLeases == nil {
		e.releasedLeases = make(map[string]Lease)
	}
	if _, exists := e.releasedLeases[lease.ID]; !exists {
		e.releasedOrder = append(e.releasedOrder, lease.ID)
	}
	e.releasedLeases[lease.ID] = lease
	for len(e.releasedOrder) > recentLeaseCapacity {
		oldest := e.releasedOrder[0]
		e.releasedOrder = e.releasedOrder[1:]
		delete(e.releasedLeases, oldest)
	}
}

func (e *Executor) matchingLeaseLocked(principalID, leaseID string) (*leaseRecord, error) {
	if e.lease == nil || e.lease.ID != leaseID || e.lease.PrincipalID != principalID {
		return nil, ErrLeaseNotFound
	}
	return e.lease, nil
}

func (e *Executor) leaseValidLocked(principalID, leaseID string) error {
	lease, err := e.matchingLeaseLocked(principalID, leaseID)
	if err != nil {
		return err
	}
	if lease.State != LeaseStateLeased {
		return ErrLeaseExpired
	}
	if !e.now().Before(lease.ExpiresAt) {
		return ErrLeaseExpired
	}
	return nil
}

func (e *Executor) jobLeaseValid(j *job) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.leaseValidForJobLocked(j)
}

func (e *Executor) leaseValidForJobLocked(j *job) bool {
	if e.cleanupPending || e.cleanupRunning {
		return false
	}
	if e.lease == nil || e.lease.ID != j.leaseID || e.lease.Generation != j.leaseGeneration {
		return false
	}
	return e.lease.State == LeaseStateLeased && e.now().Before(e.lease.ExpiresAt)
}

func randomHex(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}
