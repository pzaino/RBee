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

package metrics

import (
	"sync"
	"time"
)

// ServerCollector owns fixed-size HTTP, admission-denial and handler-slot
// metrics for one HTTP Server. It is independent of the executor collector so
// snapshots can be copied without nested locks; a scrape may therefore observe
// slight cross-subsystem skew.
type ServerCollector struct {
	mu sync.Mutex

	httpRequests  [HTTPRouteCount][HTTPStatusCount]uint64
	httpDurations [HTTPRouteCount]histogram
	denials       [DenialKindCount]uint64
	slotInUse     [SlotScopeCount]uint64
	slotCapacity  [SlotScopeCount]uint64
}

// NewServerCollector returns a bounded HTTP collector with fixed handler-slot
// capacities for native, control and scrape scopes.
func NewServerCollector(nativeCapacity, controlCapacity, scrapeCapacity int) *ServerCollector {
	collector := &ServerCollector{}
	collector.setCapacity(SlotNative, nativeCapacity)
	collector.setCapacity(SlotControl, controlCapacity)
	collector.setCapacity(SlotMetrics, scrapeCapacity)
	return collector
}

func (s *ServerCollector) setCapacity(scope SlotScope, capacity int) {
	if s == nil || int(scope) < 0 || int(scope) >= SlotScopeCount {
		return
	}
	if capacity < 0 {
		capacity = 0
	}
	s.slotCapacity[scope] = uint64(capacity)
}

// ObserveHTTPRequest records one HTTP request that reached RBee handling with
// its finite route category, finite HTTP result status and monotonic duration.
// Status reflects the HTTP response attempted by RBee, not execution success
// or client delivery confirmation.
func (s *ServerCollector) ObserveHTTPRequest(route HTTPRoute, status HTTPStatus, duration time.Duration) {
	if s == nil || int(route) < 0 || int(route) >= HTTPRouteCount ||
		int(status) < 0 || int(status) >= HTTPStatusCount {
		return
	}
	s.mu.Lock()
	s.httpRequests[route][status] = saturatingIncrement(s.httpRequests[route][status])
	s.httpDurations[route].observe(duration)
	s.mu.Unlock()
}

// AdmissionDenied records one decisive pre-admission rejection.
func (s *ServerCollector) AdmissionDenied(kind DenialKind) {
	if s == nil || int(kind) < 0 || int(kind) >= DenialKindCount {
		return
	}
	s.mu.Lock()
	s.denials[kind] = saturatingIncrement(s.denials[kind])
	s.mu.Unlock()
}

// SlotAcquired records one actual handler-slot acquisition.
func (s *ServerCollector) SlotAcquired(scope SlotScope) {
	if s == nil || int(scope) < 0 || int(scope) >= SlotScopeCount {
		return
	}
	s.mu.Lock()
	s.slotInUse[scope] = saturatingIncrement(s.slotInUse[scope])
	s.mu.Unlock()
}

// SlotReleased records one exactly-once slot release without underflow.
func (s *ServerCollector) SlotReleased(scope SlotScope) {
	if s == nil || int(scope) < 0 || int(scope) >= SlotScopeCount {
		return
	}
	s.mu.Lock()
	if s.slotInUse[scope] > 0 {
		s.slotInUse[scope]--
	}
	s.mu.Unlock()
}

// Snapshot copies the server collector's fixed-size state.
func (s *ServerCollector) Snapshot() ServerCounters {
	var counters ServerCounters
	if s == nil {
		return counters
	}
	s.mu.Lock()
	counters.httpRequests = s.httpRequests
	counters.httpDurations = s.httpDurations
	counters.denials = s.denials
	counters.slotInUse = s.slotInUse
	counters.slotCapacity = s.slotCapacity
	s.mu.Unlock()
	return counters
}
