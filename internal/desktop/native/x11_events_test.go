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
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/robotn/xgb"
	"github.com/robotn/xgb/xproto"
)

// eventSource is the subset of *xgb.Conn used by the event assertions. Keeping
// it narrow allows deterministic transport-error and extra-event tests without
// a physical X server.
type eventSource interface {
	PollForEvent() (xgb.Event, error)
}

type wheelEvent struct {
	press  bool
	button uint8
}

func (e wheelEvent) String() string {
	kind := "release"
	if e.press {
		kind = "press"
	}
	return fmt.Sprintf("button=%d %s", e.button, kind)
}

func wheelEvents(button uint8, count int) []wheelEvent {
	events := make([]wheelEvent, 0, count*2)
	for i := 0; i < count; i++ {
		events = append(events, wheelEvent{press: true, button: button}, wheelEvent{press: false, button: button})
	}
	return events
}

func formatWheelEvents(events []wheelEvent) string {
	if len(events) == 0 {
		return "none"
	}
	parts := make([]string, len(events))
	for i, event := range events {
		parts[i] = event.String()
	}
	return strings.Join(parts, ", ")
}

func buttonEventFrom(event xgb.Event) (wheelEvent, bool) {
	switch typed := event.(type) {
	case xproto.ButtonPressEvent:
		return wheelEvent{press: true, button: uint8(typed.Detail)}, true
	case xproto.ButtonReleaseEvent:
		return wheelEvent{press: false, button: uint8(typed.Detail)}, true
	default:
		return wheelEvent{}, false
	}
}

func collectWheelEvents(src eventSource, count int, timeout time.Duration) ([]wheelEvent, error) {
	if count < 0 {
		return nil, fmt.Errorf("invalid expected wheel event count %d", count)
	}
	events := make([]wheelEvent, 0, count)
	deadline := time.Now().Add(timeout)
	for len(events) < count {
		if !time.Now().Before(deadline) {
			return events, fmt.Errorf("timed out after %s waiting for %d wheel events; got %s",
				timeout, count, formatWheelEvents(events))
		}
		event, err := src.PollForEvent()
		if err != nil {
			return events, fmt.Errorf("poll event while waiting for wheel events (got %s): %w",
				formatWheelEvents(events), err)
		}
		if event == nil {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if wheel, ok := buttonEventFrom(event); ok {
			events = append(events, wheel)
		}
	}
	return events, nil
}

// verifyWheelSequence checks the exact ordered press/release sequence and then
// requires a bounded quiet interval with no additional button events.
func verifyWheelSequence(src eventSource, want []wheelEvent, timeout, quiet time.Duration) error {
	events, err := collectWheelEvents(src, len(want), timeout)
	if err != nil {
		return err
	}
	for i := range want {
		if events[i] != want[i] {
			return fmt.Errorf("wheel event %d = %s, want %s; got %s",
				i, events[i], want[i], formatWheelEvents(events))
		}
	}
	if err := expectNoButtonEvents(src, quiet); err != nil {
		return fmt.Errorf("after expected wheel sequence [%s]: %w", formatWheelEvents(want), err)
	}
	return nil
}

// expectNoButtonEvents fails on polling errors and on any unexpected button
// press/release during the bounded window.
func expectNoButtonEvents(src eventSource, window time.Duration) error {
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		event, err := src.PollForEvent()
		if err != nil {
			return fmt.Errorf("poll event during no-input check: %w", err)
		}
		if event == nil {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if wheel, ok := buttonEventFrom(event); ok {
			return fmt.Errorf("unexpected button event %s", wheel)
		}
	}
	return nil
}

// drainEventSource discards unrelated events until the connection has been
// quiet for the requested interval. Polling errors and failure to become quiet
// within maxWait are errors, never interpreted as quiet.
func drainEventSource(src eventSource, quiet, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	quietSince := time.Now()
	for time.Now().Before(deadline) {
		event, err := src.PollForEvent()
		if err != nil {
			return fmt.Errorf("poll event during drain: %w", err)
		}
		if event == nil {
			if time.Since(quietSince) >= quiet {
				return nil
			}
			time.Sleep(2 * time.Millisecond)
			continue
		}
		quietSince = time.Now()
	}
	return fmt.Errorf("event drain did not become quiet within %s", maxWait)
}

type pollResult struct {
	event xgb.Event
	err   error
}

type fakeEventSource struct {
	mu      sync.Mutex
	results []pollResult
	index   int
	repeat  xgb.Event
}

func (f *fakeEventSource) PollForEvent() (xgb.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.index < len(f.results) {
		result := f.results[f.index]
		f.index++
		return result.event, result.err
	}
	if f.repeat != nil {
		return f.repeat, nil
	}
	return nil, nil
}

func buttonPress(button uint8) xgb.Event {
	return xproto.ButtonPressEvent{Detail: xproto.Button(button)}
}

func buttonRelease(button uint8) xgb.Event {
	return xproto.ButtonReleaseEvent{Detail: xproto.Button(button)}
}

func TestWheelEventHelpersAcceptExactSequence(t *testing.T) {
	src := &fakeEventSource{results: []pollResult{
		{event: buttonPress(5)},
		{event: buttonRelease(5)},
	}}
	want := wheelEvents(5, 1)
	if err := verifyWheelSequence(src, want, 50*time.Millisecond, 20*time.Millisecond); err != nil {
		t.Fatalf("verifyWheelSequence: %v", err)
	}
}

func TestWheelEventHelpersRejectWrongButton(t *testing.T) {
	src := &fakeEventSource{results: []pollResult{
		{event: buttonPress(5)},
		{event: buttonRelease(5)},
	}}
	err := verifyWheelSequence(src, wheelEvents(4, 1), 50*time.Millisecond, 10*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "wheel event 0") {
		t.Fatalf("error = %v, want wrong-button diagnostic", err)
	}
}

func TestWheelEventHelpersRejectExtraButtonEvents(t *testing.T) {
	src := &fakeEventSource{results: []pollResult{
		{event: buttonPress(5)},
		{event: buttonRelease(5)},
		{event: buttonPress(5)},
		{event: buttonRelease(5)},
	}}
	err := verifyWheelSequence(src, wheelEvents(5, 1), 50*time.Millisecond, 30*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "unexpected button event") {
		t.Fatalf("error = %v, want extra-event diagnostic", err)
	}
}

func TestWheelEventHelpersRejectMissingEvents(t *testing.T) {
	src := &fakeEventSource{}
	err := verifyWheelSequence(src, wheelEvents(5, 1), 20*time.Millisecond, 10*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %v, want timeout diagnostic", err)
	}
}

func TestWheelEventHelpersPropagatePollErrors(t *testing.T) {
	pollErr := errors.New("synthetic connection reset")
	src := &fakeEventSource{results: []pollResult{{err: pollErr}}}
	err := verifyWheelSequence(src, wheelEvents(5, 1), 50*time.Millisecond, 10*time.Millisecond)
	if err == nil || !errors.Is(err, pollErr) || !strings.Contains(err.Error(), "poll event") {
		t.Fatalf("verify error = %v, want wrapped poll error", err)
	}
	if err := expectNoButtonEvents(&fakeEventSource{results: []pollResult{{err: pollErr}}}, 10*time.Millisecond); !errors.Is(err, pollErr) {
		t.Fatalf("no-input error = %v, want wrapped poll error", err)
	}
	if err := drainEventSource(&fakeEventSource{results: []pollResult{{err: pollErr}}}, 10*time.Millisecond, 50*time.Millisecond); !errors.Is(err, pollErr) {
		t.Fatalf("drain error = %v, want wrapped poll error", err)
	}
}

func TestWheelEventHelpersRejectNoInputOnPollError(t *testing.T) {
	// A polling error must not be treated as "no button events".
	src := &fakeEventSource{results: []pollResult{{err: errors.New("read error")}}}
	if err := expectNoButtonEvents(src, 10*time.Millisecond); err == nil {
		t.Fatal("expectNoButtonEvents accepted a polling error as quiet")
	}
}

func TestDrainEventSourceRequiresQuietAndReportsNonQuiet(t *testing.T) {
	if err := drainEventSource(&fakeEventSource{}, 10*time.Millisecond, 100*time.Millisecond); err != nil {
		t.Fatalf("quiet drain: %v", err)
	}
	chatty := &fakeEventSource{repeat: xproto.KeyPressEvent{}}
	err := drainEventSource(chatty, 10*time.Millisecond, 30*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "did not become quiet") {
		t.Fatalf("chatty drain error = %v, want bounded non-quiet error", err)
	}
	withKey := &fakeEventSource{results: []pollResult{
		{event: xproto.KeyPressEvent{}},
		{event: buttonRelease(1)},
	}}
	if err := drainEventSource(withKey, 10*time.Millisecond, 100*time.Millisecond); err != nil {
		t.Fatalf("drain with unrelated events: %v", err)
	}
}
