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

package executor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	desktopfake "github.com/pzaino/RBee/internal/desktop/fake"
	"github.com/pzaino/RBee/pkg/api"
)

func TestGeometryReadsLiveInfo(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))

	updated := desktop.Info{
		DisplayBounds:      desktop.Rect{X: 0, Y: 0, Width: 1024, Height: 768},
		GeometryGeneration: 2,
	}
	backend.SetInfo(updated)
	info, err := exec.Geometry(context.Background())
	if err != nil {
		t.Fatalf("Geometry: %v", err)
	}
	if info != updated {
		t.Fatalf("info = %#v, want %#v", info, updated)
	}
	if snapshot := exec.Snapshot(); !snapshot.GeometryLoaded || snapshot.Geometry != updated {
		t.Fatalf("snapshot = %#v", snapshot)
	}
}

func TestGeometryFaultsOnUnavailableDisplay(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newLeaseExecutor(t, backend, testExecutorConfig(2, time.Second))
	backend.FailNext(desktopfake.OpInfo, desktop.ErrUnavailable)

	if _, err := exec.Geometry(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Geometry error = %v, want ErrUnavailable", err)
	}
	waitForState(t, exec, StateFaulted)
}

func TestGeometryRejectedBeforeProbe(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec, err := New(backend, testExecutorConfig(2, time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		exec.BeginShutdown()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = exec.Wait(ctx)
		_ = exec.Cleanup(ctx)
	})
	if _, err := exec.Geometry(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Geometry error = %v, want ErrUnavailable", err)
	}
}

func TestTargetedClickMovesThenClicks(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	command := api.Command{Action: api.ActionClick}
	command.SetTarget(12, 34)
	outcome, err := exec.SubmitLease(context.Background(), []api.Command{command}, "test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusCompleted || outcome.Completed != 1 {
		t.Fatalf("outcome = %#v", outcome)
	}
	ops := inputOperations(backend)
	want := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 12, Y: 34}},
		{Name: desktopfake.OpClick, Button: desktop.ButtonLeft},
	}
	if len(ops) != len(want) || ops[0] != want[0] || ops[1] != want[1] {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
}

func TestTargetedRightClickMovesThenClicks(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	command := api.Command{Action: api.ActionRightClick}
	command.SetTarget(20, 30)
	outcome, err := exec.SubmitLease(context.Background(), []api.Command{command}, "test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusCompleted {
		t.Fatalf("outcome = %#v", outcome)
	}
	ops := inputOperations(backend)
	want := []desktopfake.Operation{
		{Name: desktopfake.OpMove, Point: desktop.Point{X: 20, Y: 30}},
		{Name: desktopfake.OpClick, Button: desktop.ButtonRight},
	}
	if len(ops) != len(want) || ops[0] != want[0] || ops[1] != want[1] {
		t.Fatalf("operations = %#v, want %#v", ops, want)
	}
}

func TestTargetedClickReportsUnknownEffectWhenClickFailsAfterMove(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	backend.FailNext(desktopfake.OpClick, desktop.ErrUnavailable)
	command := api.Command{Action: api.ActionClick}
	command.SetTarget(12, 34)

	outcome, err := exec.SubmitLease(context.Background(), []api.Command{command}, "test", testLeaseIDs[exec])
	if err != nil {
		t.Fatalf("SubmitLease: %v", err)
	}
	if outcome.Status != StatusUnavailable || outcome.Effect != EffectUnknown {
		t.Fatalf("outcome = %#v", outcome)
	}
	ops := inputOperations(backend)
	if len(ops) != 2 || ops[0].Name != desktopfake.OpMove || ops[1].Name != desktopfake.OpClick {
		t.Fatalf("operations = %#v, want move then failed click", ops)
	}
	waitForState(t, exec, StateFaulted)
}

func TestGeometryWaitsForActiveCommand(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 2, time.Second)
	click := backend.BlockNext(desktopfake.OpClick)
	defer click.Release()

	commandDone := make(chan Outcome, 1)
	go func() {
		outcome, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec])
		if err != nil {
			t.Errorf("SubmitLease: %v", err)
		}
		commandDone <- outcome
	}()
	waitForStarted(t, click.Started())

	geometryDone := make(chan error, 1)
	go func() {
		_, err := exec.Geometry(context.Background())
		geometryDone <- err
	}()
	waitForQueueLength(t, exec, 1)
	click.Release()
	if outcome := <-commandDone; outcome.Status != StatusCompleted {
		t.Fatalf("command outcome = %#v", outcome)
	}
	if err := <-geometryDone; err != nil {
		t.Fatalf("Geometry: %v", err)
	}
}

func TestGeometryQueueFull(t *testing.T) {
	backend := desktopfake.New()
	backend.SetInfo(testGeometry())
	exec := newProbedExecutor(t, backend, 1, time.Second)
	click := backend.BlockNext(desktopfake.OpClick)
	defer click.Release()
	firstDone := make(chan error, 1)
	go func() {
		_, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec])
		firstDone <- err
	}()
	waitForStarted(t, click.Started())
	secondDone := make(chan error, 1)
	go func() {
		_, err := exec.SubmitLease(context.Background(), []api.Command{{Action: api.ActionClick}}, "test", testLeaseIDs[exec])
		secondDone <- err
	}()
	waitForQueueLength(t, exec, 1)
	if _, err := exec.Geometry(context.Background()); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("Geometry error = %v, want ErrQueueFull", err)
	}
	click.Release()
	if err := <-firstDone; err != nil {
		t.Fatalf("first SubmitLease: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second SubmitLease: %v", err)
	}
}
