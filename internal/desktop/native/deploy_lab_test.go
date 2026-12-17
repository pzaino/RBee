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

//go:build linux && cgo && nativex11

package native

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/deployment"
	"github.com/pzaino/RBee/pkg/api"
	"github.com/pzaino/RBee/pkg/client"

	"github.com/robotn/xgb"
	"github.com/robotn/xgb/xproto"
)

func openKeyReceiver(t *testing.T, display *ownedXvfb) (*xgb.Conn, xproto.Window) {
	t.Helper()
	var conn *xgb.Conn
	var window xproto.Window
	writeDisplayEnv(display, func() {
		conn, window = startKeyReceiver(t)
	})
	return conn, window
}

func labRawMetricsStatus(t *testing.T, gen *labGeneration, token string) int {
	t.Helper()
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, TLSClientConfig: gen.tlsConfig(t, "engine", false)}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Timeout: 3 * time.Second, Transport: transport}
	req, err := http.NewRequest(http.MethodGet, gen.baseURL+"/metrics", nil)
	if err != nil {
		t.Fatalf("new raw metrics request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("raw metrics request: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestD06LabNativeSDKTwoDisplaysAndLaunchGuard(t *testing.T) {
	requireDeployLab(t)
	bins := buildLabBinaries(t)
	displayA := startOwnedXvfb(t, reserveLabDisplay(t))
	displayB := startOwnedXvfb(t, reserveLabDisplay(t))
	lockDir := newLabLockDir(t)
	portA := freeLabPort(t)
	portB := freeLabPort(t)
	genA := provisionLab(t, "local_token", "vdi-lab-a", portA, 15)
	genB := provisionLab(t, "local_token", "vdi-lab-b", portB, 15)

	serverA := startLabServer(t, bins, genA, displayA, lockDir)
	serverA.waitReady(t, 10*time.Second)
	serverB := startLabServer(t, bins, genB, displayB, lockDir)
	serverB.waitReady(t, 10*time.Second)

	receiverA, _ := openKeyReceiver(t, displayA)
	receiverB, _ := openKeyReceiver(t, displayB)
	sourceA := connEventSource{conn: receiverA}
	sourceB := connEventSource{conn: receiverB}
	t.Logf("owned displays, servers and receivers ready")

	// A second launch for display A, even with a different port and credentials,
	// must be refused while the original process is alive.
	genA2Port := freeLabPort(t)
	genA2 := provisionLab(t, "local_token", "vdi-lab-a", genA2Port, 15)
	output, err := runHelperLaunch(bins, genA2, displayA, lockDir)
	if err == nil || !strings.Contains(output, "already owned") {
		t.Fatalf("second same-display launch was not refused by flock: err=%v output=%q", err, output)
	}
	if conn, dialErr := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(genA2Port), 100*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatal("refused second launch opened a listener on its alternate port")
	}

	// Alias/leading-zero display forms and mismatched display flags fail before
	// any listener or native action.
	aliasCommands := [][]string{
		{"-binary", bins.rbee, "-config", genA2.configPath, "-lock-dir", lockDir},
		{"-binary", bins.rbee, "-config", genA2.configPath, "-lock-dir", lockDir, "-display", ":9999"},
	}
	for _, args := range aliasCommands {
		cmd := exec.Command(bins.helper, append([]string{"launch"}, args...)...)
		if len(args) == 6 {
			cmd.Env = append(filterDisplayEnv(os.Environ()), "DISPLAY=localhost:"+displayA.display[1:], "XAUTHORITY="+displayA.authPath)
		} else {
			cmd.Env = displayA.environment()
		}
		combined, aliasErr := cmd.CombinedOutput()
		if aliasErr == nil {
			t.Fatalf("alias/mismatch launch succeeded: %q", combined)
		}
	}
	t.Logf("launch guard checks complete")

	engineA := genA.client(t, "engine")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	capsA, err := engineA.Capabilities(ctx)
	if err != nil {
		t.Fatalf("capabilities A: %v", err)
	}
	if capsA.DesktopID != genA.desktop || capsA.InstanceID == "" || len(capsA.APIVersions) != 1 || capsA.APIVersions[0] != "v2" ||
		!capsA.FocusObservation || !capsA.FocusGuard || !capsA.TargetedClick || !capsA.LiveGeometry ||
		capsA.ScrollUnit != api.ScrollUnitWheelDetent || capsA.MaxScrollMagnitude != 10 {
		t.Fatalf("capabilities A = %#v", capsA)
	}
	leaseA, err := engineA.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("AcquireLease A: %v", err)
	}
	boundA, err := engineA.WithLeaseBinding(leaseA)
	if err != nil {
		t.Fatalf("WithLeaseBinding A: %v", err)
	}
	geometryA, err := boundA.Geometry(ctx)
	if err != nil || geometryA.DesktopID != genA.desktop || geometryA.InstanceID != capsA.InstanceID ||
		geometryA.DisplayBounds.Width != 800 || geometryA.DisplayBounds.Height != 600 {
		t.Fatalf("geometry A = %#v, %v", geometryA, err)
	}
	focusA, err := boundA.Focus(ctx)
	if err != nil || focusA.FocusState != "known" || focusA.FocusToken == nil ||
		focusA.FocusedWindowBounds == nil || focusA.FocusedWindowBounds.Width != 500 || focusA.FocusedWindowBounds.Height != 400 {
		t.Fatalf("focus A = %#v, %v", focusA, err)
	}
	focusTokenA := *focusA.FocusToken
	t.Logf("capabilities/lease/geometry/focus complete")

	if _, err := boundA.ExecuteV2WithRequestID(ctx, api.NewMoveCommand(50, 50, geometryA.GeometryGeneration), "d06-move-1"); err != nil {
		t.Fatalf("move A: %v", err)
	}
	requireDrain(t, sourceA, 30*time.Millisecond, time.Second)
	if _, err := boundA.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d06-click-1"); err != nil {
		t.Fatalf("click A: %v", err)
	}
	if !waitForButtonPress(t, receiverA, 2*time.Second) {
		t.Fatal("A native receiver did not observe click button press")
	}
	requireDrain(t, sourceA, 30*time.Millisecond, time.Second)

	guardedType := api.Command{Action: api.ActionType, Value: "hello 123"}
	guardedType.SetExpectedFocus(focusTokenA)
	if result, err := boundA.ExecuteV2WithRequestID(ctx, guardedType, "d06-type-1"); err != nil || result.Outcome == nil || result.Outcome.Status != api.OutcomeStatusCompleted {
		t.Fatalf("guarded type A = %#v, %v", result, err)
	}
	guardedEnter := api.Command{Action: api.ActionKeyTap, Value: "enter"}
	guardedEnter.SetExpectedFocus(focusTokenA)
	if _, err := boundA.ExecuteV2WithRequestID(ctx, guardedEnter, "d06-enter-1"); err != nil {
		t.Fatalf("guarded keyTap A: %v", err)
	}
	text, ok := waitForKeyText(t, receiverA, 2*time.Second)
	if !ok || text != "hello 123" {
		t.Fatalf("A native receiver text = %q, ok=%v; want hello 123", text, ok)
	}
	requireDrain(t, sourceA, 30*time.Millisecond, time.Second)

	if _, err := boundA.ExecuteV2WithRequestID(ctx, api.NewScrollCommand(0, 2), "d06-scroll-1"); err != nil {
		t.Fatalf("scroll A: %v", err)
	}
	if err := verifyWheelSequence(sourceA, wheelEvents(5, 2), 2*time.Second, 50*time.Millisecond); err != nil {
		t.Fatalf("A native wheel sequence: %v", err)
	}
	requireDrain(t, sourceA, 30*time.Millisecond, time.Second)

	mixed := []api.Command{api.NewMoveCommand(120, 140, geometryA.GeometryGeneration), api.NewScrollCommand(0, 1)}
	batchResult, err := boundA.ExecuteBatchV2WithRequestID(ctx, mixed, "d06-batch-1")
	if err != nil || batchResult.Status != api.StatusOK || batchResult.Outcome == nil ||
		batchResult.Outcome.Status != api.OutcomeStatusCompleted || batchResult.Outcome.Completed != 2 || batchResult.Outcome.Total != 2 {
		t.Fatalf("mixed batch A = %#v, %v", batchResult, err)
	}
	if err := verifyWheelSequence(sourceA, wheelEvents(5, 1), 2*time.Second, 50*time.Millisecond); err != nil {
		t.Fatalf("A native mixed-batch wheel sequence: %v", err)
	}
	requireDrain(t, sourceA, 30*time.Millisecond, time.Second)

	replay, err := boundA.ExecuteV2WithRequestID(ctx, guardedType, "d06-type-1")
	if err != nil || replay.Outcome == nil || replay.Outcome.Status != api.OutcomeStatusCompleted {
		t.Fatalf("A guarded type replay = %#v, %v", replay, err)
	}
	expectNoKeyPresses(t, receiverA, 150*time.Millisecond)
	outcome, err := boundA.Outcome(ctx, "d06-type-1")
	if err != nil || outcome.Status != "completed" || outcome.InstanceID != capsA.InstanceID ||
		outcome.LeaseID != leaseA.LeaseID || outcome.Completed != 1 || outcome.Total != 1 {
		t.Fatalf("A authoritative outcome = %#v, %v", outcome, err)
	}

	// Metrics scrape and secret-free schema checks.
	status, metricsBody := scrapeLabMetrics(t, genA)
	if status != http.StatusOK {
		t.Fatalf("metrics A status = %d", status)
	}
	if lines := strings.Count(metricsBody, "\n"); lines != 1322 {
		t.Fatalf("metrics A lines = %d, want 1322", lines)
	}
	series := 0
	for _, line := range strings.Split(metricsBody, "\n") {
		if line != "" && !strings.HasPrefix(line, "# ") {
			series++
		}
	}
	if series != 1220 {
		t.Fatalf("metrics A series = %d, want 1220", series)
	}
	for _, forbidden := range append(genA.secretStrings(t), genA.desktop, capsA.InstanceID, leaseA.LeaseID, focusTokenA) {
		if forbidden != "" && strings.Contains(metricsBody, forbidden) {
			t.Fatalf("metrics A contains forbidden dynamic/secret value")
		}
	}
	if !strings.Contains(metricsBody, `rbee_lease_ownership_state{state="leased"} 1`) ||
		!strings.Contains(metricsBody, `rbee_desktop_observation_known{source="startup"} 1`) {
		t.Fatalf("metrics A missing fixed lease/observation series")
	}

	// Role separation: metrics-only cannot acquire leases, execute input or read
	// focus; reader-only can inspect capabilities/focus but cannot lease or input;
	// engine cannot scrape metrics.
	metricsClient := genA.client(t, "metrics")
	_, err = metricsClient.AcquireLease(ctx)
	assertAPIErrorStatus(t, err, http.StatusForbidden)
	metricsBound, err := metricsClient.WithLease(leaseA.LeaseID)
	if err != nil {
		t.Fatalf("metrics WithLease: %v", err)
	}
	_, err = metricsBound.ExecuteV2(ctx, api.Command{Action: api.ActionClick})
	assertAPIErrorStatus(t, err, http.StatusForbidden)
	_, err = metricsClient.Focus(ctx)
	assertAPIErrorStatus(t, err, http.StatusForbidden)
	if status := labRawMetricsStatus(t, genA, genA.roleToken(t, "reader")); status != http.StatusForbidden {
		t.Fatalf("reader metrics scrape status = %d, want 403", status)
	}
	if status := labRawMetricsStatus(t, genA, genA.roleToken(t, "engine")); status != http.StatusForbidden {
		t.Fatalf("engine metrics scrape status = %d, want 403", status)
	}
	readerClient := genA.client(t, "reader")
	if _, err := readerClient.Capabilities(ctx); err != nil {
		t.Fatalf("reader capabilities: %v", err)
	}
	if _, err := readerClient.Focus(ctx); err != nil {
		t.Fatalf("reader focus: %v", err)
	}
	_, err = readerClient.AcquireLease(ctx)
	assertAPIErrorStatus(t, err, http.StatusForbidden)
	readerBound, _ := readerClient.WithLease(leaseA.LeaseID)
	_, err = readerBound.ExecuteV2(ctx, api.Command{Action: api.ActionClick})
	assertAPIErrorStatus(t, err, http.StatusForbidden)

	// Cross-VDI credential, desktop and lease isolation.
	engineB := genB.client(t, "engine")
	capsB, err := engineB.Capabilities(ctx)
	if err != nil || capsB.DesktopID != genB.desktop || capsB.InstanceID == capsA.InstanceID {
		t.Fatalf("capabilities B = %#v, %v", capsB, err)
	}
	leaseB, err := engineB.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("AcquireLease B while A leased: %v", err)
	}
	boundB, err := engineB.WithLeaseBinding(leaseB)
	if err != nil {
		t.Fatalf("WithLeaseBinding B: %v", err)
	}
	crossToken, err := client.New(client.Config{BaseURL: genB.baseURL, BearerToken: genA.roleToken(t, "engine"), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("cross token client: %v", err)
	}
	_, err = crossToken.Capabilities(ctx)
	assertAPIErrorStatus(t, err, http.StatusUnauthorized)
	foreignLeaseClient, err := engineB.WithLease(leaseA.LeaseID)
	if err != nil {
		t.Fatalf("foreign lease bind: %v", err)
	}
	_, err = foreignLeaseClient.ExecuteV2(ctx, api.Command{Action: api.ActionClick})
	assertAPIErrorStatus(t, err, http.StatusConflict)

	geometryB, err := boundB.Geometry(ctx)
	if err != nil || geometryB.InstanceID != capsB.InstanceID {
		t.Fatalf("geometry B = %#v, %v", geometryB, err)
	}
	if _, err := boundB.ExecuteV2WithRequestID(ctx, api.NewMoveCommand(50, 50, geometryB.GeometryGeneration), "d06-b-move"); err != nil {
		t.Fatalf("move B: %v", err)
	}
	requireDrain(t, sourceB, 30*time.Millisecond, time.Second)
	if _, err := boundB.ExecuteV2WithRequestID(ctx, api.Command{Action: api.ActionClick}, "d06-b-click"); err != nil {
		t.Fatalf("click B: %v", err)
	}
	if !waitForButtonPress(t, receiverB, 2*time.Second) {
		t.Fatal("B native receiver did not observe click button press")
	}
	requireDrain(t, sourceB, 30*time.Millisecond, time.Second)
	if err := expectNoButtonEvents(sourceA, 120*time.Millisecond); err != nil {
		t.Fatalf("A native receiver observed input while only B ran: %v", err)
	}

	if _, err := boundA.ReleaseLease(ctx, leaseA.LeaseID); err != nil {
		t.Fatalf("release A: %v", err)
	}
	if _, err := boundB.ReleaseLease(ctx, leaseB.LeaseID); err != nil {
		t.Fatalf("release B: %v", err)
	}
	_, err = boundA.ExecuteV2(ctx, api.Command{Action: api.ActionClick})
	assertAPIErrorStatus(t, err, http.StatusConflict)

	logA := serverA.logText(t)
	logB := serverB.logText(t)
	assertNoSecretsInText(t, "server A log", logA, genA.secretStrings(t))
	assertNoSecretsInText(t, "server B log", logB, genB.secretStrings(t))
	if code := serverA.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("server A graceful exit = %d", code)
	}
	if code := serverB.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("server B graceful exit = %d", code)
	}

	// Clean exit released the per-display lock and the old identity/lease/outcome
	// cannot be reused by a fresh process on the same healthy display.
	replacement := startLabServer(t, bins, genA2, displayA, lockDir)
	replacement.waitReady(t, 10*time.Second)
	engineA2 := genA2.client(t, "engine")
	capsA2, err := engineA2.Capabilities(ctx)
	if err != nil || capsA2.InstanceID == capsA.InstanceID || capsA2.DesktopID != genA2.desktop {
		t.Fatalf("replacement capabilities = %#v, %v", capsA2, err)
	}
	_, err = engineA2.LeaseStatus(ctx, leaseA.LeaseID)
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	_, err = engineA2.Outcome(ctx, "d06-type-1")
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	leaseA2, err := engineA2.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("replacement acquire lease: %v", err)
	}
	boundA2, _ := engineA2.WithLeaseBinding(leaseA2)
	oldGuard := api.Command{Action: api.ActionType, Value: "x"}
	oldGuard.SetExpectedFocus(focusTokenA)
	_, err = boundA2.ExecuteV2(ctx, oldGuard)
	assertAPIErrorStatus(t, err, http.StatusConflict)
	if _, err := boundA2.ReleaseLease(ctx, leaseA2.LeaseID); err != nil {
		t.Fatalf("replacement release lease: %v", err)
	}
	if code := replacement.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("replacement graceful exit = %d", code)
	}
	assertNoSecretsInText(t, "replacement log", replacement.logText(t), append(genA2.secretStrings(t), genA.secretStrings(t)...))
}

func filterDisplayEnv(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if strings.HasPrefix(value, "DISPLAY=") || strings.HasPrefix(value, "XAUTHORITY=") {
			continue
		}
		result = append(result, value)
	}
	return result
}

func TestD06LabSequentialTokenRotationAndRollback(t *testing.T) {
	requireDeployLab(t)
	bins := buildLabBinaries(t)
	display := startOwnedXvfb(t, reserveLabDisplay(t))
	lockDir := newLabLockDir(t)
	port := freeLabPort(t)
	gen1 := provisionLab(t, "local_token", "vdi-token-rotate", port, 15)
	server1 := startLabServer(t, bins, gen1, display, lockDir)
	server1.waitReady(t, 10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	engine1 := gen1.client(t, "engine")
	caps1, err := engine1.Capabilities(ctx)
	if err != nil {
		t.Fatalf("gen1 capabilities: %v", err)
	}
	lease1, err := engine1.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("gen1 acquire lease: %v", err)
	}
	bound1, _ := engine1.WithLeaseBinding(lease1)
	geometry1, err := bound1.Geometry(ctx)
	if err != nil {
		t.Fatalf("gen1 geometry: %v", err)
	}
	if _, err := bound1.ExecuteV2WithRequestID(ctx, api.NewMoveCommand(60, 60, geometry1.GeometryGeneration), "d06-rot-req-1"); err != nil {
		t.Fatalf("gen1 request: %v", err)
	}
	if _, err := bound1.ReleaseLease(ctx, lease1.LeaseID); err != nil {
		t.Fatalf("gen1 release: %v", err)
	}

	// Stage the next complete generation while the old process is still live.
	// Staging is offline only; starting it on the same display must be refused.
	gen2 := provisionLab(t, "local_token", "vdi-token-rotate", port, 15)
	if output, err := runHelperLaunch(bins, gen2, display, lockDir); err == nil || !strings.Contains(output, "already owned") {
		t.Fatalf("staged generation started over live server: err=%v output=%q", err, output)
	}
	if _, err := engine1.Capabilities(ctx); err != nil {
		t.Fatalf("live gen1 server failed after refused overlap launch: %v", err)
	}
	if code := server1.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("gen1 graceful exit = %d", code)
	}

	server2 := startLabServer(t, bins, gen2, display, lockDir)
	server2.waitReady(t, 10*time.Second)
	oldClient, err := client.New(client.Config{BaseURL: gen2.baseURL, BearerToken: gen1.roleToken(t, "engine"), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("old token client: %v", err)
	}
	_, err = oldClient.Capabilities(ctx)
	assertAPIErrorStatus(t, err, http.StatusUnauthorized)
	engine2 := gen2.client(t, "engine")
	caps2, err := engine2.Capabilities(ctx)
	if err != nil || caps2.InstanceID == caps1.InstanceID || caps2.DesktopID != gen2.desktop {
		t.Fatalf("gen2 capabilities = %#v, %v", caps2, err)
	}
	_, err = engine2.LeaseStatus(ctx, lease1.LeaseID)
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	_, err = engine2.Outcome(ctx, "d06-rot-req-1")
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	lease2, err := engine2.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("gen2 acquire lease: %v", err)
	}
	if code := server2.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("gen2 graceful exit = %d", code)
	}
	_ = lease2

	// Invalid replacement generation fails closed before listening.
	gen3 := provisionLab(t, "local_token", "vdi-token-rotate", port, 15)
	if err := os.Chmod(filepath.Join(gen3.runtimeDir, "credentials.json"), 0o644); err != nil {
		t.Fatalf("chmod invalid gen3 credentials: %v", err)
	}
	badServer := startLabServer(t, bins, gen3, display, lockDir)
	code, exited := badServer.waitExit(5 * time.Second)
	if !exited || code == 0 {
		t.Fatalf("invalid replacement did not fail closed: exited=%v code=%d log=%s", exited, code, badServer.logText(t))
	}
	if conn, dialErr := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 100*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatal("invalid replacement left management port listening")
	}

	// Roll back only to the known-safe nonrevoked gen2 generation.
	rollback := startLabServer(t, bins, gen2, display, lockDir)
	rollback.waitReady(t, 10*time.Second)
	engine2b := gen2.client(t, "engine")
	caps3, err := engine2b.Capabilities(ctx)
	if err != nil || caps3.InstanceID == caps2.InstanceID || caps3.DesktopID != gen2.desktop {
		t.Fatalf("rollback capabilities = %#v, %v", caps3, err)
	}
	oldClient2, _ := client.New(client.Config{BaseURL: gen2.baseURL, BearerToken: gen1.roleToken(t, "engine"), Timeout: 5 * time.Second})
	_, err = oldClient2.Capabilities(ctx)
	assertAPIErrorStatus(t, err, http.StatusUnauthorized)
	_, err = engine2b.LeaseStatus(ctx, lease2.LeaseID)
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	if code := rollback.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("rollback graceful exit = %d", code)
	}
	for name, text := range map[string]string{"gen1": server1.logText(t), "gen2": server2.logText(t), "bad-gen3": badServer.logText(t), "rollback": rollback.logText(t)} {
		assertNoSecretsInText(t, name+" log", text, append(append(gen1.secretStrings(t), gen2.secretStrings(t)...), gen3.secretStrings(t)...))
	}
}

func TestD06LabMTLSRotationTrustAndRollback(t *testing.T) {
	requireDeployLab(t)
	bins := buildLabBinaries(t)
	display := startOwnedXvfb(t, reserveLabDisplay(t))
	lockDir := newLabLockDir(t)
	port := freeLabPort(t)
	gen1 := provisionLab(t, "mtls", "vdi-mtls-rotate", port, 15)
	server1 := startLabServer(t, bins, gen1, display, lockDir)
	server1.waitReady(t, 10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	engine1 := gen1.client(t, "engine")
	caps1, err := engine1.Capabilities(ctx)
	if err != nil {
		t.Fatalf("mTLS gen1 capabilities: %v", err)
	}
	lease1, err := engine1.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("mTLS gen1 lease: %v", err)
	}
	bound1, _ := engine1.WithLeaseBinding(lease1)
	geometry1, err := bound1.Geometry(ctx)
	if err != nil {
		t.Fatalf("mTLS gen1 geometry: %v", err)
	}
	if _, err := bound1.ExecuteV2WithRequestID(ctx, api.NewMoveCommand(65, 65, geometry1.GeometryGeneration), "d06-mtls-req-1"); err != nil {
		t.Fatalf("mTLS gen1 request: %v", err)
	}
	if _, err := bound1.ReleaseLease(ctx, lease1.LeaseID); err != nil {
		t.Fatalf("mTLS gen1 release: %v", err)
	}

	gen2 := provisionLab(t, "mtls", "vdi-mtls-rotate", port, 15)
	if output, err := runHelperLaunch(bins, gen2, display, lockDir); err == nil || !strings.Contains(output, "already owned") {
		t.Fatalf("mTLS staged generation overlapped live server: err=%v output=%q", err, output)
	}
	if code := server1.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("mTLS gen1 graceful exit = %d", code)
	}
	server2 := startLabServer(t, bins, gen2, display, lockDir)
	server2.waitReady(t, 10*time.Second)

	tryClient := func(tlsConfig *tls.Config, bearer string) error {
		cl, err := client.New(client.Config{BaseURL: gen2.baseURL, TLSConfig: tlsConfig, BearerToken: bearer, Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("construct rotation client: %v", err)
		}
		defer cl.CloseIdleConnections()
		_, err = cl.Capabilities(ctx)
		return err
	}
	// Stale client trusts old CA and presents old cert: both server trust and
	// client trust changed.
	if err := tryClient(gen1.tlsConfig(t, "engine", true), ""); err == nil {
		t.Fatal("stale mTLS client succeeded against rotated server")
	}
	// New server CA with old client certificate must be rejected by server trust.
	oldCertWithNewCA, err := client.NewTLSConfig(filepath.Join(gen2.clientDir, "ca.crt"),
		filepath.Join(gen1.clientDir, "engine.crt"), filepath.Join(gen1.clientDir, "engine.key"))
	if err != nil {
		t.Fatalf("old cert/new CA config: %v", err)
	}
	if err := tryClient(oldCertWithNewCA, ""); err == nil {
		t.Fatal("old mTLS leaf certificate was accepted by rotated server")
	}
	// New client certificate with old CA must fail server identity verification.
	newCertOldCA, err := client.NewTLSConfig(filepath.Join(gen1.clientDir, "ca.crt"),
		filepath.Join(gen2.clientDir, "engine.crt"), filepath.Join(gen2.clientDir, "engine.key"))
	if err != nil {
		t.Fatalf("new cert/old CA config: %v", err)
	}
	if err := tryClient(newCertOldCA, ""); err == nil {
		t.Fatal("old CA trust unexpectedly verified rotated server")
	}
	// Missing client certificate fails at TLS even if a bearer header is sent.
	noCertConfig, err := client.NewTLSConfig(filepath.Join(gen2.clientDir, "ca.crt"), "", "")
	if err != nil {
		t.Fatalf("no-cert CA config: %v", err)
	}
	if err := tryClient(noCertConfig, strings.Repeat("a", 64)); err == nil {
		t.Fatal("mTLS server accepted bearer fallback without client certificate")
	}

	// Fresh gen2 client succeeds and sees only fresh process-local state.
	engine2 := gen2.client(t, "engine")
	caps2, err := engine2.Capabilities(ctx)
	if err != nil || caps2.InstanceID == caps1.InstanceID || caps2.DesktopID != gen2.desktop {
		t.Fatalf("mTLS gen2 capabilities = %#v, %v", caps2, err)
	}
	_, err = engine2.LeaseStatus(ctx, lease1.LeaseID)
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	_, err = engine2.Outcome(ctx, "d06-mtls-req-1")
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	if code := server2.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("mTLS gen2 graceful exit = %d", code)
	}

	// Invalid replacement with bad server key mode fails closed.
	gen3 := provisionLab(t, "mtls", "vdi-mtls-rotate", port, 15)
	if err := os.Chmod(filepath.Join(gen3.runtimeDir, "server.key"), 0o644); err != nil {
		t.Fatalf("chmod bad replacement key: %v", err)
	}
	badServer := startLabServer(t, bins, gen3, display, lockDir)
	code, exited := badServer.waitExit(5 * time.Second)
	if !exited || code == 0 {
		t.Fatalf("invalid mTLS replacement did not fail closed: exited=%v code=%d log=%s", exited, code, badServer.logText(t))
	}
	if conn, dialErr := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 100*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatal("invalid mTLS replacement left port listening")
	}
	rollback := startLabServer(t, bins, gen2, display, lockDir)
	rollback.waitReady(t, 10*time.Second)
	engine2b := gen2.client(t, "engine")
	caps3, err := engine2b.Capabilities(ctx)
	if err != nil || caps3.InstanceID == caps2.InstanceID {
		t.Fatalf("mTLS rollback capabilities = %#v, %v", caps3, err)
	}
	if err := tryClient(gen1.tlsConfig(t, "engine", true), ""); err == nil {
		t.Fatal("revoked gen1 material accepted after rollback")
	}
	if code := rollback.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("mTLS rollback graceful exit = %d", code)
	}
	for name, text := range map[string]string{"gen1": server1.logText(t), "gen2": server2.logText(t), "bad-gen3": badServer.logText(t), "rollback": rollback.logText(t)} {
		assertNoSecretsInText(t, name+" log", text, append(append(gen1.secretStrings(t), gen2.secretStrings(t)...), gen3.secretStrings(t)...))
	}
}

func TestD06LabDisplayLossFaultResetAndKilledProcess(t *testing.T) {
	requireDeployLab(t)
	bins := buildLabBinaries(t)
	display := startOwnedXvfb(t, reserveLabDisplay(t))
	lockDir := newLabLockDir(t)
	port := freeLabPort(t)
	gen := provisionLab(t, "local_token", "vdi-display-loss", port, 1)
	server := startLabServer(t, bins, gen, display, lockDir)
	server.waitReady(t, 10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	engine := gen.client(t, "engine")
	lease, err := engine.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("acquire lease before display loss: %v", err)
	}
	bound, _ := engine.WithLeaseBinding(lease)
	geometry, err := bound.Geometry(ctx)
	if err != nil {
		t.Fatalf("geometry before loss: %v", err)
	}
	if _, err := bound.ExecuteV2WithRequestID(ctx, api.NewMoveCommand(70, 70, geometry.GeometryGeneration), "d06-loss-req-1"); err != nil {
		t.Fatalf("request before loss: %v", err)
	}
	capsBefore, err := engine.Capabilities(ctx)
	if err != nil {
		t.Fatalf("capabilities before loss: %v", err)
	}

	display.killForDisplayLoss()
	// Allow the periodic maintenance probe to observe the owned display loss
	// before asking the readiness helper to classify the already-faulted state.
	// Poll the local owned log rather than the rate-limited metrics endpoint.
	faultDeadline := time.Now().Add(6 * time.Second)
	for {
		if strings.Contains(server.logText(t), `"to":"faulted"`) {
			break
		}
		if time.Now().After(faultDeadline) {
			t.Fatalf("display loss did not reach faulted state within deadline; log=%s", server.logText(t))
		}
		time.Sleep(50 * time.Millisecond)
	}
	result := deployment.WaitReady(gen.readinessOptions(7*time.Second, server.cmd.Process.Pid))
	if result.Status != "faulted" || result.ExitCode != deployment.ExitFaulted {
		t.Fatalf("display-loss readiness result = %s, log=%s", result.String(), server.logText(t))
	}
	_, metricsBody := scrapeLabMetrics(t, gen)
	if !strings.Contains(metricsBody, `rbee_executor_state{state="faulted"} 1`) ||
		!strings.Contains(metricsBody, `rbee_executor_faults_total{reason="maintenance_probe_failure"} 1`) {
		var relevant []string
		for _, line := range strings.Split(metricsBody, "\n") {
			if strings.Contains(line, "rbee_executor_state") || strings.Contains(line, "rbee_executor_faults_total") {
				relevant = append(relevant, line)
			}
		}
		t.Fatalf("fault metrics missing after display loss: relevant=%v len=%d body_start=%.200q log=%s", relevant, len(metricsBody), metricsBody, server.logText(t))
	}
	_, err = engine.AcquireLease(ctx)
	assertAPIErrorStatus(t, err, http.StatusServiceUnavailable)
	_, err = bound.ExecuteV2(ctx, api.Command{Action: api.ActionClick})
	if err == nil {
		t.Fatal("faulted executor accepted a command")
	}

	code := server.stopGraceful(t, 12*time.Second)
	if code == 0 {
		t.Fatalf("faulted cleanup unexpectedly exited 0")
	}
	logged := server.logText(t)
	faultTransitions := 0
	for _, line := range strings.Split(logged, "\n") {
		if strings.Contains(line, `"to":"faulted"`) {
			faultTransitions++
		}
	}
	if faultTransitions != 1 {
		t.Fatalf("fault transition log count = %d, want 1", faultTransitions)
	}
	assertNoSecretsInText(t, "display-loss log", logged, gen.secretStrings(t))

	// Operator/VDI-owner reset: create a fresh display authority/socket, then
	// start one fresh RBee process; old process-local state is absent.
	resetDisplay := startOwnedXvfb(t, reserveLabDisplay(t))
	resetServer := startLabServer(t, bins, gen, resetDisplay, lockDir)
	resetServer.waitReady(t, 10*time.Second)
	engineReset := gen.client(t, "engine")
	capsReset, err := engineReset.Capabilities(ctx)
	if err != nil || capsReset.InstanceID == capsBefore.InstanceID {
		t.Fatalf("reset capabilities = %#v, %v", capsReset, err)
	}
	_, err = engineReset.LeaseStatus(ctx, lease.LeaseID)
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	_, err = engineReset.Outcome(ctx, "d06-loss-req-1")
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	if code := resetServer.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("reset server graceful exit = %d", code)
	}

	// Killed process scenario: no automatic restart, lock release is not
	// treated as healthy-display evidence; reset display again before start.
	killDisplay := startOwnedXvfb(t, reserveLabDisplay(t))
	killServer := startLabServer(t, bins, gen, killDisplay, lockDir)
	killServer.waitReady(t, 10*time.Second)
	engineKill := gen.client(t, "engine")
	leaseKill, err := engineKill.AcquireLease(ctx)
	if err != nil {
		t.Fatalf("killed scenario lease: %v", err)
	}
	if err := killServer.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill owned RBee: %v", err)
	}
	codeKilled, exited := killServer.waitExit(5 * time.Second)
	if !exited || codeKilled == 0 {
		t.Fatalf("SIGKILL exit status = %v/%d, want signal failure", exited, codeKilled)
	}
	if conn, dialErr := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 100*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatal("killed RBee left a listener or automatic restart active")
	}
	killDisplay.killForDisplayLoss()
	freshDisplay := startOwnedXvfb(t, reserveLabDisplay(t))
	freshServer := startLabServer(t, bins, gen, freshDisplay, lockDir)
	freshServer.waitReady(t, 10*time.Second)
	engineFresh := gen.client(t, "engine")
	capsFresh, err := engineFresh.Capabilities(ctx)
	if err != nil || capsFresh.InstanceID == capsReset.InstanceID {
		t.Fatalf("fresh capabilities after kill = %#v, %v", capsFresh, err)
	}
	_, err = engineFresh.LeaseStatus(ctx, leaseKill.LeaseID)
	assertAPIErrorStatus(t, err, http.StatusNotFound)
	if code := freshServer.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("fresh server graceful exit = %d", code)
	}
}

func TestD06LabRepeatedCyclesResourceAndSecretCleanup(t *testing.T) {
	requireDeployLab(t)
	bins := buildLabBinaries(t)
	display := startOwnedXvfb(t, reserveLabDisplay(t))
	lockDir := newLabLockDir(t)
	port := freeLabPort(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	runtime.GC()
	fdBefore := labOpenFDs(t)
	goroutinesBefore := runtime.NumGoroutine()
	var previousToken string
	const cycles = 6
	for i := 0; i < cycles; i++ {
		gen := provisionLab(t, "local_token", "vdi-cycles", port, 15)
		server := startLabServer(t, bins, gen, display, lockDir)
		server.waitReady(t, 10*time.Second)
		if previousToken != "" {
			oldClient, err := client.New(client.Config{BaseURL: gen.baseURL, BearerToken: previousToken, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("cycle %d old client: %v", i, err)
			}
			_, err = oldClient.Capabilities(ctx)
			assertAPIErrorStatus(t, err, http.StatusUnauthorized)
			oldClient.CloseIdleConnections()
		}
		engine := gen.client(t, "engine")
		caps, err := engine.Capabilities(ctx)
		if err != nil || caps.DesktopID != gen.desktop || caps.InstanceID == "" {
			t.Fatalf("cycle %d capabilities = %#v, %v", i, caps, err)
		}
		lease, err := engine.AcquireLease(ctx)
		if err != nil {
			t.Fatalf("cycle %d lease: %v", i, err)
		}
		bound, _ := engine.WithLeaseBinding(lease)
		geometry, err := bound.Geometry(ctx)
		if err != nil {
			t.Fatalf("cycle %d geometry: %v", i, err)
		}
		if _, err := bound.ExecuteV2WithRequestID(ctx, api.NewMoveCommand(80, 80, geometry.GeometryGeneration), fmt.Sprintf("d06-cycle-%d", i)); err != nil {
			t.Fatalf("cycle %d request: %v", i, err)
		}
		if _, err := bound.ReleaseLease(ctx, lease.LeaseID); err != nil {
			t.Fatalf("cycle %d release: %v", i, err)
		}
		engine.CloseIdleConnections()
		if code := server.stopGraceful(t, 12*time.Second); code != 0 {
			t.Fatalf("cycle %d graceful exit = %d", i, code)
		}
		assertNoSecretsInText(t, fmt.Sprintf("cycle %d log", i), server.logText(t), gen.secretStrings(t))
		previousToken = gen.roleToken(t, "engine")
		if err := os.RemoveAll(gen.root); err != nil {
			t.Fatalf("cycle %d remove owned generation: %v", i, err)
		}
		if _, err := os.Stat(gen.root); !os.IsNotExist(err) {
			t.Fatalf("cycle %d generation temp path still exists", i)
		}
	}
	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	fdAfter := labOpenFDs(t)
	goroutinesAfter := runtime.NumGoroutine()
	t.Logf("deploy_lab_cycles=%d fds_before=%d fds_after=%d fd_types_before=%v fd_types_after=%v goroutines_before=%d goroutines_after=%d",
		cycles, len(fdBefore), len(fdAfter), labFDTypeCounts(fdBefore), labFDTypeCounts(fdAfter),
		goroutinesBefore, goroutinesAfter)
	if len(fdAfter) > len(fdBefore)+4 {
		t.Fatalf("open descriptors grew across %d cycles: %d -> %d", cycles, len(fdBefore), len(fdAfter))
	}
	if goroutinesAfter > goroutinesBefore+8 {
		t.Fatalf("goroutines grew across %d cycles: %d -> %d", cycles, goroutinesBefore, goroutinesAfter)
	}
}

func TestD06LabIdleProbeLeavesNativeStateUnchanged(t *testing.T) {
	requireDeployLab(t)
	bins := buildLabBinaries(t)
	display := startOwnedXvfb(t, reserveLabDisplay(t))
	lockDir := newLabLockDir(t)
	port := freeLabPort(t)
	gen := provisionLab(t, "local_token", "vdi-idle-probe", port, 1)
	receiver, window := openKeyReceiver(t, display)
	source := connEventSource{conn: receiver}
	setup := xproto.Setup(receiver)
	if setup == nil {
		t.Fatal("X receiver has no setup")
	}
	root := setup.DefaultScreen(receiver).Root
	queryPointer := func() (int16, int16) {
		t.Helper()
		reply, err := xproto.QueryPointer(receiver, root).Reply()
		if err != nil {
			t.Fatalf("query pointer: %v", err)
		}
		return reply.RootX, reply.RootY
	}
	queryFocus := func() xproto.Window {
		t.Helper()
		reply, err := xproto.GetInputFocus(receiver).Reply()
		if err != nil {
			t.Fatalf("query focus: %v", err)
		}
		return reply.Focus
	}
	pointerBeforeX, pointerBeforeY := queryPointer()
	focusBefore := queryFocus()
	if focusBefore != window {
		t.Fatalf("receiver focus = %#v, want %#v", focusBefore, window)
	}
	requireDrain(t, source, 30*time.Millisecond, time.Second)

	server := startLabServer(t, bins, gen, display, lockDir)
	server.waitReady(t, 10*time.Second)

	// probe_seconds=1 must complete at least one live periodic idle probe
	// before checking pointer, focus, geometry and event-stream stability.
	deadline := time.Now().Add(8 * time.Second)
	var metricsBody string
	for {
		status, body := scrapeLabMetrics(t, gen)
		if status == http.StatusOK {
			metricsBody = body
			if strings.Contains(body, `rbee_desktop_observation_known{source="periodic"} 1`) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("periodic idle probe did not become known; status=%d log=%s", status, server.logText(t))
		}
		time.Sleep(600 * time.Millisecond)
	}
	successObserved := false
	for _, line := range strings.Split(metricsBody, "\n") {
		if strings.HasPrefix(line, `rbee_desktop_probe_outcomes_total{source="periodic",result="success"}`) &&
			!strings.HasSuffix(line, " 0") {
			successObserved = true
		}
	}
	if !successObserved {
		t.Fatalf("periodic idle probe success outcome missing: %s", metricsBody)
	}
	pointerAfterX, pointerAfterY := queryPointer()
	if pointerAfterX != pointerBeforeX || pointerAfterY != pointerBeforeY {
		t.Fatalf("idle probe moved pointer from (%d,%d) to (%d,%d)", pointerBeforeX, pointerBeforeY, pointerAfterX, pointerAfterY)
	}
	if focusAfter := queryFocus(); focusAfter != focusBefore {
		t.Fatalf("idle probe changed focus from %#v to %#v", focusBefore, focusAfter)
	}
	if err := expectNoButtonEvents(source, 150*time.Millisecond); err != nil {
		t.Fatalf("idle probe emitted button events: %v", err)
	}
	expectNoKeyPresses(t, receiver, 150*time.Millisecond)

	if code := server.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("idle-probe server graceful exit = %d", code)
	}
	assertNoSecretsInText(t, "idle-probe log", server.logText(t), gen.secretStrings(t))
}

func labOpenFDs(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err == nil {
			paths = append(paths, target)
		}
	}
	return paths
}

func labFDTypeCounts(paths []string) map[string]int {
	counts := map[string]int{}
	for _, target := range paths {
		switch {
		case strings.HasPrefix(target, "socket:"):
			counts["socket"]++
		case strings.HasPrefix(target, "pipe:"):
			counts["pipe"]++
		case strings.HasPrefix(target, "anon_inode:"):
			counts["anon_inode"]++
		case strings.HasPrefix(target, "/"):
			counts["file"]++
		default:
			counts["other"]++
		}
	}
	return counts
}

func TestD06LabPermissionAndNetworkIsolation(t *testing.T) {
	requireDeployLab(t)
	bins := buildLabBinaries(t)
	display := startOwnedXvfb(t, reserveLabDisplay(t))
	lockDir := newLabLockDir(t)
	port := freeLabPort(t)
	gen := provisionLab(t, "local_token", "vdi-isolation", port, 15)
	server := startLabServer(t, bins, gen, display, lockDir)
	server.waitReady(t, 10*time.Second)

	t.Run("untrusted uid denied credential files", func(t *testing.T) {
		if _, err := exec.LookPath("docker"); err != nil {
			t.Skip("BLOCKED: docker not installed for unprivileged file permission check")
		}
		if err := exec.Command("docker", "image", "inspect", "alpine@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc").Run(); err != nil {
			t.Skip("BLOCKED: pinned alpine test image not present locally")
		}
		cmd := exec.Command("docker", "run", "--rm", "--network", "none", "--user", "65534:65534",
			"-v", gen.clientDir+":/mnt:ro",
			"--entrypoint", "/bin/sh",
			"alpine@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc",
			"-c", `if [ -r /mnt/engine.token ]; then echo READABLE; exit 0; else echo DENIED; exit 1; fi`)
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), "DENIED") || strings.Contains(string(output), "READABLE") {
			t.Fatalf("untrusted UID permission check = %v output=%q", err, output)
		}
	})

	t.Run("separate network namespace cannot reach management loopback", func(t *testing.T) {
		if _, err := exec.LookPath("unshare"); err != nil {
			t.Skip("BLOCKED: unshare not installed for isolated namespace reachability check")
		}
		if _, err := exec.LookPath("curl"); err != nil {
			t.Skip("BLOCKED: curl not installed for isolated namespace reachability check")
		}
		if err := exec.Command("unshare", "-Urn", "true").Run(); err != nil {
			t.Skipf("BLOCKED: user/network namespace unavailable: %v", err)
		}
		hostCode := exec.Command("curl", "-fsS", "--connect-timeout", "1", "--max-time", "2", "http://127.0.0.1:"+strconv.Itoa(port)+"/readyz")
		if err := hostCode.Run(); err != nil {
			t.Fatalf("host loopback readiness unexpectedly unreachable: %v", err)
		}
		script := fmt.Sprintf("ip link set lo up 2>/dev/null || true; curl -fsS --connect-timeout 1 --max-time 2 http://127.0.0.1:%d/readyz >/dev/null 2>&1", port)
		err := exec.Command("unshare", "-Urn", "sh", "-c", script).Run()
		if err == nil {
			t.Fatal("isolated network namespace unexpectedly reached host-namespace RBee loopback")
		}
	})

	if code := server.stopGraceful(t, 12*time.Second); code != 0 {
		t.Fatalf("isolation server graceful exit = %d", code)
	}
}
