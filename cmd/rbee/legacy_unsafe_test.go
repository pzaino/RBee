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

package main

// The tests in this file describe legacy v1 behaviour that the secure contract
// deliberately removes. They are characterisation evidence, not acceptance
// requirements. P04/P07 must rewrite or delete them when the new admission,
// validation and error model replaces the legacy handler.

import (
	"net/http"
	"slices"
	"testing"
)

func TestLegacyV1ClickIgnoresCoordinates(t *testing.T) {
	// Pre-P07 v1 click always acts at the current pointer position. Supplying
	// x/y does not move the pointer. P07 changes this to a validated targeted
	// click, so this expectation must change with it.
	fake := &fakeInputBackend{}
	rr := serveV1(t, fake, http.MethodPost, `{"action":"click","x":640,"y":480}`)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	if !slices.Equal(fake.clicks, []string{"left"}) {
		t.Fatalf("clicks = %#v, want one left click", fake.clicks)
	}
	if len(fake.moves) != 0 {
		t.Fatalf("moves = %#v, want no movement for legacy click", fake.moves)
	}
}

func TestLegacyV1DecoderAcceptsDuplicateKeysAndTrailingData(t *testing.T) {
	// Pre-P07 v1 decodes only the first JSON value and silently ignores trailing
	// data. Duplicate keys are accepted with the last value winning. The secure
	// API rejects both, so this test is expected to be replaced in P07.
	fake := &fakeInputBackend{}
	rr := serveV1(t, fake, http.MethodPost, `{"action":"type","value":"first","value":"second"} trailing`)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	if !slices.Equal(fake.typed, []string{"second"}) {
		t.Fatalf("typed = %#v, want the last duplicate value", fake.typed)
	}
}
