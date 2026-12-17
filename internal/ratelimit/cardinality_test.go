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
	"strconv"
	"testing"

	"golang.org/x/time/rate"
)

func TestD06ReconciliationThousandsUniquePrincipalsStayBounded(t *testing.T) {
	set, err := New(Config{
		PreAuthPerSecond:      rate.Limit(1_000_000),
		PreAuthBurst:          100_000,
		PerPrincipalPerSecond: rate.Limit(1_000_000),
		PerPrincipalBurst:     100_000,
		GlobalPerSecond:       rate.Limit(1_000_000),
		GlobalBurst:           100_000,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	allowed := 0
	for i := 0; i < maxTrackedKeys+128; i++ {
		if set.AllowPrincipal("synthetic-principal-" + strconv.Itoa(i)) {
			allowed++
		}
	}
	if allowed != maxTrackedKeys {
		t.Fatalf("allowed principal keys = %d, want bounded %d", allowed, maxTrackedKeys)
	}
	if !set.AllowPrincipal("synthetic-principal-0") {
		t.Fatal("existing bounded principal entry was lost under new-key pressure")
	}
	for i := maxTrackedKeys + 128; i < maxTrackedKeys+1000; i++ {
		if set.AllowPrincipal("synthetic-principal-" + strconv.Itoa(i)) {
			t.Fatalf("new principal beyond map cap was admitted at %d", i)
		}
	}
	set.principals.mu.Lock()
	tracked := len(set.principals.entries)
	set.principals.mu.Unlock()
	if tracked > maxTrackedKeys {
		t.Fatalf("tracked principal entries = %d, exceeds %d", tracked, maxTrackedKeys)
	}
}
