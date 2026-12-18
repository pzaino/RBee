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

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

type d06rTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *d06rTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *d06rTestClock) Advance(duration time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(duration)
	c.mu.Unlock()
}

func newD06RLeaseServer(t *testing.T, backend *desktopfake.Backend, leaseDuration time.Duration, now func() time.Time) (*Server, *executor.Executor) {
	t.Helper()
	backend.SetInfo(desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600},
		GeometryGeneration: 1,
	})
	exec, err := executor.New(backend, executor.Config{
		QueueCapacity:      16,
		CommandTimeout:     2 * time.Second,
		DesktopID:          testDesktopID,
		LeaseDuration:      leaseDuration,
		CleanupTimeout:     2 * time.Second,
		OutcomeRetention:   time.Minute,
		OutcomeCapacity:    64,
		MaxScrollMagnitude: 10,
		Now:                now,
	})
	if err != nil {
		t.Fatalf("executor.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	if err := exec.Probe(ctx); err != nil {
		cancel()
		t.Fatalf("executor.Probe: %v", err)
	}
	cancel()
	t.Cleanup(func() {
		exec.BeginShutdown()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanupCancel()
		_ = exec.Wait(cleanupCtx)
		_ = exec.Cleanup(cleanupCtx)
	})
	s, err := New(exec, permissiveAdmission(), testLogger(), security.AuthenticatorFunc(leaseAuthenticator), testServerConfig())
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return s, exec
}

func d06rDenialSnapshot(t *testing.T, s *Server) (uint64, map[string]uint64) {
	t.Helper()
	return obsDenialTotal(t, renderObsMetrics(t, s))
}

func d06rAssertExactlyOneDenial(t *testing.T, s *Server, beforeTotal uint64, beforeValues map[string]uint64, stage, reason string) {
	t.Helper()
	afterTotal, afterValues := d06rDenialSnapshot(t, s)
	if afterTotal != beforeTotal+1 {
		t.Fatalf("total admission denials = %d -> %d, want +1", beforeTotal, afterTotal)
	}
	wantKey := `rbee_admission_denials_total{stage="` + stage + `",reason="` + reason + `"}`
	if _, ok := afterValues[wantKey]; !ok {
		t.Fatalf("denial sample %s missing", wantKey)
	}
	for key, after := range afterValues {
		before := beforeValues[key]
		delta := after - before
		if key == wantKey {
			if delta != 1 {
				t.Fatalf("denial sample %s delta = %d, want 1", key, delta)
			}
			continue
		}
		if delta != 0 {
			t.Fatalf("unrelated denial sample %s changed by %d", key, delta)
		}
	}
}

func d06rCleanupOperations(backend *desktopfake.Backend) int {
	count := 0
	for _, operation := range backend.Operations() {
		if operation.Name == desktopfake.OpCleanup {
			count++
		}
	}
	return count
}

func d06rAssertSlotsReleased(t *testing.T, s *Server) {
	t.Helper()
	payload := renderObsMetrics(t, s)
	for _, scope := range []string{"native", "control", "metrics"} {
		if got := obsSample(t, payload, `rbee_handler_slots_in_use{scope="`+scope+`"}`); got != "0" {
			t.Fatalf("handler slots in use scope=%s = %s, want 0", scope, got)
		}
	}
}

func waitD06RLeaseState(t *testing.T, exec *executor.Executor, principal, leaseID string, want executor.LeaseState) {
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
	t.Fatalf("lease %s state = %#v, %v; want %s", leaseID, lease, err, want)
}

func TestD06RRepeatedHTTPHandlerSlotCycles(t *testing.T) {
	const cycles = 8
	for cycle := 0; cycle < cycles; cycle++ {
		backend := desktopfake.New()
		s, exec := newD06RLeaseServer(t, backend, time.Minute, nil)
		if rr := serveLease(t, s, http.MethodGet, "/healthz", "", "", ""); rr.Code != http.StatusOK {
			t.Fatalf("cycle %d healthz status = %d", cycle, rr.Code)
		}
		if rr := serveLease(t, s, http.MethodGet, "/readyz", "", "", ""); rr.Code != http.StatusOK {
			t.Fatalf("cycle %d readyz status = %d", cycle, rr.Code)
		}
		lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
		if rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, "cycle-request-"+strconv.Itoa(cycle)); rr.Code != http.StatusOK {
			t.Fatalf("cycle %d command status = %d, body=%s", cycle, rr.Code, rr.Body.String())
		}
		if rr := serveLease(t, s, http.MethodDelete, "/v2/sessions/"+lease.LeaseID, `{}`, "", lease.LeaseID); rr.Code != http.StatusOK {
			t.Fatalf("cycle %d release status = %d, body=%s", cycle, rr.Code, rr.Body.String())
		}
		d06rAssertSlotsReleased(t, s)
		if snapshot := exec.Snapshot(); snapshot.Active || snapshot.QueueLen != 0 || snapshot.MaintenanceActive || snapshot.LeaseID != "" {
			t.Fatalf("cycle %d executor snapshot = %#v", cycle, snapshot)
		}
		exec.BeginShutdown()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := exec.Wait(shutdownCtx); err != nil {
			cancel()
			t.Fatalf("cycle %d Wait: %v", cycle, err)
		}
		if err := exec.Cleanup(shutdownCtx); err != nil {
			cancel()
			t.Fatalf("cycle %d Cleanup: %v", cycle, err)
		}
		cancel()
	}
}

func TestD06RHTTPExpiredStaleForeignLeaseDenialAccounting(t *testing.T) {
	t.Run("deterministic clock expiry returns typed lease_expired once without input", func(t *testing.T) {
		backend := desktopfake.New()
		clock := &d06rTestClock{now: time.Now()}
		s, exec := newD06RLeaseServer(t, backend, time.Hour, clock.Now)
		lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
		clock.Advance(2 * time.Hour)

		beforeTotal, beforeValues := d06rDenialSnapshot(t, s)
		opsBefore := len(inputOperations(backend))
		rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, "d06r-expired-request")
		assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseExpired)
		d06rAssertExactlyOneDenial(t, s, beforeTotal, beforeValues, "lease", "expired")
		if got := len(inputOperations(backend)); got != opsBefore {
			t.Fatalf("expired lease rejection dispatched native input: %d -> %d", opsBefore, got)
		}
		if _, found := exec.RequestOutcome("lease-principal", "d06r-expired-request"); found {
			t.Fatal("rejected expired request was recorded in the outcome registry")
		}
		if _, err := exec.LeaseStatus("lease-principal", lease.LeaseID); err != nil {
			t.Fatalf("expired-by-clock lease status: %v", err)
		}
		d06rAssertSlotsReleased(t, s)
		if _, err := exec.ReleaseLease(context.Background(), "lease-principal", lease.LeaseID); err != nil {
			t.Fatalf("cleanup expired-by-clock lease: %v", err)
		}
	})

	t.Run("real expiry cleanup yields lease_not_found branch once", func(t *testing.T) {
		backend := desktopfake.New()
		s, exec := newD06RLeaseServer(t, backend, 15*time.Millisecond, nil)
		lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
		waitD06RLeaseState(t, exec, "lease-principal", lease.LeaseID, executor.LeaseStateReleased)

		beforeTotal, beforeValues := d06rDenialSnapshot(t, s)
		opsBefore := len(inputOperations(backend))
		rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", lease.LeaseID, "d06r-expired-cleanup-request")
		assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseRequired)
		d06rAssertExactlyOneDenial(t, s, beforeTotal, beforeValues, "lease", "not_found")
		if got := len(inputOperations(backend)); got != opsBefore {
			t.Fatalf("expired cleanup rejection dispatched native input: %d -> %d", opsBefore, got)
		}
		if _, found := exec.RequestOutcome("lease-principal", "d06r-expired-cleanup-request"); found {
			t.Fatal("rejected expired-cleanup request was recorded in the outcome registry")
		}
		if calls := d06rCleanupOperations(backend); calls != 1 {
			t.Fatalf("expiry cleanup calls = %d, want 1", calls)
		}
		d06rAssertSlotsReleased(t, s)
	})

	t.Run("foreign and stale lease identities reject once each without input", func(t *testing.T) {
		backend := desktopfake.New()
		s, exec := newD06RLeaseServer(t, backend, time.Minute, nil)
		oldLease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
		if rr := serveLease(t, s, http.MethodDelete, "/v2/sessions/"+oldLease.LeaseID, `{}`, "", oldLease.LeaseID); rr.Code != http.StatusOK {
			t.Fatalf("release old lease status = %d, body = %s", rr.Code, rr.Body.String())
		}
		lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
		opsBefore := len(inputOperations(backend))
		d06rAssertSlotsReleased(t, s)

		beforeTotal, beforeValues := d06rDenialSnapshot(t, s)
		rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "other", lease.LeaseID, "d06r-foreign-request")
		assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseRequired)
		d06rAssertExactlyOneDenial(t, s, beforeTotal, beforeValues, "lease", "not_found")
		if got := len(inputOperations(backend)); got != opsBefore {
			t.Fatalf("foreign lease rejection dispatched native input: %d -> %d", opsBefore, got)
		}
		if _, found := exec.RequestOutcome("other-principal", "d06r-foreign-request"); found {
			t.Fatal("rejected foreign request was recorded in the outcome registry")
		}

		beforeTotal, beforeValues = d06rDenialSnapshot(t, s)
		rr = serveLease(t, s, http.MethodGet, "/v2/sessions/"+lease.LeaseID, "", "other", "")
		assertErrorResponse(t, rr, http.StatusNotFound, api.ErrorNotFound)
		d06rAssertExactlyOneDenial(t, s, beforeTotal, beforeValues, "lease", "not_found")

		beforeTotal, beforeValues = d06rDenialSnapshot(t, s)
		rr = serveRequestID(t, s, http.MethodPost, "/v2/commands", `{"action":"click"}`, "", oldLease.LeaseID, "d06r-stale-request")
		assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseRequired)
		d06rAssertExactlyOneDenial(t, s, beforeTotal, beforeValues, "lease", "not_found")
		if got := len(inputOperations(backend)); got != opsBefore {
			t.Fatalf("stale lease rejection dispatched native input: %d -> %d", opsBefore, got)
		}
		if _, found := exec.RequestOutcome("lease-principal", "d06r-stale-request"); found {
			t.Fatal("rejected stale request was recorded in the outcome registry")
		}
		d06rAssertSlotsReleased(t, s)
		if _, err := exec.ReleaseLease(context.Background(), "lease-principal", lease.LeaseID); err != nil {
			t.Fatalf("release later lease: %v", err)
		}
	})

	t.Run("accepted command replay and outcome remain stable after rejections", func(t *testing.T) {
		backend := desktopfake.New()
		s, exec := newD06RLeaseServer(t, backend, time.Minute, nil)
		lease := decodeLease(t, serveLease(t, s, http.MethodPost, "/v2/sessions", `{}`, "", ""))
		beforeTotal, beforeValues := d06rDenialSnapshot(t, s)
		opsBefore := len(inputOperations(backend))

		const requestID = "d06r-accepted-replay-1"
		body := `{"action":"click"}`
		first := serveRequestID(t, s, http.MethodPost, "/v2/commands", body, "", lease.LeaseID, requestID)
		if first.Code != http.StatusOK {
			t.Fatalf("accepted command status = %d, body = %s", first.Code, first.Body.String())
		}
		var firstResult api.Result
		if err := json.Unmarshal(first.Body.Bytes(), &firstResult); err != nil {
			t.Fatalf("decode accepted result: %v", err)
		}
		if firstResult.Status != api.StatusOK || firstResult.Outcome == nil ||
			firstResult.Outcome.Status != api.OutcomeStatusCompleted ||
			firstResult.Outcome.Effect != api.OutcomeEffectDispatched ||
			firstResult.Outcome.Completed != 1 || firstResult.Outcome.Total != 1 ||
			firstResult.Outcome.RequestID != requestID || firstResult.Outcome.InstanceID != exec.InstanceID() ||
			firstResult.Outcome.LeaseID != lease.LeaseID || firstResult.Outcome.LeaseGeneration != lease.Generation {
			t.Fatalf("accepted result = %#v", firstResult)
		}
		opsAfterCommand := len(inputOperations(backend))
		if opsAfterCommand != opsBefore+1 {
			t.Fatalf("accepted command input operations = %d, want %d", opsAfterCommand, opsBefore+1)
		}
		replayTotal := obsSample(t, renderObsMetrics(t, s), "rbee_request_replay_terminal_total")
		if replayTotal != "0" {
			t.Fatalf("terminal replay metric before replay = %s, want 0", replayTotal)
		}

		// Rejected attempts between the original and replay must not affect
		// replay, outcome, native input or denial accounting.
		rejectedBeforeTotal, rejectedBeforeValues := d06rDenialSnapshot(t, s)
		rr := serveRequestID(t, s, http.MethodPost, "/v2/commands", body, "other", lease.LeaseID, "d06r-rejected-between-1")
		assertErrorResponse(t, rr, http.StatusConflict, api.ErrorLeaseRequired)
		d06rAssertExactlyOneDenial(t, s, rejectedBeforeTotal, rejectedBeforeValues, "lease", "not_found")
		if got := len(inputOperations(backend)); got != opsAfterCommand {
			t.Fatalf("rejected attempt dispatched native input: %d -> %d", opsAfterCommand, got)
		}

		replay := serveRequestID(t, s, http.MethodPost, "/v2/commands", body, "", lease.LeaseID, requestID)
		if replay.Code != http.StatusOK {
			t.Fatalf("replay status = %d, body = %s", replay.Code, replay.Body.String())
		}
		var replayResult api.Result
		if err := json.Unmarshal(replay.Body.Bytes(), &replayResult); err != nil {
			t.Fatalf("decode replay result: %v", err)
		}
		if replayResult.Status != api.StatusOK || replayResult.Outcome == nil ||
			replayResult.Outcome.Status != api.OutcomeStatusCompleted ||
			replayResult.Outcome.Effect != api.OutcomeEffectDispatched ||
			replayResult.Outcome.Completed != firstResult.Outcome.Completed ||
			replayResult.Outcome.Total != firstResult.Outcome.Total ||
			replayResult.Outcome.InstanceID != firstResult.Outcome.InstanceID ||
			replayResult.Outcome.LeaseID != firstResult.Outcome.LeaseID ||
			replayResult.Outcome.LeaseGeneration != firstResult.Outcome.LeaseGeneration {
			t.Fatalf("replay result = %#v, first = %#v", replayResult, firstResult)
		}
		if got := len(inputOperations(backend)); got != opsAfterCommand {
			t.Fatalf("replay dispatched native input: %d -> %d", opsAfterCommand, got)
		}
		if got := obsSample(t, renderObsMetrics(t, s), "rbee_request_replay_terminal_total"); got != "1" {
			t.Fatalf("terminal replay metric after replay = %s, want 1", got)
		}
		afterReplayTotal, afterReplayValues := d06rDenialSnapshot(t, s)
		if afterReplayTotal != rejectedBeforeTotal+1 {
			t.Fatalf("replay changed denial total: %d -> %d", rejectedBeforeTotal, afterReplayTotal)
		}
		for key, after := range afterReplayValues {
			if key == `rbee_admission_denials_total{stage="lease",reason="not_found"}` {
				if after != rejectedBeforeValues[key]+1 {
					t.Fatalf("lease not_found denial = %d, want %d", after, rejectedBeforeValues[key]+1)
				}
				continue
			}
			if after != rejectedBeforeValues[key] {
				t.Fatalf("replay changed unrelated denial sample %s: %d -> %d", key, rejectedBeforeValues[key], after)
			}
		}

		outcomeRR := serveLease(t, s, http.MethodGet, "/v2/requests/"+requestID, "", "", "")
		if outcomeRR.Code != http.StatusOK {
			t.Fatalf("outcome status = %d, body = %s", outcomeRR.Code, outcomeRR.Body.String())
		}
		var recorded api.RequestOutcome
		if err := json.Unmarshal(outcomeRR.Body.Bytes(), &recorded); err != nil {
			t.Fatalf("decode recorded outcome: %v", err)
		}
		if recorded.RequestID != requestID || recorded.Status != string(api.OutcomeStatusCompleted) ||
			recorded.Effect != string(api.OutcomeEffectDispatched) || recorded.Completed != 1 || recorded.Total != 1 ||
			recorded.InstanceID != exec.InstanceID() || recorded.LeaseID != lease.LeaseID ||
			recorded.LeaseGeneration != lease.Generation {
			t.Fatalf("recorded outcome = %#v", recorded)
		}
		if got := obsSample(t, renderObsMetrics(t, s), "rbee_request_replay_terminal_total"); got != "1" {
			t.Fatalf("outcome read changed terminal replay metric: %s", got)
		}
		if got := len(inputOperations(backend)); got != opsAfterCommand {
			t.Fatalf("outcome read dispatched native input: %d -> %d", opsAfterCommand, got)
		}
		// The pre-replay baseline denial count should only differ by the one
		// interleaved rejected attempt; no denial was recorded for accepted
		// command, replay or outcome read.
		finalTotal, finalValues := d06rDenialSnapshot(t, s)
		if finalTotal != beforeTotal+1 {
			t.Fatalf("final denial total = %d, want %d", finalTotal, beforeTotal+1)
		}
		if finalValues[`rbee_admission_denials_total{stage="lease",reason="not_found"}`] != beforeValues[`rbee_admission_denials_total{stage="lease",reason="not_found"}`]+1 {
			t.Fatalf("final lease not_found denial mismatch: before=%v final=%v", beforeValues, finalValues)
		}
		d06rAssertSlotsReleased(t, s)
		if rr := serveLease(t, s, http.MethodDelete, "/v2/sessions/"+lease.LeaseID, `{}`, "", lease.LeaseID); rr.Code != http.StatusOK {
			t.Fatalf("release lease status = %d, body = %s", rr.Code, rr.Body.String())
		}
		d06rAssertSlotsReleased(t, s)
	})
}
