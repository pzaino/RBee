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
	"fmt"
	"net"
	"sync"
	"sync/atomic"

	"github.com/pzaino/RBee/internal/config"
	"github.com/pzaino/RBee/internal/metrics"
	"github.com/pzaino/RBee/internal/security"
)

// boundedListener reserves one connection slot before accepting from the
// underlying TCP listener. Excess clients remain in the OS accept backlog
// until a slot is released; no goroutine is spawned per waiting client.
type boundedListener struct {
	inner     net.Listener
	slots     chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
	capacity  int
	active    atomic.Int64
	accepted  atomic.Uint64
	rejected  atomic.Uint64
}

// boundedConn releases its listener slot exactly once when closed.
type boundedConn struct {
	net.Conn
	closeOnce sync.Once
	closeErr  error
	release   func()
}

func newBoundedListener(inner net.Listener, maxConnections int) (*boundedListener, error) {
	if inner == nil {
		return nil, fmt.Errorf("bounded listener requires an inner listener")
	}
	if maxConnections < 1 {
		return nil, fmt.Errorf("max connections must be positive")
	}
	return &boundedListener{
		inner:    inner,
		slots:    make(chan struct{}, maxConnections),
		done:     make(chan struct{}),
		capacity: maxConnections,
	}, nil
}

func (l *boundedListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		l.rejected.Add(1)
		return nil, net.ErrClosed
	case l.slots <- struct{}{}:
	}
	select {
	case <-l.done:
		<-l.slots
		l.rejected.Add(1)
		return nil, net.ErrClosed
	default:
	}
	conn, err := l.inner.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	select {
	case <-l.done:
		_ = conn.Close()
		<-l.slots
		l.rejected.Add(1)
		return nil, net.ErrClosed
	default:
	}
	l.active.Add(1)
	l.accepted.Add(1)
	return &boundedConn{
		Conn: conn,
		release: func() {
			l.active.Add(-1)
			<-l.slots
		},
	}, nil
}

func (l *boundedListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.done)
		l.closeErr = l.inner.Close()
	})
	return l.closeErr
}

func (l *boundedListener) Addr() net.Addr {
	return l.inner.Addr()
}

func (l *boundedListener) ActiveConnections() int64 {
	return l.active.Load()
}

func (l *boundedListener) AcceptedConnections() uint64 {
	return l.accepted.Load()
}

func (l *boundedListener) Capacity() int {
	return l.capacity
}

// MetricsSnapshot returns a point-in-time copy of bounded listener counters for
// optional metrics exposition. It reads atomics only and never holds a lock.
func (l *boundedListener) MetricsSnapshot() metrics.TCPStats {
	return metrics.TCPStats{
		Active:   l.active.Load(),
		Capacity: l.capacity,
		Accepted: l.accepted.Load(),
		Rejected: l.rejected.Load(),
	}
}

func (c *boundedConn) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.Conn.Close()
		c.release()
	})
	return c.closeErr
}

// CloseWrite preserves the TCP half-close interface used by net/http's
// response completion path when the wrapped connection supports it.
func (c *boundedConn) CloseWrite() error {
	if closer, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return closer.CloseWrite()
	}
	return fmt.Errorf("close write is unsupported by the wrapped connection")
}

type listenFunc func(network, address string) (net.Listener, error)

// listenBound validates the intended host before opening any socket, opens the
// listener, verifies the actual bound address, and wraps the raw TCP listener
// with the connection bound before TLS is applied.
func listenBound(cfg config.Config, profile security.Profile, tlsEnabled bool, listen listenFunc) (net.Listener, error) {
	if listen == nil {
		listen = net.Listen
	}
	if err := security.ValidateBindTarget(profile, cfg.Server.AllowRemote, cfg.Server.Host, tlsEnabled); err != nil {
		return nil, err
	}
	raw, err := listen("tcp", listenAddress(cfg.Server.Host, cfg.Server.Port))
	if err != nil {
		return nil, err
	}
	if err := security.ValidateBind(profile, cfg.Server.AllowRemote, raw.Addr(), tlsEnabled); err != nil {
		_ = raw.Close()
		return nil, err
	}
	bounded, err := newBoundedListener(raw, cfg.Server.MaxConnections)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return bounded, nil
}

func openListener(cfg config.Config, profile security.Profile, tlsEnabled bool) (net.Listener, error) {
	return listenBound(cfg, profile, tlsEnabled, net.Listen)
}
