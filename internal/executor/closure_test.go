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
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/pkg/api"
)

type d06rResources struct {
	goroutines int
	fds        int
	types      map[string]int
}

func d06rResourceSnapshot(t *testing.T) d06rResources {
	t.Helper()
	runtime.GC()
	snapshot := d06rResources{goroutines: runtime.NumGoroutine(), types: map[string]int{}}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return snapshot
	}
	for _, entry := range entries {
		target, err := os.Readlink("/proc/self/fd/" + entry.Name())
		if err != nil {
			continue
		}
		snapshot.fds++
		kind := "other"
		switch {
		case strings.HasPrefix(target, "anon_inode:"):
			kind = "anon_inode"
		case strings.HasPrefix(target, "pipe:"):
			kind = "pipe"
		case strings.HasPrefix(target, "socket:"):
			kind = "socket"
		case strings.HasPrefix(target, "/"):
			kind = "file"
		}
		snapshot.types[kind]++
	}
	return snapshot
}

func d06rResourceString(snapshot d06rResources) string {
	keys := make([]string, 0, len(snapshot.types))
	for key := range snapshot.types {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, snapshot.types[key]))
	}
	return fmt.Sprintf("goroutines=%d fds=%d types=[%s]", snapshot.goroutines, snapshot.fds, strings.Join(parts, ","))
}

func d06rAssertJoined(t *testing.T, exec *Executor) {
	t.Helper()
	for name, done := range map[string]chan struct{}{
		"worker":      exec.workerDone,
		"maintenance": exec.maintenanceDone,
		"lifecycle":   exec.lifecycleDone,
	} {
		select {
		case <-done:
		default:
			t.Fatalf("%s goroutine/channel was not joined", name)
		}
	}
	exec.mu.Lock()
	defer exec.mu.Unlock()
	if exec.active != nil || len(exec.queue) != 0 {
		t.Fatalf("executor still active/queued after join: active=%v queue=%d", exec.active != nil, len(exec.queue))
	}
	if exec.lease != nil || exec.leaseTimer != nil || exec.maintenanceJob != nil {
		t.Fatalf("executor retained lease/timer/maintenance after join: lease=%v timer=%v maintenance=%v", exec.lease != nil, exec.leaseTimer != nil, exec.maintenanceJob != nil)
	}
	if exec.cleanupPending || exec.cleanupRunning {
		t.Fatalf("executor cleanup still pending/running after join: pending=%v running=%v", exec.cleanupPending, exec.cleanupRunning)
	}
	if len(exec.lifecycleEvents) != 0 {
		t.Fatalf("bounded lifecycle event buffer not drained: %d", len(exec.lifecycleEvents))
	}
}

func TestD06RRepeatedExecutorProbeLeaseShutdownCycles(t *testing.T) {
	before := d06rResourceSnapshot(t)
	t.Run("healthy periodic idle-probe cycles join every goroutine and timer", func(t *testing.T) {
		const cycles = 12
		for cycle := 0; cycle < cycles; cycle++ {
			backend := desktopfake.New()
			backend.SetInfo(testGeometry())
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			cfg := observabilityConfig(time.Second, 2*time.Millisecond, logger)
			cfg.LeaseDuration = time.Second
			exec, err := New(backend, cfg)
			if err != nil {
				t.Fatalf("cycle %d New: %v", cycle, err)
			}
			probeCtx, cancelProbe := context.WithTimeout(context.Background(), 2*time.Second)
			if err := exec.Probe(probeCtx); err != nil {
				cancelProbe()
				t.Fatalf("cycle %d Probe: %v", cycle, err)
			}
			cancelProbe()

			lease, err := exec.AcquireLease("cycle-principal")
			if err != nil {
				t.Fatalf("cycle %d AcquireLease: %v", cycle, err)
			}
			d05WaitFor(t, 2*time.Second, fmt.Sprintf("cycle %d periodic idle probe", cycle), func() bool {
				return !exec.Snapshot().LastProbeSuccess.IsZero()
			})
			if got := len(inputOperations(backend)); got != 0 {
				t.Fatalf("cycle %d idle probe emitted input operations: %d", cycle, got)
			}
			releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 2*time.Second)
			released, err := exec.ReleaseLease(releaseCtx, "cycle-principal", lease.ID)
			cancelRelease()
			if err != nil || released.State != LeaseStateReleased {
				t.Fatalf("cycle %d ReleaseLease = %#v, %v", cycle, released, err)
			}
			if calls := cleanupOperations(backend); calls != 1 {
				t.Fatalf("cycle %d cleanup calls = %d, want 1", cycle, calls)
			}

			exec.BeginShutdown()
			shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 2*time.Second)
			if err := exec.Wait(shutdownCtx); err != nil {
				cancelShutdown()
				t.Fatalf("cycle %d Wait: %v", cycle, err)
			}
			if err := exec.Cleanup(shutdownCtx); err != nil {
				cancelShutdown()
				t.Fatalf("cycle %d Cleanup: %v", cycle, err)
			}
			cancelShutdown()
			d06rAssertJoined(t, exec)
			if snapshot := exec.Snapshot(); snapshot.State != StateDraining || snapshot.QueueLen != 0 || snapshot.Active || snapshot.MaintenanceActive {
				t.Fatalf("cycle %d final snapshot = %#v", cycle, snapshot)
			}
		}
	})

	t.Run("fault cycles join worker maintenance and logger", func(t *testing.T) {
		const cycles = 3
		for cycle := 0; cycle < cycles; cycle++ {
			backend := desktopfake.New()
			backend.SetInfo(testGeometry())
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			cfg := observabilityConfig(time.Second, 2*time.Millisecond, logger)
			cfg.LeaseDuration = time.Second
			exec, err := New(backend, cfg)
			if err != nil {
				t.Fatalf("fault cycle %d New: %v", cycle, err)
			}
			probeCtx, cancelProbe := context.WithTimeout(context.Background(), 2*time.Second)
			if err := exec.Probe(probeCtx); err != nil {
				cancelProbe()
				t.Fatalf("fault cycle %d Probe: %v", cycle, err)
			}
			cancelProbe()
			lease, err := exec.AcquireLease("fault-principal")
			if err != nil {
				t.Fatalf("fault cycle %d AcquireLease: %v", cycle, err)
			}
			backend.FailNext(desktopfake.OpClick, desktop.ErrUnavailable)
			outcome, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "fault-principal", lease.ID)
			if err != nil {
				t.Fatalf("fault cycle %d SubmitLease: %v", cycle, err)
			}
			if outcome.Status != StatusUnavailable || outcome.Effect != EffectNotStarted || outcome.Err == nil {
				t.Fatalf("fault cycle %d outcome = %#v", cycle, outcome)
			}
			waitForState(t, exec, StateFaulted)
			exec.BeginShutdown()
			shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 2*time.Second)
			if err := exec.Wait(shutdownCtx); err != nil {
				cancelShutdown()
				t.Fatalf("fault cycle %d Wait: %v", cycle, err)
			}
			// A faulted executor must retain a failed cleanup receipt instead
			// of reporting confirmed cleanup; exact error is checked, not only
			// the non-nil boolean.
			if err := exec.Cleanup(shutdownCtx); err == nil {
				cancelShutdown()
				t.Fatalf("fault cycle %d Cleanup unexpectedly succeeded", cycle)
			}
			cancelShutdown()
			d06rAssertJoined(t, exec)
		}
	})

	t.Run("blocked diagnostic logger stays bounded and joins after release", func(t *testing.T) {
		const cycles = 2
		for cycle := 0; cycle < cycles; cycle++ {
			backend := desktopfake.New()
			backend.SetInfo(testGeometry())
			handler := newBlockingLifecycleHandler()
			var releaseOnce sync.Once
			releaseLogger := func() { releaseOnce.Do(func() { close(handler.release) }) }
			defer releaseLogger()
			logger := slog.New(handler)
			cfg := observabilityConfig(time.Second, 0, logger)
			cfg.LeaseDuration = time.Second
			exec, err := New(backend, cfg)
			if err != nil {
				t.Fatalf("blocked cycle %d New: %v", cycle, err)
			}
			probeDone := make(chan error, 1)
			go func() {
				probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				probeDone <- exec.Probe(probeCtx)
			}()
			select {
			case err := <-probeDone:
				if err != nil {
					t.Fatalf("blocked cycle %d Probe: %v", cycle, err)
				}
			case <-time.After(750 * time.Millisecond):
				releaseLogger()
				t.Fatalf("blocked cycle %d Probe stalled on diagnostic logger", cycle)
			}
			select {
			case <-handler.entered:
			case <-time.After(750 * time.Millisecond):
				releaseLogger()
				t.Fatalf("blocked cycle %d logger handler never entered", cycle)
			}
			lease, err := exec.AcquireLease("blocked-principal")
			if err != nil {
				releaseLogger()
				t.Fatalf("blocked cycle %d AcquireLease: %v", cycle, err)
			}
			releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 2*time.Second)
			if _, err := exec.ReleaseLease(releaseCtx, "blocked-principal", lease.ID); err != nil {
				cancelRelease()
				releaseLogger()
				t.Fatalf("blocked cycle %d ReleaseLease: %v", cycle, err)
			}
			cancelRelease()
			exec.BeginShutdown()
			waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
			started := time.Now()
			if err := exec.Wait(waitCtx); err != nil {
				cancelWait()
				releaseLogger()
				t.Fatalf("blocked cycle %d Wait: %v", cycle, err)
			}
			if elapsed := time.Since(started); elapsed > 750*time.Millisecond {
				cancelWait()
				releaseLogger()
				t.Fatalf("blocked cycle %d Wait exceeded bounded grace: %s", cycle, elapsed)
			}
			cancelWait()
			releaseLogger()
			select {
			case <-exec.lifecycleDone:
			case <-time.After(time.Second):
				t.Fatalf("blocked cycle %d lifecycle logger did not drain after unblock", cycle)
			}
			waitCtx, cancelWait = context.WithTimeout(context.Background(), 2*time.Second)
			if err := exec.Wait(waitCtx); err != nil {
				cancelWait()
				t.Fatalf("blocked cycle %d second Wait: %v", cycle, err)
			}
			if err := exec.Cleanup(waitCtx); err != nil {
				cancelWait()
				t.Fatalf("blocked cycle %d Cleanup: %v", cycle, err)
			}
			cancelWait()
			d06rAssertJoined(t, exec)
		}
	})

	// Give runtime timers/GC goroutines a bounded chance to settle; then
	// compare stable process resources with a small runtime-owned tolerance.
	time.Sleep(50 * time.Millisecond)
	after := d06rResourceSnapshot(t)
	t.Logf("resource observations before=[%s] after=[%s]", d06rResourceString(before), d06rResourceString(after))
	if after.goroutines > before.goroutines+2 {
		t.Fatalf("goroutines grew across repeated joined cycles: before=%d after=%d", before.goroutines, after.goroutines)
	}
	if before.fds > 0 {
		if after.fds > before.fds+1 {
			t.Fatalf("open file descriptors grew across repeated joined cycles: before=%s after=%s", d06rResourceString(before), d06rResourceString(after))
		}
		for kind, count := range after.types {
			if count > before.types[kind]+1 {
				t.Fatalf("file descriptor type %s grew across cycles: before=%d after=%d (%s -> %s)", kind, before.types[kind], count, d06rResourceString(before), d06rResourceString(after))
			}
		}
	}
}

func TestD06RStaleReleaseObserverDoesNotFaultOrCountLaterLease(t *testing.T) {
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
	before := d05RenderMetrics(t, exec)
	beforeChecks := map[string]string{
		`rbee_lease_operations_total{operation="release_unconfirmed"}`:         "0",
		`rbee_cleanup_outcomes_total{kind="lease",outcome="unconfirmed"}`:      "0",
		`rbee_cleanup_outcomes_total{kind="lease",outcome="late_return"}`:      "0",
		`rbee_executor_faults_total{reason="release_unconfirmed"}`:             "0",
		`rbee_executor_jobs_terminal_total{kind="cleanup",status="completed"}`: "1",
	}
	for sample, want := range beforeChecks {
		if got := d05MetricValue(t, before, sample); got != want {
			t.Fatalf("baseline sample %s = %s, want %s", sample, got, want)
		}
	}

	lease, err := exec.failCleanupIfCurrent("engine-a", first.ID, staleCleanup, context.DeadlineExceeded)
	if err != nil || lease.State != LeaseStateReleased {
		t.Fatalf("stale observer result = %#v, %v", lease, err)
	}
	afterStale := d05RenderMetrics(t, exec)
	for sample, want := range beforeChecks {
		if got := d05MetricValue(t, afterStale, sample); got != want {
			t.Fatalf("stale observer changed sample %s = %s, want %s", sample, got, want)
		}
	}
	if !exec.Ready() {
		t.Fatal("stale observer faulted the executor")
	}
	status, err := exec.LeaseStatus("engine-b", second.ID)
	if err != nil || status.State != LeaseStateLeased {
		t.Fatalf("later lease status = %#v, %v", status, err)
	}

	outcome, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "engine-b", second.ID)
	if err != nil || outcome.Status != StatusCompleted {
		t.Fatalf("later lease command = %#v, %v", outcome, err)
	}
	if got := len(inputOperations(backend)); got != 1 {
		t.Fatalf("native input operations = %d, want 1", got)
	}
	if _, err := exec.ReleaseLease(context.Background(), "engine-b", second.ID); err != nil {
		t.Fatalf("ReleaseLease second: %v", err)
	}
}
