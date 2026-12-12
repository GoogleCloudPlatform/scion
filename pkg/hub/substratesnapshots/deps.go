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

package substratesnapshots

import (
	"context"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SnapshotTagRequest is the JSON request body for
// POST /api/v1/agents/{id}/snapshot-tag and
// POST /api/v1/projects/{projectId}/agents/{id}/snapshot-tag.
type SnapshotTagRequest struct {
	Name      string `json:"name"`
	Published bool   `json:"published,omitempty"`
	Force     bool   `json:"force,omitempty"`
}

// RevertAgentRequest is the optional JSON request body for
// POST /api/v1/agents/{id}/revert and
// POST /api/v1/projects/{projectId}/agents/{id}/revert.
type RevertAgentRequest struct {
	Force bool `json:"force,omitempty"`
}

// SnapshotTagInfo describes a created Agent Substrate snapshot Tag.
type SnapshotTagInfo struct {
	Atespace  string `json:"atespace"`
	Name      string `json:"name"`
	Published bool   `json:"published"`
	Template  string `json:"template,omitempty"`
	State     string `json:"state,omitempty"`
}

// SnapshotTagResponse is the JSON response returned by the Hub snapshot-tag
// endpoint.
type SnapshotTagResponse struct {
	Agent *store.Agent     `json:"agent"`
	Tag   *SnapshotTagInfo `json:"tag"`
}

// RevertAgentResponse is the JSON response returned by the Hub revert endpoint.
type RevertAgentResponse struct {
	Agent    *store.Agent `json:"agent"`
	Reverted bool         `json:"reverted"`
}

// Dispatcher dispatches snapshot-tag and in-place revert operations to an
// agent's assigned runtime broker.
type Dispatcher interface {
	DispatchAgentSnapshotTag(ctx context.Context, agent *store.Agent, req SnapshotTagRequest) (*SnapshotTagInfo, error)
	DispatchAgentRevert(ctx context.Context, agent *store.Agent) error
}

// Deps is everything the Hub Substrate snapshot-tag and revert endpoints need
// from *hub.Server. Package hub implements it with a live view over *Server.
type Deps interface {
	ExperimentEnabled(name string) bool
	AuthorizePublishedSnapshotTag(ctx context.Context) bool

	GetAgent(ctx context.Context, id string) (*store.Agent, error)
	DeleteStopNoop(agent *store.Agent) bool
	ReincarnationInFlight(agent *store.Agent) bool
	IsManagedAgentRuntime(runtime string) bool

	WithLifecycleSuspendForce(ctx context.Context) context.Context
	NeverSuspendOverride(ctx context.Context, agent *store.Agent) (context.Context, bool, error)
	WriteNeverSuspendError(w http.ResponseWriter, agentID string, err error) bool

	CheckPinnedPlacementBroker(ctx context.Context, w http.ResponseWriter, agent *store.Agent) bool
	CheckBrokerAvailability(w http.ResponseWriter, r *http.Request, agent *store.Agent) bool

	HasDispatcher() bool
	SnapshotDispatcher() Dispatcher
	RequireRuntimeBrokerAssigned(agent *store.Agent) error

	DetachStopContext(ctx context.Context, w http.ResponseWriter) (context.Context, context.CancelFunc)
	BeginLifecycleOp(agentID string) func()
	SwapRunIntent(ctx context.Context, agent *store.Agent, intent store.RunIntent) (store.RunIntent, time.Time, error)
	SyncDispatch(ctx context.Context, fn func(context.Context) error) error
	RevertSnapshotRunIntent(ctx context.Context, agentID string, intentAt time.Time, priorIntent store.RunIntent)
	ReleaseSupersededClaim(ctx context.Context, agentID, supersedes string, intentAt time.Time)

	FinalizeSuspendedAfterSnapshotOp(ctx context.Context, agent *store.Agent, stopRunID, opName, preActionPhase, preActionSuspendReason, preActionActivity string, forced bool) error
	WriteSnapshotDispatchError(w http.ResponseWriter, agent *store.Agent, opName string, err error)
	RedactAgentForResponse(ctx context.Context, agent *store.Agent) store.Agent
}
