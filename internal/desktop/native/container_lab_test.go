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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const containerLabDockerfile = `FROM %s
USER root
RUN apk add --no-cache \
      xauth=1.1.5-r0 \
      xorg-server-common=21.1.26-r0 \
      xvfb=21.1.26-r0 \
      xkeyboard-config=2.47-r0
COPY container-lab-driver /opt/rbee-lab/container-lab-driver
RUN chmod 0755 /opt/rbee-lab/container-lab-driver && chown root:root /opt/rbee-lab/container-lab-driver
USER 10001:10001
ENTRYPOINT ["/opt/rbee-lab/container-lab-driver"]
`

type containerLabReport struct {
	OK          bool              `json:"ok"`
	Error       string            `json:"error"`
	Checks      []string          `json:"checks"`
	EventCounts map[string]int    `json:"event_counts"`
	Extra       map[string]string `json:"extra"`
}

func dockerCommand(t *testing.T, args ...string) (string, int, error) {
	t.Helper()
	cmd := exec.Command("docker", args...)
	output, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			return string(output), -1, err
		}
	}
	return string(output), code, nil
}

func mustDockerOutput(t *testing.T, args ...string) string {
	t.Helper()
	output, code, err := dockerCommand(t, args...)
	if err != nil || code != 0 {
		t.Fatalf("docker %v failed: code=%d err=%v\n%s", args, code, err, output)
	}
	return strings.TrimSpace(output)
}

func TestD07ContainerNativeX11Smoke(t *testing.T) {
	if os.Getenv("RBEE_CONTAINER_NATIVE_X11_TEST") != "1" {
		t.Skip("set RBEE_CONTAINER_NATIVE_X11_TEST=1 with a verified runtime image for the container-native Xvfb event smoke")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("BLOCKED: docker is required for container-native Xvfb smoke: %v", err)
	}
	runtimeImage := strings.TrimSpace(os.Getenv("RBEE_D07_CONTAINER_RUNTIME_IMAGE"))
	if runtimeImage == "" {
		t.Fatal("RBEE_D07_CONTAINER_RUNTIME_IMAGE must name the exact verified runtime image tag or ID")
	}
	runtimeID := mustDockerOutput(t, "image", "inspect", "--format", "{{.Id}}", runtimeImage)
	if !strings.HasPrefix(runtimeID, "sha256:") {
		t.Fatalf("runtime image ID = %q", runtimeID)
	}

	evidenceDir := os.Getenv("RBEE_CONTAINER_LAB_EVIDENCE_DIR")
	if evidenceDir != "" {
		if err := os.MkdirAll(evidenceDir, 0o700); err != nil {
			t.Fatalf("create evidence dir: %v", err)
		}
	}

	repo := labRepoRoot(t)
	contextDir := t.TempDir()
	driverPath := filepath.Join(contextDir, "container-lab-driver")
	build := exec.Command("go", "build", "-trimpath", "-o", driverPath, "./internal/desktop/native/testdata/container_lab/driver")
	build.Dir = repo
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local", "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build static container lab driver: %v\n%s", err, output)
	}
	driverBytes, err := os.ReadFile(driverPath)
	if err != nil {
		t.Fatalf("read lab driver: %v", err)
	}
	driverSum := sha256.Sum256(driverBytes)

	dockerfilePath := filepath.Join(contextDir, "Dockerfile.lab")
	if err := os.WriteFile(dockerfilePath, []byte(fmt.Sprintf(containerLabDockerfile, runtimeImage)), 0o600); err != nil {
		t.Fatalf("write lab Dockerfile: %v", err)
	}
	suffix := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	derivedTag := "rbee-d07-lab-x11-" + suffix
	t.Cleanup(func() {
		_, _, _ = dockerCommand(t, "rmi", "-f", derivedTag)
	})
	buildOut, buildCode, buildErr := dockerCommand(t, "build", "--pull=false", "--platform", "linux/amd64",
		"-t", derivedTag, "-f", dockerfilePath, contextDir)
	if buildErr != nil || buildCode != 0 {
		t.Fatalf("build derived lab fixture image failed: code=%d err=%v\n%s", buildCode, buildErr, buildOut)
	}
	derivedID := mustDockerOutput(t, "image", "inspect", "--format", "{{.Id}}", derivedTag)

	hashCommand := func(image string) string {
		return mustDockerOutput(t, "run", "--rm", "--network", "none", "--entrypoint", "/bin/sh", image,
			"-c", "sha256sum /opt/rbee/bin/rbee /opt/rbee/bin/rbee-deploy | LC_ALL=C sort")
	}
	runtimeHashes := hashCommand(runtimeImage)
	derivedHashes := hashCommand(derivedTag)
	if runtimeHashes != derivedHashes {
		t.Fatalf("derived lab image altered runtime binary hashes:\nruntime:\n%s\nderived:\n%s", runtimeHashes, derivedHashes)
	}
	packages := mustDockerOutput(t, "run", "--rm", "--network", "none", "--entrypoint", "/bin/sh", derivedTag,
		"-c", "apk info -v | LC_ALL=C sort")
	if !strings.Contains(packages, "xvfb-21.1.26-r0") || !strings.Contains(packages, "xauth-1.1.5-r0") {
		t.Fatalf("derived lab image package inventory missing pinned fixture packages:\n%s", packages)
	}

	positiveName := "rbee-d07-lab-x11-" + suffix
	t.Cleanup(func() {
		_, _, _ = dockerCommand(t, "rm", "-f", positiveName)
	})
	positiveArgs := []string{
		"run", "--name", positiveName,
		"--network", "none", "--read-only", "--user", "10001:10001",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
		"--pids-limit", "128", "--memory", "512m", "--ulimit", "core=0:0",
		"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,mode=1777",
		"--tmpfs", "/run/rbee-lab:rw,noexec,nosuid,nodev,mode=1777",
		derivedTag,
	}
	positiveOut, positiveCode, positiveErr := dockerCommand(t, positiveArgs...)
	if positiveErr != nil || positiveCode != 0 {
		t.Fatalf("container-native Xvfb smoke failed: code=%d err=%v\n%s", positiveCode, positiveErr, positiveOut)
	}
	var reportJSON string
	for _, line := range strings.Split(positiveOut, "\n") {
		if strings.HasPrefix(line, "RBEE_D07_CONTAINER_LAB_REPORT=") {
			reportJSON = strings.TrimPrefix(line, "RBEE_D07_CONTAINER_LAB_REPORT=")
		}
	}
	if reportJSON == "" {
		t.Fatalf("container lab report missing:\n%s", positiveOut)
	}
	var report containerLabReport
	if err := json.Unmarshal([]byte(reportJSON), &report); err != nil {
		t.Fatalf("decode container lab report: %v\n%s", err, reportJSON)
	}
	if !report.OK || report.Error != "" {
		t.Fatalf("container lab report failed: %+v", report)
	}
	requiredChecks := []string{
		"ephemeral_private_material",
		"owned_xvfb_nolisten_tcp_private_socket",
		"owned_x11_receiver_windows_ready",
		"authenticated_sdk_ready_health_readyz_metrics",
		"sdk_capabilities",
		"unauthorised_reads_zero_events_and_redacted",
		"lease_acquire_and_bind",
		"live_geometry",
		"focus_known_bounds_and_token",
		"unauthorised_command_denied_zero_events",
		"native_move_pointer_position",
		"native_click_exact_pair",
		"native_guarded_ascii_text_exact",
		"native_keytap_exact_pair",
		"native_scroll_both_axes_exact_pairs_pointer_focus_stable",
		"same_request_id_replay_authoritative_no_duplicate",
		"stale_focus_guard_denied_zero_events",
		"foreign_lease_denied_zero_events",
		"release_then_denial_zero_events",
		"sandbox_uid_caps_network_readonly_tmpfs",
		"graceful_sigterm_exit_zero_and_listener_closed",
		"owned_xvfb_terminated_and_socket_cleaned",
		"rbee_log_redaction",
	}
	checkSet := map[string]bool{}
	for _, check := range report.Checks {
		checkSet[check] = true
	}
	for _, required := range requiredChecks {
		if !checkSet[required] {
			t.Fatalf("container lab report missing check %q: %+v", required, report.Checks)
		}
	}
	if report.EventCounts["window_b"] != 0 || report.EventCounts["window_a"] <= 0 {
		t.Fatalf("container lab event counts = %+v", report.EventCounts)
	}

	// Negative material/display startup using the exact runtime image: only
	// the expected helper exit 1 and exact diagnostic count as a refusal; any
	// Docker engine error, other exit code or other output fails.
	negativeName := "rbee-d07-neg-" + suffix
	t.Cleanup(func() {
		_, _, _ = dockerCommand(t, "rm", "-f", negativeName)
	})
	negativeArgs := []string{
		"run", "--name", negativeName,
		"--network", "none", "--read-only", "--user", "10001:10001",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
		"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,mode=1777",
		"--tmpfs", "/run/rbee/locks:rw,noexec,nosuid,nodev,mode=1777",
		runtimeImage,
		"launch", "-binary", "/opt/rbee/bin/rbee", "-config", "/etc/rbee/config.json", "-lock-dir", "/run/rbee/locks",
	}
	negativeOut, negativeCode, negativeErr := dockerCommand(t, negativeArgs...)
	const expectedNegative = "launch failed: DISPLAY environment variable is required\n"
	if negativeErr != nil || negativeCode != 1 || negativeOut != expectedNegative {
		t.Fatalf("container negative startup classification failed: code=%d err=%v output=%q", negativeCode, negativeErr, negativeOut)
	}

	if evidenceDir != "" {
		derivedInventory := fmt.Sprintf("runtime_image=%s\nruntime_image_id=%s\nderived_image=%s\nderived_image_id=%s\nlab_driver_sha256=%s\nruntime_binary_hashes:\n%s\nderived_binary_hashes:\n%s\n",
			runtimeImage, runtimeID, derivedTag, derivedID, hex.EncodeToString(driverSum[:]), runtimeHashes, derivedHashes)
		if err := os.WriteFile(filepath.Join(evidenceDir, "derived-image-manifest.txt"), []byte(derivedInventory), 0o600); err != nil {
			t.Fatalf("write derived manifest: %v", err)
		}
		if err := os.WriteFile(filepath.Join(evidenceDir, "derived-packages.txt"), []byte(packages+"\n"), 0o600); err != nil {
			t.Fatalf("write derived packages: %v", err)
		}
		if err := os.WriteFile(filepath.Join(evidenceDir, "run-container-native.log"), []byte(positiveOut), 0o600); err != nil {
			t.Fatalf("write positive log: %v", err)
		}
		if err := os.WriteFile(filepath.Join(evidenceDir, "run-negative-startup.log"), []byte(fmt.Sprintf("exit=%d output=%q\n", negativeCode, negativeOut)), 0o600); err != nil {
			t.Fatalf("write negative log: %v", err)
		}
		buildLog := fmt.Sprintf("derived_build_exit=%d\n%s", buildCode, buildOut)
		if err := os.WriteFile(filepath.Join(evidenceDir, "derived-build.log"), []byte(buildLog), 0o600); err != nil {
			t.Fatalf("write derived build log: %v", err)
		}
	}
	t.Logf("container-native Xvfb smoke PASS derived_id=%s runtime_id=%s checks=%d window_a_events=%d",
		derivedID, runtimeID, len(report.Checks), report.EventCounts["window_a"])
}
