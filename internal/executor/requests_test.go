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

func TestRequestOutcomeRetentionAndCapacityBounds(t *testing.T) {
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
	if _, found := exec.RequestOutcome("engine-a", metaOne.ID); !found {
		t.Fatal("completed request was not retained")
	}
	time.Sleep(40 * time.Millisecond)
	if _, found := exec.RequestOutcome("engine-a", metaOne.ID); found {
		t.Fatal("expired request was still retained")
	}

	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, metaOne); err != nil {
		t.Fatalf("request after retention: %v", err)
	}
	metaTwo := testRequestMeta("request-two", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, metaTwo); err != nil {
		t.Fatalf("second request: %v", err)
	}
	if _, found := exec.RequestOutcome("engine-a", metaOne.ID); found {
		t.Fatal("oldest outcome was not evicted at capacity")
	}
	if _, found := exec.RequestOutcome("engine-a", metaTwo.ID); !found {
		t.Fatal("new outcome was not retained")
	}

	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()
	inFlight := testRequestMeta("request-three", api.RequestKindSingle, commands)
	done := make(chan error, 1)
	go func() {
		_, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, inFlight)
		done <- err
	}()
	waitForStarted(t, block.Started())
	blocked := testRequestMeta("request-four", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", lease.ID, blocked); !errors.Is(err, ErrOutcomeCapacity) {
		t.Fatalf("capacity error = %v, want ErrOutcomeCapacity", err)
	}
	block.Release()
	if err := <-done; err != nil {
		t.Fatalf("in-flight request: %v", err)
	}
}

func TestRequestIDSpaceIsScopedToPrincipal(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	firstLease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease engine-a: %v", err)
	}
	commands := []api.Command{{Action: api.ActionClick}}
	meta := testRequestMeta("shared-request", api.RequestKindSingle, commands)
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-a", firstLease.ID, meta); err != nil {
		t.Fatalf("engine-a request: %v", err)
	}
	if _, err := exec.ReleaseLease(context.Background(), "engine-a", firstLease.ID); err != nil {
		t.Fatalf("ReleaseLease engine-a: %v", err)
	}
	secondLease, err := exec.AcquireLease("engine-b")
	if err != nil {
		t.Fatalf("AcquireLease engine-b: %v", err)
	}
	if _, err := exec.SubmitLeaseRequest(context.Background(), commands, "engine-b", secondLease.ID, meta); err != nil {
		t.Fatalf("engine-b request: %v", err)
	}
	if ops := inputOperations(backend); len(ops) != 2 {
		t.Fatalf("operations = %#v, want both principals to execute", ops)
	}
	recordA, found := exec.RequestOutcome("engine-a", meta.ID)
	if !found || recordA.Outcome.Status != StatusCompleted {
		t.Fatalf("engine-a record = %#v, found = %v", recordA, found)
	}
	recordB, found := exec.RequestOutcome("engine-b", meta.ID)
	if !found || recordB.Outcome.Status != StatusCompleted {
		t.Fatalf("engine-b record = %#v, found = %v", recordB, found)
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
