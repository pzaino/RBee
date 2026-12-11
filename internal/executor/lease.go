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
			State:       LeaseStateLeased,
			ExpiresAt:   now.Add(e.leaseDuration),
		},
	}
	e.lease = lease
	e.leaseTimer = time.AfterFunc(e.leaseDuration, func() {
		e.expireLease(lease.ID, lease.Generation)
	})
	return lease.Lease, nil
}

// RenewLease extends a matching unexpired lease.
func (e *Executor) RenewLease(principalID, leaseID string) (Lease, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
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
	return lease.Lease, nil
}

// ReleaseLease begins release and returns only after cleanup is confirmed, or
// returns an error when quiescence/cleanup cannot be confirmed.
func (e *Executor) ReleaseLease(ctx context.Context, principalID, leaseID string) (Lease, error) {
	if ctx == nil {
		return Lease{}, fmt.Errorf("release: nil context")
	}

	// A caller disconnect must not abandon cleanup. The release runs under its
	// own bounded budget so the desktop is either confirmed released or the
	// executor is faulted; the caller only decides how long it waits.
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.releaseBudget())
	defer cancel()

	e.mu.Lock()
	lease, err := e.matchingLeaseLocked(principalID, leaseID)
	if err != nil {
		if retained, ok := e.releasedLeases[leaseID]; ok && retained.PrincipalID == principalID {
			e.mu.Unlock()
			return retainedForRelease(retained)
		}
		e.mu.Unlock()
		return Lease{}, err
	}
	if lease.State == LeaseStateFailed {
		failed := lease.Lease
		e.mu.Unlock()
		return failed, ErrLeaseReleaseUnconfirmed
	}
	if lease.State == LeaseStateReleasing {
		e.mu.Unlock()
		if err := e.waitLeaseFinal(releaseCtx, leaseID); err != nil {
			status, statusErr := e.LeaseStatus(principalID, leaseID)
			if statusErr != nil {
				return Lease{}, statusErr
			}
			return status, fmt.Errorf("%w: %v", ErrLeaseReleaseUnconfirmed, err)
		}
		return e.LeaseStatus(principalID, leaseID)
	}
	lease.State = LeaseStateReleasing
	generation := lease.Generation
	if e.leaseTimer != nil {
		e.leaseTimer.Stop()
		e.leaseTimer = nil
	}
	active := e.active
	e.releaseCount++
	e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrLeaseExpired)
	e.cond.Broadcast()
	e.mu.Unlock()

	if active != nil && active.cancel != nil {
		active.cancel()
	}
	defer e.endRelease()
	if err := e.finalizeRelease(releaseCtx, leaseID, generation); err != nil {
		return Lease{}, err
	}
	return e.LeaseStatus(principalID, leaseID)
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
	lease.State = LeaseStateReleasing
	e.leaseTimer = nil
	active := e.active
	e.releaseCount++
	e.drainQueueLocked(StatusUnavailable, EffectNotStarted, ErrLeaseExpired)
	e.cond.Broadcast()
	e.mu.Unlock()

	if active != nil && active.cancel != nil {
		active.cancel()
	}
	go func() {
		defer e.endRelease()
		ctx, cancel := context.WithTimeout(context.Background(), e.releaseBudget())
		defer cancel()
		_ = e.finalizeRelease(ctx, leaseID, generation)
	}()
}

func (e *Executor) finalizeRelease(ctx context.Context, leaseID string, generation uint64) error {
	if err := e.waitIdle(ctx); err != nil {
		e.fault()
		e.retainLease(leaseID, generation, LeaseStateFailed)
		return fmt.Errorf("%w: %v", ErrLeaseReleaseUnconfirmed, err)
	}

	e.cleanupMu.Lock()
	err := e.backend.Cleanup(ctx)
	e.cleanupMu.Unlock()
	if err != nil {
		e.fault()
		e.retainLease(leaseID, generation, LeaseStateFailed)
		return fmt.Errorf("%w: %v", ErrLeaseReleaseUnconfirmed, err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lease == nil || e.lease.ID != leaseID || e.lease.Generation != generation {
		return ErrLeaseExpired
	}
	released := e.lease.Lease
	released.State = LeaseStateReleased
	e.lease = nil
	e.leaseTimer = nil
	e.retainLeaseLocked(released)
	e.cond.Broadcast()
	return nil
}

func (e *Executor) releaseBudget() time.Duration {
	return e.commandTimeout + e.cleanupTimeout
}

func (e *Executor) endRelease() {
	e.mu.Lock()
	if e.releaseCount > 0 {
		e.releaseCount--
	}
	e.cond.Broadcast()
	e.mu.Unlock()
}

func (e *Executor) retainLease(leaseID string, generation uint64, state LeaseState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lease != nil && e.lease.ID == leaseID && e.lease.Generation == generation {
		released := e.lease.Lease
		released.State = state
		e.lease = nil
		e.leaseTimer = nil
		e.retainLeaseLocked(released)
	}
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
	if e.lease == nil || e.lease.ID != j.leaseID || e.lease.Generation != j.leaseGeneration {
		return false
	}
	return e.lease.State == LeaseStateLeased && e.now().Before(e.lease.ExpiresAt)
}

func (e *Executor) waitIdle(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active == nil && len(e.queue) == 0 {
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
	for e.active != nil || len(e.queue) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		e.cond.Wait()
	}
	return nil
}

func (e *Executor) waitLeaseFinal(ctx context.Context, leaseID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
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
	for {
		if e.lease == nil || e.lease.ID != leaseID || e.lease.State != LeaseStateReleasing {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		e.cond.Wait()
	}
}

func randomHex(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}
