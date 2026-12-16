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

package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pzaino/RBee/internal/config"
)

func d04WaitFor(t *testing.T, timeout time.Duration, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

type d04RawServer struct {
	cfg      config.Config
	srv      *http.Server
	listener *boundedListener
	cancel   context.CancelFunc
	errCh    chan error
}

func startD04RawServer(t *testing.T, cfg config.Config, handler http.Handler, tlsConfig *tls.Config, maxConnections int) *d04RawServer {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	bounded, err := newBoundedListener(raw, maxConnections)
	if err != nil {
		_ = raw.Close()
		t.Fatalf("newBoundedListener: %v", err)
	}
	srv := newHTTPServer(cfg, handler)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve(ctx, srv, bounded, tlsConfig, 2*time.Second, time.Second, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	running := &d04RawServer{cfg: cfg, srv: srv, listener: bounded, cancel: cancel, errCh: errCh}
	t.Cleanup(func() {
		if err := running.stop(); err != nil && !t.Failed() {
			t.Errorf("raw server shutdown: %v", err)
		}
	})
	return running
}

func (s *d04RawServer) stop() error {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if s.errCh == nil {
		return nil
	}
	select {
	case err := <-s.errCh:
		s.errCh = nil
		return err
	case <-time.After(4 * time.Second):
		_ = s.listener.Close()
		return errors.New("raw server shutdown timed out")
	}
}

func d04WriteHTTPRequest(conn net.Conn, method, path string, body []byte, extraHeaders string) error {
	var builder strings.Builder
	fmt.Fprintf(&builder, "%s %s HTTP/1.1\r\nHost: test\r\n", method, path)
	if extraHeaders != "" {
		builder.WriteString(extraHeaders)
		if !strings.HasSuffix(extraHeaders, "\r\n") {
			builder.WriteString("\r\n")
		}
	}
	if body != nil {
		fmt.Fprintf(&builder, "Content-Length: %d\r\n", len(body))
	}
	builder.WriteString("\r\n")
	_, err := io.WriteString(conn, builder.String())
	if err != nil {
		return err
	}
	if len(body) > 0 {
		_, err = conn.Write(body)
	}
	return err
}

func d04ReadHTTPStatus(t *testing.T, reader *bufio.Reader) (int, *http.Response) {
	t.Helper()
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, resp
}

func d04DialTCP(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	return conn
}

func d04DialTLS(t *testing.T, addr string, cfg *tls.Config) net.Conn {
	t.Helper()
	raw := d04DialTCP(t, addr)
	conn := tls.Client(raw, d04WithServerName(cfg, addr))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		t.Fatalf("TLS handshake: %v", err)
	}
	return conn
}

type d04BlockingHandler struct {
	active  atomic.Int32
	max     atomic.Int32
	started chan string
	mu      sync.Mutex
	release map[string]chan struct{}
	hits    atomic.Int32
}

func newD04BlockingHandler() *d04BlockingHandler {
	return &d04BlockingHandler{
		started: make(chan string, 32),
		release: make(map[string]chan struct{}),
	}
}

func (h *d04BlockingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	current := h.active.Add(1)
	for {
		max := h.max.Load()
		if current <= max || h.max.CompareAndSwap(max, current) {
			break
		}
	}
	h.hits.Add(1)
	id := r.URL.Query().Get("id")
	release := make(chan struct{})
	h.mu.Lock()
	h.release[id] = release
	h.mu.Unlock()
	h.started <- id
	if id != "fast" {
		<-release
	}
	h.active.Add(-1)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok")
}

func (h *d04BlockingHandler) releaseID(id string) {
	h.mu.Lock()
	ch := h.release[id]
	h.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

type d04CountingListener struct {
	net.Listener
	accepted atomic.Uint64
}

func (l *d04CountingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

func TestD04BoundedListenerCapsAcceptedConnections(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	counting := &d04CountingListener{Listener: raw}
	bounded, err := newBoundedListener(counting, 2)
	if err != nil {
		t.Fatalf("newBoundedListener: %v", err)
	}
	handler := newD04BlockingHandler()
	cfg := config.Default()
	cfg.Server.ReadHeaderTimeout = config.Duration(2 * time.Second)
	cfg.Server.ReadTimeout = config.Duration(2 * time.Second)
	cfg.Server.WriteTimeout = config.Duration(3 * time.Second)
	cfg.Server.IdleTimeout = config.Duration(time.Second)
	srv := newHTTPServer(cfg, handler)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve(ctx, srv, bounded, nil, 2*time.Second, time.Second, nil, testLifecycleLogger())
	}()
	defer func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(4 * time.Second):
			_ = bounded.Close()
		}
	}()

	conns := make([]net.Conn, 0, 3)
	readers := make([]*bufio.Reader, 0, 3)
	for i := 0; i < 2; i++ {
		conn := d04DialTCP(t, bounded.Addr().String())
		conns = append(conns, conn)
		readers = append(readers, bufio.NewReader(conn))
		if err := d04WriteHTTPRequest(conn, http.MethodGet, fmt.Sprintf("/?id=%d", i), nil, ""); err != nil {
			t.Fatalf("write request %d: %v", i, err)
		}
	}
	seenIDs := make(map[string]bool)
	for len(seenIDs) < 2 {
		select {
		case id := <-handler.started:
			seenIDs[id] = true
		case <-time.After(2 * time.Second):
			t.Fatal("handler did not start")
		}
	}
	if !seenIDs["0"] || !seenIDs["1"] {
		t.Fatalf("started ids = %#v, want 0 and 1", seenIDs)
	}
	if got := counting.accepted.Load(); got != 2 {
		t.Fatalf("accepted = %d, want 2", got)
	}
	if got := bounded.ActiveConnections(); got != 2 {
		t.Fatalf("active = %d, want 2", got)
	}

	beforeGoroutines := runtime.NumGoroutine()
	third, err := net.DialTimeout("tcp", bounded.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("third TCP connect should enter the OS backlog: %v", err)
	}
	defer third.Close()
	if err := d04WriteHTTPRequest(third, http.MethodGet, "/?id=2", nil, ""); err != nil {
		t.Fatalf("write third request: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if got := counting.accepted.Load(); got != 2 {
		t.Fatalf("accepted with full capacity = %d, want 2", got)
	}
	if got := bounded.ActiveConnections(); got != 2 {
		t.Fatalf("active with full capacity = %d, want 2", got)
	}
	select {
	case id := <-handler.started:
		t.Fatalf("third request started while capacity was full: %q", id)
	default:
	}
	if after := runtime.NumGoroutine(); after > beforeGoroutines+2 {
		t.Fatalf("goroutines grew with queued client: before=%d after=%d", beforeGoroutines, after)
	}
	t.Logf("backlog observation: third TCP connect succeeded while accepted=%d active=%d max=%d", counting.accepted.Load(), bounded.ActiveConnections(), handler.max.Load())

	handler.releaseID("0")
	status, _ := d04ReadHTTPStatus(t, readers[0])
	if status != http.StatusOK {
		t.Fatalf("first response status = %d", status)
	}
	_ = conns[0].Close()
	conns = conns[1:]
	_ = readers
	d04WaitFor(t, 3*time.Second, "third request after slot release", func() bool {
		select {
		case id := <-handler.started:
			return id == "2"
		default:
			return false
		}
	})
	if got := counting.accepted.Load(); got != 3 {
		t.Fatalf("accepted after release = %d, want 3", got)
	}
	if got := handler.max.Load(); got > 2 {
		t.Fatalf("peak active handlers = %d, want <= 2", got)
	}
	handler.releaseID("1")
	handler.releaseID("2")
	for _, conn := range conns {
		_ = conn.Close()
	}
	_ = third.Close()
	d04WaitFor(t, 3*time.Second, "all connections released", func() bool {
		return bounded.ActiveConnections() == 0
	})
	if bounded.AcceptedConnections() != 3 {
		t.Fatalf("listener accepted count = %d, want 3", bounded.AcceptedConnections())
	}
}

type d04FakeAddr string

func (a d04FakeAddr) Network() string { return "tcp" }
func (a d04FakeAddr) String() string  { return string(a) }

type d04FakeConn struct {
	closeCalls atomic.Int32
	closed     chan struct{}
	once       sync.Once
}

func newD04FakeConn() *d04FakeConn {
	return &d04FakeConn{closed: make(chan struct{})}
}

func (c *d04FakeConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *d04FakeConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *d04FakeConn) LocalAddr() net.Addr              { return d04FakeAddr("local") }
func (c *d04FakeConn) RemoteAddr() net.Addr             { return d04FakeAddr("remote") }
func (c *d04FakeConn) SetDeadline(time.Time) error      { return nil }
func (c *d04FakeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *d04FakeConn) SetWriteDeadline(time.Time) error { return nil }
func (c *d04FakeConn) Close() error {
	c.closeCalls.Add(1)
	c.once.Do(func() { close(c.closed) })
	return nil
}

type d04ScriptedListener struct {
	acceptCalls atomic.Int64
	closeCalls  atomic.Int64
	conns       chan net.Conn
	errs        chan error
	closed      chan struct{}
	closeOnce   sync.Once
}

func newD04ScriptedListener() *d04ScriptedListener {
	return &d04ScriptedListener{
		conns:  make(chan net.Conn, 4),
		errs:   make(chan error, 4),
		closed: make(chan struct{}),
	}
}

func (l *d04ScriptedListener) Accept() (net.Conn, error) {
	l.acceptCalls.Add(1)
	select {
	case conn := <-l.conns:
		return conn, nil
	case err := <-l.errs:
		return nil, err
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *d04ScriptedListener) Close() error {
	l.closeCalls.Add(1)
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *d04ScriptedListener) Addr() net.Addr { return d04FakeAddr("scripted") }

func TestD04BoundedListenerCloseAcceptErrorsAndIdempotentRelease(t *testing.T) {
	t.Run("close wakes capacity waiter", func(t *testing.T) {
		inner := newD04ScriptedListener()
		bounded, err := newBoundedListener(inner, 1)
		if err != nil {
			t.Fatalf("newBoundedListener: %v", err)
		}
		first := newD04FakeConn()
		inner.conns <- first
		conn, err := bounded.Accept()
		if err != nil {
			t.Fatalf("first Accept: %v", err)
		}
		if bounded.ActiveConnections() != 1 {
			t.Fatalf("active = %d", bounded.ActiveConnections())
		}
		acceptDone := make(chan error, 1)
		go func() {
			_, err := bounded.Accept()
			acceptDone <- err
		}()
		time.Sleep(40 * time.Millisecond)
		if calls := inner.acceptCalls.Load(); calls != 1 {
			t.Fatalf("waiting Accept called inner listener %d times, want 1", calls)
		}
		if err := bounded.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-acceptDone:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("waiter error = %v, want net.ErrClosed", err)
			}
		case <-time.After(time.Second):
			t.Fatal("capacity waiter did not wake on Close")
		}
		if calls := inner.closeCalls.Load(); calls != 1 {
			t.Fatalf("inner Close calls = %d, want 1", calls)
		}
		if err := bounded.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if calls := inner.closeCalls.Load(); calls != 1 {
			t.Fatalf("inner Close calls after repeated Close = %d, want 1", calls)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("conn Close: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("second conn Close: %v", err)
		}
		if calls := first.closeCalls.Load(); calls != 1 {
			t.Fatalf("underlying conn Close calls = %d, want 1", calls)
		}
		if got := bounded.ActiveConnections(); got != 0 {
			t.Fatalf("active after close = %d, want 0", got)
		}
	})

	t.Run("accept error releases reservation", func(t *testing.T) {
		inner := newD04ScriptedListener()
		bounded, err := newBoundedListener(inner, 1)
		if err != nil {
			t.Fatalf("newBoundedListener: %v", err)
		}
		defer bounded.Close()
		sentinel := errors.New("synthetic accept failure")
		inner.errs <- sentinel
		if _, err := bounded.Accept(); !errors.Is(err, sentinel) {
			t.Fatalf("Accept error = %v, want sentinel", err)
		}
		first := newD04FakeConn()
		inner.conns <- first
		conn, err := bounded.Accept()
		if err != nil {
			t.Fatalf("Accept after error leaked a slot: %v", err)
		}
		_ = conn.Close()
		if got := bounded.ActiveConnections(); got != 0 {
			t.Fatalf("active = %d", got)
		}
	})

	t.Run("close wakes blocked inner Accept", func(t *testing.T) {
		inner := newD04ScriptedListener()
		bounded, err := newBoundedListener(inner, 1)
		if err != nil {
			t.Fatalf("newBoundedListener: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := bounded.Accept()
			done <- err
		}()
		d04WaitFor(t, time.Second, "inner Accept blocked", func() bool {
			return inner.acceptCalls.Load() == 1
		})
		if err := bounded.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("Accept unexpectedly succeeded after Close")
			}
		case <-time.After(time.Second):
			t.Fatal("Accept did not wake after Close")
		}
		if inner.closeCalls.Load() != 1 {
			t.Fatalf("inner Close calls = %d, want 1", inner.closeCalls.Load())
		}
	})
}

func TestD04TLSHandshakeTimeoutAndInvalidHandshakesReleaseSlot(t *testing.T) {
	pki := newD04PKI(t)
	cfg := config.Default()
	cfg.Server.ReadHeaderTimeout = config.Duration(150 * time.Millisecond)
	cfg.Server.ReadTimeout = config.Duration(300 * time.Millisecond)
	cfg.Server.WriteTimeout = config.Duration(2 * time.Second)
	cfg.Server.IdleTimeout = config.Duration(300 * time.Millisecond)
	tlsConfig := tlsConfigForCertificate(pki.server)
	var hits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	bounded, err := newBoundedListener(raw, 1)
	if err != nil {
		t.Fatalf("newBoundedListener: %v", err)
	}
	srv := newHTTPServer(cfg, handler)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve(ctx, srv, bounded, tlsConfig, 2*time.Second, time.Second, nil, testLifecycleLogger())
	}()
	defer func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(4 * time.Second):
			_ = bounded.Close()
		}
	}()
	addr := bounded.Addr().String()
	clientTLS := pki.clientTLSConfig(nil)

	// A TCP client that never sends a ClientHello must be released by the
	// verified Go TLS handshake deadline (min positive read/header/write timeout).
	stalled := d04DialTCP(t, addr)
	_ = stalled.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	_, _ = stalled.Read(buf)
	_ = stalled.Close()
	d04WaitFor(t, 3*time.Second, "stalled handshake slot release", func() bool {
		return bounded.ActiveConnections() == 0
	})
	if hits.Load() != 0 {
		t.Fatalf("stalled handshake reached handler %d times", hits.Load())
	}
	if bounded.AcceptedConnections() != 1 {
		t.Fatalf("accepted after stalled handshake = %d", bounded.AcceptedConnections())
	}

	valid := d04DialTLS(t, addr, clientTLS)
	reader := bufio.NewReader(valid)
	if err := d04WriteHTTPRequest(valid, http.MethodGet, "/", nil, "Connection: close\r\n"); err != nil {
		t.Fatalf("write valid request: %v", err)
	}
	if status, _ := d04ReadHTTPStatus(t, reader); status != http.StatusOK {
		t.Fatalf("valid status = %d", status)
	}
	_ = valid.Close()
	d04WaitFor(t, 3*time.Second, "valid connection close", func() bool {
		return bounded.ActiveConnections() == 0
	})
	if hits.Load() != 1 {
		t.Fatalf("handler hits = %d, want 1", hits.Load())
	}

	// Repeated invalid handshakes must each release the single slot.
	for i := 0; i < 4; i++ {
		invalid := d04DialTCP(t, addr)
		_ = invalid.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.WriteString(invalid, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		_, _ = io.ReadAll(invalid)
		_ = invalid.Close()
		d04WaitFor(t, 3*time.Second, "invalid handshake slot release", func() bool {
			return bounded.ActiveConnections() == 0
		})
	}
	if hits.Load() != 1 {
		t.Fatalf("invalid handshakes reached handler: hits=%d", hits.Load())
	}
	valid = d04DialTLS(t, addr, clientTLS)
	reader = bufio.NewReader(valid)
	if err := d04WriteHTTPRequest(valid, http.MethodGet, "/", nil, "Connection: close\r\n"); err != nil {
		t.Fatalf("write valid request after invalid: %v", err)
	}
	if status, _ := d04ReadHTTPStatus(t, reader); status != http.StatusOK {
		t.Fatalf("valid after invalid status = %d", status)
	}
	_ = valid.Close()
	d04WaitFor(t, 3*time.Second, "final connection close", func() bool {
		return bounded.ActiveConnections() == 0
	})
	if hits.Load() != 2 {
		t.Fatalf("final handler hits = %d, want 2", hits.Load())
	}
}

func TestD04SlowHeadersBodyOversizedHeaderAndIdleKeepalive(t *testing.T) {
	cfg := config.Default()
	cfg.Server.ReadHeaderTimeout = config.Duration(200 * time.Millisecond)
	cfg.Server.ReadTimeout = config.Duration(400 * time.Millisecond)
	cfg.Server.WriteTimeout = config.Duration(2 * time.Second)
	cfg.Server.IdleTimeout = config.Duration(250 * time.Millisecond)
	cfg.Server.MaxHeaderBytes = 256
	var hits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return
			}
		}
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	running := startD04RawServer(t, cfg, handler, nil, 1)
	addr := running.listener.Addr().String()

	validRequest := func() {
		t.Helper()
		conn := d04DialTCP(t, addr)
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if err := d04WriteHTTPRequest(conn, http.MethodGet, "/", nil, "Connection: close\r\n"); err != nil {
			t.Fatalf("write valid request: %v", err)
		}
		if status, _ := d04ReadHTTPStatus(t, bufio.NewReader(conn)); status != http.StatusOK {
			t.Fatalf("valid status = %d", status)
		}
		d04WaitFor(t, 2*time.Second, "valid connection release", func() bool {
			return running.listener.ActiveConnections() == 0
		})
	}

	// Slow/incomplete headers are bounded by ReadHeaderTimeout.
	slowHeader := d04DialTCP(t, addr)
	_, _ = io.WriteString(slowHeader, "GET / HTTP/1.1\r\nHost: test\r\nX-Partial: ")
	d04WaitFor(t, 3*time.Second, "slow header timeout release", func() bool {
		return running.listener.ActiveConnections() == 0
	})
	_ = slowHeader.Close()
	if hits.Load() != 0 {
		t.Fatalf("slow header reached handler: hits=%d", hits.Load())
	}
	validRequest()

	// Slow body is bounded by ReadTimeout.
	slowBody := d04DialTCP(t, addr)
	_, _ = io.WriteString(slowBody, "POST / HTTP/1.1\r\nHost: test\r\nContent-Length: 100\r\n\r\nx")
	d04WaitFor(t, 3*time.Second, "slow body timeout release", func() bool {
		return running.listener.ActiveConnections() == 0
	})
	_ = slowBody.Close()
	validRequest()

	// Oversized headers are rejected without reaching the handler.
	oversized := d04DialTCP(t, addr)
	_ = oversized.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(oversized, "GET / HTTP/1.1\r\nHost: test\r\nX-Pad: "+strings.Repeat("a", 8192)+"\r\n\r\n")
	line, _ := bufio.NewReader(oversized).ReadString('\n')
	if !strings.Contains(line, "431") {
		t.Fatalf("oversized header response line = %q, want 431", line)
	}
	_ = oversized.Close()
	d04WaitFor(t, 3*time.Second, "oversized header release", func() bool {
		return running.listener.ActiveConnections() == 0
	})
	validRequest()

	// Idle keepalive connections are closed by IdleTimeout.
	hitsBefore := hits.Load()
	keepalive := d04DialTCP(t, addr)
	reader := bufio.NewReader(keepalive)
	if err := d04WriteHTTPRequest(keepalive, http.MethodGet, "/", nil, ""); err != nil {
		t.Fatalf("keepalive request: %v", err)
	}
	if status, _ := d04ReadHTTPStatus(t, reader); status != http.StatusOK {
		t.Fatalf("keepalive status = %d", status)
	}
	if hits.Load() != hitsBefore+1 {
		t.Fatalf("keepalive handler hits = %d, want %d", hits.Load(), hitsBefore+1)
	}
	if running.listener.ActiveConnections() != 1 {
		t.Fatalf("keepalive active connections = %d, want 1", running.listener.ActiveConnections())
	}
	d04WaitFor(t, 3*time.Second, "idle keepalive close", func() bool {
		return running.listener.ActiveConnections() == 0
	})
	_ = keepalive.Close()
	validRequest()
}

func TestD04PersistentConnectionCountsOnceAndLeaksNoSlot(t *testing.T) {
	cfg := config.Default()
	cfg.Server.ReadHeaderTimeout = config.Duration(time.Second)
	cfg.Server.ReadTimeout = config.Duration(2 * time.Second)
	cfg.Server.WriteTimeout = config.Duration(2 * time.Second)
	cfg.Server.IdleTimeout = config.Duration(time.Second)
	var hits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	running := startD04RawServer(t, cfg, handler, nil, 1)
	addr := running.listener.Addr().String()

	conn := d04DialTCP(t, addr)
	reader := bufio.NewReader(conn)
	for i := 0; i < 3; i++ {
		if err := d04WriteHTTPRequest(conn, http.MethodGet, "/", nil, ""); err != nil {
			t.Fatalf("keepalive request %d: %v", i, err)
		}
		if status, _ := d04ReadHTTPStatus(t, reader); status != http.StatusOK {
			t.Fatalf("keepalive status %d = %d", i, status)
		}
		if running.listener.AcceptedConnections() != 1 || running.listener.ActiveConnections() != 1 {
			t.Fatalf("keepalive accounting accepted=%d active=%d, want 1/1", running.listener.AcceptedConnections(), running.listener.ActiveConnections())
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("persistent hits = %d, want 3", hits.Load())
	}

	// Abrupt TCP reset must still release exactly one slot.
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
	d04WaitFor(t, 2*time.Second, "reset connection release", func() bool {
		return running.listener.ActiveConnections() == 0
	})
	if hits.Load() != 3 {
		t.Fatalf("reset connection unexpectedly reached handler: hits=%d", hits.Load())
	}

	second := d04DialTCP(t, addr)
	_ = second.SetDeadline(time.Now().Add(2 * time.Second))
	if err := d04WriteHTTPRequest(second, http.MethodGet, "/", nil, "Connection: close\r\n"); err != nil {
		t.Fatalf("second request: %v", err)
	}
	if status, _ := d04ReadHTTPStatus(t, bufio.NewReader(second)); status != http.StatusOK {
		t.Fatalf("second status = %d", status)
	}
	_ = second.Close()
	d04WaitFor(t, 2*time.Second, "second connection release", func() bool {
		return running.listener.ActiveConnections() == 0
	})
	if hits.Load() != 4 {
		t.Fatalf("final hits = %d, want 4", hits.Load())
	}
	if running.listener.AcceptedConnections() != 2 {
		t.Fatalf("accepted = %d, want 2", running.listener.AcceptedConnections())
	}
}

func TestD04ShutdownWithIdleAndHandshakingSockets(t *testing.T) {
	pki := newD04PKI(t)
	cfg := config.Default()
	cfg.Server.ReadHeaderTimeout = config.Duration(3 * time.Second)
	cfg.Server.ReadTimeout = config.Duration(3 * time.Second)
	cfg.Server.WriteTimeout = config.Duration(3 * time.Second)
	cfg.Server.IdleTimeout = config.Duration(3 * time.Second)
	tlsConfig := tlsConfigForCertificate(pki.server)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	bounded, err := newBoundedListener(raw, 2)
	if err != nil {
		t.Fatalf("newBoundedListener: %v", err)
	}
	srv := newHTTPServer(cfg, handler)
	ctx, cancel := context.WithCancel(context.Background())
	coordinator := &testCoordinator{}
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve(ctx, srv, bounded, tlsConfig, 400*time.Millisecond, 200*time.Millisecond, coordinator, testLifecycleLogger())
	}()
	addr := bounded.Addr().String()
	clientTLS := pki.clientTLSConfig(nil)

	idle := d04DialTLS(t, addr, clientTLS)
	idleReader := bufio.NewReader(idle)
	if err := d04WriteHTTPRequest(idle, http.MethodGet, "/", nil, ""); err != nil {
		t.Fatalf("idle request: %v", err)
	}
	if status, _ := d04ReadHTTPStatus(t, idleReader); status != http.StatusOK {
		t.Fatalf("idle status = %d", status)
	}
	handshaking := d04DialTCP(t, addr)
	d04WaitFor(t, 2*time.Second, "both sockets accepted", func() bool {
		return bounded.ActiveConnections() == 2 && bounded.AcceptedConnections() == 2
	})
	// No request/Greeting bytes were sent on handshaking; idle is keepalive.
	start := time.Now()
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serve shutdown error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not shut down within budget")
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("shutdown took %s, expected bounded prompt close", elapsed)
	}
	if len(coordinator.events) != 3 || coordinator.events[0] != "begin" || coordinator.events[1] != "wait" || coordinator.events[2] != "cleanup" {
		t.Fatalf("shutdown events = %#v", coordinator.events)
	}
	if coordinator.cleanupCtx != nil {
		t.Fatalf("cleanup context expired: %v", coordinator.cleanupCtx)
	}
	d04WaitFor(t, time.Second, "owned connections closed", func() bool {
		return bounded.ActiveConnections() == 0
	})
	_ = idle.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := idleReader.ReadByte(); err == nil {
		t.Fatal("idle connection remained readable after shutdown")
	}
	_ = handshaking.SetReadDeadline(time.Now().Add(time.Second))
	var byteBuf [1]byte
	if _, err := handshaking.Read(byteBuf[:]); err == nil {
		t.Fatal("handshaking connection remained open after shutdown")
	}
	_ = idle.Close()
	_ = handshaking.Close()
}

func TestD04ShutdownDrainsActiveHandlerWithoutClosingItEarly(t *testing.T) {
	cfg := config.Default()
	cfg.Server.ReadHeaderTimeout = config.Duration(time.Second)
	cfg.Server.ReadTimeout = config.Duration(2 * time.Second)
	cfg.Server.WriteTimeout = config.Duration(2 * time.Second)
	cfg.Server.IdleTimeout = config.Duration(time.Second)
	started := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "done")
	})
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	bounded, err := newBoundedListener(raw, 1)
	if err != nil {
		t.Fatalf("newBoundedListener: %v", err)
	}
	srv := newHTTPServer(cfg, handler)
	ctx, cancel := context.WithCancel(context.Background())
	coordinator := &testCoordinator{}
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve(ctx, srv, bounded, nil, 2*time.Second, 200*time.Millisecond, coordinator, testLifecycleLogger())
	}()
	conn := d04DialTCP(t, bounded.Addr().String())
	reader := bufio.NewReader(conn)
	if err := d04WriteHTTPRequest(conn, http.MethodGet, "/", nil, "Connection: close\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}
	cancel()
	select {
	case err := <-errCh:
		t.Fatalf("serve returned before active handler drained: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("active response lost: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "done" {
		t.Fatalf("active body = %q, want done", body)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serve shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not finish after active handler")
	}
	_ = conn.Close()
	d04WaitFor(t, time.Second, "connection release", func() bool {
		return bounded.ActiveConnections() == 0
	})
	if len(coordinator.events) != 3 || coordinator.events[0] != "begin" || coordinator.events[1] != "wait" || coordinator.events[2] != "cleanup" {
		t.Fatalf("shutdown events = %#v", coordinator.events)
	}
}

func TestD04ConnectionCapWithLoopbackTLSAndMTLSProfiles(t *testing.T) {
	pki := newD04PKI(t)
	profiles := []struct {
		name      string
		tlsConfig *tls.Config
		clientTLS *tls.Config
	}{
		{name: "loopback-http", tlsConfig: nil, clientTLS: nil},
		{name: "tls-token", tlsConfig: tlsConfigForCertificate(pki.server), clientTLS: pki.clientTLSConfig(nil)},
		{name: "mtls", tlsConfig: mtlsConfigForCertificate(pki.server, pki.caPool), clientTLS: pki.clientTLSConfig(&pki.clientMapped)},
	}
	for _, profile := range profiles {
		t.Run(profile.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Server.ReadHeaderTimeout = config.Duration(3 * time.Second)
			cfg.Server.ReadTimeout = config.Duration(3 * time.Second)
			cfg.Server.WriteTimeout = config.Duration(3 * time.Second)
			cfg.Server.IdleTimeout = config.Duration(3 * time.Second)
			handler := newD04BlockingHandler()
			raw, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			bounded, err := newBoundedListener(raw, 2)
			if err != nil {
				t.Fatalf("newBoundedListener: %v", err)
			}
			srv := newHTTPServer(cfg, handler)
			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() {
				errCh <- serve(ctx, srv, bounded, profile.tlsConfig, 2*time.Second, time.Second, nil, testLifecycleLogger())
			}()
			defer func() {
				cancel()
				select {
				case <-errCh:
				case <-time.After(4 * time.Second):
					_ = bounded.Close()
				}
			}()
			addr := bounded.Addr().String()

			type client struct {
				conn   net.Conn
				reader *bufio.Reader
			}
			clients := make([]client, 0, 2)
			dial := func() client {
				var conn net.Conn
				if profile.clientTLS != nil {
					conn = d04DialTLS(t, addr, profile.clientTLS)
				} else {
					conn = d04DialTCP(t, addr)
				}
				return client{conn: conn, reader: bufio.NewReader(conn)}
			}
			for i := 0; i < 2; i++ {
				c := dial()
				clients = append(clients, c)
				if err := d04WriteHTTPRequest(c.conn, http.MethodGet, fmt.Sprintf("/?id=%d", i), nil, ""); err != nil {
					t.Fatalf("write request %d: %v", i, err)
				}
			}
			seenIDs := make(map[string]bool)
			for len(seenIDs) < 2 {
				select {
				case id := <-handler.started:
					seenIDs[id] = true
				case <-time.After(3 * time.Second):
					t.Fatal("handlers did not start")
				}
			}
			if !seenIDs["0"] || !seenIDs["1"] {
				t.Fatalf("started ids = %#v, want 0 and 1", seenIDs)
			}
			if bounded.ActiveConnections() != 2 || bounded.AcceptedConnections() != 2 {
				t.Fatalf("full capacity accepted=%d active=%d, want 2/2", bounded.AcceptedConnections(), bounded.ActiveConnections())
			}

			// Third TCP socket stays unaccepted, so no TLS handshake starts.
			third := d04DialTCP(t, addr)
			defer third.Close()
			time.Sleep(120 * time.Millisecond)
			if bounded.AcceptedConnections() != 2 {
				t.Fatalf("third socket was accepted before a slot was free: %d", bounded.AcceptedConnections())
			}
			if handler.hits.Load() != 2 {
				t.Fatalf("third request reached handler: hits=%d", handler.hits.Load())
			}

			handler.releaseID("0")
			if status, _ := d04ReadHTTPStatus(t, clients[0].reader); status != http.StatusOK {
				t.Fatalf("first status = %d", status)
			}
			_ = clients[0].conn.Close()
			d04WaitFor(t, 3*time.Second, "third connection accepted", func() bool {
				return bounded.AcceptedConnections() == 3 && bounded.ActiveConnections() == 2
			})
			var thirdConn net.Conn = third
			if profile.clientTLS != nil {
				tlsConn := tls.Client(third, d04WithServerName(profile.clientTLS, addr))
				hsCtx, cancelHS := context.WithTimeout(context.Background(), 2*time.Second)
				if err := tlsConn.HandshakeContext(hsCtx); err != nil {
					cancelHS()
					t.Fatalf("third TLS handshake: %v", err)
				}
				cancelHS()
				thirdConn = tlsConn
			}
			thirdReader := bufio.NewReader(thirdConn)
			if err := d04WriteHTTPRequest(thirdConn, http.MethodGet, "/?id=2", nil, "Connection: close\r\n"); err != nil {
				t.Fatalf("third request: %v", err)
			}
			select {
			case id := <-handler.started:
				if id != "2" {
					t.Fatalf("third started id = %q", id)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("third request did not start after slot release")
			}
			handler.releaseID("1")
			handler.releaseID("2")
			if status, _ := d04ReadHTTPStatus(t, thirdReader); status != http.StatusOK {
				t.Fatalf("third status = %d", status)
			}
			_ = clients[1].conn.Close()
			_ = thirdConn.Close()
			d04WaitFor(t, 3*time.Second, "all profile connections released", func() bool {
				return bounded.ActiveConnections() == 0
			})
			if handler.max.Load() > 2 {
				t.Fatalf("peak active handlers = %d, want <=2", handler.max.Load())
			}
		})
	}
}

func d04OpenFDCount() int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

func TestD04RepeatedListenerShutdownNoDescriptorOrGoroutineLeak(t *testing.T) {
	cfg := config.Default()
	cfg.Server.ReadHeaderTimeout = config.Duration(time.Second)
	cfg.Server.ReadTimeout = config.Duration(2 * time.Second)
	cfg.Server.WriteTimeout = config.Duration(2 * time.Second)
	cfg.Server.IdleTimeout = config.Duration(time.Second)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	beforeFD := d04OpenFDCount()
	beforeGoroutines := runtime.NumGoroutine()
	const cycles = 20
	for i := 0; i < cycles; i++ {
		raw, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("cycle %d listen: %v", i, err)
		}
		bounded, err := newBoundedListener(raw, 2)
		if err != nil {
			_ = raw.Close()
			t.Fatalf("cycle %d bounded listener: %v", i, err)
		}
		srv := newHTTPServer(cfg, handler)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- serve(ctx, srv, bounded, nil, time.Second, 500*time.Millisecond, nil, testLifecycleLogger())
		}()
		addr := bounded.Addr().String()

		// One idle keepalive connection and one silent handshaking HTTP
		// connection both occupy slots and must be closed on shutdown.
		idle := d04DialTCP(t, addr)
		reader := bufio.NewReader(idle)
		if err := d04WriteHTTPRequest(idle, http.MethodGet, "/", nil, ""); err != nil {
			t.Fatalf("cycle %d request: %v", i, err)
		}
		if status, _ := d04ReadHTTPStatus(t, reader); status != http.StatusOK {
			t.Fatalf("cycle %d status = %d", i, status)
		}
		silent := d04DialTCP(t, addr)
		d04WaitFor(t, time.Second, "cycle connections accepted", func() bool {
			return bounded.ActiveConnections() == 2
		})
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("cycle %d shutdown: %v", i, err)
			}
		case <-time.After(3 * time.Second):
			_ = bounded.Close()
			t.Fatalf("cycle %d shutdown timeout", i)
		}
		if bounded.ActiveConnections() != 0 {
			t.Fatalf("cycle %d left %d active connections", i, bounded.ActiveConnections())
		}
		_ = idle.Close()
		_ = silent.Close()
	}
	// Let transport/HTTP cleanup goroutines exit deterministically.
	runtime.GC()
	d04WaitFor(t, 2*time.Second, "goroutine stabilization", func() bool {
		return runtime.NumGoroutine() <= beforeGoroutines+4
	})
	afterFD := d04OpenFDCount()
	afterGoroutines := runtime.NumGoroutine()
	t.Logf("repeated cycles=%d fds_before=%d fds_after=%d goroutines_before=%d goroutines_after=%d", cycles, beforeFD, afterFD, beforeGoroutines, afterGoroutines)
	if beforeFD >= 0 && afterFD > beforeFD+4 {
		t.Fatalf("file descriptors grew across %d cycles: before=%d after=%d", cycles, beforeFD, afterFD)
	}
	if afterGoroutines > beforeGoroutines+8 {
		t.Fatalf("goroutines grew across %d cycles: before=%d after=%d", cycles, beforeGoroutines, afterGoroutines)
	}
}
