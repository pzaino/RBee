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

package security

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMetricsReadScopeIsProvisionableForTokensAndCertificates(t *testing.T) {
	fingerprint := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	content := fmt.Sprintf(`{
		"version": 1,
		"principals": [
			{
				"id": "metrics-token",
				"token_sha256": %q,
				"desktops": ["vdi-1"],
				"scopes": ["metrics.read"]
			}
		],
		"certificates": [
			{
				"id": "metrics-cert",
				"certificate_sha256": %q,
				"desktops": ["vdi-1"],
				"scopes": ["metrics.read"]
			}
		]
	}`, hashToken(testToken), fingerprint)
	path := writeFile(t, content, 0o600)

	tokenAuthenticator, err := LoadTokenAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadTokenAuthenticator: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	principal, err := tokenAuthenticator.Authenticate(req)
	if err != nil {
		t.Fatalf("Authenticate token: %v", err)
	}
	if len(principal.Scopes) != 1 || principal.Scopes[0] != ScopeMetricsRead {
		t.Fatalf("token scopes = %#v, want [%s]", principal.Scopes, ScopeMetricsRead)
	}

	certAuthenticator, err := LoadMTLSAuthenticator(path)
	if err != nil {
		t.Fatalf("LoadMTLSAuthenticator: %v", err)
	}
	decoded, err := decodeHash(fingerprint, "certificate_sha256")
	if err != nil {
		t.Fatalf("decodeHash: %v", err)
	}
	mapped, ok := certAuthenticator.principals[decoded]
	if !ok {
		t.Fatal("certificate mapping with metrics.read scope was not loaded")
	}
	if len(mapped.Scopes) != 1 || mapped.Scopes[0] != ScopeMetricsRead {
		t.Fatalf("certificate scopes = %#v, want [%s]", mapped.Scopes, ScopeMetricsRead)
	}
}
