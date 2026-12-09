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

//go:build !linux || !cgo

package native

import (
	"strings"
	"testing"
)

func TestNewReportsUnsupportedTarget(t *testing.T) {
	backend, err := New()
	if err == nil {
		t.Fatal("New() succeeded on an unsupported target")
	}
	if backend != nil {
		t.Fatal("New() returned a backend on an unsupported target")
	}
	if !strings.Contains(err.Error(), "requires Linux X11 with cgo") {
		t.Fatalf("New() error = %q", err)
	}
}
