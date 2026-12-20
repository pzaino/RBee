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

package deployment

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var d12RealImageIDPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func d12RealDocker(args ...string) (string, string, int) {
	cmd := exec.Command("docker", args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			return stdout.String(), stderr.String(), -1
		}
	}
	return stdout.String(), stderr.String(), code
}

// TestD12RealInventoryContainerSmoke is an opt-in normal real-Docker smoke of
// the exact create -> ownership inspect -> ordinary rm -> confirmed-absence
// contract used by the disposable inventory container. It performs no
// ambiguous daemon fault injection and only removes a fully verified owned
// non-started container.
func TestD12RealInventoryContainerSmoke(t *testing.T) {
	if os.Getenv("RBEE_D12_REAL_INVENTORY_TEST") != "1" {
		t.Skip("set RBEE_D12_REAL_INVENTORY_TEST=1 with RBEE_D12_REAL_INVENTORY_IMAGE_ID for real Docker inventory smoke")
	}
	for _, selector := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "BUILDX_BUILDER", "BUILDKIT_HOST", "BUILDX_CONFIG", "DOCKER_CONFIG", "DOCKER_BUILDKIT"} {
		if strings.TrimSpace(os.Getenv(selector)) != "" {
			t.Fatalf("real inventory smoke requires cleared default-local Docker selectors; %s is set", selector)
		}
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("BLOCKED: docker is required: %v", err)
	}
	imageID := strings.TrimSpace(os.Getenv("RBEE_D12_REAL_INVENTORY_IMAGE_ID"))
	if !d12RealImageIDPattern.MatchString(imageID) {
		t.Fatalf("RBEE_D12_REAL_INVENTORY_IMAGE_ID must be a full immutable sha256 image ID")
	}
	out, errOut, code := d12RealDocker("image", "inspect", "--format", "{{.Id}}", imageID)
	if code != 0 || strings.TrimSpace(out) != imageID {
		t.Fatalf("immutable image %s unavailable for real smoke: code=%d stdout=%q stderr=%q", imageID, code, strings.TrimSpace(out), strings.TrimSpace(errOut))
	}
	nonce := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	name := "rbee-d12-real-smoke-" + nonce
	invocation := "d12-real-invocation-" + nonce
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("restrict cidfile directory: %v", err)
	}
	cidfile := filepath.Join(dir, "inspect-container.cid")
	format := "{{.Id}}\n{{.Name}}\n{{.Image}}\n{{index .Config.Labels \"rbee.container.invocation\"}}\n{{.State.Status}}\n{{.State.Running}}"
	verifyOwn := func(target, expectedID string) (string, bool) {
		out, _, code := d12RealDocker("container", "inspect", "--format", format, target)
		if code != 0 {
			return "", false
		}
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		if len(lines) != 6 {
			return "", false
		}
		if lines[0] != expectedID || lines[1] != "/"+name || lines[2] != imageID || lines[3] != invocation || lines[4] != "created" || lines[5] != "false" {
			return strings.Join(lines, "|"), false
		}
		return lines[0], true
	}

	// Pre-create name must be confirmed absent.
	_, preErr, preCode := d12RealDocker("container", "inspect", "--format", "{{.Id}}", name)
	if preCode != 1 || !strings.HasPrefix(preErr, "Error response from daemon: No such container:") {
		t.Fatalf("pre-existing or unconfirmed target name %s: code=%d stderr=%q", name, preCode, strings.TrimSpace(preErr))
	}
	out, errOut, code = d12RealDocker("create", "--name", name, "--label", "rbee.container.invocation="+invocation, "--cidfile", cidfile, "--network", "none", imageID)
	if code != 0 {
		t.Fatalf("real disposable inventory create failed: code=%d stdout=%q stderr=%q", code, strings.TrimSpace(out), strings.TrimSpace(errOut))
	}
	createdID := strings.TrimSpace(out)
	if !d12ContainerIDPattern.MatchString(createdID) {
		t.Fatalf("real create returned non-canonical container ID %q", createdID)
	}
	verified := false
	removed := false
	t.Cleanup(func() {
		if removed || !verified {
			return
		}
		if currentID, ok := verifyOwn(name, createdID); ok {
			if _, _, rmCode := d12RealDocker("rm", currentID); rmCode != 0 {
				t.Logf("real inventory cleanup could not remove verified container %s; retained for review", currentID)
			}
		}
	})
	cidData, err := os.ReadFile(cidfile)
	if err != nil {
		t.Fatalf("read private cidfile: %v", err)
	}
	if strings.TrimSpace(string(cidData)) != createdID {
		t.Fatalf("private cidfile ID %q does not match returned ID %s", strings.TrimSpace(string(cidData)), createdID)
	}
	if got, ok := verifyOwn(name, createdID); !ok {
		t.Fatalf("real owned container ownership verification failed by name: %q", got)
	}
	if got, ok := verifyOwn(createdID, createdID); !ok {
		t.Fatalf("real owned container ownership verification failed by ID: %q", got)
	}
	verified = true
	out, errOut, code = d12RealDocker("rm", createdID)
	if code != 0 {
		t.Fatalf("ordinary real container remove failed: code=%d stdout=%q stderr=%q", code, strings.TrimSpace(out), strings.TrimSpace(errOut))
	}
	removed = true
	for _, target := range []string{name, createdID} {
		_, errOut, code = d12RealDocker("container", "inspect", "--format", "{{.Id}}", target)
		if code != 1 || !strings.HasPrefix(errOut, "Error response from daemon: No such container:") {
			t.Fatalf("real inventory absence not confirmed for %s: code=%d stderr=%q", target, code, strings.TrimSpace(errOut))
		}
	}
	t.Logf("real Docker inventory smoke verified name=%s label=%s image=%s container=%s created-never-started and removed with confirmed absence", name, invocation, imageID, createdID)
}
