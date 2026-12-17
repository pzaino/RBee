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

//go:build !linux

package deployment

import (
	"fmt"
	"os"
)

func ownerUID() int { return os.Getuid() }

func fileOwner(os.FileInfo) (int, bool) { return 0, false }

// Launch is implemented only for Linux, the supported native deployment
// platform. Other platforms fail closed rather than pretending to provide a
// cross-process display ownership guard.
func Launch(LaunchOptions) error {
	return fmt.Errorf("per-display launch guard is supported only on Linux")
}
