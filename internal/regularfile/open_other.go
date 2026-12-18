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

package regularfile

import "os"

// Open falls back to the platform file open on non-Linux hosts. Callers still
// validate the returned descriptor, but non-blocking FIFO protection is only
// implemented for the supported Linux deployment platform.
func Open(path string) (*os.File, error) {
	return os.Open(path)
}
