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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestD11LabAliasAttemptCleanup(t *testing.T) {
	repo := newLabSourceFixtureRepo(t)
	fake := newFakeLabDocker()
	aliasTagAttempted := false
	scripted := &scriptedLabDocker{
		inner: fake,
		intercept: func(args []string, stdout, stderr string, code int, err error) (string, string, int, error) {
			if len(args) >= 3 && args[0] == "tag" && strings.HasPrefix(args[2], "rbee-d08-lab-base-") {
				// inner.Run has already mutated the fake daemon tag state; return
				// a synthetic client error after the side effect.
				aliasTagAttempted = true
				return "", "simulated lab alias tag client failure after mutation\n", 37, nil
			}
			return stdout, stderr, code, err
		},
	}
	evidence := filepath.Join(t.TempDir(), "evidence")
	err := runContainerLabQualification(repo, fake.runtimeRef, evidence, scripted)
	if err == nil || !strings.Contains(err.Error(), "bind runtime image alias failed") {
		t.Fatalf("lab alias mutation/error result = %v, want bind runtime image alias failure", err)
	}
	if !aliasTagAttempted {
		t.Fatal("lab alias tag command was not attempted")
	}
	if _, ok := fake.tags[fake.runtimeRef]; !ok {
		t.Fatal("lab alias cleanup removed original runtime tag")
	}
	if _, ok := fake.tags[fake.baseAlias]; ok {
		t.Fatalf("lab alias mutation/error leaked temporary base alias: tags=%v", fake.tags)
	}
	if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("failed lab qualification wrote success manifest: %v", statErr)
	}
	failed := readLabFileRequired(t, filepath.Join(evidence, "FAILED"))
	for _, want := range []string{
		"owned_base_alias=" + fake.baseAlias,
		"owned_runtime_image_id=" + fake.runtimeID,
		"error=",
	} {
		if !strings.Contains(failed, want) {
			t.Fatalf("lab FAILED evidence missing %q:\n%s", want, failed)
		}
	}
}
