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

func countOperations(backend *desktopfake.Backend, name desktopfake.OperationName) int {
	count := 0
	for _, op := range backend.Operations() {
		if op.Name == name {
			count++
		}
	}
	return count
}

func TestGeometryReadChargesOnlyAcceptedReads(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 1, time.Second)
	beforeInfo := countOperations(backend, desktopfake.OpInfo)

	charged := 0
	if _, err := exec.GeometryWithCharge(context.Background(), func(work int) error {
		charged = work
		return nil
	}); err != nil {
		t.Fatalf("GeometryWithCharge: %v", err)
	}
	if charged != 1 {
		t.Fatalf("charged work = %d, want 1", charged)
	}
	if got := countOperations(backend, desktopfake.OpInfo) - beforeInfo; got != 1 {
		t.Fatalf("accepted geometry Info calls = %d, want 1", got)
	}
	if exec.Snapshot().QueueLen != 0 {
		t.Fatal("accepted geometry left a queued job")
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	beforeInfo = countOperations(backend, desktopfake.OpInfo)
	charged = 0
	if _, err := exec.GeometryWithCharge(canceledCtx, func(int) error {
		charged++
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled geometry error = %v, want context.Canceled", err)
	}
	if charged != 0 {
		t.Fatalf("pre-canceled geometry charged %d", charged)
	}
	if got := countOperations(backend, desktopfake.OpInfo) - beforeInfo; got != 0 {
		t.Fatalf("pre-canceled geometry called Info %d times, want 0", got)
	}
	if snapshot := exec.Snapshot(); snapshot.QueueLen != 0 || snapshot.Active {
		t.Fatalf("pre-canceled geometry queued or activated work: %#v", snapshot)
	}

	// Cancellation observed only after the executor lock is acquired must not
	// charge or enqueue either.
	exec.mu.Lock()
	ctx, cancel2 := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := exec.GeometryWithCharge(ctx, func(int) error {
			charged++
			return nil
		})
		done <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancel2()
	exec.mu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("locked-check geometry error = %v, want context.Canceled", err)
	}
	if charged != 0 {
		t.Fatalf("locked-check geometry charged %d", charged)
	}
	if snapshot := exec.Snapshot(); snapshot.QueueLen != 0 || snapshot.Active {
		t.Fatalf("locked-check geometry queued or activated work: %#v", snapshot)
	}

	// Queue full: one active blocked move and one queued click.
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
	if _, err := exec.GeometryWithCharge(context.Background(), func(int) error {
		charged++
		return nil
	}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("queue-full geometry error = %v, want ErrQueueFull", err)
	}
	if charged != 0 {
		t.Fatalf("queue-full geometry charged %d", charged)
	}
	block.Release()
	<-activeDone
	<-queuedDone

	// Draining rejects before charging.
	exec.BeginShutdown()
	charged = 0
	if _, err := exec.GeometryWithCharge(context.Background(), func(int) error {
		charged++
		return nil
	}); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("draining geometry error = %v, want ErrShuttingDown", err)
	}
	if charged != 0 {
		t.Fatalf("draining geometry charged %d", charged)
	}
}

func TestGeometryChargeRejectsReleasingLease(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	exec.mu.Lock()
	exec.lease.State = LeaseStateReleasing
	exec.mu.Unlock()
	charged := 0
	if _, err := exec.GeometryWithCharge(context.Background(), func(int) error {
		charged++
		return nil
	}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("releasing-lease geometry error = %v, want ErrUnavailable", err)
	}
	if charged != 0 {
		t.Fatalf("releasing-lease geometry charged %d", charged)
	}
	exec.mu.Lock()
	exec.lease.State = LeaseStateLeased
	exec.mu.Unlock()
}
