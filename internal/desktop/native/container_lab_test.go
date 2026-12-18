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
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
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

var (
	labImageIDPattern     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	labContainerIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	labTagPattern         = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	labRuntimeRefPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/@:-]*$`)
)

const packageClosureQuery = `for p in $(apk info); do printf '%s\t' "$p"; apk info -e -v "$p" | head -n 1; done | LC_ALL=C sort`

type containerLabReport struct {
	OK          bool              `json:"ok"`
	Error       string            `json:"error"`
	Checks      []string          `json:"checks"`
	EventCounts map[string]int    `json:"event_counts"`
	Extra       map[string]string `json:"extra"`
}

type containerLabDocker interface {
	Run(args ...string) (stdout, stderr string, code int, err error)
}

type execContainerLabDocker struct{}

func (execContainerLabDocker) Run(args ...string) (string, string, int, error) {
	cmd := exec.Command("docker", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return stdout.String(), stderr.String(), exitErr.ExitCode(), nil
		}
		return stdout.String(), stderr.String(), -1, err
	}
	return stdout.String(), stderr.String(), 0, nil
}

func validateLabImageID(raw, label string) (string, error) {
	id := strings.TrimSpace(raw)
	if !labImageIDPattern.MatchString(id) {
		return "", fmt.Errorf("%s returned non-canonical immutable image ID %q", label, boundedLabText(raw, 96))
	}
	return id, nil
}

func boundedLabText(value string, max int) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\n", " | "))
	if len(value) > max {
		return value[:max] + "..."
	}
	return value
}

func runLabDockerMust(runner containerLabDocker, label string, args ...string) (string, error) {
	stdout, stderr, code, err := runner.Run(args...)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if code != 0 {
		return "", fmt.Errorf("%s failed with exit %d: stderr=%q stdout=%q", label, code, boundedLabText(stderr, 400), boundedLabText(stdout, 200))
	}
	return strings.TrimSpace(stdout), nil
}

func requireLabTagAbsent(runner containerLabDocker, tag, label string) error {
	stdout, stderr, code, err := runner.Run("image", "inspect", "--format", "{{.Id}}", tag)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if code == 0 {
		return fmt.Errorf("%s tag unexpectedly exists: %s (id=%s)", label, tag, boundedLabText(stdout, 96))
	}
	if code == 1 && strings.Contains(stderr, "Error response from daemon: No such image:") {
		return nil
	}
	return fmt.Errorf("unable to determine whether %s tag %s exists (exit=%d): %s", label, tag, code, boundedLabText(stderr, 300))
}

type labOwnedResources struct {
	invocation      string
	runtimeID       string
	baseAlias       string
	derivedTag      string
	derivedID       string
	aliasCreated    bool
	derivedAttempt  bool
	containerByName map[string]string
}

func (o *labOwnedResources) runContainer(runner containerLabDocker, workDir, name string, extraArgs []string) (stdout, stderr string, code int, err error) {
	cidFile := filepath.Join(workDir, "cid-"+name)
	args := []string{"run", "--cidfile", cidFile, "--name", name}
	args = append(args, extraArgs...)
	stdout, stderr, code, err = runner.Run(args...)
	if data, readErr := os.ReadFile(cidFile); readErr == nil {
		id := strings.TrimSpace(string(data))
		if !labContainerIDPattern.MatchString(id) {
			return stdout, stderr, code, fmt.Errorf("container creation for %s returned malformed container ID %q", name, boundedLabText(id, 96))
		}
		if o.containerByName == nil {
			o.containerByName = map[string]string{}
		}
		o.containerByName[name] = id
	}
	return stdout, stderr, code, err
}

func (o *labOwnedResources) cleanupOwned(runner containerLabDocker) error {
	var problems []string
	names := make([]string, 0, len(o.containerByName))
	for name := range o.containerByName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		id := o.containerByName[name]
		stdout, _, code, err := runner.Run("container", "inspect", "--format", "{{.Id}}", id)
		if err != nil {
			problems = append(problems, fmt.Sprintf("inspect owned container %s: %v", name, err))
			continue
		}
		if code != 0 {
			continue
		}
		if strings.TrimSpace(stdout) != id {
			problems = append(problems, fmt.Sprintf("owned container %s ID mismatch", name))
			continue
		}
		_, stderr, rmCode, rmErr := runner.Run("rm", "-f", id)
		if rmErr != nil || rmCode != 0 {
			problems = append(problems, fmt.Sprintf("remove owned container %s (%s): code=%d %v %s", name, id, rmCode, rmErr, boundedLabText(stderr, 200)))
		}
	}
	if o.derivedTag != "" {
		stdout, _, code, err := runner.Run("image", "inspect", "--format", "{{.Id}}", o.derivedTag)
		if err != nil {
			problems = append(problems, fmt.Sprintf("inspect derived tag: %v", err))
		} else if code == 0 {
			tagTarget := strings.TrimSpace(stdout)
			ownedTagTarget := o.derivedID != "" && tagTarget == o.derivedID
			if !ownedTagTarget && labImageIDPattern.MatchString(tagTarget) {
				labelOut, _, labelCode, labelErr := runner.Run("image", "inspect", "--format", `{{index .Config.Labels "rbee.lab.invocation"}}`, tagTarget)
				if labelErr == nil && labelCode == 0 && strings.TrimSpace(labelOut) == o.invocation {
					ownedTagTarget = true
					if o.derivedID == "" {
						o.derivedID = tagTarget
					}
				}
			}
			if ownedTagTarget {
				_, stderr, rmCode, rmErr := runner.Run("rmi", o.derivedTag)
				if rmErr != nil || rmCode != 0 {
					problems = append(problems, fmt.Sprintf("remove owned derived tag: code=%d %v %s", rmCode, rmErr, boundedLabText(stderr, 200)))
				}
			}
		}
	}
	if o.derivedID != "" {
		stdout, _, code, err := runner.Run("image", "inspect", "--format", `{{index .Config.Labels "rbee.lab.invocation"}}`, o.derivedID)
		if err == nil && code == 0 && strings.TrimSpace(stdout) == o.invocation {
			tagsout, _, tagsCode, tagsErr := runner.Run("image", "inspect", "--format", "{{json .RepoTags}}", o.derivedID)
			if tagsErr == nil && tagsCode == 0 {
				var tags []string
				if json.Unmarshal([]byte(strings.TrimSpace(tagsout)), &tags) == nil && len(tags) == 0 {
					_, stderr, rmCode, rmErr := runner.Run("rmi", o.derivedID)
					if rmErr != nil || rmCode != 0 {
						// A vanished image is acceptable; an existing image that
						// could not be removed is reported.
						_, _, checkCode, _ := runner.Run("image", "inspect", "--format", "{{.Id}}", o.derivedID)
						if checkCode == 0 {
							problems = append(problems, fmt.Sprintf("remove owned derived image: code=%d %v %s", rmCode, rmErr, boundedLabText(stderr, 200)))
						}
					}
				}
			}
		}
	}
	if o.aliasCreated && o.baseAlias != "" {
		stdout, _, code, err := runner.Run("image", "inspect", "--format", "{{.Id}}", o.baseAlias)
		if err == nil && code == 0 && strings.TrimSpace(stdout) == o.runtimeID {
			tagsout, _, tagsCode, tagsErr := runner.Run("image", "inspect", "--format", "{{json .RepoTags}}", o.runtimeID)
			if tagsErr == nil && tagsCode == 0 {
				var tags []string
				if json.Unmarshal([]byte(strings.TrimSpace(tagsout)), &tags) == nil {
					other := false
					for _, tag := range tags {
						if tag != "" && tag != o.baseAlias {
							other = true
							break
						}
					}
					if other {
						_, stderr, rmCode, rmErr := runner.Run("rmi", o.baseAlias)
						if rmErr != nil || rmCode != 0 {
							problems = append(problems, fmt.Sprintf("remove owned base alias: code=%d %v %s", rmCode, rmErr, boundedLabText(stderr, 200)))
						}
					}
				}
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

func parseLabPackageClosure(output string) (map[string]string, error) {
	packages := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		name, version, ok := strings.Cut(line, "\t")
		if !ok || name == "" || version == "" || !strings.HasPrefix(version, name+"-") {
			return nil, fmt.Errorf("malformed package closure line %q", boundedLabText(line, 160))
		}
		if _, exists := packages[name]; exists {
			return nil, fmt.Errorf("duplicate package closure entry %q", name)
		}
		packages[name] = version
	}
	if len(packages) == 0 {
		return nil, fmt.Errorf("empty package closure")
	}
	return packages, nil
}

func compareLabPackageClosure(runtimePackages, derivedPackages map[string]string, requiredPins map[string]string) ([]string, error) {
	for name, want := range runtimePackages {
		got, ok := derivedPackages[name]
		if !ok {
			return nil, fmt.Errorf("derived fixture removed runtime package %s (%s)", name, want)
		}
		if got != want {
			return nil, fmt.Errorf("derived fixture changed runtime package %s: %s -> %s", name, want, got)
		}
	}
	for name, want := range requiredPins {
		got, ok := derivedPackages[name]
		if !ok {
			return nil, fmt.Errorf("derived fixture missing required package %s", name)
		}
		if got != want {
			return nil, fmt.Errorf("derived fixture package %s = %s, want %s", name, got, want)
		}
	}
	var additions []string
	for name := range derivedPackages {
		if _, ok := runtimePackages[name]; !ok {
			additions = append(additions, name)
		}
	}
	sort.Strings(additions)
	return additions, nil
}

func parseLabBinaryHashes(output string) (map[string]string, error) {
	hashes := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != 64 {
			return nil, fmt.Errorf("malformed binary hash line %q", boundedLabText(line, 160))
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return nil, fmt.Errorf("malformed binary hash digest")
		}
		if fields[1] != "/opt/rbee/bin/rbee" && fields[1] != "/opt/rbee/bin/rbee-deploy" {
			return nil, fmt.Errorf("unexpected binary hash path %q", fields[1])
		}
		hashes[fields[1]] = fields[0]
	}
	if len(hashes) != 2 {
		return nil, fmt.Errorf("binary hash inventory incomplete: %d entries", len(hashes))
	}
	return hashes, nil
}

func labInvocationID() (string, error) {
	var random [6]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%s", os.Getpid(), hex.EncodeToString(random[:])), nil
}

func runContainerLabQualification(repoRoot, runtimeRef, evidenceDir string, runner containerLabDocker) error {
	runtimeRef = strings.TrimSpace(runtimeRef)
	if runtimeRef == "" {
		return fmt.Errorf("RBEE_D07_CONTAINER_RUNTIME_IMAGE must name the exact verified runtime image tag or ID")
	}
	if !labRuntimeRefPattern.MatchString(runtimeRef) {
		return fmt.Errorf("runtime image reference contains unsupported characters")
	}
	runtimeRaw, err := runLabDockerMust(runner, "resolve runtime image", "image", "inspect", "--format", "{{.Id}}", runtimeRef)
	if err != nil {
		return err
	}
	runtimeID, err := validateLabImageID(runtimeRaw, "runtime image lookup")
	if err != nil {
		return err
	}
	resolvedRaw, err := runLabDockerMust(runner, "verify runtime immutable ID", "image", "inspect", "--format", "{{.Id}}", runtimeID)
	if err != nil {
		return err
	}
	if resolvedRaw != runtimeID {
		return fmt.Errorf("runtime image immutable ID lookup mismatch")
	}
	repoTagsRaw, err := runLabDockerMust(runner, "inspect runtime image tags", "image", "inspect", "--format", "{{json .RepoTags}}", runtimeID)
	if err != nil {
		return err
	}
	var runtimeTags []string
	if err := json.Unmarshal([]byte(repoTagsRaw), &runtimeTags); err != nil {
		return fmt.Errorf("decode runtime RepoTags: %w", err)
	}
	hasOriginalTag := false
	for _, tag := range runtimeTags {
		if tag != "" {
			hasOriginalTag = true
			break
		}
	}
	if !hasOriginalTag {
		return fmt.Errorf("runtime image must retain at least one existing tag so the temporary immutable binding alias can be removed safely")
	}

	invocation, err := labInvocationID()
	if err != nil {
		return fmt.Errorf("generate lab invocation ID: %w", err)
	}
	owned := &labOwnedResources{
		invocation:      invocation,
		runtimeID:       runtimeID,
		baseAlias:       "rbee-d08-lab-base-" + strings.ToLower(invocation),
		derivedTag:      "rbee-d08-lab-x11-" + strings.ToLower(invocation),
		containerByName: map[string]string{},
	}
	if !labTagPattern.MatchString(owned.baseAlias) || !labTagPattern.MatchString(owned.derivedTag) {
		return fmt.Errorf("generated lab tag is invalid")
	}
	if err := requireLabTagAbsent(runner, owned.baseAlias, "base alias"); err != nil {
		return err
	}
	if err := requireLabTagAbsent(runner, owned.derivedTag, "derived lab"); err != nil {
		return err
	}

	cleanup := func() error {
		return owned.cleanupOwned(runner)
	}
	run := func() error {
		workDir, err := os.MkdirTemp("", "rbee-d08-lab-")
		if err != nil {
			return fmt.Errorf("create lab work directory: %w", err)
		}
		defer os.RemoveAll(workDir)
		contextDir := filepath.Join(workDir, "context")
		if err := os.MkdirAll(contextDir, 0o700); err != nil {
			return fmt.Errorf("create lab context: %w", err)
		}

		if _, err := runLabDockerMust(runner, "bind runtime image alias", "tag", runtimeID, owned.baseAlias); err != nil {
			return err
		}
		owned.aliasCreated = true
		aliasID, err := runLabDockerMust(runner, "verify base alias", "image", "inspect", "--format", "{{.Id}}", owned.baseAlias)
		if err != nil {
			return err
		}
		if aliasID != runtimeID {
			return fmt.Errorf("base alias resolves to unexpected image ID")
		}

		driverPath := filepath.Join(contextDir, "container-lab-driver")
		build := exec.Command("go", "build", "-trimpath", "-o", driverPath, "./internal/desktop/native/testdata/container_lab/driver")
		build.Dir = repoRoot
		build.Env = append(os.Environ(), "GOTOOLCHAIN=local", "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
		if output, err := build.CombinedOutput(); err != nil {
			return fmt.Errorf("build static container lab driver: %w: %s", err, boundedLabText(string(output), 300))
		}
		driverBytes, err := os.ReadFile(driverPath)
		if err != nil {
			return fmt.Errorf("read lab driver: %w", err)
		}
		driverSum := sha256.Sum256(driverBytes)

		dockerfilePath := filepath.Join(contextDir, "Dockerfile.lab")
		if err := os.WriteFile(dockerfilePath, []byte(fmt.Sprintf(containerLabDockerfile, owned.baseAlias)), 0o600); err != nil {
			return fmt.Errorf("write lab Dockerfile: %w", err)
		}
		derivedIIDFile := filepath.Join(workDir, "derived.iid")
		owned.derivedAttempt = true
		buildLogOut, buildLogErr, buildCode, buildRunErr := runner.Run(
			"build", "--pull=false", "--platform", "linux/amd64",
			"--iidfile", derivedIIDFile,
			"--label", "rbee.lab.invocation="+invocation,
			"--label", "rbee.lab.runtime_image_id="+runtimeID,
			"-t", owned.derivedTag,
			"-f", dockerfilePath, contextDir,
		)
		buildLog := fmt.Sprintf("derived_build_exit=%d\n%s%s", buildCode, buildLogOut, buildLogErr)
		if buildRunErr != nil || buildCode != 0 {
			return fmt.Errorf("build derived lab fixture image failed: code=%d err=%v %s", buildCode, buildRunErr, boundedLabText(buildLog, 400))
		}
		derivedRaw, err := os.ReadFile(derivedIIDFile)
		if err != nil {
			return fmt.Errorf("read derived lab iidfile: %w", err)
		}
		derivedID, err := validateLabImageID(string(derivedRaw), "derived lab build")
		if err != nil {
			return err
		}
		owned.derivedID = derivedID
		derivedInspect, err := runLabDockerMust(runner, "verify derived image", "image", "inspect", "--format", "{{.Id}}", derivedID)
		if err != nil {
			return err
		}
		if derivedInspect != derivedID {
			return fmt.Errorf("derived lab immutable ID lookup mismatch")
		}
		derivedLabel, err := runLabDockerMust(runner, "verify derived invocation label", "image", "inspect", "--format", `{{index .Config.Labels "rbee.lab.invocation"}}`, derivedID)
		if err != nil {
			return err
		}
		if derivedLabel != invocation {
			return fmt.Errorf("derived lab invocation label mismatch")
		}
		derivedRuntimeLabel, err := runLabDockerMust(runner, "verify derived runtime binding label", "image", "inspect", "--format", `{{index .Config.Labels "rbee.lab.runtime_image_id"}}`, derivedID)
		if err != nil {
			return err
		}
		if derivedRuntimeLabel != runtimeID {
			return fmt.Errorf("derived lab runtime binding label mismatch")
		}
		postAliasID, err := runLabDockerMust(runner, "re-verify base alias", "image", "inspect", "--format", "{{.Id}}", owned.baseAlias)
		if err != nil {
			return err
		}
		if postAliasID != runtimeID {
			return fmt.Errorf("base alias was reassigned during derived build")
		}
		tagID, err := runLabDockerMust(runner, "verify derived tag", "image", "inspect", "--format", "{{.Id}}", owned.derivedTag)
		if err != nil {
			return err
		}
		if tagID != derivedID {
			return fmt.Errorf("derived lab tag does not resolve to derived immutable ID")
		}

		hashCommand := func(image string) (map[string]string, string, error) {
			out, err := runLabDockerMust(runner, "hash runtime binaries", "run", "--rm", "--network", "none", "--entrypoint", "/bin/sh", image,
				"-c", "sha256sum /opt/rbee/bin/rbee /opt/rbee/bin/rbee-deploy | LC_ALL=C sort")
			if err != nil {
				return nil, "", err
			}
			parsed, err := parseLabBinaryHashes(out)
			if err != nil {
				return nil, "", err
			}
			return parsed, out, nil
		}
		runtimeHashes, runtimeHashOut, err := hashCommand(runtimeID)
		if err != nil {
			return err
		}
		derivedHashes, derivedHashOut, err := hashCommand(derivedID)
		if err != nil {
			return err
		}
		for path, hash := range runtimeHashes {
			if derivedHashes[path] != hash {
				return fmt.Errorf("derived lab image altered runtime binary %s", path)
			}
		}

		runtimePackagesOut, err := runLabDockerMust(runner, "runtime package inventory", "run", "--rm", "--network", "none", "--entrypoint", "/bin/sh", runtimeID,
			"-c", packageClosureQuery)
		if err != nil {
			return err
		}
		derivedPackagesOut, err := runLabDockerMust(runner, "derived package inventory", "run", "--rm", "--network", "none", "--entrypoint", "/bin/sh", derivedID,
			"-c", packageClosureQuery)
		if err != nil {
			return err
		}
		runtimePackages, err := parseLabPackageClosure(runtimePackagesOut)
		if err != nil {
			return fmt.Errorf("runtime package closure: %w", err)
		}
		derivedPackages, err := parseLabPackageClosure(derivedPackagesOut)
		if err != nil {
			return fmt.Errorf("derived package closure: %w", err)
		}
		requiredPins := map[string]string{
			"xauth":              "xauth-1.1.5-r0",
			"xorg-server-common": "xorg-server-common-21.1.26-r0",
			"xvfb":               "xvfb-21.1.26-r0",
			"xkeyboard-config":   "xkeyboard-config-2.47-r0",
		}
		additions, err := compareLabPackageClosure(runtimePackages, derivedPackages, requiredPins)
		if err != nil {
			return err
		}

		positiveName := "rbee-d08-lab-positive-" + strings.ToLower(invocation)
		positiveArgs := []string{
			"--network", "none", "--read-only", "--user", "10001:10001",
			"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
			"--pids-limit", "128", "--memory", "512m", "--ulimit", "core=0:0",
			"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,mode=1777",
			"--tmpfs", "/run/rbee-lab:rw,noexec,nosuid,nodev,mode=1777",
			derivedID,
		}
		positiveOut, positiveErrOut, positiveCode, positiveRunErr := owned.runContainer(runner, workDir, positiveName, positiveArgs)
		if positiveRunErr != nil || positiveCode != 0 {
			return fmt.Errorf("container-native Xvfb smoke failed: code=%d err=%v stderr=%q stdout=%q", positiveCode, positiveRunErr, boundedLabText(positiveErrOut, 300), boundedLabText(positiveOut, 300))
		}
		var reportJSON string
		for _, line := range strings.Split(positiveOut, "\n") {
			if strings.HasPrefix(line, "RBEE_D07_CONTAINER_LAB_REPORT=") {
				reportJSON = strings.TrimPrefix(line, "RBEE_D07_CONTAINER_LAB_REPORT=")
			}
		}
		if reportJSON == "" {
			return fmt.Errorf("container lab report missing: %s", boundedLabText(positiveOut, 400))
		}
		var report containerLabReport
		if err := json.Unmarshal([]byte(reportJSON), &report); err != nil {
			return fmt.Errorf("decode container lab report: %w", err)
		}
		if !report.OK || report.Error != "" {
			return fmt.Errorf("container lab report failed")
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
				return fmt.Errorf("container lab report missing check %q", required)
			}
		}
		if report.EventCounts["window_a"] <= 0 || report.EventCounts["window_b"] != 0 {
			return fmt.Errorf("container lab event counts invalid: window_a=%d window_b=%d", report.EventCounts["window_a"], report.EventCounts["window_b"])
		}

		negativeName := "rbee-d08-lab-negative-" + strings.ToLower(invocation)
		negativeArgs := []string{
			"--network", "none", "--read-only", "--user", "10001:10001",
			"--cap-drop", "ALL", "--security-opt", "no-new-privileges:true",
			"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,mode=1777",
			"--tmpfs", "/run/rbee/locks:rw,noexec,nosuid,nodev,mode=1777",
			runtimeID,
			"launch", "-binary", "/opt/rbee/bin/rbee", "-config", "/etc/rbee/config.json", "-lock-dir", "/run/rbee/locks",
		}
		negativeOut, negativeErrOut, negativeCode, negativeRunErr := owned.runContainer(runner, workDir, negativeName, negativeArgs)
		const expectedNegative = "launch failed: DISPLAY environment variable is required\n"
		negativeCombined := negativeOut + negativeErrOut
		if negativeRunErr != nil || negativeCode != 1 || negativeCombined != expectedNegative {
			return fmt.Errorf("container negative startup classification failed: code=%d err=%v output=%q", negativeCode, negativeRunErr, boundedLabText(negativeCombined, 300))
		}

		if err := cleanup(); err != nil {
			return fmt.Errorf("cleanup owned lab resources: %w", err)
		}
		owned.containerByName = map[string]string{}
		owned.aliasCreated = false
		owned.derivedAttempt = false
		owned.derivedTag = ""
		owned.derivedID = ""
		owned.baseAlias = ""
		if evidenceDir != "" {
			if err := os.MkdirAll(evidenceDir, 0o700); err != nil {
				return fmt.Errorf("create evidence dir: %w", err)
			}
			derivedInventory := fmt.Sprintf("runtime_image=%s\nruntime_image_id=%s\nderived_image=%s\nderived_image_id=%s\nbase_alias=%s\nlab_invocation=%s\nlab_driver_sha256=%s\nruntime_binary_hashes:\n%s\n",
				runtimeRef, runtimeID, "rbee-d08-lab-x11-"+strings.ToLower(invocation), derivedID, "rbee-d08-lab-base-"+strings.ToLower(invocation), invocation, hex.EncodeToString(driverSum[:]), strings.TrimSpace(runtimeHashOut))
			derivedInventory += fmt.Sprintf("derived_binary_hashes:\n%s\nruntime_package_count=%d\nderived_package_count=%d\nderived_packages_added_count=%d\nruntime_packages_unchanged=true\nfixture_packages_pinned=true\nbase_alias_verified=true\nderived_tag_bound_to_id=true\nruntime_binary_hash_equal=true\n", strings.TrimSpace(derivedHashOut), len(runtimePackages), len(derivedPackages), len(additions))
			writeLabEvidence := func(name, content string) error {
				return os.WriteFile(filepath.Join(evidenceDir, name), []byte(content), 0o600)
			}
			if err := writeLabEvidence("derived-image-manifest.txt", derivedInventory); err != nil {
				return err
			}
			runtimeNames := make([]string, 0, len(runtimePackages))
			for name := range runtimePackages {
				runtimeNames = append(runtimeNames, name)
			}
			sort.Strings(runtimeNames)
			var runtimePackageLines []string
			for _, name := range runtimeNames {
				runtimePackageLines = append(runtimePackageLines, runtimePackages[name])
			}
			if err := writeLabEvidence("runtime-packages.txt", strings.Join(runtimePackageLines, "\n")+"\n"); err != nil {
				return err
			}
			if err := writeLabEvidence("derived-packages.txt", derivedPackagesOut+"\n"); err != nil {
				return err
			}
			if err := writeLabEvidence("derived-packages-added.txt", strings.Join(additions, "\n")+"\n"); err != nil {
				return err
			}
			if err := writeLabEvidence("run-container-native.log", positiveOut); err != nil {
				return err
			}
			if err := writeLabEvidence("run-negative-startup.log", fmt.Sprintf("exit=%d output=%q\n", negativeCode, negativeCombined)); err != nil {
				return err
			}
			if err := writeLabEvidence("derived-build.log", buildLog); err != nil {
				return err
			}
			_ = buildLogErr
			_ = positiveErrOut
			_ = negativeErrOut
		}
		return nil
	}

	if err := run(); err != nil {
		cleanupErr := cleanup()
		if cleanupErr != nil {
			return fmt.Errorf("%w; cleanup: %v", err, cleanupErr)
		}
		return err
	}
	return nil
}

func TestD07ContainerNativeX11Smoke(t *testing.T) {
	if os.Getenv("RBEE_CONTAINER_NATIVE_X11_TEST") != "1" {
		t.Skip("set RBEE_CONTAINER_NATIVE_X11_TEST=1 with a verified runtime image for the container-native Xvfb event smoke")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("BLOCKED: docker is required for container-native Xvfb smoke: %v", err)
	}
	runtimeImage := strings.TrimSpace(os.Getenv("RBEE_D07_CONTAINER_RUNTIME_IMAGE"))
	evidenceDir := os.Getenv("RBEE_CONTAINER_LAB_EVIDENCE_DIR")
	if err := runContainerLabQualification(labRepoRoot(t), runtimeImage, evidenceDir, execContainerLabDocker{}); err != nil {
		t.Fatal(err)
	}
}
