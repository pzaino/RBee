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

// Package client implements a typed HTTP client for the RBee v2 command,
// batch, lease and geometry APIs. It validates requests locally, decodes stable
// API errors and provides bearer-token and TLS/mTLS transport support. The v1
// helpers remain available for deployments that opt into the legacy routes.
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pzaino/RBee/pkg/api"
)

const (
	commandPath      = "/v1/rb"
	batchPath        = "/v1/rb/batch"
	v2CommandPath    = "/v2/commands"
	v2BatchPath      = "/v2/commands/batch"
	sessionsPath     = "/v2/sessions"
	geometryPath     = "/v2/geometry"
	focusPath        = "/v2/focus"
	capabilitiesPath = "/v2/capabilities"
	requestsPath     = "/v2/requests/"
	maxResponseBytes = 1 << 20
	defaultTimeout   = 20 * time.Second
	userAgent        = "rbee-client"
)

var (
	// ErrProtocol is returned when a response does not match the documented API
	// contract. Transport and API errors are reported separately.
	ErrProtocol = errors.New("unexpected rbee response")
	// ErrLeaseRequired reports a command attempted without a lease identifier.
	ErrLeaseRequired = errors.New("lease id required")
)

// Config configures a Client.
type Config struct {
	// BaseURL is the RBee origin, optionally including a path prefix.
	BaseURL string
	// BearerToken is sent as Authorization: Bearer. It is refused over
	// plaintext non-loopback HTTP.
	BearerToken string
	// LeaseID is sent as X-RBee-Lease-ID for command and batch requests.
	LeaseID string
	// HTTPClient, when set, is used as-is and owns transport and TLS policy.
	// It is a trusted infrastructure boundary and can bypass the internal
	// transport's proxy, redirect and TLS configuration assurances. It cannot
	// be combined with TLSConfig or Timeout.
	HTTPClient *http.Client
	// TLSConfig is cloned into a dedicated transport. It can carry a custom
	// CA pool and client certificate for mTLS.
	TLSConfig *tls.Config
	// Timeout bounds requests made with the internal HTTP client. Zero uses
	// 20 seconds.
	Timeout time.Duration
}

// Client is a typed RBee API client. It is safe for concurrent use.
type Client struct {
	baseURL         string
	httpClient      *http.Client
	bearerToken     string
	leaseID         string
	leaseInstanceID string
	leaseDesktopID  string
	leaseGeneration uint64
}

// APIError is a structured error returned by RBee. StatusCode is the HTTP
// status; Code is the stable error code from the response body when present.
type APIError struct {
	StatusCode int
	Code       api.ErrorCode
	Message    string
	RetryAfter time.Duration
	Outcome    *api.ExecutionOutcome
}

// Error implements error.
func (e *APIError) Error() string {
	if e == nil {
		return "rbee api: <nil>"
	}
	switch {
	case e.Code != "" && e.Message != "":
		return fmt.Sprintf("rbee api: status %d %s: %s", e.StatusCode, e.Code, e.Message)
	case e.Code != "":
		return fmt.Sprintf("rbee api: status %d %s", e.StatusCode, e.Code)
	case e.Message != "":
		return fmt.Sprintf("rbee api: status %d: %s", e.StatusCode, e.Message)
	default:
		return fmt.Sprintf("rbee api: status %d", e.StatusCode)
	}
}

// New validates the configuration and builds a client.
func New(cfg Config) (*Client, error) {
	baseURL, parsed, err := parseBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}

	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return nil, fmt.Errorf("plaintext HTTP is allowed only on a loopback address")
	}

	token := strings.TrimSpace(cfg.BearerToken)
	if token != "" {
		if strings.IndexFunc(token, func(r rune) bool { return r < 0x20 || r == 0x7f || r == ' ' }) >= 0 {
			return nil, fmt.Errorf("bearer token contains invalid characters")
		}
	}

	leaseID := strings.TrimSpace(cfg.LeaseID)
	if err := validateLeaseID(leaseID); err != nil {
		return nil, err
	}
	if cfg.TLSConfig != nil && cfg.TLSConfig.InsecureSkipVerify {
		return nil, fmt.Errorf("tls config must not disable certificate verification")
	}
	if cfg.HTTPClient != nil && cfg.TLSConfig != nil {
		return nil, fmt.Errorf("http client and tls config cannot be combined")
	}
	if cfg.HTTPClient != nil && cfg.Timeout != 0 {
		return nil, fmt.Errorf("timeout applies only to the internal HTTP client")
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("timeout must not be negative")
	}

	var httpClient *http.Client
	switch {
	case cfg.HTTPClient != nil:
		clientCopy := *cfg.HTTPClient
		clientCopy.CheckRedirect = noRedirect
		httpClient = &clientCopy
	case cfg.TLSConfig != nil:
		tlsConfig := cfg.TLSConfig.Clone()
		if tlsConfig.MinVersion < tls.VersionTLS12 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
		transport := cloneDefaultTransport()
		transport.Proxy = nil
		transport.TLSClientConfig = tlsConfig
		httpClient = &http.Client{
			Transport:     transport,
			Timeout:       requestTimeout(cfg.Timeout),
			CheckRedirect: noRedirect,
		}
	default:
		transport := cloneDefaultTransport()
		transport.Proxy = nil
		httpClient = &http.Client{
			Transport:     transport,
			Timeout:       requestTimeout(cfg.Timeout),
			CheckRedirect: noRedirect,
		}
	}

	return &Client{
		baseURL:     baseURL,
		httpClient:  httpClient,
		bearerToken: token,
		leaseID:     leaseID,
	}, nil
}

// Execute sends one command and returns the success result. Commands are
// validated locally before any request is made.
func (c *Client) Execute(ctx context.Context, command api.Command) (api.Result, error) {
	return c.ExecuteWithRequestID(ctx, command, "")
}

// ExecuteWithRequestID sends one command with an idempotency key. Retrying the
// same identifier with the same command returns the recorded outcome rather
// than executing a second native command.
func (c *Client) ExecuteWithRequestID(ctx context.Context, command api.Command, requestID string) (api.Result, error) {
	if err := command.Validate(); err != nil {
		return api.Result{}, err
	}

	var result api.Result
	if err := c.postWithRequestID(ctx, commandPath, command, &result, requestID); err != nil {
		return api.Result{}, err
	}
	if result.Status != api.StatusOK {
		return api.Result{}, fmt.Errorf("%w: unexpected command status %q", ErrProtocol, result.Status)
	}
	return result, nil
}

// ExecuteV2 sends one command through the primary v2 route. The client must
// already carry a lease, usually installed with WithLease.
func (c *Client) ExecuteV2(ctx context.Context, command api.Command) (api.Result, error) {
	return c.ExecuteV2WithRequestID(ctx, command, "")
}

// ExecuteV2WithRequestID sends one v2 command with an idempotency key.
func (c *Client) ExecuteV2WithRequestID(ctx context.Context, command api.Command, requestID string) (api.Result, error) {
	if err := command.ValidateV2(); err != nil {
		return api.Result{}, err
	}
	if err := c.requireLease(); err != nil {
		return api.Result{}, err
	}

	var result api.Result
	if err := c.postWithRequestID(ctx, v2CommandPath, command, &result, requestID); err != nil {
		return api.Result{}, c.validateExecutionError(err, 1, requestID)
	}
	if result.Status != api.StatusOK {
		return api.Result{}, fmt.Errorf("%w: unexpected command status %q", ErrProtocol, result.Status)
	}
	if result.Outcome == nil {
		return api.Result{}, fmt.Errorf("%w: v2 response has no typed outcome", ErrProtocol)
	}
	if err := validateOutcomeFields(*result.Outcome); err != nil {
		return api.Result{}, err
	}
	if err := c.validateOutcomeIdentity(*result.Outcome, 1, requestID); err != nil {
		return api.Result{}, err
	}
	if result.Outcome.Status != api.OutcomeStatusCompleted {
		return api.Result{}, fmt.Errorf("%w: successful HTTP response carries %q outcome", ErrProtocol, result.Outcome.Status)
	}
	return result, nil
}

// ExecuteBatchV2 sends an ordered batch through the primary v2 route.
func (c *Client) ExecuteBatchV2(ctx context.Context, commands []api.Command) (api.BatchResult, error) {
	return c.ExecuteBatchV2WithRequestID(ctx, commands, "")
}

// ExecuteBatchV2WithRequestID sends an ordered v2 batch with an idempotency
// key.
func (c *Client) ExecuteBatchV2WithRequestID(ctx context.Context, commands []api.Command, requestID string) (api.BatchResult, error) {
	request := api.BatchRequest{Commands: commands}
	if err := request.ValidateV2(); err != nil {
		return api.BatchResult{}, err
	}
	if err := c.requireLease(); err != nil {
		return api.BatchResult{}, err
	}

	var result api.BatchResult
	if err := c.postWithRequestID(ctx, v2BatchPath, request, &result, requestID); err != nil {
		return api.BatchResult{}, c.validateExecutionError(err, len(commands), requestID)
	}
	if err := validateBatchResult(result, len(commands)); err != nil {
		return api.BatchResult{}, err
	}
	if result.Outcome == nil {
		return api.BatchResult{}, fmt.Errorf("%w: v2 batch response has no typed outcome", ErrProtocol)
	}
	if err := validateOutcomeFields(*result.Outcome); err != nil {
		return api.BatchResult{}, err
	}
	if err := c.validateOutcomeIdentity(*result.Outcome, len(commands), requestID); err != nil {
		return api.BatchResult{}, err
	}
	if err := validateBatchOutcomeConsistency(result); err != nil {
		return api.BatchResult{}, err
	}
	return result, nil
}

// AcquireLease requests exclusive desktop ownership using the client's
// authenticated identity.
func (c *Client) AcquireLease(ctx context.Context) (api.LeaseDescriptor, error) {
	var lease api.LeaseDescriptor
	if err := c.request(ctx, http.MethodPost, sessionsPath, struct{}{}, &lease, ""); err != nil {
		return api.LeaseDescriptor{}, err
	}
	if err := validateLeaseDescriptor(lease, "", "leased"); err != nil {
		return api.LeaseDescriptor{}, err
	}
	return lease, nil
}

// RenewLease extends the named lease.
func (c *Client) RenewLease(ctx context.Context, leaseID string) (api.LeaseDescriptor, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return api.LeaseDescriptor{}, ErrLeaseRequired
	}
	if err := validateLeaseID(leaseID); err != nil {
		return api.LeaseDescriptor{}, err
	}
	var lease api.LeaseDescriptor
	path := sessionsPath + "/" + url.PathEscape(leaseID) + "/lease"
	if err := c.request(ctx, http.MethodPut, path, struct{}{}, &lease, ""); err != nil {
		return api.LeaseDescriptor{}, err
	}
	if err := c.validateBoundLeaseDescriptor(lease, leaseID, "leased"); err != nil {
		return api.LeaseDescriptor{}, err
	}
	return lease, nil
}

// ReleaseLease releases the named lease after server-side cleanup.
func (c *Client) ReleaseLease(ctx context.Context, leaseID string) (api.LeaseDescriptor, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return api.LeaseDescriptor{}, ErrLeaseRequired
	}
	if err := validateLeaseID(leaseID); err != nil {
		return api.LeaseDescriptor{}, err
	}
	var lease api.LeaseDescriptor
	path := sessionsPath + "/" + url.PathEscape(leaseID)
	if err := c.request(ctx, http.MethodDelete, path, struct{}{}, &lease, ""); err != nil {
		return api.LeaseDescriptor{}, err
	}
	if err := c.validateBoundLeaseDescriptor(lease, leaseID, "released"); err != nil {
		return api.LeaseDescriptor{}, err
	}
	return lease, nil
}

// LeaseStatus reads an active or recently released lease.
func (c *Client) LeaseStatus(ctx context.Context, leaseID string) (api.LeaseDescriptor, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return api.LeaseDescriptor{}, ErrLeaseRequired
	}
	if err := validateLeaseID(leaseID); err != nil {
		return api.LeaseDescriptor{}, err
	}
	var lease api.LeaseDescriptor
	path := sessionsPath + "/" + url.PathEscape(leaseID)
	if err := c.request(ctx, http.MethodGet, path, nil, &lease, ""); err != nil {
		return api.LeaseDescriptor{}, err
	}
	if err := c.validateBoundLeaseDescriptor(lease, leaseID, ""); err != nil {
		return api.LeaseDescriptor{}, err
	}
	return lease, nil
}

// Geometry reads the live desktop geometry.
func (c *Client) Geometry(ctx context.Context) (api.DesktopGeometry, error) {
	var geometry api.DesktopGeometry
	if err := c.request(ctx, http.MethodGet, geometryPath, nil, &geometry, ""); err != nil {
		return api.DesktopGeometry{}, err
	}
	if err := c.validateGeometry(geometry); err != nil {
		return api.DesktopGeometry{}, err
	}
	return geometry, nil
}

// Focus reads one live native focus observation. It does not require a lease.
func (c *Client) Focus(ctx context.Context) (api.FocusObservation, error) {
	var observation api.FocusObservation
	if err := c.request(ctx, http.MethodGet, focusPath, nil, &observation, ""); err != nil {
		return api.FocusObservation{}, err
	}
	if err := c.validateFocusObservation(observation); err != nil {
		return api.FocusObservation{}, err
	}
	return observation, nil
}

// Capabilities reads the server's advertised API versions and features.
func (c *Client) Capabilities(ctx context.Context) (api.Capabilities, error) {
	var capabilities api.Capabilities
	if err := c.request(ctx, http.MethodGet, capabilitiesPath, nil, &capabilities, ""); err != nil {
		return api.Capabilities{}, err
	}
	if err := c.validateCapabilities(capabilities); err != nil {
		return api.Capabilities{}, err
	}
	return capabilities, nil
}

// WithLease returns a copy of the client bound to leaseID. The original client
// is unchanged, so callers can share a base client across sessions safely.
func (c *Client) WithLease(leaseID string) (*Client, error) {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return nil, ErrLeaseRequired
	}
	if err := validateLeaseID(leaseID); err != nil {
		return nil, err
	}
	copy := *c
	if copy.leaseID != leaseID {
		// Rebinding to a different lease invalidates any descriptor identity.
		copy.leaseInstanceID = ""
		copy.leaseDesktopID = ""
		copy.leaseGeneration = 0
	}
	copy.leaseID = leaseID
	return &copy, nil
}

// WithLeaseBinding returns a copy bound to the full lease descriptor. The
// lease, instance, desktop and generation are recorded so typed outcomes,
// geometry and capabilities can be checked for a restart or cross-desktop
// mismatch. WithLease remains available for callers that only hold the lease
// identifier.
func (c *Client) WithLeaseBinding(lease api.LeaseDescriptor) (*Client, error) {
	if err := validateLeaseDescriptor(lease, lease.LeaseID, "leased"); err != nil {
		return nil, err
	}
	copy := *c
	copy.leaseID = lease.LeaseID
	copy.leaseInstanceID = lease.InstanceID
	copy.leaseDesktopID = lease.DesktopID
	copy.leaseGeneration = lease.Generation
	return &copy, nil
}

// LeaseID returns the lease currently attached to the client.
func (c *Client) LeaseID() string {
	return c.leaseID
}

// ExecuteBatch sends an ordered batch. Whole-batch rejections return an
// *APIError; accepted batches return their per-command outcomes even when the
// overall status is failed. The result is validated against the documented
// batch contract before it is returned.
func (c *Client) ExecuteBatch(ctx context.Context, commands []api.Command) (api.BatchResult, error) {
	return c.ExecuteBatchWithRequestID(ctx, commands, "")
}

// ExecuteBatchWithRequestID sends an ordered batch with an idempotency key.
// Retrying the same identifier with the same batch returns the recorded batch
// result, including a failed result, without executing again.
func (c *Client) ExecuteBatchWithRequestID(ctx context.Context, commands []api.Command, requestID string) (api.BatchResult, error) {
	request := api.BatchRequest{Commands: commands}
	if err := request.Validate(); err != nil {
		return api.BatchResult{}, err
	}

	var result api.BatchResult
	if err := c.postWithRequestID(ctx, batchPath, request, &result, requestID); err != nil {
		return api.BatchResult{}, err
	}
	if err := validateBatchResult(result, len(commands)); err != nil {
		return api.BatchResult{}, err
	}
	return result, nil
}

// Outcome returns the authoritative recorded outcome for a request identifier.
// An accepted request that is still executing is reported with status
// api.StatusInProgress and a zero outcome progress.
func (c *Client) Outcome(ctx context.Context, requestID string) (api.RequestOutcome, error) {
	requestID = strings.TrimSpace(requestID)
	if err := api.ValidateRequestID(requestID); err != nil {
		return api.RequestOutcome{}, err
	}

	var outcome api.RequestOutcome
	status, err := c.requestStatus(ctx, http.MethodGet, requestsPath+url.PathEscape(requestID), nil, &outcome, "")
	if err != nil {
		return api.RequestOutcome{}, err
	}
	if err := validateRequestOutcome(outcome, requestID, status); err != nil {
		return api.RequestOutcome{}, err
	}
	// Outcome lookup is principal-wide: the authenticated principal may
	// reconcile a record from any lease it owned. The server enforces
	// ownership, while command and batch responses remain lease-bound.
	return outcome, nil
}

// CloseIdleConnections closes idle connections held by the client transport.
func (c *Client) CloseIdleConnections() {
	c.httpClient.CloseIdleConnections()
}

func (c *Client) postWithRequestID(ctx context.Context, path string, payload, result any, requestID string) error {
	requestID = strings.TrimSpace(requestID)
	if requestID != "" {
		if err := api.ValidateRequestID(requestID); err != nil {
			return err
		}
	}
	return c.request(ctx, http.MethodPost, path, payload, result, requestID)
}

func (c *Client) request(ctx context.Context, method, path string, payload, result any, requestID string) error {
	_, err := c.requestStatus(ctx, method, path, payload, result, requestID)
	return err
}

func (c *Client) requestStatus(ctx context.Context, method, path string, payload, result any, requestID string) (int, error) {
	if ctx == nil {
		return 0, fmt.Errorf("rbee request: nil context")
	}

	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, fmt.Errorf("encode rbee request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return 0, fmt.Errorf("build rbee request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
	if c.leaseID != "" {
		req.Header.Set(api.LeaseHeader, c.leaseID)
	}
	if requestID != "" {
		req.Header.Set(api.RequestIDHeader, requestID)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("rbee request failed: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return 0, fmt.Errorf("read rbee response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return 0, fmt.Errorf("%w: response exceeds %d bytes", ErrProtocol, maxResponseBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, newAPIError(resp, data)
	}
	if err := json.Unmarshal(data, result); err != nil {
		return resp.StatusCode, fmt.Errorf("%w: decode response: %v", ErrProtocol, err)
	}
	return resp.StatusCode, nil
}

func validateLeaseID(leaseID string) error {
	if leaseID == "" {
		return nil
	}
	if len(leaseID) > 128 {
		return fmt.Errorf("lease id is too long")
	}
	for _, r := range leaseID {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return fmt.Errorf("lease id contains invalid characters")
		}
	}
	return nil
}

func validateLeaseDescriptor(lease api.LeaseDescriptor, expectedID string, expectedState api.OutcomeStatus) error {
	if lease.LeaseID == "" || lease.DesktopID == "" || lease.InstanceID == "" ||
		lease.Generation == 0 || lease.State == "" || lease.ExpiresAt == "" {
		return fmt.Errorf("%w: invalid lease response", ErrProtocol)
	}
	if expectedID != "" && lease.LeaseID != expectedID {
		return fmt.Errorf("%w: lease id %q, want %q", ErrProtocol, lease.LeaseID, expectedID)
	}
	state := api.OutcomeStatus(lease.State)
	switch state {
	case api.OutcomeStatusCompleted, api.OutcomeStatusCancelled,
		api.OutcomeStatusUnavailable, api.OutcomeStatusInProgress:
		return fmt.Errorf("%w: invalid lease state %q", ErrProtocol, lease.State)
	case "leased":
		if expectedState != "" && expectedState != "leased" {
			return fmt.Errorf("%w: lease state %q, want %q", ErrProtocol, lease.State, expectedState)
		}
	case "releasing":
		if expectedState != "" && expectedState != "releasing" {
			return fmt.Errorf("%w: lease state %q, want %q", ErrProtocol, lease.State, expectedState)
		}
	case "released":
		if expectedState != "" && expectedState != "released" {
			return fmt.Errorf("%w: lease state %q, want %q", ErrProtocol, lease.State, expectedState)
		}
	case "failed":
		if expectedState != "" && expectedState != "failed" {
			return fmt.Errorf("%w: lease state %q, want %q", ErrProtocol, lease.State, expectedState)
		}
	default:
		return fmt.Errorf("%w: invalid lease state %q", ErrProtocol, lease.State)
	}
	if _, err := time.Parse(time.RFC3339, lease.ExpiresAt); err != nil {
		return fmt.Errorf("%w: invalid lease expiry", ErrProtocol)
	}
	return nil
}

// validateBoundLeaseDescriptor validates the standard descriptor and, when the
// client is bound with a full identity and the returned lease is the currently
// bound lease ID, verifies the instance, desktop and generation. Explicitly
// different lease IDs and unbound clients keep the documented behavior.
func (c *Client) validateBoundLeaseDescriptor(lease api.LeaseDescriptor, expectedID string, expectedState api.OutcomeStatus) error {
	if err := validateLeaseDescriptor(lease, expectedID, expectedState); err != nil {
		return err
	}
	if c.leaseInstanceID != "" && lease.LeaseID == c.leaseID {
		if lease.InstanceID != c.leaseInstanceID {
			return fmt.Errorf("%w: lease instance id %q, want %q", ErrProtocol, lease.InstanceID, c.leaseInstanceID)
		}
		if c.leaseDesktopID != "" && lease.DesktopID != c.leaseDesktopID {
			return fmt.Errorf("%w: lease desktop id %q, want %q", ErrProtocol, lease.DesktopID, c.leaseDesktopID)
		}
		if lease.Generation != c.leaseGeneration {
			return fmt.Errorf("%w: lease generation %d, want %d", ErrProtocol, lease.Generation, c.leaseGeneration)
		}
	}
	return nil
}

func (c *Client) validateFocusObservation(observation api.FocusObservation) error {
	if observation.DesktopID == "" || observation.InstanceID == "" || observation.GeometryGeneration == 0 {
		return fmt.Errorf("%w: focus observation has no instance identity", ErrProtocol)
	}
	if err := validateRootBounds(observation.DisplayBounds); err != nil {
		return err
	}
	switch observation.FocusState {
	case api.FocusStateKnown:
		if observation.FocusToken == nil || observation.FocusedWindowBounds == nil {
			return fmt.Errorf("%w: known focus observation is missing token or bounds", ErrProtocol)
		}
		if err := api.ValidateFocusToken(*observation.FocusToken); err != nil {
			return fmt.Errorf("%w: invalid focus token", ErrProtocol)
		}
		if !validFocusedWindowBounds(*observation.FocusedWindowBounds) {
			return fmt.Errorf("%w: invalid focused window bounds", ErrProtocol)
		}
	case api.FocusStateNone, api.FocusStateUnknown:
		if observation.FocusToken != nil || observation.FocusedWindowBounds != nil {
			return fmt.Errorf("%w: %s focus observation must omit token and bounds", ErrProtocol, observation.FocusState)
		}
	default:
		return fmt.Errorf("%w: invalid focus state %q", ErrProtocol, observation.FocusState)
	}
	if c.leaseInstanceID != "" && observation.InstanceID != c.leaseInstanceID {
		return fmt.Errorf("%w: focus instance id %q, want %q", ErrProtocol, observation.InstanceID, c.leaseInstanceID)
	}
	if c.leaseDesktopID != "" && observation.DesktopID != c.leaseDesktopID {
		return fmt.Errorf("%w: focus desktop id %q, want %q", ErrProtocol, observation.DesktopID, c.leaseDesktopID)
	}
	return nil
}

func validateRootBounds(bounds api.Rect) error {
	if bounds.Width <= 0 || bounds.Height <= 0 {
		return fmt.Errorf("%w: invalid display bounds %dx%d", ErrProtocol, bounds.Width, bounds.Height)
	}
	if bounds.X < 0 || bounds.Y < 0 {
		return fmt.Errorf("%w: invalid display origin %d,%d", ErrProtocol, bounds.X, bounds.Y)
	}
	maxInt := int(^uint(0) >> 1)
	if bounds.X > maxInt-bounds.Width || bounds.Y > maxInt-bounds.Height {
		return fmt.Errorf("%w: display bounds overflow", ErrProtocol)
	}
	return nil
}

func validFocusedWindowBounds(bounds api.Rect) bool {
	if bounds.Width <= 0 || bounds.Height <= 0 {
		return false
	}
	maxInt := int(^uint(0) >> 1)
	minInt := -maxInt - 1
	if bounds.X > maxInt-bounds.Width || bounds.Y > maxInt-bounds.Height {
		return false
	}
	if bounds.X < minInt || bounds.Y < minInt {
		return false
	}
	return true
}

func validateRequestOutcome(outcome api.RequestOutcome, requestID string, status int) error {
	if outcome.RequestID != requestID {
		return fmt.Errorf("%w: outcome request id %q", ErrProtocol, outcome.RequestID)
	}
	if outcome.InstanceID == "" || outcome.LeaseID == "" || outcome.LeaseGeneration == 0 {
		return fmt.Errorf("%w: outcome has no lease identity", ErrProtocol)
	}
	switch outcome.Status {
	case string(api.OutcomeStatusInProgress):
		if status != http.StatusAccepted {
			return fmt.Errorf("%w: in-progress outcome returned HTTP %d", ErrProtocol, status)
		}
		if outcome.Effect != "" || outcome.Completed != 0 || outcome.Total != 0 || outcome.FailedIndex != -1 {
			return fmt.Errorf("%w: inconsistent in-progress outcome", ErrProtocol)
		}
	case string(api.OutcomeStatusCompleted), string(api.OutcomeStatusFailed),
		string(api.OutcomeStatusTimeout), string(api.OutcomeStatusCancelled),
		string(api.OutcomeStatusUnavailable):
		if status != http.StatusOK {
			return fmt.Errorf("%w: terminal outcome returned HTTP %d", ErrProtocol, status)
		}
		if err := validateOutcomeFields(api.ExecutionOutcome{
			Status:    api.OutcomeStatus(outcome.Status),
			Effect:    api.OutcomeEffect(outcome.Effect),
			Completed: outcome.Completed, Total: outcome.Total, FailedIndex: outcome.FailedIndex,
			RequestID: outcome.RequestID, InstanceID: outcome.InstanceID,
			LeaseID: outcome.LeaseID, LeaseGeneration: outcome.LeaseGeneration,
			ErrorCode: outcome.ErrorCode,
		}); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unknown outcome status %q", ErrProtocol, outcome.Status)
	}
	return nil
}

func validateOutcomeFields(outcome api.ExecutionOutcome) error {
	switch outcome.Status {
	case api.OutcomeStatusCompleted, api.OutcomeStatusFailed, api.OutcomeStatusTimeout,
		api.OutcomeStatusCancelled, api.OutcomeStatusUnavailable:
	default:
		return fmt.Errorf("%w: invalid outcome status %q", ErrProtocol, outcome.Status)
	}
	switch outcome.Effect {
	case api.OutcomeEffectNotStarted, api.OutcomeEffectDispatched,
		api.OutcomeEffectPartial, api.OutcomeEffectUnknown:
	default:
		return fmt.Errorf("%w: invalid outcome effect %q", ErrProtocol, outcome.Effect)
	}
	if outcome.Total < 0 || outcome.Completed < 0 || outcome.Completed > outcome.Total {
		return fmt.Errorf("%w: invalid outcome counts %d/%d", ErrProtocol, outcome.Completed, outcome.Total)
	}
	if outcome.FailedIndex < -1 || outcome.FailedIndex >= outcome.Total {
		return fmt.Errorf("%w: invalid failed index %d", ErrProtocol, outcome.FailedIndex)
	}
	if outcome.InstanceID == "" || outcome.LeaseID == "" || outcome.LeaseGeneration == 0 {
		return fmt.Errorf("%w: outcome has no lease identity", ErrProtocol)
	}
	if outcome.Status == api.OutcomeStatusCompleted {
		if outcome.Effect != api.OutcomeEffectDispatched {
			return fmt.Errorf("%w: completed outcome has effect %q", ErrProtocol, outcome.Effect)
		}
		if outcome.Total <= 0 || outcome.Completed != outcome.Total {
			return fmt.Errorf("%w: completed outcome counts %d/%d", ErrProtocol, outcome.Completed, outcome.Total)
		}
		if outcome.FailedIndex != -1 {
			return fmt.Errorf("%w: completed outcome has failed index %d", ErrProtocol, outcome.FailedIndex)
		}
		if outcome.ErrorCode != "" {
			return fmt.Errorf("%w: completed outcome carries error code %q", ErrProtocol, outcome.ErrorCode)
		}
	} else {
		if outcome.Effect == api.OutcomeEffectDispatched {
			return fmt.Errorf("%w: failed outcome has effect %q", ErrProtocol, outcome.Effect)
		}
		if outcome.ErrorCode == "" {
			return fmt.Errorf("%w: failed outcome has no stable error code", ErrProtocol)
		}
	}
	if outcome.Effect == api.OutcomeEffectNotStarted && outcome.Completed != 0 {
		return fmt.Errorf("%w: not-started outcome has completed count %d", ErrProtocol, outcome.Completed)
	}
	if outcome.FailedIndex != -1 && outcome.FailedIndex != outcome.Completed {
		return fmt.Errorf("%w: failed index %d does not match completed %d", ErrProtocol, outcome.FailedIndex, outcome.Completed)
	}
	if outcome.RequestID != "" {
		if err := api.ValidateRequestID(outcome.RequestID); err != nil {
			return fmt.Errorf("%w: %v", ErrProtocol, err)
		}
	}
	return nil
}

// validateOutcomeIdentity binds a typed outcome to the client's bound lease
// identity, the submitted command count and the request identifier that was
// sent. Instance and generation checks apply only to a descriptor-bound client.
func (c *Client) validateOutcomeIdentity(outcome api.ExecutionOutcome, total int, requestID string) error {
	if outcome.LeaseID != c.leaseID {
		return fmt.Errorf("%w: outcome lease id %q, want %q", ErrProtocol, outcome.LeaseID, c.leaseID)
	}
	if c.leaseInstanceID != "" && outcome.InstanceID != c.leaseInstanceID {
		return fmt.Errorf("%w: outcome instance id %q, want %q", ErrProtocol, outcome.InstanceID, c.leaseInstanceID)
	}
	if c.leaseGeneration != 0 && outcome.LeaseGeneration != c.leaseGeneration {
		return fmt.Errorf("%w: outcome lease generation %d, want %d", ErrProtocol, outcome.LeaseGeneration, c.leaseGeneration)
	}
	if outcome.Total != total {
		return fmt.Errorf("%w: outcome total %d, want %d", ErrProtocol, outcome.Total, total)
	}
	if requestID == "" {
		if outcome.RequestID != "" {
			return fmt.Errorf("%w: unexpected outcome request id %q", ErrProtocol, outcome.RequestID)
		}
	} else if outcome.RequestID != requestID {
		return fmt.Errorf("%w: outcome request id %q, want %q", ErrProtocol, outcome.RequestID, requestID)
	}
	return nil
}

// validateGeometry checks the live geometry identity and bounds. A
// descriptor-bound client also verifies the instance and desktop.
func (c *Client) validateGeometry(geometry api.DesktopGeometry) error {
	if geometry.DesktopID == "" || geometry.InstanceID == "" || geometry.GeometryGeneration == 0 {
		return fmt.Errorf("%w: geometry has no instance identity", ErrProtocol)
	}
	if geometry.DisplayBounds.Width <= 0 || geometry.DisplayBounds.Height <= 0 {
		return fmt.Errorf("%w: geometry bounds %dx%d", ErrProtocol, geometry.DisplayBounds.Width, geometry.DisplayBounds.Height)
	}
	if geometry.DisplayBounds.X < 0 || geometry.DisplayBounds.Y < 0 {
		return fmt.Errorf("%w: geometry origin %d,%d", ErrProtocol, geometry.DisplayBounds.X, geometry.DisplayBounds.Y)
	}
	maxInt := int(^uint(0) >> 1)
	if geometry.DisplayBounds.X > maxInt-geometry.DisplayBounds.Width ||
		geometry.DisplayBounds.Y > maxInt-geometry.DisplayBounds.Height {
		return fmt.Errorf("%w: geometry bounds overflow", ErrProtocol)
	}
	if c.leaseInstanceID != "" && geometry.InstanceID != c.leaseInstanceID {
		return fmt.Errorf("%w: geometry instance id %q, want %q", ErrProtocol, geometry.InstanceID, c.leaseInstanceID)
	}
	if c.leaseDesktopID != "" && geometry.DesktopID != c.leaseDesktopID {
		return fmt.Errorf("%w: geometry desktop id %q, want %q", ErrProtocol, geometry.DesktopID, c.leaseDesktopID)
	}
	return nil
}

// validateCapabilities checks the advertised identity and API versions. A
// descriptor-bound client also verifies the instance and desktop.
func (c *Client) validateCapabilities(capabilities api.Capabilities) error {
	if capabilities.DesktopID == "" || capabilities.InstanceID == "" || len(capabilities.APIVersions) == 0 {
		return fmt.Errorf("%w: capabilities have no instance identity", ErrProtocol)
	}
	v2 := false
	for _, version := range capabilities.APIVersions {
		if version == "v2" {
			v2 = true
			break
		}
	}
	if !v2 {
		return fmt.Errorf("%w: capabilities do not advertise v2", ErrProtocol)
	}
	scrollAction := false
	for _, action := range capabilities.Actions {
		if action == "scroll" {
			scrollAction = true
			break
		}
	}
	scrollMetadata := capabilities.ScrollUnit != "" || capabilities.MaxScrollMagnitude != 0
	if scrollAction || scrollMetadata {
		if !scrollAction || capabilities.ScrollUnit != api.ScrollUnitWheelDetent ||
			capabilities.MaxScrollMagnitude < 1 || capabilities.MaxScrollMagnitude > api.MaxScrollMagnitudeHardLimit {
			return fmt.Errorf("%w: inconsistent scroll capabilities", ErrProtocol)
		}
	}
	if capabilities.FocusGuard && !capabilities.FocusObservation {
		return fmt.Errorf("%w: focus guard capability requires focus observation", ErrProtocol)
	}
	if c.leaseInstanceID != "" && capabilities.InstanceID != c.leaseInstanceID {
		return fmt.Errorf("%w: capabilities instance id %q, want %q", ErrProtocol, capabilities.InstanceID, c.leaseInstanceID)
	}
	if c.leaseDesktopID != "" && capabilities.DesktopID != c.leaseDesktopID {
		return fmt.Errorf("%w: capabilities desktop id %q, want %q", ErrProtocol, capabilities.DesktopID, c.leaseDesktopID)
	}
	return nil
}

// validateExecutionError validates a typed outcome carried by a non-2xx error
// envelope before callers inspect the APIError.
func (c *Client) validateExecutionError(err error, total int, requestID string) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Outcome == nil {
		return err
	}
	if identityErr := c.validateOutcomeIdentity(*apiErr.Outcome, total, requestID); identityErr != nil {
		return identityErr
	}
	return err
}

// validateBatchOutcomeConsistency cross-checks the per-command batch results
// against the typed execution outcome.
func validateBatchOutcomeConsistency(result api.BatchResult) error {
	outcome := result.Outcome
	if outcome == nil {
		return fmt.Errorf("%w: batch response has no typed outcome", ErrProtocol)
	}
	failedIndex := -1
	for i, item := range result.Results {
		if item.Status == api.StatusFailed {
			failedIndex = i
		}
	}
	switch result.Status {
	case api.StatusOK:
		if outcome.Status != api.OutcomeStatusCompleted {
			return fmt.Errorf("%w: ok batch carries %q outcome", ErrProtocol, outcome.Status)
		}
		if outcome.Completed != outcome.Total || outcome.FailedIndex != -1 {
			return fmt.Errorf("%w: ok batch outcome counts %d/%d index %d", ErrProtocol, outcome.Completed, outcome.Total, outcome.FailedIndex)
		}
	case api.StatusFailed:
		if outcome.Status != api.OutcomeStatusFailed {
			return fmt.Errorf("%w: failed batch carries %q outcome", ErrProtocol, outcome.Status)
		}
		if failedIndex < 0 {
			return fmt.Errorf("%w: failed batch has no failed result", ErrProtocol)
		}
		if outcome.FailedIndex != failedIndex || outcome.Completed != failedIndex {
			return fmt.Errorf("%w: batch outcome index %d completed %d, want failed index %d", ErrProtocol, outcome.FailedIndex, outcome.Completed, failedIndex)
		}
		if item := result.Results[failedIndex]; item.Error == nil || item.Error.Code != outcome.ErrorCode {
			return fmt.Errorf("%w: failed batch result code does not match outcome %q", ErrProtocol, outcome.ErrorCode)
		}
	}
	return nil
}

func (c *Client) requireLease() error {
	if strings.TrimSpace(c.leaseID) == "" {
		return ErrLeaseRequired
	}
	return nil
}

// validateOutcomeHTTPStatus checks that a typed error outcome is paired with
// the documented HTTP status.
func validateOutcomeHTTPStatus(status int, outcome api.ExecutionOutcome) error {
	if outcome.Status == api.OutcomeStatusCompleted {
		return fmt.Errorf("%w: error envelope carries a completed outcome", ErrProtocol)
	}
	expected := http.StatusInternalServerError
	switch outcome.Status {
	case api.OutcomeStatusTimeout:
		expected = http.StatusGatewayTimeout
	case api.OutcomeStatusCancelled, api.OutcomeStatusUnavailable:
		expected = http.StatusServiceUnavailable
	case api.OutcomeStatusFailed:
		switch outcome.ErrorCode {
		case api.ErrorStaleGeometry, api.ErrorStaleFocus, api.ErrorLeaseExpired:
			expected = http.StatusConflict
		case api.ErrorInvalidRequest:
			expected = http.StatusBadRequest
		case api.ErrorUnavailable:
			expected = http.StatusServiceUnavailable
		case api.ErrorExecutionTimeout:
			expected = http.StatusGatewayTimeout
		}
	}
	if status != expected {
		return fmt.Errorf("%w: outcome %q/%q returned HTTP %d, want %d", ErrProtocol, outcome.Status, outcome.ErrorCode, status, expected)
	}
	return nil
}

func newAPIError(resp *http.Response, data []byte) error {
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))

	var envelope api.ErrorResponse
	if err := json.Unmarshal(data, &envelope); err == nil && envelope.Error.Code != "" {
		if envelope.Outcome != nil {
			if err := validateOutcomeFields(*envelope.Outcome); err != nil {
				return fmt.Errorf("%w: invalid error outcome: %v", ErrProtocol, err)
			}
			if envelope.Outcome.ErrorCode != "" && envelope.Outcome.ErrorCode != envelope.Error.Code {
				return fmt.Errorf("%w: error code %q does not match outcome %q", ErrProtocol, envelope.Error.Code, envelope.Outcome.ErrorCode)
			}
			if err := validateOutcomeHTTPStatus(resp.StatusCode, *envelope.Outcome); err != nil {
				return err
			}
		}
		return &APIError{
			StatusCode: resp.StatusCode,
			Code:       envelope.Error.Code,
			Message:    envelope.Error.Message,
			RetryAfter: retryAfter,
			Outcome:    envelope.Outcome,
		}
	}
	return &APIError{
		StatusCode: resp.StatusCode,
		Message:    http.StatusText(resp.StatusCode),
		RetryAfter: retryAfter,
	}
}

func validateBatchResult(result api.BatchResult, want int) error {
	if result.Status != api.StatusOK && result.Status != api.StatusFailed {
		return fmt.Errorf("%w: unexpected batch status %q", ErrProtocol, result.Status)
	}
	if len(result.Results) != want {
		return fmt.Errorf("%w: batch returned %d results for %d commands", ErrProtocol, len(result.Results), want)
	}

	failedSeen := false
	for i, item := range result.Results {
		if item.Index != i {
			return fmt.Errorf("%w: batch result %d has index %d", ErrProtocol, i, item.Index)
		}
		switch item.Status {
		case api.StatusOK:
			if failedSeen {
				return fmt.Errorf("%w: successful result %d follows a failure", ErrProtocol, i)
			}
			if item.Error != nil {
				return fmt.Errorf("%w: successful result %d carries an error", ErrProtocol, i)
			}
		case api.StatusFailed:
			if failedSeen {
				return fmt.Errorf("%w: batch reports more than one failed command", ErrProtocol)
			}
			failedSeen = true
			if item.Error == nil || item.Error.Code == "" {
				return fmt.Errorf("%w: failed result %d has no error code", ErrProtocol, i)
			}
		case api.StatusSkipped:
			if !failedSeen {
				return fmt.Errorf("%w: skipped result %d precedes a failure", ErrProtocol, i)
			}
			if item.Error != nil {
				return fmt.Errorf("%w: skipped result %d carries an error", ErrProtocol, i)
			}
		default:
			return fmt.Errorf("%w: batch result %d has status %q", ErrProtocol, i, item.Status)
		}
	}
	if result.Status == api.StatusOK && failedSeen {
		return fmt.Errorf("%w: batch status is ok but a command failed", ErrProtocol)
	}
	if result.Status == api.StatusFailed && !failedSeen {
		return fmt.Errorf("%w: batch status is failed but no command failed", ErrProtocol)
	}
	return nil
}

// NewTLSConfig builds a TLS 1.2-or-newer client configuration. caFile is
// optional; when set it replaces the system root pool. certFile and keyFile
// must be provided together and enable client-certificate authentication.
func NewTLSConfig(caFile, certFile, keyFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}

	if caFile != "" {
		pemData, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("CA file contains no certificates")
		}
		cfg.RootCAs = pool
	}

	switch {
	case certFile != "" && keyFile != "":
		certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("load client key pair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{certificate}
	case certFile != "" || keyFile != "":
		return nil, fmt.Errorf("client certificate and key must be provided together")
	}
	return cfg, nil
}

func parseBaseURL(raw string) (string, *url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil, fmt.Errorf("base URL is required")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", nil, fmt.Errorf("parse base URL: %w", err)
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", nil, fmt.Errorf("base URL scheme must be http or https")
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "", nil, fmt.Errorf("base URL must include a host")
	}
	if parsed.User != nil {
		return "", nil, fmt.Errorf("base URL must not include credentials")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return "", nil, fmt.Errorf("base URL must not include a query, fragment or opaque part")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return strings.TrimRight(parsed.String(), "/"), parsed, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if zone := strings.IndexByte(host, '%'); zone >= 0 {
		host = host[:zone]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func requestTimeout(timeout time.Duration) time.Duration {
	if timeout == 0 {
		return defaultTimeout
	}
	return timeout
}

func cloneDefaultTransport() *http.Transport {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		return transport.Clone()
	}
	return &http.Transport{}
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

const maxRetryAfter = 24 * time.Hour

func parseRetryAfter(value string) time.Duration {
	trimmed := strings.TrimSpace(value)
	seconds, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(trimmed, "-") {
			return maxRetryAfter
		}
		return 0
	}
	if seconds < 0 {
		return 0
	}
	if seconds > int64(maxRetryAfter/time.Second) {
		return maxRetryAfter
	}
	return time.Duration(seconds) * time.Second
}
