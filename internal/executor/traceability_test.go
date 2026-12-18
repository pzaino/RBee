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
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/pkg/api"
)

func d06NoCharge(int) error { return nil }

func TestD06ReconciliationTerminalAccountingAndLogicalPrefixes(t *testing.T) {
	t.Run("mixed scroll batch counts logical commands and detents once", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newProbedExecutor(t, backend, 2, time.Second)
		commands := []api.Command{
			{Action: api.ActionClick},
			api.NewScrollCommand(0, 3),
			{Action: api.ActionClick},
		}
		meta := RequestMeta{Kind: api.RequestKindV2Batch}
		outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands,
			"test", testLeaseIDs[exec], meta, d06NoCharge)
		if err != nil {
			t.Fatalf("SubmitLeaseRequestWithCharge: %v", err)
		}
		if outcome.Status != StatusCompleted || outcome.Total != 3 || outcome.Completed != 3 {
			t.Fatalf("outcome = %#v", outcome)
		}
		payload := d05RenderMetrics(t, exec)
		checks := map[string]string{
			`rbee_executor_jobs_terminal_total{kind="command_batch",status="completed"}`: "1",
			`rbee_executor_job_duration_seconds_count{kind="command_batch"}`:             "1",
			`rbee_executor_work_units_admitted_total{kind="command_batch"}`:              "5",
			`rbee_executor_completed_logical_commands_total{kind="command_batch"}`:       "3",
		}
		for sample, want := range checks {
			if got := d05MetricValue(t, payload, sample); got != want {
				t.Fatalf("sample %s = %s, want %s", sample, got, want)
			}
		}
	})

	t.Run("stale focus after targeted move is failed partial with zero prefix", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		backend.SetFocus(knownFocus(70, 100, 80, 500, 400))
		exec := newProbedExecutor(t, backend, 2, time.Second)
		snapshot, err := exec.ObserveFocus(context.Background())
		if err != nil {
			t.Fatalf("ObserveFocus: %v", err)
		}
		block := backend.BlockNext(desktopfake.OpMove)
		defer block.Release()
		command := api.Command{Action: api.ActionClick}
		command.SetTarget(10, 20)
		command.SetExpectedGeneration(1)
		command.SetExpectedFocus(snapshot.Token)
		meta := RequestMeta{Kind: api.RequestKindV2Single}
		done := make(chan Outcome, 1)
		go func() {
			outcome, submitErr := exec.SubmitLeaseRequestWithCharge(context.Background(),
				[]api.Command{command}, "test", testLeaseIDs[exec], meta, d06NoCharge)
			if submitErr != nil {
				t.Errorf("SubmitLeaseRequestWithCharge: %v", submitErr)
			}
			done <- outcome
		}()
		waitForStarted(t, block.Started())
		backend.SetFocus(knownFocus(71, 30, 40, 100, 100))
		block.Release()
		outcome := <-done
		if outcome.Status != StatusFailed || outcome.Effect != EffectPartial || outcome.Completed != 0 ||
			!errors.Is(outcome.Err, desktop.ErrStaleFocus) {
			t.Fatalf("outcome = %#v", outcome)
		}
		payload := d05RenderMetrics(t, exec)
		checks := map[string]string{
			`rbee_executor_jobs_terminal_total{kind="command_single",status="failed"}`:                          "1",
			`rbee_executor_job_effects_total{effect="partial"}`:                                                 "1",
			`rbee_executor_terminal_correlations_total{kind="command_single",status="failed",effect="partial"}`: "1",
			`rbee_executor_completed_logical_commands_total{kind="command_single"}`:                             "0",
			`rbee_executor_work_units_admitted_total{kind="command_single"}`:                                    "3",
		}
		for sample, want := range checks {
			if got := d05MetricValue(t, payload, sample); got != want {
				t.Fatalf("sample %s = %s, want %s", sample, got, want)
			}
		}
	})

	t.Run("partial scroll unavailable and unknown effect terminal once", func(t *testing.T) {
		base := desktopfake.New()
		base.SetInfo(testGeometry())
		exec := newProbedExecutor(t, base, 2, time.Second)
		backend := &scrollControlBackend{
			Backend: base, blockAt: 2,
			started: make(chan struct{}), release: make(chan struct{}),
		}
		exec.backend = backend
		meta := RequestMeta{Kind: api.RequestKindV2Single}
		done := make(chan Outcome, 1)
		go func() {
			outcome, submitErr := exec.SubmitLeaseRequestWithCharge(context.Background(),
				[]api.Command{api.NewScrollCommand(0, 3)}, "test", testLeaseIDs[exec], meta, d06NoCharge)
			if submitErr != nil {
				t.Errorf("SubmitLeaseRequestWithCharge: %v", submitErr)
			}
			done <- outcome
		}()
		waitForStarted(t, backend.started)
		exec.mu.Lock()
		exec.lease.State = LeaseStateReleasing
		exec.mu.Unlock()
		close(backend.release)
		outcome := <-done
		if outcome.Status != StatusUnavailable || outcome.Effect != EffectPartial || outcome.Completed != 0 {
			t.Fatalf("outcome = %#v", outcome)
		}
		exec.mu.Lock()
		exec.lease.State = LeaseStateLeased
		exec.mu.Unlock()
		payload := d05RenderMetrics(t, exec)
		checks := map[string]string{
			`rbee_executor_jobs_terminal_total{kind="command_single",status="unavailable"}`:                          "1",
			`rbee_executor_terminal_correlations_total{kind="command_single",status="unavailable",effect="partial"}`: "1",
			`rbee_executor_completed_logical_commands_total{kind="command_single"}`:                                  "0",
			`rbee_executor_work_units_admitted_total{kind="command_single"}`:                                         "3",
		}
		for sample, want := range checks {
			if got := d05MetricValue(t, payload, sample); got != want {
				t.Fatalf("sample %s = %s, want %s", sample, got, want)
			}
		}
	})

	t.Run("unknown effect after dispatched targeted click", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newProbedExecutor(t, backend, 2, time.Second)
		backend.FailNext(desktopfake.OpClick, desktop.ErrUnavailable)
		command := api.Command{Action: api.ActionClick}
		command.SetTarget(12, 34)
		meta := RequestMeta{Kind: api.RequestKindV2Single}
		outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(),
			[]api.Command{command}, "test", testLeaseIDs[exec], meta, d06NoCharge)
		if err != nil {
			t.Fatalf("SubmitLeaseRequestWithCharge: %v", err)
		}
		if outcome.Status != StatusUnavailable || outcome.Effect != EffectUnknown || outcome.Completed != 0 {
			t.Fatalf("outcome = %#v", outcome)
		}
		payload := d05RenderMetrics(t, exec)
		checks := map[string]string{
			`rbee_executor_jobs_terminal_total{kind="command_single",status="unavailable"}`:                          "1",
			`rbee_executor_job_effects_total{effect="unknown"}`:                                                      "1",
			`rbee_executor_terminal_correlations_total{kind="command_single",status="unavailable",effect="unknown"}`: "1",
			`rbee_executor_completed_logical_commands_total{kind="command_single"}`:                                  "0",
		}
		for sample, want := range checks {
			if got := d05MetricValue(t, payload, sample); got != want {
				t.Fatalf("sample %s = %s, want %s", sample, got, want)
			}
		}
	})

	t.Run("generic first-step failure is failed unknown", func(t *testing.T) {
		backend := desktopfake.New()
		backend.SetInfo(testGeometry())
		exec := newProbedExecutor(t, backend, 2, time.Second)
		backend.FailNext(desktopfake.OpMove, errors.New("synthetic failure"))
		meta := RequestMeta{Kind: api.RequestKindV2Single}
		outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(),
			[]api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 2}}, "test", testLeaseIDs[exec], meta, d06NoCharge)
		if err != nil {
			t.Fatalf("SubmitLeaseRequestWithCharge: %v", err)
		}
		if outcome.Status != StatusFailed || outcome.Effect != EffectUnknown || outcome.Completed != 0 {
			t.Fatalf("outcome = %#v", outcome)
		}
		payload := d05RenderMetrics(t, exec)
		checks := map[string]string{
			`rbee_executor_jobs_terminal_total{kind="command_single",status="failed"}`:                          "1",
			`rbee_executor_terminal_correlations_total{kind="command_single",status="failed",effect="unknown"}`: "1",
			`rbee_executor_completed_logical_commands_total{kind="command_single"}`:                             "0",
			`rbee_executor_work_units_admitted_total{kind="command_single"}`:                                    "1",
		}
		for sample, want := range checks {
			if got := d05MetricValue(t, payload, sample); got != want {
				t.Fatalf("sample %s = %s, want %s", sample, got, want)
			}
		}
	})
}

func TestD06ReconciliationMaintenanceGeometryAndFocusGuards(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(80, 100, 80, 500, 400))
	exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	firstFocus, err := exec.ObserveFocus(ctx)
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	updated := desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768}, GeometryGeneration: 2}
	backend.SetInfo(updated)
	backend.SetFocus(knownFocus(81, 20, 30, 200, 150))
	if skip := exec.scheduleMaintenance(); skip != 0 {
		t.Fatalf("schedule maintenance skip = %v", skip)
	}
	d05WaitFor(t, 2*time.Second, "maintenance geometry update", func() bool {
		snapshot := exec.Snapshot()
		return snapshot.GeometryLoaded && snapshot.Geometry == updated
	})
	opsAfterMaintenance := len(d06ActualInputOps(backend))
	if opsAfterMaintenance != 0 {
		t.Fatalf("maintenance probe emitted input operations: %#v", d06ActualInputOps(backend))
	}

	meta := RequestMeta{Kind: api.RequestKindV2Single}
	oldGeometry := api.Command{Action: api.ActionMoveMouse, X: 1, Y: 2}
	oldGeometry.SetExpectedGeneration(1)
	outcome, err := exec.SubmitLeaseRequestWithCharge(ctx, []api.Command{oldGeometry},
		"test", testLeaseIDs[exec], meta, d06NoCharge)
	if err != nil {
		t.Fatalf("old geometry guard submit: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.Effect != EffectNotStarted ||
		!errors.Is(outcome.Err, desktop.ErrStaleGeometry) {
		t.Fatalf("old geometry guard outcome = %#v", outcome)
	}

	oldFocusCommand := api.Command{Action: api.ActionType, Value: "x"}
	oldFocusCommand.SetExpectedFocus(firstFocus.Token)
	outcome, err = exec.SubmitLeaseRequestWithCharge(ctx, []api.Command{oldFocusCommand},
		"test", testLeaseIDs[exec], meta, d06NoCharge)
	if err != nil {
		t.Fatalf("old focus guard submit: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.Effect != EffectNotStarted ||
		!errors.Is(outcome.Err, desktop.ErrStaleFocus) {
		t.Fatalf("old focus guard outcome = %#v", outcome)
	}
	if got := len(d06ActualInputOps(backend)); got != opsAfterMaintenance {
		t.Fatalf("stale guards dispatched input: %d -> %d", opsAfterMaintenance, got)
	}

	secondFocus, err := exec.ObserveFocus(ctx)
	if err != nil {
		t.Fatalf("second ObserveFocus: %v", err)
	}
	if secondFocus.Token == "" || secondFocus.Token == firstFocus.Token {
		t.Fatalf("focus token did not change after live focus change: %q", secondFocus.Token)
	}
	freshCommand := api.Command{Action: api.ActionType, Value: "ok"}
	freshCommand.SetExpectedFocus(secondFocus.Token)
	outcome, err = exec.SubmitLeaseRequestWithCharge(ctx, []api.Command{freshCommand},
		"test", testLeaseIDs[exec], meta, d06NoCharge)
	if err != nil || outcome.Status != StatusCompleted || outcome.Completed != 1 {
		t.Fatalf("fresh guarded outcome = %#v, %v", outcome, err)
	}
	if got := len(d06ActualInputOps(backend)); got != opsAfterMaintenance+1 {
		t.Fatalf("fresh guarded command input operations = %d, want %d", got, opsAfterMaintenance+1)
	}
}

func d06ActualInputOps(backend *desktopfake.Backend) []desktopfake.Operation {
	operations := backend.Operations()
	filtered := make([]desktopfake.Operation, 0, len(operations))
	for _, operation := range operations {
		switch operation.Name {
		case desktopfake.OpInfo, desktopfake.OpCleanup, desktopfake.OpFocus:
			continue
		default:
			filtered = append(filtered, operation)
		}
	}
	return filtered
}

func TestD06ReconciliationCancelledDuplicateWaiterDoesNotAffectOriginal(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := RequestMeta{ID: "waiter-cancel", Kind: api.RequestKindSingle}
	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()

	type result struct {
		outcome Outcome
		err     error
	}
	originalDone := make(chan result, 1)
	go func() {
		outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta, d06NoCharge)
		originalDone <- result{outcome: outcome, err: err}
	}()
	waitForStarted(t, block.Started())

	dupCtx, cancelDup := context.WithCancel(context.Background())
	dupDone := make(chan result, 1)
	go func() {
		outcome, err := exec.SubmitLeaseRequestWithCharge(dupCtx, commands, "test", testLeaseIDs[exec], meta, d06NoCharge)
		dupDone <- result{outcome: outcome, err: err}
	}()
	d05WaitFor(t, 2*time.Second, "coalescing replay metric", func() bool {
		return d05MetricValue(t, d05RenderMetrics(t, exec), "rbee_request_replay_coalescing_total") == "1"
	})
	cancelDup()
	select {
	case dup := <-dupDone:
		if !errors.Is(dup.err, context.Canceled) {
			t.Fatalf("cancelled duplicate waiter result = %#v / %v, want context canceled", dup.outcome, dup.err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled duplicate waiter did not return promptly")
	}

	block.Release()
	original := <-originalDone
	if original.err != nil || original.outcome.Status != StatusCompleted || original.outcome.Replayed {
		t.Fatalf("original result = %#v / %v", original.outcome, original.err)
	}
	if got := len(d06ActualInputOps(backend)); got != 1 {
		t.Fatalf("input operations = %d, want one click", got)
	}
	payload := d05RenderMetrics(t, exec)
	checks := map[string]string{
		"rbee_request_replay_terminal_total":                                          "0",
		"rbee_request_replay_coalescing_total":                                        "1",
		`rbee_executor_jobs_admitted_total{kind="command_single"}`:                    "1",
		`rbee_executor_jobs_terminal_total{kind="command_single",status="completed"}`: "1",
		`rbee_executor_work_units_admitted_total{kind="command_single"}`:              "1",
	}
	for sample, want := range checks {
		if got := d05MetricValue(t, payload, sample); got != want {
			t.Fatalf("sample %s = %s, want %s", sample, got, want)
		}
	}
}

func TestD06ReconciliationPostAcceptanceCancellationRemainsCharged(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()
	ctx, cancel := context.WithCancel(context.Background())
	charges := 0
	charge := func(work int) error {
		charges++
		if work != 1 {
			t.Fatalf("charge work = %d, want 1", work)
		}
		return nil
	}
	done := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLeaseRequestWithCharge(ctx,
			[]api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec], RequestMeta{}, charge)
		if err != nil {
			t.Errorf("SubmitLeaseRequestWithCharge: %v", err)
		}
		done <- outcome
	}()
	waitForStarted(t, block.Started())
	cancel()
	block.Release()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("accepted cancelled job did not return")
	}
	if charges != 1 {
		t.Fatalf("accepted cancellation charges = %d, want 1", charges)
	}
	payload := d05RenderMetrics(t, exec)
	if got := d05MetricValue(t, payload, `rbee_executor_work_units_admitted_total{kind="command_single"}`); got != "1" {
		t.Fatalf("post-acceptance cancellation work units = %s, want 1", got)
	}
	if got := d05MetricValue(t, payload, `rbee_executor_jobs_admitted_total{kind="command_single"}`); got != "1" {
		t.Fatalf("post-acceptance cancellation admitted jobs = %s, want 1", got)
	}
}

func TestD06ReconciliationClientWorkAfterQueuedMaintenanceNotStarved(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newObservabilityExecutor(t, backend, time.Second, 0, nil, true)
	block := backend.BlockNext(desktopfake.OpInfo)
	defer block.Release()
	if skip := exec.scheduleMaintenance(); skip != 0 {
		t.Fatalf("schedule maintenance skip = %v", skip)
	}
	waitForStarted(t, block.Started())

	clientDone := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(),
			[]api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec], RequestMeta{}, d06NoCharge)
		if err != nil {
			t.Errorf("client submission: %v", err)
		}
		clientDone <- outcome
	}()
	waitForQueueLength(t, exec, 1)
	if got := len(d06ActualInputOps(backend)); got != 0 {
		t.Fatalf("client click bypassed active maintenance single worker: %d", got)
	}
	block.Release()
	select {
	case outcome := <-clientDone:
		if outcome.Status != StatusCompleted || outcome.Completed != 1 {
			t.Fatalf("client outcome after maintenance = %#v", outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client work was starved behind maintenance probe")
	}
	if got := len(d06ActualInputOps(backend)); got != 1 {
		t.Fatalf("client click operations = %d, want 1", got)
	}
	if backend.MaxActive() > 1 {
		t.Fatalf("peak backend active calls = %d, want <= 1", backend.MaxActive())
	}
}
