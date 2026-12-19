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
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

type fakeLabImage struct {
	id     string
	labels map[string]string
}

type fakeLabContainer struct {
	id    string
	name  string
	image string
}

type fakeLabDocker struct {
	runtimeRef             string
	runtimeID              string
	runtimeIDRaw           string
	derivedID              string
	otherID                string
	baseAlias              string
	derivedTag             string
	runtimeTags            []string
	tags                   map[string]string
	images                 map[string]*fakeLabImage
	containers             map[string]fakeLabContainer
	calls                  []string
	removedTags            []string
	removedIDs             []string
	removedCtrs            []string
	runImages              []string
	dockerfile             string
	buildLabels            []string
	iidOverride            string
	buildCode              int
	derivedLabelOverride   string
	runtimeLabelOverride   string
	packageRuntimeOverride string
	packageDerivedOverride string
	hashRuntimeOverride    string
	hashDerivedOverride    string
	positiveCode           int
	positiveOut            string
	positiveErr            string
	negativeCode           int
	negativeOut            string
	negativeErr            string
	reportChecks           []string
	reportEvents           map[string]int
	mutateAliasAfterBuild  bool
	retagDerivedAfterBuild bool
	failRemoveContainers   bool
	preexistingLabTag      bool
	contextName            string
	contextCode            int
	versionCode            int
	clientVersion          string
	serverVersion          string
	buildxVersionCode      int
	buildxVersionRaw       string
	builderInspectCode     int
	builderInspectRaw      string
	lastBuildArgs          []string
}

func newFakeLabDocker() *fakeLabDocker {
	runtimeID := "sha256:" + strings.Repeat("1", 64)
	derivedID := "sha256:" + strings.Repeat("2", 64)
	otherID := "sha256:" + strings.Repeat("3", 64)
	f := &fakeLabDocker{
		runtimeRef:   "rbee-d08-runtime:test",
		runtimeID:    runtimeID,
		derivedID:    derivedID,
		otherID:      otherID,
		runtimeTags:  []string{"rbee-d08-runtime:test"},
		tags:         map[string]string{"rbee-d08-runtime:test": runtimeID},
		images:       map[string]*fakeLabImage{runtimeID: {id: runtimeID, labels: map[string]string{}}, otherID: {id: otherID, labels: map[string]string{}}},
		containers:   map[string]fakeLabContainer{},
		positiveCode: 0,
		negativeCode: 1,
	}
	return f
}

func (f *fakeLabDocker) imageTags(id string) []string {
	var tags []string
	for tag, mapped := range f.tags {
		if mapped == id {
			tags = append(tags, tag)
		}
	}
	sort.Strings(tags)
	return tags
}

func (f *fakeLabDocker) addImage(id string, labels map[string]string) {
	f.images[id] = &fakeLabImage{id: id, labels: labels}
}

func (f *fakeLabDocker) resolveImage(target string) (*fakeLabImage, bool) {
	if strings.HasPrefix(target, "sha256:") {
		img, ok := f.images[target]
		return img, ok
	}
	if id, ok := f.tags[target]; ok {
		img, ok := f.images[id]
		return img, ok
	}
	return nil, false
}

var fakeLabLabelQuery = regexp.MustCompile(`Config\.Labels "([^"]+)"`)

func (f *fakeLabDocker) Run(args ...string) (string, string, int, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if len(args) == 0 {
		return "", "empty docker command", 1, nil
	}
	switch args[0] {
	case "context":
		if len(args) >= 2 && args[1] == "show" {
			if f.contextCode != 0 {
				return "", "fake context failure\n", f.contextCode, nil
			}
			name := f.contextName
			if name == "" {
				name = "default"
			}
			return name + "\n", "", 0, nil
		}
		return "", "unsupported context command", 1, nil
	case "version":
		if f.versionCode != 0 {
			return "", "fake version failure\n", f.versionCode, nil
		}
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "Server.Version") {
			version := f.serverVersion
			if version == "" {
				version = "29.9.2-ce"
			}
			return version + "\n", "", 0, nil
		}
		version := f.clientVersion
		if version == "" {
			version = "29.9.2-ce"
		}
		return version + "\n", "", 0, nil
	case "buildx":
		if len(args) < 2 {
			return "", "unsupported buildx command", 1, nil
		}
		switch args[1] {
		case "version":
			if f.buildxVersionCode != 0 {
				return "", "fake buildx version failure\n", f.buildxVersionCode, nil
			}
			raw := f.buildxVersionRaw
			if raw == "" {
				raw = "github.com/docker/buildx 0.38.1 v0.38.1"
			}
			return raw + "\n", "", 0, nil
		case "inspect":
			if f.builderInspectCode != 0 {
				return "", "fake builder inspect failure\n", f.builderInspectCode, nil
			}
			raw := f.builderInspectRaw
			if raw == "" {
				raw = "Name:          default\nDriver:        docker\n\nNodes:\nName:             default\nEndpoint:         default\nStatus:           running\nBuildKit version: v0.34.0\n"
			}
			return raw, "", 0, nil
		default:
			return "", "unsupported buildx command", 1, nil
		}
	case "image":
		if len(args) < 2 || args[1] != "inspect" {
			return "", "unsupported image command", 1, nil
		}
		format := ""
		target := ""
		for i := 2; i < len(args); i++ {
			switch args[i] {
			case "--format":
				if i+1 < len(args) {
					format = args[i+1]
					i++
				}
			default:
				target = args[i]
			}
		}
		if target == f.runtimeRef && format == "{{.Id}}" && f.runtimeIDRaw != "" {
			return f.runtimeIDRaw + "\n", "", 0, nil
		}
		img, ok := f.resolveImage(target)
		if !ok {
			if f.preexistingLabTag && strings.HasPrefix(target, "rbee-d08-lab-") && format == "{{.Id}}" {
				return f.otherID + "\n", "", 0, nil
			}
			return "", fmt.Sprintf("Error response from daemon: No such image: %s:latest\n", target), 1, nil
		}
		switch {
		case format == "{{.Id}}":
			return img.id + "\n", "", 0, nil
		case format == "{{json .RepoTags}}":
			data, _ := json.Marshal(f.imageTags(img.id))
			return string(data) + "\n", "", 0, nil
		case strings.Contains(format, "Config.Labels"):
			match := fakeLabLabelQuery.FindStringSubmatch(format)
			if len(match) == 2 {
				if value, ok := img.labels[match[1]]; ok {
					return value + "\n", "", 0, nil
				}
			}
			return "<no value>\n", "", 0, nil
		default:
			return img.id + "\n", "", 0, nil
		}
	case "tag":
		if len(args) != 3 {
			return "", "bad tag command", 1, nil
		}
		img, ok := f.resolveImage(args[1])
		if !ok {
			return "", "No such image\n", 1, nil
		}
		f.tags[args[2]] = img.id
		if strings.HasPrefix(args[2], "rbee-d08-lab-base-") {
			f.baseAlias = args[2]
		}
		return "", "", 0, nil
	case "build":
		iidFile := ""
		dockerfile := ""
		contextDir := args[len(args)-1]
		f.lastBuildArgs = append([]string(nil), args...)
		var labels []map[string]string
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--iidfile":
				if i+1 < len(args) {
					iidFile = args[i+1]
					i++
				}
			case "--label":
				if i+1 < len(args) {
					f.buildLabels = append(f.buildLabels, args[i+1])
					i++
				}
			case "-t":
				if i+1 < len(args) {
					f.derivedTag = args[i+1]
					i++
				}
			case "-f":
				if i+1 < len(args) {
					dockerfile = args[i+1]
					i++
				}
			case "--platform", "--pull", "--builder":
				i++
			}
		}
		_ = contextDir
		if data, err := os.ReadFile(dockerfile); err == nil {
			f.dockerfile = string(data)
		}
		labels = append(labels, map[string]string{})
		labelMap := map[string]string{}
		for _, entry := range f.buildLabels {
			if key, value, ok := strings.Cut(entry, "="); ok {
				labelMap[key] = value
			}
		}
		if f.derivedLabelOverride != "" {
			labelMap["rbee.lab.invocation"] = f.derivedLabelOverride
		}
		if f.runtimeLabelOverride != "" {
			labelMap["rbee.lab.runtime_image_id"] = f.runtimeLabelOverride
		}
		if f.buildCode != 0 {
			return "", "fake derived build failed\n", f.buildCode, nil
		}
		derivedID := f.derivedID
		if f.iidOverride != "" {
			if iidFile != "" {
				_ = os.WriteFile(iidFile, []byte(f.iidOverride+"\n"), 0o600)
			}
			// Simulate a daemon that produced/tagged an image while the
			// iidfile was malformed.
			f.addImage(derivedID, labelMap)
			if f.derivedTag != "" {
				f.tags[f.derivedTag] = derivedID
			}
		} else {
			if iidFile != "" {
				_ = os.WriteFile(iidFile, []byte(derivedID+"\n"), 0o600)
			}
			f.addImage(derivedID, labelMap)
			if f.derivedTag != "" {
				f.tags[f.derivedTag] = derivedID
			}
		}
		if f.mutateAliasAfterBuild && f.baseAlias != "" {
			f.tags[f.baseAlias] = f.otherID
		}
		if f.retagDerivedAfterBuild && f.derivedTag != "" {
			f.tags[f.derivedTag] = f.otherID
		}
		return "", "", 0, nil
	case "run":
		iidFile := ""
		name := ""
		script := ""
		image := ""
		prev := ""
		for i := 1; i < len(args); i++ {
			arg := args[i]
			switch {
			case arg == "--cidfile" && i+1 < len(args):
				iidFile = args[i+1]
				i++
			case arg == "--name" && i+1 < len(args):
				name = args[i+1]
				i++
			case arg == "-c" && i+1 < len(args):
				script = args[i+1]
				i++
			case labImageIDPattern.MatchString(arg):
				image = arg
			}
			_ = prev
		}
		if _, ok := f.images[image]; !ok {
			return "", "Error response from daemon: No such image: " + image + "\n", 1, nil
		}
		f.runImages = append(f.runImages, image)
		if strings.Contains(script, "apk info -e -v") {
			out := f.packageOutput(image)
			return out, "", 0, nil
		}
		if strings.Contains(script, "sha256sum /opt/rbee/bin/rbee") {
			out := f.hashOutput(image)
			return out, "", 0, nil
		}
		sum := sha256.Sum256([]byte("fake-container:" + name + ":" + image))
		containerID := hex.EncodeToString(sum[:])
		if iidFile != "" {
			_ = os.WriteFile(iidFile, []byte(containerID+"\n"), 0o600)
		}
		f.containers[containerID] = fakeLabContainer{id: containerID, name: name, image: image}
		joined := " " + strings.Join(args, " ") + " "
		if image == f.derivedID {
			if f.positiveCode != 0 {
				return f.positiveOut, f.positiveErr, f.positiveCode, nil
			}
			if f.positiveOut != "" {
				return f.positiveOut, f.positiveErr, 0, nil
			}
			return f.defaultReport(), "", 0, nil
		}
		if image == f.runtimeID && strings.Contains(joined, " launch ") {
			if f.negativeOut != "" || f.negativeErr != "" {
				return f.negativeOut, f.negativeErr, f.negativeCode, nil
			}
			if f.negativeCode != 1 {
				return "", "launch failed: DISPLAY environment variable is required\n", f.negativeCode, nil
			}
			return "", "launch failed: DISPLAY environment variable is required\n", 1, nil
		}
		return "", "unexpected fake container run\n", 1, nil
	case "container":
		if len(args) < 2 || args[1] != "inspect" {
			return "", "unsupported container command", 1, nil
		}
		target := args[len(args)-1]
		if _, ok := f.containers[target]; !ok {
			return "", "Error response from daemon: No such container: " + target + "\n", 1, nil
		}
		return target + "\n", "", 0, nil
	case "rm":
		if f.failRemoveContainers {
			return "", "fake container removal failure\n", 1, nil
		}
		target := args[len(args)-1]
		delete(f.containers, target)
		f.removedCtrs = append(f.removedCtrs, target)
		return "", "", 0, nil
	case "rmi":
		target := args[len(args)-1]
		if _, ok := f.tags[target]; ok {
			delete(f.tags, target)
			f.removedTags = append(f.removedTags, target)
			return "", "", 0, nil
		}
		if _, ok := f.images[target]; ok && len(f.imageTags(target)) == 0 {
			delete(f.images, target)
			f.removedIDs = append(f.removedIDs, target)
			return "", "", 0, nil
		}
		return "", "No such image or tag: " + target + "\n", 1, nil
	default:
		return "", "unsupported fake command: " + args[0] + "\n", 1, nil
	}
}

func (f *fakeLabDocker) packageOutput(image string) string {
	if image == f.runtimeID && f.packageRuntimeOverride != "" {
		return f.packageRuntimeOverride
	}
	if image != f.runtimeID && f.packageDerivedOverride != "" {
		return f.packageDerivedOverride
	}
	runtime := "alpine-baselayout\talpine-baselayout-3.7.2-r1\nmusl\tmusl-1.2.6-r3\n"
	if image == f.runtimeID {
		return runtime
	}
	return runtime + "xauth\txauth-1.1.5-r0\nxorg-server-common\txorg-server-common-21.1.26-r0\nxvfb\txvfb-21.1.26-r0\nxkeyboard-config\txkeyboard-config-2.47-r0\n"
}

func (f *fakeLabDocker) hashOutput(image string) string {
	if image == f.runtimeID && f.hashRuntimeOverride != "" {
		return f.hashRuntimeOverride
	}
	if image != f.runtimeID && f.hashDerivedOverride != "" {
		return f.hashDerivedOverride
	}
	return strings.Repeat("a", 64) + "  /opt/rbee/bin/rbee\n" + strings.Repeat("b", 64) + "  /opt/rbee/bin/rbee-deploy\n"
}

func fakeRequiredLabChecks() []string {
	return []string{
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
}

func (f *fakeLabDocker) defaultReport() string {
	checks := f.reportChecks
	if checks == nil {
		checks = fakeRequiredLabChecks()
	}
	events := f.reportEvents
	if events == nil {
		events = map[string]int{"window_a": 48, "window_b": 0}
	}
	payload, _ := json.Marshal(map[string]any{
		"ok":           true,
		"error":        "",
		"checks":       checks,
		"event_counts": events,
	})
	return "RBEE_D07_CONTAINER_LAB_REPORT=" + string(payload) + "\n"
}

func readLabFileRequired(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func TestD08ContainerLabFakeQualificationIntegrity(t *testing.T) {
	repo := labRepoRoot(t)

	t.Run("valid fake qualification verifies IDs packages labels and cleanup ownership", func(t *testing.T) {
		fake := newFakeLabDocker()
		evidence := filepath.Join(t.TempDir(), "evidence")
		if err := runContainerLabQualification(repo, fake.runtimeRef, evidence, fake); err != nil {
			t.Fatalf("valid fake lab qualification failed: %v", err)
		}
		if !strings.Contains(fake.dockerfile, "FROM "+fake.baseAlias+"\n") || strings.Contains(fake.dockerfile, fake.runtimeRef) {
			t.Fatalf("Dockerfile did not bind verified base alias:\n%s", fake.dockerfile)
		}
		if len(fake.runImages) < 4 {
			t.Fatalf("expected package/hash/positive/negative runs, got %v", fake.runImages)
		}
		for _, image := range fake.runImages {
			if !labImageIDPattern.MatchString(image) {
				t.Fatalf("run used non-immutable image reference %q", image)
			}
			if image == fake.runtimeRef || image == fake.derivedTag || image == fake.baseAlias {
				t.Fatalf("run used mutable tag %q", image)
			}
		}
		if _, ok := fake.images[fake.runtimeID]; !ok {
			t.Fatal("runtime image was removed by lab cleanup")
		}
		if _, ok := fake.tags[fake.runtimeRef]; !ok {
			t.Fatal("runtime image original tag was removed by lab cleanup")
		}
		if _, ok := fake.images[fake.derivedID]; ok {
			t.Fatal("derived owned image was not cleaned up")
		}
		if _, ok := fake.tags[fake.derivedTag]; ok {
			t.Fatal("derived owned tag was not cleaned up")
		}
		if _, ok := fake.tags[fake.baseAlias]; ok {
			t.Fatal("base alias tag was not cleaned up")
		}
		if len(fake.containers) != 0 {
			t.Fatalf("containers left after lab cleanup: %+v", fake.containers)
		}
		if len(fake.removedCtrs) != 2 {
			t.Fatalf("expected two owned container removals, got %v", fake.removedCtrs)
		}
		for _, removed := range fake.removedCtrs {
			if len(removed) != 64 {
				t.Fatalf("container removal did not use full recorded ID: %q", removed)
			}
		}
		if len(fake.removedTags) != 2 || len(fake.removedIDs) != 1 {
			t.Fatalf("unexpected cleanup tags=%v ids=%v", fake.removedTags, fake.removedIDs)
		}
		if len(fake.buildLabels) < 2 {
			t.Fatalf("derived build labels missing: %v", fake.buildLabels)
		}
		for _, required := range []string{"rbee.lab.invocation=", "rbee.lab.runtime_image_id=" + fake.runtimeID} {
			found := false
			for _, label := range fake.buildLabels {
				if label == required || strings.HasPrefix(label, required) {
					found = true
				}
			}
			if !found {
				t.Fatalf("derived build missing label %q in %v", required, fake.buildLabels)
			}
		}
		manifest := readLabFileRequired(t, filepath.Join(evidence, "derived-image-manifest.txt"))
		for _, want := range []string{
			"runtime_image_id=" + fake.runtimeID,
			"derived_image_id=" + fake.derivedID,
			"runtime_packages_unchanged=true",
			"fixture_packages_pinned=true",
			"base_alias_verified=true",
			"derived_tag_bound_to_id=true",
			"runtime_binary_hash_equal=true",
			"derived_packages_added_count=4",
		} {
			if !strings.Contains(manifest, want) {
				t.Fatalf("manifest missing %q:\n%s", want, manifest)
			}
		}
		added := readLabFileRequired(t, filepath.Join(evidence, "derived-packages-added.txt"))
		for _, pkg := range []string{"xauth", "xorg-server-common", "xvfb", "xkeyboard-config"} {
			if !strings.Contains(added, pkg+"\n") {
				t.Fatalf("derived additions missing %s:\n%s", pkg, added)
			}
		}
	})
}

func TestD08ContainerLabFakeErrorMatrix(t *testing.T) {
	repo := labRepoRoot(t)
	errorCases := []struct {
		name      string
		configure func(*fakeLabDocker)
		want      string
	}{
		{
			name:      "truncated runtime ID rejected",
			configure: func(f *fakeLabDocker) { f.runtimeIDRaw = "sha256:" + strings.Repeat("1", 16) },
			want:      "non-canonical immutable image ID",
		},
		{
			name:      "missing prefix runtime ID rejected",
			configure: func(f *fakeLabDocker) { f.runtimeIDRaw = strings.Repeat("1", 64) },
			want:      "non-canonical immutable image ID",
		},
		{
			name: "untagged runtime image rejected before tag mutation",
			configure: func(f *fakeLabDocker) {
				f.runtimeRef = f.runtimeID
				f.tags = map[string]string{}
				f.runtimeTags = nil
			},
			want: "must retain at least one existing tag",
		},
		{
			name:      "preexisting lab tag blocks before alias creation",
			configure: func(f *fakeLabDocker) { f.preexistingLabTag = true },
			want:      "tag unexpectedly exists",
		},
		{
			name:      "base alias reassigned during build detected and not removed",
			configure: func(f *fakeLabDocker) { f.mutateAliasAfterBuild = true },
			want:      "base alias was reassigned during derived build",
		},
		{
			name:      "malformed derived iidfile rejected and owned tag/image cleaned",
			configure: func(f *fakeLabDocker) { f.iidOverride = "sha256:bad" },
			want:      "non-canonical immutable image ID",
		},
		{
			name:      "derived tag retag after build detected and unrelated tag preserved",
			configure: func(f *fakeLabDocker) { f.retagDerivedAfterBuild = true },
			want:      "derived lab tag does not resolve to derived immutable ID",
		},
		{
			name: "runtime package version change rejected",
			configure: func(f *fakeLabDocker) {
				f.packageDerivedOverride = "alpine-baselayout\talpine-baselayout-3.7.2-r1\nmusl\tmusl-1.2.7-r3\nxauth\txauth-1.1.5-r0\nxorg-server-common\txorg-server-common-21.1.26-r0\nxvfb\txvfb-21.1.26-r0\nxkeyboard-config\txkeyboard-config-2.47-r0\n"
			},
			want: "changed runtime package musl",
		},
		{
			name: "fixture pin mismatch rejected",
			configure: func(f *fakeLabDocker) {
				f.packageDerivedOverride = "alpine-baselayout\talpine-baselayout-3.7.2-r1\nmusl\tmusl-1.2.6-r3\nxauth\txauth-1.1.5-r0\nxorg-server-common\txorg-server-common-21.1.26-r0\nxvfb\txvfb-21.1.27-r0\nxkeyboard-config\txkeyboard-config-2.47-r0\n"
			},
			want: "derived fixture package xvfb",
		},
		{
			name: "binary hash mismatch rejected",
			configure: func(f *fakeLabDocker) {
				f.hashDerivedOverride = strings.Repeat("c", 64) + "  /opt/rbee/bin/rbee\n" + strings.Repeat("b", 64) + "  /opt/rbee/bin/rbee-deploy\n"
			},
			want: "altered runtime binary",
		},
		{
			name: "missing required report check rejected and positive container removed",
			configure: func(f *fakeLabDocker) {
				f.reportChecks = fakeRequiredLabChecks()[:len(fakeRequiredLabChecks())-1]
			},
			want: "container lab report missing check",
		},
		{
			name: "unexpected window-B event rejected",
			configure: func(f *fakeLabDocker) {
				f.reportEvents = map[string]int{"window_a": 48, "window_b": 1}
			},
			want: "container lab event counts invalid",
		},
		{
			name:      "negative startup wrong exit rejected",
			configure: func(f *fakeLabDocker) { f.negativeCode = 0 },
			want:      "container negative startup classification failed",
		},
		{
			name:      "cleanup removal failure reported as lab failure",
			configure: func(f *fakeLabDocker) { f.failRemoveContainers = true },
			want:      "cleanup owned lab resources",
		},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeLabDocker()
			tc.configure(fake)
			evidence := filepath.Join(t.TempDir(), "evidence")
			err := runContainerLabQualification(repo, fake.runtimeRef, evidence, fake)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("qualification error = %v, want substring %q", err, tc.want)
			}
			if _, statErr := os.Stat(filepath.Join(evidence, "derived-image-manifest.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("failed qualification wrote success manifest: %v", statErr)
			}
			// Any cleanup failure is the intentionally failing last case; all
			// other cases must not remove the unrelated image or original tag.
			_, sentinelStillExists := fake.images[fake.otherID]
			if !sentinelStillExists && tc.name != "cleanup removal failure reported as lab failure" {
				// The other image is only created by retag/alias mutation
				// simulations; it must survive all of those.
				if fake.mutateAliasAfterBuild || fake.retagDerivedAfterBuild || fake.preexistingLabTag {
					t.Fatalf("unrelated sentinel image was removed in %s", tc.name)
				}
			}
			if tc.name != "untagged runtime image rejected before tag mutation" {
				if _, ok := fake.tags[fake.runtimeRef]; !ok {
					// runtimeID override tests intentionally cannot resolve the
					// original runtime tag separately; skip the tag check there.
					if tc.name != "truncated runtime ID rejected" && tc.name != "missing prefix runtime ID rejected" {
						t.Fatalf("runtime original tag removed in %s: tags=%v", tc.name, fake.tags)
					}
				}
			}
			switch tc.name {
			case "base alias reassigned during build detected and not removed":
				if fake.tags[fake.baseAlias] != fake.otherID {
					t.Fatalf("reassigned base alias was removed or changed: %v", fake.tags)
				}
			case "derived tag retag after build detected and unrelated tag preserved":
				if fake.tags[fake.derivedTag] != fake.otherID {
					t.Fatalf("retagged derived tag was removed or changed: %v", fake.tags)
				}
				if _, ok := fake.images[fake.derivedID]; ok {
					t.Fatal("owned derived image was not cleaned after tag retag")
				}
			case "malformed derived iidfile rejected and owned tag/image cleaned":
				if _, ok := fake.tags[fake.derivedTag]; ok {
					t.Fatalf("owned derived tag remained after malformed iid cleanup: %v", fake.tags)
				}
				if _, ok := fake.images[fake.derivedID]; ok {
					t.Fatal("owned derived image remained after malformed iid cleanup")
				}
			case "missing required report check rejected and positive container removed",
				"unexpected window-B event rejected",
				"negative startup wrong exit rejected":
				if len(fake.containers) != 0 {
					t.Fatalf("failed run left containers: %+v", fake.containers)
				}
				if len(fake.removedCtrs) == 0 {
					t.Fatalf("failed run did not clean recorded containers")
				}
			case "cleanup removal failure reported as lab failure":
				if len(fake.containers) == 0 {
					t.Fatal("cleanup failure test did not leave its container behind")
				}
			}
		})
	}
}
