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
	"github.com/pzaino/RBee/pkg/api"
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

func TestCleanupWithoutInputState(t *testing.T) {
	backend := &Backend{}
	if err := backend.Cleanup(context.Background()); err != nil {
		t.Fatalf("Cleanup() error = %v, want nil", err)
	}
}

func TestScrollRejectsInvalidMagnitudeBeforeDisplay(t *testing.T) {
	t.Setenv("DISPLAY", "")
	backend := &Backend{}
	if err := backend.Scroll(context.Background(), 0, 0); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("Scroll(0,0) error = %v, want ErrInvalidInput", err)
	}
	if err := backend.Scroll(context.Background(), api.MaxScrollMagnitudeHardLimit+1, 0); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("Scroll over limit error = %v, want ErrInvalidInput", err)
	}
}

func TestScrollUnavailableWithoutDisplay(t *testing.T) {
	t.Setenv("DISPLAY", "")
	backend := &Backend{}
	if err := backend.Scroll(context.Background(), 0, 1); !errors.Is(err, desktop.ErrUnavailable) {
		t.Fatalf("Scroll() error = %v, want ErrUnavailable", err)
	}
}

func TestInfoUnavailableWithoutDisplay(t *testing.T) {
	t.Setenv("DISPLAY", "")
	backend := &Backend{}
	if _, err := backend.Info(context.Background()); !errors.Is(err, desktop.ErrUnavailable) {
		t.Fatalf("Info() error = %v, want ErrUnavailable", err)
	}
}

func TestRejectsUnknownButton(t *testing.T) {
	backend := &Backend{}
	if err := backend.Click(context.Background(), desktop.Button("middle")); !errors.Is(err, desktop.ErrInvalidInput) {
		t.Fatalf("Click() error = %v, want ErrInvalidInput", err)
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

func TestObserveFocusUnavailableWithoutDisplay(t *testing.T) {
	t.Setenv("DISPLAY", "")
	backend := &Backend{}
	if _, err := backend.ObserveFocus(context.Background()); !errors.Is(err, desktop.ErrUnavailable) {
		t.Fatalf("ObserveFocus() error = %v, want ErrUnavailable", err)
	}
}

func TestObserveFocusHonoursCancelledContext(t *testing.T) {
	backend := &Backend{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := backend.ObserveFocus(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ObserveFocus() error = %v, want context.Canceled", err)
	}
	var nilCtx context.Context
	if _, err := backend.ObserveFocus(nilCtx); err == nil {
		t.Fatal("ObserveFocus accepted a nil context")
	}
}
