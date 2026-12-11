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

package api

import "testing"

func TestValidateRequestID(t *testing.T) {
	for _, id := range []string{
		"a",
		"request-123",
		"engine.alpha:42",
		"0123456789abcdef0123456789abcdef",
	} {
		if err := ValidateRequestID(id); err != nil {
			t.Fatalf("ValidateRequestID(%q) = %v", id, err)
		}
	}
	for _, id := range []string{
		"",
		"bad request",
		"request/id",
		"request\nid",
		".",
		"..",
		"-leading",
		".leading",
		string(make([]byte, 129)),
	} {
		if err := ValidateRequestID(id); err == nil {
			t.Fatalf("ValidateRequestID(%q) succeeded", id)
		}
	}
}

func TestRequestFingerprintBindsKindAndCommands(t *testing.T) {
	commands := []Command{{Action: ActionMoveMouse, X: 1, Y: 2}}
	base := RequestFingerprint(RequestKindSingle, commands)
	if again := RequestFingerprint(RequestKindSingle, commands); again != base {
		t.Fatal("fingerprint is not deterministic")
	}
	if otherKind := RequestFingerprint(RequestKindBatch, commands); otherKind == base {
		t.Fatal("single and batch fingerprints match")
	}
	changed := []Command{{Action: ActionMoveMouse, X: 1, Y: 3}}
	if otherCommand := RequestFingerprint(RequestKindSingle, changed); otherCommand == base {
		t.Fatal("different commands produced the same fingerprint")
	}
	withValue := []Command{{Action: ActionMoveMouse, X: 1, Y: 2, Value: "x"}}
	if valueFingerprint := RequestFingerprint(RequestKindSingle, withValue); valueFingerprint == base {
		t.Fatal("ignored command field produced the same fingerprint")
	}
}
