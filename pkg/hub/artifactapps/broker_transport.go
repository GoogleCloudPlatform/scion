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
	"errors"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// BrokerTransportDeps supplies the Hub seams for BrokerTransport without
// importing pkg/hub.
type BrokerTransportDeps struct {
	PrepareAppDispatch func(ctx context.Context, agentID, projectID string) (store.PrepareAppDispatchResult, error)
	GetAgent           func(ctx context.Context, agentID string) (*store.Agent, error)
	GetBroker          func(ctx context.Context, brokerID string) (*store.RuntimeBroker, error)
	IsShellAgent       func(agent *store.Agent) bool
	// PrepareMarkedDispatch runs the shared pre-dispatch checks extracted from
	// dispatchMarkedAgentMessage (shell-agent refusal + MarkAgentDelivery /
	// AutoSuspendingReason). permanent=true indicates a non-retryable stopped,
	// idle-suspending, or shell target.
	PrepareMarkedDispatch func(ctx context.Context, agent *store.Agent) (permanent bool, err error)
	// ConduitSessionCompatible verifies that Conduit delivery is enabled and
	// the agent's current Conduit session advertises deliver-app-reference.
	ConduitSessionCompatible func(ctx context.Context, agent *store.Agent) bool
	// IsAutoWaking reports whether a Hub background auto-wake is currently in
	// flight for agentID. While true, non-running targets defer without
	// charging an attempt or failing with agent_unavailable.
	IsAutoWaking func(ctx context.Context, agentID string) bool
	// BrokerClient dispatches POST /api/v1/agents/{agent}/app-reference via
	// HybridBrokerClient (control-channel or authenticated HTTP, yielding on
	// forward-only replicas).
	BrokerClient func() AppReferenceBrokerClient
}

// BrokerTransport implements AppReferenceTransport over the Hub's
// PrepareAppDispatch seam, MarkAgentDelivery seam, capability checks, and
// HybridBrokerClient.
type BrokerTransport struct {
	deps BrokerTransportDeps
}

var _ AppReferenceTransport = (*BrokerTransport)(nil)

// NewBrokerTransport builds a BrokerTransport from deps.
func NewBrokerTransport(deps BrokerTransportDeps) *BrokerTransport {
	return &BrokerTransport{deps: deps}
}

// ResolveTarget inspects live placement, running state, active holds,
// negotiated artifact_app_reference_v1 Runtime Broker capability, and
// compatible agent Conduit tooling without holding a transaction across I/O.
func (t *BrokerTransport) ResolveTarget(ctx context.Context, projectID, agentID string) (TargetPlacement, error) {
	if t == nil || t.deps.PrepareAppDispatch == nil {
		return TargetPlacement{AgentID: agentID, ProjectID: projectID, Running: false, Compatible: false}, nil
	}
	prep, err := t.deps.PrepareAppDispatch(ctx, agentID, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return TargetPlacement{AgentID: agentID, ProjectID: projectID, Running: false, Compatible: false}, nil
		}
		return TargetPlacement{}, err
	}

	out := TargetPlacement{
		AgentID:    prep.AgentID,
		ProjectID:  prep.ProjectID,
		RunID:      prep.RunID,
		BrokerID:   prep.RuntimeBrokerID,
		Running:    prep.Running,
		Held:       prep.Held || !prep.Ready,
		RetryAfter: defaultDeferBackoff,
	}
	if !prep.Running {
		if t.deps.IsAutoWaking != nil && t.deps.IsAutoWaking(ctx, agentID) {
			out.Running = true
			out.Held = true
			return out, nil
		}
		return out, nil
	}

	agent, err := t.deps.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			out.Running = false
			return out, nil
		}
		return TargetPlacement{}, err
	}
	if t.deps.IsShellAgent != nil && t.deps.IsShellAgent(agent) {
		out.Compatible = false
		return out, nil
	}

	if prep.RuntimeBrokerID == "" || t.deps.GetBroker == nil {
		out.Compatible = false
		return out, nil
	}
	broker, err := t.deps.GetBroker(ctx, prep.RuntimeBrokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			out.Compatible = false
			return out, nil
		}
		return TargetPlacement{}, err
	}
	if broker.Capabilities == nil || !broker.Capabilities.ArtifactAppReferenceV1 {
		out.Compatible = false
		return out, nil
	}
	if t.deps.ConduitSessionCompatible != nil && !t.deps.ConduitSessionCompatible(ctx, agent) {
		out.Compatible = false
		return out, nil
	}

	out.Compatible = true
	return out, nil
}

// DispatchReference rechecks holds, MarkAgentDelivery, shell-agent refusal,
// broker capability, and dispatches via HybridBrokerClient without waking,
// interrupting, logging private content, or queuing cross-node broker_dispatch.
func (t *BrokerTransport) DispatchReference(ctx context.Context, ref AppReferenceDelivery) (DeliveryOutcome, error) {
	if t == nil || t.deps.PrepareAppDispatch == nil || t.deps.GetAgent == nil || t.deps.GetBroker == nil {
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
	}

	prep, err := t.deps.PrepareAppDispatch(ctx, ref.AgentID, ref.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return DeliveryOutcome{Kind: DeliveryPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
		}
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
	}
	if !prep.Running {
		if t.deps.IsAutoWaking != nil && t.deps.IsAutoWaking(ctx, ref.AgentID) {
			return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
		}
		return DeliveryOutcome{Kind: DeliveryPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
	}
	if prep.Held || !prep.Ready {
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
	}
	if prep.RunID != ref.RunID || prep.RuntimeBrokerID == "" {
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
	}

	agent, err := t.deps.GetAgent(ctx, ref.AgentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return DeliveryOutcome{Kind: DeliveryPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
		}
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
	}
	if t.deps.PrepareMarkedDispatch != nil {
		permanent, merr := t.deps.PrepareMarkedDispatch(ctx, agent)
		if merr != nil {
			if permanent {
				return DeliveryOutcome{Kind: DeliveryPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
			}
			return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
		}
	}
	if agent.RunID != ref.RunID || agent.RuntimeBrokerID != prep.RuntimeBrokerID {
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
	}

	broker, err := t.deps.GetBroker(ctx, prep.RuntimeBrokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return DeliveryOutcome{Kind: DeliveryPermanentFailure, ErrorCode: artifacts.AppErrorAgentUnavailable}, nil
		}
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
	}
	if broker.Capabilities == nil || !broker.Capabilities.ArtifactAppReferenceV1 {
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: 5 * time.Second}, nil
	}

	var client AppReferenceBrokerClient
	if t.deps.BrokerClient != nil {
		client = t.deps.BrokerClient()
	}
	if client == nil {
		return DeliveryOutcome{Kind: DeliveryDeferred, RetryAfter: defaultDeferBackoff}, nil
	}

	slug := agent.Slug
	if slug == "" {
		slug = agent.ID
	}
	return client.DispatchArtifactAppReference(ctx, broker.ID, broker.Endpoint, slug, ref)
}
