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

package ratelimit

import (
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func validConfig() Config {
	return Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          1000,
		PerPrincipalPerSecond: rate.Limit(1_000_000),
		PerPrincipalBurst:     1000,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           1000,
	}
}

func TestNewRejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "zero pre-auth rate", mutate: func(c *Config) { c.PreAuthPerSecond = 0 }},
		{name: "negative pre-auth rate", mutate: func(c *Config) { c.PreAuthPerSecond = -1 }},
		{name: "nan pre-auth rate", mutate: func(c *Config) { c.PreAuthPerSecond = rate.Limit(math.NaN()) }},
		{name: "zero pre-auth burst", mutate: func(c *Config) { c.PreAuthBurst = 0 }},
		{name: "zero per-principal rate", mutate: func(c *Config) { c.PerPrincipalPerSecond = 0 }},
		{name: "zero per-principal burst", mutate: func(c *Config) { c.PerPrincipalBurst = 0 }},
		{name: "zero global rate", mutate: func(c *Config) { c.GlobalPerSecond = 0 }},
		{name: "zero global burst", mutate: func(c *Config) { c.GlobalBurst = 0 }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			tt.mutate(&cfg)
			if _, err := New(cfg); err == nil {
				t.Fatal("New unexpectedly accepted invalid limits")
			}
		})
	}

	if _, err := New(validConfig()); err != nil {
		t.Fatalf("New(validConfig): %v", err)
	}
}

func TestNilSetFailsClosed(t *testing.T) {
	var set *Set
	if set.AllowPreAuth("192.0.2.1") {
		t.Fatal("nil set allowed a pre-auth source")
	}
	if set.AllowPrincipal("engine-1") {
		t.Fatal("nil set allowed a principal")
	}
	if set.AllowGlobal() {
		t.Fatal("nil set allowed the global budget")
	}
	if set.AllowMetrics("engine-1") {
		t.Fatal("nil set allowed a metrics scrape")
	}
}

func TestPreAuthBudgetsArePerSource(t *testing.T) {
	cfg := validConfig()
	cfg.PreAuthPerSecond = rate.Limit(0.000001)
	cfg.PreAuthBurst = 1
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if !set.AllowPreAuth("192.0.2.1") {
		t.Fatal("first request from source was denied")
	}
	if set.AllowPreAuth("192.0.2.1") {
		t.Fatal("second request from the same source exceeded the burst")
	}
	if !set.AllowPreAuth("192.0.2.2") {
		t.Fatal("a different source was denied by another source's bucket")
	}
}

func TestPrincipalBudgetsArePerIdentity(t *testing.T) {
	cfg := validConfig()
	cfg.PerPrincipalPerSecond = rate.Limit(0.000001)
	cfg.PerPrincipalBurst = 1
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if !set.AllowPrincipal("engine-1") {
		t.Fatal("first request from principal was denied")
	}
	if set.AllowPrincipal("engine-1") {
		t.Fatal("second request from the same principal exceeded the burst")
	}
	if !set.AllowPrincipal("engine-2") {
		t.Fatal("a different principal was denied by another principal's bucket")
	}
}

func TestGlobalBudgetIsShared(t *testing.T) {
	cfg := validConfig()
	cfg.GlobalPerSecond = rate.Limit(0.000001)
	cfg.GlobalBurst = 1
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if !set.AllowGlobal() {
		t.Fatal("first global request was denied")
	}
	if set.AllowGlobal() {
		t.Fatal("second global request exceeded the burst")
	}
}

func TestKeyedLimiterFailsClosedWhenFull(t *testing.T) {
	now := time.Unix(1000, 0)
	advance := func() time.Time {
		now = now.Add(time.Second)
		return now
	}
	limiter := newKeyedLimiter(rate.Inf, 1, 0, 2)
	limiter.now = advance

	if !limiter.allow("a") || !limiter.allow("b") {
		t.Fatal("initial keys were denied")
	}
	if limiter.allow("c") {
		t.Fatal("new key was admitted after the table filled")
	}
	if got := len(limiter.entries); got != 2 {
		t.Fatalf("tracked entries = %d, want 2", got)
	}
	for _, key := range []string{"a", "b"} {
		if _, ok := limiter.entries[key]; !ok {
			t.Fatalf("entry %q is missing", key)
		}
	}
}

func TestKeyedLimiterExpiresIdleEntries(t *testing.T) {
	now := time.Unix(1000, 0)
	limiter := newKeyedLimiter(rate.Inf, 1, time.Minute, 2)
	limiter.now = func() time.Time { return now }

	limiter.allow("a")
	limiter.allow("b")
	if got := len(limiter.entries); got != 2 {
		t.Fatalf("tracked entries = %d, want 2", got)
	}

	now = now.Add(2 * time.Minute)
	limiter.allow("c")
	if got := len(limiter.entries); got != 1 {
		t.Fatalf("tracked entries after expiry = %d, want 1", got)
	}
	if _, ok := limiter.entries["c"]; !ok {
		t.Fatal("new entry is missing after expiry")
	}
}

func TestKeyedLimiterBoundsConcurrentAccess(t *testing.T) {
	limiter := newKeyedLimiter(rate.Inf, 1, 0, 64)

	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			limiter.allow("source-" + strconv.Itoa(n))
		}(i)
	}
	wg.Wait()

	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if got := len(limiter.entries); got > 64 {
		t.Fatalf("tracked entries = %d, want at most 64", got)
	}
}

func TestConcurrentPrincipalLimitAllowsOneBurst(t *testing.T) {
	cfg := validConfig()
	cfg.PerPrincipalPerSecond = rate.Limit(0.000001)
	cfg.PerPrincipalBurst = 1
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if set.AllowPrincipal("engine-1") {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := allowed.Load(); got != 1 {
		t.Fatalf("allowed requests = %d, want 1", got)
	}
}

func TestAllowWorkChargesBatchWork(t *testing.T) {
	cfg := validConfig()
	cfg.PerPrincipalPerSecond = rate.Limit(0.000001)
	cfg.PerPrincipalBurst = 2
	cfg.GlobalPerSecond = rate.Limit(0.000001)
	cfg.GlobalBurst = 10
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if allowed, stage := set.AllowWork("engine-1", 2); !allowed || stage != "" {
		t.Fatalf("first batch = %v %q", allowed, stage)
	}
	if allowed, stage := set.AllowWork("engine-1", 1); allowed || stage != "principal" {
		t.Fatalf("second batch = %v %q, want principal denial", allowed, stage)
	}
	if allowed, stage := set.AllowWork("engine-2", 2); !allowed || stage != "" {
		t.Fatalf("independent principal batch = %v %q", allowed, stage)
	}
	if allowed, stage := set.AllowWork("engine-2", 3); allowed || stage != "principal" {
		t.Fatalf("oversized work = %v %q, want principal denial", allowed, stage)
	}
}

func TestAllowWorkRollsBackPrincipalOnGlobalDenial(t *testing.T) {
	cfg := validConfig()
	cfg.PerPrincipalPerSecond = rate.Limit(0.000001)
	cfg.PerPrincipalBurst = 1
	cfg.GlobalPerSecond = rate.Limit(10)
	cfg.GlobalBurst = 1
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if allowed, stage := set.AllowWork("engine-1", 1); !allowed || stage != "" {
		t.Fatalf("first work = %v %q", allowed, stage)
	}
	if allowed, stage := set.AllowWork("engine-2", 1); allowed || stage != "global" {
		t.Fatalf("second work = %v %q, want global denial", allowed, stage)
	}
	time.Sleep(150 * time.Millisecond)
	if allowed, stage := set.AllowWork("engine-2", 1); !allowed || stage != "" {
		t.Fatalf("work after global refill = %v %q; principal budget was not rolled back", allowed, stage)
	}
}

func TestReserveWorkCancelRestoresBudget(t *testing.T) {
	cfg := validConfig()
	cfg.PerPrincipalPerSecond = rate.Limit(0.000001)
	cfg.PerPrincipalBurst = 1
	cfg.GlobalPerSecond = rate.Limit(0.000001)
	cfg.GlobalBurst = 1
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	commit, cancel, allowed, stage := set.ReserveWork("engine-1", 1)
	if !allowed {
		t.Fatalf("first reservation denied: %s", stage)
	}
	commit()
	cancel()
	commit2, _, allowed, stage := set.ReserveWork("engine-1", 1)
	if !allowed {
		t.Fatalf("reservation after cancel denied: %s", stage)
	}
	commit2()
}

func TestControlBudgetIsIndependentOfWork(t *testing.T) {
	cfg := validConfig()
	cfg.PerPrincipalPerSecond = rate.Limit(0.000001)
	cfg.PerPrincipalBurst = 1
	cfg.GlobalPerSecond = rate.Limit(0.000001)
	cfg.GlobalBurst = 1
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if commit, _, allowed, stage := set.ReserveWork("engine-1", 1); !allowed {
		t.Fatalf("work reservation denied: %s", stage)
	} else {
		commit()
	}
	if !set.AllowControl("engine-1") {
		t.Fatal("control budget was blocked by native-work saturation")
	}
}

func TestMetricsBudgetIsSmallIndependentAndBounded(t *testing.T) {
	cfg := validConfig()
	cfg.PerPrincipalPerSecond = rate.Limit(0.000001)
	cfg.PerPrincipalBurst = 1
	cfg.GlobalPerSecond = rate.Limit(0.000001)
	cfg.GlobalBurst = 1
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if commit, _, allowed, stage := set.ReserveWork("engine-1", 1); !allowed {
		t.Fatalf("work reservation denied: %s", stage)
	} else {
		commit()
	}
	if !set.AllowControl("engine-1") {
		t.Fatal("control budget was blocked by native-work saturation")
	}
	if !set.AllowMetrics("engine-1") {
		t.Fatal("metrics budget was blocked by native-work saturation")
	}
	if !set.AllowMetrics("engine-1") {
		t.Fatal("second metrics scrape within the small burst was denied")
	}
	if set.AllowMetrics("engine-1") {
		t.Fatal("third metrics scrape exceeded the per-principal burst")
	}
	if !set.AllowMetrics("engine-2") {
		t.Fatal("metrics per-principal burst was not independent")
	}
	if !set.AllowMetrics("engine-3") || !set.AllowMetrics("engine-4") {
		t.Fatal("metrics global burst denied an allowed scrape")
	}
	if set.AllowMetrics("engine-5") {
		t.Fatal("metrics global budget did not bound distinct principals")
	}
}

func TestPreAuthGlobalCapBoundsSourceChurn(t *testing.T) {
	cfg := validConfig()
	cfg.PreAuthPerSecond = rate.Inf
	cfg.PreAuthBurst = 100000
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	denied := false
	for i := 0; i < preAuthGlobalBurst*2; i++ {
		if !set.AllowPreAuth("198.51.100." + strconv.Itoa(i)) {
			denied = true
			break
		}
	}
	if !denied {
		t.Fatal("pre-auth global cap did not bound source churn")
	}
}

func TestControlBudgetFiniteBurstRefillAndWorkIndependence(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cfg := validConfig()
	cfg.PerPrincipalPerSecond = rate.Limit(0.000001)
	cfg.PerPrincipalBurst = 1
	cfg.GlobalPerSecond = rate.Limit(0.000001)
	cfg.GlobalBurst = 1
	cfg.Now = func() time.Time { return now }
	set, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Saturate native work completely; control capacity must remain independent.
	if allowed, stage := set.AllowWork("engine-1", 1); !allowed || stage != "" {
		t.Fatalf("first work reservation = %v %q", allowed, stage)
	}
	if allowed, stage := set.AllowWork("engine-1", 1); allowed || stage != "principal" {
		t.Fatalf("second work reservation = %v %q, want principal denial", allowed, stage)
	}

	// The documented finite control burst is five requests per principal.
	for i := 0; i < controlPrincipalBurst; i++ {
		if !set.AllowControl("engine-1") {
			t.Fatalf("control request %d within the finite burst was denied", i+1)
		}
	}
	if set.AllowControl("engine-1") {
		t.Fatal("control request beyond the finite burst was admitted")
	}
	if !set.AllowControl("engine-2") {
		t.Fatal("another principal was denied by engine-1 control saturation")
	}

	// Refill at controlPerPrincipal (5/s): 200ms restores exactly one token,
	// and a second immediate request remains denied until the next interval.
	now = now.Add(200 * time.Millisecond)
	if !set.AllowControl("engine-1") {
		t.Fatal("control budget did not refill after one rate interval")
	}
	if set.AllowControl("engine-1") {
		t.Fatal("control budget admitted more than one refilled token")
	}
	now = now.Add(200 * time.Millisecond)
	if !set.AllowControl("engine-1") {
		t.Fatal("control budget did not refill on the next interval")
	}

	// Global control capacity is finite (50/s burst 50 across principals).
	globalCfg := validConfig()
	globalCfg.Now = func() time.Time { return now }
	globalSet, err := New(globalCfg)
	if err != nil {
		t.Fatalf("New global: %v", err)
	}
	for principal := 0; principal < 10; principal++ {
		id := "principal-" + strconv.Itoa(principal)
		for i := 0; i < controlPrincipalBurst; i++ {
			if !globalSet.AllowControl(id) {
				t.Fatalf("global control request %s/%d within the finite burst was denied", id, i+1)
			}
		}
	}
	if globalSet.AllowControl("principal-10") {
		t.Fatal("control request beyond the global finite burst was admitted")
	}
	now = now.Add(25 * time.Millisecond)
	if !globalSet.AllowControl("principal-10") {
		t.Fatal("global control budget did not refill after the rate interval")
	}
	if globalSet.AllowControl("principal-10") {
		t.Fatal("global control budget admitted more than one refilled token")
	}
}
