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

package artifactapps

import (
	"context"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

// AppReferenceDeliveryVersion is the wire version for Runtime Broker app
// reference deliveries (design.md §Runtime Broker delivery #3).
const AppReferenceDeliveryVersion = 1

// AppReferenceDelivery carries the exact typed fields for a claimed interactive
// artifact app request reference sent from the Hub to a Runtime Broker.
// It carries opaque identifiers only — never user input, viewer IDs, or chat
// message IDs.
type AppReferenceDelivery struct {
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

// DeliveryOutcomeKind classifies the typed result of a reference delivery
// attempt across the Runtime Broker / Conduit boundary.
type DeliveryOutcomeKind string

const (
	// DeliveryAccepted means the broker/harness acknowledged injection of the
	// opaque reference (advances claimed -> sent). It never means the agent has
	// produced a typed answer.
	DeliveryAccepted DeliveryOutcomeKind = "accepted"

	// DeliveryDeferred means a proven pre-send active hold, unavailable route,
	// missing session, or not-ready response deferred the head without charging
	// an attempt.
	DeliveryDeferred DeliveryOutcomeKind = "deferred"

	// DeliveryAmbiguous means a post-send timeout or partial outcome; charges
	// one attempt under bounded same-delivery-ID recovery (1s/4s, max 3).
	DeliveryAmbiguous DeliveryOutcomeKind = "ambiguous"

	// DeliveryPermanentFailure means a definitely stopped/deleted target agent
	// or non-retryable refusal; fails accepted work without waking the agent.
	DeliveryPermanentFailure DeliveryOutcomeKind = "permanent_failure"
)

// DeliveryOutcome is the typed reply returned by AppReferenceTransport.
type DeliveryOutcome struct {
	Kind       DeliveryOutcomeKind
	RetryAfter time.Duration
	ErrorCode  string
}

// TargetPlacement summarizes the live placement, readiness, negotiated
// capability, and hold state of an owning agent prior to claiming work.
type TargetPlacement struct {
	AgentID    string
	ProjectID  string
	RunID      string
	BrokerID   string
	Running    bool
	Compatible bool
	Held       bool
	RetryAfter time.Duration
}

// AppReferenceTransport is the clean broker-dispatch interface seam that
// Slice 2 implements for Runtime Broker + Conduit no-exec delivery.
type AppReferenceTransport interface {
	// ResolveTarget inspects the owning agent's live placement, running state,
	// negotiated artifact_app_reference_v1 capability, and active delivery or
	// governance holds. Must never hold a database transaction across I/O.
	ResolveTarget(ctx context.Context, projectID, agentID string) (TargetPlacement, error)

	// DispatchReference sends the opaque app reference to the Runtime Broker
	// within the caller's bounded context (10s). Must never create a messages
	// row, wake a stopped agent, fall back from Conduit to exec, or log private
	// input/result content.
	DispatchReference(ctx context.Context, ref AppReferenceDelivery) (DeliveryOutcome, error)
}

// AppReferenceBrokerClient is the optional broker-client interface implemented
// by Hub broker transports (HTTP, control-channel, and HybridBrokerClient) to
// dispatch typed POST /api/v1/agents/{agent}/app-reference calls without
// mutating RuntimeBrokerClient.
type AppReferenceBrokerClient interface {
	DispatchArtifactAppReference(ctx context.Context, brokerID, brokerEndpoint, agentSlug string, ref AppReferenceDelivery) (DeliveryOutcome, error)
}

// DecodeBrokerAppReferenceOutcome maps an HTTP status and typed {outcome} body
// from POST /api/v1/agents/{agent}/app-reference to a DeliveryOutcome.
func DecodeBrokerAppReferenceOutcome(statusCode int, body []byte) (DeliveryOutcome, error) {
	resp, err := agentcontrol.DecodeAppReferenceResponse(body)
	valid := err == nil && resp.Outcome != ""

	if statusCode == http.StatusOK && valid && resp.Outcome == agentcontrol.AppOutcomeAccepted {
		return DeliveryOutcome{Kind: DeliveryAccepted}, nil
	}
	if valid {
		switch resp.Outcome {
		case agentcontrol.AppOutcomeInFlight, agentcontrol.AppOutcomeBusy:
			return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: 1 * time.Second}, nil
		case agentcontrol.AppOutcomeNotReady, agentcontrol.AppOutcomeDeferred:
			return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
		case agentcontrol.AppOutcomePermanentFailure:
			return DeliveryOutcome{Kind: DeliveryPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
		case agentcontrol.AppOutcomeInvalid:
			if statusCode == http.StatusNotFound || statusCode == http.StatusGone {
				return DeliveryOutcome{Kind: DeliveryPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
			}
			return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
		case agentcontrol.AppOutcomeAmbiguous:
			return DeliveryOutcome{Kind: DeliveryAmbiguous}, nil
		}
	}
	// An older broker without the app-reference route answers plain 404 with
	// no typed {outcome} body: treat as pre-send unavailable (deferred).
	if statusCode == http.StatusNotFound && !valid {
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: 5 * time.Second}, nil
	}
	if statusCode == http.StatusServiceUnavailable {
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: 2 * time.Second}, nil
	}
	return DeliveryOutcome{Kind: DeliveryAmbiguous}, nil
}

// UnconfiguredTransport is the fail-closed default AppReferenceTransport used
// before a Runtime Broker transport is wired.
type UnconfiguredTransport struct{}

// ResolveTarget reports the target as not yet compatible with app reference delivery.
func (UnconfiguredTransport) ResolveTarget(_ context.Context, projectID, agentID string) (TargetPlacement, error) {
	return TargetPlacement{
		AgentID:    agentID,
		ProjectID:  projectID,
		Running:    true,
		Compatible: false,
		Held:       false,
		RetryAfter: 5 * time.Second,
	}, nil
}

// DispatchReference defers delivery without charging an attempt.
func (UnconfiguredTransport) DispatchReference(_ context.Context, _ AppReferenceDelivery) (DeliveryOutcome, error) {
	return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: 5 * time.Second}, nil
}
