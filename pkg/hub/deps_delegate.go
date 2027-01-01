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
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// delegateDeps implements hubdelegate.Deps as a live view over *Server.
type delegateDeps struct {
	s *Server
}

var _ hubdelegate.Deps = delegateDeps{}

func (d delegateDeps) Store() store.Store { return d.s.store }

func (d delegateDeps) ExperimentEnabled(name string) bool { return d.s.experimentEnabled(name) }

func (d delegateDeps) CallerIdentity(ctx context.Context) principal.Identity {
	return GetIdentityFromContext(ctx)
}

func (d delegateDeps) RequireSessionCredential(w http.ResponseWriter, ctx context.Context) bool {
	_, ok := d.s.requireSessionCredentialFor(w, ctx, authzop.ReasonInteractiveState)
	return ok
}

func (d delegateDeps) AllowHumanSend(w http.ResponseWriter, ownerUserID string) bool {
	return d.s.allowChatSend(w, ownerUserID, chatSenderHuman)
}

func (d delegateDeps) AllowHumanSendCheck(ownerUserID string) bool {
	if d.s == nil || d.s.chatSendLimiter == nil {
		return true
	}
	return d.s.chatSendLimiter.Allow(ownerUserID, chatSenderHuman).Allowed
}

func (d delegateDeps) AuthorizeCallerToAgent(ctx context.Context, caller principal.Identity, target *store.Agent) (bool, string) {
	svc := d.s.authorizeSvc()
	return svc.AuthorizeUserToAgent(ctx, caller, target)
}

func (d delegateDeps) AuthorizeOwnerStandingForAgent(ctx context.Context, owner *store.User, target *store.Agent) (bool, string) {
	if owner == nil || owner.Status != store.UserStatusActive {
		return false, "delegate owner is not active"
	}
	if target == nil || !target.DeletedAt.IsZero() {
		return false, "target agent unavailable"
	}
	if target.MessageMode == store.MessageModeNone {
		return false, "target agent message_mode is none"
	}
	// Used exclusively on the agent-to-delegate reply path (where the HTTP
	// caller in ctx is the replying agent, not the owner user). Outbound
	// delegate sends and reply presentation/ack always pass the caller's live
	// Identity verbatim through AuthorizeCallerToAgent.
	ownerIdent := NewAuthenticatedUser(owner.ID, owner.Email, owner.DisplayName, owner.Role, "")
	svc := d.s.authorizeSvc()
	return svc.AuthorizeUserToAgent(ctx, ownerIdent, target)
}

func (d delegateDeps) ResolveProjectListScope(ctx context.Context, caller principal.Identity) (hubdelegate.ProjectListScope, error) {
	if caller == nil || d.s == nil || d.s.authzService == nil {
		return hubdelegate.ProjectListScope{}, errors.New("authorization service unavailable")
	}
	res, err := d.s.authzService.ResolveListScopes(ctx, caller, "project.list")
	if err != nil {
		return hubdelegate.ProjectListScope{}, err
	}
	if res.Scopes.IsNone() {
		return hubdelegate.ProjectListScope{None: true}, nil
	}
	out := hubdelegate.ProjectListScope{
		All: res.Scopes.IsAll(),
	}
	if !out.All {
		out.AuthorizedIDs = canonicalizeStringSlice(res.Scopes.ProjectIDs())
	}
	if len(res.ExcludedProjectIDs) > 0 {
		out.ExcludedProjectIDs = canonicalizeStringSlice(append([]string{}, res.ExcludedProjectIDs...))
	}
	return out, nil
}

func (d delegateDeps) DispatchToAgent(ctx context.Context, storeMsg *store.Message, target *store.Agent, msg *messages.StructuredMessage) error {
	if d.s.dispatcher == nil {
		return hubdelegate.ErrDispatcherUnavailable
	}
	_, err := d.s.holdOrDispatch(ctx, target, storeMsg.ID, storeMsg, func() error {
		return dispatchWithBrokerRetry(
			withDispatchMessageID(ctx, storeMsg.ID),
			d.s.deliveryMarker(),
			nil,
			d.s.dispatcher,
			target,
			msg.Msg,
			false,
			msg,
		)
	})
	return err
}

func (d delegateDeps) RecordAudit(ctx context.Context, ownerUserID, delegateID, action, targetType, targetID string, details map[string]any) {
	if d.s.store == nil {
		return
	}
	summary := ""
	if len(details) > 0 {
		if raw, err := json.Marshal(details); err == nil {
			summary = string(raw)
		}
	}
	rec := &store.MutationAuditRecord{
		MutationType: action,
		TargetType:   targetType,
		TargetID:     targetID,
		AfterSummary: summary,
		ExecutorKind: hubdelegate.PrincipalKind,
		ExecutorID:   delegateID,
		Timestamp:    time.Now().UTC(),
	}
	auditActorFromContext(ctx).ApplyActor(rec)
	if rec.ActorPrincipalKind == "" {
		rec.ActorPrincipalKind = "user"
		rec.ActorPrincipalID = ownerUserID
	}
	if err := d.s.store.CreateMutationAudit(ctx, rec); err != nil {
		slog.Warn("failed to record delegate mutation audit", "action", action, "delegate_id", delegateID, "error", err)
	}
}

func (d delegateDeps) PublishReplyWake(ownerUserID string, evt hubdelegate.ReplyWakeEvent) {
	if d.s.events == nil || ownerUserID == "" {
		return
	}
	d.s.events.PublishRaw("user."+ownerUserID+".delegate.reply", evt)
}

func (d delegateDeps) PublishReplyStateChanged(ownerUserID string, evt hubdelegate.ReplyStateChangedEvent) {
	if d.s.events == nil || ownerUserID == "" {
		return
	}
	d.s.events.PublishRaw("user."+ownerUserID+".delegate.reply_state", evt)
}

func (d delegateDeps) ResolveAuthorizedSourceRef(ctx context.Context, caller principal.Identity, liveMsg *store.Message) (*sourceref.View, bool) {
	if caller == nil {
		return nil, false
	}
	return resolveAuthorizedSourceRef(ctx, d.s, caller, liveMsg)
}

func (s *Server) ensureDelegateInitialized() {
	s.delegateOnce.Do(func() {
		if s.delegateHandlers == nil {
			s.delegateHandlers = hubdelegate.NewHandlers(delegateDeps{s})
		}
	})
}

func (s *Server) delegateArea() *hubdelegate.Handlers {
	s.ensureDelegateInitialized()
	return s.delegateHandlers
}

func (s *Server) handleDelegateGet(w http.ResponseWriter, r *http.Request) {
	s.delegateArea().HandleGetDelegate(w, r)
}

func (s *Server) handleDelegateMessages(w http.ResponseWriter, r *http.Request) {
	s.delegateArea().HandleSendMessage(w, r)
}

func (s *Server) handleDelegateReplies(w http.ResponseWriter, r *http.Request) {
	s.delegateArea().HandleListReplies(w, r)
}

func (s *Server) handleDelegateInteractions(w http.ResponseWriter, r *http.Request) {
	s.delegateArea().HandleListInteractions(w, r)
}

func (s *Server) handleDelegateReplySubroute(w http.ResponseWriter, r *http.Request) {
	s.delegateArea().HandleReplySubroute(w, r)
}

func (s *Server) handleDelegateSource(w http.ResponseWriter, r *http.Request) {
	s.delegateArea().HandleGetSource(w, r)
}
