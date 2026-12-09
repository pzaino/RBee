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

import "github.com/go-vgo/robotgo"

// inputBackend is a temporary seam for characterising the legacy v1 command
// dispatcher. Production uses robotGoInputBackend; tests use a recorder.
// P02.2/P02.3 replace this boundary with the extracted server and desktop
// packages.
type inputBackend interface {
	moveMouse(x, y int) error
	click(button string)
	typeText(text string) error
	keyTap(key string) error
}

type robotGoInputBackend struct{}

func (robotGoInputBackend) moveMouse(x, y int) error {
	return MouseMove(x, y)
}

func (robotGoInputBackend) click(button string) {
	if button == "right" {
		robotgo.Click("right")
		return
	}
	robotgo.Click()
}

func (robotGoInputBackend) typeText(text string) error {
	return TypeStr(text)
}

func (robotGoInputBackend) keyTap(key string) error {
	return robotgo.KeyTap(key)
}
