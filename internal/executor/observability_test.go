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
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/pkg/api"
)

func observabilityConfig(timeout, interval time.Duration, logger *slog.Logger) Config {
	return Config{
		QueueCapacity:      4,
		CommandTimeout:     timeout,
		DesktopID:          "vdi-test",
		LeaseDuration:      time.Minute,
		CleanupTimeout:     time.Second,
		OutcomeRetention:   time.Minute,
		OutcomeCapacity:    64,
		MaxScrollMagnitude: 10,
		ProbeInterval:      interval,
		Logger:             logger,
	}
}

func newObservabilityExecutor(t *testing.T, backend desktop.Backend, timeout, interval time.Duration, logger *slog.Logger, lease bool) *Executor {
	t.Helper()
	exec, err := New(backend, observabilityConfig(timeout, interval, logger))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 2*time.Second)
	if err := exec.Probe(probeCtx); err != nil {
		cancelProbe()
		t.Fatalf("Probe: %v", err)
	}
	cancelProbe()
	if lease {
		acquired, err := exec.AcquireLease("test")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		testLeaseIDs[exec] = acquired.ID
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})
	return exec
}

func d05RenderMetrics(t *testing.T, exec *Executor) string {
	t.Helper()
	payload, err := metrics.Render(exec.MetricsSnapshot())
	if err != nil {
		t.Fatalf("metrics.Render: %v", err)
	}
	return string(payload)
}

func d05MetricValue(t *testing.T, payload, sample string) string {
	t.Helper()
	prefix := sample + " "
	for _, line := range strings.Split(payload, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	t.Fatalf("metric sample %q not found", sample)
	return ""
}

func d05WaitFor(t *testing.T, timeout time.Duration, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func TestMaintenanceProbeDisabledByZeroInterval(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, false)
	if snapshot := exec.Snapshot(); snapshot.ProbeInterval != 0 || !snapshot.LastProbeSuccess.IsZero() {
		t.Fatalf("disabled maintenance snapshot = %#v", snapshot)
	}
	time.Sleep(30 * time.Millisecond)
	if got := countOperations(backend, desktopfake.OpInfo); got != 1 {
		t.Fatalf("disabled maintenance Info calls = %d, want startup probe only", got)
	}
}

func TestMaintenanceProbeIdleUpdatePreservesLeaseFocusAndState(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(desktop.FocusStateKnown, 77, desktop.Rect{X: 10, Y: 20, Width: 30, Height: 40})
	exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, true)
	if _, err := exec.ObserveFocus(context.Background()); err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}

	exec.mu.Lock()
	focusRevision := exec.focusRevision
	focusToken := exec.focusToken
	focusState := exec.focusState
	focusWindowID := exec.focusWindowID
	focusBounds := exec.focusBounds
	focusInfo := exec.focusInfo
	focusObserved := exec.focusObserved
	leaseID := exec.lease.ID
	leaseGeneration := exec.lease.Generation
	leaseState := exec.lease.State
	leaseExpiry := exec.lease.ExpiresAt
	exec.mu.Unlock()

	beforeInfo := countOperations(backend, desktopfake.OpInfo)
	beforeFocus := countOperations(backend, desktopfake.OpFocus)
	beforeInput := len(inputOperations(backend))
	updated := desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2}
	backend.SetInfo(updated)

	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
		t.Fatalf("idle lease maintenance skip = %v, want none", skip)
	}
	d05WaitFor(t, 2*time.Second, "maintenance geometry and probe age update", func() bool {
		snapshot := exec.Snapshot()
		return snapshot.GeometryLoaded && snapshot.Geometry == updated && !snapshot.LastProbeSuccess.IsZero()
	})
	if got := countOperations(backend, desktopfake.OpInfo) - beforeInfo; got != 1 {
		t.Fatalf("maintenance Info calls = %d, want 1", got)
	}
	if got := countOperations(backend, desktopfake.OpFocus) - beforeFocus; got != 0 {
		t.Fatalf("maintenance called focus observer %d times", got)
	}
	if ops := inputOperations(backend); len(ops) != beforeInput {
		t.Fatalf("maintenance generated extra input operations: %#v", ops)
	}

	exec.mu.Lock()
	defer exec.mu.Unlock()
	if exec.focusRevision != focusRevision || exec.focusToken != focusToken ||
		exec.focusState != focusState || exec.focusWindowID != focusWindowID ||
		exec.focusBounds != focusBounds || exec.focusInfo != focusInfo ||
		exec.focusObserved != focusObserved {
		t.Fatalf("maintenance mutated focus state: rev %d/%d token %q/%q state %q/%q window %d/%d bounds %#v/%#v obs %v/%v",
			exec.focusRevision, focusRevision, exec.focusToken, focusToken, exec.focusState, focusState,
			exec.focusWindowID, focusWindowID, exec.focusBounds, focusBounds, exec.focusObserved, focusObserved)
	}
	if exec.lease == nil || exec.lease.ID != leaseID || exec.lease.Generation != leaseGeneration ||
		exec.lease.State != leaseState || !exec.lease.ExpiresAt.Equal(leaseExpiry) {
		t.Fatalf("maintenance mutated lease state: %#v", exec.lease)
	}
	if len(exec.requests) != 0 {
		t.Fatalf("maintenance created request records: %d", len(exec.requests))
	}
}

func TestMaintenanceProbePeriodicTickerRunsAndStops(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	exec := newObservabilityExecutor(t, backend, time.Second, 15*time.Millisecond, logger, false)
	d05WaitFor(t, 2*time.Second, "periodic maintenance probes", func() bool {
		return countOperations(backend, desktopfake.OpInfo) >= 3
	})
	exec.BeginShutdown()
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Wait(waitCtx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if err := exec.Cleanup(waitCtx); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if state := exec.Snapshot().State; state != StateDraining {
		t.Fatalf("state after clean shutdown = %q, want draining", state)
	}
	infoAfterStop := countOperations(backend, desktopfake.OpInfo)
	time.Sleep(40 * time.Millisecond)
	if got := countOperations(backend, desktopfake.OpInfo); got != infoAfterStop {
		t.Fatalf("periodic probe continued after shutdown: %d -> %d", infoAfterStop, got)
	}
	transitionLines := 0
	for _, line := range strings.Split(logBuf.String(), "\n") {
		if strings.Contains(line, "executor state transition") {
			transitionLines++
		}
	}
	if transitionLines != 2 {
		t.Fatalf("state transition log lines = %d, want ready and draining only: %s", transitionLines, logBuf.String())
	}
}

func TestMaintenanceProbeSkipsIneligibleStates(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	unprobed, err := New(backend, observabilityConfig(time.Second, 0, nil))
	if err != nil {
		t.Fatalf("New unprobed: %v", err)
	}
	t.Cleanup(func() {
		unprobed.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = unprobed.Wait(ctx)
		_ = unprobed.Cleanup(ctx)
	})
	if skip := unprobed.scheduleMaintenance(); skip != metrics.MaintenanceSkipStarting {
		t.Fatalf("starting skip = %v, want starting", skip)
	}
	if got := countOperations(backend, desktopfake.OpInfo); got != 0 {
		t.Fatalf("starting maintenance called Info %d times", got)
	}
	if payload := d05RenderMetrics(t, unprobed); d05MetricValue(t, payload, `rbee_maintenance_probe_skips_total{reason="starting"}`) != "1" {
		t.Fatalf("starting skip metric = %s, want 1", d05MetricValue(t, payload, `rbee_maintenance_probe_skips_total{reason="starting"}`))
	}

	exec := newObservabilityExecutor(t, backend, 2*time.Second, 0, nil, true)
	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
		t.Fatalf("eligible skip = %v", skip)
	}
	d05WaitFor(t, 2*time.Second, "baseline maintenance success", func() bool {
		return !exec.Snapshot().LastProbeSuccess.IsZero()
	})
	infoBaseline := countOperations(backend, desktopfake.OpInfo)

	// Busy under active client work.
	block := backend.BlockNext(desktopfake.OpMove)
	moveDone := make(chan Outcome, 1)
	go func() {
		outcome, _ := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 2}}, "test", testLeaseIDs[exec])
		moveDone <- outcome
	}()
	waitForStarted(t, block.Started())
	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipBusy {
		t.Fatalf("busy skip = %v, want busy", skip)
	}
	if got := countOperations(backend, desktopfake.OpInfo); got != infoBaseline {
		t.Fatalf("busy maintenance called Info: %d -> %d", infoBaseline, got)
	}
	block.Release()
	if outcome := <-moveDone; outcome.Status != StatusCompleted {
		t.Fatalf("move outcome = %#v", outcome)
	}

	// Releasing lease state (fenced before cleanup start).
	exec.mu.Lock()
	exec.lease.State = LeaseStateReleasing
	exec.mu.Unlock()
	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipReleasing {
		t.Fatalf("releasing skip = %v, want releasing", skip)
	}
	exec.mu.Lock()
	exec.lease.State = LeaseStateLeased
	exec.mu.Unlock()

	// Invalid/expired lease state before its timer fires.
	exec.mu.Lock()
	originalExpiry := exec.lease.ExpiresAt
	exec.lease.ExpiresAt = exec.now().Add(-time.Second)
	exec.mu.Unlock()
	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipLeaseInvalid {
		t.Fatalf("lease-invalid skip = %v, want lease_invalid", skip)
	}
	exec.mu.Lock()
	exec.lease.ExpiresAt = originalExpiry
	exec.mu.Unlock()

	// Cleanup and release in flight.
	cleanupBlock := backend.BlockNext(desktopfake.OpCleanup)
	releaseDone := make(chan error, 1)
	go func() {
		_, releaseErr := exec.ReleaseLease(context.Background(), "test", testLeaseIDs[exec])
		releaseDone <- releaseErr
	}()
	waitForStarted(t, cleanupBlock.Started())
	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipCleanup {
		t.Fatalf("cleanup skip = %v, want cleanup", skip)
	}
	if got := countOperations(backend, desktopfake.OpInfo); got != infoBaseline {
		t.Fatalf("cleanup maintenance called Info: %d -> %d", infoBaseline, got)
	}
	cleanupBlock.Release()
	if err := <-releaseDone; err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	skipPayload := d05RenderMetrics(t, exec)
	for _, reason := range []string{"busy", "releasing", "lease_invalid", "cleanup"} {
		if got := d05MetricValue(t, skipPayload, `rbee_maintenance_probe_skips_total{reason="`+reason+`"}`); got != "1" {
			t.Fatalf("skip reason %s = %s, want 1", reason, got)
		}
	}

	// Draining state.
	drainingBackend := desktopfake.New()
	drainingBackend.SetInfo(testGeometry())
	draining := newObservabilityExecutor(t, drainingBackend, time.Second, 0, nil, false)
	drainingInfo := countOperations(drainingBackend, desktopfake.OpInfo)
	draining.BeginShutdown()
	if skip := draining.scheduleMaintenance(); skip != metrics.MaintenanceSkipDraining {
		t.Fatalf("draining skip = %v, want draining", skip)
	}
	if got := countOperations(drainingBackend, desktopfake.OpInfo); got != drainingInfo {
		t.Fatalf("draining maintenance called Info: %d -> %d", drainingInfo, got)
	}
	if payload := d05RenderMetrics(t, draining); d05MetricValue(t, payload, `rbee_maintenance_probe_skips_total{reason="draining"}`) != "1" {
		t.Fatalf("draining skip metric = %s, want 1", d05MetricValue(t, payload, `rbee_maintenance_probe_skips_total{reason="draining"}`))
	}
}

func TestMaintenanceProbeSkipsFaultedState(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, true)
	backend.FailNext(desktopfake.OpMove, desktop.ErrUnavailable)
	outcome, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusUnavailable {
		t.Fatalf("outcome = %#v", outcome)
	}
	waitForState(t, exec, StateFaulted)
	infoBaseline := countOperations(backend, desktopfake.OpInfo)
	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipFaulted {
		t.Fatalf("faulted skip = %v, want faulted", skip)
	}
	if got := countOperations(backend, desktopfake.OpInfo); got != infoBaseline {
		t.Fatalf("faulted maintenance called Info: %d -> %d", infoBaseline, got)
	}
	faultPayload := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, faultPayload, `rbee_maintenance_probe_skips_total{reason="faulted"}`); got != "1" {
		t.Fatalf("faulted skip metric = %s, want 1", got)
	}
}

func TestMaintenanceProbeSingleFlightAndSerialised(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, false)
	block := backend.BlockNext(desktopfake.OpInfo)
	defer block.Release()
	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
		t.Fatalf("first maintenance skip = %v", skip)
	}
	waitForStarted(t, block.Started())
	if got := countOperations(backend, desktopfake.OpInfo); got != 2 {
		t.Fatalf("Info calls with one active maintenance = %d, want startup+maintenance", got)
	}
	for i := 0; i < 5; i++ {
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipBusy {
			t.Fatalf("tick %d during active maintenance skip = %v, want busy", i, skip)
		}
	}
	snapshot := exec.Snapshot()
	if !snapshot.Active || !snapshot.MaintenanceActive || snapshot.QueueLen != 0 {
		t.Fatalf("active maintenance snapshot = %#v, want active with empty queue", snapshot)
	}
	if got := countOperations(backend, desktopfake.OpInfo); got != 2 {
		t.Fatalf("skipped ticks called Info: got %d, want 2", got)
	}
	block.Release()
	d05WaitFor(t, 2*time.Second, "single maintenance completion", func() bool {
		snapshot := exec.Snapshot()
		return !snapshot.Active && !snapshot.MaintenanceActive && !snapshot.LastProbeSuccess.IsZero()
	})
	if got := countOperations(backend, desktopfake.OpInfo); got != 2 {
		t.Fatalf("Info calls after maintenance = %d, want 2", got)
	}
	if backend.MaxActive() > 1 {
		t.Fatalf("peak backend active calls = %d, want <= 1", backend.MaxActive())
	}
	payload := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, payload, `rbee_executor_jobs_admitted_total{kind="maintenance_probe"}`); got != "1" {
		t.Fatalf("maintenance admitted = %s, want 1", got)
	}
	if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="success"}`); got != "1" {
		t.Fatalf("maintenance success = %s, want 1", got)
	}
}

func TestMaintenanceProbeCooperativeStopCancellationDoesNotFault(t *testing.T) {
	t.Run("shutdown", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, 5*time.Second, 0, nil, true)
		oldGeometry := exec.Snapshot().Geometry
		updated := desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2}
		backend.SetInfo(updated)
		block := backend.BlockNext(desktopfake.OpInfo)
		defer block.Release()
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
			t.Fatalf("schedule skip = %v", skip)
		}
		waitForStarted(t, block.Started())
		exec.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := exec.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if err := exec.Cleanup(ctx); err != nil {
			t.Fatalf("Cleanup after cooperative stop cancellation: %v", err)
		}
		snapshot := exec.Snapshot()
		if snapshot.State != StateDraining {
			t.Fatalf("state = %q, want draining (not faulted)", snapshot.State)
		}
		if snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
			t.Fatalf("stopped maintenance mutated geometry/age: %#v", snapshot)
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="cancelled"}`); got != "1" {
			t.Fatalf("cancelled maintenance count = %s, want 1", got)
		}
		for _, reason := range []string{"maintenance_probe_failure", "maintenance_probe_timeout", "display_unavailable", "execution_timeout"} {
			if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="`+reason+`"}`); got != "0" {
				t.Fatalf("fault reason %s = %s, want 0", reason, got)
			}
		}
	})

	t.Run("release", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, 5*time.Second, 0, nil, true)
		oldGeometry := exec.Snapshot().Geometry
		updated := desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2}
		backend.SetInfo(updated)
		block := backend.BlockNext(desktopfake.OpInfo)
		defer block.Release()
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
			t.Fatalf("schedule skip = %v", skip)
		}
		waitForStarted(t, block.Started())
		released, err := exec.ReleaseLease(context.Background(), "test", testLeaseIDs[exec])
		if err != nil {
			t.Fatalf("ReleaseLease: %v", err)
		}
		if released.State != LeaseStateReleased {
			t.Fatalf("released lease state = %q", released.State)
		}
		snapshot := exec.Snapshot()
		if snapshot.State != StateReady {
			t.Fatalf("state after release = %q, want ready", snapshot.State)
		}
		if snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
			t.Fatalf("cancelled maintenance mutated geometry/age: %#v", snapshot)
		}
		if snapshot.LeaseID != "" {
			t.Fatalf("lease still active after release: %q", snapshot.LeaseID)
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="cancelled"}`); got != "1" {
			t.Fatalf("cancelled maintenance count = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_executor_faulted`); got != "0" {
			t.Fatalf("faulted gauge = %s, want 0", got)
		}
	})
}

func TestMaintenanceProbeGenuineFailureAndTimeoutFault(t *testing.T) {
	t.Run("failure", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, false)
		oldGeometry := exec.Snapshot().Geometry
		backend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2})
		backend.FailNext(desktopfake.OpInfo, errors.New("synthetic maintenance failure"))
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
			t.Fatalf("schedule skip = %v", skip)
		}
		waitForState(t, exec, StateFaulted)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := exec.Wait(ctx); err != nil {
			t.Fatalf("Wait after fault: %v", err)
		}
		snapshot := exec.Snapshot()
		if snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
			t.Fatalf("failed maintenance mutated geometry/age: %#v", snapshot)
		}
		infoAfterFailure := countOperations(backend, desktopfake.OpInfo)
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipFaulted {
			t.Fatalf("post-fault skip = %v, want faulted", skip)
		}
		if got := countOperations(backend, desktopfake.OpInfo); got != infoAfterFailure {
			t.Fatalf("post-fault maintenance called Info: %d -> %d", infoAfterFailure, got)
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="maintenance_probe_failure"}`); got != "1" {
			t.Fatalf("maintenance fault count = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="failure"}`); got != "1" {
			t.Fatalf("maintenance failure result = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_executor_faulted`); got != "1" {
			t.Fatalf("faulted gauge = %s, want 1", got)
		}
	})

	t.Run("timeout noncooperative", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, 80*time.Millisecond, 0, nil, false)
		oldGeometry := exec.Snapshot().Geometry
		backend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2})
		block := backend.BlockNextNonCooperative(desktopfake.OpInfo)
		defer block.Release()
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
			t.Fatalf("schedule skip = %v", skip)
		}
		waitForStarted(t, block.Started())
		waitForState(t, exec, StateFaulted)
		beforeRelease := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, beforeRelease, `rbee_executor_faults_total{reason="maintenance_probe_timeout"}`); got != "1" {
			t.Fatalf("timeout fault count before release = %s, want 1", got)
		}
		if got := d05MetricValue(t, beforeRelease, `rbee_executor_jobs_terminal_total{kind="maintenance_probe",status="timeout"}`); got != "1" {
			t.Fatalf("terminal timeout before release = %s, want 1", got)
		}
		if got := d05MetricValue(t, beforeRelease, `rbee_executor_job_duration_seconds_count{kind="maintenance_probe"}`); got != "1" {
			t.Fatalf("duration count before release = %s, want 1", got)
		}
		block.Release()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := exec.Wait(ctx); err != nil {
			t.Fatalf("Wait after late return: %v", err)
		}
		snapshot := exec.Snapshot()
		if snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
			t.Fatalf("late fenced maintenance mutated geometry/age: %#v", snapshot)
		}
		afterRelease := d05RenderMetrics(t, exec)
		for _, sample := range []string{
			`rbee_executor_faults_total{reason="maintenance_probe_timeout"}`,
			`rbee_maintenance_probes_total{result="timeout"}`,
			`rbee_executor_jobs_terminal_total{kind="maintenance_probe",status="timeout"}`,
			`rbee_executor_job_duration_seconds_count{kind="maintenance_probe"}`,
		} {
			before := d05MetricValue(t, beforeRelease, sample)
			after := d05MetricValue(t, afterRelease, sample)
			if before != "1" || after != "1" {
				t.Fatalf("sample %s before=%s after=%s, want exactly 1 (no duplicate counter)", sample, before, after)
			}
		}
	})

	t.Run("timeout cooperative", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, 60*time.Millisecond, 0, nil, false)
		block := backend.BlockNext(desktopfake.OpInfo)
		defer block.Release()
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
			t.Fatalf("schedule skip = %v", skip)
		}
		waitForStarted(t, block.Started())
		waitForState(t, exec, StateFaulted)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := exec.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="maintenance_probe_timeout"}`); got != "1" {
			t.Fatalf("cooperative timeout fault count = %s, want 1", got)
		}
	})
}

func TestMaintenanceProbeLoggingBoundedRedactedTextAndJson(t *testing.T) {
	formats := []string{"json", "text"}
	for _, format := range formats {
		t.Run(format+" idle ticks", func(t *testing.T) {
			backend := desktopfake.New()
			backend.SetInfo(testGeometry())
			var logBuf bytes.Buffer
			var handler slog.Handler
			options := &slog.HandlerOptions{Level: slog.LevelDebug}
			if format == "json" {
				handler = slog.NewJSONHandler(&logBuf, options)
			} else {
				handler = slog.NewTextHandler(&logBuf, options)
			}
			logger := slog.New(handler)
			exec := newObservabilityExecutor(t, backend, time.Second, 15*time.Millisecond, logger, false)
			d05WaitFor(t, 2*time.Second, "several periodic probes", func() bool {
				return countOperations(backend, desktopfake.OpInfo) >= 4
			})
			exec.BeginShutdown()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := exec.Wait(ctx); err != nil {
				t.Fatalf("Wait: %v", err)
			}
			_ = exec.Cleanup(ctx)
			logged := logBuf.String()
			transitions := 0
			for _, line := range strings.Split(logged, "\n") {
				if strings.Contains(line, "executor state transition") {
					transitions++
				}
			}
			if transitions != 2 {
				t.Fatalf("transition log count = %d, want 2, log=%s", transitions, logged)
			}
			for _, want := range []string{"startup_probe_succeeded", "shutdown_requested"} {
				if !strings.Contains(logged, want) {
					t.Fatalf("log %q missing %q", logged, want)
				}
			}
			if strings.Contains(logged, "maintenance_probe") {
				t.Fatalf("successful idle probes produced per-tick failure logs: %s", logged)
			}
		})

		t.Run(format+" fault redaction and no duplicates", func(t *testing.T) {
			backend := desktopfake.New()
			backend.SetInfo(testGeometry())
			var logBuf bytes.Buffer
			var handler slog.Handler
			options := &slog.HandlerOptions{Level: slog.LevelDebug}
			if format == "json" {
				handler = slog.NewJSONHandler(&logBuf, options)
			} else {
				handler = slog.NewTextHandler(&logBuf, options)
			}
			logger := slog.New(handler)
			exec := newObservabilityExecutor(t, backend, time.Second, 0, logger, false)
			backend.FailNext(desktopfake.OpInfo, errors.New("CANARY-RAW-BACKEND-ERROR"))
			if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
				t.Fatalf("schedule skip = %v", skip)
			}
			waitForState(t, exec, StateFaulted)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := exec.Wait(ctx); err != nil {
				t.Fatalf("Wait: %v", err)
			}
			_ = exec.Cleanup(ctx)
			_ = exec.scheduleMaintenance()
			logged := logBuf.String()
			faultLines := 0
			transitionLines := 0
			for _, line := range strings.Split(logged, "\n") {
				if strings.Contains(line, "executor state transition") {
					transitionLines++
				}
				if strings.Contains(line, "to="+string(StateFaulted)) || strings.Contains(line, `"to":"faulted"`) {
					faultLines++
				}
			}
			if transitionLines != 2 || faultLines != 1 {
				t.Fatalf("transition lines=%d fault lines=%d, want 2/1, log=%s", transitionLines, faultLines, logged)
			}
			for _, want := range []string{"startup_probe_succeeded", "maintenance_probe_failure"} {
				if !strings.Contains(logged, want) {
					t.Fatalf("log %q missing %q", logged, want)
				}
			}
			if strings.Contains(logged, "CANARY-RAW-BACKEND-ERROR") {
				t.Fatalf("fault log leaked raw backend error: %s", logged)
			}
		})
	}
}

func TestExecutorMetricsAccountingAndQueuePeak(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(desktop.FocusStateKnown, 12, desktop.Rect{X: 1, Y: 2, Width: 30, Height: 40})
	exec := newObservabilityExecutor(t, backend, 2*time.Second, 0, nil, true)

	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
		t.Fatalf("maintenance schedule skip = %v", skip)
	}
	d05WaitFor(t, 2*time.Second, "maintenance completion", func() bool {
		return !exec.Snapshot().LastProbeSuccess.IsZero()
	})
	payload := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, payload, `rbee_executor_jobs_admitted_total{kind="startup_probe"}`); got != "1" {
		t.Fatalf("startup probe admitted = %s", got)
	}
	if got := d05MetricValue(t, payload, `rbee_executor_jobs_admitted_total{kind="maintenance_probe"}`); got != "1" {
		t.Fatalf("maintenance admitted = %s", got)
	}
	if got := d05MetricValue(t, payload, `rbee_executor_jobs_terminal_total{kind="maintenance_probe",status="completed"}`); got != "1" {
		t.Fatalf("maintenance terminal completed = %s", got)
	}
	if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="success"}`); got != "1" {
		t.Fatalf("maintenance success result = %s", got)
	}
	if got := d05MetricValue(t, payload, `rbee_lease_transitions_total{state="leased"}`); got != "1" {
		t.Fatalf("lease leased transition = %s", got)
	}
	if got := d05MetricValue(t, payload, "rbee_lease_active"); got != "1" {
		t.Fatalf("lease active = %s", got)
	}

	recorder := &focusChargeRecorder{}
	if _, err := exec.SubmitLeaseRequestWithCharge(context.Background(),
		[]api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec], RequestMeta{}, recorder.charger()); err != nil {
		t.Fatalf("single submit: %v", err)
	}
	if got := recorder.values(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("single charges = %v, want [1]", got)
	}

	commands := []api.Command{{Action: api.ActionClick}}
	meta := RequestMeta{ID: "metrics-request", Kind: api.RequestKindV2Single}
	replayRecorder := &focusChargeRecorder{}
	if _, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta, replayRecorder.charger()); err != nil {
		t.Fatalf("idempotent submit: %v", err)
	}
	if _, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta, replayRecorder.charger()); err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if _, err := exec.SubmitLeaseRequestWithCharge(context.Background(), []api.Command{{Action: api.ActionType, Value: "x"}}, "test", testLeaseIDs[exec], meta, replayRecorder.charger()); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("conflict error = %v, want ErrRequestConflict", err)
	}
	if got := replayRecorder.values(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("idempotent charges = %v, want one accepted charge", got)
	}

	batchRecorder := &focusChargeRecorder{}
	if _, err := exec.SubmitLeaseRequestWithCharge(context.Background(),
		[]api.Command{{Action: api.ActionClick}, {Action: api.ActionType, Value: "a"}},
		"test", testLeaseIDs[exec], RequestMeta{}, batchRecorder.charger()); err != nil {
		t.Fatalf("batch submit: %v", err)
	}
	if got := batchRecorder.values(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("batch charge = %v, want [2]", got)
	}

	geometryCharged := 0
	if _, err := exec.GeometryWithCharge(context.Background(), func(work int) error {
		geometryCharged = work
		return nil
	}); err != nil {
		t.Fatalf("GeometryWithCharge: %v", err)
	}
	if geometryCharged != 1 {
		t.Fatalf("geometry charge = %d, want 1", geometryCharged)
	}

	focusCharged := 0
	if _, err := exec.ObserveFocusWithCharge(context.Background(), func(work int) error {
		focusCharged = work
		return nil
	}); err != nil {
		t.Fatalf("ObserveFocusWithCharge: %v", err)
	}
	if focusCharged != 1 {
		t.Fatalf("focus charge = %d, want 1", focusCharged)
	}

	// Fill queue behind an active command to exercise the peak-depth gauge.
	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()
	moveDone := make(chan Outcome, 1)
	go func() {
		outcome, _ := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "test", testLeaseIDs[exec])
		moveDone <- outcome
	}()
	waitForStarted(t, block.Started())
	queueDone := make(chan Outcome, 1)
	go func() {
		outcome, _ := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec])
		queueDone <- outcome
	}()
	waitForQueueLength(t, exec, 1)
	if peak := exec.Snapshot().QueuePeak; peak < 1 {
		t.Fatalf("queue peak = %d, want >= 1", peak)
	}
	block.Release()
	if outcome := <-moveDone; outcome.Status != StatusCompleted {
		t.Fatalf("active move outcome = %#v", outcome)
	}
	if outcome := <-queueDone; outcome.Status != StatusCompleted {
		t.Fatalf("queued click outcome = %#v", outcome)
	}

	released, err := exec.ReleaseLease(context.Background(), "test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if released.State != LeaseStateReleased {
		t.Fatalf("released state = %q", released.State)
	}

	payload = d05RenderMetrics(t, exec)
	checks := map[string]string{
		`rbee_executor_jobs_admitted_total{kind="command_single"}`:                    "4",
		`rbee_executor_jobs_admitted_total{kind="command_batch"}`:                     "1",
		`rbee_executor_work_units_admitted_total{kind="command_single"}`:              "2",
		`rbee_executor_work_units_admitted_total{kind="command_batch"}`:               "2",
		`rbee_executor_work_units_admitted_total{kind="geometry"}`:                    "1",
		`rbee_executor_work_units_admitted_total{kind="focus"}`:                       "1",
		`rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`: "4",
		`rbee_executor_jobs_terminal_total{kind="command_batch",status="completed"}`:  "1",
		`rbee_executor_jobs_admitted_total{kind="geometry"}`:                          "1",
		`rbee_executor_jobs_admitted_total{kind="focus"}`:                             "1",
		`rbee_executor_jobs_admitted_total{kind="cleanup"}`:                           "1",
		`rbee_executor_jobs_terminal_total{kind="cleanup",status="completed"}`:        "1",
		`rbee_cleanup_runs_total{result="completed"}`:                                 "1",
		`rbee_lease_transitions_total{state="releasing"}`:                             "1",
		`rbee_lease_transitions_total{state="released"}`:                              "1",
		`rbee_request_replays_total`:                                                  "1",
		`rbee_request_conflicts_total`:                                                "1",
		`rbee_executor_job_effects_total{effect="dispatched"}`:                        "5",
	}
	for sample, want := range checks {
		if got := d05MetricValue(t, payload, sample); got != want {
			t.Fatalf("metric %s = %s, want %s", sample, got, want)
		}
	}
	if got := d05MetricValue(t, payload, "rbee_lease_active"); got != "0" {
		t.Fatalf("lease active after release = %s, want 0", got)
	}
	if got := d05MetricValue(t, payload, `rbee_lease_transitions_total{state="failed"}`); got != "0" {
		t.Fatalf("lease failed transitions = %s, want 0", got)
	}
}

func TestQueuedCancellationMetricsAreCountedOnceWithoutDuration(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, 2*time.Second, 0, nil, true)
	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()
	activeDone := make(chan Outcome, 1)
	go func() {
		outcome, _ := exec.SubmitLease(context.Background(),
			[]api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "test", testLeaseIDs[exec])
		activeDone <- outcome
	}()
	waitForStarted(t, block.Started())

	queuedCtx, cancelQueued := context.WithCancel(context.Background())
	queuedDone := make(chan Outcome, 1)
	go func() {
		outcome, _ := exec.SubmitLease(queuedCtx,
			[]api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec])
		queuedDone <- outcome
	}()
	waitForQueueLength(t, exec, 1)
	cancelQueued()
	select {
	case outcome := <-queuedDone:
		if outcome.Status != StatusCancelled || outcome.Effect != EffectNotStarted {
			t.Fatalf("queued cancellation outcome = %#v", outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued cancellation did not complete")
	}
	mid := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, mid, `rbee_executor_jobs_admitted_total{kind="command_single"}`); got != "2" {
		t.Fatalf("admitted command_single after queued cancel = %s, want 2", got)
	}
	if got := d05MetricValue(t, mid, `rbee_executor_jobs_terminal_total{kind="command_single",status="cancelled"}`); got != "1" {
		t.Fatalf("cancelled queued terminal = %s, want 1", got)
	}
	if got := d05MetricValue(t, mid, `rbee_executor_job_duration_seconds_count{kind="command_single"}`); got != "0" {
		t.Fatalf("unstarted queued cancellation recorded duration count = %s, want 0", got)
	}
	block.Release()
	if outcome := <-activeDone; outcome.Status != StatusCompleted {
		t.Fatalf("active command outcome = %#v", outcome)
	}
	final := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, final, `rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`); got != "1" {
		t.Fatalf("completed terminal = %s, want 1", got)
	}
	if got := d05MetricValue(t, final, `rbee_executor_jobs_terminal_total{kind="command_single",status="cancelled"}`); got != "1" {
		t.Fatalf("cancelled terminal after active completion = %s, want 1", got)
	}
	if got := d05MetricValue(t, final, `rbee_executor_job_duration_seconds_count{kind="command_single"}`); got != "1" {
		t.Fatalf("started command duration count = %s, want 1", got)
	}
}

func TestFencedLateReturnDoesNotDoubleCountMetrics(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, 100*time.Millisecond, 0, nil, true)
	block := backend.BlockNextNonCooperative(desktopfake.OpMove)
	defer block.Release()
	recorder := &focusChargeRecorder{}
	done := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(),
			[]api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "test", testLeaseIDs[exec],
			RequestMeta{}, recorder.charger())
		if err != nil {
			t.Errorf("SubmitLeaseRequestWithCharge: %v", err)
		}
		done <- outcome
	}()
	waitForStarted(t, block.Started())
	waitForState(t, exec, StateFaulted)
	beforeRelease := d05RenderMetrics(t, exec)
	if got := recorder.values(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("fenced job charges = %v, want [1]", got)
	}
	block.Release()
	select {
	case outcome := <-done:
		if outcome.Status != StatusTimeout || outcome.Effect != EffectUnknown {
			t.Fatalf("fenced outcome = %#v", outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fenced job did not return")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	afterRelease := d05RenderMetrics(t, exec)
	samples := []string{
		`rbee_executor_jobs_admitted_total{kind="command_single"}`,
		`rbee_executor_work_units_admitted_total{kind="command_single"}`,
		`rbee_executor_jobs_terminal_total{kind="command_single",status="timeout"}`,
		`rbee_executor_job_duration_seconds_count{kind="command_single"}`,
		`rbee_executor_faults_total{reason="execution_timeout"}`,
		`rbee_executor_job_effects_total{effect="unknown"}`,
	}
	for _, sample := range samples {
		before := d05MetricValue(t, beforeRelease, sample)
		after := d05MetricValue(t, afterRelease, sample)
		if before != after {
			t.Fatalf("sample %s changed after late worker return: %s -> %s", sample, before, after)
		}
	}
	for _, sample := range []string{
		`rbee_executor_jobs_admitted_total{kind="command_single"}`,
		`rbee_executor_work_units_admitted_total{kind="command_single"}`,
		`rbee_executor_jobs_terminal_total{kind="command_single",status="timeout"}`,
		`rbee_executor_job_duration_seconds_count{kind="command_single"}`,
		`rbee_executor_faults_total{reason="execution_timeout"}`,
		`rbee_executor_job_effects_total{effect="unknown"}`,
	} {
		if got := d05MetricValue(t, afterRelease, sample); got != "1" {
			t.Fatalf("sample %s = %s, want exactly 1", sample, got)
		}
	}
}
