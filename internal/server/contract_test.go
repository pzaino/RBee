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

import (
	"net/http"
	"slices"
	"testing"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/pkg/api"
)

func TestClickUsesCurrentPointerUntilTargetedClickIsImplemented(t *testing.T) {
	// The native click still acts at the current pointer position. Supplying
	// x/y does not move the pointer; targeted clicks remain native work.
	backend := desktopfake.New()
	rr := serveLegacy(t, backend, http.MethodPost, `{"action":"click","x":640,"y":480}`)

	assertSuccessResponse(t, rr)
	want := []desktopfake.Operation{{
		Name:   desktopfake.OpClick,
		Button: desktop.ButtonLeft,
	}}
	if got := inputOperations(backend); !slices.Equal(got, want) {
		t.Fatalf("backend operations = %#v, want %#v", got, want)
	}
}

func TestCommandRejectsDuplicateKeys(t *testing.T) {
	backend := desktopfake.New()
	rr := serveLegacy(t, backend, http.MethodPost, `{"action":"type","value":"first","value":"second"}`)

	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for duplicate fields: %v", ops)
	}
}

func TestCommandRejectsTrailingJSON(t *testing.T) {
	backend := desktopfake.New()
	rr := serveLegacy(t, backend, http.MethodPost, `{"action":"click"} {"action":"click"}`)

	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for trailing data: %v", ops)
	}
}

func TestCommandRejectsUnknownFields(t *testing.T) {
	backend := desktopfake.New()
	rr := serveLegacy(t, backend, http.MethodPost, `{"action":"click","button":"left"}`)

	assertErrorResponse(t, rr, http.StatusBadRequest, api.ErrorInvalidRequest)
	if ops := inputOperations(backend); len(ops) != 0 {
		t.Fatalf("desktop backend was called for an unknown field: %v", ops)
	}
}
