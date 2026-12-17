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
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/pkg/api"
)

func TestLifecycleLoggingNeverBlocksCriticalPathAndWaitIsBounded(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	handler := newBlockingLifecycleHandler()
	logger := slog.New(handler)
	exec, err := New(backend, observabilityConfig(time.Second, 0, logger))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var releaseOnce sync.Once
	unblock := func() {
		releaseOnce.Do(func() { close(handler.release) })
	}
	defer func() {
		unblock()
		exec.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = exec.Wait(ctx)
		_ = exec.Cleanup(ctx)
	}()

	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelProbe()
	probeDone := make(chan error, 1)
	go func() { probeDone <- exec.Probe(probeCtx) }()
	select {
	case err := <-probeDone:
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("Probe blocked on a stalled lifecycle log handler")
	}
	select {
	case <-handler.entered:
	case <-time.After(750 * time.Millisecond):
		t.Fatal("lifecycle consumer never started handling transition event")
	}

	lease, err := exec.AcquireLease("test")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	testLeaseIDs[exec] = lease.ID
	backend.FailNext(desktopfake.OpClick, desktop.ErrUnavailable)
	submitDone := make(chan Outcome, 1)
	go func() {
		outcome, submitErr := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", lease.ID)
		if submitErr != nil {
			t.Errorf("SubmitLease: %v", submitErr)
		}
		submitDone <- outcome
	}()
	select {
	case outcome := <-submitDone:
		if outcome.Status != StatusUnavailable {
			t.Fatalf("faulting outcome = %#v", outcome)
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("faulting submission blocked on a stalled lifecycle log handler")
	}
	waitForState(t, exec, StateFaulted)

	// Queue saturation while the consumer is stalled must remain bounded and
	// must not block the executor mutex.
	enqueueDone := make(chan struct{})
	go func() {
		exec.mu.Lock()
		for i := 0; i < lifecycleEventBuffer*4; i++ {
			exec.enqueueLifecycleEventLocked(StateReady, StateDraining, "synthetic_drop")
		}
		exec.mu.Unlock()
		close(enqueueDone)
	}()
	select {
	case <-enqueueDone:
	case <-time.After(750 * time.Millisecond):
		t.Fatal("bounded lifecycle event enqueue blocked while handler was stalled")
	}
	if got := len(exec.lifecycleEvents); got > cap(exec.lifecycleEvents) || got != lifecycleEventBuffer {
		t.Fatalf("lifecycle event buffer length = %d, want bounded full capacity %d", got, lifecycleEventBuffer)
	}

	exec.faultWithReason(metrics.FaultOther)
	payload := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="display_unavailable"}`); got != "1" {
		t.Fatalf("display_unavailable fault count = %s, want 1", got)
	}
	if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="other"}`); got != "0" {
		t.Fatalf("duplicate fault after fault transition counted: %s", got)
	}

	exec.BeginShutdown()
	waitStarted := time.Now()
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()
	if err := exec.Wait(waitCtx); err != nil {
		t.Fatalf("Wait with stalled log handler: %v", err)
	}
	if elapsed := time.Since(waitStarted); elapsed > 750*time.Millisecond {
		t.Fatalf("Wait with stalled log handler took %s, want bounded return", elapsed)
	}
	unblock()
	select {
	case <-exec.lifecycleDone:
	case <-time.After(time.Second):
		t.Fatal("single lifecycle log consumer did not join after release")
	}
	records := handler.recordsCopy()
	if len(records) < 2 || len(records) > lifecycleEventBuffer+2 {
		t.Fatalf("recorded lifecycle log count = %d, want bounded 2..%d", len(records), lifecycleEventBuffer+2)
	}
	faultLogs := 0
	syntheticLogs := 0
	for _, record := range records {
		to := ""
		reason := ""
		record.Attrs(func(attr slog.Attr) bool {
			switch attr.Key {
			case "to":
				to = attr.Value.String()
			case "reason":
				reason = attr.Value.String()
			}
			return true
		})
		if to == string(StateFaulted) {
			faultLogs++
		}
		if reason == "synthetic_drop" {
			syntheticLogs++
		}
	}
	if faultLogs != 1 {
		t.Fatalf("fault transition log count = %d, want exactly 1", faultLogs)
	}
	if syntheticLogs > lifecycleEventBuffer {
		t.Fatalf("synthetic logs = %d, exceeds bounded buffer %d", syntheticLogs, lifecycleEventBuffer)
	}
}

type blockingLifecycleHandler struct {
	entered   chan struct{}
	release   chan struct{}
	blockOnce sync.Once
	mu        sync.Mutex
	records   []slog.Record
}

func newBlockingLifecycleHandler() *blockingLifecycleHandler {
	return &blockingLifecycleHandler{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (h *blockingLifecycleHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *blockingLifecycleHandler) Handle(_ context.Context, record slog.Record) error {
	h.blockOnce.Do(func() {
		close(h.entered)
		<-h.release
	})
	h.mu.Lock()
	h.records = append(h.records, record.Clone())
	h.mu.Unlock()
	return nil
}

func (h *blockingLifecycleHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *blockingLifecycleHandler) WithGroup(string) slog.Handler      { return h }

func (h *blockingLifecycleHandler) recordsCopy() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.records...)
}

func TestMaintenanceObservationValidationRejectsInvalidNilError(t *testing.T) {
	cases := []struct {
		name string
		info desktop.Info
	}{
		{name: "zero generation", info: desktop.Info{DisplayBounds: desktop.Rect{Width: 1024, Height: 768}, GeometryGeneration: 0}},
		{name: "zero width", info: desktop.Info{DisplayBounds: desktop.Rect{Width: 0, Height: 768}, GeometryGeneration: 2}},
		{name: "negative height", info: desktop.Info{DisplayBounds: desktop.Rect{Width: 1024, Height: -1}, GeometryGeneration: 2}},
		{name: "non-root x", info: desktop.Info{DisplayBounds: desktop.Rect{X: 1, Width: 1024, Height: 768}, GeometryGeneration: 2}},
		{name: "negative y", info: desktop.Info{DisplayBounds: desktop.Rect{Y: -1, Width: 1024, Height: 768}, GeometryGeneration: 2}},
		{name: "negative width", info: desktop.Info{DisplayBounds: desktop.Rect{Width: -5, Height: 768}, GeometryGeneration: 2}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			backend := desktopfake.New()
			backend.SetInfo(testGeometry())
			exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, false)
			oldGeometry := exec.Snapshot().Geometry
			backend.SetInfo(tt.info)
			if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
				t.Fatalf("schedule skip = %v", skip)
			}
			waitForState(t, exec, StateFaulted)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := exec.Wait(ctx); err != nil {
				t.Fatalf("Wait: %v", err)
			}
			snapshot := exec.Snapshot()
			if snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
				t.Fatalf("invalid observation mutated cache: %#v", snapshot)
			}
			if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipFaulted {
				t.Fatalf("post-fault skip = %v", skip)
			}
			payload := d05RenderMetrics(t, exec)
			if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="maintenance_probe_failure"}`); got != "1" {
				t.Fatalf("maintenance fault count = %s, want 1", got)
			}
			if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="maintenance_probe_timeout"}`); got != "0" {
				t.Fatalf("maintenance timeout fault count = %s, want 0", got)
			}
			if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="failure"}`); got != "1" {
				t.Fatalf("maintenance failure result = %s, want 1", got)
			}
			if got := d05MetricValue(t, payload, `rbee_desktop_probe_outcomes_total{source="periodic",result="failure"}`); got != "1" {
				t.Fatalf("periodic probe failure outcome = %s, want 1", got)
			}
			if got := d05MetricValue(t, payload, `rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`); got != "0" {
				t.Fatalf("periodic probe success outcome = %s, want 0", got)
			}
		})
	}

	validRootMax := desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: int(^uint(0) >> 1), Height: int(^uint(0) >> 1)},
		GeometryGeneration: 1,
	}
	if err := validateDesktopObservation(validRootMax); err != nil {
		t.Fatalf("valid root-origin maximum bounds rejected: %v", err)
	}

	t.Run("startup probe invalid observation", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{Width: 0, Height: 600}, GeometryGeneration: 1})
		exec, err := New(backend, observabilityConfig(time.Second, 0, nil))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			exec.BeginShutdown()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = exec.Wait(ctx)
			_ = exec.Cleanup(ctx)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err = exec.Probe(ctx)
		if !errors.Is(err, errInvalidDesktopObservation) {
			t.Fatalf("Probe error = %v, want invalid desktop observation", err)
		}
		snapshot := exec.Snapshot()
		if snapshot.GeometryLoaded || snapshot.State != StateFaulted {
			t.Fatalf("startup invalid observation snapshot = %#v", snapshot)
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="startup_probe_failure"}`); got != "1" {
			t.Fatalf("startup probe fault count = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_desktop_probe_outcomes_total{source="startup",result="failure"}`); got != "1" {
			t.Fatalf("startup probe failure outcome = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_desktop_observation_known{source="startup"}`); got != "0" {
			t.Fatalf("startup observation known = %s, want 0", got)
		}
	})
}

func TestMaintenanceCommitSeamChecksCurrentStateStopContextAndLease(t *testing.T) {
	installSeam := func(t *testing.T, exec *Executor) (chan struct{}, func()) {
		t.Helper()
		hit := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		exec.mu.Lock()
		exec.maintenanceCommitBar = func() {
			close(hit)
			<-release
		}
		exec.mu.Unlock()
		return hit, unblock
	}
	waitSeam := func(t *testing.T, hit <-chan struct{}) {
		t.Helper()
		select {
		case <-hit:
		case <-time.After(2 * time.Second):
			t.Fatal("maintenance did not reach pre-commit seam")
		}
	}

	t.Run("shutdown before commit", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, false)
		oldGeometry := exec.Snapshot().Geometry
		updated := desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2}
		backend.SetInfo(updated)
		hit, unblock := installSeam(t, exec)
		defer unblock()
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
			t.Fatalf("schedule skip = %v", skip)
		}
		waitSeam(t, hit)
		if snapshot := exec.Snapshot(); snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
			t.Fatalf("staged observation applied before commit: %#v", snapshot)
		}
		if got := d05MetricValue(t, d05RenderMetrics(t, exec), `rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`); got != "0" {
			t.Fatalf("periodic success counted before commit: %s", got)
		}
		exec.BeginShutdown()
		unblock()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := exec.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if err := exec.Cleanup(ctx); err != nil {
			t.Fatalf("Cleanup: %v", err)
		}
		snapshot := exec.Snapshot()
		if snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
			t.Fatalf("shutdown-cancelled observation mutated cache: %#v", snapshot)
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="cancelled"}`); got != "1" {
			t.Fatalf("cancelled maintenance result = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_desktop_probe_outcomes_total{source="periodic",result="cancelled"}`); got != "1" {
			t.Fatalf("periodic cancelled outcome = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`); got != "0" {
			t.Fatalf("periodic success outcome = %s, want 0", got)
		}
		if got := d05MetricValue(t, payload, `rbee_desktop_probe_duration_seconds_count{source="periodic"}`); got != "1" {
			t.Fatalf("periodic probe duration count = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_executor_terminal_correlations_total{kind="maintenance_probe",status="cancelled",effect="not_started"}`); got != "1" {
			t.Fatalf("maintenance cancellation correlation = %s, want 1", got)
		}
		for _, reason := range []string{"maintenance_probe_failure", "maintenance_probe_timeout"} {
			if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="`+reason+`"}`); got != "0" {
				t.Fatalf("cancellation produced fault %s = %s", reason, got)
			}
		}
	})

	t.Run("lease invalid before commit", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, true)
		oldGeometry := exec.Snapshot().Geometry
		updated := desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2}
		backend.SetInfo(updated)
		hit, unblock := installSeam(t, exec)
		defer unblock()
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
			t.Fatalf("schedule skip = %v", skip)
		}
		waitSeam(t, hit)
		exec.mu.Lock()
		exec.lease.ExpiresAt = exec.now().Add(-time.Second)
		exec.mu.Unlock()
		unblock()
		d05WaitFor(t, 2*time.Second, "cancelled maintenance commit", func() bool {
			snapshot := exec.Snapshot()
			return !snapshot.Active && !snapshot.MaintenanceActive
		})
		time.Sleep(20 * time.Millisecond)
		snapshot := exec.Snapshot()
		if snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
			t.Fatalf("expired lease observation mutated cache: %#v", snapshot)
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="cancelled"}`); got != "1" {
			t.Fatalf("cancelled maintenance result = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`); got != "0" {
			t.Fatalf("periodic success outcome = %s, want 0", got)
		}
		if got := d05MetricValue(t, payload, `rbee_executor_faulted`); got != "0" {
			t.Fatalf("lease loss faulted executor: %s", got)
		}
	})

	t.Run("deadline expires during pre-commit seam", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec, err := New(backend, observabilityConfig(80*time.Millisecond, 0, nil))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			exec.BeginShutdown()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = exec.Wait(ctx)
			_ = exec.Cleanup(ctx)
		})
		probeCtx, cancelProbe := context.WithTimeout(context.Background(), 2*time.Second)
		if err := exec.Probe(probeCtx); err != nil {
			cancelProbe()
			t.Fatalf("Probe: %v", err)
		}
		cancelProbe()
		oldGeometry := exec.Snapshot().Geometry
		backend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2})
		hit, unblock := installSeam(t, exec)
		defer unblock()
		if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
			t.Fatalf("schedule skip = %v", skip)
		}
		waitSeam(t, hit)
		time.Sleep(120 * time.Millisecond)
		if state := exec.Snapshot().State; state != StateReady {
			t.Fatalf("state before seam release = %q, want ready", state)
		}
		unblock()
		waitForState(t, exec, StateFaulted)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := exec.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		snapshot := exec.Snapshot()
		if snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
			t.Fatalf("timed-out staged observation mutated cache: %#v", snapshot)
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="maintenance_probe_timeout"}`); got != "1" {
			t.Fatalf("maintenance timeout fault = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="timeout"}`); got != "1" {
			t.Fatalf("maintenance timeout result = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_maintenance_probes_total{result="success"}`); got != "0" {
			t.Fatalf("maintenance success result = %s, want 0", got)
		}
		if got := d05MetricValue(t, payload, `rbee_desktop_probe_outcomes_total{source="periodic",result="timeout"}`); got != "1" {
			t.Fatalf("periodic timeout outcome = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`); got != "0" {
			t.Fatalf("periodic success outcome = %s, want 0", got)
		}
		if got := d05MetricValue(t, payload, `rbee_executor_terminal_correlations_total{kind="maintenance_probe",status="timeout",effect="not_started"}`); got != "1" {
			t.Fatalf("maintenance timeout correlation = %s, want 1", got)
		}
	})
}

func TestMaintenanceLateReturnAfterFenceCannotReviveOrRecount(t *testing.T) {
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
	checks := map[string]string{
		`rbee_executor_faults_total{reason="maintenance_probe_timeout"}`:                                        "1",
		`rbee_maintenance_probes_total{result="timeout"}`:                                                       "1",
		`rbee_maintenance_probes_total{result="success"}`:                                                       "0",
		`rbee_desktop_probe_outcomes_total{source="periodic",result="timeout"}`:                                 "1",
		`rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`:                                 "0",
		`rbee_desktop_probe_duration_seconds_count{source="periodic"}`:                                          "1",
		`rbee_executor_terminal_correlations_total{kind="maintenance_probe",status="timeout",effect="unknown"}`: "1",
		`rbee_executor_job_duration_seconds_count{kind="maintenance_probe"}`:                                    "1",
	}
	for sample, want := range checks {
		if got := d05MetricValue(t, beforeRelease, sample); got != want {
			t.Fatalf("before late return sample %s = %s, want %s", sample, got, want)
		}
	}
	if got := d05MetricValue(t, beforeRelease, `rbee_executor_job_worker_duration_seconds_count{kind="maintenance_probe"}`); got != "0" {
		t.Fatalf("worker duration observed before worker returned: %s", got)
	}
	block.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	snapshot := exec.Snapshot()
	if snapshot.Geometry != oldGeometry || !snapshot.LastProbeSuccess.IsZero() {
		t.Fatalf("late maintenance return mutated cache: %#v", snapshot)
	}
	afterRelease := d05RenderMetrics(t, exec)
	for sample, want := range checks {
		if got := d05MetricValue(t, afterRelease, sample); got != want {
			t.Fatalf("after late return sample %s = %s, want %s", sample, got, want)
		}
	}
	if got := d05MetricValue(t, afterRelease, `rbee_executor_job_worker_duration_seconds_count{kind="maintenance_probe"}`); got != "1" {
		t.Fatalf("worker duration count after late return = %s, want 1", got)
	}
}

func TestMaintenanceSchedulerStopsOnFaultWhileWorkerBlocked(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	cfg := observabilityConfig(80*time.Millisecond, time.Hour, nil)
	exec, err := New(backend, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = exec.Wait(ctx)
		_ = exec.Cleanup(ctx)
	})
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 2*time.Second)
	if err := exec.Probe(probeCtx); err != nil {
		cancelProbe()
		t.Fatalf("Probe: %v", err)
	}
	cancelProbe()
	lease, err := exec.AcquireLease("test")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	block := backend.BlockNextNonCooperative(desktopfake.OpMove)
	done := make(chan Outcome, 1)
	go func() {
		outcome, submitErr := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "test", lease.ID)
		if submitErr != nil {
			t.Errorf("SubmitLease: %v", submitErr)
		}
		done <- outcome
	}()
	waitForStarted(t, block.Started())
	waitForState(t, exec, StateFaulted)
	select {
	case <-exec.maintenanceDone:
	case <-time.After(750 * time.Millisecond):
		t.Fatal("maintenanceDone did not close after fault while worker was blocked")
	}
	if !exec.Snapshot().Active {
		t.Fatal("worker unexpectedly returned before non-cooperative release")
	}
	blockedPayload := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, blockedPayload, `rbee_lease_ownership_state{state="failed"}`); got != "1" {
		t.Fatalf("faulted active lease ownership while worker blocked = %s, want failed=1", got)
	}
	block.Release()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked worker did not return after release")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	payload := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, payload, `rbee_executor_faults_total{reason="execution_timeout"}`); got != "1" {
		t.Fatalf("execution timeout fault count = %s, want 1", got)
	}
	if got := d05MetricValue(t, payload, `rbee_lease_ownership_state{state="none"}`); got != "1" {
		t.Fatalf("lease ownership after failed worker exit = %s, want none=1", got)
	}
	if got := d05MetricValue(t, payload, `rbee_cleanup_outcomes_total{kind="lease",outcome="unconfirmed"}`); got != "1" {
		t.Fatalf("faulted lease unconfirmed cleanup = %s, want 1", got)
	}
	if got := d05MetricValue(t, payload, `rbee_lease_operations_total{operation="release_unconfirmed"}`); got != "1" {
		t.Fatalf("faulted lease release_unconfirmed op = %s, want 1", got)
	}
}

func TestProbeKnownFlagsStartupPeriodicOutcomesAndDurations(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, false)
	initial := d05RenderMetrics(t, exec)
	checks := map[string]string{
		`rbee_desktop_observation_known{source="startup"}`:                      "1",
		`rbee_desktop_observation_known{source="periodic"}`:                     "0",
		`rbee_desktop_probe_outcomes_total{source="startup",result="success"}`:  "1",
		`rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`: "0",
		`rbee_desktop_probe_duration_seconds_count{source="startup"}`:           "1",
		`rbee_desktop_probe_duration_seconds_count{source="periodic"}`:          "0",
	}
	for sample, want := range checks {
		if got := d05MetricValue(t, initial, sample); got != want {
			t.Fatalf("initial sample %s = %s, want %s", sample, got, want)
		}
	}
	if got := d05MetricValue(t, initial, "rbee_desktop_startup_probe_last_success_timestamp_seconds"); got == "0" || got == "" {
		t.Fatalf("startup probe timestamp = %s, want non-zero", got)
	}
	if got := d05MetricValue(t, initial, "rbee_desktop_startup_probe_age_seconds"); got == "" {
		t.Fatal("startup probe age missing")
	}
	if got := d05MetricValue(t, initial, "rbee_desktop_probe_last_success_timestamp_seconds"); got != "0" {
		t.Fatalf("periodic probe timestamp before first probe = %s, want 0", got)
	}

	backend.SetInfo(desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2})
	if skip := exec.scheduleMaintenance(); skip != metrics.MaintenanceSkipNone {
		t.Fatalf("schedule skip = %v", skip)
	}
	d05WaitFor(t, 2*time.Second, "periodic probe success metric", func() bool {
		return d05MetricValue(t, d05RenderMetrics(t, exec), `rbee_desktop_observation_known{source="periodic"}`) == "1"
	})
	after := d05RenderMetrics(t, exec)
	for sample, want := range map[string]string{
		`rbee_desktop_observation_known{source="startup"}`:                      "1",
		`rbee_desktop_observation_known{source="periodic"}`:                     "1",
		`rbee_desktop_probe_outcomes_total{source="startup",result="success"}`:  "1",
		`rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`: "1",
		`rbee_desktop_probe_duration_seconds_count{source="startup"}`:           "1",
		`rbee_desktop_probe_duration_seconds_count{source="periodic"}`:          "1",
	} {
		if got := d05MetricValue(t, after, sample); got != want {
			t.Fatalf("after probe sample %s = %s, want %s", sample, got, want)
		}
	}
	if got := d05MetricValue(t, after, "rbee_desktop_probe_last_success_timestamp_seconds"); got == "0" || got == "" {
		t.Fatalf("periodic probe timestamp after success = %s", got)
	}
}

func TestReplayTerminalCoalescingAndExactKindMetrics(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, 2*time.Second, 0, nil, true)

	// No request ID, actual HTTP batch kind with one command.
	outcome, err := exec.SubmitLeaseRequest(context.Background(),
		[]api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec],
		RequestMeta{Kind: api.RequestKindV2Batch})
	if err != nil || outcome.Status != StatusCompleted {
		t.Fatalf("batch no-ID outcome = %#v, %v", outcome, err)
	}

	meta := RequestMeta{ID: "replay-terminal", Kind: api.RequestKindV2Single}
	commands := []api.Command{{Action: api.ActionClick}}
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta); err != nil {
		t.Fatalf("first request: %v", err)
	}
	replayed, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
	if err != nil || !replayed.Replayed || replayed.Status != StatusCompleted {
		t.Fatalf("terminal replay = %#v, %v", replayed, err)
	}

	coalesceMeta := RequestMeta{ID: "replay-coalesce", Kind: api.RequestKindV2Single}
	block := backend.BlockNext(desktopfake.OpClick)
	var releaseOnce sync.Once
	releaseBlock := func() { releaseOnce.Do(block.Release) }
	defer releaseBlock()
	firstDone := make(chan Outcome, 1)
	secondDone := make(chan Outcome, 1)
	go func() {
		result, submitErr := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], coalesceMeta)
		if submitErr != nil {
			t.Errorf("coalesce original: %v", submitErr)
		}
		firstDone <- result
	}()
	waitForStarted(t, block.Started())
	go func() {
		result, submitErr := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], coalesceMeta)
		if submitErr != nil {
			t.Errorf("coalesce duplicate: %v", submitErr)
		}
		secondDone <- result
	}()
	d05WaitFor(t, 2*time.Second, "coalescing replay metric", func() bool {
		payload := d05RenderMetrics(t, exec)
		return d05MetricValue(t, payload, "rbee_request_replay_coalescing_total") == "1"
	})
	inFlight := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, inFlight, "rbee_request_replay_terminal_total"); got != "1" {
		t.Fatalf("terminal replay during coalescing = %s, want 1", got)
	}
	if got := d05MetricValue(t, inFlight, `rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`); got != "2" {
		t.Fatalf("terminal jobs before coalesced completion = %s, want 2", got)
	}
	releaseBlock()
	first := <-firstDone
	second := <-secondDone
	if first.Status != StatusCompleted || second.Status != StatusCompleted || !second.Replayed {
		t.Fatalf("coalesced outcomes first=%#v second=%#v", first, second)
	}
	third, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], coalesceMeta)
	if err != nil || !third.Replayed || third.Status != StatusCompleted {
		t.Fatalf("post-completion terminal replay = %#v, %v", third, err)
	}

	payload := d05RenderMetrics(t, exec)
	checks := map[string]string{
		"rbee_request_replays_total":                                                                              "3",
		"rbee_request_replay_terminal_total":                                                                      "2",
		"rbee_request_replay_coalescing_total":                                                                    "1",
		"rbee_request_conflicts_total":                                                                            "0",
		`rbee_executor_jobs_admitted_total{kind="command_single"}`:                                                "3",
		`rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`:                             "3",
		`rbee_executor_job_duration_seconds_count{kind="command_single"}`:                                         "3",
		`rbee_executor_terminal_correlations_total{kind="command_batch",status="completed",effect="dispatched"}`:  "1",
		`rbee_executor_terminal_correlations_total{kind="command_single",status="completed",effect="dispatched"}`: "2",
		`rbee_executor_completed_logical_commands_total{kind="command_batch"}`:                                    "1",
		`rbee_executor_completed_logical_commands_total{kind="command_single"}`:                                   "2",
		`rbee_executor_job_queue_wait_seconds_count{kind="command_batch"}`:                                        "1",
		`rbee_executor_job_queue_wait_seconds_count{kind="command_single"}`:                                       "2",
		`rbee_executor_job_admission_to_terminal_seconds_count{kind="command_batch"}`:                             "1",
		`rbee_executor_job_admission_to_terminal_seconds_count{kind="command_single"}`:                            "2",
		`rbee_executor_job_worker_duration_seconds_count{kind="command_batch"}`:                                   "1",
		`rbee_executor_job_worker_duration_seconds_count{kind="command_single"}`:                                  "2",
		"rbee_outcome_registry_records":                                                                           "2",
	}
	for sample, want := range checks {
		if got := d05MetricValue(t, payload, sample); got != want {
			t.Fatalf("sample %s = %s, want %s", sample, got, want)
		}
	}
}

func TestOutcomeRegistryGaugesDoNotPurgeOrScan(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, 2*time.Second, 0, nil, true)
	meta := RequestMeta{ID: "retention-gauge", Kind: api.RequestKindV2Single}
	if _, err := exec.SubmitLeaseRequest(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec], meta); err != nil {
		t.Fatalf("SubmitLeaseRequest: %v", err)
	}
	if _, err := exec.ReleaseLease(context.Background(), "test", testLeaseIDs[exec]); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if got := d05MetricValue(t, d05RenderMetrics(t, exec), "rbee_outcome_registry_records"); got != "1" {
		t.Fatalf("outcome registry records before expiry = %s, want 1", got)
	}
	exec.mu.Lock()
	exec.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	exec.mu.Unlock()
	expired := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, expired, "rbee_outcome_registry_records"); got != "1" {
		t.Fatalf("metrics snapshot purged expired outcome record: records = %s, want 1", got)
	}
	if _, found := exec.RequestOutcome("test", "retention-gauge"); found {
		t.Fatal("expired outcome record still found after authoritative lookup")
	}
	after := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, after, "rbee_outcome_registry_records"); got != "0" {
		t.Fatalf("outcome registry records after authoritative purge = %s, want 0", got)
	}
}

func TestQueueWaitingBreakdownReservedCleanupAndLeaseGauges(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, 2*time.Second, 0, nil, true)
	block := backend.BlockNextNonCooperative(desktopfake.OpMove)
	var releaseOnce sync.Once
	releaseBlock := func() { releaseOnce.Do(block.Release) }
	defer releaseBlock()

	activeDone := make(chan Outcome, 1)
	go func() {
		outcome, _ := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "test", testLeaseIDs[exec])
		activeDone <- outcome
	}()
	waitForStarted(t, block.Started())
	queuedDone := make(chan Outcome, 1)
	go func() {
		outcome, _ := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec])
		queuedDone <- outcome
	}()
	waitForQueueLength(t, exec, 1)
	queuedPayload := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, queuedPayload, `rbee_executor_waiting_jobs{kind="command_single"}`); got != "1" {
		t.Fatalf("waiting command_single = %s, want 1", got)
	}
	if got := d05MetricValue(t, queuedPayload, `rbee_executor_waiting_jobs{kind="cleanup"}`); got != "0" {
		t.Fatalf("waiting cleanup before release = %s, want 0", got)
	}

	releaseDone := make(chan error, 1)
	go func() {
		_, releaseErr := exec.ReleaseLease(context.Background(), "test", testLeaseIDs[exec])
		releaseDone <- releaseErr
	}()
	select {
	case outcome := <-queuedDone:
		if outcome.Status != StatusUnavailable || outcome.Effect != EffectNotStarted {
			t.Fatalf("drained queued outcome = %#v", outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued job was not drained by lease release")
	}
	d05WaitFor(t, 2*time.Second, "cleanup waiting breakdown", func() bool {
		payload := d05RenderMetrics(t, exec)
		return d05MetricValue(t, payload, `rbee_executor_waiting_jobs{kind="cleanup"}`) == "1"
	})
	releasingPayload := d05RenderMetrics(t, exec)
	checks := map[string]string{
		`rbee_executor_waiting_jobs{kind="cleanup"}`:                 "1",
		`rbee_executor_waiting_jobs{kind="command_single"}`:          "0",
		"rbee_executor_queue_depth":                                  "1",
		"rbee_executor_active_job":                                   "1",
		`rbee_lease_ownership_state{state="releasing"}`:              "1",
		`rbee_lease_ownership_state{state="none"}`:                   "0",
		`rbee_lease_operations_total{operation="release_initiated"}`: "1",
		`rbee_lease_operations_total{operation="release_completed"}`: "0",
	}
	for sample, want := range checks {
		if got := d05MetricValue(t, releasingPayload, sample); got != want {
			t.Fatalf("releasing sample %s = %s, want %s", sample, got, want)
		}
	}
	releaseBlock()
	<-activeDone
	if err := <-releaseDone; err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	final := d05RenderMetrics(t, exec)
	finalChecks := map[string]string{
		`rbee_executor_waiting_jobs{kind="cleanup"}`:                            "0",
		"rbee_executor_queue_depth":                                             "0",
		`rbee_lease_ownership_state{state="none"}`:                              "1",
		`rbee_lease_operations_total{operation="release_completed"}`:            "1",
		`rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_success"}`: "1",
	}
	for sample, want := range finalChecks {
		if got := d05MetricValue(t, final, sample); got != want {
			t.Fatalf("final sample %s = %s, want %s", sample, got, want)
		}
	}
}

func TestLeaseOperationsAndCleanupOutcomeMetrics(t *testing.T) {
	t.Run("confirmed release", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, true)
		if _, err := exec.RenewLease("test", testLeaseIDs[exec]); err != nil {
			t.Fatalf("RenewLease: %v", err)
		}
		if _, err := exec.ReleaseLease(context.Background(), "test", testLeaseIDs[exec]); err != nil {
			t.Fatalf("ReleaseLease: %v", err)
		}
		payload := d05RenderMetrics(t, exec)
		checks := map[string]string{
			`rbee_lease_operations_total{operation="acquire_success"}`:              "1",
			`rbee_lease_operations_total{operation="renew_success"}`:                "1",
			`rbee_lease_operations_total{operation="release_initiated"}`:            "1",
			`rbee_lease_operations_total{operation="release_completed"}`:            "1",
			`rbee_lease_operations_total{operation="release_failed"}`:               "0",
			`rbee_lease_operations_total{operation="release_unconfirmed"}`:          "0",
			`rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_success"}`: "1",
			`rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_failure"}`: "0",
			`rbee_lease_ownership_state{state="none"}`:                              "1",
			`rbee_lease_ownership_state{state="leased"}`:                            "0",
		}
		for sample, want := range checks {
			if got := d05MetricValue(t, payload, sample); got != want {
				t.Fatalf("sample %s = %s, want %s", sample, got, want)
			}
		}
	})

	t.Run("startup shutdown cleanup", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, false)
		exec.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := exec.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if err := exec.Cleanup(ctx); err != nil {
			t.Fatalf("Cleanup: %v", err)
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_cleanup_outcomes_total{kind="startup_shutdown",outcome="confirmed_success"}`); got != "1" {
			t.Fatalf("startup_shutdown confirmed success = %s, want 1", got)
		}
		for _, outcome := range []string{"confirmed_failure", "unconfirmed", "late_return"} {
			if got := d05MetricValue(t, payload, `rbee_cleanup_outcomes_total{kind="startup_shutdown",outcome="`+outcome+`"}`); got != "0" {
				t.Fatalf("startup_shutdown %s = %s, want 0", outcome, got)
			}
		}
		if got := d05MetricValue(t, payload, `rbee_lease_operations_total{operation="acquire_success"}`); got != "0" {
			t.Fatalf("lease acquire op without lease = %s, want 0", got)
		}
	})

	t.Run("startup shutdown cleanup failure", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, false)
		backend.FailNext(desktopfake.OpCleanup, errors.New("synthetic startup cleanup failure"))
		exec.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := exec.Wait(ctx); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if err := exec.Cleanup(ctx); err == nil {
			t.Fatal("Cleanup reported success after cleanup failure")
		}
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_cleanup_outcomes_total{kind="startup_shutdown",outcome="confirmed_failure"}`); got != "1" {
			t.Fatalf("startup_shutdown confirmed failure = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_failure"}`); got != "0" {
			t.Fatalf("lease cleanup failure without lease = %s, want 0", got)
		}
		if got := d05MetricValue(t, payload, `rbee_lease_operations_total{operation="release_failed"}`); got != "0" {
			t.Fatalf("lease release_failed without lease = %s, want 0", got)
		}
	})

	t.Run("unconfirmed and late return", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		cfg := observabilityConfig(time.Second, 0, nil)
		cfg.CommandTimeout = 50 * time.Millisecond
		cfg.CleanupTimeout = 20 * time.Millisecond
		exec, err := New(backend, cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			exec.BeginShutdown()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = exec.Wait(ctx)
			_ = exec.Cleanup(ctx)
		})
		probeCtx, cancelProbe := context.WithTimeout(context.Background(), 2*time.Second)
		if err := exec.Probe(probeCtx); err != nil {
			cancelProbe()
			t.Fatalf("Probe: %v", err)
		}
		cancelProbe()
		lease, err := exec.AcquireLease("test")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		block := backend.BlockNextNonCooperative(desktopfake.OpCleanup)
		releaseDone := make(chan error, 1)
		go func() {
			_, releaseErr := exec.ReleaseLease(context.Background(), "test", lease.ID)
			releaseDone <- releaseErr
		}()
		waitForStarted(t, block.Started())
		select {
		case releaseErr := <-releaseDone:
			if !errors.Is(releaseErr, ErrLeaseReleaseUnconfirmed) {
				t.Fatalf("ReleaseLease error = %v, want ErrLeaseReleaseUnconfirmed", releaseErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("ReleaseLease did not fail closed")
		}
		beforeLate := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, beforeLate, `rbee_cleanup_outcomes_total{kind="lease",outcome="unconfirmed"}`); got != "1" {
			t.Fatalf("unconfirmed cleanup = %s, want 1", got)
		}
		if got := d05MetricValue(t, beforeLate, `rbee_cleanup_outcomes_total{kind="lease",outcome="late_return"}`); got != "0" {
			t.Fatalf("late return before physical return = %s, want 0", got)
		}
		if got := d05MetricValue(t, beforeLate, `rbee_lease_operations_total{operation="release_unconfirmed"}`); got != "1" {
			t.Fatalf("release_unconfirmed op = %s, want 1", got)
		}
		block.Release()
		waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelWait()
		if err := exec.Wait(waitCtx); err != nil {
			t.Fatalf("Wait after late return: %v", err)
		}
		afterLate := d05RenderMetrics(t, exec)
		checks := map[string]string{
			`rbee_cleanup_outcomes_total{kind="lease",outcome="unconfirmed"}`:       "1",
			`rbee_cleanup_outcomes_total{kind="lease",outcome="late_return"}`:       "1",
			`rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_success"}`: "0",
			`rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_failure"}`: "0",
			`rbee_lease_operations_total{operation="release_unconfirmed"}`:          "1",
			`rbee_lease_operations_total{operation="release_completed"}`:            "0",
			`rbee_lease_operations_total{operation="release_failed"}`:               "0",
			`rbee_cleanup_runs_total{result="failed"}`:                              "1",
		}
		for sample, want := range checks {
			if got := d05MetricValue(t, afterLate, sample); got != want {
				t.Fatalf("after late return sample %s = %s, want %s", sample, got, want)
			}
		}
	})

	t.Run("confirmed cleanup failure", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, true)
		backend.FailNext(desktopfake.OpCleanup, errors.New("synthetic cleanup failure"))
		if _, err := exec.ReleaseLease(context.Background(), "test", testLeaseIDs[exec]); !errors.Is(err, ErrLeaseReleaseUnconfirmed) {
			t.Fatalf("ReleaseLease error = %v, want ErrLeaseReleaseUnconfirmed", err)
		}
		payload := d05RenderMetrics(t, exec)
		checks := map[string]string{
			`rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_failure"}`: "1",
			`rbee_cleanup_outcomes_total{kind="lease",outcome="unconfirmed"}`:       "0",
			`rbee_lease_operations_total{operation="release_failed"}`:               "1",
			`rbee_lease_operations_total{operation="release_completed"}`:            "0",
			`rbee_lease_operations_total{operation="release_unconfirmed"}`:          "0",
			`rbee_executor_faults_total{reason="cleanup_failure"}`:                  "1",
			`rbee_lease_ownership_state{state="none"}`:                              "1",
		}
		for sample, want := range checks {
			if got := d05MetricValue(t, payload, sample); got != want {
				t.Fatalf("sample %s = %s, want %s", sample, got, want)
			}
		}
	})

	t.Run("lease expiry operation", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		cfg := observabilityConfig(time.Second, 0, nil)
		cfg.LeaseDuration = 30 * time.Millisecond
		cfg.CommandTimeout = 100 * time.Millisecond
		cfg.CleanupTimeout = 100 * time.Millisecond
		exec, err := New(backend, cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() {
			exec.BeginShutdown()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = exec.Wait(ctx)
			_ = exec.Cleanup(ctx)
		})
		probeCtx, cancelProbe := context.WithTimeout(context.Background(), 2*time.Second)
		if err := exec.Probe(probeCtx); err != nil {
			cancelProbe()
			t.Fatalf("Probe: %v", err)
		}
		cancelProbe()
		lease, err := exec.AcquireLease("test")
		if err != nil {
			t.Fatalf("AcquireLease: %v", err)
		}
		d05WaitFor(t, 2*time.Second, "lease expiry cleanup", func() bool {
			status, statusErr := exec.LeaseStatus("test", lease.ID)
			return statusErr == nil && status.State == LeaseStateReleased
		})
		payload := d05RenderMetrics(t, exec)
		if got := d05MetricValue(t, payload, `rbee_lease_operations_total{operation="expire"}`); got != "1" {
			t.Fatalf("expire op = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_lease_operations_total{operation="release_initiated"}`); got != "1" {
			t.Fatalf("expiry release_initiated op = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_lease_operations_total{operation="release_completed"}`); got != "1" {
			t.Fatalf("expiry release_completed op = %s, want 1", got)
		}
		if got := d05MetricValue(t, payload, `rbee_cleanup_outcomes_total{kind="lease",outcome="confirmed_success"}`); got != "1" {
			t.Fatalf("expiry cleanup outcome = %s, want 1", got)
		}
	})
}

func TestGeometryAndFocusAdmissionErrorsCarryMarker(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, false)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := exec.Geometry(canceledCtx); !IsAdmissionRejected(err) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled geometry error = %v, admissionRejected=%v", err, IsAdmissionRejected(err))
	}
	if _, err := exec.ObserveFocus(canceledCtx); !IsAdmissionRejected(err) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled focus error = %v, admissionRejected=%v", err, IsAdmissionRejected(err))
	}
	sentinel := errors.New("synthetic charge denial")
	if _, err := exec.GeometryWithCharge(context.Background(), func(int) error { return sentinel }); !IsAdmissionRejected(err) || !errors.Is(err, sentinel) {
		t.Fatalf("charged geometry error = %v, admissionRejected=%v", err, IsAdmissionRejected(err))
	}
	if _, err := exec.ObserveFocusWithCharge(context.Background(), func(int) error { return sentinel }); !IsAdmissionRejected(err) || !errors.Is(err, sentinel) {
		t.Fatalf("charged focus error = %v, admissionRejected=%v", err, IsAdmissionRejected(err))
	}

	backend.FailNext(desktopfake.OpInfo, desktop.ErrUnavailable)
	if _, err := exec.Geometry(context.Background()); err == nil || IsAdmissionRejected(err) {
		t.Fatalf("execution geometry failure = %v, admissionRejected=%v; want non-admission failure", err, IsAdmissionRejected(err))
	}
}
