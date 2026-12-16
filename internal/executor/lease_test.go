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

func newLeaseExecutor(t *testing.T, backend desktop.Backend, cfg Config) *Executor {
	t.Helper()

	exec, err := New(backend, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Probe(ctx); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanupCancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})
	return exec
}

func TestLeaseReleaseBudgetUpperBound(t *testing.T) {
	budget, ok := LeaseReleaseBudget(10*time.Second, 5*time.Second)
	if !ok || budget != 15*time.Second+CancellationGrace {
		t.Fatalf("LeaseReleaseBudget = %s, %v; want 15s+grace", budget, ok)
	}
	if _, ok := LeaseReleaseBudget(-time.Second, time.Second); ok {
		t.Fatal("LeaseReleaseBudget accepted negative command timeout")
	}
	if _, ok := LeaseReleaseBudget(time.Duration(1<<63-1), time.Second); ok {
		t.Fatal("LeaseReleaseBudget failed to reject overflow")
	}
}

func TestLeaseAcquireRenewReleaseAndReacquire(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))

	first, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	if first.DesktopID != "vdi-test" || first.InstanceID != exec.InstanceID() ||
		first.State != LeaseStateLeased || first.Generation != 1 || first.ExpiresAt.IsZero() {
		t.Fatalf("lease = %#v", first)
	}
	if _, err := exec.AcquireLease("engine-b"); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("second AcquireLease error = %v, want ErrLeaseConflict", err)
	}

	renewed, err := exec.RenewLease("engine-a", first.ID)
	if err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	if !renewed.ExpiresAt.After(first.ExpiresAt) {
		t.Fatalf("renewed expiry = %v, want after %v", renewed.ExpiresAt, first.ExpiresAt)
	}
	if _, err := exec.RenewLease("engine-b", first.ID); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("foreign RenewLease error = %v, want ErrLeaseNotFound", err)
	}

	released, err := exec.ReleaseLease(context.Background(), "engine-a", first.ID)
	if err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if released.State != LeaseStateReleased {
		t.Fatalf("released lease = %#v", released)
	}
	if ops := cleanupOperations(backend); ops != 1 {
		t.Fatalf("cleanup count = %d, want 1", ops)
	}
	second, err := exec.AcquireLease("engine-b")
	if err != nil {
		t.Fatalf("reacquire: %v", err)
	}
	if second.Generation != first.Generation+1 || second.ID == first.ID {
		t.Fatalf("second lease = %#v", second)
	}
	if _, err := exec.LeaseStatus("engine-a", first.ID); err != nil {
		t.Fatalf("released status: %v", err)
	}
	if _, err := exec.LeaseStatus("engine-b", first.ID); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("foreign status error = %v, want ErrLeaseNotFound", err)
	}
}

func TestLeaseSubmissionRequiresMatchingLease(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	commands := []api.Command{{Action: api.ActionClick}}
	if _, err := exec.SubmitLease(context.Background(), commands, "engine-a", ""); !errors.Is(err, ErrLeaseRequired) {
		t.Fatalf("missing lease error = %v, want ErrLeaseRequired", err)
	}
	if _, err := exec.SubmitLease(context.Background(), commands, "engine-b", lease.ID); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("foreign lease error = %v, want ErrLeaseNotFound", err)
	}
	if _, err := exec.SubmitLease(context.Background(), commands, "engine-a", "unknown"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("unknown lease error = %v, want ErrLeaseNotFound", err)
	}

	outcome, err := exec.SubmitLease(context.Background(), commands, "engine-a", lease.ID)
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusCompleted || outcome.Effect != EffectDispatched {
		t.Fatalf("outcome = %#v", outcome)
	}
	if ops := inputOperations(backend); len(ops) != 1 || ops[0].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v", ops)
	}
}

func TestReleaseWaitsForCleanupBeforeNewOwner(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	block := backend.BlockNext(desktopfake.OpCleanup)
	defer block.Release()
	releaseDone := make(chan error, 1)
	go func() {
		_, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
		releaseDone <- err
	}()
	waitForStarted(t, block.Started())

	if _, err := exec.AcquireLease("engine-b"); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("AcquireLease during release error = %v, want ErrLeaseConflict", err)
	}
	block.Release()
	if err := <-releaseDone; err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if _, err := exec.AcquireLease("engine-b"); err != nil {
		t.Fatalf("AcquireLease after release: %v", err)
	}
}

func TestReleaseCancelsActiveLeaseJobBeforeCleanup(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	block := backend.BlockNext(desktopfake.OpClick)
	defer block.Release()
	submitDone := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "engine-a", lease.ID)
		if err != nil {
			t.Errorf("SubmitLease: %v", err)
		}
		submitDone <- outcome
	}()
	waitForStarted(t, block.Started())

	released, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
	if err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if released.State != LeaseStateReleased {
		t.Fatalf("released lease = %#v", released)
	}
	outcome := <-submitDone
	if outcome.Status != StatusCancelled || outcome.Effect != EffectUnknown {
		t.Fatalf("cancelled outcome = %#v", outcome)
	}
	if calls := cleanupOperations(backend); calls != 1 {
		t.Fatalf("cleanup count = %d, want 1", calls)
	}
}

func TestConcurrentReleaseIsIdempotent(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	block := backend.BlockNext(desktopfake.OpCleanup)
	defer block.Release()
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			released, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
			if err == nil && released.State != LeaseStateReleased {
				err = errors.New("lease was not released")
			}
			results <- err
		}()
	}
	waitForStarted(t, block.Started())
	block.Release()
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatalf("concurrent release: %v", err)
		}
	}
	if calls := cleanupOperations(backend); calls != 1 {
		t.Fatalf("cleanup count = %d, want 1", calls)
	}
	released, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
	if err != nil || released.State != LeaseStateReleased {
		t.Fatalf("idempotent release = %#v, %v", released, err)
	}
}

func TestWaitWaitsForInFlightRelease(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	block := backend.BlockNext(desktopfake.OpCleanup)
	defer block.Release()
	releaseDone := make(chan error, 1)
	go func() {
		_, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
		releaseDone <- err
	}()
	waitForStarted(t, block.Started())

	exec.BeginShutdown()
	waitCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := exec.Wait(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait during release error = %v, want deadline exceeded", err)
	}
	block.Release()
	if err := <-releaseDone; err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if err := exec.Wait(context.Background()); err != nil {
		t.Fatalf("Wait after release: %v", err)
	}
}

func TestLeaseExpiryReleasesAndFailsClosedOnCleanupError(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	cfg := testExecutorConfig(2, time.Second)
	cfg.LeaseDuration = 20 * time.Millisecond
	exec := newLeaseExecutor(t, backend, cfg)

	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	waitForLeaseState(t, exec, lease.ID, "engine-a", LeaseStateReleased)
	if calls := cleanupOperations(backend); calls != 1 {
		t.Fatalf("cleanup count = %d, want 1", calls)
	}

	backend.FailNext(desktopfake.OpCleanup, errors.New("synthetic cleanup failure"))
	second, err := exec.AcquireLease("engine-b")
	if err != nil {
		t.Fatalf("second AcquireLease: %v", err)
	}
	waitForLeaseState(t, exec, second.ID, "engine-b", LeaseStateFailed)
	waitForState(t, exec, StateFaulted)
	if _, err := exec.AcquireLease("engine-c"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("AcquireLease after cleanup failure error = %v, want ErrUnavailable", err)
	}
}

func waitForLeaseState(t *testing.T, exec *Executor, leaseID, principal string, want LeaseState) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		lease, err := exec.LeaseStatus(principal, leaseID)
		if err == nil && lease.State == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	lease, err := exec.LeaseStatus(principal, leaseID)
	t.Fatalf("lease = %#v, %v; want state %q", lease, err, want)
}

func cleanupOperations(backend *desktopfake.Backend) int {
	count := 0
	for _, operation := range backend.Operations() {
		if operation.Name == desktopfake.OpCleanup {
			count++
		}
	}
	return count
}

func inputOperations(backend *desktopfake.Backend) []desktopfake.Operation {
	operations := backend.Operations()
	filtered := make([]desktopfake.Operation, 0, len(operations))
	for _, operation := range operations {
		if operation.Name != desktopfake.OpInfo && operation.Name != desktopfake.OpCleanup {
			filtered = append(filtered, operation)
		}
	}
	return filtered
}

func TestLeaseLookupAndExpiredRenewalErrors(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))

	if _, err := exec.ReleaseLease(context.Background(), "engine-a", "unknown"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("ReleaseLease unknown error = %v, want ErrLeaseNotFound", err)
	}
	if _, err := exec.RenewLease("engine-a", "unknown"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("RenewLease unknown error = %v, want ErrLeaseNotFound", err)
	}

	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	exec.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := exec.RenewLease("engine-a", lease.ID); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("RenewLease expired error = %v, want ErrLeaseExpired", err)
	}
	if _, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "engine-a", lease.ID); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("SubmitLease expired error = %v, want ErrLeaseExpired", err)
	}
}

func TestGeometryRejectedDuringRelease(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	block := backend.BlockNext(desktopfake.OpCleanup)
	defer block.Release()
	releaseDone := make(chan error, 1)
	go func() {
		_, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
		releaseDone <- err
	}()
	waitForStarted(t, block.Started())

	if _, err := exec.Geometry(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Geometry during release error = %v, want ErrUnavailable", err)
	}
	if active := backend.Active(); active > 1 {
		t.Fatalf("active native calls = %d, want at most 1", active)
	}
	block.Release()
	if err := <-releaseDone; err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if peak := backend.MaxActive(); peak > 1 {
		t.Fatalf("peak native concurrency = %d, want 1", peak)
	}
}

func TestNonCooperativeCleanupFailsReleaseClosed(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	cfg := testExecutorConfig(2, 50*time.Millisecond)
	cfg.CleanupTimeout = 20 * time.Millisecond
	exec := newLeaseExecutor(t, backend, cfg)
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	block := backend.BlockNextNonCooperative(desktopfake.OpCleanup)
	releaseDone := make(chan error, 1)
	go func() {
		_, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
		releaseDone <- err
	}()
	waitForStarted(t, block.Started())

	select {
	case err := <-releaseDone:
		if !errors.Is(err, ErrLeaseReleaseUnconfirmed) {
			t.Fatalf("ReleaseLease error = %v, want ErrLeaseReleaseUnconfirmed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReleaseLease did not return a bounded failure")
	}
	status, err := exec.LeaseStatus("engine-a", lease.ID)
	if err != nil || status.State != LeaseStateFailed {
		t.Fatalf("lease status = %#v, %v; want failed", status, err)
	}
	if _, err := exec.AcquireLease("engine-b"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("AcquireLease after cleanup failure error = %v, want ErrUnavailable", err)
	}
	if _, err := exec.Geometry(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Geometry after cleanup failure error = %v, want ErrUnavailable", err)
	}
	if peak := backend.MaxActive(); peak > 1 {
		t.Fatalf("peak native concurrency = %d, want 1", peak)
	}
	block.Release()
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = exec.Wait(waitCtx)
	if err := exec.Cleanup(waitCtx); err == nil {
		t.Fatal("Cleanup after unconfirmed release reported success")
	}
}

func TestConcurrentReleaseCleanupFailureIsConsistent(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	backend.FailNext(desktopfake.OpCleanup, errors.New("synthetic cleanup failure"))
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
			results <- err
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-results; !errors.Is(err, ErrLeaseReleaseUnconfirmed) {
			t.Fatalf("concurrent release error = %v, want ErrLeaseReleaseUnconfirmed", err)
		}
	}
	status, err := exec.LeaseStatus("engine-a", lease.ID)
	if err != nil || status.State != LeaseStateFailed {
		t.Fatalf("lease status = %#v, %v; want failed", status, err)
	}
}

func TestShutdownDuringCleanupDoesNotStartSecondCleanup(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	cfg := testExecutorConfig(2, 100*time.Millisecond)
	cfg.CleanupTimeout = 50 * time.Millisecond
	exec := newLeaseExecutor(t, backend, cfg)
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	block := backend.BlockNextNonCooperative(desktopfake.OpCleanup)
	releaseDone := make(chan error, 1)
	go func() {
		_, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
		releaseDone <- err
	}()
	waitForStarted(t, block.Started())
	exec.BeginShutdown()
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_ = exec.Wait(shortCtx)
	shortCancel()
	block.Release()
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := exec.Wait(waitCtx); err != nil {
		t.Fatalf("Wait after cleanup return: %v", err)
	}
	if err := <-releaseDone; !errors.Is(err, ErrLeaseReleaseUnconfirmed) {
		t.Fatalf("ReleaseLease error = %v, want ErrLeaseReleaseUnconfirmed", err)
	}
	if err := exec.Cleanup(waitCtx); err == nil {
		t.Fatal("Cleanup reported success after unconfirmed cleanup")
	}
	cleanupCalls := 0
	for _, op := range backend.Operations() {
		if op.Name == desktopfake.OpCleanup {
			cleanupCalls++
		}
	}
	if cleanupCalls != 1 {
		t.Fatalf("cleanup calls = %d, want 1", cleanupCalls)
	}
}

func TestExpiryAndExplicitReleaseDoNotDuplicateCleanup(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	cfg := testExecutorConfig(2, time.Second)
	cfg.LeaseDuration = 20 * time.Millisecond
	exec := newLeaseExecutor(t, backend, cfg)
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	waitForLeaseState(t, exec, lease.ID, "engine-a", LeaseStateReleased)
	if _, err := exec.RenewLease("engine-a", lease.ID); !errors.Is(err, ErrLeaseNotFound) && !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("RenewLease after expiry error = %v", err)
	}
	released, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
	if err != nil || released.State != LeaseStateReleased {
		t.Fatalf("explicit release after expiry = %#v, %v", released, err)
	}
	if calls := cleanupOperations(backend); calls != 1 {
		t.Fatalf("cleanup calls = %d, want 1", calls)
	}
}

func TestGeometryFloodDuringReleaseDoesNotStarveCleanup(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(4, time.Second))
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	block := backend.BlockNext(desktopfake.OpCleanup)
	defer block.Release()
	releaseDone := make(chan error, 1)
	go func() {
		_, err := exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
		releaseDone <- err
	}()
	waitForStarted(t, block.Started())
	for i := 0; i < 10; i++ {
		if _, err := exec.Geometry(context.Background()); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("geometry %d error = %v, want ErrUnavailable", i, err)
		}
	}
	block.Release()
	if err := <-releaseDone; err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if peak := backend.MaxActive(); peak > 1 {
		t.Fatalf("peak native concurrency = %d, want 1", peak)
	}
}

func TestStaleReleaseObserverDoesNotFaultNewLease(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	first, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease first: %v", err)
	}
	if _, err := exec.ReleaseLease(context.Background(), "engine-a", first.ID); err != nil {
		t.Fatalf("ReleaseLease first: %v", err)
	}
	exec.mu.Lock()
	staleCleanup := exec.cleanupJob
	exec.mu.Unlock()
	second, err := exec.AcquireLease("engine-b")
	if err != nil {
		t.Fatalf("AcquireLease second: %v", err)
	}

	lease, err := exec.failCleanupIfCurrent("engine-a", first.ID, staleCleanup, context.DeadlineExceeded)
	if err != nil || lease.State != LeaseStateReleased {
		t.Fatalf("stale observer result = %#v, %v", lease, err)
	}
	if !exec.Ready() {
		t.Fatal("stale observer faulted the executor")
	}
	status, err := exec.LeaseStatus("engine-b", second.ID)
	if err != nil || status.State != LeaseStateLeased {
		t.Fatalf("new lease status = %#v, %v", status, err)
	}
	if _, err := exec.ReleaseLease(context.Background(), "engine-b", second.ID); err != nil {
		t.Fatalf("ReleaseLease second: %v", err)
	}
}

type lateCleanupBackend struct {
	*desktopfake.Backend
	delay time.Duration
}

func (b *lateCleanupBackend) Cleanup(context.Context) error {
	time.Sleep(b.delay)
	return nil
}

func TestCleanupDeadlineRejectsLateNilReturn(t *testing.T) {
	fake := desktopfake.New()
	fake.SetInfo(testGeometry())
	backend := &lateCleanupBackend{Backend: fake, delay: 100 * time.Millisecond}
	cfg := testExecutorConfig(2, 200*time.Millisecond)
	cfg.CleanupTimeout = 30 * time.Millisecond
	exec := newLeaseExecutor(t, backend, cfg)
	lease, err := exec.AcquireLease("engine-a")
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	_, err = exec.ReleaseLease(context.Background(), "engine-a", lease.ID)
	if !errors.Is(err, ErrLeaseReleaseUnconfirmed) {
		t.Fatalf("ReleaseLease error = %v, want ErrLeaseReleaseUnconfirmed", err)
	}
	status, statusErr := exec.LeaseStatus("engine-a", lease.ID)
	if statusErr != nil || status.State != LeaseStateFailed {
		t.Fatalf("lease status = %#v, %v; want failed", status, statusErr)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = exec.Wait(waitCtx)
	if err := exec.Cleanup(waitCtx); err == nil {
		t.Fatal("Cleanup accepted a late nil cleanup return")
	}
}
