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
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func parseDeployINI(t *testing.T, content string) map[string]map[string]string {
	t.Helper()
	result := map[string]map[string]string{}
	section := ""
	for lineNo, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			if section == "" {
				t.Fatalf("line %d has an empty section name", lineNo+1)
			}
			if _, exists := result[section]; exists {
				t.Fatalf("line %d duplicates section [%s]", lineNo+1, section)
			}
			result[section] = map[string]string{}
			continue
		}
		if section == "" {
			t.Fatalf("line %d has a key outside a section", lineNo+1)
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("line %d is not key=value: %q", lineNo+1, line)
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" {
			t.Fatalf("line %d has an empty key", lineNo+1)
		}
		if _, exists := result[section][key]; exists {
			t.Fatalf("line %d duplicates [%s] key %s", lineNo+1, section, key)
		}
		result[section][key] = value
	}
	return result
}

func requireINIAssignment(t *testing.T, doc map[string]map[string]string, section, key, want string) {
	t.Helper()
	values, ok := doc[section]
	if !ok {
		t.Fatalf("missing supervisor section [%s]", section)
	}
	got, ok := values[key]
	if !ok {
		t.Fatalf("missing supervisor key [%s] %s", section, key)
	}
	if got != want {
		t.Fatalf("supervisor [%s] %s = %q, want %q", section, key, got, want)
	}
}

func TestDeploySupervisorExampleSecurityPolicy(t *testing.T) {
	root := deploymentTestRepoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "deploy", "supervisord-rbee.conf.example"))
	if err != nil {
		t.Fatalf("read supervisor example: %v", err)
	}
	doc := parseDeployINI(t, string(data))

	if _, exists := doc["inet_http_server"]; exists {
		t.Fatal("supervisor example exposes an inet HTTP control endpoint")
	}
	requireINIAssignment(t, doc, "unix_http_server", "file", "/run/rbee/supervisor.sock")
	requireINIAssignment(t, doc, "unix_http_server", "chmod", "0700")
	requireINIAssignment(t, doc, "supervisorctl", "serverurl", "unix:///run/rbee/supervisor.sock")
	requireINIAssignment(t, doc, "rpcinterface:supervisor", "supervisor.rpcinterface_factory", "supervisor.rpcinterface:make_main_rpcinterface")

	programs := 0
	for section := range doc {
		if strings.HasPrefix(section, "program:") {
			programs++
		}
	}
	if programs != 1 {
		t.Fatalf("supervisor example has %d program sections, want exactly one isolated RBee process", programs)
	}
	for _, expected := range []struct{ key, want string }{
		{"command", "/opt/rbee/bin/rbee-deploy launch -binary /opt/rbee/bin/rbee -config /etc/rbee/rbee/config.json -lock-dir /run/rbee/locks -display :99"},
		{"directory", "/opt/rbee"},
		{"user", "rbee"},
		{"autostart", "false"},
		{"autorestart", "false"},
		{"startretries", "0"},
		{"startsecs", "2"},
		{"stopsignal", "TERM"},
		{"stopwaitsecs", "45"},
		{"stopasgroup", "false"},
		{"killasgroup", "false"},
		{"priority", "999"},
		{"stdout_logfile", "/var/log/rbee/rbee.log"},
		{"stdout_logfile_maxbytes", "5MB"},
		{"stdout_logfile_backups", "3"},
		{"redirect_stderr", "true"},
	} {
		requireINIAssignment(t, doc, "program:rbee", expected.key, expected.want)
	}
	requireINIAssignment(t, doc, "supervisord", "logfile", "/var/log/rbee/supervisord.log")
	requireINIAssignment(t, doc, "supervisord", "logfile_maxbytes", "10MB")
	requireINIAssignment(t, doc, "supervisord", "logfile_backups", "3")
	requireINIAssignment(t, doc, "supervisord", "childlogdir", "/var/log/rbee")
	requireINIAssignment(t, doc, "supervisord", "umask", "077")

	environment := doc["program:rbee"]["environment"]
	entries := strings.Split(environment, ",")
	seen := map[string]bool{}
	for _, entry := range entries {
		key, value, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok || key == "" || value == "" {
			t.Fatalf("invalid program environment entry %q", entry)
		}
		if key != "DISPLAY" && key != "XAUTHORITY" {
			t.Fatalf("program environment includes unexpected variable %q", key)
		}
		seen[key] = true
	}
	if !seen["DISPLAY"] || !seen["XAUTHORITY"] {
		t.Fatalf("program environment = %q, want DISPLAY and XAUTHORITY", environment)
	}
	command := doc["program:rbee"]["command"]
	if strings.Contains(command, "while true") || strings.Contains(strings.ToLower(command), "token") ||
		strings.Contains(strings.ToLower(command), "credentials") || strings.Contains(strings.ToLower(command), "xauthority") {
		t.Fatalf("supervisor program command contains an unbounded loop or credential-looking value: %q", command)
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "#") {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.Contains(lower, "while true") || strings.Contains(lower, "token=") || strings.Contains(lower, "credentials=") {
			t.Fatalf("supervisor active configuration contains forbidden value %q", trimmed)
		}
	}
}

func TestDeployDockerfileAndScriptSecurityPolicy(t *testing.T) {
	root := deploymentTestRepoRoot(t)
	dockerfile, err := os.ReadFile(filepath.Join(root, "deploy", "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	text := string(dockerfile)
	digestPattern := regexp.MustCompile(`alpine@sha256:[0-9a-f]{64}`)
	digests := digestPattern.FindAllString(text, -1)
	if len(digests) < 2 {
		t.Fatalf("Dockerfile has %d immutable alpine digest references, want at least 2", len(digests))
	}
	for _, required := range []string{
		"ARG BASE_IMAGE=alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b",
		"ARG RUNTIME_IMAGE=alpine@sha256:0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b",
		"FROM ${BASE_IMAGE} AS build",
		"FROM ${RUNTIME_IMAGE} AS runtime",
		"GO_TARBALL_URL=https://go.dev/dl/go1.26.12.linux-amd64.tar.gz",
		"GO_TARBALL_SHA256=625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f",
		`test "$(go env GOVERSION)" = "go1.26.12"`,
		"GOTOOLCHAIN=local",
		"GOWORK=off",
		"GOENV=off",
		"GOPROXY=https://proxy.golang.org",
		"GOSUMDB=sum.golang.org",
		"CGO_ENABLED=1",
		"gcc=15.2.0-r5",
		"musl-dev=1.2.6-r3",
		"libx11-dev=1.8.14-r0",
		"libxtst-dev=1.2.6-r0",
		"ca-certificates=20261020-r0",
		"musl=1.2.6-r3",
		"libx11=1.8.14-r0",
		"libxtst=1.2.6-r0",
		"libxext=1.3.7-r0",
		"libxcb=1.17.0-r2",
		"USER 10001:10001",
		"STOPSIGNAL SIGTERM",
		"ENTRYPOINT [\"/opt/rbee/bin/rbee-deploy\"]",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("Dockerfile missing required policy element %q", required)
		}
	}
	for _, forbidden := range []string{"\nEXPOSE ", " --privileged", "COPY . ", "COPY ./ ", "curl -k", "--insecure", "Xauthority", "credentials.json", "d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc", "gcc=13.2.1_git20240309-r1", "libx11=1.8.9-r1"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("Dockerfile contains forbidden pattern %q", forbidden)
		}
	}
	runtimeStage := text[strings.Index(text, "FROM ${RUNTIME_IMAGE} AS runtime"):]
	if strings.Contains(runtimeStage, "gcc") || strings.Contains(runtimeStage, "go build") || strings.Contains(runtimeStage, "wget") || strings.Contains(runtimeStage, "curl") {
		t.Fatal("runtime stage contains build toolchain or network download tooling")
	}

	for _, script := range []string{"build.sh", "build-container.sh", "provision-lab.sh", "snapshot.sh"} {
		path := filepath.Join(root, "deploy", script)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", script, err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("%s is not executable", script)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", script, err)
		}
		content := string(data)
		if !strings.HasPrefix(content, "#!/usr/bin/env bash\n") {
			t.Fatalf("%s does not start with a bash shebang", script)
		}
		header := content
		if len(header) > 512 {
			header = header[:512]
		}
		if script != "snapshot.sh" && !strings.Contains(header, "\nset -euo pipefail\n") {
			t.Fatalf("%s does not enable strict bash mode", script)
		}
		for _, forbidden := range []string{"curl -k", "--insecure", "xhost +", "setenforce 0"} {
			if strings.Contains(content, forbidden) {
				t.Fatalf("%s contains forbidden pattern %q", script, forbidden)
			}
		}
	}

	for script, required := range map[string][]string{
		"build.sh":           {"source \"${script_dir}/snapshot.sh\"", "snapshot_prepare", "GOWORK=off", "GOENV=off", "GOPROXY=off", "GOTOOLCHAIN=local", "CGO_ENABLED=1", "GOAMD64=v1", "unset CGO_CFLAGS CGO_CPPFLAGS", "GOTMPDIR", "verify_native_artifact", "readelf", "cc_sha256"},
		"build-container.sh": {"source \"${script_dir}/snapshot.sh\"", "snapshot_prepare", "snapshot_copy_context", "0f49f331d9212aff11b932863be4eb01cdf962969aa86dab7d1ee21ac6f5f52b", "--pull=false", "linux/amd64"},
		"snapshot.sh":        {"snapshot_git_object", "ls-tree -r -z", "cat-file blob", "apply --cached --whitespace=nowarn", "--no-replace-objects", "core.attributesFile=/dev/null", "snapshot_materialize_tree", "snapshot_validate_tree", "snapshot_write_manifest"},
	} {
		data, err := os.ReadFile(filepath.Join(root, "deploy", script))
		if err != nil {
			t.Fatalf("read %s: %v", script, err)
		}
		for _, needle := range required {
			if !strings.Contains(string(data), needle) {
				t.Fatalf("%s missing required provenance guard %q", script, needle)
			}
		}
		if script == "snapshot.sh" && strings.Contains(string(data), "archive --format=tar") {
			t.Fatal("snapshot.sh must not materialise sources through export-attribute-sensitive git archive")
		}
	}

	lock, err := os.ReadFile(filepath.Join(root, "deploy", "container-package-lock.txt"))
	if err != nil {
		t.Fatalf("read package lock: %v", err)
	}
	lockText := string(lock)
	for _, marker := range []string{"# build-packages\n", "# runtime-packages\n"} {
		if !strings.Contains(lockText, marker) {
			t.Fatalf("package lock missing marker %q", marker)
		}
	}
	for _, required := range []string{"gcc-15.2.0-r5\n", "musl-dev-1.2.6-r3\n", "libx11-dev-1.8.14-r0\n", "libx11-1.8.14-r0\n", "libxtst-1.2.6-r0\n", "libxext-1.3.7-r0\n", "musl-1.2.6-r3\n"} {
		if !strings.Contains(lockText, required) {
			t.Fatalf("package lock does not pin %q", strings.TrimSpace(required))
		}
	}
	for _, stale := range []string{"gcc-13.2.1", "libx11-1.8.9", "libxtst-1.2.4", "musl-1.2.5"} {
		if strings.Contains(lockText, stale) {
			t.Fatalf("package lock contains stale Alpine 3.20 package %q", stale)
		}
	}
}
