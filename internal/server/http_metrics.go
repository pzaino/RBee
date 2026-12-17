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
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/pzaino/RBee/internal/desktop"
	"github.com/pzaino/RBee/internal/executor"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/pkg/api"
)

// statusResponseWriter captures the HTTP result status while preserving the
// underlying ResponseWriter behavior and capabilities used by net/http.
type statusResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusResponseWriter) Write(payload []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(payload)
}

func (w *statusResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *statusResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hijacker.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (w *statusResponseWriter) Push(target string, opts *http.PushOptions) error {
	if pusher, ok := w.ResponseWriter.(http.Pusher); ok {
		return pusher.Push(target, opts)
	}
	return http.ErrNotSupported
}

func (w *statusResponseWriter) ReadFrom(reader io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if readerFrom, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return readerFrom.ReadFrom(reader)
	}
	return io.Copy(&writeOnlyResponseWriter{w: w}, reader)
}

type writeOnlyResponseWriter struct {
	w *statusResponseWriter
}

func (w *writeOnlyResponseWriter) Write(payload []byte) (int, error) {
	return w.w.Write(payload)
}

func routeForRequestPath(path string) metrics.HTTPRoute {
	switch path {
	case "/healthz":
		return metrics.RouteHealth
	case "/readyz":
		return metrics.RouteReady
	case "/metrics":
		return metrics.RouteMetrics
	case "/v1/rb":
		return metrics.RouteV1Commands
	case "/v1/rb/batch":
		return metrics.RouteV1Batch
	case "/v2/commands":
		return metrics.RouteV2Commands
	case "/v2/commands/batch":
		return metrics.RouteV2Batch
	case "/v2/geometry":
		return metrics.RouteV2Geometry
	case "/v2/focus":
		return metrics.RouteV2Focus
	case "/v2/sessions":
		return metrics.RouteV2Sessions
	case "/v2/capabilities":
		return metrics.RouteV2Capabilities
	}
	if strings.HasPrefix(path, "/v2/sessions/") {
		return metrics.RouteV2Sessions
	}
	if strings.HasPrefix(path, "/v2/requests/") {
		return metrics.RouteV2RequestOutcome
	}
	return metrics.RouteUnknown
}

func (s *Server) httpMetricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		writer := &statusResponseWriter{ResponseWriter: w}
		defer func() {
			status := writer.status
			if recovered := recover(); recovered != nil {
				if status == 0 {
					status = http.StatusInternalServerError
				}
				s.httpMetrics.ObserveHTTPRequest(routeForRequestPath(r.URL.Path), metrics.HTTPStatusFromCode(status), time.Since(start))
				panic(recovered)
			}
			if status == 0 {
				status = http.StatusOK
			}
			s.httpMetrics.ObserveHTTPRequest(routeForRequestPath(r.URL.Path), metrics.HTTPStatusFromCode(status), time.Since(start))
		}()
		next.ServeHTTP(writer, r)
	})
}

func (s *Server) metricsSnapshot() metrics.Snapshot {
	snapshot := s.exec.MetricsSnapshot()
	snapshot.Server = s.httpMetrics.Snapshot()
	if s.tcpStats != nil {
		snapshot.TCP = s.tcpStats()
	}
	return snapshot
}

func (s *Server) deny(kind metrics.DenialKind) {
	s.httpMetrics.AdmissionDenied(kind)
}

func (s *Server) recordSubmissionDenial(err error) {
	switch {
	case errors.Is(err, executor.ErrQueueFull):
		s.deny(metrics.DenialQueueFull)
	case errors.Is(err, executor.ErrOutcomeCapacity):
		s.deny(metrics.DenialOutcomeRegistryCapacity)
	case errors.Is(err, executor.ErrLeaseConflict):
		s.deny(metrics.DenialLeaseConflict)
	case errors.Is(err, executor.ErrLeaseNotFound):
		s.deny(metrics.DenialLeaseNotFound)
	case errors.Is(err, executor.ErrLeaseRequired):
		s.deny(metrics.DenialLeaseRequired)
	case errors.Is(err, executor.ErrLeaseExpired):
		s.deny(metrics.DenialLeaseExpired)
	case errors.Is(err, executor.ErrRequestConflict):
		s.deny(metrics.DenialRequestRequestIDConflict)
	case errors.Is(err, api.ErrInvalidRequestID):
		s.deny(metrics.DenialRequestInvalidRequestID)
	case errors.Is(err, executor.ErrShuttingDown), errors.Is(err, executor.ErrUnavailable):
		s.deny(metrics.DenialStateShutdownOrFault)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		errors.Is(err, executor.ErrExecutionTimeout):
		s.deny(metrics.DenialRequestCancelledBeforeAdmission)
	case errors.Is(err, desktop.ErrUnsupported):
		s.deny(metrics.DenialRequestUnsupported)
	case errors.Is(err, api.ErrInvalidParameter):
		s.deny(metrics.DenialRequestInvalidRequest)
	default:
		s.deny(metrics.DenialOther)
	}
}

func (s *Server) recordWorkRateDenial(stage string) {
	if stage == "global" {
		s.deny(metrics.DenialRateNativeGlobal)
		return
	}
	s.deny(metrics.DenialRateNativePrincipal)
}

func (s *Server) recordLeaseDenial(err error) {
	switch {
	case errors.Is(err, executor.ErrLeaseConflict):
		s.deny(metrics.DenialLeaseConflict)
	case errors.Is(err, executor.ErrLeaseExpired):
		s.deny(metrics.DenialLeaseExpired)
	case errors.Is(err, executor.ErrLeaseRequired):
		s.deny(metrics.DenialLeaseRequired)
	case errors.Is(err, executor.ErrLeaseNotFound):
		s.deny(metrics.DenialLeaseNotFound)
	case errors.Is(err, executor.ErrShuttingDown), errors.Is(err, executor.ErrUnavailable):
		s.deny(metrics.DenialStateShutdownOrFault)
	case errors.Is(err, executor.ErrLeaseReleaseUnconfirmed):
		// An accepted release whose cleanup could not be confirmed is a
		// terminal execution failure, not an admission denial.
		return
	default:
		s.deny(metrics.DenialOther)
	}
}

func (s *Server) recordExecutorAdmissionDenial(err error) {
	if err == nil || !executor.IsAdmissionRejected(err) {
		return
	}
	switch {
	case errors.Is(err, executor.ErrQueueFull):
		s.deny(metrics.DenialQueueFull)
	case errors.Is(err, executor.ErrShuttingDown), errors.Is(err, executor.ErrUnavailable):
		s.deny(metrics.DenialStateShutdownOrFault)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		s.deny(metrics.DenialRequestCancelledBeforeAdmission)
	case errors.Is(err, desktop.ErrUnsupported):
		s.deny(metrics.DenialRequestUnsupported)
	default:
		s.deny(metrics.DenialOther)
	}
}
