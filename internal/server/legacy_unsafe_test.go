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

package server

// The tests in this file describe legacy v1 behaviour that the secured
// contract deliberately changes. They are characterisation evidence, not
// acceptance requirements.

import (
	"net/http"
	"slices"
	"testing"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
)

func TestLegacyClickIgnoresCoordinates(t *testing.T) {
	// The legacy click always acts at the current pointer position. Supplying
	// x/y does not move the pointer. The secured API replaces this with a
	// validated targeted click, so this expectation must change with it.
	backend := desktopfake.New()
	rr := serveLegacy(t, backend, http.MethodPost, `{"action":"click","x":640,"y":480}`)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	want := []desktopfake.Operation{{
		Name:   desktopfake.OpClick,
		Button: desktop.ButtonLeft,
	}}
	if got := backend.Operations(); !slices.Equal(got, want) {
		t.Fatalf("backend operations = %#v, want %#v", got, want)
	}
}

func TestLegacyDecoderAcceptsDuplicateKeysAndTrailingData(t *testing.T) {
	// The legacy decoder reads only the first JSON value and silently ignores
	// trailing data. Duplicate keys are accepted with the last value winning.
	// The secured API rejects both, so this test is expected to be replaced.
	backend := desktopfake.New()
	rr := serveLegacy(t, backend, http.MethodPost, `{"action":"type","value":"first","value":"second"} trailing`)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	want := []desktopfake.Operation{{
		Name: desktopfake.OpType,
		Text: "second",
	}}
	if got := backend.Operations(); !slices.Equal(got, want) {
		t.Fatalf("backend operations = %#v, want %#v", got, want)
	}
}
