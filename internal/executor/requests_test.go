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

	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/pkg/api"
)

func testRequestMeta(id, kind string, _ []api.Command) RequestMeta {
	return RequestMeta{ID: id, Kind: kind}
}

func TestRequestReplayAvoidsSecondExecution(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("request-1", api.RequestKindSingle, commands)

	first, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
	if err != nil {
		t.Fatalf("first SubmitLeaseRequest: %v", err)
	}
	second, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
	if err != nil {
		t.Fatalf("second SubmitLeaseRequest: %v", err)
	}
	if first.Status != StatusCompleted || second.Status != StatusCompleted ||
		second.Effect != first.Effect || second.Completed != first.Completed {
		t.Fatalf("outcomes = %#v, %#v", first, second)
	}
	if first.Replayed || !second.Replayed {
		t.Fatalf("replay flags = %v, %v", first.Replayed, second.Replayed)
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v, want one click", ops)
	}
	record, found := exec.RequestOutcome("test", "request-1")
	if !found || !record.Terminal || record.Outcome.Status != StatusCompleted || record.Outcome.Completed != 1 {
		t.Fatalf("record = %#v, found = %v", record, found)
	}
}

func TestRequestConflictRejectsDifferentRequest(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	first := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("request-conflict", api.RequestKindSingle, first)
	if _, err := exec.SubmitLeaseRequest(context.Background(), first, "test", testLeaseIDs[exec], meta); err != nil {
		t.Fatalf("first SubmitLeaseRequest: %v", err)
	}

	different := []api.Command{{Action: api.ActionType, Value: "hello"}}
	conflicting := testRequestMeta(meta.ID, api.RequestKindSingle, different)
	if _, err := exec.SubmitLeaseRequest(context.Background(), different, "test", testLeaseIDs[exec], conflicting); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("conflicting request error = %v, want ErrRequestConflict", err)
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("conflicting request executed: %#v", ops)
	}
}

func TestInFlightRequestCoalesces(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("request-in-flight", api.RequestKindSingle, commands)
	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()

	type result struct {
		outcome Outcome
		err     error
	}
	firstDone := make(chan result, 1)
	go func() {
		outcome, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
		firstDone <- result{outcome, err}
	}()
	waitForStarted(t, block.Started())
	record, found := exec.RequestOutcome("test", meta.ID)
	if !found || record.Terminal {
		t.Fatalf("in-flight record = %#v, found = %v", record, found)
	}

	secondStarted := make(chan struct{})
	secondDone := make(chan result, 1)
	go func() {
		close(secondStarted)
		outcome, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
		secondDone <- result{outcome, err}
	}()
	<-secondStarted
	time.Sleep(20 * time.Millisecond)
	block.Release()

	first := <-firstDone
	second := <-secondDone
	if first.err != nil || second.err != nil {
		t.Fatalf("submit errors = %v, %v", first.err, second.err)
	}
	if first.outcome.Status != StatusCompleted || second.outcome.Status != StatusCompleted {
		t.Fatalf("outcomes = %#v, %#v", first.outcome, second.outcome)
	}
	if first.outcome.Replayed || !second.outcome.Replayed {
		t.Fatalf("replay flags = %v, %v", first.outcome.Replayed, second.outcome.Replayed)
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("operations = %#v, want one click", ops)
	}
}

func TestIdempotentRequestCompletesAfterCallerCancellation(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("request-detached", api.RequestKindSingle, commands)
	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLeaseRequest(ctx, commands, "test", testLeaseIDs[exec], meta)
		if err != nil {
			t.Errorf("SubmitLeaseRequest: %v", err)
		}
		done <- outcome
	}()
	waitForStarted(t, block.Started())
	cancel()
	block.Release()

	outcome := <-done
	if outcome.Status != StatusCompleted || outcome.Effect != EffectDispatched {
		t.Fatalf("outcome after caller cancel = %#v", outcome)
	}
	replay, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
	if err != nil || replay.Status != StatusCompleted {
		t.Fatalf("replay = %#v, %v", replay, err)
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("operations = %#v, want one click", ops)
	}
}

func TestRequestReplayAfterLeaseRelease(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("request-after-release", api.RequestKindSingle, commands)
	first, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, meta)
	if err != nil {
		t.Fatalf("SubmitLeaseRequest: %v", err)
	}
	if _, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}

	replay, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, meta)
	if err != nil || replay.Status != first.Status {
		t.Fatalf("replay after release = %#v, %v", replay, err)
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("operations = %#v, want one click", ops)
	}
}

func TestRequestProtectionUnderLiveLeaseAndClosedRetention(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	cfg := testExecutorConfig(2, time.Second)
	cfg.OutcomeRetention = 20 * time.Millisecond
	cfg.OutcomeCapacity = 1
	exec := newLeaseExecutor(t, backend, cfg)
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	commands := []api.Command{{Action: api.ActionClick}}

	metaOne := testRequestMeta("request-one", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, metaOne); err != nil {
		t.Fatalf("first request: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if record, found := exec.RequestOutcome("engine-a", metaOne.ID); !found || !record.Terminal {
		t.Fatal("live-lease request was expired or evicted")
	}

	metaTwo := testRequestMeta("request-two", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, metaTwo); !errors.Is(err, ErrOutcomeCapacity) {
		t.Fatalf("capacity error = %v, want ErrOutcomeCapacity", err)
	}
	if record, found := exec.RequestOutcome("engine-a", metaOne.ID); !found || !record.Terminal {
		t.Fatal("protected request was removed by capacity pressure")
	}

	if _, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if _, found := exec.RequestOutcome("engine-a", metaOne.ID); !found {
		t.Fatal("closed-lease request was not retained")
	}
	time.Sleep(40 * time.Millisecond)
	if _, found := exec.RequestOutcome("engine-a", metaOne.ID); found {
		t.Fatal("closed-lease request did not expire after retention")
	}
}

func TestInFlightRequestProtectsCapacity(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	cfg := testExecutorConfig(2, time.Second)
	cfg.OutcomeCapacity = 1
	exec := newLeaseExecutor(t, backend, cfg)
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	commands := []api.Command{{Action: api.ActionClick}}
	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()
	done := make(chan error, 1)
	go func() {
		_, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID,
			testRequestMeta("in-flight-capacity", api.RequestKindSingle, commands))
		done <- err
	}()
	waitForStarted(t, block.Started())

	metaTwo := testRequestMeta("request-two", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, metaTwo); !errors.Is(err, ErrOutcomeCapacity) {
		t.Fatalf("capacity error = %v, want ErrOutcomeCapacity", err)
	}
	block.Release()
	if err := <-done; err != nil {
		t.Fatalf("in-flight request: %v", err)
	}
	if _, found := exec.RequestOutcome("engine-a", "in-flight-capacity"); !found {
		t.Fatal("in-flight request record was lost")
	}
}

func TestRequestOutcomeIsScopedToPrincipal(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("request-scoped", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta); err != nil {
		t.Fatalf("SubmitLeaseRequest: %v", err)
	}
	if _, found := exec.RequestOutcome("other", meta.ID); found {
		t.Fatal("outcome was visible to another principal")
	}
}

func TestPreAdmissionFailureDoesNotRecordRequest(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("request-rejected", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", "unknown", meta); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("error = %v, want ErrLeaseNotFound", err)
	}
	if _, found := exec.RequestOutcome("test", meta.ID); found {
		t.Fatal("pre-admission rejection was recorded")
	}
}

func TestInvalidRequestIDIsRejected(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := RequestMeta{ID: "bad request", Kind: api.RequestKindSingle}
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta); !errors.Is(err, api.ErrInvalidRequestID) {
		t.Fatalf("invalid request id error = %v", err)
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("invalid request executed: %#v", ops)
	}
}

func TestLeaseReleaseRecordsQueuedRequestOutcome(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	commands := []api.Command{{Action: api.ActionClick}}
	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()

	firstID := "queued-prefix"
	firstDone := make(chan error, 1)
	go func() {
		_, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID,
			testRequestMeta(firstID, api.RequestKindSingle, commands))
		firstDone <- err
	}()
	waitForStarted(t, block.Started())

	secondID := "queued-follower"
	secondDone := make(chan error, 1)
	go func() {
		_, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID,
			testRequestMeta(secondID, api.RequestKindSingle, commands))
		secondDone <- err
	}()
	waitForQueueLength(t, exec, 1)

	if _, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("active request: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("queued request: %v", err)
	}
	record, found := exec.RequestOutcome("engine-a", secondID)
	if !found || !record.Terminal || record.Outcome.Status != StatusUnavailable ||
		record.Outcome.Total != 1 || record.Outcome.Effect != EffectNotStarted {
		t.Fatalf("queued outcome = %#v, found = %v", record, found)
	}
}

func TestFencedOutcomeIsSingleAndReplayable(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, 200*time.Millisecond)
	commands := []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}
	meta := testRequestMeta("fenced-request", api.RequestKindSingle, commands)
	block := backend.BlockNextNonCooperative(desktopfake.OpMove)
	defer block.Release()

	outcome, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
	if err != nil {
		t.Fatalf("SubmitLeaseRequest: %v", err)
	}
	if outcome.Status != StatusTimeout {
		t.Fatalf("outcome = %#v, want timeout", outcome)
	}
	replay, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if replay.Status != outcome.Status || !replay.Replayed {
		t.Fatalf("replay = %#v, want same timeout with Replayed", replay)
	}
	record, found := exec.RequestOutcome("test", meta.ID)
	if !found || !record.Terminal || record.Outcome.Status != outcome.Status {
		t.Fatalf("record = %#v, found = %v", record, found)
	}
	block.Release()
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = exec.Wait(waitCtx)
}

func TestReplayWithDifferentLeaseIsConflict(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	firstLease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease first: %v", err)
	}
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("lease-bound-request", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", firstLease.ID, meta); err != nil {
		t.Fatalf("first request: %v", err)
	}
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", "arbitrary-lease", meta); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("arbitrary lease replay error = %v, want ErrRequestConflict", err)
	}
	if _, err := exec.ReleaseLease(context.Background(), "engine-a", firstLease.ID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	secondLease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease second: %v", err)
	}
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", secondLease.ID, meta); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("new lease replay error = %v, want ErrRequestConflict", err)
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("operations = %#v, want only the original execution", ops)
	}
}

func TestRequestOutcomeIncludesLeaseIdentity(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("identity-request", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, meta); err != nil {
		t.Fatalf("SubmitLeaseRequest: %v", err)
	}
	record, found := exec.RequestOutcome("engine-a", meta.ID)
	if !found {
		t.Fatal("outcome not found")
	}
	if record.LeaseID != lease.ID || record.LeaseGeneration != lease.Generation || record.InstanceID != exec.InstanceID() {
		t.Fatalf("identity = %#v, lease = %#v", record, lease)
	}
}

func TestStaleLeaseCannotExecuteAfterRecordPurge(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	cfg := testExecutorConfig(2, time.Second)
	cfg.OutcomeRetention = 20 * time.Millisecond
	exec := newLeaseExecutor(t, backend, cfg)
	firstLease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("purged-stale-request", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", firstLease.ID, meta); err != nil {
		t.Fatalf("SubmitLeaseRequest: %v", err)
	}
	if _, err := exec.ReleaseLease(context.Background(), "engine-a", firstLease.ID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if _, found := exec.RequestOutcome("engine-a", meta.ID); found {
		t.Fatal("closed request did not expire")
	}
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", firstLease.ID, meta); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("stale lease execution error = %v, want ErrLeaseNotFound", err)
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("operations = %#v, want no stale execution", ops)
	}
}

func TestCancelledContextIsRejectedBeforeRecordCreation(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("cancelled-admission", api.RequestKindSingle, commands)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := exec.SubmitLeaseRequest(ctx, commands, "test", testLeaseIDs[exec], meta); !errors.Is(err, context.Canceled) {
		t.Fatalf("SubmitLeaseRequest error = %v, want context.Canceled", err)
	}
	if _, found := exec.RequestOutcome("test", meta.ID); found {
		t.Fatal("cancelled request created a record")
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("operations = %#v, want none", ops)
	}
}

func TestChargedAdmissionRunsOnceForOriginalRequest(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("charged-replay", api.RequestKindSingle, commands)

	charges := 0
	charge := func(work int) error {
		charges++
		if work != 1 {
			t.Errorf("charged work = %d, want 1", work)
		}
		return nil
	}
	first, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta, charge)
	if err != nil {
		t.Fatalf("first charged submit: %v", err)
	}
	if first.Status != StatusCompleted || charges != 1 {
		t.Fatalf("first outcome = %#v, charges = %d", first, charges)
	}
	second, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta, charge)
	if err != nil {
		t.Fatalf("replay charged submit: %v", err)
	}
	if !second.Replayed || charges != 1 {
		t.Fatalf("replay outcome = %#v, charges = %d, want one charge", second, charges)
	}
}

func TestChargedAdmissionSkipsRejectedSubmissions(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("charged-denied", api.RequestKindSingle, commands)

	denied := errors.New("budget denied")
	charges := 0
	if _, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta,
		func(int) error { charges++; return denied }); !errors.Is(err, denied) {
		t.Fatalf("denied submit error = %v, want budget denial", err)
	}
	if charges != 1 {
		t.Fatalf("charges = %d, want 1", charges)
	}

	// The denied admission must not leave a request record; the same identifier
	// is still eligible for a later accepted attempt.
	outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta,
		func(int) error { charges++; return nil })
	if err != nil {
		t.Fatalf("accepted submit: %v", err)
	}
	if outcome.Status != StatusCompleted || outcome.Replayed || charges != 2 {
		t.Fatalf("outcome = %#v, charges = %d", outcome, charges)
	}
}

func TestChargedAdmissionChargesBatchCommandCount(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{{Action: api.ActionClick}, {Action: api.ActionClick}}
	meta := testRequestMeta("charged-batch", api.RequestKindBatch, commands)

	charged := 0
	outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta,
		func(work int) error { charged = work; return nil })
	if err != nil {
		t.Fatalf("charged batch submit: %v", err)
	}
	if outcome.Status != StatusCompleted || charged != len(commands) {
		t.Fatalf("outcome = %#v, charged work = %d", outcome, charged)
	}
}
