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
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
)

const (
	maxCredentialsFileBytes = 1 << 20
	minTokenLength          = 32
)

var principalIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ErrUnauthenticated is returned for any missing, malformed or unknown
// credential. Callers must not expose credential details.
var ErrUnauthenticated = errors.New("unauthenticated")

// Scope names used by provisioned principals.
const (
	ScopeDesktopRead   = "desktop.read"
	ScopeLeaseManage   = "lease.manage"
	ScopeInputMouse    = "input.mouse"
	ScopeInputKeyboard = "input.keyboard"
)

// Principal is an authenticated client identity.
type Principal struct {
	ID       string
	Desktops []string
	Scopes   []string
}

// Authenticator validates an HTTP request and returns its principal.
type Authenticator interface {
	Authenticate(*http.Request) (Principal, error)
}

// AuthenticatorFunc adapts a function to the Authenticator interface.
type AuthenticatorFunc func(*http.Request) (Principal, error)

// Authenticate calls the underlying function.
func (f AuthenticatorFunc) Authenticate(r *http.Request) (Principal, error) {
	return f(r)
}

type principalContextKey struct{}

// WithPrincipal attaches an authenticated principal to a request context.
func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, clonePrincipal(principal))
}

// PrincipalFromContext returns the authenticated principal, if present.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalContextKey{}).(Principal)
	if !ok {
		return Principal{}, false
	}
	return clonePrincipal(principal), true
}

type credentialsDocument struct {
	Version      int                    `json:"version"`
	Principals   []credentialsPrincipal `json:"principals"`
	Certificates []certificatePrincipal `json:"certificates"`
}

type credentialsPrincipal struct {
	ID          string   `json:"id"`
	TokenSHA256 string   `json:"token_sha256"`
	Desktops    []string `json:"desktops"`
	Scopes      []string `json:"scopes"`
}

type certificatePrincipal struct {
	ID                string   `json:"id"`
	CertificateSHA256 string   `json:"certificate_sha256"`
	Desktops          []string `json:"desktops"`
	Scopes            []string `json:"scopes"`
}

type tokenRecord struct {
	principal Principal
	hash      [sha256.Size]byte
}

// TokenAuthenticator authenticates bearer tokens against provisioned SHA-256
// digests.
type TokenAuthenticator struct {
	records []tokenRecord
}

// LoadTokenAuthenticator reads and validates a restricted credentials file.
func LoadTokenAuthenticator(path string) (*TokenAuthenticator, error) {
	if err := requireCredentialsFile(path); err != nil {
		return nil, err
	}

	data, err := readCredentialsFile(path)
	if err != nil {
		return nil, err
	}

	document, err := decodeCredentials(data)
	if err != nil {
		return nil, err
	}
	if document.Version != 1 {
		return nil, fmt.Errorf("credentials version must be 1")
	}
	if len(document.Principals) == 0 {
		return nil, fmt.Errorf("credentials must contain at least one principal")
	}

	authenticator := &TokenAuthenticator{
		records: make([]tokenRecord, 0, len(document.Principals)),
	}
	seenIDs := make(map[string]bool, len(document.Principals))
	seenHashes := make(map[[sha256.Size]byte]bool, len(document.Principals))

	for _, record := range document.Principals {
		if !principalIDPattern.MatchString(record.ID) {
			return nil, fmt.Errorf("credentials contain an invalid principal id")
		}
		if seenIDs[record.ID] {
			return nil, fmt.Errorf("credentials contain duplicate principal id %q", record.ID)
		}
		seenIDs[record.ID] = true

		if err := nonEmptyList(record.Desktops, "desktop grant"); err != nil {
			return nil, fmt.Errorf("principal %q: %w", record.ID, err)
		}
		if err := nonEmptyList(record.Scopes, "scope grant"); err != nil {
			return nil, fmt.Errorf("principal %q: %w", record.ID, err)
		}
		for _, scope := range record.Scopes {
			if !validScope(scope) {
				return nil, fmt.Errorf("principal %q has unsupported scope %q", record.ID, scope)
			}
		}

		hash, err := decodeHash(record.TokenSHA256, "token_sha256")
		if err != nil {
			return nil, fmt.Errorf("principal %q: %w", record.ID, err)
		}
		if seenHashes[hash] {
			return nil, fmt.Errorf("credentials contain a duplicate token digest")
		}
		seenHashes[hash] = true

		authenticator.records = append(authenticator.records, tokenRecord{
			principal: Principal{
				ID:       record.ID,
				Desktops: append([]string(nil), record.Desktops...),
				Scopes:   append([]string(nil), record.Scopes...),
			},
			hash: hash,
		})
	}

	return authenticator, nil
}

// Authenticate validates a Bearer token and returns the matching principal.
func (a *TokenAuthenticator) Authenticate(r *http.Request) (Principal, error) {
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") || len(fields[1]) < minTokenLength {
		return Principal{}, ErrUnauthenticated
	}

	hash := sha256.Sum256([]byte(fields[1]))
	var matched *Principal
	for i := range a.records {
		if subtle.ConstantTimeCompare(hash[:], a.records[i].hash[:]) == 1 && matched == nil {
			principal := clonePrincipal(a.records[i].principal)
			matched = &principal
		}
	}
	if matched == nil {
		return Principal{}, ErrUnauthenticated
	}
	return *matched, nil
}

// MTLSAuthenticator maps a verified client certificate fingerprint to a
// provisioned principal. It never falls back to bearer authentication.
type MTLSAuthenticator struct {
	principals map[[sha256.Size]byte]Principal
}

// LoadMTLSAuthenticator reads and validates certificate identity mappings.
func LoadMTLSAuthenticator(path string) (*MTLSAuthenticator, error) {
	if err := requireCredentialsFile(path); err != nil {
		return nil, err
	}
	data, err := readCredentialsFile(path)
	if err != nil {
		return nil, err
	}
	document, err := decodeCredentials(data)
	if err != nil {
		return nil, err
	}
	if document.Version != 1 {
		return nil, fmt.Errorf("credentials version must be 1")
	}
	if len(document.Certificates) == 0 {
		return nil, fmt.Errorf("credentials must contain at least one certificate principal")
	}

	authenticator := &MTLSAuthenticator{
		principals: make(map[[sha256.Size]byte]Principal, len(document.Certificates)),
	}
	seenIDs := make(map[string]bool, len(document.Certificates))

	for _, record := range document.Certificates {
		if !principalIDPattern.MatchString(record.ID) {
			return nil, fmt.Errorf("credentials contain an invalid certificate principal id")
		}
		if seenIDs[record.ID] {
			return nil, fmt.Errorf("credentials contain duplicate certificate principal id %q", record.ID)
		}
		seenIDs[record.ID] = true

		if err := nonEmptyList(record.Desktops, "desktop grant"); err != nil {
			return nil, fmt.Errorf("certificate principal %q: %w", record.ID, err)
		}
		if err := nonEmptyList(record.Scopes, "scope grant"); err != nil {
			return nil, fmt.Errorf("certificate principal %q: %w", record.ID, err)
		}
		for _, scope := range record.Scopes {
			if !validScope(scope) {
				return nil, fmt.Errorf("certificate principal %q has unsupported scope %q", record.ID, scope)
			}
		}

		hash, err := decodeHash(record.CertificateSHA256, "certificate_sha256")
		if err != nil {
			return nil, fmt.Errorf("certificate principal %q: %w", record.ID, err)
		}
		if _, exists := authenticator.principals[hash]; exists {
			return nil, fmt.Errorf("credentials contain a duplicate certificate digest")
		}
		authenticator.principals[hash] = Principal{
			ID:       record.ID,
			Desktops: append([]string(nil), record.Desktops...),
			Scopes:   append([]string(nil), record.Scopes...),
		}
	}

	return authenticator, nil
}

// Authenticate maps the first leaf from the verified client chain to a
// principal. Authorization headers are deliberately ignored.
func (a *MTLSAuthenticator) Authenticate(r *http.Request) (Principal, error) {
	if r == nil || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return Principal{}, ErrUnauthenticated
	}
	leaf := r.TLS.VerifiedChains[0][0]
	if leaf == nil || len(leaf.Raw) == 0 {
		return Principal{}, ErrUnauthenticated
	}

	fingerprint := sha256.Sum256(leaf.Raw)
	principal, ok := a.principals[fingerprint]
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	return clonePrincipal(principal), nil
}

func readCredentialsFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open credentials %q: %w", path, err)
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, maxCredentialsFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read credentials %q: %w", path, err)
	}
	if len(data) > maxCredentialsFileBytes {
		return nil, fmt.Errorf("credentials %q exceed %d bytes", path, maxCredentialsFileBytes)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("credentials %q are empty", path)
	}
	return data, nil
}

func decodeCredentials(data []byte) (credentialsDocument, error) {
	var document credentialsDocument
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		return credentialsDocument{}, fmt.Errorf("decode credentials: %w", err)
	}

	var extra json.RawMessage
	err := decoder.Decode(&extra)
	if err == nil {
		return credentialsDocument{}, fmt.Errorf("credentials contain more than one JSON document")
	}
	if !errors.Is(err, io.EOF) {
		return credentialsDocument{}, fmt.Errorf("credentials contain trailing data: %w", err)
	}
	return document, nil
}

func decodeHash(value, field string) ([sha256.Size]byte, error) {
	var hash [sha256.Size]byte
	if len(value) != sha256.Size*2 {
		return hash, fmt.Errorf("%s must be %d hexadecimal characters", field, sha256.Size*2)
	}
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != sha256.Size {
		return hash, fmt.Errorf("%s is not valid hexadecimal", field)
	}
	copy(hash[:], decoded)
	return hash, nil
}

func validScope(scope string) bool {
	switch scope {
	case ScopeDesktopRead, ScopeLeaseManage, ScopeInputMouse, ScopeInputKeyboard:
		return true
	default:
		return false
	}
}

func clonePrincipal(principal Principal) Principal {
	return Principal{
		ID:       principal.ID,
		Desktops: append([]string(nil), principal.Desktops...),
		Scopes:   append([]string(nil), principal.Scopes...),
	}
}
