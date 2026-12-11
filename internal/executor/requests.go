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
	RequestID string
	Outcome   Outcome
	Terminal  bool
}

type requestKey struct {
	principalID string
	requestID   string
}

type requestRecord struct {
	fingerprint [32]byte
	outcome     Outcome
	terminal    bool
	completedAt time.Time
	done        chan struct{}
}

// SubmitLeaseRequest admits one validated job with optional request-ID
// deduplication. A terminal recorded outcome is returned without any native
// call. An in-flight duplicate waits for the original result rather than
// starting a second job.
func (e *Executor) SubmitLeaseRequest(ctx context.Context, commands []api.Command, principalID, leaseID string, meta RequestMeta) (Outcome, error) {
	if ctx == nil {
		return Outcome{}, fmt.Errorf("submit: nil context")
	}
	if len(commands) == 0 {
		return Outcome{}, fmt.Errorf("submit: empty command set")
	}
	if strings.TrimSpace(leaseID) == "" {
		return Outcome{}, ErrLeaseRequired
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

	jobTimeout := e.commandTimeout
	jobContext := ctx
	if meta.ID != "" {
		// An accepted idempotent request must finish even when the client
		// connection disappears, so a retry can retrieve its outcome. Keep the
		// absolute deadline captured by the handler, but not its cancellation.
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining < jobTimeout {
				jobTimeout = remaining
			}
		}
		jobContext = context.WithoutCancel(ctx)
	}
	if jobTimeout <= 0 {
		jobTimeout = time.Nanosecond
	}
	jobCtx, cancel := context.WithTimeout(jobContext, jobTimeout)
	j := &job{
		ctx:         jobCtx,
		commands:    commands,
		principalID: principalID,
		leaseID:     leaseID,
		result:      make(chan Outcome, 1),
		cancel:      cancel,
	}

	key := requestKey{principalID: principalID, requestID: meta.ID}
	e.mu.Lock()
	if meta.ID != "" {
		if record := e.requestRecordLocked(key, e.now()); record != nil {
			if record.fingerprint != fingerprint {
				e.mu.Unlock()
				cancel()
				return Outcome{}, ErrRequestConflict
			}
			if record.terminal {
				outcome := record.outcome
				outcome.Replayed = true
				e.mu.Unlock()
				cancel()
				return outcome, nil
			}
			done := record.done
			e.mu.Unlock()
			cancel()
			select {
			case <-done:
				e.mu.Lock()
				outcome := record.outcome
				outcome.Replayed = true
				e.mu.Unlock()
				return outcome, nil
			case <-ctx.Done():
				return Outcome{}, ctx.Err()
			}
		}
	}

	state := e.state
	if state != StateReady {
		e.mu.Unlock()
		cancel()
		if state == StateDraining {
			return Outcome{}, ErrShuttingDown
		}
		return Outcome{}, ErrUnavailable
	}
	if err := e.leaseValidLocked(principalID, leaseID); err != nil {
		e.mu.Unlock()
		cancel()
		return Outcome{}, err
	}
	j.leaseGeneration = e.lease.Generation
	if len(e.queue) >= e.queueCapacity {
		e.mu.Unlock()
		cancel()
		return Outcome{}, ErrQueueFull
	}
	if meta.ID != "" {
		if len(e.requests) >= e.outcomeCapacity {
			e.purgeRequestsLocked(e.now())
			if len(e.requests) >= e.outcomeCapacity && !e.evictRequestLocked() {
				e.mu.Unlock()
				cancel()
				return Outcome{}, ErrOutcomeCapacity
			}
		}
		record := &requestRecord{
			fingerprint: fingerprint,
			done:        make(chan struct{}),
		}
		e.requests[key] = record
		j.request = record
	}
	e.queue = append(e.queue, j)
	e.cond.Signal()
	e.mu.Unlock()

	select {
	case outcome := <-j.result:
		cancel()
		return outcome, nil
	case <-jobCtx.Done():
		e.cancelQueuedOrActive(j)
		outcome := <-j.result
		cancel()
		return outcome, nil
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
		RequestID: requestID,
		Outcome:   record.outcome,
		Terminal:  record.terminal,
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

func (e *Executor) requestRecordLocked(key requestKey, now time.Time) *requestRecord {
	record := e.requests[key]
	if record == nil {
		return nil
	}
	if record.terminal && now.Sub(record.completedAt) > e.outcomeRetention {
		delete(e.requests, key)
		return nil
	}
	return record
}

func (e *Executor) purgeRequestsLocked(now time.Time) {
	for key, record := range e.requests {
		if record.terminal && now.Sub(record.completedAt) > e.outcomeRetention {
			delete(e.requests, key)
		}
	}
}

func (e *Executor) evictRequestLocked() bool {
	var (
		oldestKey  requestKey
		oldestTime time.Time
		found      bool
	)
	for key, record := range e.requests {
		if !record.terminal {
			continue
		}
		if !found || record.completedAt.Before(oldestTime) {
			oldestKey = key
			oldestTime = record.completedAt
			found = true
		}
	}
	if found {
		delete(e.requests, oldestKey)
	}
	return found
}
