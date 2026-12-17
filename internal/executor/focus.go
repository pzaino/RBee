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
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/pkg/api"
)

// FocusSnapshot is the public executor view of one focus observation. Token is
// empty unless State is known.
type FocusSnapshot struct {
	State  desktop.FocusState
	Info   desktop.Info
	Bounds desktop.Rect
	Token  string
}

func generateFocusKey() ([32]byte, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return key, err
	}
	return key, nil
}

// FocusObservationSupported reports whether the injected backend implements
// live focus observation.
func (e *Executor) FocusObservationSupported() bool {
	return e.focusObserver != nil
}

// FocusGuardSupported reports whether guarded commands can be checked. Guard
// support implies observation support.
func (e *Executor) FocusGuardSupported() bool {
	return e.focusObserver != nil
}

// ObserveFocus reads live root geometry and focus through the serial worker.
// It does not require a desktop lease.
func (e *Executor) ObserveFocus(ctx context.Context) (FocusSnapshot, error) {
	return e.runFocusJob(ctx, nil)
}

// ObserveFocusWithCharge reads live focus after atomically reserving one work
// unit. The charge is skipped when the read is rejected before admission.
func (e *Executor) ObserveFocusWithCharge(ctx context.Context, charge WorkCharger) (FocusSnapshot, error) {
	return e.runFocusJob(ctx, charge)
}

func (e *Executor) runFocusJob(ctx context.Context, charge WorkCharger) (FocusSnapshot, error) {
	if e.focusObserver == nil {
		return FocusSnapshot{}, desktop.ErrUnsupported
	}
	if ctx == nil {
		return FocusSnapshot{}, fmt.Errorf("focus: nil context")
	}
	if err := ctx.Err(); err != nil {
		return FocusSnapshot{}, wrapAdmission(err)
	}
	jobCtx, cancel := context.WithTimeout(ctx, e.commandTimeout)
	j := &job{ctx: jobCtx, focus: true, done: make(chan struct{}), cancel: cancel}

	e.mu.Lock()
	state := e.state
	if state != StateReady || e.cleanupPending || e.cleanupRunning ||
		(e.lease != nil && e.lease.State == LeaseStateReleasing) {
		e.mu.Unlock()
		cancel()
		if state == StateDraining {
			return FocusSnapshot{}, wrapAdmission(ErrShuttingDown)
		}
		return FocusSnapshot{}, wrapAdmission(ErrUnavailable)
	}
	if len(e.queue) >= e.queueCapacity {
		e.mu.Unlock()
		cancel()
		return FocusSnapshot{}, wrapAdmission(ErrQueueFull)
	}
	if err := jobCtx.Err(); err != nil {
		e.mu.Unlock()
		cancel()
		return FocusSnapshot{}, wrapAdmission(err)
	}
	if charge != nil {
		if err := charge(1); err != nil {
			e.mu.Unlock()
			cancel()
			return FocusSnapshot{}, wrapAdmission(err)
		}
		e.metrics.WorkUnitsAdmitted(metrics.WorkFocus, 1)
	}
	e.queue = append(e.queue, j)
	e.recordJobAdmittedLocked(j)
	e.cond.Signal()
	e.mu.Unlock()

	select {
	case <-j.done:
		cancel()
		return focusSnapshotFromOutcome(j.outcome, jobCtx)
	case <-jobCtx.Done():
		e.cancelQueuedOrActive(j, jobCtx.Err())
		<-j.done
		cancel()
		return focusSnapshotFromOutcome(j.outcome, jobCtx)
	}
}

func focusSnapshotFromOutcome(outcome Outcome, ctx context.Context) (FocusSnapshot, error) {
	if outcome.Status == StatusCompleted && outcome.Focus != nil {
		return FocusSnapshot{
			State:  outcome.Focus.State,
			Info:   outcome.Focus.Info,
			Bounds: outcome.Focus.Bounds,
			Token:  outcome.FocusToken,
		}, nil
	}
	return FocusSnapshot{}, focusError(outcome, ctx)
}

func focusError(outcome Outcome, ctx context.Context) error {
	switch outcome.Status {
	case StatusUnavailable:
		if errors.Is(outcome.Err, ErrShuttingDown) {
			return ErrShuttingDown
		}
		if errors.Is(outcome.Err, desktop.ErrUnsupported) {
			return desktop.ErrUnsupported
		}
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

// applyFocusObservationLocked updates the single current observed focus tuple
// and returns its token (empty for none/unknown). It must be called with e.mu
// held. Unchanged known observations keep the token; any observed state,
// window, bounds or display-generation change advances the revision and
// invalidates the previous token.
func (e *Executor) applyFocusObservationLocked(obs desktop.FocusObservation) (desktop.FocusObservation, string) {
	state := obs.State
	windowID := uint32(0)
	bounds := desktop.Rect{}
	switch state {
	case desktop.FocusStateKnown:
		if obs.WindowID == 0 || !validFocusBounds(obs.Bounds) {
			state = desktop.FocusStateUnknown
		} else {
			windowID = obs.WindowID
			bounds = obs.Bounds
		}
	case desktop.FocusStateNone, desktop.FocusStateUnknown:
	default:
		state = desktop.FocusStateUnknown
	}
	info := obs.Info
	if info.DisplayBounds.Width <= 0 || info.DisplayBounds.Height <= 0 {
		state = desktop.FocusStateUnknown
		windowID = 0
		bounds = desktop.Rect{}
	}
	normalized := desktop.FocusObservation{State: state, Info: info, WindowID: windowID, Bounds: bounds}
	same := e.focusObserved &&
		e.focusState == state &&
		e.focusInfo == info &&
		e.focusWindowID == windowID &&
		e.focusBounds == bounds
	if !same {
		e.focusObserved = true
		e.focusState = state
		e.focusInfo = info
		e.focusWindowID = windowID
		e.focusBounds = bounds
		e.focusRevision++
		if state == desktop.FocusStateKnown {
			e.focusToken = e.computeFocusTokenLocked(info, windowID, bounds)
		} else {
			e.focusToken = ""
		}
	}
	if info.DisplayBounds.Width > 0 && info.DisplayBounds.Height > 0 {
		e.geometry = info
		e.geometrySet = true
	}
	if state == desktop.FocusStateKnown {
		return normalized, e.focusToken
	}
	return normalized, ""
}

func (e *Executor) computeFocusTokenLocked(info desktop.Info, windowID uint32, bounds desktop.Rect) string {
	mac := hmac.New(sha256.New, e.focusKey[:])
	writeFocusString(mac, "rbee-focus-token-v1")
	writeFocusString(mac, e.instanceID)
	writeFocusString(mac, e.desktopID)
	writeFocusUint64(mac, e.focusRevision)
	writeFocusUint64(mac, info.GeometryGeneration)
	writeFocusRect(mac, info.DisplayBounds)
	writeFocusUint64(mac, uint64(windowID))
	writeFocusRect(mac, bounds)
	return hex.EncodeToString(mac.Sum(nil))
}

type focusByteWriter interface {
	Write([]byte) (int, error)
}

func writeFocusString(writer focusByteWriter, value string) {
	writeFocusUint64(writer, uint64(len(value)))
	_, _ = writer.Write([]byte(value))
}

func writeFocusUint64(writer focusByteWriter, value uint64) {
	var buffer [8]byte
	binary.BigEndian.PutUint64(buffer[:], value)
	_, _ = writer.Write(buffer[:])
}

func writeFocusRect(writer focusByteWriter, rect desktop.Rect) {
	writeFocusUint64(writer, uint64(int64(rect.X)))
	writeFocusUint64(writer, uint64(int64(rect.Y)))
	writeFocusUint64(writer, uint64(int64(rect.Width)))
	writeFocusUint64(writer, uint64(int64(rect.Height)))
}

func focusTokensEqual(actual, expected string) bool {
	if len(actual) != len(expected) || len(actual) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

func validFocusBounds(bounds desktop.Rect) bool {
	if bounds.Width <= 0 || bounds.Height <= 0 {
		return false
	}
	maxInt := int(^uint(0) >> 1)
	minInt := -maxInt - 1
	if bounds.X > maxInt-bounds.Width || bounds.Y > maxInt-bounds.Height {
		return false
	}
	if bounds.X < minInt || bounds.Y < minInt {
		return false
	}
	return true
}

func (e *Executor) observeFocusForGuard(j *job) (desktop.FocusObservation, string, error) {
	if e.focusObserver == nil {
		return desktop.FocusObservation{}, "", fmt.Errorf("%w: focus guard unsupported", desktop.ErrUnsupported)
	}
	if err := j.ctx.Err(); err != nil {
		return desktop.FocusObservation{}, "", err
	}
	if !e.jobLeaseValid(j) {
		return desktop.FocusObservation{}, "", ErrLeaseExpired
	}
	obs, err := e.focusObserver.ObserveFocus(j.ctx)
	if err != nil {
		return desktop.FocusObservation{}, "", err
	}
	if err := j.ctx.Err(); err != nil {
		return desktop.FocusObservation{}, "", err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if j.committed || e.active != j {
		return desktop.FocusObservation{}, "", context.Canceled
	}
	if e.state != StateReady || e.cleanupPending || e.cleanupRunning || (e.lease != nil && e.lease.State == LeaseStateReleasing) {
		if e.state == StateDraining {
			return desktop.FocusObservation{}, "", ErrShuttingDown
		}
		return desktop.FocusObservation{}, "", ErrUnavailable
	}
	if !e.leaseValidForJobLocked(j) {
		return desktop.FocusObservation{}, "", ErrLeaseExpired
	}
	normalized, token := e.applyFocusObservationLocked(obs)
	return normalized, token, nil
}

func (e *Executor) checkFocusGuard(j *job, command api.Command, checkJobState func() error) error {
	obs, token, err := e.observeFocusForGuard(j)
	if err != nil {
		return err
	}
	if err := checkJobState(); err != nil {
		return err
	}
	if command.RequiresGeometry() {
		if obs.Info.GeometryGeneration != *command.ExpectedGeneration {
			return fmt.Errorf("%w: expected %d, got %d", desktop.ErrStaleGeometry,
				*command.ExpectedGeneration, obs.Info.GeometryGeneration)
		}
	}
	if obs.State != desktop.FocusStateKnown || !focusTokensEqual(token, command.ExpectedFocus) {
		return fmt.Errorf("%w: observed focus state %s", desktop.ErrStaleFocus, obs.State)
	}
	return nil
}
