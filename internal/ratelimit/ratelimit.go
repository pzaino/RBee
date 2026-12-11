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

// Package ratelimit bounds command admission with a source-keyed
// pre-authentication limiter, independent per-principal budgets and a global
// server cap. Keyed state is bounded so source or identity churn cannot grow
// memory without limit.
package ratelimit

import (
	"fmt"
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	maxTrackedKeys = 4096
	keyIdleTimeout = 10 * time.Minute
)

// Config describes the three admission stages. Every rate and burst must be
// positive.
type Config struct {
	PreAuthPerSecond      rate.Limit
	PreAuthBurst          int
	PerPrincipalPerSecond rate.Limit
	PerPrincipalBurst     int
	GlobalPerSecond       rate.Limit
	GlobalBurst           int
}

// Set implements the three admission stages. It is safe for concurrent use.
type Set struct {
	preAuth    *keyedLimiter
	principals *keyedLimiter
	global     *rate.Limiter
}

// New validates the configuration and builds the admission stages.
func New(cfg Config) (*Set, error) {
	if !validLimit(cfg.PreAuthPerSecond) || cfg.PreAuthBurst < 1 {
		return nil, fmt.Errorf("pre-auth rate and burst must be positive")
	}
	if !validLimit(cfg.PerPrincipalPerSecond) || cfg.PerPrincipalBurst < 1 {
		return nil, fmt.Errorf("per-principal rate and burst must be positive")
	}
	if !validLimit(cfg.GlobalPerSecond) || cfg.GlobalBurst < 1 {
		return nil, fmt.Errorf("global rate and burst must be positive")
	}

	return &Set{
		preAuth:    newKeyedLimiter(cfg.PreAuthPerSecond, cfg.PreAuthBurst, keyIdleTimeout, maxTrackedKeys),
		principals: newKeyedLimiter(cfg.PerPrincipalPerSecond, cfg.PerPrincipalBurst, keyIdleTimeout, maxTrackedKeys),
		global:     rate.NewLimiter(cfg.GlobalPerSecond, cfg.GlobalBurst),
	}, nil
}

// AllowPreAuth reports whether a source may proceed before authentication.
func (s *Set) AllowPreAuth(source string) bool {
	if s == nil || s.preAuth == nil {
		return false
	}
	return s.preAuth.allow(source)
}

// AllowPrincipal reports whether an authenticated principal may proceed.
func (s *Set) AllowPrincipal(principalID string) bool {
	if s == nil || s.principals == nil {
		return false
	}
	return s.principals.allow(principalID)
}

// AllowGlobal reports whether the server-wide command budget has capacity.
func (s *Set) AllowGlobal() bool {
	if s == nil || s.global == nil {
		return false
	}
	return s.global.Allow()
}

// AllowWork admits one authenticated request weighted by the number of command
// steps it will execute. It reserves the principal and global budgets together:
// if the global budget denies the work, the principal reservation is cancelled
// so a global shortage cannot consume a principal's budget.
func (s *Set) AllowWork(principalID string, work int) (bool, string) {
	if s == nil || s.principals == nil || s.global == nil {
		return false, "principal"
	}
	if work < 1 {
		work = 1
	}
	now := time.Now()
	principalReservation := s.principals.reserveN(principalID, work, now)
	if !principalReservation.OK() || principalReservation.Delay() > 0 {
		if principalReservation.OK() {
			principalReservation.CancelAt(now)
		}
		return false, "principal"
	}
	globalReservation := s.global.ReserveN(now, work)
	if !globalReservation.OK() || globalReservation.Delay() > 0 {
		principalReservation.CancelAt(now)
		if globalReservation.OK() {
			globalReservation.CancelAt(now)
		}
		return false, "global"
	}
	return true, ""
}

func validLimit(limit rate.Limit) bool {
	return limit > 0 && !math.IsNaN(float64(limit))
}

type keyedEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

type keyedLimiter struct {
	mu      sync.Mutex
	limit   rate.Limit
	burst   int
	ttl     time.Duration
	maxKeys int
	now     func() time.Time
	entries map[string]*keyedEntry
}

func newKeyedLimiter(limit rate.Limit, burst int, ttl time.Duration, maxKeys int) *keyedLimiter {
	return &keyedLimiter{
		limit:   limit,
		burst:   burst,
		ttl:     ttl,
		maxKeys: maxKeys,
		now:     time.Now,
		entries: make(map[string]*keyedEntry),
	}
}

func (k *keyedLimiter) allow(key string) bool {
	return k.entry(key).Allow()
}

func (k *keyedLimiter) reserveN(key string, n int, now time.Time) *rate.Reservation {
	return k.entry(key).ReserveN(now, n)
}

func (k *keyedLimiter) entry(key string) *rate.Limiter {
	k.mu.Lock()
	defer k.mu.Unlock()

	now := k.now()
	entry, ok := k.entries[key]
	if !ok {
		if len(k.entries) >= k.maxKeys {
			k.removeExpiredLocked(now)
			if len(k.entries) >= k.maxKeys {
				k.removeOldestLocked()
			}
		}
		entry = &keyedEntry{limiter: rate.NewLimiter(k.limit, k.burst)}
		k.entries[key] = entry
	}
	entry.lastSeen = now
	return entry.limiter
}

// removeExpiredLocked drops entries idle for at least the configured TTL. A
// zero TTL disables expiry.
func (k *keyedLimiter) removeExpiredLocked(now time.Time) {
	if k.ttl <= 0 {
		return
	}
	for key, entry := range k.entries {
		if now.Sub(entry.lastSeen) >= k.ttl {
			delete(k.entries, key)
		}
	}
}

// removeOldestLocked evicts the least recently seen entry when the key table
// is full of active entries. This bounds memory at the cost of forgetting the
// oldest bucket under heavy key churn.
func (k *keyedLimiter) removeOldestLocked() {
	var (
		oldestKey string
		oldest    time.Time
		found     bool
	)
	for key, entry := range k.entries {
		if !found || entry.lastSeen.Before(oldest) {
			oldestKey = key
			oldest = entry.lastSeen
			found = true
		}
	}
	if found {
		delete(k.entries, oldestKey)
	}
}
