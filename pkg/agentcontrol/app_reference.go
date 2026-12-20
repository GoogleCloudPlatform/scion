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

package agentcontrol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
)

// RouteDeliverAppReference is the dedicated fixed control RPC route for
// delivering an interactive artifact app request reference to an agent over
// Conduit (ptone/scion#12159, design.md §Runtime Broker delivery #4, #6).
const RouteDeliverAppReference = "deliver-app-reference"

// AppReferenceVersion is the only accepted schema version for app reference
// broker requests, broker->hub callbacks, and agent control RPCs.
const AppReferenceVersion = 1

// MaxAppReferenceRequestBytes bounds POST /api/v1/agents/{agent}/app-reference,
// POST /api/v1/runtime-brokers/{brokerID}/agents/{agentID}/deliver-app-reference,
// and /v1/control/deliver-app-reference request bodies at 4 KiB.
const MaxAppReferenceRequestBytes = 4 * 1024

// AppReferenceReplayTTL is the minimum replay-cache retention window on the
// agent side, covering the 5-minute app request deadline plus skew margin.
const AppReferenceReplayTTL = 6 * time.Minute

// AppReferenceHubTimeout bounds the Hub -> Agent deliver-app-reference RPC.
const AppReferenceHubTimeout = 10 * time.Second

// AppReferenceBrokerTimeout bounds the Broker -> Hub deliver-app-reference callback.
const AppReferenceBrokerTimeout = 12 * time.Second

// Field names reported in *FieldError for app-reference validation.
const (
	FieldProjectID  = "project_id"
	FieldAgentID    = "agent_id"
	FieldArtifactID = "artifact_id"
	FieldRequestID  = "request_id"
	FieldLeaseID    = "lease_id"
	FieldExpiresAt  = "expires_at"
)

// Typed outcomes in an AppReferenceResponse ({outcome} only).
const (
	AppOutcomeAccepted         = "accepted"
	AppOutcomeDeferred         = "deferred"
	AppOutcomeNotReady         = "not_ready"
	AppOutcomeBusy             = "busy"
	AppOutcomeInFlight         = "in_flight"
	AppOutcomeAmbiguous        = "ambiguous"
	AppOutcomeInvalid          = "invalid"
	AppOutcomePermanentFailure = "permanent_failure"
)

var canonicalUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidCanonicalUUID reports whether s is a canonical lowercase 36-char UUID.
func ValidCanonicalUUID(s string) bool {
	return canonicalUUIDPattern.MatchString(s)
}

// BrokerAppReferenceRequest is the exact JSON schema for both:
//   - Hub -> Runtime Broker POST /api/v1/agents/{agent}/app-reference
//   - Runtime Broker -> Hub POST /api/v1/runtime-brokers/{brokerID}/agents/{agentID}/deliver-app-reference
//
// It carries opaque identifiers and expiry only; unknown or mixed fields
// (text, keys, message_id, URLs, operation, route selectors) are rejected.
type BrokerAppReferenceRequest struct {
	V          int       `json:"v"`
	ProjectID  string    `json:"project_id"`
	AgentID    string    `json:"agent_id"`
	RunID      string    `json:"run_id"`
	ArtifactID string    `json:"artifact_id"`
	RequestID  string    `json:"request_id"`
	DeliveryID string    `json:"delivery_id"`
	LeaseID    string    `json:"lease_id"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// DecodeBrokerAppReferenceRequest decodes body strictly (<= 4 KiB, no unknown
// fields, single JSON object). Call Validate afterward.
func DecodeBrokerAppReferenceRequest(body []byte) (*BrokerAppReferenceRequest, error) {
	if len(body) > MaxAppReferenceRequestBytes {
		return nil, &SizeError{Field: FieldBody}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var r BrokerAppReferenceRequest
	if err := dec.Decode(&r); err != nil {
		return nil, &FieldError{Field: FieldBody}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, &FieldError{Field: FieldBody}
	}
	return &r, nil
}

// Validate checks every required field of BrokerAppReferenceRequest.
func (r *BrokerAppReferenceRequest) Validate() error {
	if r == nil {
		return &FieldError{Field: FieldBody}
	}
	if r.V != AppReferenceVersion {
		return &FieldError{Field: FieldV}
	}
	if !ValidID(r.ProjectID) {
		return &FieldError{Field: FieldProjectID}
	}
	if !ValidID(r.AgentID) {
		return &FieldError{Field: FieldAgentID}
	}
	if !ValidID(r.RunID) {
		return &FieldError{Field: FieldRunID}
	}
	if !ValidCanonicalUUID(r.ArtifactID) {
		return &FieldError{Field: FieldArtifactID}
	}
	if !ValidCanonicalUUID(r.RequestID) {
		return &FieldError{Field: FieldRequestID}
	}
	if !ValidID(r.DeliveryID) {
		return &FieldError{Field: FieldDeliveryID}
	}
	if !ValidID(r.LeaseID) {
		return &FieldError{Field: FieldLeaseID}
	}
	if r.ExpiresAt.IsZero() {
		return &FieldError{Field: FieldExpiresAt}
	}
	return nil
}

// DeliverAppReferenceRequest is the exact Hub -> Agent control RPC payload for
// /v1/control/deliver-app-reference. No lease or viewer fields enter the harness.
type DeliverAppReferenceRequest struct {
	V              int    `json:"v"`
	BrokerID       string `json:"broker_id"`
	RunID          string `json:"run_id"`
	ArtifactID     string `json:"artifact_id"`
	RequestID      string `json:"request_id"`
	DeliveryID     string `json:"delivery_id"`
	NotAfterUnixMS int64  `json:"not_after_unix_ms"`
}

// DecodeDeliverAppReferenceRequest decodes body strictly (<= 4 KiB, no unknown
// fields, single JSON object). Call Validate afterward.
func DecodeDeliverAppReferenceRequest(body []byte) (*DeliverAppReferenceRequest, error) {
	if len(body) > MaxAppReferenceRequestBytes {
		return nil, &SizeError{Field: FieldBody}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var r DeliverAppReferenceRequest
	if err := dec.Decode(&r); err != nil {
		return nil, &FieldError{Field: FieldBody}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, &FieldError{Field: FieldBody}
	}
	return &r, nil
}

// Validate checks every required field of DeliverAppReferenceRequest.
func (r *DeliverAppReferenceRequest) Validate() error {
	if r == nil {
		return &FieldError{Field: FieldBody}
	}
	if r.V != AppReferenceVersion {
		return &FieldError{Field: FieldV}
	}
	if !ValidID(r.BrokerID) {
		return &FieldError{Field: FieldBrokerID}
	}
	if !ValidID(r.RunID) {
		return &FieldError{Field: FieldRunID}
	}
	if !ValidCanonicalUUID(r.ArtifactID) {
		return &FieldError{Field: FieldArtifactID}
	}
	if !ValidCanonicalUUID(r.RequestID) {
		return &FieldError{Field: FieldRequestID}
	}
	if !ValidID(r.DeliveryID) {
		return &FieldError{Field: FieldDeliveryID}
	}
	if r.NotAfterUnixMS <= 0 {
		return &FieldError{Field: FieldNotAfter}
	}
	return nil
}

// AppReferenceResponse is the typed {outcome}-only reply across the broker,
// Hub callback, and agent control RPC boundaries.
type AppReferenceResponse struct {
	Outcome string `json:"outcome"`
}

// DecodeAppReferenceResponse strictly decodes an {outcome}-only reply.
func DecodeAppReferenceResponse(body []byte) (AppReferenceResponse, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var r AppReferenceResponse
	if err := dec.Decode(&r); err != nil {
		return AppReferenceResponse{}, fmt.Errorf("deliver-app-reference: malformed answer: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return AppReferenceResponse{}, errors.New("deliver-app-reference: trailing data in answer")
	}
	if r.Outcome == "" {
		return AppReferenceResponse{}, errors.New("deliver-app-reference: answer has no outcome")
	}
	return r, nil
}

// RenderAppReferenceInstruction renders the single fixed nonurgent instruction
// injected locally into the agent harness. It contains ONLY the two validated
// canonical UUIDs and the fetch command — no user input, viewer ID, lease ID,
// or arbitrary text.
func RenderAppReferenceInstruction(artifactID, requestID string) (string, error) {
	if !ValidCanonicalUUID(artifactID) {
		return "", &FieldError{Field: FieldArtifactID}
	}
	if !ValidCanonicalUUID(requestID) {
		return "", &FieldError{Field: FieldRequestID}
	}
	return fmt.Sprintf("Interactive artifact app request pending. Fetch with: scion artifact app get %s %s", artifactID, requestID), nil
}
