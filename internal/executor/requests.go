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
	"fmt"
	"strings"
	"time"

	"github.com/pzaino/RBee/pkg/api"
)

var (
	// ErrRequestConflict reports reuse of a request identifier for a
	// different command set.
	ErrRequestConflict = errors.New("request id conflict")
	// ErrOutcomeCapacity reports that the bounded outcome registry cannot
	// admit another distinct request identifier.
	ErrOutcomeCapacity = errors.New("outcome registry capacity exhausted")
)

// RequestMeta binds an optional idempotency key to the request kind. The
// executor derives the exact command fingerprint from the submitted commands.
type RequestMeta struct {
	ID   string
	Kind string
}

// RequestOutcome is the recorded state of one request identifier.
type RequestOutcome struct {
	RequestID       string
	LeaseID         string
	LeaseGeneration uint64
	InstanceID      string
	Outcome         Outcome
	Terminal        bool
}

type requestKey struct {
	principalID string
	requestID   string
}

type requestRecord struct {
	fingerprint     [32]byte
	leaseID         string
	leaseGeneration uint64
	instanceID      string
	outcome         Outcome
	terminal        bool
	completedAt     time.Time
	closedAt        time.Time
	done            chan struct{}
}

// requestWorkCost returns the native-work charge for one immutable command
// set. Scroll costs one unit per detent; every other logical command costs one.
func (e *Executor) requestWorkCost(commands []api.Command) (int, error) {
	total := 0
	maxInt := int(^uint(0) >> 1)
	for i, command := range commands {
		cost := 1
		if command.Action == api.ActionScroll {
			if err := command.ValidateV2WithLimits(api.Limits{MaxScrollMagnitude: e.maxScrollMagnitude}); err != nil {
				return 0, fmt.Errorf("command %d: %w", i, err)
			}
			magnitude, err := api.ScrollMagnitude(command.DX, command.DY)
			if err != nil {
				return 0, fmt.Errorf("command %d: %w", i, err)
			}
			cost = magnitude
		}
		if command.HasExpectedFocus() {
			if err := command.ValidateV2WithLimits(api.Limits{MaxScrollMagnitude: e.maxScrollMagnitude}); err != nil {
				return 0, fmt.Errorf("command %d: %w", i, err)
			}
			guardChecks := 1
			if (command.Action == api.ActionClick || command.Action == api.ActionRightClick) && command.HasTarget() {
				guardChecks = 2
			}
			if cost > maxInt-guardChecks {
				return 0, fmt.Errorf("%w: work cost overflows", api.ErrInvalidParameter)
			}
			cost += guardChecks
		}
		if total > maxInt-cost {
			return 0, fmt.Errorf("%w: work cost overflows", api.ErrInvalidParameter)
		}
		total += cost
	}
	return total, nil
}

// SubmitLeaseRequest admits one validated job with optional request-ID
// deduplication. A terminal recorded outcome is returned without any native
// call. An in-flight duplicate waits for the original result rather than
// starting a second job.
func (e *Executor) SubmitLeaseRequest(ctx context.Context, commands []api.Command, principalID, leaseID string, meta RequestMeta) (Outcome, error) {
	return e.submitLeaseRequest(ctx, commands, principalID, leaseID, meta, nil)
}

func (e *Executor) submitLeaseRequest(ctx context.Context, commands []api.Command, principalID, leaseID string, meta RequestMeta, charge WorkCharger) (Outcome, error) {
	if ctx == nil {
		return Outcome{}, fmt.Errorf("submit: nil context")
	}
	if err := ctx.Err(); err != nil {
		return Outcome{}, err
	}
	if len(commands) == 0 {
		return Outcome{}, fmt.Errorf("submit: empty command set")
	}
	if strings.TrimSpace(leaseID) == "" {
		return Outcome{}, ErrLeaseRequired
	}
	workCost, err := e.requestWorkCost(commands)
	if err != nil {
		return Outcome{}, err
	}
	commands = append([]api.Command(nil), commands...)
	var fingerprint [32]byte
	if meta.ID != "" {
		if err := api.ValidateRequestID(meta.ID); err != nil {
			return Outcome{}, err
		}
		switch meta.Kind {
		case api.RequestKindSingle, api.RequestKindBatch, api.RequestKindV2Single, api.RequestKindV2Batch:
		default:
			return Outcome{}, fmt.Errorf("invalid request kind")
		}
		fingerprint = api.RequestFingerprint(meta.Kind, commands)
	}

	key := requestKey{principalID: principalID, requestID: meta.ID}
	e.mu.Lock()
	if meta.ID != "" {
		if record := e.requestRecordLocked(key, e.now()); record != nil {
			if record.fingerprint != fingerprint || record.leaseID != leaseID {
				e.metrics.RequestConflict()
				e.mu.Unlock()
				return Outcome{}, ErrRequestConflict
			}
			if record.terminal {
				e.metrics.RequestReplayTerminal()
				outcome := record.outcome
				outcome.Replayed = true
				e.mu.Unlock()
				return outcome, nil
			}
			e.metrics.RequestReplayCoalescing()
			done := record.done
			e.mu.Unlock()
			select {
			case <-done:
				e.mu.Lock()
				outcome := record.outcome
				e.mu.Unlock()
				outcome.Replayed = true
				return outcome, nil
			case <-ctx.Done():
				return Outcome{}, ctx.Err()
			}
		}
	}

	state := e.state
	if state != StateReady {
		e.mu.Unlock()
		if state == StateDraining {
			return Outcome{}, ErrShuttingDown
		}
		return Outcome{}, ErrUnavailable
	}
	if e.cleanupPending || e.cleanupRunning {
		e.mu.Unlock()
		return Outcome{}, ErrUnavailable
	}
	if e.lease == nil {
		e.mu.Unlock()
		return Outcome{}, ErrLeaseNotFound
	}
	if e.lease.State != LeaseStateLeased {
		e.mu.Unlock()
		return Outcome{}, ErrLeaseExpired
	}
	if err := e.leaseValidLocked(principalID, leaseID); err != nil {
		e.mu.Unlock()
		return Outcome{}, err
	}
	if len(e.queue) >= e.queueCapacity {
		e.mu.Unlock()
		return Outcome{}, ErrQueueFull
	}
	if meta.ID != "" {
		e.purgeRequestsLocked(e.now())
		if len(e.requests) >= e.outcomeCapacity {
			e.mu.Unlock()
			return Outcome{}, ErrOutcomeCapacity
		}
	}
	if err := ctx.Err(); err != nil {
		e.mu.Unlock()
		return Outcome{}, err
	}

	jobTimeout := e.commandTimeout
	jobContext := ctx
	if meta.ID != "" {
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining < jobTimeout {
				jobTimeout = remaining
			}
		}
		jobContext = context.WithoutCancel(ctx)
	}
	if jobTimeout <= 0 {
		e.mu.Unlock()
		return Outcome{}, ErrExecutionTimeout
	}
	if charge != nil {
		if err := charge(workCost); err != nil {
			e.mu.Unlock()
			return Outcome{}, err
		}
		e.metrics.WorkUnitsAdmitted(commandWorkKind(len(commands)), workCost)
	}
	jobCtx, cancel := context.WithTimeout(jobContext, jobTimeout)
	j := &job{
		ctx:         jobCtx,
		commands:    commands,
		principalID: principalID,
		leaseID:     leaseID,
		requestID:   meta.ID,
		requestKind: meta.Kind,
		done:        make(chan struct{}),
		cancel:      cancel,
	}
	j.leaseGeneration = e.lease.Generation
	if meta.ID != "" {
		record := &requestRecord{
			fingerprint:     fingerprint,
			leaseID:         leaseID,
			leaseGeneration: e.lease.Generation,
			instanceID:      e.instanceID,
			done:            make(chan struct{}),
		}
		e.requests[key] = record
		j.request = record
	}
	e.queue = append(e.queue, j)
	e.recordJobAdmittedLocked(j)
	e.cond.Signal()
	e.mu.Unlock()

	if meta.ID != "" {
		<-j.done
		cancel()
		return j.outcome, nil
	}
	select {
	case <-j.done:
		cancel()
		return j.outcome, nil
	case <-ctx.Done():
		e.cancelQueuedOrActive(j, ctx.Err())
		<-j.done
		cancel()
		return j.outcome, nil
	}
}

// RequestOutcome returns the recorded state of one request identifier owned by
// the principal. Found is false after the retention window or eviction.
func (e *Executor) RequestOutcome(principalID, requestID string) (RequestOutcome, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := requestKey{principalID: principalID, requestID: requestID}
	record := e.requestRecordLocked(key, e.now())
	if record == nil {
		return RequestOutcome{}, false
	}
	return RequestOutcome{
		RequestID:       requestID,
		LeaseID:         record.leaseID,
		LeaseGeneration: record.leaseGeneration,
		InstanceID:      record.instanceID,
		Outcome:         record.outcome,
		Terminal:        record.terminal,
	}, true
}

// completeRequestLocked publishes the terminal outcome to the request record.
// It must be called with e.mu held, before the owning job result is delivered.
func (e *Executor) completeRequestLocked(j *job, outcome Outcome) {
	if j.request == nil || j.request.terminal {
		return
	}
	j.request.outcome = outcome
	j.request.terminal = true
	j.request.completedAt = e.now()
	close(j.request.done)
}

// commitJobLocked is the single linearisation point for a job's terminal
// outcome. It publishes the same immutable value to the original waiter, the
// request registry and any coalesced retries.
func (e *Executor) commitJobLocked(j *job, outcome Outcome) {
	if j.committed {
		return
	}
	if j.maintenance {
		outcome = e.finalizeMaintenanceOutcomeLocked(j, outcome)
	}
	if j.focus && outcome.Status == StatusCompleted && outcome.Focus != nil {
		if e.state == StateReady && !e.cleanupPending && !e.cleanupRunning &&
			(e.lease == nil || e.lease.State != LeaseStateReleasing) {
			normalized, token := e.applyFocusObservationLocked(*outcome.Focus)
			*outcome.Focus = normalized
			outcome.FocusToken = token
		} else {
			outcome.Focus = nil
			outcome.Status = StatusUnavailable
			outcome.Effect = EffectNotStarted
			outcome.Err = ErrUnavailable
		}
	}
	if outcome.RequestID == "" {
		outcome.RequestID = j.requestID
	}
	if outcome.InstanceID == "" {
		outcome.InstanceID = e.instanceID
	}
	if outcome.LeaseID == "" {
		outcome.LeaseID = j.leaseID
	}
	if outcome.LeaseGeneration == 0 {
		outcome.LeaseGeneration = j.leaseGeneration
	}
	terminalAt := e.currentTime()
	started := !j.startedAt.IsZero()
	var duration time.Duration
	if started {
		duration = nonNegativeDuration(terminalAt.Sub(j.startedAt))
	}
	exactKind := e.jobKindExactForJob(j)
	statusMetric := jobStatusMetric(outcome.Status)
	effectMetric := jobEffectMetric(outcome.Effect)
	e.metrics.JobTerminal(e.jobKindForJob(j), statusMetric, effectMetric, duration, started)
	e.metrics.JobTerminalCorrelation(exactKind, statusMetric, effectMetric)
	if isInputJob(j) {
		e.metrics.JobCompletedLogical(exactKind, outcome.Completed)
	}
	if !j.admittedAt.IsZero() {
		e.metrics.JobAdmissionToTerminal(exactKind, nonNegativeDuration(terminalAt.Sub(j.admittedAt)))
	}
	if started {
		if source, ok := probeSourceForJob(j); ok {
			e.metrics.ProbeOutcome(source, probeResultForStatus(outcome.Status))
			e.metrics.ProbeDuration(source, duration)
		}
	}
	if j.maintenance {
		if e.maintenanceJob == j {
			e.maintenanceJob = nil
		}
		if j.cancel != nil {
			j.cancel()
		}
	}
	j.outcome = outcome
	j.committed = true
	if j.request != nil {
		e.completeRequestLocked(j, outcome)
	}
	close(j.done)
	e.cond.Broadcast()
}

func (e *Executor) closeLeaseRequestsLocked(leaseID string, generation uint64, now time.Time) {
	for _, record := range e.requests {
		if record.leaseID == leaseID && record.leaseGeneration == generation && record.closedAt.IsZero() {
			record.closedAt = now
		}
	}
}

func (e *Executor) requestRecordLocked(key requestKey, now time.Time) *requestRecord {
	record := e.requests[key]
	if record == nil {
		return nil
	}
	if e.lease != nil && record.leaseID == e.lease.ID && record.leaseGeneration == e.lease.Generation &&
		e.lease.State == LeaseStateLeased {
		return record
	}
	if !record.terminal || record.closedAt.IsZero() {
		return record
	}
	base := record.completedAt
	if record.closedAt.After(base) {
		base = record.closedAt
	}
	if now.Sub(base) > e.outcomeRetention {
		delete(e.requests, key)
		return nil
	}
	return record
}

func (e *Executor) purgeRequestsLocked(now time.Time) {
	for key, record := range e.requests {
		if !record.terminal || record.closedAt.IsZero() {
			continue
		}
		base := record.completedAt
		if record.closedAt.After(base) {
			base = record.closedAt
		}
		if now.Sub(base) > e.outcomeRetention {
			delete(e.requests, key)
		}
	}
}
