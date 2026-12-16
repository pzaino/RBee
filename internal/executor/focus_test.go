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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/pkg/api"
)

func knownFocus(window uint32, x, y, width, height int) (desktop.FocusState, uint32, desktop.Rect) {
	return desktop.FocusStateKnown, window, desktop.Rect{X: x, Y: y, Width: width, Height: height}
}

func TestFocusObservationTokensAndTransitions(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(101, 100, 80, 500, 400))
	exec := newProbedExecutor(t, backend, 2, time.Second)

	first, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	if first.State != desktop.FocusStateKnown || len(first.Token) != 64 ||
		first.Bounds != (desktop.Rect{X: 100, Y: 80, Width: 500, Height: 400}) ||
		first.Info.GeometryGeneration != 1 {
		t.Fatalf("first snapshot = %#v", first)
	}
	second, err := exec.ObserveFocus(context.Background())
	if err != nil || second.Token != first.Token {
		t.Fatalf("unchanged observation token = %q, %v; want %q", second.Token, err, first.Token)
	}

	backend.SetFocus(knownFocus(202, 20, 30, 200, 150))
	changed, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("changed ObserveFocus: %v", err)
	}
	if changed.Token == first.Token || len(changed.Token) != 64 {
		t.Fatalf("changed token = %q, first %q", changed.Token, first.Token)
	}

	// A -> B -> A must not resurrect the original token.
	backend.SetFocus(knownFocus(101, 100, 80, 500, 400))
	back, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("back ObserveFocus: %v", err)
	}
	if back.Token == first.Token || back.Token == changed.Token {
		t.Fatalf("A->B->A token %q reused an old token", back.Token)
	}

	backend.SetFocus(desktop.FocusStateNone, 0, desktop.Rect{})
	none, err := exec.ObserveFocus(context.Background())
	if err != nil || none.State != desktop.FocusStateNone || none.Token != "" {
		t.Fatalf("none snapshot = %#v, %v", none, err)
	}
	backend.SetFocus(knownFocus(101, 100, 80, 500, 400))
	afterNone, err := exec.ObserveFocus(context.Background())
	if err != nil || afterNone.Token == "" || afterNone.Token == back.Token {
		t.Fatalf("known after none token = %#v, %v", afterNone, err)
	}

	// Same XID with moved/resized bounds must also invalidate.
	backend.SetFocus(knownFocus(101, 101, 81, 500, 400))
	moved, err := exec.ObserveFocus(context.Background())
	if err != nil || moved.Token == afterNone.Token || moved.Bounds.X != 101 {
		t.Fatalf("moved snapshot = %#v, %v", moved, err)
	}
	backend.SetFocus(desktop.FocusStateUnknown, 0, desktop.Rect{})
	unknown, err := exec.ObserveFocus(context.Background())
	if err != nil || unknown.State != desktop.FocusStateUnknown || unknown.Token != "" {
		t.Fatalf("unknown snapshot = %#v, %v", unknown, err)
	}
	backend.SetFocus(knownFocus(101, 101, 81, 500, 400))
	afterUnknown, err := exec.ObserveFocus(context.Background())
	if err != nil || afterUnknown.Token == "" || afterUnknown.Token == moved.Token {
		t.Fatalf("known after unknown = %#v, %v", afterUnknown, err)
	}

	// Display-generation change invalidates a token even with the same window.
	backend.SetInfo(desktop.Info{DisplayBounds: testGeometry().DisplayBounds, GeometryGeneration: 2})
	afterResize, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("resize ObserveFocus: %v", err)
	}
	if afterResize.Info.GeometryGeneration != 2 || afterResize.Token == afterUnknown.Token {
		t.Fatalf("resize snapshot = %#v", afterResize)
	}

	// A malformed known observation is normalized to unknown/no token.
	backend.SetFocus(knownFocus(102, 0, 0, 0, 0))
	malformed, err := exec.ObserveFocus(context.Background())
	if err != nil || malformed.State != desktop.FocusStateUnknown || malformed.Token != "" ||
		malformed.Bounds != (desktop.Rect{}) {
		t.Fatalf("malformed known snapshot = %#v, %v", malformed, err)
	}
}

func TestFocusObservationCapabilitiesAndUnsupportedBackend(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	if !exec.FocusObservationSupported() || !exec.FocusGuardSupported() {
		t.Fatal("focus capability not advertised for observer backend")
	}

	bare := struct{ desktop.Backend }{Backend: desktopfake.New()}
	bareInfo := testGeometry()
	// The embedded interface only promotes Backend methods, not FocusObserver.
	if raw, ok := bare.Backend.(*desktopfake.Backend); ok {
		raw.SetInfo(bareInfo)
	}
	exec2 := newProbedExecutor(t, bare, 2, time.Second)
	if exec2.FocusObservationSupported() || exec2.FocusGuardSupported() {
		t.Fatal("focus capability advertised for backend without FocusObserver")
	}
	if _, err := exec2.ObserveFocus(context.Background()); !errors.Is(err, desktop.ErrUnsupported) {
		t.Fatalf("ObserveFocus unsupported error = %v, want ErrUnsupported", err)
	}
}

func TestFocusObservationChargesOnlyAcceptedReads(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(7, 1, 2, 30, 40))
	exec := newProbedExecutor(t, backend, 1, time.Second)
	charged := 0
	if _, err := exec.ObserveFocusWithCharge(context.Background(), func(work int) error {
		charged = work
		return nil
	}); err != nil {
		t.Fatalf("ObserveFocusWithCharge: %v", err)
	}
	if charged != 1 {
		t.Fatalf("charged work = %d, want 1", charged)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	charged = 0
	if _, err := exec.ObserveFocusWithCharge(canceledCtx, func(int) error {
		charged++
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled error = %v, want context.Canceled", err)
	}
	if charged != 0 {
		t.Fatalf("pre-canceled observation charged %d", charged)
	}

	// Queue full: one active blocked move, one queued click.
	block := backend.BlockNext(desktopfake.OpMove)
	defer block.Release()
	activeDone := make(chan struct{})
	go func() {
		_, _ = exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionMoveMouse, X: 1, Y: 1}}, "test", testLeaseIDs[exec])
		close(activeDone)
	}()
	waitForStarted(t, block.Started())
	queuedDone := make(chan struct{})
	go func() {
		_, _ = exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec])
		close(queuedDone)
	}()
	waitForQueueLength(t, exec, 1)
	charged = 0
	if _, err := exec.ObserveFocusWithCharge(context.Background(), func(int) error {
		charged++
		return nil
	}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("queue-full error = %v, want ErrQueueFull", err)
	}
	if charged != 0 {
		t.Fatalf("queue-full observation charged %d", charged)
	}
	block.Release()
	<-activeDone
	<-queuedDone

	exec.BeginShutdown()
	charged = 0
	if _, err := exec.ObserveFocusWithCharge(context.Background(), func(int) error {
		charged++
		return nil
	}); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("draining error = %v, want ErrShuttingDown", err)
	}
	if charged != 0 {
		t.Fatalf("draining observation charged %d", charged)
	}
}

func TestFocusObservationReleaseAndFence(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(9, 10, 20, 100, 100))
	exec := newProbedExecutor(t, backend, 2, time.Second)
	if _, err := exec.ObserveFocus(context.Background()); err != nil {
		t.Fatalf("initial ObserveFocus: %v", err)
	}

	block := backend.BlockNext(desktopfake.OpFocus)
	defer block.Release()
	focusDone := make(chan error, 1)
	go func() {
		_, err := exec.ObserveFocus(context.Background())
		focusDone <- err
	}()
	waitForStarted(t, block.Started())
	releaseDone := make(chan error, 1)
	go func() {
		_, err := exec.ReleaseLease(context.Background(), "test", testLeaseIDs[exec])
		releaseDone <- err
	}()
	// Release cancels the active focus job context; the cooperative fake returns.
	select {
	case err := <-focusDone:
		if err == nil {
			t.Fatal("focus observation unexpectedly succeeded during release")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("focus observation did not finish during release")
	}
	if err := <-releaseDone; err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if backend.MaxActive() > 1 {
		t.Fatalf("max active backend operations = %d, want <= 1", backend.MaxActive())
	}
	if cleanupOperations(backend) != 1 {
		t.Fatalf("cleanup operations = %d, want 1", cleanupOperations(backend))
	}

	// Non-cooperative focus observation fences after its deadline and never
	// updates the token state from the late return.
	backend2 := desktopfake.New()
	backend2.SetInfo(testGeometry())
	backend2.SetFocus(knownFocus(11, 1, 2, 30, 40))
	exec2 := newProbedExecutor(t, backend2, 2, 200*time.Millisecond)
	if _, err := exec2.ObserveFocus(context.Background()); err != nil {
		t.Fatalf("initial ObserveFocus: %v", err)
	}
	stuck := backend2.BlockNextNonCooperative(desktopfake.OpFocus)
	defer stuck.Release()
	done := make(chan error, 1)
	go func() {
		_, err := exec2.ObserveFocus(context.Background())
		done <- err
	}()
	waitForStarted(t, stuck.Started())
	select {
	case err := <-done:
		if !errors.Is(err, ErrExecutionTimeout) {
			t.Fatalf("stuck focus error = %v, want ErrExecutionTimeout", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stuck focus observation did not return")
	}
	waitForState(t, exec2, StateFaulted)
	exec2.mu.Lock()
	if exec2.focusObserved || exec2.focusToken != "" {
		exec2.mu.Unlock()
		t.Fatal("late fenced focus observation updated focus token state")
	}
	exec2.mu.Unlock()
	stuck.Release()
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = exec2.Wait(waitCtx)
}

type focusChargeRecorder struct {
	mu     sync.Mutex
	works  []int
	charge func(work int) error
}

func (r *focusChargeRecorder) charger() WorkCharger {
	return func(work int) error {
		r.mu.Lock()
		r.works = append(r.works, work)
		charge := r.charge
		r.mu.Unlock()
		if charge != nil {
			return charge(work)
		}
		return nil
	}
}

func (r *focusChargeRecorder) values() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.works...)
}

func TestFocusGuardSuccessStaleAndWorkCost(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(50, 100, 80, 500, 400))
	exec := newProbedExecutor(t, backend, 4, time.Second)
	snapshot, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	token := snapshot.Token

	guardedType := api.Command{Action: api.ActionType, Value: "a"}
	guardedType.SetExpectedFocus(token)
	recorder := &focusChargeRecorder{}
	outcome, err := exec.SubmitLeaseRequestWithCharge(context.Background(), []api.Command{guardedType},
		"test", testLeaseIDs[exec], testRequestMeta("guard-type", api.RequestKindV2Single, nil), recorder.charger())
	if err != nil {
		t.Fatalf("guarded type: %v", err)
	}
	if outcome.Status != StatusCompleted || outcome.Completed != 1 {
		t.Fatalf("guarded type outcome = %#v", outcome)
	}
	if got := recorder.values(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("guarded type charges = %v, want [2]", got)
	}

	click := api.Command{Action: api.ActionClick}
	click.SetExpectedFocus(token)
	recorder = &focusChargeRecorder{}
	outcome, err = exec.SubmitLeaseRequestWithCharge(context.Background(), []api.Command{click},
		"test", testLeaseIDs[exec], testRequestMeta("guard-click", api.RequestKindV2Single, nil), recorder.charger())
	if err != nil || outcome.Status != StatusCompleted {
		t.Fatalf("guarded click outcome = %#v, %v", outcome, err)
	}
	if got := recorder.values(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("guarded click charges = %v, want [2]", got)
	}

	targeted := api.Command{Action: api.ActionClick}
	targeted.SetTarget(10, 20)
	targeted.SetExpectedGeneration(1)
	targeted.SetExpectedFocus(token)
	recorder = &focusChargeRecorder{}
	outcome, err = exec.SubmitLeaseRequestWithCharge(context.Background(), []api.Command{targeted},
		"test", testLeaseIDs[exec], testRequestMeta("guard-targeted", api.RequestKindV2Single, nil), recorder.charger())
	if err != nil || outcome.Status != StatusCompleted {
		t.Fatalf("guarded targeted click outcome = %#v, %v", outcome, err)
	}
	if got := recorder.values(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("guarded targeted charges = %v, want [3]", got)
	}

	targetedRight := api.Command{Action: api.ActionRightClick}
	targetedRight.SetTarget(11, 21)
	targetedRight.SetExpectedGeneration(1)
	targetedRight.SetExpectedFocus(token)
	recorder = &focusChargeRecorder{}
	outcome, err = exec.SubmitLeaseRequestWithCharge(context.Background(), []api.Command{targetedRight},
		"test", testLeaseIDs[exec], testRequestMeta("guard-targeted-right", api.RequestKindV2Single, nil), recorder.charger())
	if err != nil || outcome.Status != StatusCompleted {
		t.Fatalf("guarded targeted right click outcome = %#v, %v", outcome, err)
	}
	if got := recorder.values(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("guarded targeted right click charges = %v, want [3]", got)
	}

	mixed := []api.Command{
		{Action: api.ActionClick},
		guardedType,
		api.NewScrollCommand(0, 2),
	}
	recorder = &focusChargeRecorder{}
	outcome, err = exec.SubmitLeaseRequestWithCharge(context.Background(), mixed,
		"test", testLeaseIDs[exec], testRequestMeta("guard-mixed", api.RequestKindV2Batch, nil), recorder.charger())
	if err != nil || outcome.Status != StatusCompleted || outcome.Total != 3 || outcome.Completed != 3 {
		t.Fatalf("mixed outcome = %#v, %v", outcome, err)
	}
	if got := recorder.values(); len(got) != 1 || got[0] != 5 {
		t.Fatalf("mixed charges = %v, want [5]", got)
	}

	// Focus changes; the old token must fail before any new input.
	backend.SetFocus(knownFocus(60, 10, 20, 200, 150))
	beforeOps := len(backend.Operations())
	stale := api.Command{Action: api.ActionType, Value: "b"}
	stale.SetExpectedFocus(token)
	outcome, err = exec.SubmitLease(context.Background(), []api.Command{stale}, "test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("stale guarded submit: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.Effect != EffectNotStarted ||
		!errors.Is(outcome.Err, desktop.ErrStaleFocus) {
		t.Fatalf("stale outcome = %#v", outcome)
	}
	ops := backend.Operations()[beforeOps:]
	for _, op := range ops {
		if op.Name == desktopfake.OpType {
			t.Fatalf("stale guard dispatched native input: %#v", ops)
		}
	}
}

func TestFocusGuardStaleGeometryPrecedesFocus(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(72, 100, 80, 500, 400))
	exec := newProbedExecutor(t, backend, 2, time.Second)
	snapshot, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	// Change geometry and focus; a command carrying both stale guards must
	// report stale_geometry without observing focus or dispatching input.
	backend.SetInfo(desktop.Info{DisplayBounds: testGeometry().DisplayBounds, GeometryGeneration: 2})
	backend.SetFocus(knownFocus(73, 10, 20, 100, 100))
	beforeOps := len(backend.Operations())
	command := api.Command{Action: api.ActionClick}
	command.SetTarget(10, 20)
	command.SetExpectedGeneration(1)
	command.SetExpectedFocus(snapshot.Token)
	outcome, err := exec.SubmitLease(context.Background(), []api.Command{command}, "test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.Effect != EffectNotStarted ||
		!errors.Is(outcome.Err, desktop.ErrStaleGeometry) {
		t.Fatalf("outcome = %#v", outcome)
	}
	for _, op := range backend.Operations()[beforeOps:] {
		switch op.Name {
		case desktopfake.OpMove, desktopfake.OpClick, desktopfake.OpFocus:
			t.Fatalf("stale geometry dispatched or observed focus: %#v", backend.Operations()[beforeOps:])
		}
	}
}

func TestFocusGuardKnownToNoneIsStale(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(74, 10, 20, 100, 100))
	exec := newProbedExecutor(t, backend, 2, time.Second)
	snapshot, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	backend.SetFocus(desktop.FocusStateNone, 0, desktop.Rect{})
	beforeOps := len(backend.Operations())
	command := api.Command{Action: api.ActionType, Value: "a"}
	command.SetExpectedFocus(snapshot.Token)
	outcome, err := exec.SubmitLease(context.Background(), []api.Command{command}, "test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusFailed || outcome.Effect != EffectNotStarted ||
		!errors.Is(outcome.Err, desktop.ErrStaleFocus) {
		t.Fatalf("outcome = %#v", outcome)
	}
	for _, op := range backend.Operations()[beforeOps:] {
		if op.Name == desktopfake.OpType {
			t.Fatalf("none-focus guard dispatched input: %#v", backend.Operations()[beforeOps:])
		}
	}
}

func TestFocusGuardTargetedClickStaleAfterMove(t *testing.T) {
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
	done := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLease(context.Background(), []api.Command{command}, "test", testLeaseIDs[exec])
		if err != nil {
			t.Errorf("SubmitLease: %v", err)
		}
		done <- outcome
	}()
	waitForStarted(t, block.Started())
	backend.SetFocus(knownFocus(71, 30, 40, 100, 100))
	block.Release()
	outcome := <-done
	if outcome.Status != StatusFailed || outcome.Effect != EffectPartial || outcome.Completed != 0 ||
		outcome.FailedIndex != 0 || !errors.Is(outcome.Err, desktop.ErrStaleFocus) {
		t.Fatalf("outcome = %#v", outcome)
	}
	ops := backend.Operations()
	moves, clicks := 0, 0
	for _, op := range ops {
		switch op.Name {
		case desktopfake.OpMove:
			moves++
		case desktopfake.OpClick:
			clicks++
		}
	}
	if moves != 1 || clicks != 0 {
		t.Fatalf("moves=%d clicks=%d, want move only", moves, clicks)
	}
}

func TestFocusGuardLeaseRevocationAndCancellationDuringObservation(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(80, 100, 80, 500, 400))
	exec := newProbedExecutor(t, backend, 2, time.Second)
	snapshot, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	block := backend.BlockNext(desktopfake.OpFocus)
	defer block.Release()
	command := api.Command{Action: api.ActionType, Value: "x"}
	command.SetExpectedFocus(snapshot.Token)
	done := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLease(context.Background(), []api.Command{command}, "test", testLeaseIDs[exec])
		if err != nil {
			t.Errorf("SubmitLease: %v", err)
		}
		done <- outcome
	}()
	waitForStarted(t, block.Started())
	exec.mu.Lock()
	exec.lease.State = LeaseStateReleasing
	exec.mu.Unlock()
	block.Release()
	outcome := <-done
	if outcome.Status != StatusUnavailable || outcome.Effect != EffectNotStarted {
		t.Fatalf("revoked outcome = %#v", outcome)
	}
	for _, op := range backend.Operations() {
		if op.Name == desktopfake.OpType {
			t.Fatalf("revoked guard dispatched input: %#v", backend.Operations())
		}
	}
	exec.mu.Lock()
	exec.lease.State = LeaseStateLeased
	exec.mu.Unlock()

	block2 := backend.BlockNext(desktopfake.OpFocus)
	defer block2.Release()
	ctx, cancel := context.WithCancel(context.Background())
	done2 := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLease(ctx, []api.Command{command}, "test", testLeaseIDs[exec])
		if err != nil {
			t.Errorf("SubmitLease cancel: %v", err)
		}
		done2 <- outcome
	}()
	waitForStarted(t, block2.Started())
	cancel()
	block2.Release()
	outcome = <-done2
	if outcome.Status != StatusCancelled || outcome.Effect != EffectNotStarted {
		t.Fatalf("cancelled outcome = %#v", outcome)
	}
}

func TestFocusGuardDisplayLossFaults(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(90, 10, 20, 100, 100))
	exec := newProbedExecutor(t, backend, 2, time.Second)
	snapshot, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	backend.FailNext(desktopfake.OpFocus, desktop.ErrUnavailable)
	command := api.Command{Action: api.ActionKeyTap, Value: "a"}
	command.SetExpectedFocus(snapshot.Token)
	outcome, err := exec.SubmitLease(context.Background(), []api.Command{command}, "test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusUnavailable || outcome.Effect != EffectNotStarted {
		t.Fatalf("display-loss outcome = %#v", outcome)
	}
	if exec.Ready() {
		t.Fatal("display loss during focus guard did not fault executor")
	}
	for _, op := range backend.Operations() {
		if op.Name == desktopfake.OpKeyTap {
			t.Fatalf("display loss dispatched input: %#v", backend.Operations())
		}
	}
}

func TestFocusGuardReplayAndCoalescing(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(111, 10, 20, 300, 200))
	exec := newProbedExecutor(t, backend, 4, time.Second)
	snapshot, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	command := api.Command{Action: api.ActionType, Value: "a"}
	command.SetExpectedFocus(snapshot.Token)
	commands := []api.Command{command}
	meta := testRequestMeta("focus-replay", api.RequestKindV2Single, commands)
	recorder := &focusChargeRecorder{}
	first, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta, recorder.charger())
	if err != nil || first.Status != StatusCompleted {
		t.Fatalf("first outcome = %#v, %v", first, err)
	}
	beforeOps := len(backend.Operations())
	backend.SetFocus(knownFocus(112, 50, 60, 100, 100))
	recorder = &focusChargeRecorder{}
	replay, err := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta, recorder.charger())
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !replay.Replayed || replay.Status != StatusCompleted || len(recorder.values()) != 0 {
		t.Fatalf("replay = %#v charges=%v", replay, recorder.values())
	}
	if len(backend.Operations()) != beforeOps {
		t.Fatalf("replay performed native calls: %#v", backend.Operations()[beforeOps:])
	}
	changed := api.Command{Action: api.ActionType, Value: "a"}
	changed.SetExpectedFocus(strings.Repeat("cd", 32))
	if _, err := exec.SubmitLeaseRequestWithCharge(context.Background(), []api.Command{changed},
		"test", testLeaseIDs[exec], meta, recorder.charger()); !errors.Is(err, ErrRequestConflict) {
		t.Fatalf("changed token conflict error = %v, want ErrRequestConflict", err)
	}
}

func TestFocusTokenBoundToExecutor(t *testing.T) {
	backend1 := desktopfake.New()
	backend1.SetInfo(testGeometry())
	backend1.SetFocus(knownFocus(1, 10, 20, 100, 100))
	exec1 := newProbedExecutor(t, backend1, 2, time.Second)
	backend2 := desktopfake.New()
	backend2.SetInfo(testGeometry())
	backend2.SetFocus(knownFocus(1, 10, 20, 100, 100))
	exec2 := newProbedExecutor(t, backend2, 2, time.Second)
	first, err := exec1.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("exec1 ObserveFocus: %v", err)
	}
	second, err := exec2.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("exec2 ObserveFocus: %v", err)
	}
	if first.Token == second.Token {
		t.Fatal("different executor instances produced the same focus token")
	}
	command := api.Command{Action: api.ActionType, Value: "a"}
	command.SetExpectedFocus(first.Token)
	outcome, err := exec2.SubmitLease(context.Background(), []api.Command{command}, "test", testLeaseIDs[exec2])
	if err != nil {
		t.Fatalf("exec2 guarded submit: %v", err)
	}
	if outcome.Status != StatusFailed || !errors.Is(outcome.Err, desktop.ErrStaleFocus) {
		t.Fatalf("cross-executor token outcome = %#v", outcome)
	}
}

func TestFocusGuardRejectsUnsupportedActionsAndMalformedToken(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	valid := strings.Repeat("aa", 32)
	bad := []api.Command{
		func() api.Command {
			cmd := api.NewMoveCommand(1, 2, 1)
			cmd.SetExpectedFocus(valid)
			return cmd
		}(),
		func() api.Command {
			cmd := api.NewScrollCommand(0, 1)
			cmd.SetExpectedFocus(valid)
			return cmd
		}(),
		func() api.Command {
			cmd := api.Command{Action: api.ActionType, Value: "a"}
			cmd.SetExpectedFocus("ABC")
			return cmd
		}(),
	}
	for i, command := range bad {
		recorder := &focusChargeRecorder{}
		_, err := exec.SubmitLeaseRequestWithCharge(context.Background(), []api.Command{command},
			"test", testLeaseIDs[exec], testRequestMeta("bad-guard-"+string(rune('a'+i)), api.RequestKindV2Single, nil), recorder.charger())
		if err == nil || len(recorder.values()) != 0 {
			t.Fatalf("bad guard %d error=%v charges=%v", i, err, recorder.values())
		}
	}
}

func TestFocusObservationChargeRejectsReleasingLease(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(8, 1, 2, 30, 40))
	exec := newProbedExecutor(t, backend, 2, time.Second)
	exec.mu.Lock()
	exec.lease.State = LeaseStateReleasing
	exec.mu.Unlock()
	charged := 0
	if _, err := exec.ObserveFocusWithCharge(context.Background(), func(int) error {
		charged++
		return nil
	}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("releasing-lease error = %v, want ErrUnavailable", err)
	}
	if charged != 0 {
		t.Fatalf("releasing-lease observation charged %d", charged)
	}
	exec.mu.Lock()
	exec.lease.State = LeaseStateLeased
	exec.mu.Unlock()
}

func TestFocusGuardInFlightDuplicateCoalesces(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	backend.SetFocus(knownFocus(115, 10, 20, 300, 200))
	exec := newProbedExecutor(t, backend, 4, time.Second)
	snapshot, err := exec.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("ObserveFocus: %v", err)
	}
	command := api.Command{Action: api.ActionType, Value: "a"}
	command.SetExpectedFocus(snapshot.Token)
	commands := []api.Command{command}
	meta := testRequestMeta("focus-flight", api.RequestKindV2Single, commands)
	block := backend.BlockNext(desktopfake.OpFocus)
	defer block.Release()
	recorder := &focusChargeRecorder{}
	results := make(chan Outcome, 2)
	go func() {
		outcome, submitErr := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta, recorder.charger())
		if submitErr != nil {
			t.Errorf("first submit: %v", submitErr)
		}
		results <- outcome
	}()
	waitForStarted(t, block.Started())
	go func() {
		outcome, submitErr := exec.SubmitLeaseRequestWithCharge(context.Background(), commands, "test", testLeaseIDs[exec], meta, recorder.charger())
		if submitErr != nil {
			t.Errorf("second submit: %v", submitErr)
		}
		results <- outcome
	}()
	block.Release()
	first := <-results
	second := <-results
	if first.Status != StatusCompleted || second.Status != StatusCompleted || first.Replayed == second.Replayed {
		t.Fatalf("outcomes = %#v, %#v", first, second)
	}
	if got := recorder.values(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("charges = %v, want one charge of 2", got)
	}
	typeOps := 0
	for _, op := range backend.Operations() {
		if op.Name == desktopfake.OpType {
			typeOps++
		}
	}
	if typeOps != 1 {
		t.Fatalf("type operations = %d, want 1", typeOps)
	}
}
