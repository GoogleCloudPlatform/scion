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

package hub

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	mutationTypeConversationDefaultAgentChange = "conversation_default_agent_change"
	defaultAgentSystemActorAgentDeleted        = "agent_deleted"
	defaultAgentSystemActorHub                 = "hub"
)

type topicEventActor struct {
	Kind string
	ID   string
}

type topicEventActorContextKey struct{}

// withTopicEventActor attaches an explicit actor (such as a system actor for
// clear-on-agent-delete) to ctx for TopicEvent publication, overriding any
// ambient caller identity on ctx.
func withTopicEventActor(ctx context.Context, kind, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, topicEventActorContextKey{}, topicEventActor{
		Kind: kind,
		ID:   id,
	})
}

// topicEventActorFromContext extracts the actor to include on a live
// TopicEvent: an explicit override attached via withTopicEventActor takes
// precedence over the request's authenticated identity.
func topicEventActorFromContext(ctx context.Context) topicEventActor {
	if ctx == nil {
		return topicEventActor{}
	}
	if actor, ok := ctx.Value(topicEventActorContextKey{}).(topicEventActor); ok {
		return actor
	}
	if identity := GetIdentityFromContext(ctx); identity != nil {
		return topicEventActor{
			Kind: identity.Type(),
			ID:   identity.ID(),
		}
	}
	return topicEventActor{}
}

type conversationDefaultAgentAuditParams struct {
	ConversationID    string
	TopicID           string
	ProjectID         string
	OldDefaultAgent   string
	OldDefaultAgentID string
	NewDefaultAgent   string
	NewDefaultAgentID string
	ActorKind         string
	ActorID           string
	Reason            string
}

type conversationDefaultAgentAuditSummary struct {
	DefaultAgent   string `json:"default_agent"`
	DefaultAgentID string `json:"default_agent_id,omitempty"`
	TopicID        string `json:"topic_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
	ProjectID      string `json:"project_id,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// auditConversationDefaultAgentChange persists a mutation_audits record
// capturing who changed a conversation's default agent, when, and the old and
// new values. No-op changes (old == new) are skipped.
func (s *Server) auditConversationDefaultAgentChange(ctx context.Context, p conversationDefaultAgentAuditParams) {
	if p.OldDefaultAgent == p.NewDefaultAgent && p.OldDefaultAgentID == p.NewDefaultAgentID {
		return
	}

	targetType := "conversation"
	targetID := p.ConversationID
	if targetID == "" {
		targetType = "topic"
		targetID = p.TopicID
	}
	if targetID == "" {
		return
	}

	beforeJSON, err := json.Marshal(conversationDefaultAgentAuditSummary{
		DefaultAgent:   p.OldDefaultAgent,
		DefaultAgentID: p.OldDefaultAgentID,
		TopicID:        p.TopicID,
		ConversationID: p.ConversationID,
		ProjectID:      p.ProjectID,
	})
	if err != nil {
		slog.WarnContext(ctx, "failed to marshal default-agent audit before summary", "target_id", targetID, "error", err)
	}
	afterJSON, err := json.Marshal(conversationDefaultAgentAuditSummary{
		DefaultAgent:   p.NewDefaultAgent,
		DefaultAgentID: p.NewDefaultAgentID,
		TopicID:        p.TopicID,
		ConversationID: p.ConversationID,
		ProjectID:      p.ProjectID,
		Reason:         p.Reason,
	})
	if err != nil {
		slog.WarnContext(ctx, "failed to marshal default-agent audit after summary", "target_id", targetID, "error", err)
	}

	rec := &store.MutationAuditRecord{
		MutationType:  mutationTypeConversationDefaultAgentChange,
		TargetType:    targetType,
		TargetID:      targetID,
		BeforeSummary: string(beforeJSON),
		AfterSummary:  string(afterJSON),
	}
	if p.ActorKind != "" || p.ActorID != "" {
		rec.ActorPrincipalKind = p.ActorKind
		rec.ActorPrincipalID = p.ActorID
	} else if GetIdentityFromContext(ctx) == nil {
		rec.ActorPrincipalKind = "system"
		rec.ActorPrincipalID = defaultAgentSystemActorHub
	}

	s.emitMutationAuditSync(ctx, rec)
}
