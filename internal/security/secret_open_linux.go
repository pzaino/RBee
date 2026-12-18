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

//go:build linux

package security

import (
	"os"

	"github.com/pzaino/RBee/internal/regularfile"
)

// openSecretFilePlatform opens with O_NONBLOCK so a FIFO, socket or device
// swap cannot block before descriptor validation. O_CLOEXEC and O_NOCTTY keep
// the descriptor contained. The caller validates the same opened descriptor
// with fstat before reading.
func openSecretFilePlatform(path string) (*os.File, error) {
	return regularfile.Open(path)
}
