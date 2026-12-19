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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	labSourcePrepareTimeout   = 2 * time.Minute
	labSourceOutputLimit      = 128 * 1024
	labCandidatePatchMaxBytes = 64 << 20
	labSourceManifestMaxBytes = 16 << 20
)

type labManifestEntry struct {
	mode string
	hash string
	path string
}

type labMaterializedSource struct {
	workDir             string
	snapshotRoot        string
	contextDir          string
	sourceManifestPath  string
	contextManifestPath string
	sourceManifestData  []byte
	contextManifestData []byte
	sourceManifestSHA   string
	contextManifestSHA  string
	sourceFiles         int
	contextFiles        int
	mode                string
	patchSHA            string
}

func (m *labMaterializedSource) cleanup() {
	if m != nil && m.workDir != "" {
		_ = os.RemoveAll(m.workDir)
		m.workDir = ""
	}
}

type labVerifiedSource struct {
	root               string
	cleanup            func()
	sourceManifestSHA  string
	contextManifestSHA string
	sourceFiles        int
	contextFiles       int
	mode               string
	patchSHA           string
}

type labDriverBuildInfo struct {
	Toolchain      string
	GoWork         string
	GoEnv          string
	GoFlags        string
	GoProxy        string
	GoSumDB        string
	CGOEnabled     string
	GOOS           string
	GOARCH         string
	GOAMD64        string
	ModuleVerified string
}

func parseLabManifestEntries(name string, data []byte) ([]labManifestEntry, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%s is empty", name)
	}
	text := strings.TrimSuffix(string(data), "\n")
	lines := strings.Split(text, "\n")
	if len(lines) < 2 {
		return nil, fmt.Errorf("%s contains no entries", name)
	}
	if err := validateLabTreeManifest(name, data, len(lines)-1); err != nil {
		return nil, err
	}
	entries := make([]labManifestEntry, 0, len(lines)-1)
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, fmt.Errorf("%s entry is malformed", name)
		}
		entries = append(entries, labManifestEntry{mode: fields[0], hash: fields[1], path: fields[2]})
	}
	return entries, nil
}

func runLabSourceCommand(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	stdout := &limitedLabBuffer{limit: labSourceOutputLimit}
	stderr := &limitedLabBuffer{limit: labSourceOutputLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	outText, errText := stdout.String(), stderr.String()
	if err != nil {
		if ctx != nil && ctx.Err() == context.DeadlineExceeded {
			return outText, errText, fmt.Errorf("command timed out after %s", labSourcePrepareTimeout)
		}
		if ctx != nil && ctx.Err() == context.Canceled {
			return outText, errText, fmt.Errorf("command canceled")
		}
		return outText, errText, err
	}
	return outText, errText, nil
}

func materializeLabSourceSnapshot(repoRoot, baseRev, candidatePatch string) (*labMaterializedSource, error) {
	repoRoot = strings.TrimSpace(repoRoot)
	if repoRoot == "" {
		return nil, fmt.Errorf("verified lab source requires a repository root")
	}
	snapshotScript := filepath.Join(repoRoot, "deploy", "snapshot.sh")
	if info, err := os.Lstat(snapshotScript); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("canonical deploy/snapshot.sh is unavailable for verified lab source")
	}
	workDir, err := os.MkdirTemp("", "rbee-d10-lab-source-")
	if err != nil {
		return nil, fmt.Errorf("create private verified source work directory: %w", err)
	}
	if err := os.Chmod(workDir, 0o700); err != nil {
		_ = os.RemoveAll(workDir)
		return nil, fmt.Errorf("restrict verified source work directory: %w", err)
	}
	m := &labMaterializedSource{workDir: workDir}
	ok := false
	defer func() {
		if !ok {
			m.cleanup()
		}
	}()
	patchArg := ""
	expectedPatch := "none"
	if strings.TrimSpace(candidatePatch) != "" {
		patchBytes, err := readRegularLabFile(strings.TrimSpace(candidatePatch), labCandidatePatchMaxBytes)
		if err != nil {
			return nil, fmt.Errorf("candidate patch is unavailable: %w", err)
		}
		sum := sha256.Sum256(patchBytes)
		expectedPatch = hex.EncodeToString(sum[:])
		patchCopy := filepath.Join(workDir, "input.patch")
		file, err := os.OpenFile(patchCopy, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, fmt.Errorf("copy candidate patch into private work directory: %w", err)
		}
		if _, err := file.Write(patchBytes); err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("write private candidate patch copy: %w", err)
		}
		if err := file.Close(); err != nil {
			return nil, fmt.Errorf("close private candidate patch copy: %w", err)
		}
		patchArg = patchCopy
	}
	ctx, cancel := context.WithTimeout(context.Background(), labSourcePrepareTimeout)
	defer cancel()
	script := `set -euo pipefail
source "$1"
snapshot_prepare "$2" "$3" "$4" "$5"
snapshot_copy_context "$RBEE_SNAPSHOT_DIR" "$5/context" "$5/context-manifest.txt"
printf 'RBEE_SNAP_ROOT=%s\n' "$RBEE_SNAPSHOT_DIR"
printf 'RBEE_SNAP_MANIFEST=%s\n' "$RBEE_SNAPSHOT_MANIFEST"
printf 'RBEE_SNAP_CONTEXT_MANIFEST=%s\n' "$5/context-manifest.txt"
printf 'RBEE_SNAP_MODE=%s\n' "$RBEE_SNAPSHOT_BUILD_MODE"
printf 'RBEE_SNAP_PATCH=%s\n' "$RBEE_SNAPSHOT_PATCH_SHA"
`
	cmd := exec.CommandContext(ctx, "bash", "-c", script, "_", snapshotScript, repoRoot, baseRev, patchArg, workDir)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=/nonexistent",
		"LC_ALL=C",
		"LANG=C",
		"TZ=UTC",
		"TMPDIR=" + workDir,
	}
	stdout := &limitedLabBuffer{limit: labSourceOutputLimit}
	stderr := &limitedLabBuffer{limit: labSourceOutputLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err = cmd.Run()
	outText, errText := stdout.String(), stderr.String()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("prepare verified lab source timed out after %s: %s", labSourcePrepareTimeout, boundedLabText(errText+outText, 400))
		}
		if ctx.Err() == context.Canceled {
			return nil, fmt.Errorf("prepare verified lab source canceled: %s", boundedLabText(errText+outText, 400))
		}
		return nil, fmt.Errorf("prepare verified lab source snapshot failed: %w: %s", err, boundedLabText(errText+outText, 400))
	}
	values := map[string]string{}
	for _, line := range strings.Split(outText, "\n") {
		key, value, cut := strings.Cut(strings.TrimSpace(line), "=")
		if !cut || !strings.HasPrefix(key, "RBEE_SNAP_") {
			continue
		}
		values[key] = value
	}
	require := func(key string) (string, error) {
		value, ok := values[key]
		if !ok || strings.TrimSpace(value) == "" {
			return "", fmt.Errorf("verified source snapshot output is missing %s", key)
		}
		return strings.TrimSpace(value), nil
	}
	if m.snapshotRoot, err = require("RBEE_SNAP_ROOT"); err != nil {
		return nil, err
	}
	if m.sourceManifestPath, err = require("RBEE_SNAP_MANIFEST"); err != nil {
		return nil, err
	}
	if m.contextManifestPath, err = require("RBEE_SNAP_CONTEXT_MANIFEST"); err != nil {
		return nil, err
	}
	if m.mode, err = require("RBEE_SNAP_MODE"); err != nil {
		return nil, err
	}
	if m.patchSHA, err = require("RBEE_SNAP_PATCH"); err != nil {
		return nil, err
	}
	cleanRoot := filepath.Clean(m.workDir)
	cleanSnapshot := filepath.Clean(m.snapshotRoot)
	if cleanSnapshot == cleanRoot || !strings.HasPrefix(cleanSnapshot+string(filepath.Separator), cleanRoot+string(filepath.Separator)) {
		return nil, fmt.Errorf("verified source snapshot path escapes private work directory")
	}
	if m.mode != "release-clean" && m.mode != "candidate-snapshot" {
		return nil, fmt.Errorf("verified source snapshot returned unsupported mode %q", m.mode)
	}
	if patchArg == "" {
		if m.mode != "release-clean" || m.patchSHA != "none" {
			return nil, fmt.Errorf("release-clean verified source snapshot has inconsistent mode/patch identity")
		}
	} else {
		if m.mode != "candidate-snapshot" || m.patchSHA != expectedPatch {
			return nil, fmt.Errorf("candidate verified source snapshot patch identity mismatch")
		}
	}
	if m.sourceManifestData, err = readRegularLabFile(m.sourceManifestPath, labSourceManifestMaxBytes); err != nil {
		return nil, fmt.Errorf("read verified source manifest: %w", err)
	}
	if m.contextManifestData, err = readRegularLabFile(m.contextManifestPath, labSourceManifestMaxBytes); err != nil {
		return nil, fmt.Errorf("read verified context manifest: %w", err)
	}
	sourceEntries, err := parseLabManifestEntries("verified source-manifest.txt", m.sourceManifestData)
	if err != nil {
		return nil, err
	}
	contextEntries, err := parseLabManifestEntries("verified context-manifest.txt", m.contextManifestData)
	if err != nil {
		return nil, err
	}
	m.sourceFiles = len(sourceEntries)
	m.contextFiles = len(contextEntries)
	sum := sha256.Sum256(m.sourceManifestData)
	m.sourceManifestSHA = hex.EncodeToString(sum[:])
	sum = sha256.Sum256(m.contextManifestData)
	m.contextManifestSHA = hex.EncodeToString(sum[:])
	ok = true
	return m, nil
}

func checkNoAncestorGoWorkspace(repoRoot string) error {
	absolute, err := filepath.Abs(repoRoot)
	if err != nil {
		return err
	}
	dir := filepath.Clean(absolute)
	for {
		workspacePath := filepath.Join(dir, "go.work")
		if _, err := os.Lstat(workspacePath); err == nil {
			return fmt.Errorf("caller Go workspace file is not permitted for release-qualified lab source: %s", workspacePath)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("inspect Go workspace path %s: %w", workspacePath, err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return nil
}

func verifyLabGoEnvironmentAndSourceTree(repoRoot string, snapshotRoot string, sourceManifestData []byte) error {
	for _, name := range []string{"GOFLAGS", "GOWORK", "GOENV"} {
		value := strings.TrimSpace(os.Getenv(name))
		if value != "" && !(name == "GOWORK" && value == "off") && !(name == "GOENV" && value == "off") {
			return fmt.Errorf("%s contamination is not permitted for release-qualified lab source", name)
		}
	}
	if value := strings.TrimSpace(os.Getenv("GOTOOLCHAIN")); value != "" && value != "local" {
		return fmt.Errorf("unsupported GOTOOLCHAIN=%q for release-qualified lab source; use local Go 1.26.12", boundedLabText(value, 64))
	}
	if err := checkNoAncestorGoWorkspace(repoRoot); err != nil {
		return err
	}
	entries, err := parseLabManifestEntries("verified source-manifest.txt", sourceManifestData)
	if err != nil {
		return err
	}
	manifestPaths := make(map[string]bool, len(entries))
	for _, entry := range entries {
		manifestPaths[entry.path] = true
		currentPath := filepath.Join(repoRoot, filepath.FromSlash(entry.path))
		info, err := os.Lstat(currentPath)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("qualification working tree source is missing or not regular: %s", entry.path)
		}
		expectedPerm := os.FileMode(0o644)
		if entry.mode == "755" {
			expectedPerm = 0o755
		} else if entry.mode != "644" {
			return fmt.Errorf("qualification source manifest has unsupported mode for %s", entry.path)
		}
		if info.Mode().Perm() != expectedPerm {
			return fmt.Errorf("qualification working tree source mode mismatch: %s (%04o != %04o)", entry.path, info.Mode().Perm(), expectedPerm)
		}
		got, err := hashLabRegularFile(currentPath, labSourceManifestMaxBytes)
		if err != nil {
			return fmt.Errorf("hash qualification working tree source %s: %w", entry.path, err)
		}
		if got != entry.hash {
			return fmt.Errorf("qualification working tree source does not match verified receipt source: %s", entry.path)
		}
	}
	// The verified snapshot was materialized correctly by snapshot.sh; ensure
	// the on-disk snapshot also matches the manifest just in case of local
	// interference between materialization and verification.
	for _, entry := range entries {
		snapshotPath := filepath.Join(snapshotRoot, filepath.FromSlash(entry.path))
		got, err := hashLabRegularFile(snapshotPath, labSourceManifestMaxBytes)
		if err != nil {
			return fmt.Errorf("verified snapshot file unavailable: %s: %w", entry.path, err)
		}
		if got != entry.hash {
			return fmt.Errorf("verified snapshot file hash mismatch: %s", entry.path)
		}
	}
	err = filepath.WalkDir(repoRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == repoRoot {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		base := filepath.Base(path)
		if entry.IsDir() {
			if base == ".git" || base == "bin" {
				return filepath.SkipDir
			}
			return nil
		}
		if manifestPaths[relSlash] {
			return nil
		}
		if strings.HasSuffix(base, ".go") || base == "go.work" || base == "go.env" || strings.HasSuffix(base, ".env") ||
			strings.HasPrefix(relSlash, "internal/desktop/native/") {
			return fmt.Errorf("unexpected qualification source file outside verified receipt: %s", relSlash)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

func prepareVerifiedLabSource(repoRoot string, receipt *labSourceReceipt, candidatePatch string) (*labVerifiedSource, error) {
	if receipt == nil {
		return nil, fmt.Errorf("release-qualified lab source requires a source receipt")
	}
	mode := receipt.Fields["build_mode"]
	candidatePatch = strings.TrimSpace(candidatePatch)
	switch mode {
	case "release-clean":
		if candidatePatch != "" {
			return nil, fmt.Errorf("candidate patch is not permitted for a release-clean source receipt")
		}
		if receipt.PatchSHA != "none" {
			return nil, fmt.Errorf("release-clean source receipt has non-none candidate patch identity")
		}
	case "candidate-snapshot":
		if candidatePatch == "" {
			return nil, fmt.Errorf("candidate-snapshot release qualification requires the exact candidate patch path")
		}
		if !labHex64Pattern.MatchString(receipt.PatchSHA) {
			return nil, fmt.Errorf("candidate-snapshot source receipt has malformed candidate patch digest")
		}
	default:
		return nil, fmt.Errorf("source receipt has unsupported build_mode %q", boundedLabText(mode, 64))
	}
	materialized, err := materializeLabSourceSnapshot(repoRoot, receipt.BaseRev, candidatePatch)
	if err != nil {
		return nil, err
	}
	cleanup := func() { materialized.cleanup() }
	ok := false
	defer func() {
		if !ok {
			cleanup()
		}
	}()
	if materialized.mode != mode || materialized.patchSHA != receipt.PatchSHA {
		return nil, fmt.Errorf("verified source snapshot mode/patch identity does not match receipt")
	}
	if materialized.sourceManifestSHA != receipt.SourceManifestSHA || materialized.sourceFiles != receipt.SourceTreeFiles {
		return nil, fmt.Errorf("verified source manifest does not match receipt source identity")
	}
	if materialized.contextManifestSHA != receipt.ContextManifestSHA || materialized.contextFiles != receipt.ContextFiles {
		return nil, fmt.Errorf("verified context manifest does not match receipt context identity")
	}
	evidenceDir := filepath.Dir(receipt.ManifestPath)
	evidenceSource, err := readRegularLabFile(filepath.Join(evidenceDir, "source-manifest.txt"), labSourceManifestMaxBytes)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(materialized.sourceManifestData, evidenceSource) {
		return nil, fmt.Errorf("verified source manifest bytes do not match receipt evidence")
	}
	evidenceContext, err := readRegularLabFile(filepath.Join(evidenceDir, "context-manifest.txt"), labSourceManifestMaxBytes)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(materialized.contextManifestData, evidenceContext) {
		return nil, fmt.Errorf("verified context manifest bytes do not match receipt evidence")
	}
	if err := verifyLabGoEnvironmentAndSourceTree(repoRoot, materialized.snapshotRoot, materialized.sourceManifestData); err != nil {
		return nil, err
	}
	ok = true
	return &labVerifiedSource{
		root:               materialized.snapshotRoot,
		cleanup:            cleanup,
		sourceManifestSHA:  materialized.sourceManifestSHA,
		contextManifestSHA: materialized.contextManifestSHA,
		sourceFiles:        materialized.sourceFiles,
		contextFiles:       materialized.contextFiles,
		mode:               materialized.mode,
		patchSHA:           materialized.patchSHA,
	}, nil
}

type labGoEnvironment struct {
	goBinary string
	version  string
	env      []string
	cleanup  func()
}

func prepareLabDriverGoEnvironment(repoRoot string) (*labGoEnvironment, error) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return nil, fmt.Errorf("Go toolchain is required for container lab driver: %w", err)
	}
	goBin, err = filepath.Abs(goBin)
	if err != nil {
		return nil, fmt.Errorf("resolve Go toolchain path: %w", err)
	}
	queryEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"LC_ALL=C",
		"LANG=C",
		"TZ=UTC",
		"GOTOOLCHAIN=local",
		"GOWORK=off",
		"GOENV=off",
		"GOFLAGS=",
	}
	for _, key := range []string{"GOCACHE", "GOMODCACHE", "GOPATH"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			queryEnv = append(queryEnv, key+"="+value)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), labSourcePrepareTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, "env", "-json", "GOVERSION", "GOCACHE", "GOMODCACHE", "GOPATH")
	cmd.Env = queryEnv
	stdout := &limitedLabBuffer{limit: labSourceOutputLimit}
	stderr := &limitedLabBuffer{limit: labSourceOutputLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("inspect Go toolchain and module caches: %w: %s", err, boundedLabText(stderr.String(), 300))
	}
	var values struct {
		GoVersion  string `json:"GOVERSION"`
		GoCache    string `json:"GOCACHE"`
		GoModCache string `json:"GOMODCACHE"`
		GoPath     string `json:"GOPATH"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &values); err != nil {
		return nil, fmt.Errorf("decode Go toolchain/cache environment: %w", err)
	}
	if values.GoVersion != "go1.26.12" {
		return nil, fmt.Errorf("container lab driver requires Go 1.26.12, got %q", boundedLabText(values.GoVersion, 64))
	}
	cleanRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, err
	}
	cleanRepo = filepath.Clean(cleanRepo)
	for label, value := range map[string]string{
		"GOCACHE": values.GoCache, "GOMODCACHE": values.GoModCache, "GOPATH": values.GoPath,
	} {
		if !filepath.IsAbs(value) {
			return nil, fmt.Errorf("controlled lab driver %s must be absolute", label)
		}
		cleanValue := filepath.Clean(value)
		if cleanValue == cleanRepo || strings.HasPrefix(cleanValue+string(filepath.Separator), cleanRepo+string(filepath.Separator)) {
			return nil, fmt.Errorf("controlled lab driver %s must be outside the source tree", label)
		}
	}
	if info, err := os.Stat(values.GoModCache); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("controlled lab driver GOMODCACHE is unavailable: %s", values.GoModCache)
	}
	buildTmp, err := os.MkdirTemp("", "rbee-d10-lab-driver-build-")
	if err != nil {
		return nil, fmt.Errorf("create private lab driver build tmp: %w", err)
	}
	if err := os.Chmod(buildTmp, 0o700); err != nil {
		_ = os.RemoveAll(buildTmp)
		return nil, fmt.Errorf("restrict private lab driver build tmp: %w", err)
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=/nonexistent",
		"LC_ALL=C",
		"LANG=C",
		"TZ=UTC",
		"TMPDIR=" + buildTmp,
		"GOTMPDIR=" + buildTmp,
		"GOCACHE=" + values.GoCache,
		"GOMODCACHE=" + values.GoModCache,
		"GOPATH=" + values.GoPath,
		"GOTOOLCHAIN=local",
		"GOWORK=off",
		"GOENV=off",
		"GOFLAGS=",
		"GO111MODULE=on",
		"GOPROXY=off",
		"GOSUMDB=sum.golang.org",
		"GOPRIVATE=",
		"GONOPROXY=",
		"GONOSUMDB=",
		"GOINSECURE=",
		"CGO_ENABLED=0",
		"GOOS=linux",
		"GOARCH=amd64",
		"GOAMD64=v1",
	}
	return &labGoEnvironment{
		goBinary: goBin,
		version:  values.GoVersion,
		env:      env,
		cleanup:  func() { _ = os.RemoveAll(buildTmp) },
	}, nil
}

func formatLabDriverBuildInfo(info labDriverBuildInfo) []string {
	return []string{
		"lab_driver_build_toolchain=" + info.Toolchain,
		"lab_driver_build_gowork=" + info.GoWork,
		"lab_driver_build_goenv=" + info.GoEnv,
		"lab_driver_build_goflags=" + info.GoFlags,
		"lab_driver_build_goproxy=" + info.GoProxy,
		"lab_driver_build_gosumdb=" + info.GoSumDB,
		"lab_driver_build_cgo_enabled=" + info.CGOEnabled,
		"lab_driver_build_goos=" + info.GOOS,
		"lab_driver_build_goarch=" + info.GOARCH,
		"lab_driver_build_goamd64=" + info.GOAMD64,
		"lab_driver_build_module_verify=" + info.ModuleVerified,
	}
}
