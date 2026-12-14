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
	"sync"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/pkg/api"
)

func TestScrollDispatchesHorizontalThenVertical(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)

	outcome, err := exec.SubmitLease(context.Background(), []api.Command{api.NewScrollCommand(2, -3)},
		"test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusCompleted || outcome.Total != 1 || outcome.Completed != 1 {
		t.Fatalf("outcome = %#v", outcome)
	}
	want := []desktopfake.Operation{
		{Name: desktopfake.OpScroll, DX: 1, DY: 0},
		{Name: desktopfake.OpScroll, DX: 1, DY: 0},
		{Name: desktopfake.OpScroll, DX: 0, DY: -1},
		{Name: desktopfake.OpScroll, DX: 0, DY: -1},
		{Name: desktopfake.OpScroll, DX: 0, DY: -1},
	}
	ops := inputOperations(backend)
	if len(ops) != len(want) {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
	for i := range want {
		if ops[i] != want[i] {
			t.Fatalf("operation %d = %#v, want %#v", i, ops[i], want[i])
		}
	}
}

func TestScrollChargedPerDetentInMixedBatch(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	commands := []api.Command{
		{Action: api.ActionClick},
		api.NewScrollCommand(0, 3),
		{Action: api.ActionClick},
	}
	meta := testRequestMeta("scroll-cost", api.RequestKindV2Batch, commands)
	charged := 0
	outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands,
		"test", testLeaseIDs[exec], meta, func(work int) error {
			charged = work
			return nil
		})
	if err != nil {
		t.Fatalf("SubmitLeaseRequestWithCharge: %v", err)
	}
	if outcome.Status != StatusCompleted || outcome.Total != 3 || outcome.Completed != 3 {
		t.Fatalf("outcome = %#v", outcome)
	}
	if charged != 5 {
		t.Fatalf("charged work = %d, want 5", charged)
	}
}

func TestScrollInvalidMagnitudeDoesNotChargeOrDispatch(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	charged := false
	_, err := exec.SubmitLeaseRequestWithCharge(context.Background(),
		[]api.Command{api.NewScrollCommand(0, 11)}, "test", testLeaseIDs[exec],
		testRequestMeta("scroll-invalid", api.RequestKindV2Single, nil),
		func(int) error { charged = true; return nil })
	if !errors.Is(err, api.ErrInvalidParameter) {
		t.Fatalf("error = %v, want ErrInvalidParameter", err)
	}
	if charged {
		t.Fatal("invalid scroll charged native work")
	}
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("operations = %#v, want none", ops)
	}
}

type scrollControlBackend struct {
	*desktopfake.Backend
	mu      sync.Mutex
	calls   int
	blockAt int
	failAt  int
	failErr error
	started chan struct{}
	release chan struct{}
}

func (b *scrollControlBackend) Scroll(ctx context.Context, dx, dy int) error {
	b.mu.Lock()
	b.calls++
	call := b.calls
	b.mu.Unlock()
	if call == b.blockAt {
		close(b.started)
		select {
		case <-b.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if call == b.failAt {
		return b.failErr
	}
	return b.Backend.Scroll(ctx, dx, dy)
}

func TestScrollPartialAfterLeaseRevocationBetweenDetents(t *testing.T) {
	base := desktopfake.New()
	base.SetInfo(testGeometry())
	exec := newProbedExecutor(t, base, 2, time.Second)
	backend := &scrollControlBackend{
		Backend: base, blockAt: 2,
		started: make(chan struct{}), release: make(chan struct{}),
	}
	exec.backend = backend
	done := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLease(context.Background(), []api.Command{api.NewScrollCommand(0, 3)},
			"test", testLeaseIDs[exec])
		if err != nil {
			t.Errorf("SubmitLease: %v", err)
		}
		done <- outcome
	}()
	waitForStarted(t, backend.started)

	exec.mu.Lock()
	exec.lease.State = LeaseStateReleasing
	exec.mu.Unlock()
	close(backend.release)

	outcome := <-done
	if outcome.Status != StatusUnavailable || outcome.Effect != EffectPartial || outcome.Completed != 0 || outcome.FailedIndex != 0 {
		t.Fatalf("outcome = %#v", outcome)
	}
	ops := inputOperations(base)
	if len(ops) != 2 || ops[0].Name != desktopfake.OpScroll || ops[1].Name != desktopfake.OpScroll {
		t.Fatalf("operations = %#v, want two detents", ops)
	}

	exec.mu.Lock()
	exec.lease.State = LeaseStateLeased
	exec.mu.Unlock()
}

func TestScrollCancellationBetweenDetents(t *testing.T) {
	base := desktopfake.New()
	base.SetInfo(testGeometry())
	exec := newProbedExecutor(t, base, 2, time.Second)
	backend := &scrollControlBackend{
		Backend: base, blockAt: 2,
		started: make(chan struct{}), release: make(chan struct{}),
	}
	exec.backend = backend
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLease(ctx, []api.Command{api.NewScrollCommand(0, 3)},
			"test", testLeaseIDs[exec])
		if err != nil {
			t.Errorf("SubmitLease: %v", err)
		}
		done <- outcome
	}()
	waitForStarted(t, backend.started)
	cancel()
	close(backend.release)

	outcome := <-done
	if outcome.Status != StatusCancelled || outcome.Effect != EffectPartial || outcome.Completed != 0 || outcome.FailedIndex != 0 {
		t.Fatalf("outcome = %#v", outcome)
	}
	if ops := inputOperations(base); len(ops) != 1 {
		t.Fatalf("operations = %#v, want one dispatched detent", ops)
	}
}

func TestScrollUnknownEffectAfterPriorDetent(t *testing.T) {
	base := desktopfake.New()
	base.SetInfo(testGeometry())
	exec := newProbedExecutor(t, base, 2, time.Second)
	backend := &scrollControlBackend{
		Backend: base, failAt: 2, failErr: errors.New("synthetic scroll failure"),
		started: make(chan struct{}), release: make(chan struct{}),
	}
	exec.backend = backend

	outcome, err := exec.SubmitLease(context.Background(), []api.Command{api.NewScrollCommand(0, 2)},
		"test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.Effect != EffectUnknown || outcome.Completed != 0 || outcome.FailedIndex != 0 {
		t.Fatalf("outcome = %#v", outcome)
	}
	if ops := inputOperations(base); len(ops) != 1 {
		t.Fatalf("operations = %#v, want one recorded detent", ops)
	}
}

func TestScrollPreDispatchFailureIsNotStarted(t *testing.T) {
	base := desktopfake.New()
	base.SetInfo(testGeometry())
	exec := newProbedExecutor(t, base, 2, time.Second)
	backend := &scrollControlBackend{
		Backend: base, failAt: 1, failErr: desktop.ErrInvalidInput,
		started: make(chan struct{}), release: make(chan struct{}),
	}
	exec.backend = backend
	outcome, err := exec.SubmitLease(context.Background(), []api.Command{api.NewScrollCommand(0, 1)},
		"test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.Effect != EffectNotStarted || outcome.Completed != 0 {
		t.Fatalf("outcome = %#v", outcome)
	}
	if ops := inputOperations(base); len(ops) != 0 {
		t.Fatalf("operations = %#v, want none", ops)
	}
}

func TestScrollMixedBatchPreservesCompletedPrefix(t *testing.T) {
	base := desktopfake.New()
	base.SetInfo(testGeometry())
	exec := newProbedExecutor(t, base, 2, time.Second)
	backend := &scrollControlBackend{
		Backend: base, blockAt: 2,
		started: make(chan struct{}), release: make(chan struct{}),
	}
	exec.backend = backend
	commands := []api.Command{{Action: api.ActionClick}, api.NewScrollCommand(0, 3), {Action: api.ActionClick}}
	done := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLease(context.Background(), commands, "test", testLeaseIDs[exec])
		if err != nil {
			t.Errorf("SubmitLease: %v", err)
		}
		done <- outcome
	}()
	waitForStarted(t, backend.started)
	exec.mu.Lock()
	exec.lease.State = LeaseStateReleasing
	exec.mu.Unlock()
	close(backend.release)

	outcome := <-done
	if outcome.Status != StatusUnavailable || outcome.Effect != EffectPartial || outcome.Completed != 1 || outcome.FailedIndex != 1 {
		t.Fatalf("outcome = %#v", outcome)
	}
	ops := inputOperations(base)
	if len(ops) != 3 {
		t.Fatalf("operations = %#v, want click plus two detents", ops)
	}
	if ops[0].Name != desktopfake.OpClick || ops[1].Name != desktopfake.OpScroll || ops[2].Name != desktopfake.OpScroll {
		t.Fatalf("operation order = %#v", ops)
	}

	exec.mu.Lock()
	exec.lease.State = LeaseStateLeased
	exec.mu.Unlock()
}

func TestScrollRequestIDChangedDeltasConflict(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	first := []api.Command{api.NewScrollCommand(0, 1)}
	meta := testRequestMeta("scroll-id", api.RequestKindV2Single, first)
	if _, err := exec.SubmitLeaseRequest(context.Background(), first, "test", testLeaseIDs[exec], meta); err != nil {
		t.Fatalf("first submit: %v", err)
	}
	changed := []api.Command{api.NewScrollCommand(0, 2)}
	if _, err := exec.SubmitLeaseRequest(context.Background(), changed, "test", testLeaseIDs[exec], meta); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("changed scroll error = %v, want ErrRequestConflict", err)
	}
	if ops := inputOperations(backend); len(ops) != 1 {
		t.Fatalf("operations = %#v, want only the first detent", ops)
	}
}

func TestScrollInFlightDuplicateCoalesces(t *testing.T) {
	base := desktopfake.New()
	base.SetInfo(testGeometry())
	exec := newProbedExecutor(t, base, 2, time.Second)
	backend := &scrollControlBackend{
		Backend: base, blockAt: 1,
		started: make(chan struct{}), release: make(chan struct{}),
	}
	exec.backend = backend
	commands := []api.Command{api.NewScrollCommand(0, 3)}
	meta := testRequestMeta("scroll-flight", api.RequestKindV2Single, commands)
	results := make(chan Outcome, 2)
	go func() {
		outcome, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
		if err != nil {
			t.Errorf("first submit: %v", err)
		}
		results <- outcome
	}()
	waitForStarted(t, backend.started)
	go func() {
		outcome, err := exec.SubmitLeaseRequest(context.Background(), commands, "test", testLeaseIDs[exec], meta)
		if err != nil {
			t.Errorf("second submit: %v", err)
		}
		results <- outcome
	}()
	close(backend.release)
	first := <-results
	second := <-results
	if first.Status != StatusCompleted || second.Status != StatusCompleted || first.Replayed == second.Replayed {
		t.Fatalf("outcomes = %#v, %#v", first, second)
	}
	if ops := inputOperations(base); len(ops) != 3 {
		t.Fatalf("operations = %d, want exactly three detents", len(ops))
	}
}

func TestScrollNonCooperativeDetentFaults(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, 200*time.Millisecond)
	block := backend.BlockNextNonCooperative(desktopfake.OpScroll)
	defer block.Release()

	done := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLease(context.Background(), []api.Command{api.NewScrollCommand(0, 1)},
			"test", testLeaseIDs[exec])
		if err != nil {
			t.Errorf("SubmitLease: %v", err)
		}
		done <- outcome
	}()
	waitForStarted(t, block.Started())
	select {
	case outcome := <-done:
		if outcome.Status != StatusTimeout {
			t.Fatalf("outcome = %#v, want timeout", outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Submit did not return after the absolute deadline")
	}
	waitForState(t, exec, StateFaulted)
	block.Release()
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Wait(waitCtx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if err := exec.Cleanup(waitCtx); err == nil {
		t.Fatal("Cleanup after a fault unexpectedly reported confirmed cleanup")
	}
}
