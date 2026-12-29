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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// thirdPartyStopDispatchTimeout bounds the background delivery of one
// third-party stop/suspend creator notification (matching
// haltedDispatchTimeout).
const thirdPartyStopDispatchTimeout = 5 * time.Minute

// thirdPartyReasonMaxRunes caps the optional caller-supplied reason included
// in a third-party stop/suspend notification.
const thirdPartyReasonMaxRunes = 200

// AgentLifecycleStopRequest is the optional JSON body for the "stop",
// "suspend", and "stop-all" lifecycle actions.
type AgentLifecycleStopRequest struct {
	Reason string `json:"reason,omitempty"`
	Force  bool   `json:"force,omitempty"`
}

type lifecycleStopReasonKey struct{}
type lifecycleSuspendForceKey struct{}
type lifecycleSuspendForcedKey struct{}

func withLifecycleStopReason(ctx context.Context, reason string) context.Context {
	if reason == "" {
		return ctx
	}
	return context.WithValue(ctx, lifecycleStopReasonKey{}, reason)
}

func lifecycleStopReasonFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if reason, ok := ctx.Value(lifecycleStopReasonKey{}).(string); ok {
		return reason
	}
	return ""
}

// withLifecycleSuspendForce records that the HTTP suspend caller set force=true.
func withLifecycleSuspendForce(ctx context.Context) context.Context {
	return context.WithValue(ctx, lifecycleSuspendForceKey{}, true)
}

func lifecycleSuspendForceFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(lifecycleSuspendForceKey{}).(bool)
	return v
}

// withLifecycleSuspendForced records that a suspend actually overrode an active
// never-suspend policy so downstream status events and notifications carry
// forced=true.
func withLifecycleSuspendForced(ctx context.Context) context.Context {
	return context.WithValue(ctx, lifecycleSuspendForcedKey{}, true)
}

func lifecycleSuspendForcedFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(lifecycleSuspendForcedKey{}).(bool)
	return v
}

// parseLifecycleStopRequest extracts the optional stop/suspend request body.
// Missing, empty, or unreadable bodies return a zero value.
func parseLifecycleStopRequest(r *http.Request) AgentLifecycleStopRequest {
	if r == nil || r.Body == nil || r.ContentLength == 0 {
		return AgentLifecycleStopRequest{}
	}
	var req AgentLifecycleStopRequest
	if err := readJSON(r, &req); err != nil {
		return AgentLifecycleStopRequest{}
	}
	return req
}

// parseLifecycleStopReason extracts an optional reason from a stop, suspend,
// or stop-all request body. Missing, empty, or unreadable bodies return "".
func parseLifecycleStopReason(r *http.Request) string {
	return parseLifecycleStopRequest(r).Reason
}

// isRealThirdPartyLifecycleTransition reports whether applying action to an
// agent that was in prevPhase (with prevSuspendReason) represents a real state
// transition worth emitting a third-party creator notice for (ptone/scion#8695).
//
// Re-stopping an already-stopped agent and re-suspending an already
// user-suspended agent are no-ops and return false. Stopping a suspended agent
// (suspended -> stopped) and converting a hub auto-suspension to a user
// suspension are real transitions and return true.
func isRealThirdPartyLifecycleTransition(prevPhase, prevSuspendReason, action string) bool {
	switch action {
	case api.AgentActionStop:
		return prevPhase != string(state.PhaseStopped)
	case api.AgentActionSuspend:
		return prevPhase != string(state.PhaseSuspended) || state.SuspendReason(prevSuspendReason).AutoWakes()
	default:
		return false
	}
}

// notifyThirdPartyLifecycleAction notifies an agent's creator when a third
// party (an authenticated actor other than the creator and other than the
// agent itself) stops or suspends the agent (ptone/scion#8683).
//
// Auto-suspend, platform halts, and other hub-initiated actions carry no
// request identity on ctx and are skipped automatically. Creator-initiated and
// self-initiated actions are also skipped.
//
// The notification row is persisted synchronously before returning so that the
// subsequent PublishAgentStatus event's NotificationDispatcher.handleEvent
// sees the stored notification on the creator's matching subscription (if any)
// and deduplicates against it instead of emitting a second generic notice.
// Delivery to the creator (broker retry for agent creators, SSE/inbox/channels
// for user creators) runs in a detached background goroutine so a slow or
// unreachable subscriber never holds up the HTTP response.
func (s *Server) notifyThirdPartyLifecycleAction(ctx context.Context, agent *store.Agent, action, reason string) {
	if s == nil || ctx == nil || agent == nil || agent.ID == "" || agent.CreatedBy == "" {
		return
	}
	if action != api.AgentActionStop && action != api.AgentActionSuspend {
		return
	}
	logger := s.lifecycleLogger()
	_ = runBestEffortCleanupStep(ctx, finalizationTimeout, logger,
		"notify_third_party_lifecycle", "Recovered panic preparing third-party lifecycle notification",
		[]any{"agent_id", agent.ID, "action", action},
		func(persistCtx context.Context) error {
			identity := GetIdentityFromContext(persistCtx)
			if identity == nil || identity.ID() == "" {
				return nil
			}
			// Skip creator-initiated and self-initiated actions.
			if identity.ID() == agent.CreatedBy || identity.ID() == agent.ID {
				return nil
			}

			s.mu.RLock()
			nd := s.notificationDispatcher
			s.mu.RUnlock()
			if nd == nil {
				return nil
			}

			phase := string(state.PhaseStopped)
			status := "STOPPED"
			if action == api.AgentActionSuspend {
				phase = string(state.PhaseSuspended)
				status = "SUSPENDED"
			}

			now := time.Now().UTC()

			// Only attach the third-party notification to an existing creator
			// subscription when the subsequent PublishAgentStatus event will compute
			// the same notification status. When a stopped agent retains a terminal
			// activity (such as limits_exceeded or crashed), handleEvent computes that
			// terminal activity rather than STOPPED; storing a STOPPED row on a
			// subscription matching both would overwrite GetLastNotification and cause
			// handleEvent to re-fire a stale terminal notice. Using the creator-fallback
			// subscription delivers the third-party notice while leaving the real
			// subscription's deduplication history intact (ptone/scion#8695).
			postWriteStatus := notificationEventStatus(agentStatusEvent(agent, now))
			matchExistingSub := strings.EqualFold(postWriteStatus, status)

			sub := nd.resolveThirdPartyCreatorSubscription(persistCtx, agent, status, matchExistingSub)
			if sub == nil {
				return nil
			}

			actorLabel := s.thirdPartyActorLabel(persistCtx, identity)
			message := thirdPartyLifecycleMessage(agent.Slug, action, actorLabel, now, reason)
			evt := AgentStatusEvent{
				AgentID:   agent.ID,
				ProjectID: agent.ProjectID,
				Phase:     phase,
				Forced:    lifecycleSuspendForcedFromContext(persistCtx),
			}

			notif := nd.storeNotification(persistCtx, sub, evt, message)
			if notif == nil {
				return nil
			}

			subCopy := *sub
			agentSnapshot := *agent
			s.thirdPartyStopDispatches.Add(1)
			go func() {
				defer s.thirdPartyStopDispatches.Done()
				_ = runBestEffortCleanupStep(ctx, thirdPartyStopDispatchTimeout, logger,
					"dispatch_third_party_lifecycle_notification", "third-party lifecycle notification panicked",
					[]any{"agent_id", agentSnapshot.ID, "action", action},
					func(dctx context.Context) error {
						nd.dispatchStoredNotification(dctx, &subCopy, notif, &agentSnapshot)
						return nil
					})
			}()
			return nil
		})
}

// resolveAgentPrincipalSubscriber resolves principalID as a user first, then
// as a live, non-deleted, non-self agent in the same project as agent.
func (nd *NotificationDispatcher) resolveAgentPrincipalSubscriber(ctx context.Context, agent *store.Agent, principalID string) (subscriberType, subscriberID string, ok bool) {
	if agent == nil || principalID == "" {
		return "", "", false
	}
	_, err := nd.store.GetUser(ctx, principalID)
	switch {
	case err == nil:
		return store.SubscriberTypeUser, principalID, true
	case !errors.Is(err, store.ErrNotFound):
		nd.log.Warn("Failed to look up agent principal as user for notification fallback",
			"agent_id", agent.ID, "principal_id", principalID, "error", err)
		return "", "", false
	default:
		principalAgent, gerr := nd.store.GetAgent(ctx, principalID)
		if gerr != nil || principalAgent == nil || !principalAgent.DeletedAt.IsZero() ||
			principalAgent.ProjectID != agent.ProjectID || principalAgent.ID == agent.ID {
			nd.log.Debug("Agent principal is not a live same-project agent; fallback skipped",
				"agent_id", agent.ID, "principal_id", principalID, "error", gerr)
			return "", "", false
		}
		return store.SubscriberTypeAgent, principalAgent.Slug, true
	}
}

// resolveSessionStallOwnerSubscription resolves a synthetic creator/owner
// fallback subscription for a session-start timeout STALLED notification
// (design §5.1, §7). It tries agent.CreatedBy first and falls back to
// agent.OwnerID if CreatedBy is empty or cannot be resolved to a user or a
// live same-project agent.
func (nd *NotificationDispatcher) resolveSessionStallOwnerSubscription(ctx context.Context, agent *store.Agent) *store.NotificationSubscription {
	if agent == nil {
		return nil
	}
	var subscriberType, subscriberID string
	var ok bool
	if agent.CreatedBy != "" {
		subscriberType, subscriberID, ok = nd.resolveAgentPrincipalSubscriber(ctx, agent, agent.CreatedBy)
	}
	if !ok && agent.OwnerID != "" && agent.OwnerID != agent.CreatedBy {
		subscriberType, subscriberID, ok = nd.resolveAgentPrincipalSubscriber(ctx, agent, agent.OwnerID)
	}
	if !ok {
		return nil
	}
	return &store.NotificationSubscription{
		ID:                store.CreatorFallbackSubscriptionID,
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           agent.ID,
		ProjectID:         agent.ProjectID,
		SubscriberType:    subscriberType,
		SubscriberID:      subscriberID,
		TriggerActivities: []string{strings.ToUpper(string(state.ActivityStalled))},
	}
}

// resolveThirdPartyCreatorSubscription resolves the notification subscription
// to use when notifying agent's creator of a third-party stop/suspend.
//
// When matchExistingSub is true and the creator already has an agent-scoped or
// project-scoped subscription matching status, that subscription is returned
// (checked in the same agent-before-project order as handleEvent so handleEvent
// deduplicates against the stored row). Otherwise a synthetic creator-fallback
// subscription (store.CreatorFallbackSubscriptionID) is returned. Returns nil
// if the creator cannot be resolved to a user or a live agent in the same
// project.
func (nd *NotificationDispatcher) resolveThirdPartyCreatorSubscription(ctx context.Context, agent *store.Agent, status string, matchExistingSub bool) *store.NotificationSubscription {
	subscriberType, subscriberID, ok := nd.resolveAgentPrincipalSubscriber(ctx, agent, agent.CreatedBy)
	if !ok {
		return nil
	}

	if matchExistingSub {
		agentSubs, err := nd.store.GetNotificationSubscriptions(ctx, agent.ID)
		if err != nil {
			nd.log.Warn("Failed to get agent notification subscriptions for third-party lifecycle notice",
				"agent_id", agent.ID, "error", err)
			agentSubs = nil
		}
		projectSubs, err := nd.store.GetNotificationSubscriptionsByProjectScope(ctx, agent.ProjectID)
		if err != nil {
			nd.log.Warn("Failed to get project notification subscriptions for third-party lifecycle notice",
				"project_id", agent.ProjectID, "error", err)
			projectSubs = nil
		}

		allSubs := append(agentSubs, projectSubs...)
		for i := range allSubs {
			sub := &allSubs[i]
			if sub.SubscriberType == subscriberType && sub.SubscriberID == subscriberID && sub.MatchesActivity(status) {
				matched := *sub
				return &matched
			}
		}
	}

	return &store.NotificationSubscription{
		ID:                store.CreatorFallbackSubscriptionID,
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           agent.ID,
		ProjectID:         agent.ProjectID,
		SubscriberType:    subscriberType,
		SubscriberID:      subscriberID,
		TriggerActivities: []string{strings.ToUpper(status)},
	}
}

// thirdPartyActorLabel formats a readable, single-line label for the actor who
// stopped or suspended an agent.
func (s *Server) thirdPartyActorLabel(ctx context.Context, identity Identity) string {
	switch ident := identity.(type) {
	case UserIdentity:
		name := sanitizeNoticeLabel(ident.DisplayName())
		email := sanitizeNoticeLabel(ident.Email())
		if name == "" && email == "" && s.store != nil {
			if u, err := s.store.GetUser(ctx, ident.ID()); err == nil && u != nil {
				name = sanitizeNoticeLabel(u.DisplayName)
				email = sanitizeNoticeLabel(u.Email)
			}
		}
		switch {
		case name != "" && email != "" && !strings.EqualFold(name, email):
			return fmt.Sprintf("%s (%s)", name, email)
		case name != "":
			return name
		case email != "":
			return email
		default:
			return "user:" + ident.ID()
		}
	case AgentIdentity:
		if s.store != nil {
			if actorAgent, err := s.store.GetAgent(ctx, ident.ID()); err == nil && actorAgent != nil && actorAgent.Slug != "" {
				return "agent:" + sanitizeNoticeLabel(actorAgent.Slug)
			}
		}
		return "agent:" + ident.ID()
	default:
		kind := sanitizeNoticeLabel(identity.Type())
		if kind != "" {
			return kind + ":" + identity.ID()
		}
		return identity.ID()
	}
}

// thirdPartyLifecycleMessage formats the creator notification for a
// third-party stop or suspend, naming the action, actor, UTC time, and any
// reason given.
func thirdPartyLifecycleMessage(agentSlug, action, actorLabel string, at time.Time, reason string) string {
	actionWord := "stopped"
	if action == api.AgentActionSuspend {
		actionWord = "suspended"
	}
	msg := fmt.Sprintf("%s was %s by %s at %s", agentSlug, actionWord, actorLabel, at.UTC().Format(time.RFC3339))
	if cleanReason := cleanNoticeText(reason, thirdPartyReasonMaxRunes); cleanReason != "" {
		msg += ": " + cleanReason
	}
	return msg
}
