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

// Package regularfile provides the shared lower-level descriptor-safe opener
// used by both configuration and protected secret readers. Callers validate
// the opened descriptor with fstat and perform their own bounded read.
package regularfile

import (
	"fmt"
	"os"
	"syscall"
)

// Open opens path read-only without blocking on a FIFO before the caller can
// inspect the descriptor. O_CLOEXEC and O_NOCTTY keep the descriptor contained;
// regular-file, size and permission checks remain the caller's responsibility.
func Open(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("open %q: invalid file descriptor", path)
	}
	return file, nil
}
