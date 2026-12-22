// Copyright 2026 Google LLC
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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBrokerRegistrationAndJoin(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Create a broker registration
	req := CreateBrokerRegistrationRequest{
		Name: "test-host",
		Labels: map[string]string{
			"env": "test",
		},
	}

	resp, err := svc.CreateBrokerRegistration(ctx, req, "admin-user-id")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration failed: %v", err)
	}

	if resp.BrokerID == "" {
		t.Error("BrokerID should not be empty")
	}
	if resp.JoinToken == "" {
		t.Error("JoinToken should not be empty")
	}
	if !strings.HasPrefix(resp.JoinToken, JoinTokenPrefix) {
		t.Errorf("JoinToken should have prefix %s, got: %s", JoinTokenPrefix, resp.JoinToken)
	}
	if resp.ExpiresAt.IsZero() {
		t.Error("ExpiresAt should be set")
	}
	if resp.ExpiresAt.Before(time.Now()) {
		t.Error("ExpiresAt should be in the future")
	}

	// Complete the join
	joinReq := BrokerJoinRequest{
		BrokerID:  resp.BrokerID,
		JoinToken: resp.JoinToken,
		Hostname:  "test-hostname",
		Version:   "1.0.0",
	}

	joinResp, err := svc.CompleteBrokerJoin(ctx, joinReq, "http://localhost:9810")
	if err != nil {
		t.Fatalf("CompleteBrokerJoin failed: %v", err)
	}

	if joinResp.BrokerID != resp.BrokerID {
		t.Errorf("BrokerID mismatch: got %s, want %s", joinResp.BrokerID, resp.BrokerID)
	}
	if joinResp.SecretKey == "" {
		t.Error("SecretKey should not be empty")
	}
	if joinResp.HubEndpoint != "http://localhost:9810" {
		t.Errorf("HubEndpoint mismatch: got %s, want http://localhost:9810", joinResp.HubEndpoint)
	}

	// Verify the secret key is valid base64
	secretBytes, err := base64.StdEncoding.DecodeString(joinResp.SecretKey)
	if err != nil {
		t.Errorf("SecretKey should be valid base64: %v", err)
	}
	if len(secretBytes) != 32 {
		t.Errorf("SecretKey should be 32 bytes, got %d", len(secretBytes))
	}
}

// TestCompleteBrokerJoin_PersistsCapabilities is a regression test for the
// pre-existing gap where BrokerJoinRequest.Capabilities was accepted on the
// wire but never read: a broker reporting "reprovision" at join time must
// have that reach store.RuntimeBroker.Capabilities, since the hub's
// `scion reincarnate` broker-capability gate (design §5) reads it from there.
func TestCompleteBrokerJoin_PersistsCapabilities(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	req := CreateBrokerRegistrationRequest{Name: "cap-test-host"}
	resp, err := svc.CreateBrokerRegistration(ctx, req, "admin-user-id")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration failed: %v", err)
	}

	joinReq := BrokerJoinRequest{
		BrokerID:     resp.BrokerID,
		JoinToken:    resp.JoinToken,
		Hostname:     "cap-test-host",
		Version:      "1.0.0",
		Capabilities: []string{"sync", "attach", "reprovision", "some-future-capability"},
	}
	if _, err := svc.CompleteBrokerJoin(ctx, joinReq, "http://localhost:9810"); err != nil {
		t.Fatalf("CompleteBrokerJoin failed: %v", err)
	}

	broker, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	if broker.Capabilities == nil {
		t.Fatal("expected broker.Capabilities to be set")
	}
	if !broker.Capabilities.Sync || !broker.Capabilities.Attach || !broker.Capabilities.Reprovision {
		t.Errorf("expected sync/attach/reprovision all true, got %+v", broker.Capabilities)
	}
	if broker.Capabilities.WebPTY {
		t.Errorf("expected webPty false (not in the reported list), got true")
	}
}

// TestCompleteBrokerJoin_PersistsAsyncLaunchCapability covers the new
// "asynclaunch" capability string (design t1-async-create-v11.md §3.2, §7
// P1b-1): capabilitiesFromStrings parses it into
// store.BrokerCapabilities.AsyncLaunch, exactly like the existing
// "reprovision" case. Nothing else about CompleteBrokerJoin changes: the
// capability is stored and nothing reads it yet (dispatchLaunching's use of
// it is P1b-3), so this also demonstrates that advertising the bit has no
// behavior effect on its own.
func TestCompleteBrokerJoin_PersistsAsyncLaunchCapability(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	req := CreateBrokerRegistrationRequest{Name: "cap-test-host-async"}
	resp, err := svc.CreateBrokerRegistration(ctx, req, "admin-user-id")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration failed: %v", err)
	}

	joinReq := BrokerJoinRequest{
		BrokerID:     resp.BrokerID,
		JoinToken:    resp.JoinToken,
		Hostname:     "cap-test-host-async",
		Version:      "1.0.0",
		Capabilities: []string{"sync", "attach", "asynclaunch"},
	}
	joinResp, err := svc.CompleteBrokerJoin(ctx, joinReq, "http://localhost:9810")
	if err != nil {
		t.Fatalf("CompleteBrokerJoin failed: %v", err)
	}
	if joinResp.SecretKey == "" {
		t.Error("SecretKey should not be empty; advertising asynclaunch must not disturb the rest of the join")
	}

	broker, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	if broker.Capabilities == nil {
		t.Fatal("expected broker.Capabilities to be set")
	}
	if !broker.Capabilities.Sync || !broker.Capabilities.Attach || !broker.Capabilities.AsyncLaunch {
		t.Errorf("expected sync/attach/asyncLaunch all true, got %+v", broker.Capabilities)
	}
	if broker.Capabilities.Reprovision {
		t.Errorf("expected reprovision false (not in the reported list), got true")
	}
}

// TestCapabilitiesFromStrings_AsyncLaunchAliases covers both accepted wire
// spellings ("asynclaunch" and "async_launch") and that an unrecognized name
// is ignored rather than rejected (design §5's old-broker/old-hub
// compatibility rule, unchanged by this addition).
func TestCapabilitiesFromStrings_AsyncLaunchAliases(t *testing.T) {
	for _, name := range []string{"asynclaunch", "ASYNCLAUNCH", "async_launch", " async_launch "} {
		caps := capabilitiesFromStrings([]string{name})
		if !caps.AsyncLaunch {
			t.Errorf("capabilitiesFromStrings([%q]).AsyncLaunch = false, want true", name)
		}
	}

	caps := capabilitiesFromStrings([]string{"sync", "some-future-capability"})
	if caps.AsyncLaunch {
		t.Error("expected AsyncLaunch false when not reported")
	}
	if !caps.Sync {
		t.Error("expected Sync true")
	}
}

// TestCapabilitiesFromStrings_EmptyPerAgentWorkspace covers the
// "emptyPerAgentWorkspace" capability string a remote broker reports at
// join (design #2703 P2), including the case-folded and snake_case forms.
func TestCapabilitiesFromStrings_EmptyPerAgentWorkspace(t *testing.T) {
	for _, name := range []string{"emptyPerAgentWorkspace", "emptyperagentworkspace", "empty_per_agent_workspace", " EMPTY_PER_AGENT_WORKSPACE "} {
		if !capabilitiesFromStrings([]string{name}).EmptyPerAgentWorkspace {
			t.Errorf("capabilitiesFromStrings([%q]).EmptyPerAgentWorkspace = false, want true", name)
		}
	}
	if capabilitiesFromStrings([]string{"sync", "attach", "reprovision"}).EmptyPerAgentWorkspace {
		t.Error("expected EmptyPerAgentWorkspace false when not reported")
	}
}

// TestCapabilitiesFromStrings_ReprovisionEmptyPerAgent covers the
// "reprovisionEmptyPerAgent" capability (miller79/scion#167): the join-time
// string in its case-folded and snake_case forms, that neither Reprovision
// nor EmptyPerAgentWorkspace implies it, and the heartbeat's JSON round trip
// from the broker's hubclient struct into the hub's store struct.
func TestCapabilitiesFromStrings_ReprovisionEmptyPerAgent(t *testing.T) {
	for _, name := range []string{"reprovisionEmptyPerAgent", "reprovisionemptyperagent", "reprovision_empty_per_agent", " REPROVISION_EMPTY_PER_AGENT "} {
		if !capabilitiesFromStrings([]string{name}).ReprovisionEmptyPerAgent {
			t.Errorf("capabilitiesFromStrings([%q]).ReprovisionEmptyPerAgent = false, want true", name)
		}
	}
	if capabilitiesFromStrings([]string{"sync", "attach", "reprovision", "emptyPerAgentWorkspace"}).ReprovisionEmptyPerAgent {
		t.Error("expected ReprovisionEmptyPerAgent false when not reported")
	}

	for _, want := range []bool{true, false} {
		raw, err := json.Marshal(hubclient.BrokerCapabilities{Reprovision: true, ReprovisionEmptyPerAgent: want})
		if err != nil {
			t.Fatal(err)
		}
		var got store.BrokerCapabilities
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.ReprovisionEmptyPerAgent != want {
			t.Errorf("heartbeat round trip: ReprovisionEmptyPerAgent = %v, want %v (json %s)", got.ReprovisionEmptyPerAgent, want, raw)
		}
	}
}

// TestCompleteBrokerJoin_NoCapabilitiesLeavesExisting verifies an empty
// capabilities list on join (e.g. an old CLI that predates the field) does
// not wipe out a capability set recorded by a previous join.
func TestCompleteBrokerJoin_NoCapabilitiesLeavesExisting(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	req := CreateBrokerRegistrationRequest{Name: "cap-test-host-2"}
	resp, err := svc.CreateBrokerRegistration(ctx, req, "admin-user-id")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration failed: %v", err)
	}

	// First join reports reprovision support.
	if _, err := svc.CompleteBrokerJoin(ctx, BrokerJoinRequest{
		BrokerID:     resp.BrokerID,
		JoinToken:    resp.JoinToken,
		Hostname:     "cap-test-host-2",
		Version:      "1.0.0",
		Capabilities: []string{"reprovision"},
	}, "http://localhost:9810"); err != nil {
		t.Fatalf("first CompleteBrokerJoin failed: %v", err)
	}

	// Re-registration flow: create + join again, this time with no
	// capabilities in the request (simulating an older client).
	// Force is required because the first join marked the broker online.
	resp2, err := svc.CreateBrokerRegistration(ctx, CreateBrokerRegistrationRequest{
		Name:     "cap-test-host-2",
		BrokerID: resp.BrokerID,
		Force:    true,
	}, "admin-user-id")
	if err != nil {
		t.Fatalf("second CreateBrokerRegistration failed: %v", err)
	}
	if _, err := svc.CompleteBrokerJoin(ctx, BrokerJoinRequest{
		BrokerID:  resp2.BrokerID,
		JoinToken: resp2.JoinToken,
		Hostname:  "cap-test-host-2",
		Version:   "1.0.0",
	}, "http://localhost:9810"); err != nil {
		t.Fatalf("second CompleteBrokerJoin failed: %v", err)
	}

	broker, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	if broker.Capabilities == nil || !broker.Capabilities.Reprovision {
		t.Errorf("expected reprovision capability to survive a join with no capabilities field, got %+v", broker.Capabilities)
	}
}

func TestJoinWithInvalidToken(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Create a broker registration
	req := CreateBrokerRegistrationRequest{Name: "test-host"}
	resp, err := svc.CreateBrokerRegistration(ctx, req, "admin")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration failed: %v", err)
	}

	// Try to join with wrong token
	joinReq := BrokerJoinRequest{
		BrokerID:  resp.BrokerID,
		JoinToken: JoinTokenPrefix + "invalid-token",
		Hostname:  "test",
		Version:   "1.0.0",
	}

	_, err = svc.CompleteBrokerJoin(ctx, joinReq, "http://localhost:9810")
	if err == nil {
		t.Error("Expected error for invalid token")
	}
	if !strings.Contains(err.Error(), "invalid join token") {
		t.Errorf("Expected 'invalid join token' error, got: %v", err)
	}
}

func TestJoinWithExpiredToken(t *testing.T) {
	// Create service with short token expiry
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}

	config := DefaultBrokerAuthConfig()
	config.JoinTokenExpiry = -1 * time.Hour // Already expired
	svc := NewBrokerAuthService(config, s)
	t.Cleanup(svc.Close)
	ctx := context.Background()

	// Create a broker registration (token will already be expired)
	req := CreateBrokerRegistrationRequest{Name: "test-host"}
	resp, err := svc.CreateBrokerRegistration(ctx, req, "admin")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration failed: %v", err)
	}

	// Try to join
	joinReq := BrokerJoinRequest{
		BrokerID:  resp.BrokerID,
		JoinToken: resp.JoinToken,
		Hostname:  "test",
		Version:   "1.0.0",
	}

	_, err = svc.CompleteBrokerJoin(ctx, joinReq, "http://localhost:9810")
	if err == nil {
		t.Error("Expected error for expired token")
	}
	if !strings.Contains(err.Error(), "expired") {
		t.Errorf("Expected 'expired' error, got: %v", err)
	}
}

func TestJoinTokenSingleUse(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Create and complete a broker registration
	req := CreateBrokerRegistrationRequest{Name: "test-host"}
	resp, err := svc.CreateBrokerRegistration(ctx, req, "admin")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration failed: %v", err)
	}

	joinReq := BrokerJoinRequest{
		BrokerID:  resp.BrokerID,
		JoinToken: resp.JoinToken,
		Hostname:  "test",
		Version:   "1.0.0",
	}

	// First join should succeed
	_, err = svc.CompleteBrokerJoin(ctx, joinReq, "http://localhost:9810")
	if err != nil {
		t.Fatalf("First CompleteBrokerJoin failed: %v", err)
	}

	// Second join with same token should fail
	_, err = svc.CompleteBrokerJoin(ctx, joinReq, "http://localhost:9810")
	if err == nil {
		t.Error("Expected error for reused token")
	}
}

func TestValidateBrokerSignature(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Create a broker and set up its secret
	brokerID := uuid.New().String()
	broker := &store.RuntimeBroker{
		ID:      brokerID,
		Name:    "test-host",
		Slug:    "test-host",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create runtime broker: %v", err)
	}

	secretKey := []byte("test-secret-key-32-bytes-long!!")
	secret := &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: secretKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		Status:    store.BrokerSecretStatusActive,
	}
	if err := s.CreateBrokerSecret(ctx, secret); err != nil {
		t.Fatalf("failed to create broker secret: %v", err)
	}

	// Create a signed request
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := "test-nonce-123"
	body := []byte(`{"test": "data"}`)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/test", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderBrokerID, brokerID)
	req.Header.Set(HeaderTimestamp, timestamp)
	req.Header.Set(HeaderNonce, nonce)

	// Build canonical string and compute signature
	canonicalString := svc.buildCanonicalString(req, timestamp, nonce)

	// Reset body for validation
	req.Body = io.NopCloser(bytes.NewReader(body))

	h := hmac.New(sha256.New, secretKey)
	h.Write(canonicalString)
	signature := base64.StdEncoding.EncodeToString(h.Sum(nil))
	req.Header.Set(HeaderSignature, signature)

	// Validate the signature
	identity, err := svc.ValidateBrokerSignature(ctx, req)
	if err != nil {
		t.Fatalf("ValidateBrokerSignature failed: %v", err)
	}

	if identity.BrokerID() != brokerID {
		t.Errorf("BrokerID mismatch: got %s, want %s", identity.BrokerID(), brokerID)
	}
	if identity.Type() != "broker" {
		t.Errorf("Type mismatch: got %s, want broker", identity.Type())
	}
}

func TestValidateBrokerSignature_InvalidSignature(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Create a broker with secret
	brokerID := uuid.New().String()
	broker := &store.RuntimeBroker{
		ID:      brokerID,
		Name:    "test-host",
		Slug:    "test-host",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create runtime broker: %v", err)
	}

	secret := &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: []byte("correct-secret-key-32-bytes-ok!"),
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		Status:    store.BrokerSecretStatusActive,
	}
	if err := s.CreateBrokerSecret(ctx, secret); err != nil {
		t.Fatalf("failed to create broker secret: %v", err)
	}

	// Create a request with wrong signature
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.Header.Set(HeaderBrokerID, brokerID)
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
	req.Header.Set(HeaderNonce, "test-nonce")
	req.Header.Set(HeaderSignature, "invalid-signature")

	_, err := svc.ValidateBrokerSignature(ctx, req)
	if err == nil {
		t.Error("Expected error for invalid signature")
	}
	if !strings.Contains(err.Error(), "invalid signature") {
		t.Errorf("Expected 'invalid signature' error, got: %v", err)
	}
}

func TestValidateBrokerSignature_ClockSkew(t *testing.T) {
	// Create service with short clock skew tolerance
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}

	config := DefaultBrokerAuthConfig()
	config.MaxClockSkew = 1 * time.Second
	svc := NewBrokerAuthService(config, s)
	t.Cleanup(svc.Close)
	ctx := context.Background()

	// Create a broker with secret
	brokerID := uuid.New().String()
	broker := &store.RuntimeBroker{
		ID:      brokerID,
		Name:    "test-host",
		Slug:    "test-host",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create runtime broker: %v", err)
	}

	secret := &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: []byte("test-secret-key-32-bytes-long!!"),
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		Status:    store.BrokerSecretStatusActive,
	}
	if err := s.CreateBrokerSecret(ctx, secret); err != nil {
		t.Fatalf("failed to create broker secret: %v", err)
	}

	// Create a request with old timestamp
	oldTimestamp := strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.Header.Set(HeaderBrokerID, brokerID)
	req.Header.Set(HeaderTimestamp, oldTimestamp)
	req.Header.Set(HeaderNonce, "test-nonce")
	req.Header.Set(HeaderSignature, "some-signature")

	_, err = svc.ValidateBrokerSignature(ctx, req)
	if err == nil {
		t.Error("Expected error for clock skew")
	}
	if !strings.Contains(err.Error(), "timestamp") {
		t.Errorf("Expected timestamp error, got: %v", err)
	}
}

func TestValidateBrokerSignature_MissingHeaders(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	ctx := context.Background()

	tests := []struct {
		name        string
		setupReq    func(*http.Request)
		expectedErr string
	}{
		{
			name: "missing broker ID",
			setupReq: func(r *http.Request) {
				r.Header.Set(HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
				r.Header.Set(HeaderSignature, "sig")
			},
			expectedErr: "missing X-Scion-Broker-ID",
		},
		{
			name: "missing timestamp",
			setupReq: func(r *http.Request) {
				r.Header.Set(HeaderBrokerID, "host-id")
				r.Header.Set(HeaderSignature, "sig")
			},
			expectedErr: "missing X-Scion-Timestamp",
		},
		{
			name: "missing signature",
			setupReq: func(r *http.Request) {
				r.Header.Set(HeaderBrokerID, "host-id")
				r.Header.Set(HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
			},
			expectedErr: "missing X-Scion-Signature",
		},
		{
			name: "missing nonce",
			setupReq: func(r *http.Request) {
				r.Header.Set(HeaderBrokerID, "host-id")
				r.Header.Set(HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
				r.Header.Set(HeaderSignature, "sig")
			},
			expectedErr: "missing X-Scion-Nonce",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
			tc.setupReq(req)

			_, err := svc.ValidateBrokerSignature(ctx, req)
			if err == nil {
				t.Error("Expected error")
			}
			if !strings.Contains(err.Error(), tc.expectedErr) {
				t.Errorf("Expected error containing '%s', got: %v", tc.expectedErr, err)
			}
		})
	}
}

func TestValidateBrokerSignatureWithRotation_RequiresNonce(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	brokerID := uuid.New().String()
	broker := &store.RuntimeBroker{
		ID:      brokerID,
		Name:    "rotation-host",
		Slug:    "rotation-host",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create runtime broker: %v", err)
	}

	secret := &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: []byte("rotation-secret-key-32-bytes!!!"),
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		Status:    store.BrokerSecretStatusActive,
		CreatedAt: time.Now(),
		ExpiresAt: time.Time{},
	}
	if err := s.CreateBrokerSecret(ctx, secret); err != nil {
		t.Fatalf("failed to create broker secret: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.Header.Set(HeaderBrokerID, brokerID)
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
	req.Header.Set(HeaderSignature, "test-signature")

	_, err := svc.ValidateBrokerSignatureWithRotation(ctx, req)
	if err == nil {
		t.Fatal("expected error for missing nonce header")
	}
	if !strings.Contains(err.Error(), "missing X-Scion-Nonce") {
		t.Fatalf("expected missing nonce error, got: %v", err)
	}
}

func TestBrokerAuthMiddleware(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Create a broker with secret
	brokerID := uuid.New().String()
	broker := &store.RuntimeBroker{
		ID:      brokerID,
		Name:    "middleware-test-host",
		Slug:    "middleware-test-host",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create runtime broker: %v", err)
	}

	secretKey := []byte("middleware-secret-key-32-bytes!!")
	secret := &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: secretKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		Status:    store.BrokerSecretStatusActive,
	}
	if err := s.CreateBrokerSecret(ctx, secret); err != nil {
		t.Fatalf("failed to create broker secret: %v", err)
	}

	// Create a handler that checks for broker identity
	var gotIdentity BrokerIdentity
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIdentity = GetBrokerIdentityFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	// Wrap with middleware
	wrapped := BrokerAuthMiddleware(svc)(handler)

	// Test 1: Request without broker ID header should pass through
	t.Run("no broker header passes through", func(t *testing.T) {
		gotIdentity = nil
		req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
		w := httptest.NewRecorder()
		wrapped.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected 200, got %d", w.Code)
		}
		if gotIdentity != nil {
			t.Error("Expected no identity for unauthenticated request")
		}
	})

	// Test 2: Request with valid signature should set identity
	t.Run("valid signature sets identity", func(t *testing.T) {
		gotIdentity = nil
		timestamp := strconv.FormatInt(time.Now().Unix(), 10)
		nonce := "test-nonce"

		req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
		req.Header.Set(HeaderBrokerID, brokerID)
		req.Header.Set(HeaderTimestamp, timestamp)
		req.Header.Set(HeaderNonce, nonce)

		// Compute signature
		canonicalString := svc.buildCanonicalString(req, timestamp, nonce)
		h := hmac.New(sha256.New, secretKey)
		h.Write(canonicalString)
		signature := base64.StdEncoding.EncodeToString(h.Sum(nil))
		req.Header.Set(HeaderSignature, signature)

		w := httptest.NewRecorder()
		wrapped.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected 200, got %d", w.Code)
		}
		if gotIdentity == nil {
			t.Fatal("Expected identity to be set")
		}
		if gotIdentity.BrokerID() != brokerID {
			t.Errorf("BrokerID mismatch: got %s, want %s", gotIdentity.BrokerID(), brokerID)
		}
	})

	// Test 3: Request with invalid signature should return 401
	t.Run("invalid signature returns 401", func(t *testing.T) {
		gotIdentity = nil
		req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
		req.Header.Set(HeaderBrokerID, brokerID)
		req.Header.Set(HeaderTimestamp, strconv.FormatInt(time.Now().Unix(), 10))
		req.Header.Set(HeaderNonce, "nonce")
		req.Header.Set(HeaderSignature, "invalid-signature")

		w := httptest.NewRecorder()
		wrapped.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Errorf("Expected 401, got %d", w.Code)
		}
	})
}

func TestSlugify(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"Test Host", "test-host"},
		{"My-Host-Name", "my-host-name"},
		{"host123", "host123"},
		{"Host With   Spaces", "host-with---spaces"},
		{"Special!@#$Characters", "specialcharacters"},
		{"UPPERCASE", "uppercase"},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			result := slugify(tc.input)
			if result != tc.expected {
				t.Errorf("slugify(%q) = %q, want %q", tc.input, result, tc.expected)
			}
		})
	}
}

// TestGenerateAndStoreSecret tests the simplified secret generation for project registration.
func TestGenerateAndStoreSecret(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Create a broker first (GenerateAndStoreSecret requires an existing broker)
	brokerID := uuid.New().String()
	broker := &store.RuntimeBroker{
		ID:      brokerID,
		Name:    "test-host",
		Slug:    "test-host",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create runtime broker: %v", err)
	}

	// Generate secret
	secretKey, err := svc.GenerateAndStoreSecret(ctx, brokerID)
	if err != nil {
		t.Fatalf("GenerateAndStoreSecret failed: %v", err)
	}

	// Verify secret is valid base64
	secretBytes, err := base64.StdEncoding.DecodeString(secretKey)
	if err != nil {
		t.Fatalf("SecretKey should be valid base64: %v", err)
	}
	if len(secretBytes) != 32 {
		t.Errorf("SecretKey should be 32 bytes, got %d", len(secretBytes))
	}

	// Verify secret was stored
	storedSecret, err := s.GetBrokerSecret(ctx, brokerID)
	if err != nil {
		t.Fatalf("failed to get stored secret: %v", err)
	}
	if storedSecret == nil {
		t.Fatal("expected secret to be stored")
	}
	if !bytes.Equal(storedSecret.SecretKey, secretBytes) {
		t.Error("stored secret doesn't match returned secret")
	}
}

// TestGenerateAndStoreSecret_ReturnsExistingSecret tests that calling GenerateAndStoreSecret
// multiple times for the same broker returns the existing secret.
func TestGenerateAndStoreSecret_ReturnsExistingSecret(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Create a broker
	brokerID := uuid.New().String()
	broker := &store.RuntimeBroker{
		ID:      brokerID,
		Name:    "test-host",
		Slug:    "test-host",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create runtime broker: %v", err)
	}

	// Generate secret first time
	secretKey1, err := svc.GenerateAndStoreSecret(ctx, brokerID)
	if err != nil {
		t.Fatalf("First GenerateAndStoreSecret failed: %v", err)
	}

	// Generate secret second time - should return same secret
	secretKey2, err := svc.GenerateAndStoreSecret(ctx, brokerID)
	if err != nil {
		t.Fatalf("Second GenerateAndStoreSecret failed: %v", err)
	}

	if secretKey1 != secretKey2 {
		t.Errorf("Expected same secret on re-registration, got different:\n  first:  %s\n  second: %s", secretKey1, secretKey2)
	}
}

// TestGenerateAndStoreSecret_RequiresBrokerID tests that empty brokerID is rejected.
func TestGenerateAndStoreSecret_RequiresBrokerID(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	ctx := context.Background()

	_, err := svc.GenerateAndStoreSecret(ctx, "")
	if err == nil {
		t.Error("Expected error for empty brokerID")
	}
	if !strings.Contains(err.Error(), "brokerId is required") {
		t.Errorf("Expected 'brokerId is required' error, got: %v", err)
	}
}

// TestMintSecretIfAbsent_MintsFirstSecret pins that MintSecretIfAbsent
// stores and returns a new secret when the broker has none.
func TestMintSecretIfAbsent_MintsFirstSecret(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	brokerID := uuid.New().String()
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: brokerID, Name: "mint-first", Slug: "mint-first", Status: store.BrokerStatusOnline,
		Created: time.Now(), Updated: time.Now(),
	}))

	secretKey, minted, err := svc.MintSecretIfAbsent(ctx, brokerID)
	require.NoError(t, err)
	assert.True(t, minted)
	secretBytes, err := base64.StdEncoding.DecodeString(secretKey)
	require.NoError(t, err)
	assert.Len(t, secretBytes, 32)

	stored, err := s.GetBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(stored.SecretKey, secretBytes), "the returned secret must be the stored one")
}

// TestMintSecretIfAbsent_NeverReturnsStoredSecret pins that a broker which
// already has a secret gets no secret back, and that the stored secret is
// left unchanged.
func TestMintSecretIfAbsent_NeverReturnsStoredSecret(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	brokerID := uuid.New().String()
	require.NoError(t, s.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID: brokerID, Name: "mint-existing", Slug: "mint-existing", Status: store.BrokerStatusOnline,
		Created: time.Now(), Updated: time.Now(),
	}))
	first, err := svc.GenerateAndStoreSecret(ctx, brokerID)
	require.NoError(t, err)

	secretKey, minted, err := svc.MintSecretIfAbsent(ctx, brokerID)
	require.NoError(t, err)
	assert.False(t, minted)
	assert.Empty(t, secretKey, "a stored secret must never be returned")

	stored, err := s.GetBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.Equal(t, first, base64.StdEncoding.EncodeToString(stored.SecretKey), "the stored secret must not change")
}

// TestMintSecretIfAbsent_RequiresBrokerID pins the keyless error for an
// empty broker ID.
func TestMintSecretIfAbsent_RequiresBrokerID(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	secretKey, minted, err := svc.MintSecretIfAbsent(context.Background(), "")
	require.Error(t, err)
	assert.Equal(t, "brokerId is required", err.Error())
	assert.False(t, minted)
	assert.Empty(t, secretKey)
}

// mintRaceStore stands in for a concurrent first-secret insert that wins
// against MintSecretIfAbsent: the lookup always reports no secret, and the
// insert fails. With winnerKey set, the insert first stores a secret with
// that key for the same broker and then makes the real insert, so the
// underlying store reports its own duplicate error; otherwise it returns
// createErr. It counts lookups and inserts.
type mintRaceStore struct {
	store.Store
	winnerKey []byte
	createErr error
	gets      int
	creates   int
}

func (m *mintRaceStore) GetBrokerSecret(ctx context.Context, brokerID string) (*store.BrokerSecret, error) {
	m.gets++
	return nil, store.ErrNotFound
}

func (m *mintRaceStore) CreateBrokerSecret(ctx context.Context, secret *store.BrokerSecret) error {
	m.creates++
	if m.winnerKey == nil {
		return m.createErr
	}
	if err := m.Store.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  secret.BrokerID,
		SecretKey: m.winnerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now(),
		Status:    store.BrokerSecretStatusActive,
	}); err != nil {
		return err
	}
	return m.Store.CreateBrokerSecret(ctx, secret)
}

// TestMintSecretIfAbsent_LostInsertIsNotMinted pins that an insert failing
// with a wrapped store.ErrAlreadyExists is reported like an existing
// secret, and that nothing reads the stored secret after the insert.
func TestMintSecretIfAbsent_LostInsertIsNotMinted(t *testing.T) {
	race := &mintRaceStore{createErr: fmt.Errorf("insert broker secret: %w", store.ErrAlreadyExists)}
	svc := NewBrokerAuthService(DefaultBrokerAuthConfig(), race)
	t.Cleanup(svc.Close)

	secretKey, minted, err := svc.MintSecretIfAbsent(context.Background(), uuid.New().String())
	require.NoError(t, err)
	assert.False(t, minted)
	assert.Empty(t, secretKey)
	assert.Equal(t, 1, race.creates, "one insert")
	assert.Equal(t, 1, race.gets, "only the lookup before the insert reads the secret")
}

// TestMintSecretIfAbsent_InsertErrorPropagates pins that any other insert
// error is still returned, with no key.
func TestMintSecretIfAbsent_InsertErrorPropagates(t *testing.T) {
	insertErr := errors.New("disk unavailable")
	race := &mintRaceStore{createErr: insertErr}
	svc := NewBrokerAuthService(DefaultBrokerAuthConfig(), race)
	t.Cleanup(svc.Close)

	secretKey, minted, err := svc.MintSecretIfAbsent(context.Background(), uuid.New().String())
	require.ErrorIs(t, err, insertErr)
	assert.Contains(t, err.Error(), "failed to store broker secret")
	assert.False(t, minted)
	assert.Empty(t, secretKey)
}

// TestGenerateAndStoreSecret_CanBeUsedForHMACAuth tests the full flow:
// generate secret, then use it to authenticate a request.
func TestGenerateAndStoreSecret_CanBeUsedForHMACAuth(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Create a broker
	brokerID := uuid.New().String()
	broker := &store.RuntimeBroker{
		ID:      brokerID,
		Name:    "auth-test-host",
		Slug:    "auth-test-host",
		Status:  store.BrokerStatusOnline,
		Created: time.Now(),
		Updated: time.Now(),
	}
	if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to create runtime broker: %v", err)
	}

	// Generate secret
	secretKeyB64, err := svc.GenerateAndStoreSecret(ctx, brokerID)
	if err != nil {
		t.Fatalf("GenerateAndStoreSecret failed: %v", err)
	}

	secretKey, err := base64.StdEncoding.DecodeString(secretKeyB64)
	if err != nil {
		t.Fatalf("failed to decode secret: %v", err)
	}

	// Create a signed request using the secret
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := "test-nonce-abc"

	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.Header.Set(HeaderBrokerID, brokerID)
	req.Header.Set(HeaderTimestamp, timestamp)
	req.Header.Set(HeaderNonce, nonce)

	// Build canonical string and compute signature
	canonicalString := svc.buildCanonicalString(req, timestamp, nonce)
	h := hmac.New(sha256.New, secretKey)
	h.Write(canonicalString)
	signature := base64.StdEncoding.EncodeToString(h.Sum(nil))
	req.Header.Set(HeaderSignature, signature)

	// Validate the signature
	identity, err := svc.ValidateBrokerSignature(ctx, req)
	if err != nil {
		t.Fatalf("ValidateBrokerSignature failed: %v", err)
	}

	if identity.BrokerID() != brokerID {
		t.Errorf("BrokerID mismatch: got %s, want %s", identity.BrokerID(), brokerID)
	}
}

// TestBrokerReregistrationByName tests that registering a broker with the same name
// reuses the existing broker record instead of creating a duplicate.
func TestBrokerReregistrationByName(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// First registration
	req := CreateBrokerRegistrationRequest{
		Name: "test-host",
		Labels: map[string]string{
			"env": "test",
		},
	}

	resp1, err := svc.CreateBrokerRegistration(ctx, req, "admin-user-id")
	if err != nil {
		t.Fatalf("First CreateBrokerRegistration failed: %v", err)
	}
	if resp1.Reregistered {
		t.Error("First registration should not be marked as reregistered")
	}

	// Complete the first join
	joinReq1 := BrokerJoinRequest{
		BrokerID:  resp1.BrokerID,
		JoinToken: resp1.JoinToken,
		Hostname:  "test-hostname",
		Version:   "1.0.0",
	}

	joinResp1, err := svc.CompleteBrokerJoin(ctx, joinReq1, "http://localhost:9810")
	if err != nil {
		t.Fatalf("First CompleteBrokerJoin failed: %v", err)
	}
	if joinResp1.SecretKey == "" {
		t.Error("First join should return a secret key")
	}

	// Second registration with same name (simulates lost credentials;
	// Force is required because the first join marked the broker online).
	req2 := CreateBrokerRegistrationRequest{
		Name:  "test-host",
		Force: true,
		Labels: map[string]string{
			"env": "production",
		},
	}

	resp2, err := svc.CreateBrokerRegistration(ctx, req2, "admin-user-id")
	if err != nil {
		t.Fatalf("Second CreateBrokerRegistration failed: %v", err)
	}

	// Should reuse the same broker ID
	if resp2.BrokerID != resp1.BrokerID {
		t.Errorf("Expected same broker ID on re-registration, got %s (first: %s)", resp2.BrokerID, resp1.BrokerID)
	}

	// Should be marked as re-registered
	if !resp2.Reregistered {
		t.Error("Second registration should be marked as reregistered")
	}

	// Should have a valid join token
	if resp2.JoinToken == "" {
		t.Error("Re-registration should return a join token")
	}

	// Complete the second join - should succeed with new secret
	joinReq2 := BrokerJoinRequest{
		BrokerID:  resp2.BrokerID,
		JoinToken: resp2.JoinToken,
		Hostname:  "test-hostname",
		Version:   "2.0.0",
	}

	joinResp2, err := svc.CompleteBrokerJoin(ctx, joinReq2, "http://localhost:9810")
	if err != nil {
		t.Fatalf("Second CompleteBrokerJoin failed: %v", err)
	}

	if joinResp2.BrokerID != resp1.BrokerID {
		t.Errorf("Join response broker ID mismatch: got %s, want %s", joinResp2.BrokerID, resp1.BrokerID)
	}
	if joinResp2.SecretKey == "" {
		t.Error("Second join should return a secret key")
	}
}

// TestBrokerReregistrationNewSecret tests that re-registering a broker replaces
// the old HMAC secret with a new one that works for authentication.
func TestBrokerReregistrationNewSecret(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// First registration + join
	req := CreateBrokerRegistrationRequest{Name: "test-host"}
	resp1, err := svc.CreateBrokerRegistration(ctx, req, "admin")
	if err != nil {
		t.Fatalf("First CreateBrokerRegistration failed: %v", err)
	}

	joinResp1, err := svc.CompleteBrokerJoin(ctx, BrokerJoinRequest{
		BrokerID:  resp1.BrokerID,
		JoinToken: resp1.JoinToken,
		Hostname:  "test-hostname",
		Version:   "1.0.0",
	}, "http://localhost:9810")
	if err != nil {
		t.Fatalf("First CompleteBrokerJoin failed: %v", err)
	}

	oldSecretB64 := joinResp1.SecretKey

	// Re-register with same name (Force required because the first join marked it online).
	reregReq := req
	reregReq.Force = true
	resp2, err := svc.CreateBrokerRegistration(ctx, reregReq, "admin")
	if err != nil {
		t.Fatalf("Second CreateBrokerRegistration failed: %v", err)
	}

	// Complete second join - gets new secret
	joinResp2, err := svc.CompleteBrokerJoin(ctx, BrokerJoinRequest{
		BrokerID:  resp2.BrokerID,
		JoinToken: resp2.JoinToken,
		Hostname:  "test-hostname",
		Version:   "2.0.0",
	}, "http://localhost:9810")
	if err != nil {
		t.Fatalf("Second CompleteBrokerJoin failed: %v", err)
	}

	newSecretB64 := joinResp2.SecretKey

	// New secret should be different from old secret
	if oldSecretB64 == newSecretB64 {
		t.Error("Expected new secret to be different from old secret")
	}

	// New secret should work for HMAC authentication
	newSecret, err := base64.StdEncoding.DecodeString(newSecretB64)
	if err != nil {
		t.Fatalf("Failed to decode new secret: %v", err)
	}

	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := "test-nonce-reregistration"

	httpReq := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	httpReq.Header.Set(HeaderBrokerID, resp2.BrokerID)
	httpReq.Header.Set(HeaderTimestamp, timestamp)
	httpReq.Header.Set(HeaderNonce, nonce)

	canonicalString := svc.buildCanonicalString(httpReq, timestamp, nonce)
	h := hmac.New(sha256.New, newSecret)
	h.Write(canonicalString)
	signature := base64.StdEncoding.EncodeToString(h.Sum(nil))
	httpReq.Header.Set(HeaderSignature, signature)

	identity, err := svc.ValidateBrokerSignature(ctx, httpReq)
	if err != nil {
		t.Fatalf("ValidateBrokerSignature with new secret failed: %v", err)
	}
	if identity.BrokerID() != resp2.BrokerID {
		t.Errorf("BrokerID mismatch: got %s, want %s", identity.BrokerID(), resp2.BrokerID)
	}

	// Old secret should NOT work for authentication
	oldSecret, err := base64.StdEncoding.DecodeString(oldSecretB64)
	if err != nil {
		t.Fatalf("Failed to decode old secret: %v", err)
	}

	httpReq2 := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	httpReq2.Header.Set(HeaderBrokerID, resp2.BrokerID)
	timestamp2 := strconv.FormatInt(time.Now().Unix(), 10)
	nonce2 := "test-nonce-old-secret"
	httpReq2.Header.Set(HeaderTimestamp, timestamp2)
	httpReq2.Header.Set(HeaderNonce, nonce2)

	canonicalString2 := svc.buildCanonicalString(httpReq2, timestamp2, nonce2)
	h2 := hmac.New(sha256.New, oldSecret)
	h2.Write(canonicalString2)
	signature2 := base64.StdEncoding.EncodeToString(h2.Sum(nil))
	httpReq2.Header.Set(HeaderSignature, signature2)

	_, err = svc.ValidateBrokerSignature(ctx, httpReq2)
	if err == nil {
		t.Error("Expected old secret to fail authentication after re-registration")
	}
}

func TestBrokerReregistration_OnlineRefusedWithoutForce(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// First registration + join marks the broker online with a fresh heartbeat.
	resp1, err := svc.CreateBrokerRegistration(ctx, CreateBrokerRegistrationRequest{Name: "online-guard-host"}, "admin")
	if err != nil {
		t.Fatalf("First CreateBrokerRegistration failed: %v", err)
	}
	if _, err := svc.CompleteBrokerJoin(ctx, BrokerJoinRequest{
		BrokerID:  resp1.BrokerID,
		JoinToken: resp1.JoinToken,
		Hostname:  "online-guard-host",
		Version:   "1.0.0",
	}, "http://localhost:9810"); err != nil {
		t.Fatalf("CompleteBrokerJoin failed: %v", err)
	}

	// Re-registering without Force must fail with *BrokerOnlineError naming the matched broker.
	_, err = svc.CreateBrokerRegistration(ctx, CreateBrokerRegistrationRequest{Name: "online-guard-host"}, "admin")
	if !errors.Is(err, ErrBrokerOnline) {
		t.Fatalf("expected ErrBrokerOnline, got %v", err)
	}
	var onlineErr *BrokerOnlineError
	if !errors.As(err, &onlineErr) {
		t.Fatalf("expected *BrokerOnlineError, got %T", err)
	}
	if onlineErr.BrokerID != resp1.BrokerID || onlineErr.BrokerName != "online-guard-host" {
		t.Errorf("unexpected BrokerOnlineError identity: id=%q name=%q", onlineErr.BrokerID, onlineErr.BrokerName)
	}

	// PreserveSettings re-mint (join-token create) succeeds without Force even while online.
	respPreserve, err := svc.CreateBrokerRegistration(ctx, CreateBrokerRegistrationRequest{Name: "online-guard-host", PreserveSettings: true}, "admin")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration with PreserveSettings=true failed: %v", err)
	}
	if respPreserve.BrokerID != resp1.BrokerID || !respPreserve.Reregistered || respPreserve.JoinToken == "" {
		t.Errorf("expected reregistered PreserveSettings match for %s, got id=%s reregistered=%v token=%q", resp1.BrokerID, respPreserve.BrokerID, respPreserve.Reregistered, respPreserve.JoinToken)
	}

	// Re-registering with Force=true succeeds and reuses the same broker ID.
	resp2, err := svc.CreateBrokerRegistration(ctx, CreateBrokerRegistrationRequest{Name: "online-guard-host", Force: true}, "admin")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration with Force=true failed: %v", err)
	}
	if resp2.BrokerID != resp1.BrokerID || !resp2.Reregistered {
		t.Errorf("expected reregistered match for %s, got id=%s reregistered=%v", resp1.BrokerID, resp2.BrokerID, resp2.Reregistered)
	}
}

func TestBrokerRegistration_SetsLabels(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// Register a broker with role label
	req := CreateBrokerRegistrationRequest{
		Name: "remote-host",
		Labels: map[string]string{
			"scion.io/broker-role": "remote",
		},
	}

	resp, err := svc.CreateBrokerRegistration(ctx, req, "admin-user-id")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration failed: %v", err)
	}

	// Verify labels are persisted on the broker record
	broker, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("failed to get broker: %v", err)
	}
	if broker.Labels["scion.io/broker-role"] != "remote" {
		t.Errorf("Expected broker-role=remote, got %q", broker.Labels["scion.io/broker-role"])
	}
}

func TestBrokerReregistration_AddsAbsentLabelsKeepsExisting(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	// First registration with custom labels
	req := CreateBrokerRegistrationRequest{
		Name: "merge-host",
		Labels: map[string]string{
			"scion.io/broker-role": "remote",
			"custom":               "value1",
		},
	}

	resp1, err := svc.CreateBrokerRegistration(ctx, req, "admin")
	if err != nil {
		t.Fatalf("First CreateBrokerRegistration failed: %v", err)
	}

	// Complete the first join (consumes the join token)
	_, err = svc.CompleteBrokerJoin(ctx, BrokerJoinRequest{
		BrokerID:  resp1.BrokerID,
		JoinToken: resp1.JoinToken,
		Hostname:  "merge-host",
		Version:   "1.0.0",
	}, "http://localhost:9810")
	if err != nil {
		t.Fatalf("First CompleteBrokerJoin failed: %v", err)
	}

	// Add a user-set label directly on the broker
	broker, err := s.GetRuntimeBroker(ctx, resp1.BrokerID)
	if err != nil {
		t.Fatalf("failed to get broker: %v", err)
	}
	broker.Labels["user-label"] = "user-value"
	if err := s.UpdateRuntimeBroker(ctx, broker); err != nil {
		t.Fatalf("failed to update broker: %v", err)
	}

	// Re-register with same name, different labels (Force required because
	// the first join marked the broker online).
	req2 := CreateBrokerRegistrationRequest{
		Name:  "merge-host",
		Force: true,
		Labels: map[string]string{
			"scion.io/broker-role": "remote",
			"custom":               "value2",
		},
	}

	resp2, err := svc.CreateBrokerRegistration(ctx, req2, "admin")
	if err != nil {
		t.Fatalf("Second CreateBrokerRegistration failed: %v", err)
	}
	if resp2.BrokerID != resp1.BrokerID {
		t.Fatalf("Expected same broker ID on re-registration")
	}

	// Verify labels were merged: user-label preserved, custom updated
	broker, err = s.GetRuntimeBroker(ctx, resp2.BrokerID)
	if err != nil {
		t.Fatalf("failed to get broker: %v", err)
	}
	if broker.Labels["scion.io/broker-role"] != "remote" {
		t.Errorf("Expected broker-role=remote, got %q", broker.Labels["scion.io/broker-role"])
	}
	// An existing key keeps its stored value; the request's value is
	// reported as kept.
	if broker.Labels["custom"] != "value1" {
		t.Errorf("Expected custom=value1 to be kept, got %q", broker.Labels["custom"])
	}
	if len(resp2.KeptSettings) != 1 || resp2.KeptSettings[0].Field != "labels.custom" {
		t.Errorf("Expected one kept setting for labels.custom, got %+v", resp2.KeptSettings)
	}
	if broker.Labels["user-label"] != "user-value" {
		t.Errorf("Expected user-label=user-value to be preserved, got %q", broker.Labels["user-label"])
	}
}

// =============================================================================
// X-Scion-On-Behalf-Of tests
// =============================================================================

func TestBrokerAuthMiddleware_OnBehalfOf_NoHeader(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	_, signReq := setupSignedBrokerRequest(t, svc, s)

	var gotBrokerIdentity BrokerIdentity
	var gotUserIdentity UserIdentity
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBrokerIdentity = GetBrokerIdentityFromContext(r.Context())
		gotUserIdentity = GetUserIdentityFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	wrapped := BrokerAuthMiddleware(svc)(handler)
	req := signReq(http.MethodGet, "/api/v1/test", nil)
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if gotBrokerIdentity == nil {
		t.Fatal("Expected broker identity to be set")
	}
	if gotUserIdentity != nil {
		t.Error("Expected no user identity when X-Scion-On-Behalf-Of is absent")
	}
}

func TestBrokerAuthMiddleware_OnBehalfOf_ValidUser(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	_, signReq := setupSignedBrokerRequest(t, svc, s)

	// Create a user in the store
	userID := uuid.New().String()
	if err := s.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "alice@example.com",
		DisplayName: "Alice",
		Role:        "member",
		Status:      "active",
	}); err != nil {
		t.Fatalf("failed to create user: %v", err)
	}

	var gotBrokerIdentity BrokerIdentity
	var gotUserIdentity UserIdentity
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBrokerIdentity = GetBrokerIdentityFromContext(r.Context())
		gotUserIdentity = GetUserIdentityFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	wrapped := BrokerAuthMiddleware(svc)(handler)
	req := signReq(http.MethodPost, "/api/v1/projects/p1/agents", map[string]string{
		HeaderOnBehalfOf: "user:alice@example.com",
	})
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if gotBrokerIdentity == nil {
		t.Fatal("Expected broker identity to be set")
	}
	if gotUserIdentity == nil {
		t.Fatal("Expected user identity to be set")
	}
	if gotUserIdentity.Email() != "alice@example.com" {
		t.Errorf("Expected email alice@example.com, got %s", gotUserIdentity.Email())
	}
	if gotUserIdentity.ID() != userID {
		t.Errorf("Expected user ID %s, got %s", userID, gotUserIdentity.ID())
	}
	if gotUserIdentity.DisplayName() != "Alice" {
		t.Errorf("Expected display name Alice, got %s", gotUserIdentity.DisplayName())
	}
	if gotUserIdentity.Role() != "member" {
		t.Errorf("Expected role member, got %s", gotUserIdentity.Role())
	}

	// Verify the AuthenticatedUser has "integration" client type
	if au, ok := gotUserIdentity.(*AuthenticatedUser); ok {
		if au.ClientType() != "integration" {
			t.Errorf("Expected client type 'integration', got %s", au.ClientType())
		}
	} else {
		t.Error("Expected UserIdentity to be *AuthenticatedUser")
	}
}

func TestBrokerAuthMiddleware_OnBehalfOf_UnknownUser(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	_, signReq := setupSignedBrokerRequest(t, svc, s)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Handler should not be called for unknown user")
		w.WriteHeader(http.StatusOK)
	})

	wrapped := BrokerAuthMiddleware(svc)(handler)
	req := signReq(http.MethodPost, "/api/v1/test", map[string]string{
		HeaderOnBehalfOf: "user:unknown@example.com",
	})
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("Expected 403, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "on-behalf-of principal not found") {
		t.Errorf("Expected 'on-behalf-of principal not found' in response, got: %s", w.Body.String())
	}
}

func TestBrokerAuthMiddleware_OnBehalfOf_SuspendedUser(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	_, signReq := setupSignedBrokerRequest(t, svc, s)

	// Create a suspended user
	if err := s.CreateUser(ctx, &store.User{
		ID:          uuid.New().String(),
		Email:       "suspended@example.com",
		DisplayName: "Suspended User",
		Role:        "member",
		Status:      "suspended",
	}); err != nil {
		t.Fatalf("failed to create user: %v", err)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Handler should not be called for suspended user")
		w.WriteHeader(http.StatusOK)
	})

	wrapped := BrokerAuthMiddleware(svc)(handler)
	req := signReq(http.MethodPost, "/api/v1/test", map[string]string{
		HeaderOnBehalfOf: "user:suspended@example.com",
	})
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("Expected 403, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "on-behalf-of principal is not active") {
		t.Errorf("Expected 'on-behalf-of principal is not active' in response, got: %s", w.Body.String())
	}
}

func TestBrokerAuthMiddleware_OnBehalfOf_UnsupportedScheme(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	_, signReq := setupSignedBrokerRequest(t, svc, s)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Handler should not be called for unsupported scheme")
		w.WriteHeader(http.StatusOK)
	})

	wrapped := BrokerAuthMiddleware(svc)(handler)
	req := signReq(http.MethodPost, "/api/v1/test", map[string]string{
		HeaderOnBehalfOf: "discord:12345",
	})
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected 400, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "unsupported on-behalf-of scheme") {
		t.Errorf("Expected 'unsupported on-behalf-of scheme' in response, got: %s", w.Body.String())
	}
}

func TestBrokerAuthMiddleware_OnBehalfOf_NonBrokerRequest(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)

	var gotUserIdentity UserIdentity
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUserIdentity = GetUserIdentityFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	wrapped := BrokerAuthMiddleware(svc)(handler)

	// Non-broker request (no X-Scion-Broker-ID) with the on-behalf-of header
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.Header.Set(HeaderOnBehalfOf, "user:alice@example.com")
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if gotUserIdentity != nil {
		t.Error("Expected on-behalf-of header to be ignored for non-broker requests")
	}
}

func TestBrokerAuthMiddleware_OnBehalfOf_InvalidFormat(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	_, signReq := setupSignedBrokerRequest(t, svc, s)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Handler should not be called for invalid format")
		w.WriteHeader(http.StatusOK)
	})

	wrapped := BrokerAuthMiddleware(svc)(handler)

	tests := []struct {
		name   string
		header string
	}{
		{"no colon", "alice@example.com"},
		{"empty scheme", ":alice@example.com"},
		{"empty identifier", "user:"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := signReq(http.MethodPost, "/api/v1/test", map[string]string{
				HeaderOnBehalfOf: tc.header,
			})
			w := httptest.NewRecorder()
			wrapped.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Errorf("Expected 400, got %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

// MEDIUM-3: GCP SA emails are case-insensitive. The broker host SA email must
// be normalized to lowercase on registration so that actAs comparisons against
// it are reliable regardless of the casing the operator supplied.
func TestBrokerRegistration_HostSAEmail_NormalizedToLowercase(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	req := CreateBrokerRegistrationRequest{
		Name:                       "mixed-case-host",
		GCPHostServiceAccountEmail: "Broker-SA@My-Project.iam.gserviceaccount.com",
	}

	resp, err := createBrokerRegistrationWithHostSA(ctx, svc, req, "admin")
	if err != nil {
		t.Fatalf("CreateBrokerRegistration failed: %v", err)
	}

	broker, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}

	want := "broker-sa@my-project.iam.gserviceaccount.com"
	if broker.GCPHostServiceAccountEmail != want {
		t.Errorf("host SA email should be lowercased on registration:\n  got:  %q\n  want: %q",
			broker.GCPHostServiceAccountEmail, want)
	}
}

// A re-registration that fills an unset GCP host service account stores it
// lowercased; a later re-registration keeps the stored value.
func TestBrokerReregistration_HostSAEmail_NormalizedToLowercase(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	resp1, err := svc.CreateBrokerRegistration(ctx, CreateBrokerRegistrationRequest{Name: "rereg-host"}, "admin")
	if err != nil {
		t.Fatalf("First registration failed: %v", err)
	}
	_, err = svc.CompleteBrokerJoin(ctx, BrokerJoinRequest{
		BrokerID:  resp1.BrokerID,
		JoinToken: resp1.JoinToken,
		Hostname:  "test-hostname",
		Version:   "1.0.0",
	}, "http://localhost:9810")
	if err != nil {
		t.Fatalf("CompleteBrokerJoin failed: %v", err)
	}

	for _, email := range []string{"MixedCase@Proj.iam.gserviceaccount.com", "Other@Proj.iam.gserviceaccount.com"} {
		resp, err := createBrokerRegistrationWithHostSA(ctx, svc, CreateBrokerRegistrationRequest{
			Name:                       "rereg-host",
			Force:                      true,
			GCPHostServiceAccountEmail: email,
			GCPHostProjectID:           "proj",
		}, "admin")
		if err != nil {
			t.Fatalf("Re-registration failed: %v", err)
		}
		if resp.BrokerID != resp1.BrokerID {
			t.Fatalf("re-registration should reuse broker ID")
		}
	}

	broker, err := s.GetRuntimeBroker(ctx, resp1.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	want := "mixedcase@proj.iam.gserviceaccount.com"
	if broker.GCPHostServiceAccountEmail != want {
		t.Errorf("host SA email: got %q, want %q", broker.GCPHostServiceAccountEmail, want)
	}
	if broker.GCPHostSource != store.GCPHostSourceRegistration {
		t.Errorf("host SA source: got %q, want %q", broker.GCPHostSource, store.GCPHostSourceRegistration)
	}
}

// ============================================================================
// CreateBrokerRegistrationForAuthorizedMatch / ForAuthorizedNew: the pinned
// entry points used by the HTTP handler after it authorizes a re-registration
// or first-time registration request. Each must refuse rather than mutate
// when the lookup performed here disagrees with what the caller was
// authorized against.
// ============================================================================

// TestCreateBrokerRegistrationForAuthorizedMatch_IDMismatchRefused covers the
// case where the caller was authorized against one broker ID, but the lookup
// performed here resolves to a different broker (e.g. the authorized broker
// was renamed or deleted and a different one now matches the request).
func TestCreateBrokerRegistrationForAuthorizedMatch_IDMismatchRefused(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	resp, err := svc.CreateBrokerRegistration(ctx, CreateBrokerRegistrationRequest{Name: "pin-mismatch-host"}, "owner")
	if err != nil {
		t.Fatalf("initial registration failed: %v", err)
	}
	before, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	beforeAutoProvide := before.AutoProvide

	_, err = svc.CreateBrokerRegistrationForAuthorizedMatch(ctx, CreateBrokerRegistrationRequest{
		Name:        "pin-mismatch-host",
		AutoProvide: !beforeAutoProvide,
	}, "someone-else", "a-different-broker-id-than-was-matched", true, hostSAClaimVerdict{})
	if !errors.Is(err, ErrBrokerRegistrationAuthorizationStale) {
		t.Fatalf("expected ErrBrokerRegistrationAuthorizationStale, got: %v", err)
	}

	after, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	if after.AutoProvide != beforeAutoProvide {
		t.Errorf("broker must not be mutated when the authorized ID does not match the lookup")
	}
}

// TestCreateBrokerRegistrationForAuthorizedMatch_AutoProvidePin covers the
// auto-provide pin: a caller admitted only to keep auto-provide on
// (autoProvideAuthorized=false) is refused when the re-read broker has
// auto-provide off, and proceeds when it is still on.
func TestCreateBrokerRegistrationForAuthorizedMatch_AutoProvidePin(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stored      bool
		authorized  bool
		wantStale   bool
		wantStored  bool
		requestedOn bool
	}{
		{name: "keep on, stored off", stored: false, authorized: false, requestedOn: true, wantStale: true, wantStored: false},
		{name: "keep on, stored on", stored: true, authorized: false, requestedOn: true, wantStale: false, wantStored: true},
		{name: "turn on with broker.auto_provide, stored off", stored: false, authorized: true, requestedOn: true, wantStale: false, wantStored: true},
		{name: "turn off, stored on", stored: true, authorized: false, requestedOn: false, wantStale: false, wantStored: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, s := setupTestBrokerAuthService(t)
			ctx := context.Background()

			broker := &store.RuntimeBroker{
				ID:          tid("pin-autoprovide-broker"),
				Name:        "pin-autoprovide-host",
				Slug:        "pin-autoprovide-host",
				Status:      store.BrokerStatusOffline,
				AutoProvide: tc.stored,
				CreatedBy:   "owner",
			}
			if err := s.CreateRuntimeBroker(ctx, broker); err != nil {
				t.Fatalf("CreateRuntimeBroker failed: %v", err)
			}

			_, err := svc.CreateBrokerRegistrationForAuthorizedMatch(ctx, CreateBrokerRegistrationRequest{
				Name:        "pin-autoprovide-host",
				AutoProvide: tc.requestedOn,
			}, "owner", broker.ID, tc.authorized, hostSAClaimVerdict{})
			if tc.wantStale {
				if !errors.Is(err, ErrBrokerRegistrationAuthorizationStale) {
					t.Fatalf("expected ErrBrokerRegistrationAuthorizationStale, got: %v", err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			after, err := s.GetRuntimeBroker(ctx, broker.ID)
			if err != nil {
				t.Fatalf("GetRuntimeBroker failed: %v", err)
			}
			if after.AutoProvide != tc.wantStored {
				t.Errorf("AutoProvide = %v, want %v", after.AutoProvide, tc.wantStored)
			}
		})
	}
}

// TestCreateBrokerRegistrationForAuthorizedMatch_EmptyIDRefused covers the
// caller-error case: an empty expectedExistingBrokerID can never be
// satisfied, so the call must refuse without touching the store.
func TestCreateBrokerRegistrationForAuthorizedMatch_EmptyIDRefused(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	resp, err := svc.CreateBrokerRegistration(ctx, CreateBrokerRegistrationRequest{Name: "pin-empty-host"}, "owner")
	if err != nil {
		t.Fatalf("initial registration failed: %v", err)
	}
	before, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	beforeAutoProvide := before.AutoProvide

	_, err = svc.CreateBrokerRegistrationForAuthorizedMatch(ctx, CreateBrokerRegistrationRequest{
		Name:        "pin-empty-host",
		AutoProvide: !beforeAutoProvide,
	}, "someone-else", "", true, hostSAClaimVerdict{})
	if err == nil {
		t.Fatal("expected an error for an empty expectedExistingBrokerID, got nil")
	}

	after, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	if after.AutoProvide != beforeAutoProvide {
		t.Errorf("broker must not be mutated when expectedExistingBrokerID is empty")
	}
}

// TestCreateBrokerRegistrationForAuthorizedNew_ExistingMatchRefused covers
// the create-path race: the caller was authorized for a first-time
// registration because no broker matched at authorization time, but by the
// time this call performs its own lookup, a broker with the same name now
// exists (e.g. registered concurrently by someone else). That existing
// broker must be left alone, not implicitly re-registered.
func TestCreateBrokerRegistrationForAuthorizedNew_ExistingMatchRefused(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()

	resp, err := svc.CreateBrokerRegistration(ctx, CreateBrokerRegistrationRequest{Name: "pin-new-host"}, "original-owner")
	if err != nil {
		t.Fatalf("initial registration failed: %v", err)
	}
	before, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	beforeAutoProvide := before.AutoProvide

	_, err = svc.CreateBrokerRegistrationForAuthorizedNew(ctx, CreateBrokerRegistrationRequest{
		Name:        "pin-new-host",
		AutoProvide: !beforeAutoProvide,
	}, "late-arriving-caller", hostSAClaimVerdict{})
	if !errors.Is(err, ErrBrokerRegistrationAuthorizationStale) {
		t.Fatalf("expected ErrBrokerRegistrationAuthorizationStale, got: %v", err)
	}

	after, err := s.GetRuntimeBroker(ctx, resp.BrokerID)
	if err != nil {
		t.Fatalf("GetRuntimeBroker failed: %v", err)
	}
	if after.AutoProvide != beforeAutoProvide {
		t.Errorf("the existing broker must not be mutated by a call authorized only for a new registration")
	}
	if after.CreatedBy != "original-owner" {
		t.Errorf("the existing broker's owner must not change; got CreatedBy=%q", after.CreatedBy)
	}
}

// replaceSecretBroker creates a runtime broker row for the
// ReplaceBrokerSecret tests and returns its ID.
func replaceSecretBroker(t *testing.T, s store.Store) string {
	t.Helper()
	brokerID := uuid.New().String()
	require.NoError(t, s.CreateRuntimeBroker(context.Background(), &store.RuntimeBroker{
		ID: brokerID, Name: "replace-" + brokerID[:8], Slug: "replace-" + brokerID[:8], Status: store.BrokerStatusOnline,
		Created: time.Now(), Updated: time.Now(),
	}))
	return brokerID
}

// verifiesWith reports whether a request signed with the base64 secret
// secretB64 for brokerID passes ValidateBrokerSignature. A failure other
// than an invalid signature fails the test. Keys are never printed.
func verifiesWith(t *testing.T, svc *BrokerAuthService, brokerID, secretB64 string) bool {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(secretB64)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/runtime-brokers/"+brokerID, nil)
	require.NoError(t, (&apiclient.HMACAuth{BrokerID: brokerID, SecretKey: key}).ApplyAuth(req))
	_, err = svc.ValidateBrokerSignature(context.Background(), req)
	if err == nil {
		return true
	}
	require.ErrorIs(t, err, errBrokerAuthInvalidSignature, "a wrong key must fail only on the signature")
	return false
}

// assertNoKeyIn fails when text contains any of the keys, raw or base64.
// It reports only which key index leaked, never a key.
func assertNoKeyIn(t *testing.T, text string, keysB64 ...string) {
	t.Helper()
	for i, k := range keysB64 {
		raw, err := base64.StdEncoding.DecodeString(k)
		require.NoError(t, err)
		assert.False(t, strings.Contains(text, k), "key %d (base64) appears in the text", i)
		assert.False(t, strings.Contains(text, string(raw)), "key %d (raw) appears in the text", i)
	}
}

// replaceFailStore makes CreateBrokerSecret fail, inside and outside a
// transaction, and records the key it was asked to store.
type replaceFailStore struct {
	store.Store
	createErr error
	attempted *[]byte
}

func (f *replaceFailStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	return f.Store.WithTx(ctx, func(tx store.Store) error {
		return fn(&replaceFailStore{Store: tx, createErr: f.createErr, attempted: f.attempted})
	})
}

func (f *replaceFailStore) CreateBrokerSecret(ctx context.Context, secret *store.BrokerSecret) error {
	*f.attempted = append([]byte(nil), secret.SecretKey...)
	return f.createErr
}

// TestReplaceBrokerSecret_PriorStopsVerifying pins that after the
// replacement the prior secret is refused and the new one verifies.
func TestReplaceBrokerSecret_PriorStopsVerifying(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	brokerID := replaceSecretBroker(t, s)
	prior, err := svc.GenerateAndStoreSecret(ctx, brokerID)
	require.NoError(t, err)
	require.True(t, verifiesWith(t, svc, brokerID, prior), "control: the prior secret verifies before the replacement")

	fresh, err := svc.ReplaceBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.False(t, fresh == prior, "the replacement must be a new secret")
	assert.False(t, verifiesWith(t, svc, brokerID, prior), "the prior secret must stop verifying")
	assert.True(t, verifiesWith(t, svc, brokerID, fresh), "the new secret must verify")

	stored, err := s.GetBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.True(t, base64.StdEncoding.EncodeToString(stored.SecretKey) == fresh, "the stored secret is the returned one")
	assert.Equal(t, store.BrokerSecretStatusActive, stored.Status)
}

// TestReplaceBrokerSecret_EachCallFresh pins that every call gives a new
// secret and only the latest verifies.
func TestReplaceBrokerSecret_EachCallFresh(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	brokerID := replaceSecretBroker(t, s)

	first, err := svc.ReplaceBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	second, err := svc.ReplaceBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.False(t, first == second, "two replacements must give two secrets")
	assert.False(t, verifiesWith(t, svc, brokerID, first), "the first secret must stop verifying after the second")
	assert.True(t, verifiesWith(t, svc, brokerID, second), "the latest secret verifies")
}

// TestReplaceBrokerSecret_NoPriorSecret pins that a broker without a
// secret gets one of the configured length.
func TestReplaceBrokerSecret_NoPriorSecret(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	brokerID := replaceSecretBroker(t, s)

	fresh, err := svc.ReplaceBrokerSecret(context.Background(), brokerID)
	require.NoError(t, err)
	raw, err := base64.StdEncoding.DecodeString(fresh)
	require.NoError(t, err)
	assert.Len(t, raw, DefaultBrokerAuthConfig().SecretKeyLength)
	assert.True(t, verifiesWith(t, svc, brokerID, fresh), "the new secret verifies")
}

// TestReplaceBrokerSecret_RequiresBrokerID pins the keyless error for an
// empty broker ID.
func TestReplaceBrokerSecret_RequiresBrokerID(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	secretKey, err := svc.ReplaceBrokerSecret(context.Background(), "")
	require.Error(t, err)
	assert.Equal(t, "brokerId is required", err.Error())
	assert.Empty(t, secretKey)
}

// TestReplaceBrokerSecret_StoreErrorKeepsPrior pins that a failed store
// write rolls the whole replacement back: an error and no secret are
// returned, the prior secret is stored unchanged and still verifies, and
// neither key appears in the error.
func TestReplaceBrokerSecret_StoreErrorKeepsPrior(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	brokerID := replaceSecretBroker(t, s)
	prior, err := svc.GenerateAndStoreSecret(ctx, brokerID)
	require.NoError(t, err)

	var attempted []byte
	insertErr := errors.New("injected insert failure")
	failing := NewBrokerAuthService(DefaultBrokerAuthConfig(), &replaceFailStore{Store: s, createErr: insertErr, attempted: &attempted})
	t.Cleanup(failing.Close)

	secretKey, err := failing.ReplaceBrokerSecret(ctx, brokerID)
	require.ErrorIs(t, err, insertErr)
	assert.Empty(t, secretKey, "no secret is returned when the replacement fails")
	require.NotEmpty(t, attempted, "control: the replacement reached the insert")
	assertNoKeyIn(t, err.Error(), prior, base64.StdEncoding.EncodeToString(attempted))

	stored, err := s.GetBrokerSecret(ctx, brokerID)
	require.NoError(t, err, "the prior secret must still be stored")
	assert.True(t, base64.StdEncoding.EncodeToString(stored.SecretKey) == prior, "the prior secret must be unchanged")
	assert.True(t, verifiesWith(t, svc, brokerID, prior), "the prior secret must still verify")
}

// TestGenerateAndStoreSecret_ReturnsStoredSecretUnchanged pins the legacy
// behaviour the in-process callers rely on: with a stored secret,
// GenerateAndStoreSecret returns it and leaves the stored row as it was.
func TestGenerateAndStoreSecret_ReturnsStoredSecretUnchanged(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	brokerID := replaceSecretBroker(t, s)
	first, err := svc.GenerateAndStoreSecret(ctx, brokerID)
	require.NoError(t, err)
	before, err := s.GetBrokerSecret(ctx, brokerID)
	require.NoError(t, err)

	again, err := svc.GenerateAndStoreSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.True(t, again == first, "the stored secret is returned")
	after, err := s.GetBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(before.SecretKey, after.SecretKey), "the stored secret is unchanged")
	assert.True(t, verifiesWith(t, svc, brokerID, first), "the stored secret still verifies")
}

// TestEnsureEmbeddedBrokerSecret_MintsWhenAbsentAndReusesActive verifies that
// EnsureEmbeddedBrokerSecret mints a 256-bit active secret on cold start and
// reuses it unchanged on subsequent activations.
func TestEnsureEmbeddedBrokerSecret_MintsWhenAbsentAndReusesActive(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	brokerID := replaceSecretBroker(t, s)

	first, err := svc.EnsureEmbeddedBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	raw, err := base64.StdEncoding.DecodeString(first)
	require.NoError(t, err)
	assert.Len(t, raw, DefaultBrokerAuthConfig().SecretKeyLength)
	assert.True(t, verifiesWith(t, svc, brokerID, first))

	second, err := svc.EnsureEmbeddedBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.Equal(t, first, second, "active embedded broker secret must be reused")
	assert.True(t, verifiesWith(t, svc, brokerID, second))
}

// TestEnsureEmbeddedBrokerSecret_ConcurrentColdStartRace verifies that when
// CreateBrokerSecret loses a cold-start race with store.ErrAlreadyExists,
// EnsureEmbeddedBrokerSecret re-reads once and returns the winning active secret.
func TestEnsureEmbeddedBrokerSecret_ConcurrentColdStartRace(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	brokerID := replaceSecretBroker(t, s)

	winnerKey := []byte("winning-cold-start-secret-32byte")
	require.NoError(t, s.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: winnerKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now(),
		Status:    store.BrokerSecretStatusActive,
	}))

	// Hide the winning secret on the first GetBrokerSecret call so
	// EnsureEmbeddedBrokerSecret proceeds to CreateBrokerSecret and hits the
	// real store's store.ErrAlreadyExists path before re-reading the winner.
	firstGetDone := false
	raceStore := &hubstorefakes.HookStore{
		Store: s,
		OnGetBrokerSecret: func(ctx context.Context, id string) (*store.BrokerSecret, error) {
			if !firstGetDone {
				firstGetDone = true
				return nil, store.ErrNotFound
			}
			return s.GetBrokerSecret(ctx, id)
		},
	}
	racer := NewBrokerAuthService(DefaultBrokerAuthConfig(), raceStore)
	t.Cleanup(racer.Close)

	got, err := racer.EnsureEmbeddedBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.Equal(t, base64.StdEncoding.EncodeToString(winnerKey), got)
	assert.True(t, verifiesWith(t, svc, brokerID, got))
}

// TestEnsureEmbeddedBrokerSecret_ReplacesInactiveSecret verifies that a
// non-active stored secret is never reused and is replaced with a fresh active
// secret.
func TestEnsureEmbeddedBrokerSecret_ReplacesInactiveSecret(t *testing.T) {
	svc, s := setupTestBrokerAuthService(t)
	ctx := context.Background()
	brokerID := replaceSecretBroker(t, s)

	revokedKey := []byte("revoked-embedded-secret-32-bytes")
	require.NoError(t, s.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID:  brokerID,
		SecretKey: revokedKey,
		Algorithm: store.BrokerSecretAlgorithmHMACSHA256,
		CreatedAt: time.Now(),
		Status:    store.BrokerSecretStatusRevoked,
	}))
	revokedB64 := base64.StdEncoding.EncodeToString(revokedKey)

	fresh, err := svc.EnsureEmbeddedBrokerSecret(ctx, brokerID)
	require.NoError(t, err)
	assert.NotEqual(t, revokedB64, fresh)
	assert.False(t, verifiesWith(t, svc, brokerID, revokedB64))
	assert.True(t, verifiesWith(t, svc, brokerID, fresh))
}

// TestEnsureEmbeddedBrokerSecret_RequiresBrokerID pins the error for an empty
// broker ID.
func TestEnsureEmbeddedBrokerSecret_RequiresBrokerID(t *testing.T) {
	svc, _ := setupTestBrokerAuthService(t)
	secretKey, err := svc.EnsureEmbeddedBrokerSecret(context.Background(), "")
	require.Error(t, err)
	assert.Equal(t, "brokerId is required", err.Error())
	assert.Empty(t, secretKey)
}
