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
	"strings"
	"testing"
)

func requireBuildGo(t *testing.T) string {
	t.Helper()
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("go toolchain is required for build fixture tests: %v", err)
	}
	versionCmd := exec.Command(goPath, "env", "GOVERSION")
	versionOut, err := versionCmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(versionOut)) != "go1.26.12" {
		t.Skipf("build fixture requires Go 1.26.12 on PATH (got %q, %v)", strings.TrimSpace(string(versionOut)), err)
	}
	return goPath
}

func makeExecutableShim(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	writeFixtureFile(t, path, body, 0o755)
	return path
}

func TestD07BuildScriptControlledEnvironmentAndToolIdentity(t *testing.T) {
	goPath := requireBuildGo(t)
	realGCC, err := exec.LookPath("gcc")
	if err != nil {
		t.Skipf("gcc is required for cgo build fixture tests: %v", err)
	}
	realGCC, err = filepath.Abs(realGCC)
	if err != nil {
		t.Fatalf("resolve gcc path: %v", err)
	}
	realGo, err := filepath.Abs(goPath)
	if err != nil {
		t.Fatalf("resolve go path: %v", err)
	}

	t.Run("caller compiler flags architecture tool settings and caches cannot drift build", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		writeFixtureFile(t, filepath.Join(fixture.repo, "internal", "example", "cgo.go"), `package example

/*
int fixture_add(int a, int b) { return a + b; }
*/
import "C"

func FixtureAdd(a, b int) int { return int(C.fixture_add(C.int(a), C.int(b))) }
`, 0o644)
		fixture.rev = commitFixture(t, fixture.repo, "add cgo fixture")

		shimDir := t.TempDir()
		gccLog := filepath.Join(t.TempDir(), "gcc.log")
		makeExecutableShim(t, shimDir, "gcc", fmt.Sprintf(`#!/usr/bin/env bash
printf '%%s\n' "$*" >> "$FAKE_GCC_LOG"
exec %q "$@"
`, realGCC))

		outDir := filepath.Join(t.TempDir(), "controlled-out")
		output, err := runFixtureBuild(t, fixture, outDir, nil,
			"PATH="+shimDir+":"+os.Getenv("PATH"),
			"FAKE_GCC_LOG="+gccLog,
			"CGO_CFLAGS=-DHOSTILE_D07_MARKER=1",
			"CGO_CPPFLAGS=-DHOSTILE_D07_CPP=1",
			"CGO_CXXFLAGS=-DHOSTILE_D07_CXX=1",
			"CGO_FFLAGS=-DHOSTILE_D07_FFLAGS=1",
			"CGO_LDFLAGS=-DHOSTILE_D07_LDFLAGS=1",
			"CGO_CFLAGS_ALLOW=.*",
			"CGO_CFLAGS_DISALLOW=.*",
			"CGO_CPPFLAGS_ALLOW=.*",
			"CGO_CPPFLAGS_DISALLOW=.*",
			"CGO_CXXFLAGS_ALLOW=.*",
			"CGO_CXXFLAGS_DISALLOW=.*",
			"CGO_FFLAGS_ALLOW=.*",
			"CGO_FFLAGS_DISALLOW=.*",
			"CGO_LDFLAGS_ALLOW=.*",
			"CGO_LDFLAGS_DISALLOW=.*",
			"CXX=/bin/false",
			"CC=/bin/false",
			"GOEXPERIMENT=hostile-experiment",
			"GOAMD64=v3",
			"GOARCH=arm64",
			"GOOS=windows",
			"CGO_ENABLED=0",
			"GOROOT=/nonexistent-hostile-goroot",
			"GOTOOLDIR=/nonexistent-hostile-tool-dir",
			"PKG_CONFIG=/bin/false",
			"PKG_CONFIG_PATH=/nonexistent-pkg-config",
			"PKG_CONFIG_LIBDIR=/nonexistent-pkg-libdir",
			"PKG_CONFIG_SYSROOT_DIR=/nonexistent-pkg-sysroot",
			"CPATH=/nonexistent-cpath",
			"C_INCLUDE_PATH=/nonexistent-c-include",
			"LIBRARY_PATH=/nonexistent-library-path",
			"GOCACHEPROG=/bin/false",
			"GOTMPDIR=/nonexistent-gotmp",
			"GOFLAGS=-tags=hostile",
			"GOTOOLCHAIN=go1.26.10",
			"GOPROXY=https://invalid.example",
			"GOWORK=/nonexistent/go.work",
			"GOENV=/nonexistent/go/env",
		)
		if err != nil {
			t.Fatalf("controlled build failed: %v\n%s", err, output)
		}
		manifestPath := filepath.Join(outDir, "build-manifest.txt")
		wants := map[string]string{
			"build_mode":                    "release-clean",
			"source_base_rev":               fixture.rev,
			"go_version":                    "go1.26.12",
			"gotoolchain":                   "local",
			"goos":                          "linux",
			"goarch":                        "amd64",
			"goamd64":                       "v1",
			"cgo_enabled":                   "1",
			"go_work":                       "off",
			"go_env":                        "disabled",
			"go_flags":                      "unset",
			"go_proxy":                      "off",
			"go_sumdb":                      "sum.golang.org",
			"go_experiment":                 "unset",
			"cc":                            "gcc",
			"cxx":                           "default-g++",
			"pkg_config":                    "default-pkg-config",
			"cgo_cflags":                    "-O2 -g",
			"cgo_cppflags":                  "empty",
			"cgo_cxxflags":                  "-O2 -g",
			"cgo_fflags":                    "-O2 -g",
			"cgo_ldflags":                   "-O2 -g",
			"cgo_allow_disallow":            "unset",
			"compiler_env":                  "cleared",
			"gotmpdir":                      "private-build-workdir",
			"gocacheprog":                   "unset",
			"go_binary":                     realGo,
			"artifact.rbee.ldd_kind":        "static-verified",
			"artifact.rbee_deploy.ldd_kind": "static-verified",
		}
		for key, want := range wants {
			if got := manifestField(t, manifestPath, key); got != want {
				t.Fatalf("manifest %s = %q, want %q", key, got, want)
			}
		}
		manifestData, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatalf("read manifest: %v", err)
		}
		for _, forbidden := range []string{"HOSTILE_D07_MARKER", "HOSTILE_D07_CPP", "hostile-experiment", "/bin/false", "/nonexistent"} {
			if strings.Contains(string(manifestData), forbidden) {
				t.Fatalf("build manifest contains hostile caller value %q:\n%s", forbidden, manifestData)
			}
		}
		buildInfo, err := os.ReadFile(filepath.Join(outDir, "build-info.txt"))
		if err != nil {
			t.Fatalf("read build info: %v", err)
		}
		for _, want := range []string{
			"\tbuild\tCGO_ENABLED=1\n",
			"\tbuild\tGOARCH=amd64\n",
			"\tbuild\tGOOS=linux\n",
			"\tbuild\tGOAMD64=v1\n",
			"go1.26.12",
		} {
			if !strings.Contains(string(buildInfo), want) {
				t.Fatalf("build info missing %q:\n%s", want, buildInfo)
			}
		}
		if strings.Contains(string(buildInfo), "GOAMD64=v3") {
			t.Fatalf("inherited GOAMD64=v3 reached artifact build info:\n%s", buildInfo)
		}
		gccData, err := os.ReadFile(gccLog)
		if err != nil {
			t.Fatalf("read gcc shim log: %v", err)
		}
		if len(gccData) == 0 {
			t.Fatal("cgo fixture build did not invoke controlled gcc")
		}
		for _, forbidden := range []string{"HOSTILE_D07_MARKER", "HOSTILE_D07_CPP", "HOSTILE_D07_CXX", "HOSTILE_D07_FFLAGS", "HOSTILE_D07_LDFLAGS"} {
			if strings.Contains(string(gccData), forbidden) {
				t.Fatalf("inherited compiler flag %q reached gcc:\n%s", forbidden, gccData)
			}
		}
		if !strings.Contains(string(gccData), "-O2 -g") {
			t.Fatalf("controlled default CGO flags were not observed by gcc:\n%s", gccData)
		}
	})

	t.Run("wrong architecture detected from toolchain and ELF inspection rejects", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		shimDir := t.TempDir()
		makeExecutableShim(t, shimDir, "go", fmt.Sprintf(`#!/usr/bin/env bash
if [ "${1:-}" = env ] && [ "${2:-}" = GOARCH ]; then
  echo arm64
  exit 0
fi
exec %q "$@"
`, realGo))
		outDir := filepath.Join(t.TempDir(), "wrong-arch-out")
		output, err := runFixtureBuild(t, fixture, outDir, nil, "PATH="+shimDir+":"+os.Getenv("PATH"))
		if err == nil || !strings.Contains(output, "requires linux/amd64") {
			t.Fatalf("wrong architecture fixture result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("wrong architecture build left output: %v", statErr)
		}

		readelfShimDir := t.TempDir()
		makeExecutableShim(t, readelfShimDir, "readelf", `#!/usr/bin/env bash
echo "Class: ELF64"
echo "Machine: AArch64"
exit 0
`)
		outDir = filepath.Join(t.TempDir(), "wrong-elf-out")
		output, err = runFixtureBuild(t, fixture, outDir, nil, "PATH="+readelfShimDir+":"+os.Getenv("PATH"))
		if err == nil || !strings.Contains(output, "ELF machine is not x86-64") {
			t.Fatalf("wrong ELF machine result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("wrong ELF build left output: %v", statErr)
		}

		fileShimDir := t.TempDir()
		makeExecutableShim(t, fileShimDir, "file", `#!/usr/bin/env bash
echo "ELF 64-bit LSB executable, ARM aarch64, statically linked"
exit 0
`)
		outDir = filepath.Join(t.TempDir(), "wrong-file-out")
		output, err = runFixtureBuild(t, fixture, outDir, nil, "PATH="+fileShimDir+":"+os.Getenv("PATH"))
		if err == nil || !strings.Contains(output, "not a linux/amd64 ELF executable") {
			t.Fatalf("wrong file architecture result = %v\n%s", err, output)
		}
		if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
			t.Fatalf("wrong file build left output: %v", statErr)
		}
	})

	t.Run("ldd invocation failure and unresolved dependencies reject static misclassification", func(t *testing.T) {
		fixture := newSnapshotFixture(t)
		for name, script := range map[string]string{
			"ldd invocation failure": `#!/usr/bin/env bash
echo "ldd: simulated failure" >&2
exit 2
`,
			"unresolved dependency": `#!/usr/bin/env bash
echo "libmissing.so => not found"
exit 0
`,
		} {
			t.Run(name, func(t *testing.T) {
				shimDir := t.TempDir()
				makeExecutableShim(t, shimDir, "ldd", script)
				outDir := filepath.Join(t.TempDir(), "ldd-out")
				output, err := runFixtureBuild(t, fixture, outDir, nil, "PATH="+shimDir+":"+os.Getenv("PATH"))
				if err == nil {
					t.Fatalf("build accepted hostile ldd %s: %s", name, output)
				}
				want := "ldd failed with exit 2"
				if name == "unresolved dependency" {
					want = "unresolved shared library dependencies"
				}
				if !strings.Contains(output, want) {
					t.Fatalf("hostile ldd result = %v\n%s", err, output)
				}
				if _, statErr := os.Lstat(outDir); !os.IsNotExist(statErr) {
					t.Fatalf("hostile ldd build left output: %v", statErr)
				}
			})
		}
	})
}
