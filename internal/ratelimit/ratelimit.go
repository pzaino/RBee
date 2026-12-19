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

	controlPerPrincipal    = 5
	controlPrincipalBurst  = 5
	controlGlobalPerSecond = 50
	controlGlobalBurst     = 50

	metricsPerPrincipal    = 2
	metricsPrincipalBurst  = 2
	metricsGlobalPerSecond = 5
	metricsGlobalBurst     = 5

	preAuthGlobalPerSecond = 1000
	preAuthGlobalBurst     = 1000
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
	// Now optionally supplies the limiter clock for deterministic tests.
	// Nil preserves the production time.Now clock.
	Now func() time.Time
}

// Set implements the three admission stages. It is safe for concurrent use.
type Set struct {
	preAuth           *keyedLimiter
	preAuthGlobal     *rate.Limiter
	principals        *keyedLimiter
	global            *rate.Limiter
	controlPrincipals *keyedLimiter
	controlGlobal     *rate.Limiter
	metricsPrincipals *keyedLimiter
	metricsGlobal     *rate.Limiter
	now               func() time.Time
}

// WorkReservation is a committed or cancellable admission reservation.
type WorkReservation struct {
	principal *rate.Reservation
	global    *rate.Reservation
	now       time.Time
	once      sync.Once
}

// Commit keeps the reserved work budget.
func (r *WorkReservation) Commit() {}

// Cancel returns an unexecuted reservation to both budgets.
func (r *WorkReservation) Cancel() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if r.principal != nil {
			r.principal.CancelAt(r.now)
		}
		if r.global != nil {
			r.global.CancelAt(r.now)
		}
	})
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

	now := time.Now
	if cfg.Now != nil {
		now = cfg.Now
	}
	set := &Set{
		preAuth:           newKeyedLimiter(cfg.PreAuthPerSecond, cfg.PreAuthBurst, keyIdleTimeout, maxTrackedKeys),
		preAuthGlobal:     rate.NewLimiter(preAuthGlobalPerSecond, preAuthGlobalBurst),
		principals:        newKeyedLimiter(cfg.PerPrincipalPerSecond, cfg.PerPrincipalBurst, keyIdleTimeout, maxTrackedKeys),
		global:            rate.NewLimiter(cfg.GlobalPerSecond, cfg.GlobalBurst),
		controlPrincipals: newKeyedLimiter(controlPerPrincipal, controlPrincipalBurst, keyIdleTimeout, maxTrackedKeys),
		controlGlobal:     rate.NewLimiter(controlGlobalPerSecond, controlGlobalBurst),
		metricsPrincipals: newKeyedLimiter(metricsPerPrincipal, metricsPrincipalBurst, keyIdleTimeout, maxTrackedKeys),
		metricsGlobal:     rate.NewLimiter(metricsGlobalPerSecond, metricsGlobalBurst),
		now:               now,
	}
	for _, limiter := range []*keyedLimiter{set.preAuth, set.principals, set.controlPrincipals, set.metricsPrincipals} {
		limiter.now = now
	}
	return set, nil
} // AllowPreAuth reports whether a source may proceed before authentication.
func (s *Set) AllowPreAuth(source string) bool {
	if s == nil || s.preAuth == nil || s.preAuthGlobal == nil {
		return false
	}
	now := s.now()
	sourceReservation := s.preAuth.reserveN(source, 1, now)
	if sourceReservation == nil || !sourceReservation.OK() || sourceReservation.DelayFrom(now) > 0 {
		if sourceReservation != nil && sourceReservation.OK() {
			sourceReservation.CancelAt(now)
		}
		return false
	}
	globalReservation := s.preAuthGlobal.ReserveN(now, 1)
	if !globalReservation.OK() || globalReservation.DelayFrom(now) > 0 {
		sourceReservation.CancelAt(now)
		if globalReservation.OK() {
			globalReservation.CancelAt(now)
		}
		return false
	}
	return true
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
	return s.global.AllowN(s.now(), 1)
}

// ReserveWork admits one authenticated request weighted by the number of
// command steps it will execute. The caller must Cancel when the work was not
// accepted and Commit when it was. Principal and global reservations are
// rolled back together.
func (s *Set) ReserveWork(principalID string, work int) (func(), func(), bool, string) {
	if s == nil || s.principals == nil || s.global == nil {
		return nil, nil, false, "principal"
	}
	if work < 1 {
		work = 1
	}
	now := s.now()
	principalReservation := s.principals.reserveN(principalID, work, now)
	if principalReservation == nil || !principalReservation.OK() || principalReservation.DelayFrom(now) > 0 {
		if principalReservation != nil && principalReservation.OK() {
			principalReservation.CancelAt(now)
		}
		return nil, nil, false, "principal"
	}
	globalReservation := s.global.ReserveN(now, work)
	if !globalReservation.OK() || globalReservation.DelayFrom(now) > 0 {
		principalReservation.CancelAt(now)
		if globalReservation.OK() {
			globalReservation.CancelAt(now)
		}
		return nil, nil, false, "global"
	}
	reservation := &WorkReservation{principal: principalReservation, global: globalReservation, now: now}
	return reservation.Commit, reservation.Cancel, true, ""
}

// AllowWork is the non-cancellable form used by tests and simple callers.
func (s *Set) AllowWork(principalID string, work int) (bool, string) {
	commit, _, allowed, stage := s.ReserveWork(principalID, work)
	if !allowed {
		return false, stage
	}
	commit()
	return true, ""
}

// AllowControl admits a bounded control operation such as lease release,
// renewal, status or outcome reconciliation. Control capacity is independent of
// native work so saturation cannot starve recovery or reconciliation.
func (s *Set) AllowControl(principalID string) bool {
	if s == nil || s.controlPrincipals == nil || s.controlGlobal == nil {
		return false
	}
	now := s.now()
	principalReservation := s.controlPrincipals.reserveN(principalID, 1, now)
	if principalReservation == nil || !principalReservation.OK() || principalReservation.DelayFrom(now) > 0 {
		if principalReservation != nil && principalReservation.OK() {
			principalReservation.CancelAt(now)
		}
		return false
	}
	globalReservation := s.controlGlobal.ReserveN(now, 1)
	if !globalReservation.OK() || globalReservation.DelayFrom(now) > 0 {
		principalReservation.CancelAt(now)
		if globalReservation.OK() {
			globalReservation.CancelAt(now)
		}
		return false
	}
	return true
}

// AllowMetrics admits a bounded metrics scrape. Its small per-principal and
// global budgets are independent of native work so a scrape never consumes
// command budget and remains available while commands are saturated.
func (s *Set) AllowMetrics(principalID string) bool {
	if s == nil || s.metricsPrincipals == nil || s.metricsGlobal == nil {
		return false
	}
	now := s.now()
	principalReservation := s.metricsPrincipals.reserveN(principalID, 1, now)
	if principalReservation == nil || !principalReservation.OK() || principalReservation.DelayFrom(now) > 0 {
		if principalReservation != nil && principalReservation.OK() {
			principalReservation.CancelAt(now)
		}
		return false
	}
	globalReservation := s.metricsGlobal.ReserveN(now, 1)
	if !globalReservation.OK() || globalReservation.DelayFrom(now) > 0 {
		principalReservation.CancelAt(now)
		if globalReservation != nil && globalReservation.OK() {
			globalReservation.CancelAt(now)
		}
		return false
	}
	return true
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
	limiter, ok := k.entry(key)
	if !ok {
		return false
	}
	return limiter.AllowN(k.now(), 1)
}

func (k *keyedLimiter) reserveN(key string, n int, now time.Time) *rate.Reservation {
	limiter, ok := k.entry(key)
	if !ok {
		return nil
	}
	return limiter.ReserveN(now, n)
}

func (k *keyedLimiter) entry(key string) (*rate.Limiter, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()

	now := k.now()
	entry, ok := k.entries[key]
	if !ok {
		if len(k.entries) >= k.maxKeys {
			k.removeExpiredLocked(now)
			if len(k.entries) >= k.maxKeys {
				return nil, false
			}
		}
		entry = &keyedEntry{limiter: rate.NewLimiter(k.limit, k.burst)}
		k.entries[key] = entry
	}
	entry.lastSeen = now
	return entry.limiter, true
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
