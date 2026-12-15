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
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/pkg/api"
)

func testExecutorConfig(capacity int, timeout time.Duration) Config {
	return Config{
		QueueCapacity:      capacity,
		CommandTimeout:     timeout,
		DesktopID:          "vdi-test",
		LeaseDuration:      time.Minute,
		CleanupTimeout:     time.Second,
		OutcomeRetention:   time.Minute,
		OutcomeCapacity:    64,
		MaxScrollMagnitude: 10,
	}
}

var testLeaseIDs = map[*Executor]string{}

func submitTest(exec *Executor, ctx context.Context, commands []api.Command, _ string) (Outcome, error) {
	return exec.SubmitLease(ctx, commands, "test", testLeaseIDs[exec])
}

func testGeometry() desktop.Info {
	return desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600},
		GeometryGeneration: 1,
	}
}

func newProbedExecutor(t *testing.T, backend desktop.Backend, capacity int, timeout time.Duration) *Executor {
	t.Helper()

	exec, err := New(backend, testExecutorConfig(capacity, timeout))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Probe(ctx); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	lease, err := exec.AcquireLease("test")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	testLeaseIDs[exec] = lease.ID
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanupCancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})
	return exec
}

func TestNewRejectsInvalidConfig(t *testing.T) {
	backend := desktopfake.New()
	if _, err := New(nil, testExecutorConfig(1, time.Second)); err == nil {
		t.Fatal("New accepted a nil backend")
	}
	if _, err := New(backend, testExecutorConfig(0, time.Second)); err == nil {
		t.Fatal("New accepted a zero queue capacity")
	}
	if _, err := New(backend, testExecutorConfig(1, 0)); err == nil {
		t.Fatal("New accepted a zero timeout")
	}
	noRetention := testExecutorConfig(1, time.Second)
	noRetention.OutcomeRetention = 0
	if _, err := New(backend, noRetention); err == nil {
		t.Fatal("New accepted a zero outcome retention")
	}
	noCapacity := testExecutorConfig(1, time.Second)
	noCapacity.OutcomeCapacity = 0
	if _, err := New(backend, noCapacity); err == nil {
		t.Fatal("New accepted a zero outcome capacity")
	}
}

func TestProbeMakesExecutorReady(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())

	exec, err := New(backend, testExecutorConfig(1, time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = exec.Wait(ctx)
		_ = exec.Cleanup(ctx)
	})

	if exec.Ready() {
		t.Fatal("executor became ready before probe")
	}
	if _, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", "unleased"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Submit before probe error = %v, want ErrUnavailable", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := exec.Probe(ctx); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	snapshot := exec.Snapshot()
	if snapshot.State != StateReady || !snapshot.GeometryLoaded || snapshot.Geometry.DisplayBounds.Width != 800 {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}

func TestProbeFailureFaultsExecutor(t *testing.T) {
	backend := desktopfake.New()
	injected := errors.New("display unavailable")
	backend.FailNext(desktopfake.OpInfo, injected)

	exec, err := New(backend, testExecutorConfig(1, time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := exec.Probe(ctx); !errors.Is(err, injected) {
		t.Fatalf("Probe error = %v, want %v", err, injected)
	}
	if exec.Ready() {
		t.Fatal("executor became ready after a failed probe")
	}
	if _, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", "unleased"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Submit error = %v, want ErrUnavailable", err)
	}
	exec.BeginShutdown()
	if err := exec.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

func TestSubmitRunsSingleJob(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)

	outcome, err := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 10, Y: 20}}, "principal")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if outcome.Status != StatusCompleted || outcome.Completed != 1 || outcome.Effect != EffectDispatched {
		t.Fatalf("outcome = %#v", outcome)
	}
	want := []desktopfake.Operation{
		{Name: desktopfake.OpInfo},
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 10, Y: 20}},
	}
	if ops := backend.Operations(); !slices.Equal(ops, want) {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
	if position, _ := backend.Position(context.Background()); position != (desktop.Point{X: 10, Y: 20}) {
		t.Fatalf("position = %#v", position)
	}
}

func TestCompletedMultiCommandJobIsDispatched(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)

	outcome, err := submitTest(exec, context.Background(), []api.Command{
		{Action: api.ActionMoveMouse, X: 1, Y: 2},
		{Action: api.ActionType, Value: "hello"},
	}, "multi")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if outcome.Status != StatusCompleted || outcome.Effect != EffectDispatched ||
		outcome.Completed != 2 || outcome.Total != 2 || outcome.FailedIndex != -1 {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestDisplayUnavailableAfterPrefixPreservesCompletedCount(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)

	backend.FailNext(desktopfake.OpType, desktop.ErrUnavailable)
	outcome, err := submitTest(exec, context.Background(), []api.Command{
		{Action: api.ActionMoveMouse, X: 1, Y: 2},
		{Action: api.ActionType, Value: "hello"},
	}, "prefix")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if outcome.Status != StatusUnavailable || outcome.Completed != 1 ||
		outcome.Total != 2 || outcome.FailedIndex != 1 || outcome.Effect != EffectPartial {
		t.Fatalf("outcome = %#v", outcome)
	}
	waitForState(t, exec, StateFaulted)
}

func TestGenericFirstStepErrorHasUnknownEffect(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)

	backend.FailNext(desktopfake.OpMove, errors.New("synthetic native failure"))
	outcome, err := submitTest(exec, context.Background(), []api.Command{
		{Action: api.ActionMoveMouse, X: 1, Y: 2},
	}, "generic")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.Effect != EffectUnknown || outcome.Completed != 0 {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestUncertainNativeFailureFaultsExecutor(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)

	backend.FailNext(desktopfake.OpMove, desktop.ErrUncertain)
	outcome, err := submitTest(exec, context.Background(), []api.Command{
		{Action: api.ActionMoveMouse, X: 1, Y: 2},
	}, "uncertain")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.Effect != EffectUnknown {
		t.Fatalf("outcome = %#v", outcome)
	}
	waitForState(t, exec, StateFaulted)
	if _, err := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionClick}}, "after"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Submit after uncertainty error = %v, want ErrUnavailable", err)
	}
}

func TestOnlyOneStartupProbeIsAdmitted(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	block := backend.BlockNext(desktopfake.OpInfo)
	defer block.Release()

	exec, err := New(backend, testExecutorConfig(1, time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = exec.Wait(ctx)
		_ = exec.Cleanup(ctx)
	})

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- exec.Probe(context.Background())
	}()
	waitForStarted(t, block.Started())

	secondErr := exec.Probe(context.Background())
	if !errors.Is(secondErr, ErrUnavailable) {
		t.Fatalf("second Probe error = %v, want ErrUnavailable", secondErr)
	}
	block.Release()
	if err := <-firstDone; err != nil {
		t.Fatalf("first Probe: %v", err)
	}
	if exec.Snapshot().State != StateReady {
		t.Fatalf("state = %q, want ready", exec.Snapshot().State)
	}
}

func TestQueueCapacityAndCancelledWaitingJob(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 1, 2*time.Second)

	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()

	activeDone := make(chan struct{})
	go func() {
		_, _ = submitTest(exec, context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "active")
		close(activeDone)
	}()
	waitForStarted(t, block.Started())

	queuedCtx, queuedCancel := context.WithCancel(context.Background())
	queuedDone := make(chan Outcome, 1)
	go func() {
		outcome, err := submitTest(exec, queuedCtx, []api.Command{{Action: api.ActionClick}}, "queued")
		if err != nil {
			t.Errorf("queued Submit error = %v", err)
		}
		queuedDone <- outcome
	}()
	waitForQueueLength(t, exec, 1)

	if _, err := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionClick}}, "overflow"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("overflow Submit error = %v, want ErrQueueFull", err)
	}

	queuedCancel()
	queuedOutcome := <-queuedDone
	if queuedOutcome.Status != StatusCancelled || queuedOutcome.Effect != EffectNotStarted {
		t.Fatalf("queued outcome = %#v", queuedOutcome)
	}
	block.Release()
	<-activeDone

	waitForQueueLength(t, exec, 0)
	outcome, err := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionClick}}, "after")
	if err != nil {
		t.Fatalf("Submit after cancellation: %v", err)
	}
	if outcome.Status != StatusCompleted {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestDeadlineConsumedInQueue(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 1, 2*time.Second)

	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()
	activeDone := make(chan struct{})
	go func() {
		_, _ = submitTest(exec, context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "active")
		close(activeDone)
	}()
	waitForStarted(t, block.Started())

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	expiredOutcome, err := submitTest(exec, ctx, []api.Command{{Action: api.ActionClick}}, "expired")
	if err != nil {
		t.Fatalf("Submit error = %v", err)
	}
	if expiredOutcome.Status != StatusTimeout || expiredOutcome.Effect != EffectNotStarted {
		t.Fatalf("expired outcome = %#v", expiredOutcome)
	}
	block.Release()
	<-activeDone

	if ops := backend.Operations(); len(ops) != 2 || ops[0].Name != desktopfake.OpInfo || ops[1].Name != desktopfake.OpMove {
		t.Fatalf("operations = %#v, want probe and active move", ops)
	}
}

func TestBatchIsIndivisibleAndStopsOnFailure(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)

	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()
	batchDone := make(chan Outcome, 1)
	go func() {
		outcome, _ := submitTest(exec, context.Background(), []api.Command{
			{Action: api.ActionMoveMouse, X: 1, Y: 1},
			{Action: api.ActionType, Value: "hello"},
		}, "batch")
		batchDone <- outcome
	}()
	waitForStarted(t, block.Started())

	singleDone := make(chan Outcome, 1)
	go func() {
		outcome, _ := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionClick}}, "single")
		singleDone <- outcome
	}()
	waitForQueueLength(t, exec, 1)
	block.Release()

	batchOutcome := <-batchDone
	if batchOutcome.Status != StatusCompleted {
		t.Fatalf("batch outcome = %#v", batchOutcome)
	}
	singleOutcome := <-singleDone
	if singleOutcome.Status != StatusCompleted {
		t.Fatalf("single outcome = %#v", singleOutcome)
	}
	want := []desktopfake.Operation{
		{Name: desktopfake.OpInfo},
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 1, Y: 1}},
		{Name: desktopfake.OpType, Text: "hello"},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
	}
	if ops := backend.Operations(); !slices.Equal(ops, want) {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
	if backend.MaxActive() != 1 {
		t.Fatalf("max active = %d, want 1", backend.MaxActive())
	}

	backend.FailNext(desktopfake.OpMove, errors.New("synthetic move failure"))
	outcome, err := submitTest(exec, context.Background(), []api.Command{
		{Action: api.ActionMoveMouse, X: 2, Y: 2},
		{Action: api.ActionType, Value: "not sent"},
		{Action: api.ActionClick},
	}, "failing-batch")
	if err != nil {
		t.Fatalf("Submit failing batch: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.FailedIndex != 0 || outcome.Completed != 0 {
		t.Fatalf("failing outcome = %#v", outcome)
	}
	ops := backend.Operations()
	if len(ops) != 5 || ops[4].Name != desktopfake.OpMove {
		t.Fatalf("operations after failure = %#v", ops)
	}
}

func TestConcurrentJobsSerialise(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 16, time.Second)

	const jobs = 12
	done := make(chan struct{}, jobs)
	for i := 0; i < jobs; i++ {
		go func(i int) {
			_, _ = submitTest(exec, context.Background(), []api.Command{
				{Action: api.ActionMoveMouse, X: i, Y: i},
				{Action: api.ActionClick},
			}, "concurrent")
			done <- struct{}{}
		}(i)
	}
	for i := 0; i < jobs; i++ {
		<-done
	}
	if backend.MaxActive() != 1 {
		t.Fatalf("max active = %d, want 1", backend.MaxActive())
	}
	if ops := len(backend.Operations()); ops != jobs*2+1 {
		t.Fatalf("operations = %d, want %d", ops, jobs*2+1)
	}
}

func TestStuckBackendFaultsAndDoesNotStartAnotherCall(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 4, 100*time.Millisecond)

	block := backend.BlockNextNonCooperative(desktopfake.OpMove)
	defer block.Release()

	outcomeCh := make(chan Outcome, 1)
	go func() {
		outcome, _ := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "stuck")
		outcomeCh <- outcome
	}()
	waitForStarted(t, block.Started())

	select {
	case outcome := <-outcomeCh:
		if outcome.Status != StatusTimeout {
			t.Fatalf("outcome = %#v, want timeout", outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Submit did not return after the absolute deadline")
	}

	waitForState(t, exec, StateFaulted)
	if _, err := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionClick}}, "after-fault"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Submit after fault error = %v, want ErrUnavailable", err)
	}

	block.Release()
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Wait(waitCtx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ops := backend.Operations(); len(ops) != 2 || ops[1].Name != desktopfake.OpMove {
		t.Fatalf("operations = %#v, want probe and stuck call", ops)
	}
	if err := exec.Cleanup(waitCtx); err == nil {
		t.Fatal("Cleanup after a fault unexpectedly reported confirmed cleanup")
	}
}

func TestDisplayLossFaultsExecutor(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)

	backend.FailNext(desktopfake.OpMove, desktop.ErrUnavailable)
	outcome, err := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "display-loss")
	if err != nil {
		t.Fatalf("Submit error = %v", err)
	}
	if outcome.Status != StatusUnavailable || outcome.Effect != EffectNotStarted {
		t.Fatalf("outcome = %#v", outcome)
	}
	waitForState(t, exec, StateFaulted)
	if _, err := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionClick}}, "after"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Submit after display loss error = %v, want ErrUnavailable", err)
	}
	if _, err := exec.RenewLease("test", testLeaseIDs[exec]); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("RenewLease after fault error = %v, want ErrUnavailable", err)
	}
}

func TestShutdownCancelsActiveCooperativeJob(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, 5*time.Second)

	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()
	done := make(chan struct{})
	go func() {
		_, _ = submitTest(exec, context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "active")
		close(done)
	}()
	waitForStarted(t, block.Started())

	exec.BeginShutdown()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("active cooperative job was not cancelled by shutdown")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if err := exec.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
}

func TestShutdownDrainsQueueAndCleanupRunsLast(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, 2*time.Second)

	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()
	activeDone := make(chan struct{})
	go func() {
		_, _ = submitTest(exec, context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "active")
		close(activeDone)
	}()
	waitForStarted(t, block.Started())

	queuedDone := make(chan Outcome, 1)
	go func() {
		outcome, err := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionClick}}, "queued")
		if err != nil {
			t.Errorf("queued Submit error = %v", err)
		}
		queuedDone <- outcome
	}()
	waitForQueueLength(t, exec, 1)

	exec.BeginShutdown()
	queuedOutcome := <-queuedDone
	if queuedOutcome.Status != StatusUnavailable || !errors.Is(queuedOutcome.Err, ErrShuttingDown) {
		t.Fatalf("queued outcome = %#v, want unavailable/shutdown", queuedOutcome)
	}
	if _, err := submitTest(exec, context.Background(), []api.Command{{Action: api.ActionClick}}, "late"); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("late Submit error = %v, want ErrShuttingDown", err)
	}

	block.Release()
	<-activeDone
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if err := exec.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	ops := backend.Operations()
	if len(ops) != 3 || ops[0].Name != desktopfake.OpInfo || ops[1].Name != desktopfake.OpMove || ops[2].Name != desktopfake.OpCleanup {
		t.Fatalf("operations = %#v, want probe, move then cleanup", ops)
	}
}

func TestCleanupRequiresShutdown(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 1, time.Second)
	if err := exec.Cleanup(context.Background()); err == nil {
		t.Fatal("Cleanup succeeded before shutdown")
	}
}

func waitForStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("operation did not start")
	}
}

func waitForQueueLength(t *testing.T, exec *Executor, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if exec.Snapshot().QueueLen == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("queue length = %d, want %d", exec.Snapshot().QueueLen, want)
}

func waitForState(t *testing.T, exec *Executor, want State) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if exec.Snapshot().State == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("state = %q, want %q", exec.Snapshot().State, want)
}

func TestQueuedCancellationUsesCallerDeadlineCause(t *testing.T) {
	tests := []struct {
		name       string
		cause      error
		wantStatus Status
	}{
		{name: "deadline", cause: context.DeadlineExceeded, wantStatus: StatusTimeout},
		{name: "cancelled", cause: context.Canceled, wantStatus: StatusCancelled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The job context intentionally has no error yet: this models the
			// parent-cancellation propagation window that the caller's cause
			// must classify deterministically.
			j := &job{
				ctx:      context.Background(),
				commands: []api.Command{{Action: api.ActionClick}},
				done:     make(chan struct{}),
			}
			exec := &Executor{queue: []*job{j}}
			exec.cond = sync.NewCond(&exec.mu)
			exec.cancelQueuedOrActive(j, tt.cause)
			if !j.committed {
				t.Fatal("queued job was not committed")
			}
			if j.outcome.Status != tt.wantStatus || j.outcome.Effect != EffectNotStarted ||
				j.outcome.Err != tt.cause {
				t.Fatalf("outcome = %#v, want status %q effect not_started err %v", j.outcome, tt.wantStatus, tt.cause)
			}
			if len(exec.queue) != 0 {
				t.Fatalf("queue = %#v, want empty", exec.queue)
			}
		})
	}
}
