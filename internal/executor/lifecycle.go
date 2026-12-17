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
	"time"
)

const (
	lifecycleEventBuffer = 16
	lifecycleFlushGrace  = 50 * time.Millisecond
)

type lifecycleEvent struct {
	from   State
	to     State
	reason string
}

// startLifecycleLogger starts the single bounded diagnostic consumer when a
// logger was configured. Transitions are captured in the authoritative locked
// mutation and enqueued without blocking; this consumer invokes slog outside
// the executor mutex.
func (e *Executor) startLifecycleLogger() {
	if e.lifecycleEvents == nil {
		close(e.lifecycleDone)
		return
	}
	go e.lifecycleLoop()
}

func (e *Executor) lifecycleLoop() {
	defer close(e.lifecycleDone)
	for {
		select {
		case event := <-e.lifecycleEvents:
			e.writeLifecycleEvent(event)
		case <-e.lifecycleStop:
			for {
				select {
				case event := <-e.lifecycleEvents:
					e.writeLifecycleEvent(event)
				default:
					return
				}
			}
		}
	}
}

func (e *Executor) writeLifecycleEvent(event lifecycleEvent) {
	if e.logger == nil {
		return
	}
	attrs := []any{"from", string(event.from), "to", string(event.to), "reason", event.reason}
	if event.to == StateFaulted {
		e.logger.Error("executor state transition", attrs...)
	} else {
		e.logger.Info("executor state transition", attrs...)
	}
}

func (e *Executor) enqueueLifecycleEventLocked(from, to State, reason string) {
	if e.lifecycleEvents == nil {
		return
	}
	event := lifecycleEvent{from: from, to: to, reason: reason}
	select {
	case e.lifecycleEvents <- event:
	default:
		// Diagnostic logging is best effort; execution and authoritative
		// transition/fault counters must never block on a stalled log sink.
	}
}

func (e *Executor) stopLifecycleLogger() {
	if e.lifecycleEvents == nil || e.lifecycleStop == nil {
		return
	}
	e.lifecycleStopOnce.Do(func() {
		close(e.lifecycleStop)
	})
}

// flushLifecycle gives a healthy logger a small bounded chance to drain before
// Wait returns. It never delays or fails native quiescence for a blocked sink.
func (e *Executor) flushLifecycle(ctx context.Context) {
	if e.lifecycleDone == nil {
		return
	}
	select {
	case <-e.lifecycleDone:
		return
	default:
	}
	timer := time.NewTimer(lifecycleFlushGrace)
	defer timer.Stop()
	select {
	case <-e.lifecycleDone:
	case <-ctx.Done():
	case <-timer.C:
	}
}
