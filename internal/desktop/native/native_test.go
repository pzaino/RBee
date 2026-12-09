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

//go:build linux && cgo

package native

import (
	"context"
	"errors"
	"testing"

	"github.com/pzaino/RBee/internal/desktop"
)

func TestNewReturnsBackend(t *testing.T) {
	backend, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if backend == nil {
		t.Fatal("New() returned a nil backend")
	}
}

func TestUnsupportedOperations(t *testing.T) {
	backend := Backend{}
	ctx := context.Background()

	if _, err := backend.Info(ctx); !errors.Is(err, desktop.ErrUnsupported) {
		t.Fatalf("Info() error = %v, want ErrUnsupported", err)
	}
	if err := backend.Scroll(ctx, 1, 2); !errors.Is(err, desktop.ErrUnsupported) {
		t.Fatalf("Scroll() error = %v, want ErrUnsupported", err)
	}
	if err := backend.Cleanup(ctx); !errors.Is(err, desktop.ErrUnsupported) {
		t.Fatalf("Cleanup() error = %v, want ErrUnsupported", err)
	}
}

func TestRejectsUnknownButton(t *testing.T) {
	backend := Backend{}
	if err := backend.Click(context.Background(), desktop.Button("middle")); err == nil {
		t.Fatal("Click() accepted an unsupported button")
	}
}

func TestHonoursCancelledContext(t *testing.T) {
	backend := Backend{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := backend.Info(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Info() error = %v, want context.Canceled", err)
	}
}
