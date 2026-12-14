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

// Package authz enforces authenticated principals' desktop grants and action
// scopes. It does not depend on HTTP or native desktop code, so the policy can
// be tested directly and reused by every command-bearing endpoint.
package authz

import (
	"errors"
	"fmt"
	"strings"

	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

var (
	// ErrForbidden is returned when the principal is not granted the
	// configured desktop or one of the required scopes.
	ErrForbidden = errors.New("forbidden")
	// ErrUnknownAction is returned for an action with no defined scope.
	ErrUnknownAction = errors.New("unknown action")
)

// actionScopes maps every supported command to the scope it requires.
var actionScopes = map[api.Action]string{
	api.ActionMoveMouse:  security.ScopeInputMouse,
	api.ActionClick:      security.ScopeInputMouse,
	api.ActionRightClick: security.ScopeInputMouse,
	api.ActionScroll:     security.ScopeInputMouse,
	api.ActionType:       security.ScopeInputKeyboard,
	api.ActionKeyTap:     security.ScopeInputKeyboard,
}

// Authorizer applies one desktop ID to the principals it checks. It is
// immutable after construction and safe for concurrent use.
type Authorizer struct {
	desktopID string
}

// New validates the configured desktop ID and returns an Authorizer.
func New(desktopID string) (*Authorizer, error) {
	if strings.TrimSpace(desktopID) == "" {
		return nil, fmt.Errorf("desktop id must not be empty")
	}
	return &Authorizer{desktopID: desktopID}, nil
}

// Authorize checks the principal's desktop grant and every requested scope.
// A missing grant or scope denies the whole request.
func (a *Authorizer) Authorize(principal security.Principal, scopes ...string) error {
	if a == nil || a.desktopID == "" {
		return ErrForbidden
	}
	if !contains(principal.Desktops, a.desktopID) {
		return fmt.Errorf("%w: desktop grant", ErrForbidden)
	}
	if len(scopes) == 0 {
		return fmt.Errorf("%w: no scopes", ErrForbidden)
	}
	for _, scope := range scopes {
		if scope == "" || !contains(principal.Scopes, scope) {
			return fmt.Errorf("%w: scope grant", ErrForbidden)
		}
	}
	return nil
}

// AuthorizeActions checks the desktop grant and the scope of every action.
// One denied constituent action denies the whole set, which is the rule batch
// requests must follow.
func (a *Authorizer) AuthorizeActions(principal security.Principal, actions ...api.Action) error {
	if len(actions) == 0 {
		return fmt.Errorf("%w: no actions", ErrForbidden)
	}
	scopes := make([]string, 0, len(actions))
	for _, action := range actions {
		scope, ok := actionScopes[action]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUnknownAction, action)
		}
		scopes = append(scopes, scope)
	}
	return a.Authorize(principal, scopes...)
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
