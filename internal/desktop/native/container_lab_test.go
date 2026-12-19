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
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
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

// containerLabDockerContext is optionally implemented by runners that can
// honor cancellation and cleanup budgets. The fake test runner can implement
// it when timeout paths need deterministic coverage.
type containerLabDockerContext interface {
	RunContext(ctx context.Context, args ...string) (stdout, stderr string, code int, err error)
}

type limitedLabBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedLabBuffer) Write(p []byte) (int, error) {
	original := len(p)
	if b.limit <= 0 {
		b.truncated = true
		return original, nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		chunk := p
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		_, _ = b.buf.Write(chunk)
	}
	if original > remaining {
		b.truncated = true
	}
	return original, nil
}

func (b *limitedLabBuffer) String() string {
	value := b.buf.String()
	if b.truncated {
		value += "\n[output truncated]"
	}
	return value
}

type execContainerLabDocker struct {
	binary  string
	timeout time.Duration
}

func (e execContainerLabDocker) dockerBinary() string {
	if strings.TrimSpace(e.binary) != "" {
		return e.binary
	}
	return "docker"
}

func (e execContainerLabDocker) commandTimeout() time.Duration {
	if e.timeout > 0 {
		return e.timeout
	}
	return labDockerCommandTimeout
}

func (e execContainerLabDocker) Run(args ...string) (string, string, int, error) {
	return e.RunContext(context.Background(), args...)
}

func (e execContainerLabDocker) RunContext(ctx context.Context, args ...string) (string, string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := e.commandTimeout()
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > timeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, e.dockerBinary(), args...)
	stdout := &limitedLabBuffer{limit: labDockerOutputLimit}
	stderr := &limitedLabBuffer{limit: labDockerOutputLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	outText, errText := stdout.String(), stderr.String()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return outText, errText, -1, fmt.Errorf("docker command timed out after %s", timeout)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return outText, errText, -1, fmt.Errorf("docker command canceled")
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return outText, errText, -1, fmt.Errorf("docker command terminated by signal %s", status.Signal())
			}
			return outText, errText, exitErr.ExitCode(), nil
		}
		return outText, errText, -1, fmt.Errorf("docker command start failed: %w", err)
	}
	return outText, errText, 0, nil
}

func runLabDocker(ctx context.Context, runner containerLabDocker, args ...string) (string, string, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if contextual, ok := runner.(containerLabDockerContext); ok {
		return contextual.RunContext(ctx, args...)
	}
	if err := ctx.Err(); err != nil {
		return "", "", -1, err
	}
	return runner.Run(args...)
}

func runLabDockerMustContext(ctx context.Context, runner containerLabDocker, label string, args ...string) (string, error) {
	stdout, stderr, code, err := runLabDocker(ctx, runner, args...)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if code != 0 {
		return "", fmt.Errorf("%s failed with exit %d: stderr=%q stdout=%q", label, code, boundedLabText(stderr, 400), boundedLabText(stdout, 200))
	}
	return strings.TrimSpace(stdout), nil
}

func runLabDockerMust(runner containerLabDocker, label string, args ...string) (string, error) {
	return runLabDockerMustContext(context.Background(), runner, label, args...)
}

func runLabDockerRawContext(ctx context.Context, runner containerLabDocker, label string, args ...string) (string, error) {
	stdout, stderr, code, err := runLabDocker(ctx, runner, args...)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if code != 0 {
		return "", fmt.Errorf("%s failed with exit %d: stderr=%q stdout=%q", label, code, boundedLabText(stderr, 400), boundedLabText(stdout, 200))
	}
	return stdout, nil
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

func requireLabTagAbsent(runner containerLabDocker, tag, label string) error {
	stdout, stderr, code, err := runLabDocker(context.Background(), runner, "image", "inspect", "--format", "{{.Id}}", tag)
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

func buildLabDriver(repoRoot, driverPath string) (labDriverBuildInfo, error) {
	info := labDriverBuildInfo{
		Toolchain:      "go1.26.12",
		GoWork:         "off",
		GoEnv:          "off",
		GoFlags:        "empty",
		GoProxy:        "off",
		GoSumDB:        "sum.golang.org",
		CGOEnabled:     "0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		GOAMD64:        "v1",
		ModuleVerified: "passed",
	}
	goEnv, err := prepareLabDriverGoEnvironment(repoRoot)
	if err != nil {
		return info, err
	}
	defer goEnv.cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), labDriverBuildTimeout)
	defer cancel()
	runBounded := func(label string, args ...string) error {
		cmd := exec.CommandContext(ctx, goEnv.goBinary, args...)
		cmd.Dir = repoRoot
		cmd.Env = goEnv.env
		stdout := &limitedLabBuffer{limit: labDriverBuildOutputLimit}
		stderr := &limitedLabBuffer{limit: labDriverBuildOutputLimit}
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		err := cmd.Run()
		if err == nil {
			return nil
		}
		output := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%s timed out after %s: %s", label, labDriverBuildTimeout, boundedLabText(output, 300))
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return fmt.Errorf("%s canceled: %s", label, boundedLabText(output, 300))
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return fmt.Errorf("%s terminated by signal %s: %s", label, status.Signal(), boundedLabText(output, 300))
			}
		}
		return fmt.Errorf("%s failed: %w: %s", label, err, boundedLabText(output, 300))
	}
	goModPath := filepath.Join(repoRoot, "go.mod")
	goSumPath := filepath.Join(repoRoot, "go.sum")
	modBefore, err := hashLabRegularFile(goModPath, labSourceManifestMaxBytes)
	if err != nil {
		return info, fmt.Errorf("hash lab driver module file: %w", err)
	}
	sumBefore, err := hashLabRegularFile(goSumPath, labSourceManifestMaxBytes)
	if err != nil {
		return info, fmt.Errorf("hash lab driver module sum file: %w", err)
	}
	if err := runBounded("verify lab driver module inputs", "mod", "verify"); err != nil {
		info.ModuleVerified = "failed"
		return info, err
	}
	if err := runBounded("build static container lab driver", "build", "-mod=readonly", "-buildvcs=false", "-trimpath", "-o", driverPath, "./internal/desktop/native/testdata/container_lab/driver"); err != nil {
		return info, err
	}
	modAfter, err := hashLabRegularFile(goModPath, labSourceManifestMaxBytes)
	if err != nil {
		return info, fmt.Errorf("re-hash lab driver module file: %w", err)
	}
	sumAfter, err := hashLabRegularFile(goSumPath, labSourceManifestMaxBytes)
	if err != nil {
		return info, fmt.Errorf("re-hash lab driver module sum file: %w", err)
	}
	if modAfter != modBefore || sumAfter != sumBefore {
		return info, fmt.Errorf("lab driver build changed module inputs")
	}
	driverInfo, err := os.Lstat(driverPath)
	if err != nil || driverInfo.Mode()&os.ModeSymlink != 0 || !driverInfo.Mode().IsRegular() || driverInfo.Mode().Perm()&0o111 == 0 {
		return info, fmt.Errorf("static container lab driver build did not produce a regular executable")
	}
	return info, nil
}

type labOwnedResources struct {
	invocation      string
	runtimeID       string
	baseAlias       string
	derivedTag      string
	derivedID       string
	aliasAttempted  bool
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

func (o *labOwnedResources) failureLines() []string {
	if o == nil {
		return nil
	}
	var lines []string
	add := func(key, value string) {
		if value != "" {
			lines = append(lines, key+"="+value)
		}
	}
	add("lab_invocation", o.invocation)
	add("owned_runtime_image_id", o.runtimeID)
	add("owned_derived_image_id", o.derivedID)
	if o.derivedAttempt {
		add("owned_derived_tag", o.derivedTag)
	}
	if o.aliasAttempted {
		add("owned_base_alias", o.baseAlias)
	}
	names := make([]string, 0, len(o.containerByName))
	for name := range o.containerByName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		add("owned_container_id_"+name, o.containerByName[name])
	}
	return lines
}

func (o *labOwnedResources) cleanupOwned(ctx context.Context, runner containerLabDocker) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var problems []string
	addProblem := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}
	budgetExhausted := false
	call := func(args ...string) (string, string, int, error, error) {
		if err := ctx.Err(); err != nil {
			return "", "", -1, nil, fmt.Errorf("cleanup budget exhausted: %w", err)
		}
		stdout, stderr, code, err := runLabDocker(ctx, runner, args...)
		if err != nil {
			return stdout, stderr, code, err, nil
		}
		return stdout, stderr, code, nil, nil
	}
	isAbsent := func(stderr string, code int, kind string) bool {
		return code == 1 && strings.Contains(stderr, "Error response from daemon: No such "+kind+":")
	}
	stopForBudget := func(context string) bool {
		if err := ctx.Err(); err != nil {
			addProblem("%s: cleanup budget exhausted (%v); retaining remaining owned resources", context, err)
			return true
		}
		return false
	}

	names := make([]string, 0, len(o.containerByName))
	for name := range o.containerByName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		id := o.containerByName[name]
		stdout, stderr, code, runErr, budgetErr := call("container", "inspect", "--format", "{{.Id}}", id)
		if budgetErr != nil {
			addProblem("inspect owned container %s (%s): %v; retaining", name, id, budgetErr)
			budgetExhausted = true
			break
		}
		if runErr != nil {
			addProblem("inspect owned container %s (%s) uncertain: %v; retaining", name, id, runErr)
			continue
		}
		if code != 0 {
			if isAbsent(stderr, code, "container") {
				delete(o.containerByName, name)
				continue
			}
			addProblem("inspect owned container %s (%s) failed exit %d: %s; retaining", name, id, code, boundedLabText(stderr, 200))
			continue
		}
		if strings.TrimSpace(stdout) != id {
			addProblem("owned container %s ID mismatch: got %s; retaining %s", name, boundedLabText(stdout, 96), id)
			continue
		}
		_, rmStderr, rmCode, rmErr, rmBudgetErr := call("rm", "-f", id)
		if rmBudgetErr != nil {
			addProblem("remove owned container %s (%s): %v; retaining", name, id, rmBudgetErr)
			budgetExhausted = true
			break
		}
		if rmErr != nil || rmCode != 0 {
			_, verifyStderr, verifyCode, verifyErr, verifyBudgetErr := call("container", "inspect", "--format", "{{.Id}}", id)
			if verifyBudgetErr != nil {
				addProblem("remove owned container %s (%s) outcome uncertain: %v; retaining", name, id, verifyBudgetErr)
				budgetExhausted = true
				break
			}
			if verifyErr == nil && isAbsent(verifyStderr, verifyCode, "container") {
				delete(o.containerByName, name)
				continue
			}
			addProblem("remove owned container %s (%s) failed code=%d err=%v %s; retaining", name, id, rmCode, rmErr, boundedLabText(rmStderr, 200))
			continue
		}
		delete(o.containerByName, name)
	}

	if !budgetExhausted && o.derivedTag != "" {
		stdout, stderr, code, runErr, budgetErr := call("image", "inspect", "--format", "{{.Id}}", o.derivedTag)
		if budgetErr != nil {
			addProblem("inspect derived tag %s: %v; retaining", o.derivedTag, budgetErr)
			budgetExhausted = true
		} else if runErr != nil {
			addProblem("inspect derived tag %s uncertain: %v; retaining", o.derivedTag, runErr)
		} else if code != 0 {
			if !isAbsent(stderr, code, "image") {
				addProblem("inspect derived tag %s failed exit %d: %s; retaining", o.derivedTag, code, boundedLabText(stderr, 200))
			}
		} else {
			tagTarget := strings.TrimSpace(stdout)
			ownedTagTarget := o.derivedID != "" && tagTarget == o.derivedID
			if !ownedTagTarget && labImageIDPattern.MatchString(tagTarget) {
				labelOut, labelStderr, labelCode, labelErr, labelBudgetErr := call("image", "inspect", "--format", `{{index .Config.Labels "rbee.lab.invocation"}}`, tagTarget)
				if labelBudgetErr != nil {
					addProblem("inspect derived tag %s label: %v; retaining", o.derivedTag, labelBudgetErr)
					budgetExhausted = true
				} else if labelErr != nil {
					addProblem("inspect derived tag %s label uncertain: %v; retaining", o.derivedTag, labelErr)
				} else if labelCode != 0 {
					addProblem("inspect derived tag %s label failed exit %d: %s; retaining", o.derivedTag, labelCode, boundedLabText(labelStderr, 200))
				} else if strings.TrimSpace(labelOut) == o.invocation {
					ownedTagTarget = true
					if o.derivedID == "" {
						o.derivedID = tagTarget
					}
				}
			}
			if ownedTagTarget && !budgetExhausted {
				_, rmStderr, rmCode, rmErr, rmBudgetErr := call("rmi", o.derivedTag)
				if rmBudgetErr != nil {
					addProblem("remove owned derived tag %s: %v; retaining", o.derivedTag, rmBudgetErr)
					budgetExhausted = true
				} else if rmErr != nil || rmCode != 0 {
					_, verifyStderr, verifyCode, verifyErr, verifyBudgetErr := call("image", "inspect", "--format", "{{.Id}}", o.derivedTag)
					if verifyBudgetErr != nil {
						addProblem("remove owned derived tag %s outcome uncertain: %v; retaining", o.derivedTag, verifyBudgetErr)
						budgetExhausted = true
					} else if verifyErr != nil || !isAbsent(verifyStderr, verifyCode, "image") {
						addProblem("remove owned derived tag %s failed code=%d err=%v %s; retaining", o.derivedTag, rmCode, rmErr, boundedLabText(rmStderr, 200))
					}
				}
			}
		}
	}

	if !budgetExhausted && o.derivedID != "" {
		labelOut, labelStderr, labelCode, labelErr, labelBudgetErr := call("image", "inspect", "--format", `{{index .Config.Labels "rbee.lab.invocation"}}`, o.derivedID)
		if labelBudgetErr != nil {
			addProblem("inspect derived image %s label: %v; retaining", o.derivedID, labelBudgetErr)
			budgetExhausted = true
		} else if labelErr != nil {
			addProblem("inspect derived image %s label uncertain: %v; retaining", o.derivedID, labelErr)
		} else if labelCode != 0 {
			if !isAbsent(labelStderr, labelCode, "image") {
				addProblem("inspect derived image %s label failed exit %d: %s; retaining", o.derivedID, labelCode, boundedLabText(labelStderr, 200))
			}
		} else if strings.TrimSpace(labelOut) != o.invocation {
			addProblem("derived image %s invocation label mismatch; retaining", o.derivedID)
		} else {
			tagsOut, tagsStderr, tagsCode, tagsErr, tagsBudgetErr := call("image", "inspect", "--format", "{{json .RepoTags}}", o.derivedID)
			if tagsBudgetErr != nil {
				addProblem("inspect derived image %s tags: %v; retaining", o.derivedID, tagsBudgetErr)
				budgetExhausted = true
			} else if tagsErr != nil {
				addProblem("inspect derived image %s tags uncertain: %v; retaining", o.derivedID, tagsErr)
			} else if tagsCode != 0 {
				addProblem("inspect derived image %s tags failed exit %d: %s; retaining", o.derivedID, tagsCode, boundedLabText(tagsStderr, 200))
			} else {
				var tags []string
				if err := json.Unmarshal([]byte(strings.TrimSpace(tagsOut)), &tags); err != nil {
					addProblem("decode derived image %s RepoTags: malformed JSON; retaining", o.derivedID)
				} else if len(tags) == 0 {
					_, rmStderr, rmCode, rmErr, rmBudgetErr := call("rmi", o.derivedID)
					if rmBudgetErr != nil {
						addProblem("remove owned derived image %s: %v; retaining", o.derivedID, rmBudgetErr)
						budgetExhausted = true
					} else if rmErr != nil || rmCode != 0 {
						_, verifyStderr, verifyCode, verifyErr, verifyBudgetErr := call("image", "inspect", "--format", "{{.Id}}", o.derivedID)
						if verifyBudgetErr != nil {
							addProblem("remove owned derived image %s outcome uncertain: %v; retaining", o.derivedID, verifyBudgetErr)
							budgetExhausted = true
						} else if verifyErr != nil || !isAbsent(verifyStderr, verifyCode, "image") {
							addProblem("remove owned derived image %s failed code=%d err=%v %s; retaining", o.derivedID, rmCode, rmErr, boundedLabText(rmStderr, 200))
						}
					}
				}
			}
		}
	}

	if !budgetExhausted && o.aliasAttempted && o.baseAlias != "" {
		stdout, stderr, code, runErr, budgetErr := call("image", "inspect", "--format", "{{.Id}}", o.baseAlias)
		if budgetErr != nil {
			addProblem("inspect base alias %s: %v; retaining", o.baseAlias, budgetErr)
			budgetExhausted = true
		} else if runErr != nil {
			addProblem("inspect base alias %s uncertain: %v; retaining", o.baseAlias, runErr)
		} else if code != 0 {
			if !isAbsent(stderr, code, "image") {
				addProblem("inspect base alias %s failed exit %d: %s; retaining", o.baseAlias, code, boundedLabText(stderr, 200))
			}
		} else {
			target := strings.TrimSpace(stdout)
			if target != o.runtimeID {
				addProblem("base alias %s no longer resolves to owned runtime ID; retaining alias", o.baseAlias)
			} else {
				tagsOut, tagsStderr, tagsCode, tagsErr, tagsBudgetErr := call("image", "inspect", "--format", "{{json .RepoTags}}", o.runtimeID)
				if tagsBudgetErr != nil {
					addProblem("inspect runtime image tags for base alias %s: %v; retaining", o.baseAlias, tagsBudgetErr)
					budgetExhausted = true
				} else if tagsErr != nil {
					addProblem("inspect runtime image tags for base alias %s uncertain: %v; retaining", o.baseAlias, tagsErr)
				} else if tagsCode != 0 {
					addProblem("inspect runtime image tags for base alias %s failed exit %d: %s; retaining", o.baseAlias, tagsCode, boundedLabText(tagsStderr, 200))
				} else {
					var tags []string
					if err := json.Unmarshal([]byte(strings.TrimSpace(tagsOut)), &tags); err != nil {
						addProblem("decode runtime image RepoTags for base alias %s: malformed JSON; retaining", o.baseAlias)
					} else {
						other := false
						for _, tag := range tags {
							if tag != "" && tag != o.baseAlias {
								other = true
								break
							}
						}
						if !other {
							addProblem("base alias %s is the only runtime image tag; retaining for review", o.baseAlias)
						} else {
							_, rmStderr, rmCode, rmErr, rmBudgetErr := call("rmi", o.baseAlias)
							if rmBudgetErr != nil {
								addProblem("remove base alias %s: %v; retaining", o.baseAlias, rmBudgetErr)
								budgetExhausted = true
							} else if rmErr != nil || rmCode != 0 {
								_, verifyStderr, verifyCode, verifyErr, verifyBudgetErr := call("image", "inspect", "--format", "{{.Id}}", o.baseAlias)
								if verifyBudgetErr != nil {
									addProblem("remove base alias %s outcome uncertain: %v; retaining", o.baseAlias, verifyBudgetErr)
									budgetExhausted = true
								} else if verifyErr != nil || !isAbsent(verifyStderr, verifyCode, "image") {
									addProblem("remove base alias %s failed code=%d err=%v %s; retaining", o.baseAlias, rmCode, rmErr, boundedLabText(rmStderr, 200))
								}
							}
						}
					}
				}
			}
		}
	}
	if stopForBudget("cleanup") {
		// The budget error already added one retaining problem; avoid duplicate
		// budget markers from individual calls.
	}
	if len(problems) > 1 && strings.Contains(problems[len(problems)-1], "cleanup budget exhausted") {
		// Remove duplicate consecutive generic budget note if individual call
		// already recorded the exact uncertain resources.
		problems = problems[:len(problems)-1]
	}
	if len(problems) > 0 {
		return fmt.Errorf("uncertain cleanup state: %s", strings.Join(problems, "; "))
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

type containerLabOptions struct {
	RuntimeRef        string
	EvidenceDir       string
	SourceManifest    string
	ExpectedRuntimeID string
	CandidatePatch    string
}

func runContainerLabQualification(repoRoot, runtimeRef, evidenceDir string, runner containerLabDocker) error {
	return runContainerLabQualificationWithOptions(repoRoot, containerLabOptions{
		RuntimeRef:  runtimeRef,
		EvidenceDir: evidenceDir,
	}, runner)
}

type labQualificationResult struct {
	runtimeRef                 string
	runtimeID                  string
	derivedID                  string
	derivedTag                 string
	baseAlias                  string
	invocation                 string
	driverSum                  string
	runtimeHashOut             string
	derivedHashOut             string
	derivedPackagesOut         string
	positiveOut                string
	negativeCode               int
	negativeCombined           string
	buildLog                   string
	runtimePackages            map[string]string
	derivedPackages            map[string]string
	additions                  []string
	driverBuild                labDriverBuildInfo
	sourceBinding              bool
	verifiedSourceMode         string
	verifiedSourcePatch        string
	verifiedSourceManifestSHA  string
	verifiedSourceContextSHA   string
	verifiedSourceFiles        int
	verifiedSourceContextFiles int
}

func runContainerLabQualificationWithOptions(repoRoot string, opts containerLabOptions, runner containerLabDocker) (retErr error) {
	runtimeRef := strings.TrimSpace(opts.RuntimeRef)
	if runtimeRef == "" {
		return fmt.Errorf("RBEE_D07_CONTAINER_RUNTIME_IMAGE must name the exact verified runtime image tag or ID")
	}
	if !labRuntimeRefPattern.MatchString(runtimeRef) {
		return fmt.Errorf("runtime image reference contains unsupported characters")
	}

	invocation, err := labInvocationID()
	if err != nil {
		return fmt.Errorf("generate lab invocation ID: %w", err)
	}
	evidenceDir := strings.TrimSpace(opts.EvidenceDir)
	claim, err := claimLabEvidenceDir(evidenceDir, invocation)
	if err != nil {
		return err
	}
	var owned *labOwnedResources
	defer func() {
		if retErr == nil || claim == nil {
			return
		}
		lines := []string{"error=" + boundedLabText(retErr.Error(), 1024)}
		if owned != nil {
			lines = append(lines, owned.failureLines()...)
		}
		_ = claim.writeFailed(lines...)
	}()

	var receipt *labSourceReceipt
	expectedRuntimeID := ""
	manifestPath := strings.TrimSpace(opts.SourceManifest)
	var verifiedSource *labVerifiedSource
	if manifestPath != "" {
		receipt, err = validateLabSourceReceipt(repoRoot, manifestPath, opts.ExpectedRuntimeID, runtimeRef)
		if err != nil {
			retErr = err
			return retErr
		}
		expectedRuntimeID = receipt.ExpectedRuntimeID
		verifiedSource, err = prepareVerifiedLabSource(repoRoot, receipt, opts.CandidatePatch)
		if err != nil {
			retErr = err
			return retErr
		}
		defer verifiedSource.cleanup()
	} else if strings.TrimSpace(opts.ExpectedRuntimeID) != "" {
		retErr = fmt.Errorf("expected runtime image ID requires a source build manifest for release-qualified evidence")
		return retErr
	} else if strings.TrimSpace(opts.CandidatePatch) != "" {
		retErr = fmt.Errorf("candidate patch requires a source build manifest for release-qualified evidence")
		return retErr
	}

	driverBuildDir, err := os.MkdirTemp("", "rbee-d10-lab-driver-")
	if err != nil {
		retErr = fmt.Errorf("create private lab driver build output directory: %w", err)
		return retErr
	}
	defer os.RemoveAll(driverBuildDir)
	driverBuildPath := filepath.Join(driverBuildDir, "container-lab-driver")
	driverBuildRoot := repoRoot
	if verifiedSource != nil {
		driverBuildRoot = verifiedSource.root
	}
	driverBuildInfo, err := buildLabDriver(driverBuildRoot, driverBuildPath)
	if err != nil {
		retErr = err
		return retErr
	}
	driverBytes, err := os.ReadFile(driverBuildPath)
	if err != nil {
		retErr = fmt.Errorf("read lab driver: %w", err)
		return retErr
	}
	driverSum := sha256.Sum256(driverBytes)
	driverDigest := hex.EncodeToString(driverSum[:])

	provenance, err := verifyLabDockerBackend(runner)
	if err != nil {
		retErr = err
		return retErr
	}

	runtimeRaw, err := runLabDockerMust(runner, "resolve runtime image", "image", "inspect", "--format", "{{.Id}}", runtimeRef)
	if err != nil {
		retErr = err
		return retErr
	}
	runtimeID, err := validateLabImageID(runtimeRaw, "runtime image lookup")
	if err != nil {
		retErr = err
		return retErr
	}
	resolvedRaw, err := runLabDockerMust(runner, "verify runtime immutable ID", "image", "inspect", "--format", "{{.Id}}", runtimeID)
	if err != nil {
		retErr = err
		return retErr
	}
	if resolvedRaw != runtimeID {
		retErr = fmt.Errorf("runtime image immutable ID lookup mismatch")
		return retErr
	}
	if expectedRuntimeID != "" && runtimeID != expectedRuntimeID {
		retErr = fmt.Errorf("resolved runtime image ID %s does not match expected receipt runtime image ID %s", runtimeID, expectedRuntimeID)
		return retErr
	}
	if receipt != nil {
		if err := verifyLabReceiptRuntimeLabels(runner, receipt); err != nil {
			retErr = err
			return retErr
		}
	}
	repoTagsRaw, err := runLabDockerMust(runner, "inspect runtime image tags", "image", "inspect", "--format", "{{json .RepoTags}}", runtimeID)
	if err != nil {
		retErr = err
		return retErr
	}
	var runtimeTags []string
	if err := json.Unmarshal([]byte(repoTagsRaw), &runtimeTags); err != nil {
		retErr = fmt.Errorf("decode runtime RepoTags: %w", err)
		return retErr
	}
	hasOriginalTag := false
	for _, tag := range runtimeTags {
		if tag != "" {
			hasOriginalTag = true
			break
		}
	}
	if !hasOriginalTag {
		retErr = fmt.Errorf("runtime image must retain at least one existing tag so the temporary immutable binding alias can be removed safely")
		return retErr
	}

	owned = &labOwnedResources{
		invocation:      invocation,
		runtimeID:       runtimeID,
		baseAlias:       "rbee-d08-lab-base-" + strings.ToLower(invocation),
		derivedTag:      "rbee-d08-lab-x11-" + strings.ToLower(invocation),
		containerByName: map[string]string{},
	}
	if !labTagPattern.MatchString(owned.baseAlias) || !labTagPattern.MatchString(owned.derivedTag) {
		retErr = fmt.Errorf("generated lab tag is invalid")
		return retErr
	}
	if err := requireLabTagAbsent(runner, owned.baseAlias, "base alias"); err != nil {
		retErr = err
		return retErr
	}
	if err := requireLabTagAbsent(runner, owned.derivedTag, "derived lab"); err != nil {
		retErr = err
		return retErr
	}

	cleanupAttempted := false
	var cleanupErr error
	runCleanup := func() error {
		if cleanupAttempted {
			return cleanupErr
		}
		cleanupAttempted = true
		cleanupCtx, cancel := context.WithTimeout(context.Background(), labDockerCleanupTimeout)
		defer cancel()
		cleanupErr = owned.cleanupOwned(cleanupCtx, runner)
		return cleanupErr
	}

	result := labQualificationResult{
		runtimeRef:    runtimeRef,
		runtimeID:     runtimeID,
		derivedTag:    owned.derivedTag,
		baseAlias:     owned.baseAlias,
		invocation:    invocation,
		negativeCode:  1,
		driverSum:     driverDigest,
		driverBuild:   driverBuildInfo,
		sourceBinding: verifiedSource != nil,
	}
	if verifiedSource != nil {
		result.verifiedSourceMode = verifiedSource.mode
		result.verifiedSourcePatch = verifiedSource.patchSHA
		result.verifiedSourceManifestSHA = verifiedSource.sourceManifestSHA
		result.verifiedSourceContextSHA = verifiedSource.contextManifestSHA
		result.verifiedSourceFiles = verifiedSource.sourceFiles
		result.verifiedSourceContextFiles = verifiedSource.contextFiles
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

		// Record the alias attempt before the side-effecting tag call so a
		// mutation followed by a CLI error is inspected/reconciled by cleanup.
		owned.aliasAttempted = true
		if _, err := runLabDockerMust(runner, "bind runtime image alias", "tag", runtimeID, owned.baseAlias); err != nil {
			return err
		}
		aliasID, err := runLabDockerMust(runner, "verify base alias", "image", "inspect", "--format", "{{.Id}}", owned.baseAlias)
		if err != nil {
			return err
		}
		if aliasID != runtimeID {
			return fmt.Errorf("base alias resolves to unexpected image ID")
		}

		driverPath := filepath.Join(contextDir, "container-lab-driver")
		if err := os.WriteFile(driverPath, driverBytes, 0o755); err != nil {
			return fmt.Errorf("write lab driver into context: %w", err)
		}
		if err := os.Chmod(driverPath, 0o755); err != nil {
			return fmt.Errorf("set lab driver context mode: %w", err)
		}

		dockerfilePath := filepath.Join(contextDir, "Dockerfile.lab")
		if err := os.WriteFile(dockerfilePath, []byte(fmt.Sprintf(containerLabDockerfile, owned.baseAlias)), 0o600); err != nil {
			return fmt.Errorf("write lab Dockerfile: %w", err)
		}
		derivedIIDFile := filepath.Join(workDir, "derived.iid")
		owned.derivedAttempt = true
		buildLogOut, buildLogErr, buildCode, buildRunErr := runLabDocker(context.Background(), runner,
			"build", "--builder", provenance.BuilderName, "--pull=false", "--platform", "linux/amd64",
			"--iidfile", derivedIIDFile,
			"--label", "rbee.lab.invocation="+invocation,
			"--label", "rbee.lab.runtime_image_id="+runtimeID,
			"-t", owned.derivedTag,
			"-f", dockerfilePath, contextDir,
		)
		buildLog := fmt.Sprintf("derived_build_exit=%d\n", buildCode)
		if buildRunErr != nil {
			buildLog += fmt.Sprintf("derived_build_error=%v\n", buildRunErr)
		}
		buildLog += buildLogOut + buildLogErr
		result.buildLog = buildLog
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
		result.derivedID = derivedID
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
		result.runtimeHashOut = strings.TrimSpace(runtimeHashOut)
		result.derivedHashOut = strings.TrimSpace(derivedHashOut)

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
		result.runtimePackages = runtimePackages
		result.derivedPackages = derivedPackages
		result.additions = additions
		result.derivedPackagesOut = strings.TrimSpace(derivedPackagesOut)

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
		result.positiveOut = positiveOut
		result.negativeCode = negativeCode
		result.negativeCombined = negativeCombined
		_ = positiveErrOut
		_ = negativeErrOut

		if err := runCleanup(); err != nil {
			return fmt.Errorf("cleanup owned lab resources: %w", err)
		}
		return nil
	}

	if err := run(); err != nil {
		if !cleanupAttempted {
			if cleanupErr := runCleanup(); cleanupErr != nil {
				err = fmt.Errorf("%w; cleanup: %v", err, cleanupErr)
			}
		}
		retErr = err
		return retErr
	}

	if claim != nil {
		mode := "ad_hoc_not_release_qualified"
		releaseVerified := false
		expectedField := "unverified"
		receiptLines := []string(nil)
		if receipt != nil {
			mode = "release_qualified"
			releaseVerified = true
			expectedField = receipt.ExpectedRuntimeID
			receiptLines = []string{
				"source_build_manifest=container-manifest.txt",
				"source_build_manifest_sha256=" + receipt.ManifestSHA256,
				"source_base_rev=" + receipt.BaseRev,
				"source_manifest_sha256=" + receipt.SourceManifestSHA,
				"context_manifest_sha256=" + receipt.ContextManifestSHA,
				"candidate_patch_sha256=" + receipt.PatchSHA,
				"source_build_invocation_id=" + receipt.BuildInvocationID,
				"source_image_tag=" + receipt.ImageTag,
				"source_tree_files=" + strconv.Itoa(receipt.SourceTreeFiles),
				"context_files=" + strconv.Itoa(receipt.ContextFiles),
			}
		}
		manifest := fmt.Sprintf("runtime_image=%s\nruntime_image_id=%s\nderived_image=%s\nderived_image_id=%s\nbase_alias=%s\nlab_invocation=%s\nlab_driver_sha256=%s\nqualification_mode=%s\nrelease_receipt_verified=%t\nexpected_runtime_image_id=%s\nverified_source_binding=%t\ncleanup_verified=true\n",
			result.runtimeRef, result.runtimeID, result.derivedTag, result.derivedID, result.baseAlias, result.invocation, result.driverSum,
			mode, releaseVerified, expectedField, result.sourceBinding)
		if result.sourceBinding {
			manifest += fmt.Sprintf("verified_source_mode=%s\nverified_source_snapshot_manifest_sha256=%s\nverified_source_context_manifest_sha256=%s\nverified_source_tree_files=%d\nverified_context_files=%d\nverified_candidate_patch_sha256=%s\n",
				result.verifiedSourceMode, result.verifiedSourceManifestSHA, result.verifiedSourceContextSHA,
				result.verifiedSourceFiles, result.verifiedSourceContextFiles, result.verifiedSourcePatch)
		}
		manifest += strings.Join(formatLabDriverBuildInfo(result.driverBuild), "\n") + "\n"
		manifest += strings.Join(receiptLines, "\n")
		if len(receiptLines) > 0 {
			manifest += "\n"
		}
		manifest += strings.Join(provenance.manifestLines(), "\n") + "\n"
		manifest += fmt.Sprintf("runtime_binary_hashes:\n%s\nderived_binary_hashes:\n%s\nruntime_package_count=%d\nderived_package_count=%d\nderived_packages_added_count=%d\nruntime_packages_unchanged=true\nfixture_packages_pinned=true\nbase_alias_verified=true\nderived_tag_bound_to_id=true\nruntime_binary_hash_equal=true\n",
			result.runtimeHashOut, result.derivedHashOut, len(result.runtimePackages), len(result.derivedPackages), len(result.additions))

		runtimeNames := make([]string, 0, len(result.runtimePackages))
		for name := range result.runtimePackages {
			runtimeNames = append(runtimeNames, name)
		}
		sort.Strings(runtimeNames)
		runtimePackageLines := make([]string, 0, len(runtimeNames))
		for _, name := range runtimeNames {
			runtimePackageLines = append(runtimePackageLines, result.runtimePackages[name])
		}

		var written []string
		writeEvidence := func(name, content string) error {
			if err := claim.writeExclusive(name, content); err != nil {
				claim.removeOwnedFiles(written...)
				return err
			}
			written = append(written, name)
			return nil
		}
		files := []struct{ name, content string }{
			{"derived-build.log", result.buildLog},
			{"runtime-packages.txt", strings.Join(runtimePackageLines, "\n") + "\n"},
			{"derived-packages.txt", result.derivedPackagesOut + "\n"},
			{"derived-packages-added.txt", strings.Join(result.additions, "\n") + "\n"},
			{"run-container-native.log", result.positiveOut},
			{"run-negative-startup.log", fmt.Sprintf("exit=%d output=%q\n", result.negativeCode, result.negativeCombined)},
		}
		if receipt != nil {
			binding := "source_build_manifest_sha256=" + receipt.ManifestSHA256 + "\n" +
				"expected_runtime_image_id=" + receipt.ExpectedRuntimeID + "\n" +
				"runtime_image_id=" + result.runtimeID + "\n" +
				"source_base_rev=" + receipt.BaseRev + "\n" +
				"build_mode=" + receipt.Fields["build_mode"] + "\n" +
				"candidate_patch_sha256=" + receipt.PatchSHA + "\n" +
				"source_manifest_sha256=" + receipt.SourceManifestSHA + "\n" +
				"context_manifest_sha256=" + receipt.ContextManifestSHA + "\n" +
				"verified_source_snapshot_manifest_sha256=" + result.verifiedSourceManifestSHA + "\n" +
				"verified_source_context_manifest_sha256=" + result.verifiedSourceContextSHA + "\n" +
				"verified_source_mode=" + result.verifiedSourceMode + "\n" +
				"verified_source_tree_files=" + strconv.Itoa(result.verifiedSourceFiles) + "\n" +
				"verified_context_files=" + strconv.Itoa(result.verifiedSourceContextFiles) + "\n" +
				"verified_candidate_patch_sha256=" + result.verifiedSourcePatch + "\n" +
				"build_invocation_id=" + receipt.BuildInvocationID + "\n" +
				strings.Join(formatLabDriverBuildInfo(result.driverBuild), "\n") + "\n" +
				"verified=true\n"
			files = append(files, struct{ name, content string }{"source-receipt-binding.txt", binding})
		}
		for _, file := range files {
			if err := writeEvidence(file.name, file.content); err != nil {
				retErr = fmt.Errorf("publish lab evidence %s: %w", file.name, err)
				return retErr
			}
		}
		if err := writeEvidence("derived-image-manifest.txt", manifest); err != nil {
			retErr = fmt.Errorf("publish lab evidence summary: %w", err)
			return retErr
		}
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
	sourceManifest := strings.TrimSpace(os.Getenv("RBEE_CONTAINER_LAB_SOURCE_MANIFEST"))
	expectedRuntimeID := strings.TrimSpace(os.Getenv("RBEE_CONTAINER_LAB_RUNTIME_IMAGE_ID"))
	candidatePatch := strings.TrimSpace(os.Getenv("RBEE_CONTAINER_LAB_CANDIDATE_PATCH"))
	if err := runContainerLabQualificationWithOptions(labRepoRoot(t), containerLabOptions{
		RuntimeRef:        runtimeImage,
		EvidenceDir:       evidenceDir,
		SourceManifest:    sourceManifest,
		ExpectedRuntimeID: expectedRuntimeID,
		CandidatePatch:    candidatePatch,
	}, execContainerLabDocker{}); err != nil {
		t.Fatal(err)
	}
}
