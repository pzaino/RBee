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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func d10LabField(t *testing.T, text, key string) string {
	t.Helper()
	prefix := key + "="
	value := ""
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, prefix) {
			if value != "" {
				t.Fatalf("duplicate field %s in evidence:\n%s", key, text)
			}
			value = strings.TrimPrefix(line, prefix)
		}
	}
	if value == "" {
		t.Fatalf("missing field %s in evidence:\n%s", key, text)
	}
	return value
}

func d10RequireReceiptFailure(t *testing.T, err error, evidence string, fake *fakeLabDocker, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("qualification error = %v, want substring %q", err, want)
	}
	if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("failed qualification wrote success manifest: %v", statErr)
	}
	if info, statErr := os.Stat(filepath.Join(evidence, "FAILED")); statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("failed qualification missing private FAILED marker: info=%v err=%v", info, statErr)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("source/environment verification failure reached Docker: %v", fake.calls)
	}
}

func d10MutateReceiptField(t *testing.T, manifestPath, key, value string) {
	t.Helper()
	mutateManifestFile(t, manifestPath, func(s string) string {
		lines := strings.Split(s, "\n")
		found := false
		for i, line := range lines {
			if strings.HasPrefix(line, key+"=") {
				lines[i] = key + "=" + value
				found = true
			}
		}
		if !found {
			t.Fatalf("receipt field %s not found", key)
		}
		return strings.Join(lines, "\n")
	})
}

func d10AssertNoDockerMutation(t *testing.T, fake *fakeLabDocker) {
	t.Helper()
	for _, call := range fake.calls {
		fields := strings.Fields(call)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "tag", "build", "run", "rmi", "rm", "container":
			t.Fatalf("Docker mutation command %q was invoked: %v", fields[0], fake.calls)
		}
	}
}

func TestD10LabVerifiedSourceProvenance(t *testing.T) {
	runtimeID := "sha256:" + strings.Repeat("1", 64)

	t.Run("release-clean binds exact committed snapshot and controlled driver build", func(t *testing.T) {
		t.Setenv("GOWORK", "off")
		t.Setenv("GOENV", "off")
		t.Setenv("GOFLAGS", "")
		repo := newLabSourceFixtureRepo(t)
		fake, receipt, manifestPath := validFakeLabReleaseFixture(t, repo, runtimeID, "rbee-d10-runtime-test")
		evidence := filepath.Join(t.TempDir(), "evidence")
		if err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath,
			ExpectedRuntimeID: fake.runtimeID,
		}, fake); err != nil {
			t.Fatalf("release-clean verified source qualification failed: %v", err)
		}
		manifest := readLabFileRequired(t, filepath.Join(evidence, "derived-image-manifest.txt"))
		wants := map[string]string{
			"qualification_mode":                       "release_qualified",
			"release_receipt_verified":                 "true",
			"verified_source_binding":                  "true",
			"verified_source_mode":                     "release-clean",
			"verified_source_snapshot_manifest_sha256": receipt.SourceManifestSHA,
			"verified_source_context_manifest_sha256":  receipt.ContextManifestSHA,
			"verified_source_tree_files":               strings.TrimSpace(receipt.Fields["source_tree_files"]),
			"verified_context_files":                   strings.TrimSpace(receipt.Fields["context_files"]),
			"verified_candidate_patch_sha256":          "none",
			"lab_driver_build_toolchain":               "go1.26.12",
			"lab_driver_build_gowork":                  "off",
			"lab_driver_build_goenv":                   "off",
			"lab_driver_build_goflags":                 "empty",
			"lab_driver_build_goproxy":                 "off",
			"lab_driver_build_gosumdb":                 "sum.golang.org",
			"lab_driver_build_cgo_enabled":             "0",
			"lab_driver_build_goos":                    "linux",
			"lab_driver_build_goarch":                  "amd64",
			"lab_driver_build_goamd64":                 "v1",
			"lab_driver_build_module_verify":           "passed",
		}
		for key, want := range wants {
			if got := d10LabField(t, manifest, key); got != want {
				t.Fatalf("manifest %s = %q, want %q", key, got, want)
			}
		}
		if !labHex64Pattern.MatchString(d10LabField(t, manifest, "lab_driver_sha256")) {
			t.Fatalf("manifest lab_driver_sha256 is not a canonical digest:\n%s", manifest)
		}
		if strings.Contains(manifest, "ad_hoc_not_release_qualified") {
			t.Fatalf("release-qualified manifest is mislabelled:\n%s", manifest)
		}
		binding := readLabFileRequired(t, filepath.Join(evidence, "source-receipt-binding.txt"))
		for key, want := range map[string]string{
			"source_build_manifest_sha256":             receipt.ManifestSHA256,
			"source_base_rev":                          receipt.BaseRev,
			"build_mode":                               "release-clean",
			"candidate_patch_sha256":                   "none",
			"verified_source_snapshot_manifest_sha256": receipt.SourceManifestSHA,
			"verified_source_context_manifest_sha256":  receipt.ContextManifestSHA,
			"verified_source_mode":                     "release-clean",
			"verified_candidate_patch_sha256":          "none",
			"lab_driver_build_toolchain":               "go1.26.12",
			"verified":                                 "true",
		} {
			if got := d10LabField(t, binding, key); got != want {
				t.Fatalf("binding %s = %q, want %q", key, got, want)
			}
		}
		if _, statErr := os.Stat(filepath.Join(evidence, "FAILED")); !os.IsNotExist(statErr) {
			t.Fatalf("successful verified qualification wrote FAILED: %v", statErr)
		}
	})

	t.Run("candidate-snapshot binds exact candidate patch and rebuilt driver source", func(t *testing.T) {
		repo := newLabSourceFixtureRepo(t)
		patchPath, patchSHA := makeLabCandidatePatch(t, repo,
			"internal/desktop/native/testdata/container_lab/driver/main.go",
			"package main\n\nvar candidateFixtureMarker = \"d10-candidate\"\n\nfunc main() {}\n")
		fake, receipt, manifestPath := validFakeLabCandidateFixture(t, repo, runtimeID, "rbee-d10-candidate-runtime", patchPath)
		if receipt.Fields["build_mode"] != "candidate-snapshot" || receipt.PatchSHA != patchSHA {
			t.Fatalf("candidate fixture receipt mode/patch = %q/%s, want candidate-snapshot/%s", receipt.Fields["build_mode"], receipt.PatchSHA, patchSHA)
		}
		evidence := filepath.Join(t.TempDir(), "evidence")
		if err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath,
			ExpectedRuntimeID: fake.runtimeID,
			CandidatePatch:    patchPath,
		}, fake); err != nil {
			t.Fatalf("candidate-snapshot verified source qualification failed: %v", err)
		}
		manifest := readLabFileRequired(t, filepath.Join(evidence, "derived-image-manifest.txt"))
		for key, want := range map[string]string{
			"verified_source_mode":                     "candidate-snapshot",
			"verified_candidate_patch_sha256":          patchSHA,
			"verified_source_snapshot_manifest_sha256": receipt.SourceManifestSHA,
			"verified_source_context_manifest_sha256":  receipt.ContextManifestSHA,
			"lab_driver_build_toolchain":               "go1.26.12",
			"lab_driver_build_cgo_enabled":             "0",
			"lab_driver_build_module_verify":           "passed",
		} {
			if got := d10LabField(t, manifest, key); got != want {
				t.Fatalf("manifest %s = %q, want %q", key, got, want)
			}
		}
		if !labHex64Pattern.MatchString(d10LabField(t, manifest, "lab_driver_sha256")) {
			t.Fatalf("candidate driver digest is malformed:\n%s", manifest)
		}
		binding := readLabFileRequired(t, filepath.Join(evidence, "source-receipt-binding.txt"))
		if got := d10LabField(t, binding, "verified_candidate_patch_sha256"); got != patchSHA {
			t.Fatalf("binding verified_candidate_patch_sha256 = %q, want %q", got, patchSHA)
		}
		if got := d10LabField(t, binding, "verified_source_mode"); got != "candidate-snapshot" {
			t.Fatalf("binding verified_source_mode = %q", got)
		}
	})

	t.Run("candidate patch is mandatory and exact for candidate-snapshot receipts", func(t *testing.T) {
		repo := newLabSourceFixtureRepo(t)
		patchPath, _ := makeLabCandidatePatch(t, repo, "docs/fixture.md", "candidate docs\n")
		fake, _, manifestPath := validFakeLabCandidateFixture(t, repo, runtimeID, "rbee-d10-candidate-required", patchPath)
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath,
			ExpectedRuntimeID: fake.runtimeID,
		}, fake)
		d10RequireReceiptFailure(t, err, evidence, fake, "requires the exact candidate patch")

		otherPatch, _ := makeLabCandidatePatch(t, repo, "docs/fixture.md", "a different candidate docs\n")
		evidence = filepath.Join(t.TempDir(), "evidence-other")
		fake2, _, manifestPath2 := validFakeLabCandidateFixture(t, repo, runtimeID, "rbee-d10-candidate-other", patchPath)
		err = runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake2.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath2,
			ExpectedRuntimeID: fake2.runtimeID,
			CandidatePatch:    otherPatch,
		}, fake2)
		d10RequireReceiptFailure(t, err, evidence, fake2, "mode/patch identity does not match receipt")

		missingPath := filepath.Join(t.TempDir(), "missing.patch")
		evidence = filepath.Join(t.TempDir(), "evidence-missing")
		fake3, _, manifestPath3 := validFakeLabCandidateFixture(t, repo, runtimeID, "rbee-d10-candidate-missing", patchPath)
		err = runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake3.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath3,
			ExpectedRuntimeID: fake3.runtimeID,
			CandidatePatch:    missingPath,
		}, fake3)
		d10RequireReceiptFailure(t, err, evidence, fake3, "candidate patch is unavailable")

		// A release-clean receipt must reject a candidate patch argument.
		cleanRepo := newLabSourceFixtureRepo(t)
		cleanFake, _, cleanManifest := validFakeLabReleaseFixture(t, cleanRepo, runtimeID, "rbee-d10-clean-reject-patch")
		evidence = filepath.Join(t.TempDir(), "evidence-clean-patch")
		err = runContainerLabQualificationWithOptions(cleanRepo, containerLabOptions{
			RuntimeRef:        cleanFake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    cleanManifest,
			ExpectedRuntimeID: cleanFake.runtimeID,
			CandidatePatch:    patchPath,
		}, cleanFake)
		d10RequireReceiptFailure(t, err, evidence, cleanFake, "candidate patch is not permitted for a release-clean")
	})

	t.Run("changed working tree source with unchanged HEAD fails before Docker", func(t *testing.T) {
		repo := newLabSourceFixtureRepo(t)
		patchPath, _ := makeLabCandidatePatch(t, repo, "docs/fixture.md", "candidate docs\n")
		fake, _, manifestPath := validFakeLabCandidateFixture(t, repo, runtimeID, "rbee-d10-driver-change", patchPath)
		writeLabSourceFixtureFile(t, repo, "internal/desktop/native/testdata/container_lab/driver/main.go", "package main\n\nvar unverified = 1\n\nfunc main() {}\n", 0o644)
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath,
			ExpectedRuntimeID: fake.runtimeID,
			CandidatePatch:    patchPath,
		}, fake)
		d10RequireReceiptFailure(t, err, evidence, fake, "does not match verified receipt source")

		cleanRepo := newLabSourceFixtureRepo(t)
		cleanFake, _, cleanManifest := validFakeLabReleaseFixture(t, cleanRepo, runtimeID, "rbee-d10-clean-driver-change")
		writeLabSourceFixtureFile(t, cleanRepo, "internal/desktop/native/testdata/container_lab/driver/main.go", "package main\n\nvar unverified = 1\n\nfunc main() {}\n", 0o644)
		evidence = filepath.Join(t.TempDir(), "evidence-clean")
		err = runContainerLabQualificationWithOptions(cleanRepo, containerLabOptions{
			RuntimeRef:        cleanFake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    cleanManifest,
			ExpectedRuntimeID: cleanFake.runtimeID,
		}, cleanFake)
		d10RequireReceiptFailure(t, err, evidence, cleanFake, "clean worktree")
	})

	t.Run("changed qualification helper source fails before Docker", func(t *testing.T) {
		repo := newLabSourceFixtureRepo(t)
		patchPath, _ := makeLabCandidatePatch(t, repo, "docs/fixture.md", "candidate docs\n")
		fake, _, manifestPath := validFakeLabCandidateFixture(t, repo, runtimeID, "rbee-d10-helper-change", patchPath)
		writeLabSourceFixtureFile(t, repo, "internal/desktop/native/container_lab_fixture_test.go", "//go:build ignore\n\npackage native\n\nconst fixtureHelperMarker = \"changed\"\n", 0o644)
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath,
			ExpectedRuntimeID: fake.runtimeID,
			CandidatePatch:    patchPath,
		}, fake)
		d10RequireReceiptFailure(t, err, evidence, fake, "does not match verified receipt source")
	})

	t.Run("source manifest evidence mismatch mode path and bytes fail before Docker", func(t *testing.T) {
		t.Run("evidence manifest bytes mismatch", func(t *testing.T) {
			repo := newLabSourceFixtureRepo(t)
			fake, receipt, manifestPath := validFakeLabReleaseFixture(t, repo, runtimeID, "rbee-d10-manifest-bytes")
			path := filepath.Join(filepath.Dir(manifestPath), "source-manifest.txt")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read source manifest: %v", err)
			}
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			if !strings.HasPrefix(lines[1], "644 ") {
				t.Fatalf("unexpected fixture manifest entry: %q", lines[1])
			}
			lines[1] = "755 " + strings.TrimPrefix(lines[1], "644 ")
			modified := strings.Join(lines, "\n") + "\n"
			if err := os.WriteFile(path, []byte(modified), 0o600); err != nil {
				t.Fatalf("write modified source manifest: %v", err)
			}
			sum := sha256.Sum256([]byte(modified))
			d10MutateReceiptField(t, manifestPath, "source_manifest_sha256", hex.EncodeToString(sum[:]))
			if receipt.PatchSHA != "none" {
				t.Fatal("fixture receipt patch mismatch")
			}
			evidence := filepath.Join(t.TempDir(), "evidence")
			err = runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: fake.runtimeID,
			}, fake)
			d10RequireReceiptFailure(t, err, evidence, fake, "verified source manifest does not match receipt source identity")
		})

		t.Run("working tree mode mismatch", func(t *testing.T) {
			repo := newLabSourceFixtureRepo(t)
			patchPath, _ := makeLabCandidatePatch(t, repo, "docs/fixture.md", "candidate docs\n")
			fake, _, manifestPath := validFakeLabCandidateFixture(t, repo, runtimeID, "rbee-d10-mode-mismatch", patchPath)
			target := filepath.Join(repo, "pkg", "fixture", "fixture.go")
			if err := os.Chmod(target, 0o755); err != nil {
				t.Fatalf("chmod fixture source: %v", err)
			}
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: fake.runtimeID,
				CandidatePatch:    patchPath,
			}, fake)
			d10RequireReceiptFailure(t, err, evidence, fake, "qualification working tree source mode mismatch")
		})

		t.Run("working tree path mismatch", func(t *testing.T) {
			repo := newLabSourceFixtureRepo(t)
			patchPath, _ := makeLabCandidatePatch(t, repo, "docs/fixture.md", "candidate docs\n")
			fake, _, manifestPath := validFakeLabCandidateFixture(t, repo, runtimeID, "rbee-d10-path-mismatch", patchPath)
			if err := os.Rename(filepath.Join(repo, "pkg", "fixture", "fixture.go"), filepath.Join(repo, "pkg", "fixture", "renamed.go")); err != nil {
				t.Fatalf("rename fixture source: %v", err)
			}
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: fake.runtimeID,
				CandidatePatch:    patchPath,
			}, fake)
			d10RequireReceiptFailure(t, err, evidence, fake, "qualification working tree source is missing or not regular")
		})
	})

	t.Run("ambient Go environment contamination fails before Docker", func(t *testing.T) {
		cases := []struct {
			name, key, value, want string
		}{
			{"GOFLAGS", "GOFLAGS", "-mod=readonly", "GOFLAGS contamination"},
			{"GOWORK", "GOWORK", "/tmp/ambient-go.work", "GOWORK contamination"},
			{"GOENV", "GOENV", "/tmp/ambient-go.env", "GOENV contamination"},
			{"GOTOOLCHAIN", "GOTOOLCHAIN", "auto", "unsupported GOTOOLCHAIN"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				repo := newLabSourceFixtureRepo(t)
				fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, runtimeID, "rbee-d10-env-"+strings.ToLower(tc.name))
				t.Setenv(tc.key, tc.value)
				evidence := filepath.Join(t.TempDir(), "evidence")
				err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
					RuntimeRef:        fake.runtimeRef,
					EvidenceDir:       evidence,
					SourceManifest:    manifestPath,
					ExpectedRuntimeID: fake.runtimeID,
				}, fake)
				d10RequireReceiptFailure(t, err, evidence, fake, tc.want)
			})
		}
	})

	t.Run("unsupported Go toolchain fails before Docker", func(t *testing.T) {
		repo := newLabSourceFixtureRepo(t)
		fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, runtimeID, "rbee-d10-toolchain")
		fakeBin := t.TempDir()
		script := "#!/usr/bin/env bash\n" +
			"if [ \"${1:-}\" = env ]; then\n" +
			"  printf '{\"GOCACHE\":\"/media/data/opencode/.runtime/gocache\",\"GOMODCACHE\":\"/home/pzaino/go/pkg/mod\",\"GOPATH\":\"/home/pzaino/go\",\"GOVERSION\":\"go1.27.4\"}\\n'\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 99\n"
		goPath := filepath.Join(fakeBin, "go")
		if err := os.WriteFile(goPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake go toolchain: %v", err)
		}
		if err := os.Chmod(goPath, 0o755); err != nil {
			t.Fatalf("chmod fake go toolchain: %v", err)
		}
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		evidence := filepath.Join(t.TempDir(), "evidence")
		err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
			RuntimeRef:        fake.runtimeRef,
			EvidenceDir:       evidence,
			SourceManifest:    manifestPath,
			ExpectedRuntimeID: fake.runtimeID,
		}, fake)
		d10RequireReceiptFailure(t, err, evidence, fake, "requires Go 1.26.12")
	})

	t.Run("extra workspace environment and helper files are refused before Docker", func(t *testing.T) {
		cases := []struct {
			name, rel string
		}{
			{"go.work", "go.work"},
			{"go.env", "go.env"},
			{".env", ".env"},
			{"native helper", "internal/desktop/native/d10_extra_helper_test.go"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				repo := newLabSourceFixtureRepo(t)
				patchPath, _ := makeLabCandidatePatch(t, repo, "docs/fixture.md", "candidate docs\n")
				fake, _, manifestPath := validFakeLabCandidateFixture(t, repo, runtimeID, "rbee-d10-extra-"+strings.ReplaceAll(tc.name, " ", "-"), patchPath)
				writeLabSourceFixtureFile(t, repo, tc.rel, "extra fixture material\n", 0o644)
				evidence := filepath.Join(t.TempDir(), "evidence")
				err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
					RuntimeRef:        fake.runtimeRef,
					EvidenceDir:       evidence,
					SourceManifest:    manifestPath,
					ExpectedRuntimeID: fake.runtimeID,
					CandidatePatch:    patchPath,
				}, fake)
				want := "unexpected qualification source file outside verified receipt: " + tc.rel
				if tc.rel == "go.work" {
					want = "caller Go workspace file is not permitted"
				}
				d10RequireReceiptFailure(t, err, evidence, fake, want)
			})
		}

		t.Run("ancestor Go workspace", func(t *testing.T) {
			repo := newLabSourceFixtureRepo(t)
			fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, runtimeID, "rbee-d10-ancestor-work")
			ancestorWork := filepath.Join(filepath.Dir(repo), "go.work")
			if err := os.WriteFile(ancestorWork, []byte("go 1.26.12\n"), 0o644); err != nil {
				t.Fatalf("write ancestor go.work: %v", err)
			}
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: fake.runtimeID,
			}, fake)
			d10RequireReceiptFailure(t, err, evidence, fake, "caller Go workspace file is not permitted")
		})
	})

	t.Run("image identity label and stale evidence refusals do not mutate Docker", func(t *testing.T) {
		t.Run("wrong expected runtime ID", func(t *testing.T) {
			repo := newLabSourceFixtureRepo(t)
			fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, runtimeID, "rbee-d10-wrong-expected")
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: "sha256:" + strings.Repeat("9", 64),
			}, fake)
			d10RequireReceiptFailure(t, err, evidence, fake, "expected runtime image ID")
		})

		t.Run("resolved immutable image ID mismatch", func(t *testing.T) {
			repo := newLabSourceFixtureRepo(t)
			fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, runtimeID, "rbee-d10-id-mismatch")
			fake.tags[fake.runtimeRef] = fake.otherID
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: fake.runtimeID,
			}, fake)
			if err == nil || !strings.Contains(err.Error(), "does not match expected receipt runtime image ID") {
				t.Fatalf("resolved ID mismatch error = %v", err)
			}
			if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("ID mismatch wrote success manifest: %v", statErr)
			}
			if fake.baseAlias != "" || len(fake.removedTags) != 0 || len(fake.removedIDs) != 0 || len(fake.removedCtrs) != 0 {
				t.Fatalf("ID mismatch mutated image/container resources: alias=%q tags=%v ids=%v ctrs=%v", fake.baseAlias, fake.removedTags, fake.removedIDs, fake.removedCtrs)
			}
			d10AssertNoDockerMutation(t, fake)
		})

		t.Run("wrong runtime label", func(t *testing.T) {
			repo := newLabSourceFixtureRepo(t)
			fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, runtimeID, "rbee-d10-label-mismatch")
			fake.images[fake.runtimeID].labels["rbee.container.patch_sha256"] = strings.Repeat("0", 64)
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: fake.runtimeID,
			}, fake)
			if err == nil || !strings.Contains(err.Error(), "runtime image label") {
				t.Fatalf("wrong label error = %v", err)
			}
			if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("wrong label wrote success manifest: %v", statErr)
			}
			if fake.baseAlias != "" || len(fake.removedTags) != 0 || len(fake.removedIDs) != 0 || len(fake.removedCtrs) != 0 {
				t.Fatalf("wrong label mutated image/container resources: alias=%q tags=%v ids=%v ctrs=%v", fake.baseAlias, fake.removedTags, fake.removedIDs, fake.removedCtrs)
			}
			d10AssertNoDockerMutation(t, fake)
		})

		t.Run("stale evidence directory", func(t *testing.T) {
			repo := newLabSourceFixtureRepo(t)
			fake, _, manifestPath := validFakeLabReleaseFixture(t, repo, runtimeID, "rbee-d10-stale")
			evidence := filepath.Join(t.TempDir(), "evidence")
			if err := os.Mkdir(evidence, 0o700); err != nil {
				t.Fatalf("mkdir stale evidence: %v", err)
			}
			if err := os.WriteFile(filepath.Join(evidence, "old.txt"), []byte("stale\n"), 0o600); err != nil {
				t.Fatalf("write stale evidence: %v", err)
			}
			err := runContainerLabQualificationWithOptions(repo, containerLabOptions{
				RuntimeRef:        fake.runtimeRef,
				EvidenceDir:       evidence,
				SourceManifest:    manifestPath,
				ExpectedRuntimeID: fake.runtimeID,
			}, fake)
			if err == nil || !strings.Contains(err.Error(), "evidence directory already exists") {
				t.Fatalf("stale evidence error = %v", err)
			}
			if got := readLabFileRequired(t, filepath.Join(evidence, "old.txt")); got != "stale\n" {
				t.Fatalf("stale evidence modified: %q", got)
			}
			if len(fake.calls) != 0 {
				t.Fatalf("stale evidence refusal reached Docker: %v", fake.calls)
			}
		})
	})

}
