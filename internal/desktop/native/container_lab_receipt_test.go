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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	labDockerCommandTimeout   = 5 * time.Minute
	labDockerCleanupTimeout   = 45 * time.Second
	labDockerOutputLimit      = 128 * 1024
	labDriverBuildTimeout     = 2 * time.Minute
	labDriverBuildOutputLimit = 128 * 1024
	labReceiptMaxBytes        = 1 << 20
	labEvidenceMaxBytes       = 64 << 20
)

var (
	labVersionPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	labBuildkitVersionPat = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+([._+-][A-Za-z0-9]+)*$`)
	labHex40Pattern       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	labHex64Pattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	labReceiptKeyPattern  = regexp.MustCompile(`^[a-z0-9_.]+$`)
	labDigestPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*@sha256:[0-9a-f]{64}$`)
	labTreePathPattern    = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	labSafeTokenPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	labTreeManifestHeader = "# rbee-tree-manifest-v1 mode sha256 path"
	labDockerSelectorVars = []string{"DOCKER_HOST", "DOCKER_CONTEXT", "BUILDX_BUILDER", "BUILDKIT_HOST", "BUILDX_CONFIG", "DOCKER_CONFIG", "DOCKER_BUILDKIT"}
	labEvidenceHashMap    = []struct {
		file  string
		field string
	}{
		{"source-manifest.txt", "source_manifest_sha256"},
		{"context-manifest.txt", "context_manifest_sha256"},
		{"image-config.json", "image_config_sha256"},
		{"image-inspect.json", "image_inspect_sha256"},
		{"image-history.json", "image_history_sha256"},
		{"rootfs-inventory.txt", "rootfs_inventory_sha256"},
		{"build-stage.log", "build_stage_log_sha256"},
		{"runtime-stage.log", "runtime_stage_log_sha256"},
		{"build-repositories.txt", "build_repositories_sha256"},
		{"runtime-repositories.txt", "runtime_repositories_sha256"},
		{"build-packages.txt", "build_packages_sha256"},
		{"runtime-packages.txt", "runtime_packages_sha256"},
		{"smoke.log", "smoke_log_sha256"},
		{"smoke-failclosed.log", "smoke_failclosed_log_sha256"},
		{"smoke-config-failclosed.log", "smoke_config_failclosed_log_sha256"},
		{"smoke-profile-failclosed.log", "smoke_profile_failclosed_log_sha256"},
	}
)

type labDockerBackendProvenance struct {
	Context         string
	ClientVersion   string
	ServerVersion   string
	BuildxVersion   string
	BuilderName     string
	BuilderDriver   string
	BuilderEndpoint string
	BuilderStatus   string
	BuilderBuildKit string
}

func (p labDockerBackendProvenance) manifestLines() []string {
	return []string{
		"docker_backend_model=default-local-docker-driver",
		"docker_context=" + p.Context,
		"docker_client_version=" + p.ClientVersion,
		"docker_server_version=" + p.ServerVersion,
		"docker_buildx_version=" + p.BuildxVersion,
		"docker_builder_name=" + p.BuilderName,
		"docker_builder_driver=" + p.BuilderDriver,
		"docker_builder_endpoint=" + p.BuilderEndpoint,
		"docker_builder_buildkit_version=" + p.BuilderBuildKit,
	}
}

func parseLabDockerBuilderInspect(output string) (name, driver, endpoint, status, buildkit string, nodeCount int) {
	inNodes := false
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Nodes:") {
			inNodes = true
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "Name:":
			if inNodes {
				nodeCount++
			} else if name == "" {
				name = fields[1]
			}
		case "Driver:":
			if driver == "" {
				driver = fields[1]
			}
		case "Endpoint:":
			if endpoint == "" {
				endpoint = fields[1]
			}
		case "Status:":
			if status == "" {
				status = fields[1]
			}
		case "BuildKit":
			if len(fields) >= 3 && fields[1] == "version:" && buildkit == "" {
				buildkit = fields[2]
			}
		}
	}
	return name, driver, endpoint, status, buildkit, nodeCount
}

func verifyLabDockerBackend(runner containerLabDocker) (labDockerBackendProvenance, error) {
	var prov labDockerBackendProvenance
	for _, name := range labDockerSelectorVars {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return prov, fmt.Errorf("%s is not supported: the qualification requires the default local Docker daemon and builder", name)
		}
	}
	ctx := context.Background()
	contextName, err := runLabDockerMustContext(ctx, runner, "active Docker context", "context", "show")
	if err != nil {
		return prov, err
	}
	if contextName != "default" {
		return prov, fmt.Errorf("unsupported Docker context %q: use the default local Docker daemon", boundedLabText(contextName, 64))
	}
	prov.Context = contextName

	clientVersion, err := runLabDockerMustContext(ctx, runner, "Docker client version", "version", "--format", "{{.Client.Version}}")
	if err != nil {
		return prov, err
	}
	if !labVersionPattern.MatchString(clientVersion) {
		return prov, fmt.Errorf("invalid Docker client version reported by CLI")
	}
	prov.ClientVersion = clientVersion

	serverVersion, err := runLabDockerMustContext(ctx, runner, "local Docker server version", "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return prov, err
	}
	if !labVersionPattern.MatchString(serverVersion) {
		return prov, fmt.Errorf("invalid Docker server version reported by CLI")
	}
	prov.ServerVersion = serverVersion

	buildxRaw, err := runLabDockerMustContext(ctx, runner, "Docker buildx version", "buildx", "version")
	if err != nil {
		return prov, err
	}
	fields := strings.Fields(buildxRaw)
	if len(fields) == 0 {
		return prov, fmt.Errorf("Docker buildx version output is empty")
	}
	buildxVersion := fields[len(fields)-1]
	if !labVersionPattern.MatchString(buildxVersion) {
		return prov, fmt.Errorf("invalid Docker buildx version reported by CLI")
	}
	prov.BuildxVersion = buildxVersion

	builderOut, err := runLabDockerRawContext(ctx, runner, "effective Docker builder", "buildx", "inspect")
	if err != nil {
		return prov, err
	}
	name, driver, endpoint, status, buildkit, nodeCount := parseLabDockerBuilderInspect(builderOut)
	if name != "default" {
		return prov, fmt.Errorf("unsupported effective Docker builder %q: use the default local builder", boundedLabText(name, 64))
	}
	if driver != "docker" {
		return prov, fmt.Errorf("unsupported Docker builder driver %q: only the local docker driver is supported", boundedLabText(driver, 64))
	}
	if endpoint != "default" {
		return prov, fmt.Errorf("unsupported Docker builder endpoint %q: only the default local endpoint is supported", boundedLabText(endpoint, 128))
	}
	if nodeCount != 1 {
		return prov, fmt.Errorf("unsupported Docker builder node count %d: expected one local node", nodeCount)
	}
	if status != "running" {
		return prov, fmt.Errorf("Docker builder status %q is not running", boundedLabText(status, 64))
	}
	if !labBuildkitVersionPat.MatchString(buildkit) {
		return prov, fmt.Errorf("invalid Docker builder BuildKit version %q", boundedLabText(buildkit, 64))
	}
	prov.BuilderName = name
	prov.BuilderDriver = driver
	prov.BuilderEndpoint = endpoint
	prov.BuilderStatus = status
	prov.BuilderBuildKit = buildkit
	return prov, nil
}

func readRegularLabFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", filepath.Base(path), err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s must not be a symlink", filepath.Base(path))
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", filepath.Base(path))
	}
	if info.Size() < 0 || info.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds the bounded size limit", filepath.Base(path))
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds the bounded size limit", filepath.Base(path))
	}
	return data, nil
}

func hashLabRegularFile(path string, maxBytes int64) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", filepath.Base(path), err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s must not be a symlink", filepath.Base(path))
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s must be a regular file", filepath.Base(path))
	}
	if info.Size() < 0 || info.Size() > maxBytes {
		return "", fmt.Errorf("%s exceeds the bounded size limit", filepath.Base(path))
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(file, maxBytes+1)); err != nil {
		return "", fmt.Errorf("hash %s: %w", filepath.Base(path), err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

type labSourceReceipt struct {
	ManifestPath       string
	ManifestSHA256     string
	Fields             map[string]string
	RuntimeImageID     string
	ImageTag           string
	BaseRev            string
	SourceManifestSHA  string
	ContextManifestSHA string
	PatchSHA           string
	BuildInvocationID  string
	BaseImage          string
	SourceTreeFiles    int
	ContextFiles       int
	ExpectedRuntimeID  string
}

func parseLabReceiptFields(data []byte) (map[string]string, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("source build receipt is empty")
	}
	if strings.ContainsRune(string(data), '\r') || strings.ContainsRune(string(data), '\x00') {
		return nil, fmt.Errorf("source build receipt contains unsupported control characters")
	}
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return nil, fmt.Errorf("source build receipt is empty")
	}
	fields := map[string]string{}
	for lineNo, line := range strings.Split(text, "\n") {
		if line == "" {
			return nil, fmt.Errorf("source build receipt line %d is empty", lineNo+1)
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("source build receipt line %d is malformed", lineNo+1)
		}
		if !labReceiptKeyPattern.MatchString(key) {
			return nil, fmt.Errorf("source build receipt line %d has an invalid key", lineNo+1)
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("source build receipt contains duplicate key %q", key)
		}
		if len(value) > 4096 || strings.ContainsAny(value, "\n\r\x00") {
			return nil, fmt.Errorf("source build receipt key %q has an invalid value", key)
		}
		fields[key] = value
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("source build receipt contains no fields")
	}
	return fields, nil
}

func validateLabTreeManifest(name string, data []byte, expectedEntries int) error {
	if len(data) == 0 {
		return fmt.Errorf("%s is empty", name)
	}
	if strings.ContainsRune(string(data), '\r') {
		return fmt.Errorf("%s contains unsupported control characters", name)
	}
	text := strings.TrimSuffix(string(data), "\n")
	lines := strings.Split(text, "\n")
	if len(lines) != expectedEntries+1 {
		return fmt.Errorf("%s entry count %d does not match receipt count %d", name, len(lines)-1, expectedEntries)
	}
	if lines[0] != labTreeManifestHeader {
		return fmt.Errorf("%s has an unexpected header", name)
	}
	for i, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return fmt.Errorf("%s entry %d is malformed", name, i+1)
		}
		if fields[0] != "644" && fields[0] != "755" {
			return fmt.Errorf("%s entry %d has unsupported mode", name, i+1)
		}
		if !labHex64Pattern.MatchString(fields[1]) {
			return fmt.Errorf("%s entry %d has malformed hash", name, i+1)
		}
		path := fields[2]
		if !labTreePathPattern.MatchString(path) || strings.HasPrefix(path, "/") || strings.Contains(path, "..") || strings.Contains(path, "//") {
			return fmt.Errorf("%s entry %d has unsafe path", name, i+1)
		}
	}
	return nil
}

func parseLabPackageLock(data []byte) (build, runtimePackages []string, err error) {
	const buildMarker = "# build-packages"
	const runtimeMarker = "# runtime-packages"
	section := ""
	for _, rawLine := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		switch line {
		case buildMarker:
			if section != "" {
				return nil, nil, fmt.Errorf("package lock has duplicate or misplaced build section")
			}
			section = "build"
			continue
		case runtimeMarker:
			if section == "runtime" {
				return nil, nil, fmt.Errorf("package lock has duplicate runtime section")
			}
			section = "runtime"
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		switch section {
		case "build":
			build = append(build, line)
		case "runtime":
			runtimePackages = append(runtimePackages, line)
		default:
			return nil, nil, fmt.Errorf("package lock contains a line outside a section")
		}
	}
	if len(build) == 0 || len(runtimePackages) == 0 {
		return nil, nil, fmt.Errorf("package lock is missing a package section")
	}
	return build, runtimePackages, nil
}

func validateLabSourceReceipt(repoRoot, manifestPath, expectedRuntimeID, runtimeRef string) (*labSourceReceipt, error) {
	manifestPath = strings.TrimSpace(manifestPath)
	if manifestPath == "" {
		return nil, fmt.Errorf("source build manifest path is required for release-qualified evidence")
	}
	absolutePath, err := filepath.Abs(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("resolve source build manifest path: %w", err)
	}
	if filepath.Base(absolutePath) != "container-manifest.txt" {
		return nil, fmt.Errorf("release-qualified evidence requires container-manifest.txt")
	}
	if _, err := os.Lstat(absolutePath); err != nil {
		return nil, fmt.Errorf("source build manifest is unavailable: %w", err)
	}
	raw, err := readRegularLabFile(absolutePath, labReceiptMaxBytes)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	fields, err := parseLabReceiptFields(raw)
	if err != nil {
		return nil, err
	}
	require := func(key string) (string, error) {
		value, ok := fields[key]
		if !ok || value == "" {
			return "", fmt.Errorf("source build receipt is missing required field %q", key)
		}
		return value, nil
	}
	requireExact := func(key, want string) error {
		value, err := require(key)
		if err != nil {
			return err
		}
		if value != want {
			return fmt.Errorf("source build receipt %s = %q, want %q", key, boundedLabText(value, 96), want)
		}
		return nil
	}
	match := func(key, pattern, label string) (string, error) {
		value, err := require(key)
		if err != nil {
			return "", err
		}
		if !regexp.MustCompile(pattern).MatchString(value) {
			return "", fmt.Errorf("source build receipt %s has invalid %s", key, label)
		}
		return value, nil
	}
	positiveInt := func(key string) (int, error) {
		value, err := require(key)
		if err != nil {
			return 0, err
		}
		n, convErr := strconv.Atoi(value)
		if convErr != nil || n < 1 {
			return 0, fmt.Errorf("source build receipt %s must be a positive integer", key)
		}
		return n, nil
	}

	if err := requireExact("schema_version", "5"); err != nil {
		return nil, err
	}
	receipt := &labSourceReceipt{ManifestPath: absolutePath, ManifestSHA256: hex.EncodeToString(sum[:]), Fields: fields}
	if receipt.BaseRev, err = match("source_base_rev", `^[0-9a-f]{40}$`, "source revision"); err != nil {
		return nil, err
	}
	buildMode, err := require("build_mode")
	if err != nil {
		return nil, err
	}
	if receipt.PatchSHA, err = require("candidate_patch_sha256"); err != nil {
		return nil, err
	}
	switch buildMode {
	case "release-clean":
		if receipt.PatchSHA != "none" {
			return nil, fmt.Errorf("release-clean source receipt must record candidate_patch_sha256=none")
		}
	case "candidate-snapshot":
		if !labHex64Pattern.MatchString(receipt.PatchSHA) {
			return nil, fmt.Errorf("candidate-snapshot source receipt has invalid candidate patch hash")
		}
	default:
		return nil, fmt.Errorf("source build receipt has unsupported build_mode %q", boundedLabText(buildMode, 64))
	}
	if receipt.SourceManifestSHA, err = match("source_manifest_sha256", `^[0-9a-f]{64}$`, "source manifest hash"); err != nil {
		return nil, err
	}
	if receipt.ContextManifestSHA, err = match("context_manifest_sha256", `^[0-9a-f]{64}$`, "context manifest hash"); err != nil {
		return nil, err
	}
	if receipt.SourceTreeFiles, err = positiveInt("source_tree_files"); err != nil {
		return nil, err
	}
	if receipt.ContextFiles, err = positiveInt("context_files"); err != nil {
		return nil, err
	}
	if receipt.BaseImage, err = match("base_image", `^[a-z0-9][a-z0-9._/-]*@sha256:[0-9a-f]{64}$`, "base image digest"); err != nil {
		return nil, err
	}
	if _, err = match("runtime_image", `^[a-z0-9][a-z0-9._/-]*@sha256:[0-9a-f]{64}$`, "runtime base image digest"); err != nil {
		return nil, err
	}
	if err = requireExact("base_image_platform", "linux/amd64"); err != nil {
		return nil, err
	}
	if _, err = match("base_image_release", `^[A-Za-z0-9][A-Za-z0-9._+-]*$`, "base image release"); err != nil {
		return nil, err
	}
	if _, err = match("base_image_id", `^sha256:[0-9a-f]{64}$`, "base image ID"); err != nil {
		return nil, err
	}
	if _, err = match("runtime_base_image_id", `^sha256:[0-9a-f]{64}$`, "runtime base image ID"); err != nil {
		return nil, err
	}
	stageID, err := match("build_stage_image_id", `^sha256:[0-9a-f]{64}$`, "build stage image ID")
	if err != nil {
		return nil, err
	}
	if receipt.RuntimeImageID, err = match("runtime_image_id", `^sha256:[0-9a-f]{64}$`, "runtime image ID"); err != nil {
		return nil, err
	}
	if stageID == receipt.RuntimeImageID {
		return nil, fmt.Errorf("source build receipt records identical build-stage and runtime image IDs")
	}
	if receipt.BuildInvocationID, err = match("build_invocation_id", `^[A-Za-z0-9][A-Za-z0-9._-]*$`, "build invocation ID"); err != nil {
		return nil, err
	}
	if _, err = match("go_toolchain", `^go[0-9]+\.[0-9]+\.[0-9]+$`, "Go toolchain"); err != nil {
		return nil, err
	}
	if err = requireExact("goos", "linux"); err != nil {
		return nil, err
	}
	if err = requireExact("goarch", "amd64"); err != nil {
		return nil, err
	}
	if err = requireExact("cgo_enabled", "1"); err != nil {
		return nil, err
	}
	if err = requireExact("docker_context", "default"); err != nil {
		return nil, err
	}
	if err = requireExact("docker_backend_model", "default-local-docker-driver"); err != nil {
		return nil, err
	}
	if err = requireExact("docker_builder_name", "default"); err != nil {
		return nil, err
	}
	if err = requireExact("docker_builder_driver", "docker"); err != nil {
		return nil, err
	}
	if err = requireExact("docker_builder_endpoint", "default"); err != nil {
		return nil, err
	}
	if _, err = match("docker_client_version", `^[A-Za-z0-9][A-Za-z0-9._+-]*$`, "Docker client version"); err != nil {
		return nil, err
	}
	if _, err = match("docker_server_version", `^[A-Za-z0-9][A-Za-z0-9._+-]*$`, "Docker server version"); err != nil {
		return nil, err
	}
	if _, err = match("docker_buildx_version", `^[A-Za-z0-9][A-Za-z0-9._+-]*$`, "Docker buildx version"); err != nil {
		return nil, err
	}
	if _, err = match("docker_builder_buildkit_version", `^v?[0-9]+\.[0-9]+\.[0-9]+([._+-][A-Za-z0-9]+)*$`, "Docker builder BuildKit version"); err != nil {
		return nil, err
	}
	if receipt.ImageTag, err = match("image_tag", `^[a-z0-9][a-z0-9._-]*$`, "image tag"); err != nil {
		return nil, err
	}
	if runtimeImageID, err := require("runtime_image_id"); err != nil {
		return nil, err
	} else {
		for _, key := range []string{"image_id", "published_tag_id", "smoke_image_id_after", "rootfs_inventory_source_image_id"} {
			if err := requireExact(key, runtimeImageID); err != nil {
				return nil, err
			}
		}
	}
	for key, want := range map[string]string{
		"image_platform":                     "linux/amd64",
		"image_user":                         "10001:10001",
		"image_entrypoint":                   `["/opt/rbee/bin/rbee-deploy"]`,
		"image_exposed_ports":                "none",
		"smoke_negative_expected_exit":       "1",
		"smoke_negative_exit":                "1",
		"smoke_negative_diagnostic":          "display_required",
		"smoke_config_expected_exit":         "1",
		"smoke_config_exit":                  "1",
		"smoke_config_diagnostic":            "config_open_failed",
		"smoke_profile_expected_exit":        "1",
		"smoke_profile_exit":                 "1",
		"smoke_profile_diagnostic":           "invalid_security_profile_material",
		"rootfs_inventory_container_removed": "true",
	} {
		if err := requireExact(key, want); err != nil {
			return nil, err
		}
	}
	if _, err = require("candidate_patch_sha256"); err != nil {
		return nil, err
	}

	evidenceDir := filepath.Dir(absolutePath)
	for _, mapping := range labEvidenceHashMap {
		want, err := require(mapping.field)
		if err != nil {
			return nil, err
		}
		if !labHex64Pattern.MatchString(want) {
			return nil, fmt.Errorf("source build receipt %s is not a SHA-256 digest", mapping.field)
		}
		got, err := hashLabRegularFile(filepath.Join(evidenceDir, mapping.file), labEvidenceMaxBytes)
		if err != nil {
			return nil, fmt.Errorf("source build evidence %s: %w", mapping.file, err)
		}
		if got != want {
			return nil, fmt.Errorf("source build evidence %s hash mismatch: got %s want %s", mapping.file, got, want)
		}
	}

	headOut, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--verify", "HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot verify repository HEAD for source receipt: %w", err)
	}
	head := strings.TrimSpace(string(headOut))
	if !labHex40Pattern.MatchString(head) {
		return nil, fmt.Errorf("repository HEAD is not a full commit SHA")
	}
	if receipt.BaseRev != head {
		return nil, fmt.Errorf("source build receipt revision %s does not match repository HEAD %s", receipt.BaseRev, head)
	}

	sourceManifestData, err := readRegularLabFile(filepath.Join(evidenceDir, "source-manifest.txt"), labReceiptMaxBytes)
	if err != nil {
		return nil, err
	}
	if err := validateLabTreeManifest("source-manifest.txt", sourceManifestData, receipt.SourceTreeFiles); err != nil {
		return nil, err
	}
	contextManifestData, err := readRegularLabFile(filepath.Join(evidenceDir, "context-manifest.txt"), labReceiptMaxBytes)
	if err != nil {
		return nil, err
	}
	if err := validateLabTreeManifest("context-manifest.txt", contextManifestData, receipt.ContextFiles); err != nil {
		return nil, err
	}

	lockPath := filepath.Join(repoRoot, "deploy", "container-package-lock.txt")
	lockData, err := readRegularLabFile(lockPath, labReceiptMaxBytes)
	if err != nil {
		return nil, fmt.Errorf("deployment package lock: %w", err)
	}
	lockSum := sha256.Sum256(lockData)
	if err := requireExact("include_package_lock_sha256", hex.EncodeToString(lockSum[:])); err != nil {
		return nil, err
	}
	expectedBuild, expectedRuntime, err := parseLabPackageLock(lockData)
	if err != nil {
		return nil, err
	}
	buildPackages, err := readRegularLabFile(filepath.Join(evidenceDir, "build-packages.txt"), labReceiptMaxBytes)
	if err != nil {
		return nil, err
	}
	if strings.ContainsRune(string(buildPackages), '\r') || strings.TrimRight(string(buildPackages), "\n") != strings.Join(expectedBuild, "\n") {
		return nil, fmt.Errorf("build package inventory does not match pinned package lock")
	}
	runtimePackages, err := readRegularLabFile(filepath.Join(evidenceDir, "runtime-packages.txt"), labReceiptMaxBytes)
	if err != nil {
		return nil, err
	}
	if strings.ContainsRune(string(runtimePackages), '\r') || strings.TrimRight(string(runtimePackages), "\n") != strings.Join(expectedRuntime, "\n") {
		return nil, fmt.Errorf("runtime package inventory does not match pinned package lock")
	}
	expectedRepositories := "https://dl-cdn.alpinelinux.org/alpine/v3.24/main\nhttps://dl-cdn.alpinelinux.org/alpine/v3.24/community\n"
	for _, name := range []string{"build-repositories.txt", "runtime-repositories.txt"} {
		data, err := readRegularLabFile(filepath.Join(evidenceDir, name), labReceiptMaxBytes)
		if err != nil {
			return nil, err
		}
		if string(data) != expectedRepositories {
			return nil, fmt.Errorf("%s does not match the pinned Alpine repository set", name)
		}
	}

	configData, err := readRegularLabFile(filepath.Join(evidenceDir, "image-config.json"), labReceiptMaxBytes)
	if err != nil {
		return nil, err
	}
	var imageConfig struct {
		User         string              `json:"User"`
		Entrypoint   []string            `json:"Entrypoint"`
		ExposedPorts map[string]struct{} `json:"ExposedPorts"`
	}
	if err := json.Unmarshal(configData, &imageConfig); err != nil {
		return nil, fmt.Errorf("image-config.json is malformed: %w", err)
	}
	if imageConfig.User != "10001:10001" || len(imageConfig.Entrypoint) != 1 || imageConfig.Entrypoint[0] != "/opt/rbee/bin/rbee-deploy" || len(imageConfig.ExposedPorts) != 0 {
		return nil, fmt.Errorf("image-config.json does not match the required runtime identity")
	}
	inspectData, err := readRegularLabFile(filepath.Join(evidenceDir, "image-inspect.json"), labReceiptMaxBytes)
	if err != nil {
		return nil, err
	}
	var inspectList []struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(inspectData, &inspectList); err != nil || len(inspectList) != 1 || inspectList[0].ID != receipt.RuntimeImageID {
		return nil, fmt.Errorf("image-inspect.json does not identify the receipt runtime image ID")
	}
	historyData, err := readRegularLabFile(filepath.Join(evidenceDir, "image-history.json"), labEvidenceMaxBytes)
	if err != nil {
		return nil, err
	}
	historyLines := strings.Split(strings.TrimSuffix(string(historyData), "\n"), "\n")
	if len(historyLines) == 0 || strings.TrimSpace(historyLines[0]) == "" {
		return nil, fmt.Errorf("image-history.json is empty")
	}
	for i, line := range historyLines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil || len(entry) == 0 {
			return nil, fmt.Errorf("image-history.json line %d is malformed", i+1)
		}
	}
	rootfsData, err := readRegularLabFile(filepath.Join(evidenceDir, "rootfs-inventory.txt"), labEvidenceMaxBytes)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(rootfsData)) == "" {
		return nil, fmt.Errorf("rootfs-inventory.txt is empty")
	}

	runtimeRef = strings.TrimSpace(runtimeRef)
	if runtimeRef != receipt.ImageTag && runtimeRef != receipt.RuntimeImageID {
		return nil, fmt.Errorf("runtime image reference %q does not match source receipt tag or image ID", boundedLabText(runtimeRef, 128))
	}
	expected := strings.TrimSpace(expectedRuntimeID)
	if expected != "" {
		if !labImageIDPattern.MatchString(expected) {
			return nil, fmt.Errorf("expected runtime image ID must be a full canonical immutable image ID")
		}
		if expected != receipt.RuntimeImageID {
			return nil, fmt.Errorf("expected runtime image ID does not match source receipt runtime_image_id")
		}
	} else {
		expected = receipt.RuntimeImageID
	}
	receipt.ExpectedRuntimeID = expected
	return receipt, nil
}

func verifyLabReceiptRuntimeLabels(runner containerLabDocker, receipt *labSourceReceipt) error {
	if receipt == nil {
		return fmt.Errorf("release-qualified labels require a source receipt")
	}
	checks := []struct {
		key  string
		want string
	}{
		{"rbee.container.invocation", receipt.BuildInvocationID},
		{"rbee.container.source_manifest_sha256", receipt.SourceManifestSHA},
		{"rbee.container.context_manifest_sha256", receipt.ContextManifestSHA},
		{"rbee.container.patch_sha256", receipt.PatchSHA},
		{"rbee.container.base_image", receipt.BaseImage},
	}
	for _, check := range checks {
		format := fmt.Sprintf(`{{index .Config.Labels "%s"}}`, check.key)
		got, err := runLabDockerMust(runner, "verify runtime image label", "image", "inspect", "--format", format, receipt.RuntimeImageID)
		if err != nil {
			return fmt.Errorf("verify runtime image label %s: %w", check.key, err)
		}
		if got != check.want {
			return fmt.Errorf("runtime image label %s mismatch", check.key)
		}
	}
	return nil
}

type labEvidenceClaim struct {
	dir        string
	invocation string
	dev        uint64
	ino        uint64
}

func checkLabPathNoSymlinks(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	absolute = filepath.Clean(absolute)
	parts := strings.Split(strings.TrimPrefix(absolute, string(filepath.Separator)), string(filepath.Separator))
	prefix := string(filepath.Separator)
	for _, part := range parts {
		if part == "" {
			continue
		}
		prefix = filepath.Join(prefix, part)
		info, err := os.Lstat(prefix)
		if err != nil {
			if os.IsNotExist(err) {
				break
			}
			return fmt.Errorf("inspect path component %s: %w", prefix, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("evidence path must not traverse a symlink component: %s", prefix)
		}
	}
	return nil
}

func claimLabEvidenceDir(path, invocation string) (*labEvidenceClaim, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	if !labSafeTokenPattern.MatchString(invocation) {
		return nil, fmt.Errorf("invalid lab invocation identifier")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve evidence directory: %w", err)
	}
	absolute = filepath.Clean(absolute)
	if absolute == string(filepath.Separator) {
		return nil, fmt.Errorf("refusing to use / as evidence directory")
	}
	if err := checkLabPathNoSymlinks(absolute); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(absolute); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("evidence directory must not be a symlink")
		}
		return nil, fmt.Errorf("evidence directory already exists; use a new private path")
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect evidence directory: %w", err)
	}
	parent := filepath.Dir(absolute)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return nil, fmt.Errorf("evidence parent directory is unavailable: %w", err)
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		return nil, fmt.Errorf("evidence parent must be an existing real directory")
	}
	parentStat, ok := parentInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("unable to inspect evidence parent ownership")
	}
	if int(parentStat.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("evidence parent directory must be owned by the invoking user")
	}
	if parentInfo.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("evidence parent directory must not be group or other writable")
	}
	if err := os.Mkdir(absolute, 0o700); err != nil {
		return nil, fmt.Errorf("failed to atomically claim evidence directory: %w", err)
	}
	dirInfo, err := os.Lstat(absolute)
	if err != nil {
		_ = os.Remove(absolute)
		return nil, fmt.Errorf("inspect claimed evidence directory: %w", err)
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	if !ok || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() || int(dirStat.Uid) != os.Geteuid() || dirInfo.Mode().Perm()&0o077 != 0 {
		_ = os.Remove(absolute)
		return nil, fmt.Errorf("claimed evidence directory failed ownership validation")
	}
	claim := &labEvidenceClaim{dir: absolute, invocation: invocation, dev: uint64(dirStat.Dev), ino: uint64(dirStat.Ino)}
	marker := fmt.Sprintf("schema_version=1\nowner_uid=%d\ninvocation_id=%s\nclaimed_path=%s\n", os.Geteuid(), invocation, absolute)
	if err := claim.writeRawExclusive(".rbee-output-owner", []byte(marker), 0o600); err != nil {
		if verifyErr := claim.verify(); verifyErr == nil {
			_ = os.Remove(filepath.Join(absolute, ".rbee-output-owner"))
		}
		_ = os.Remove(absolute)
		return nil, err
	}
	return claim, nil
}

func (c *labEvidenceClaim) verify() error {
	if c == nil {
		return nil
	}
	info, err := os.Lstat(c.dir)
	if err != nil {
		return fmt.Errorf("evidence directory is unavailable: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("evidence directory is not a real directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(stat.Dev) != c.dev || uint64(stat.Ino) != c.ino {
		return fmt.Errorf("evidence directory identity changed")
	}
	if int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("evidence directory ownership or mode changed")
	}
	markerPath := filepath.Join(c.dir, ".rbee-output-owner")
	markerInfo, err := os.Lstat(markerPath)
	if err != nil || markerInfo.Mode()&os.ModeSymlink != 0 || !markerInfo.Mode().IsRegular() {
		return fmt.Errorf("evidence ownership marker is missing or invalid")
	}
	markerData, err := readRegularLabFile(markerPath, 4096)
	if err != nil {
		return err
	}
	text := string(markerData)
	for _, needle := range []string{
		fmt.Sprintf("owner_uid=%d\n", os.Geteuid()),
		fmt.Sprintf("invocation_id=%s\n", c.invocation),
		fmt.Sprintf("claimed_path=%s\n", c.dir),
	} {
		if !strings.Contains(text, needle) {
			return fmt.Errorf("evidence ownership marker does not match this invocation")
		}
	}
	return nil
}

func (c *labEvidenceClaim) writeRawExclusive(name string, content []byte, mode os.FileMode) error {
	if c == nil {
		return fmt.Errorf("evidence directory was not claimed")
	}
	if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		return fmt.Errorf("invalid evidence file name")
	}
	path := filepath.Join(c.dir, name)
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("evidence file already exists: %s", name)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect evidence file %s: %w", name, err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("create evidence file %s: %w", name, err)
	}
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return fmt.Errorf("write evidence file %s: %w", name, err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("close evidence file %s: %w", name, err)
	}
	return nil
}

func (c *labEvidenceClaim) writeExclusive(name, content string) error {
	if c == nil {
		return fmt.Errorf("evidence directory was not claimed")
	}
	if err := c.verify(); err != nil {
		return err
	}
	return c.writeRawExclusive(name, []byte(content), 0o600)
}

func (c *labEvidenceClaim) writeFailed(lines ...string) error {
	if c == nil {
		return nil
	}
	if err := c.verify(); err != nil {
		return err
	}
	failedPath := filepath.Join(c.dir, "FAILED")
	if info, err := os.Lstat(failedPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("evidence FAILED marker is not a regular file")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	content := "failed\ninvocation_id=" + c.invocation + "\n"
	for _, line := range lines {
		if len(line) > 1024 {
			line = line[:1024] + "..."
		}
		content += strings.ReplaceAll(line, "\n", " | ") + "\n"
	}
	return c.writeExclusive("FAILED", content)
}

func (c *labEvidenceClaim) removeOwnedFiles(names ...string) {
	if c == nil || c.verify() != nil {
		return
	}
	for _, name := range names {
		if name == "" || strings.ContainsAny(name, "/\\") {
			continue
		}
		path := filepath.Join(c.dir, name)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		_ = os.Remove(path)
	}
}
