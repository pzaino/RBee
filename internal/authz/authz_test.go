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

package authz

import (
	"errors"
	"strings"
	"testing"

	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

const testDesktop = "vdi-test"

func testPrincipal(desktops, scopes []string) security.Principal {
	return security.Principal{ID: "engine-1", Desktops: desktops, Scopes: scopes}
}

func allInputScopes() []string {
	return []string{security.ScopeDesktopRead, security.ScopeLeaseManage, security.ScopeInputMouse, security.ScopeInputKeyboard}
}

func TestNewRejectsEmptyDesktopID(t *testing.T) {
	for _, desktopID := range []string{"", "   ", "\t"} {
		if _, err := New(desktopID); err == nil {
			t.Fatalf("New(%q) unexpectedly succeeded", desktopID)
		}
	}
	if _, err := New(testDesktop); err != nil {
		t.Fatalf("New(%q): %v", testDesktop, err)
	}
}

func TestAuthorizeChecksDesktopGrant(t *testing.T) {
	authorizer, err := New(testDesktop)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	missing := testPrincipal([]string{"other-desktop"}, allInputScopes())
	if err := authorizer.Authorize(missing, security.ScopeInputMouse); !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing desktop error = %v, want ErrForbidden", err)
	}

	caseMismatch := testPrincipal([]string{"VDI-TEST"}, allInputScopes())
	if err := authorizer.Authorize(caseMismatch, security.ScopeInputMouse); !errors.Is(err, ErrForbidden) {
		t.Fatalf("case-mismatched desktop error = %v, want ErrForbidden", err)
	}

	allowed := testPrincipal([]string{"other-desktop", testDesktop}, allInputScopes())
	if err := authorizer.Authorize(allowed, security.ScopeInputMouse); err != nil {
		t.Fatalf("granted desktop error = %v, want nil", err)
	}
}

func TestAuthorizeChecksEveryScope(t *testing.T) {
	authorizer, err := New(testDesktop)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, scope := range []string{
		security.ScopeDesktopRead,
		security.ScopeLeaseManage,
		security.ScopeInputMouse,
		security.ScopeInputKeyboard,
	} {
		principal := testPrincipal([]string{testDesktop}, []string{scope})
		if err := authorizer.Authorize(principal, scope); err != nil {
			t.Fatalf("scope %q: %v", scope, err)
		}
	}

	principal := testPrincipal([]string{testDesktop}, []string{security.ScopeDesktopRead})
	if err := authorizer.Authorize(principal, security.ScopeDesktopRead, security.ScopeLeaseManage); !errors.Is(err, ErrForbidden) {
		t.Fatalf("partially granted scopes error = %v, want ErrForbidden", err)
	}

	if err := authorizer.Authorize(principal); !errors.Is(err, ErrForbidden) {
		t.Fatalf("empty scope list error = %v, want ErrForbidden", err)
	}
	if err := authorizer.Authorize(principal, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("blank scope error = %v, want ErrForbidden", err)
	}
}

func TestAuthorizeActionsMapsScopes(t *testing.T) {
	authorizer, err := New(testDesktop)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	all := testPrincipal([]string{testDesktop}, []string{security.ScopeInputMouse, security.ScopeInputKeyboard})
	for _, action := range []api.Action{api.ActionMoveMouse, api.ActionClick, api.ActionRightClick, api.ActionScroll, api.ActionType, api.ActionKeyTap} {
		if err := authorizer.AuthorizeActions(all, action); err != nil {
			t.Fatalf("action %q: %v", action, err)
		}
	}

	mouseOnly := testPrincipal([]string{testDesktop}, []string{security.ScopeInputMouse})
	for _, action := range []api.Action{api.ActionMoveMouse, api.ActionClick, api.ActionRightClick, api.ActionScroll} {
		if err := authorizer.AuthorizeActions(mouseOnly, action); err != nil {
			t.Fatalf("mouse action %q: %v", action, err)
		}
	}
	for _, action := range []api.Action{api.ActionType, api.ActionKeyTap} {
		if err := authorizer.AuthorizeActions(mouseOnly, action); !errors.Is(err, ErrForbidden) {
			t.Fatalf("keyboard action %q error = %v, want ErrForbidden", action, err)
		}
	}

	keyboardOnly := testPrincipal([]string{testDesktop}, []string{security.ScopeInputKeyboard})
	for _, action := range []api.Action{api.ActionMoveMouse, api.ActionClick, api.ActionRightClick, api.ActionScroll} {
		if err := authorizer.AuthorizeActions(keyboardOnly, action); !errors.Is(err, ErrForbidden) {
			t.Fatalf("mouse action %q error = %v, want ErrForbidden", action, err)
		}
	}
}

func TestAuthorizeActionsChecksWholeBatch(t *testing.T) {
	authorizer, err := New(testDesktop)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	all := testPrincipal([]string{testDesktop}, []string{security.ScopeInputMouse, security.ScopeInputKeyboard})
	if err := authorizer.AuthorizeActions(all, "moveMouse", "type", "keyTap"); err != nil {
		t.Fatalf("complete batch: %v", err)
	}

	mouseOnly := testPrincipal([]string{testDesktop}, []string{security.ScopeInputMouse})
	if err := authorizer.AuthorizeActions(mouseOnly, "moveMouse", "type"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("mixed batch error = %v, want ErrForbidden", err)
	}

	if err := authorizer.AuthorizeActions(all, "moveMouse", "drag"); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("unknown batch action error = %v, want ErrUnknownAction", err)
	}
	if err := authorizer.AuthorizeActions(all); !errors.Is(err, ErrForbidden) {
		t.Fatalf("empty batch error = %v, want ErrForbidden", err)
	}
}

func TestNilAuthorizerFailsClosed(t *testing.T) {
	var authorizer *Authorizer
	principal := testPrincipal([]string{testDesktop}, allInputScopes())

	if err := authorizer.Authorize(principal, security.ScopeInputMouse); !errors.Is(err, ErrForbidden) {
		t.Fatalf("nil authorizer error = %v, want ErrForbidden", err)
	}
	if err := authorizer.AuthorizeActions(principal, "click"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("nil authorizer actions error = %v, want ErrForbidden", err)
	}
}

func TestAuthorizeActionsRejectsUnknownAction(t *testing.T) {
	authorizer, err := New(testDesktop)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	principal := testPrincipal([]string{testDesktop}, allInputScopes())
	err = authorizer.AuthorizeActions(principal, "not_an_action")
	if !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("unknown action error = %v, want ErrUnknownAction", err)
	}
	if !strings.Contains(err.Error(), "not_an_action") {
		t.Fatalf("unknown action error %q does not name the action", err)
	}
}
