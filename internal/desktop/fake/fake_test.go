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

package fake

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
)

func TestRecordsAllOperations(t *testing.T) {
	backend := New()
	info := desktop.Info{
		DisplayBounds:      desktop.Rect{X: 1, Y: 2, Width: 800, Height: 600},
		GeometryGeneration: 7,
	}
	position := desktop.Point{X: 11, Y: 12}
	backend.SetInfo(info)
	backend.SetPosition(position)

	ctx := context.Background()
	if got, err := backend.Info(ctx); err != nil || got != info {
		t.Fatalf("Info() = %#v, %v; want %#v, nil", got, err, info)
	}
	if got, err := backend.Position(ctx); err != nil || got != position {
		t.Fatalf("Position() = %#v, %v; want %#v, nil", got, err, position)
	}
	if err := backend.Move(ctx, desktop.Point{X: 3, Y: 4}); err != nil {
		t.Fatalf("Move() error = %v", err)
	}
	if err := backend.Click(ctx, desktop.ButtonRight); err != nil {
		t.Fatalf("Click() error = %v", err)
	}
	if err := backend.Scroll(ctx, -2, 3); err != nil {
		t.Fatalf("Scroll() error = %v", err)
	}
	if err := backend.Type(ctx, "hello"); err != nil {
		t.Fatalf("Type() error = %v", err)
	}
	if err := backend.KeyTap(ctx, "Return"); err != nil {
		t.Fatalf("KeyTap() error = %v", err)
	}
	if err := backend.Cleanup(ctx); err != nil {
		t.Fatalf("Cleanup() error = %v", err)
	}

	want := []Operation{
		{Name: OpInfo},
		{Name: OpPosition},
		{Name: OpMove, Point: desktop.Point{X: 3, Y: 4}},
		{Name: OpClick, Button: desktop.ButtonRight},
		{Name: OpScroll, DX: -2, DY: 3},
		{Name: OpType, Text: "hello"},
		{Name: OpKeyTap, Key: "Return"},
		{Name: OpCleanup},
	}
	if got := backend.Operations(); !slices.Equal(got, want) {
		t.Fatalf("Operations() = %#v, want %#v", got, want)
	}
}

func TestFailNextIsConsumedOnce(t *testing.T) {
	backend := New()
	injected := errors.New("injected move failure")
	backend.FailNext(OpMove, injected)

	err := backend.Move(context.Background(), desktop.Point{X: 1, Y: 2})
	if !errors.Is(err, injected) {
		t.Fatalf("first Move() error = %v, want %v", err, injected)
	}
	if err := backend.Move(context.Background(), desktop.Point{X: 3, Y: 4}); err != nil {
		t.Fatalf("second Move() error = %v, want nil", err)
	}
	if got := len(backend.Operations()); got != 2 {
		t.Fatalf("recorded %d operations, want 2", got)
	}
}

func TestFailNextNilClearsPendingFailure(t *testing.T) {
	backend := New()
	backend.FailNext(OpClick, errors.New("discarded failure"))
	backend.FailNext(OpClick, nil)

	if err := backend.Click(context.Background(), desktop.ButtonLeft); err != nil {
		t.Fatalf("Click() error = %v, want nil", err)
	}
}

func TestInfoAndPositionFailures(t *testing.T) {
	backend := New()
	infoErr := errors.New("injected info failure")
	backend.FailNext(OpInfo, infoErr)
	if _, err := backend.Info(context.Background()); !errors.Is(err, infoErr) {
		t.Fatalf("Info() error = %v, want %v", err, infoErr)
	}

	positionErr := errors.New("injected position failure")
	backend.FailNext(OpPosition, positionErr)
	if _, err := backend.Position(context.Background()); !errors.Is(err, positionErr) {
		t.Fatalf("Position() error = %v, want %v", err, positionErr)
	}
}

func TestBlockSignalsStartAndRelease(t *testing.T) {
	backend := New()
	block := backend.BlockNext(OpMove)
	defer block.Release()

	done := make(chan error, 1)
	go func() {
		done <- backend.Move(context.Background(), desktop.Point{X: 5, Y: 6})
	}()

	select {
	case <-block.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("blocked operation did not start")
	}

	select {
	case err := <-done:
		t.Fatalf("operation returned before release: %v", err)
	default:
	}

	block.Release()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Move() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not finish after release")
	}

	want := []Operation{{Name: OpMove, Point: desktop.Point{X: 5, Y: 6}}}
	if got := backend.Operations(); !slices.Equal(got, want) {
		t.Fatalf("Operations() = %#v, want %#v", got, want)
	}
}

func TestBlockHonoursContextCancellation(t *testing.T) {
	backend := New()
	block := backend.BlockNext(OpType)
	defer block.Release()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- backend.Type(ctx, "text")
	}()

	select {
	case <-block.Started():
	case <-time.After(5 * time.Second):
		t.Fatal("blocked operation did not start")
	}

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Type() error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not return after context cancellation")
	}
}

func TestOperationsReturnsCopy(t *testing.T) {
	backend := New()
	if err := backend.Click(context.Background(), desktop.ButtonLeft); err != nil {
		t.Fatalf("Click() error = %v", err)
	}

	first := backend.Operations()
	first[0].Button = desktop.ButtonRight

	second := backend.Operations()
	if second[0].Button != desktop.ButtonLeft {
		t.Fatalf("Operations() exposed internal slice: %#v", second)
	}
}

func TestObserveFocusRecordsAndSupportsFailure(t *testing.T) {
	backend := New()
	info := desktop.Info{DisplayBounds: desktop.Rect{X: 0, Y: 0, Width: 800, Height: 600}, GeometryGeneration: 3}
	backend.SetInfo(info)

	obs, err := backend.ObserveFocus(context.Background())
	if err != nil {
		t.Fatalf("default ObserveFocus: %v", err)
	}
	if obs.State != desktop.FocusStateNone || obs.Info != info {
		t.Fatalf("default observation = %#v", obs)
	}
	backend.SetFocus(desktop.FocusStateKnown, 42, desktop.Rect{X: -1, Y: -2, Width: 30, Height: 40})
	obs, err = backend.ObserveFocus(context.Background())
	if err != nil || obs.State != desktop.FocusStateKnown || obs.WindowID != 42 ||
		obs.Bounds != (desktop.Rect{X: -1, Y: -2, Width: 30, Height: 40}) || obs.Info != info {
		t.Fatalf("known observation = %#v, %v", obs, err)
	}
	injected := errors.New("focus failure")
	backend.FailNext(OpFocus, injected)
	if _, err := backend.ObserveFocus(context.Background()); !errors.Is(err, injected) {
		t.Fatalf("injected focus error = %v, want %v", err, injected)
	}
	ops := backend.Operations()
	if len(ops) != 3 || ops[2].Name != OpFocus {
		t.Fatalf("operations = %#v", ops)
	}
}
