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

package server

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/security"
	"github.com/pzaino/RBee/pkg/api"
)

type d07StatelessAdmission struct{}

func (d07StatelessAdmission) AllowPreAuth(string) bool { return true }
func (d07StatelessAdmission) ReserveWork(string, int) (func(), func(), bool, string) {
	return func() {}, func() {}, true, ""
}
func (d07StatelessAdmission) AllowControl(string) bool { return true }
func (d07StatelessAdmission) AllowMetrics(string) bool { return true }

func d07SendSyntheticTraffic(s *Server, i int) error {
	suffix := strconv.Itoa(i)
	token := "synthetic-token-" + suffix
	var req *http.Request
	switch i % 3 {
	case 0:
		req = httptest.NewRequest(http.MethodGet, "/synthetic-unknown-path-"+suffix, nil)
	case 1:
		req = httptest.NewRequest(http.MethodGet, "/v2/capabilities", nil)
	default:
		req = httptest.NewRequest(http.MethodGet, "/v2/requests/synthetic-request-"+suffix, nil)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(api.RequestIDHeader, "synthetic-request-"+suffix)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	expected := http.StatusNotFound
	if i%3 == 1 {
		expected = http.StatusOK
	}
	if rr.Code != expected {
		return fmt.Errorf("synthetic request %d status=%d want=%d body=%s", i, rr.Code, expected, rr.Body.String())
	}
	return nil
}

func TestD07ReconciliationConcurrentMetricsTrafficAndBoundedAllocations(t *testing.T) {
	auth := security.AuthenticatorFunc(func(r *http.Request) (security.Principal, error) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		return security.Principal{
			ID:       "principal-" + token,
			Desktops: []string{testDesktopID},
			Scopes:   []string{security.ScopeDesktopRead, security.ScopeMetricsRead},
		}, nil
	})
	s, _, _ := newObsFakeServer(t, d07StatelessAdmission{}, auth, metricsServerConfig())

	// Warm HTTP, JSON, logger and metrics paths before observing retained
	// bounded state and per-operation allocations.
	for i := 0; i < 64; i++ {
		if err := d07SendSyntheticTraffic(s, i); err != nil {
			t.Fatalf("warmup traffic: %v", err)
		}
	}
	shapeBeforeLines, shapeBeforeSeries := d06SchemaShape(renderObsMetrics(t, s))

	runtime.GC()
	runtime.GC()
	var heapBefore runtime.MemStats
	runtime.ReadMemStats(&heapBefore)
	snapshotAllocsBefore := testing.AllocsPerRun(10, func() {
		_ = s.metricsSnapshot()
	})
	renderAllocsBefore := testing.AllocsPerRun(10, func() {
		if _, err := metrics.Render(s.metricsSnapshot()); err != nil {
			panic(err)
		}
	})

	const total = 3000
	stop := make(chan struct{})
	var observerWG sync.WaitGroup
	var rendered atomic.Int64
	errCh := make(chan error, 8)
	reportErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}
	for observer := 0; observer < 2; observer++ {
		observerWG.Add(1)
		go func() {
			defer observerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				payload, err := metrics.Render(s.metricsSnapshot())
				if err != nil {
					reportErr(fmt.Errorf("concurrent render: %w", err))
					return
				}
				rendered.Add(1)
				if len(payload) > metrics.MaxPayloadBytes {
					reportErr(fmt.Errorf("concurrent payload=%d exceeds %d", len(payload), metrics.MaxPayloadBytes))
					return
				}
				for _, marker := range []string{"synthetic-token-", "synthetic-request-", "synthetic-unknown-path-"} {
					if bytes.Contains(payload, []byte(marker)) {
						reportErr(fmt.Errorf("concurrent metrics payload exposed %s", marker))
						return
					}
				}
			}
		}()
	}

	var writerWG sync.WaitGroup
	for writer := 0; writer < 2; writer++ {
		writerWG.Add(1)
		go func(writer int) {
			defer writerWG.Done()
			for i := 64 + writer; i < 64+total; i += 2 {
				if err := d07SendSyntheticTraffic(s, i); err != nil {
					reportErr(err)
					return
				}
			}
		}(writer)
	}
	writerWG.Wait()
	close(stop)
	observerWG.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
	if rendered.Load() == 0 {
		t.Fatal("concurrent observer never rendered a snapshot")
	}

	runtime.GC()
	runtime.GC()
	var heapAfter runtime.MemStats
	runtime.ReadMemStats(&heapAfter)
	snapshotAllocsAfter := testing.AllocsPerRun(10, func() {
		_ = s.metricsSnapshot()
	})
	renderAllocsAfter := testing.AllocsPerRun(10, func() {
		if _, err := metrics.Render(s.metricsSnapshot()); err != nil {
			panic(err)
		}
	})

	after := renderObsMetrics(t, s)
	shapeAfterLines, shapeAfterSeries := d06SchemaShape(after)
	if shapeAfterLines != shapeBeforeLines || shapeAfterSeries != shapeBeforeSeries {
		t.Fatalf("metrics schema changed after concurrent traffic: lines %d->%d series %d->%d",
			shapeBeforeLines, shapeAfterLines, shapeBeforeSeries, shapeAfterSeries)
	}
	if len(after) > metrics.MaxPayloadBytes {
		t.Fatalf("metrics payload=%d exceeds %d", len(after), metrics.MaxPayloadBytes)
	}
	var heapDelta int64
	if heapAfter.HeapAlloc >= heapBefore.HeapAlloc {
		heapDelta = int64(heapAfter.HeapAlloc - heapBefore.HeapAlloc)
	} else {
		heapDelta = -int64(heapBefore.HeapAlloc - heapAfter.HeapAlloc)
	}
	totalAllocDelta := heapAfter.TotalAlloc - heapBefore.TotalAlloc
	t.Logf("concurrent_renders=%d retained_heap_before=%d retained_heap_after=%d retained_heap_delta=%d cumulative_alloc_delta=%d snapshot_allocs=%v->%v render_allocs=%v->%v",
		rendered.Load(), heapBefore.HeapAlloc, heapAfter.HeapAlloc, heapDelta, totalAllocDelta,
		snapshotAllocsBefore, snapshotAllocsAfter, renderAllocsBefore, renderAllocsAfter)
	if snapshotAllocsAfter > snapshotAllocsBefore+1 {
		t.Fatalf("snapshot allocations grew with traffic history: %v -> %v", snapshotAllocsBefore, snapshotAllocsAfter)
	}
	// Allow bounded runtime/GC measurement noise around the fixed renderer
	// allocation count without accepting history-proportional growth.
	renderTolerance := renderAllocsBefore/20 + 100
	if renderAllocsAfter > renderAllocsBefore+renderTolerance {
		t.Fatalf("render allocations grew with traffic history: %v -> %v (tolerance %v)",
			renderAllocsBefore, renderAllocsAfter, renderTolerance)
	}
	// The collector schema and history retention are structurally fixed; this
	// retained-live-heap observation catches unbounded retention of synthetic
	// history while distinguishing expected cumulative allocations.
	if heapAfter.HeapAlloc > heapBefore.HeapAlloc+2<<20 {
		t.Fatalf("retained heap grew beyond bounded state after %d unique requests: before=%d after=%d",
			total, heapBefore.HeapAlloc, heapAfter.HeapAlloc)
	}
	if heapDelta > 0 && totalAllocDelta > 0 && uint64(heapDelta) >= totalAllocDelta {
		t.Fatalf("retained heap growth %d is not distinguishable from cumulative allocations %d", heapDelta, totalAllocDelta)
	}
}
