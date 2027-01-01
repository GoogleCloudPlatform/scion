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

// Package delegate implements the user-owned personal live-agent delegate
// principal, outbound delegate-to-agent messaging, and containerless durable
// reply delivery (ptone/scion#12181).
package delegate

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// ErrDispatcherUnavailable is returned by DispatchToAgent when no agent
// message dispatcher is configured on the Hub.
var ErrDispatcherUnavailable = errors.New("agent message dispatcher unavailable")

// PrincipalKind is the canonical principal kind string for personal delegates.
const PrincipalKind = "delegate"

// Principal represents a containerless, user-owned personal live-agent
// delegate. It is a dedicated concrete type that intentionally implements
// neither principal.UserIdentity nor principal.AgentIdentity so it can never
// alias interactive user shortcuts, super-admin bypasses, or agent self-access
// exemptions.
type Principal struct {
	DelegateID  string
	OwnerUserID string
	Kind        string
}

// Address returns the canonical wire address ("delegate:<id>").
func (p Principal) Address() string {
	return PrincipalKind + ":" + p.DelegateID
}

// ReplyWakeEvent is the content-free wake-up signal published strictly to the
// owning user's delegate event subject after a reply row is durably persisted.
// Protected message body is intentionally omitted so clients fetch through the
// live-rechecked presentation endpoint.
type ReplyWakeEvent struct {
	ReplyID         string `json:"replyId"`
	DelegateID      string `json:"delegateId"`
	ConversationID  string `json:"conversationId"`
	MessageID       string `json:"messageId"`
	SenderAgentID   string `json:"senderAgentId"`
	SenderAgentSlug string `json:"senderAgentSlug"`
}

// ReplyStateChangedEvent is the content-free fan-out signal published to the
// owning user's delegate reply_state subject after durable reply mutations
// (dismiss, bulk dismiss, first completion, clear played).
const (
	ReplyStateChangeDismissed     = "dismissed"
	ReplyStateChangeBulkDismissed = "bulk_dismissed"
	ReplyStateChangeCompleted     = "completed"
	ReplyStateChangePlayedCleared = "played_cleared"
)

type ReplyStateChangedEvent struct {
	DelegateID              string   `json:"delegate_id"`
	Revision                int64    `json:"revision"`
	Kind                    string   `json:"kind"`
	DismissedMessageIDs     []string `json:"dismissed_message_ids,omitempty"`
	CompletedMessageIDs     []string `json:"completed_message_ids,omitempty"`
	ClearedPlayedMessageIDs []string `json:"cleared_played_message_ids,omitempty"`
}

// ProjectListScope describes the caller's authorized scope for listing
// projects, resolved from the Hub's existing "project.list" authorization
// policy.
type ProjectListScope struct {
	All                bool
	None               bool
	AuthorizedIDs      []string
	ExcludedProjectIDs []string
}

// Deps bridges pkg/hub/delegate to *hub.Server capabilities without importing
// pkg/hub. Implemented solely by delegateDeps in pkg/hub/deps_delegate.go.
type Deps interface {
	Store() store.Store
	ExperimentEnabled(name string) bool
	CallerIdentity(ctx context.Context) principal.Identity
	RequireSessionCredential(w http.ResponseWriter, ctx context.Context) bool
	AllowHumanSend(w http.ResponseWriter, ownerUserID string) bool
	AllowHumanSendCheck(ownerUserID string) bool
	AuthorizeCallerToAgent(ctx context.Context, caller principal.Identity, target *store.Agent) (bool, string)
	AuthorizeOwnerStandingForAgent(ctx context.Context, owner *store.User, target *store.Agent) (bool, string)
	ResolveProjectListScope(ctx context.Context, caller principal.Identity) (ProjectListScope, error)
	DispatchToAgent(ctx context.Context, storeMsg *store.Message, target *store.Agent, msg *messages.StructuredMessage) error
	RecordAudit(ctx context.Context, ownerUserID, delegateID, action, targetType, targetID string, details map[string]any)
	PublishReplyWake(ownerUserID string, evt ReplyWakeEvent)
	PublishReplyStateChanged(ownerUserID string, evt ReplyStateChangedEvent)
	ResolveAuthorizedSourceRef(ctx context.Context, caller principal.Identity, liveMsg *store.Message) (*sourceref.View, bool)
}

// Handlers serves the Phase 1 personal delegate HTTP API.
type Handlers struct {
	deps             Deps
	agentPageSize    int
	maxAgentScanRows int
	fallbackCounters recall.FallbackCounters
	nowFn            func() time.Time
}

// NewHandlers constructs Handlers backed by deps.
func NewHandlers(deps Deps) *Handlers {
	return &Handlers{deps: deps}
}
