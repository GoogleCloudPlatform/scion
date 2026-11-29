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
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestSelfDelivery_AgentDM_SkipsEnforceShadowAndProvider verifies that an agent
// sending a DM to itself (via E3a outbound or E3b inbound) skips message-policy
// evaluation entirely — zero enforce/shadow evaluations, zero provider calls,
// zero decision rows — while incrementing the operator counter and preserving
// standing, authorization, and rate checks (CLI-SH §3.7, ptone/scion#9950).
func TestSelfDelivery_AgentDM_SkipsEnforceShadowAndProvider(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	otelMetrics, err := NewOTelMessagePolicyMetrics(mp)
	require.NoError(t, err)
	f.srv.SetMessagePolicyMetrics(otelMetrics)

	var providerCalls atomic.Int32
	mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-self-dm", sliceBS1Handler(&providerCalls, true))

	rule := mpgGroupBinaryRule("ts-self-dm", "Always flag as violation.")
	// Enforce policy matching agent_dm (always rejects if evaluated).
	require.NoError(t, f.s.CreateMessagePolicy(ctx, &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "self-dm-enforce",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
		ViolationRule: `judgment_flags.asks_choice || true`,
		SystemOneRule: rule,
		SystemOneRefs: []string{"ts-self-dm"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
		RejectReason:  "blocked-by-enforce",
	}))
	// Shadow policy matching agent_dm (would call provider and write shadow row if evaluated).
	require.NoError(t, f.s.CreateMessagePolicy(ctx, &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "self-dm-shadow",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
		ViolationRule: `judgment_flags.asks_choice || true`,
		SystemOneRule: rule,
		SystemOneRefs: []string{"ts-self-dm"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}))

	// 1. E3a outbound self-DM.
	sliceBResetDispatcher(f.dispatcher)
	selfConv, err := messaging.ResolveOrCreateDMConversation(ctx, f.s, f.s, f.srv.messageLog,
		"agent", f.sender.ID, "agent", f.sender.ID)
	require.NoError(t, err)
	rrE3a := f.sendOutbound(t, OutboundMessageRequest{
		ConversationRef: "conv:" + selfConv.ConversationID,
		Msg:             "self note via E3a",
		Type:            messages.TypeInstruction,
	})
	require.Equal(t, http.StatusOK, rrE3a.Code, rrE3a.Body.String())
	assert.Len(t, f.dispatcher.getCalls(), 1, "E3a self-DM must be delivered")

	// 2. E3b inbound self-DM.
	sliceBResetDispatcher(f.dispatcher)
	rrE3b := sliceBSendE3b(t, f, f.sender, f.sender, map[string]any{
		"message": "self note via E3b",
	})
	require.Equal(t, http.StatusOK, rrE3b.Code, rrE3b.Body.String())
	assert.Len(t, f.dispatcher.getCalls(), 1, "E3b self-DM must be delivered")

	// Drain any shadow queue to prove no shadow job was enqueued for the self units.
	f.srv.stopMessagePolicyGate(ctx)

	assert.Equal(t, int32(0), providerCalls.Load(), "self-DM must make zero provider calls")
	assert.Equal(t, int64(2), f.srv.messagePolicySelfExemptions.Load(), "operator counter must record both self-DM exemptions")

	decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
	}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	assert.Empty(t, decs.Items, "self-DM must write zero policy decision rows (enforce or shadow)")

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	assert.Equal(t, int64(0), mpgSumInt64Metric(t, rm, "scion.message_policy.evaluations"))
	assert.Equal(t, int64(2), mpgSumInt64Metric(t, rm, "scion.message_policy.self_delivery_exemptions"))

	// 3. Rate limit check is preserved for self-DM.
	f.srv.chatSendLimiter = newChatSendLimiterWithRates(map[chatSenderClass]float64{
		chatSenderAgent: 1,
	}, time.Now)
	require.True(t, f.srv.chatSendLimiter.Allow(f.sender.ID, chatSenderAgent).Allowed)
	sliceBResetDispatcher(f.dispatcher)
	rrRateLimited := sliceBSendE3b(t, f, f.sender, f.sender, map[string]any{
		"message": "self note while rate limited",
	})
	require.Equal(t, http.StatusTooManyRequests, rrRateLimited.Code, rrRateLimited.Body.String())
	assert.Empty(t, f.dispatcher.getCalls())
	assert.Equal(t, int64(2), f.srv.messagePolicySelfExemptions.Load(), "rate-limited self-DM must not increment self-exemption counter")
	f.srv.chatSendLimiter = newChatSendLimiter()

	// 4. Standing check is preserved for self-DM: a held agent cannot message itself.
	_, err = f.s.CreateAgentHolds(ctx, []*store.AgentHold{{
		AgentID:           f.sender.ID,
		ProjectID:         f.project.ID,
		Cause:             store.AgentHoldCauseOwnerAccessEnded,
		RootPrincipalType: store.AgentHoldRootUser,
		RootPrincipalID:   f.alice.ID,
		Trigger:           store.MembershipLossTriggerMemberRemove,
		ActorKind:         "system",
		ActorID:           "hub",
		CorrelationID:     "test-self-standing",
	}})
	require.NoError(t, err)
	sliceBResetDispatcher(f.dispatcher)
	rrHeld := sliceBSendE3b(t, f, f.sender, f.sender, map[string]any{
		"message": "self note while held",
	})
	require.Equal(t, http.StatusForbidden, rrHeld.Code, rrHeld.Body.String())
	assert.Empty(t, f.dispatcher.getCalls())
	assert.Equal(t, int64(2), f.srv.messagePolicySelfExemptions.Load(), "denied standing must not increment self-exemption counter")
}

// TestSelfDelivery_AgentDM_WithMentionCopies verifies that when a self-DM
// mentions another agent, ONLY the self origin unit is skipped: the mention
// copy unit is still evaluated (and a disallowed copy rejects the whole send
// with 422, zero persistence, zero dispatch, and zero decision rows for self).
func TestSelfDelivery_AgentDM_WithMentionCopies(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)
	other := sliceBMakeAgent(t, f, "self-copy-other")

	var providerCalls atomic.Int32
	var rejectCopy atomic.Bool
	rejectCopy.Store(true)
	mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-self-copy", func(w http.ResponseWriter, r *http.Request) {
		sliceBS1Handler(&providerCalls, rejectCopy.Load())(w, r)
	})

	rule := mpgGroupBinaryRule("ts-self-copy", "Does message violate policy?")
	// Policy covers BOTH agent_dm and mention_delivery.
	require.NoError(t, f.s.CreateMessagePolicy(ctx, &store.MessagePolicy{
		ProjectID: f.project.ID,
		Name:      "self-and-copy-policy",
		Enabled:   true,
		Mode:      store.MessagePolicyModeEnforce,
		Scope: store.MessagePolicyScope{
			Surfaces: []string{
				store.MessagePolicySurfaceAgentDM,
				store.MessagePolicySurfaceMentionDelivery,
			},
		},
		ViolationRule: `judgment_flags.asks_choice`,
		SystemOneRule: rule,
		SystemOneRefs: []string{"ts-self-copy"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
		RejectReason:  "copy-disallowed",
	}))

	// Case 1: Mention copy is disallowed -> whole send rejected with 422.
	sliceBResetDispatcher(f.dispatcher)
	rrReject := sliceBSendE3b(t, f, f.sender, f.sender, map[string]any{
		"message": "note to self cc @" + other.Slug,
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrReject.Code, rrReject.Body.String())
	assert.Empty(t, f.dispatcher.getCalls(), "disallowed copy must reject whole send with zero dispatches")
	assert.Equal(t, int32(1), providerCalls.Load(), "provider must be called ONLY for the copy unit, not the self unit")
	assert.Equal(t, int64(1), f.srv.messagePolicySelfExemptions.Load())

	decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
	}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	require.Len(t, decs.Items, 1, "only the copy unit must produce a decision row")
	assert.Equal(t, store.MessagePolicySurfaceMentionDelivery, decs.Items[0].Surface)
	assert.Equal(t, other.ID, decs.Items[0].RecipientID)
	assert.Equal(t, store.MessagePolicyActionRejected, decs.Items[0].Action)

	msgs, err := f.s.ListMessages(ctx, store.MessageFilter{RecipientID: f.sender.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, msgs.Items, "rejected whole send must not persist self message")

	// Case 2: Mention copy is allowed -> self DM and copy both delivered, copy admission minted.
	rejectCopy.Store(false)
	sliceBResetDispatcher(f.dispatcher)
	rrAllow := sliceBSendE3b(t, f, f.sender, f.sender, map[string]any{
		"message": "clean note to self cc @" + other.Slug,
	})
	require.Equal(t, http.StatusOK, rrAllow.Code, rrAllow.Body.String())
	assert.Len(t, f.dispatcher.getCalls(), 2, "both self DM and allowed mention copy must be delivered")
	assert.Equal(t, int32(2), providerCalls.Load(), "provider called once more for the copy unit only")
	assert.Equal(t, int64(2), f.srv.messagePolicySelfExemptions.Load())

	decs, err = f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
	}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	require.Len(t, decs.Items, 2, "still zero decision rows for the self origin unit")
	for _, d := range decs.Items {
		assert.Equal(t, store.MessagePolicySurfaceMentionDelivery, d.Surface)
		assert.Equal(t, other.ID, d.RecipientID)
	}
}

// TestSelfDelivery_NegativeControls verifies that delegated credentials,
// same-owner/same-template sibling agents, group posts, default-agent wakes,
// and spoofed message attributes/thread_id are NEVER classified as self.
func TestSelfDelivery_NegativeControls(t *testing.T) {
	t.Run("delegated_credential_same_actor_never_self", func(t *testing.T) {
		ctx := context.Background()
		f := newMpgFixture(t, true)

		var providerCalls atomic.Int32
		mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-neg-del", sliceBS1Handler(&providerCalls, true))
		rule := mpgGroupBinaryRule("ts-neg-del", "Always flag.")
		require.NoError(t, f.s.CreateMessagePolicy(ctx, &store.MessagePolicy{
			ProjectID:     f.project.ID,
			Name:          "neg-delegated",
			Enabled:       true,
			Mode:          store.MessagePolicyModeEnforce,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
			ViolationRule: `judgment_flags.asks_choice`,
			SystemOneRule: rule,
			SystemOneRefs: []string{"ts-neg-del"},
			OnUncertain:   store.MessagePolicyOutcomeReject,
			OnFailed:      store.MessagePolicyOutcomeReject,
		}))

		delegated := &DelegatedAgentIdentity{
			agentID:           f.sender.ID,
			agentProjectID:    f.sender.ProjectID,
			authorizingUserID: f.alice.ID,
			grantID:           tid("neg-del-grant"),
		}
		_, rej := f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
			sender:                 f.sender,
			senderIdent:            delegated,
			requireActorCrossCheck: true,
			originSnap: h2FactSnapshot{
				surface:       messagepolicy.SurfaceAgentDM,
				projectID:     f.sender.ProjectID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "agent",
				recipientID:   f.sender.ID, // same agent ID, but delegated!
				recipientSlug: f.sender.Slug,
				msgType:       messages.TypeInstruction,
				introBody:     "delegated to self",
				msgBody:       "delegated to self",
				convKind:      "direct",
			},
		})
		require.NotNil(t, rej, "delegated credential targeting its own actor must NOT be exempt")
		assert.Equal(t, http.StatusUnprocessableEntity, rej.httpStatus)
		assert.Equal(t, int32(1), providerCalls.Load())
		assert.Equal(t, int64(0), f.srv.messagePolicySelfExemptions.Load())
	})

	t.Run("same_owner_and_template_sibling_agent_never_self", func(t *testing.T) {
		ctx := context.Background()
		f := newMpgFixture(t, true)
		f.sender.Template = "shared-template"
		require.NoError(t, f.s.UpdateAgent(ctx, f.sender))

		sibling := &store.Agent{
			ID:              tid("neg-sibling-agent"),
			Name:            "neg-sibling",
			Slug:            "neg-sibling",
			ProjectID:       f.project.ID,
			Phase:           "running",
			OwnerID:         f.sender.OwnerID,
			CreatedBy:       f.sender.CreatedBy,
			Template:        f.sender.Template,
			RuntimeBrokerID: f.sender.RuntimeBrokerID,
			MessageMode:     store.MessageModeProject,
			Ancestry:        f.sender.Ancestry,
		}
		require.NoError(t, f.s.CreateAgent(ctx, sibling))

		var providerCalls atomic.Int32
		mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-neg-sib", sliceBS1Handler(&providerCalls, true))
		rule := mpgGroupBinaryRule("ts-neg-sib", "Always flag.")
		require.NoError(t, f.s.CreateMessagePolicy(ctx, &store.MessagePolicy{
			ProjectID:     f.project.ID,
			Name:          "neg-sibling-policy",
			Enabled:       true,
			Mode:          store.MessagePolicyModeEnforce,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
			ViolationRule: `judgment_flags.asks_choice`,
			SystemOneRule: rule,
			SystemOneRefs: []string{"ts-neg-sib"},
			OnUncertain:   store.MessagePolicyOutcomeReject,
			OnFailed:      store.MessagePolicyOutcomeReject,
		}))

		rr := sliceBSendE3b(t, f, f.sender, sibling, map[string]any{
			"structured_message": map[string]any{
				"version":      messages.Version,
				"sender":       "agent:" + f.sender.Slug,
				"sender_id":    f.sender.ID,
				"recipient":    "agent:" + sibling.Slug,
				"recipient_id": sibling.ID,
				"msg":          "hello sibling",
				"type":         messages.TypeInstruction,
				"channel":      "native",
				"thread_id":    "dm:" + f.sender.ID + ":" + f.sender.ID,
				"metadata":     map[string]string{"self": "true", "recipient_id": f.sender.ID},
			},
		})
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
		assert.Equal(t, int32(1), providerCalls.Load())
		assert.Equal(t, int64(0), f.srv.messagePolicySelfExemptions.Load())
	})

	t.Run("self_send_with_group_conversation_id_never_self", func(t *testing.T) {
		ctx := context.Background()
		f := newMpgFixture(t, true)

		var providerCalls atomic.Int32
		mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-neg-grp-self", sliceBS1Handler(&providerCalls, true))
		rule := mpgGroupBinaryRule("ts-neg-grp-self", "Always flag.")
		require.NoError(t, f.s.CreateMessagePolicy(ctx, &store.MessagePolicy{
			ProjectID:     f.project.ID,
			Name:          "neg-group-self-dm",
			Enabled:       true,
			Mode:          store.MessagePolicyModeEnforce,
			Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
			ViolationRule: `judgment_flags.asks_choice`,
			SystemOneRule: rule,
			SystemOneRefs: []string{"ts-neg-grp-self"},
			OnUncertain:   store.MessagePolicyOutcomeReject,
			OnFailed:      store.MessagePolicyOutcomeReject,
			RejectReason:  "group-self-dm-blocked",
		}))

		// Self-endpoint POST with a group conversation_id must NOT be exempt:
		// ExecuteAgentDM receives convKind="group", so policy evaluates and rejects.
		sliceBResetDispatcher(f.dispatcher)
		rrGroup := sliceBSendE3b(t, f, f.sender, f.sender, map[string]any{
			"structured_message": map[string]any{
				"version":         messages.Version,
				"sender":          "agent:" + f.sender.Slug,
				"sender_id":       f.sender.ID,
				"recipient":       "agent:" + f.sender.Slug,
				"recipient_id":    f.sender.ID,
				"msg":             "attempting policy bypass into group",
				"type":            messages.TypeInstruction,
				"conversation_id": f.groupConv.ID,
			},
		})
		require.Equal(t, http.StatusUnprocessableEntity, rrGroup.Code, rrGroup.Body.String())
		assert.Empty(t, f.dispatcher.getCalls(), "rejected group-context self-send must not dispatch")
		assert.Equal(t, int32(1), providerCalls.Load(), "policy and provider must run for group conversation_id")
		assert.Equal(t, int64(0), f.srv.messagePolicySelfExemptions.Load(), "group-context self-send must not increment self-exemption counter")

		decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
			ProjectID: f.project.ID,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		require.Len(t, decs.Items, 1, "group-context self-send must write a rejected decision row")
		assert.Equal(t, store.MessagePolicySurfaceAgentDM, decs.Items[0].Surface)
		assert.Equal(t, store.MessagePolicyActionRejected, decs.Items[0].Action)

		// Control: the same send to the direct self conversation IS exempt.
		sliceBResetDispatcher(f.dispatcher)
		rrDirect := sliceBSendE3b(t, f, f.sender, f.sender, map[string]any{
			"message": "direct self note",
		})
		require.Equal(t, http.StatusOK, rrDirect.Code, rrDirect.Body.String())
		assert.Len(t, f.dispatcher.getCalls(), 1, "direct self-DM control must still be delivered")
		assert.Equal(t, int32(1), providerCalls.Load(), "direct self-DM control must make zero additional provider calls")
		assert.Equal(t, int64(1), f.srv.messagePolicySelfExemptions.Load(), "direct self-DM control must increment self-exemption counter")
	})

	t.Run("group_post_and_default_agent_wake_never_self", func(t *testing.T) {
		ctx := context.Background()
		f := newMpgFixture(t, true)
		defaultAgent := sliceBMakeAgent(t, f, "neg-def-wake")

		require.NoError(t, f.s.CreateMessagePolicy(ctx, &store.MessagePolicy{
			ProjectID: f.project.ID,
			Name:      "neg-group-and-wake",
			Enabled:   true,
			Mode:      store.MessagePolicyModeEnforce,
			Scope: store.MessagePolicyScope{
				Surfaces: []string{
					store.MessagePolicySurfaceAgentToConversation,
					store.MessagePolicySurfaceMentionDelivery,
				},
			},
			ViolationRule: `true`,
			OnFailed:      store.MessagePolicyOutcomeReject,
		}))

		// Group post origin + default-agent wake copy unit: neither is self.
		_, rej := f.srv.evaluateOriginMessagePolicies(ctx, originPolicyEvalInput{
			sender:                 f.sender,
			senderIdent:            sliceBSendAgentIdent(f.sender),
			requireActorCrossCheck: true,
			originSnap: h2FactSnapshot{
				surface:       messagepolicy.SurfaceAgentToConversation,
				projectID:     f.project.ID,
				senderID:      f.sender.ID,
				senderSlug:    f.sender.Slug,
				recipientKind: "conversation",
				recipientID:   "conv-group-1",
				msgType:       messages.TypeInstruction,
				introBody:     "group post",
				msgBody:       "group post",
				convKind:      "group",
				convID:        "conv-group-1",
			},
			copyTargets: []resolvedCopyTarget{{Agent: defaultAgent}},
			copyBody:    "group post",
		})
		require.NotNil(t, rej, "group post and default-agent wake must NOT be exempt")
		assert.Equal(t, http.StatusUnprocessableEntity, rej.httpStatus)
		assert.Equal(t, int64(0), f.srv.messagePolicySelfExemptions.Load())
	})
}

// TestSelfDelivery_ScheduledMessages verifies that scheduled self-delivery is
// classified strictly via the schedule's RECORDED principal (never scheduler
// identity or foreign principals).
func TestSelfDelivery_ScheduledMessages(t *testing.T) {
	ctx := context.Background()
	f := newSchedMsg(t, "sd-sched")
	setServerExperimentDefault(t, f.srv, experiments.MessagePolicies, true)

	selfAgent := f.sessionAgent(t, "self-agent")
	otherAgent := f.sessionAgent(t, "other-agent")
	selfAgent.Phase = "running"
	otherAgent.Phase = "running"
	selfAgent.MessageMode = store.MessageModeProject
	otherAgent.MessageMode = store.MessageModeProject
	require.NoError(t, f.store.UpdateAgent(ctx, selfAgent))
	require.NoError(t, f.store.UpdateAgent(ctx, otherAgent))

	act := &messageAction{srv: f.srv}

	makeFireReq := func(target *store.Agent, msg string) hubfire.FireRequest {
		raw, mErr := json.Marshal(MessageEventPayload{
			AgentID:   target.ID,
			AgentName: target.Slug,
			Message:   msg,
		})
		require.NoError(t, mErr)
		return hubfire.FireRequest{
			ProjectID: f.proj.ID,
			Payload:   string(raw),
			Authority: hubfire.RecordedAuthority{
				FireID:         api.NewUUID(),
				DefinitionKind: hubfire.DefinitionKindSchedule,
				DefinitionID:   "sched-self-test",
			},
		}
	}

	// 1. Schedule whose recorded principal IS the recipient agent -> SelfDelivery == true.
	selfAuth := FireAuthority{
		ProjectID:     f.proj.ID,
		PrincipalKind: store.DelegationPrincipalAgent,
		PrincipalID:   selfAgent.ID,
		Revision:      1,
		Recorded: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindSchedule,
			DefinitionID:   "sched-self-test",
		},
	}
	selfIdent := sliceBSendAgentIdent(selfAgent)
	reqSelf := makeFireReq(selfAgent, "scheduled self callback")
	authRes, refusal, err := act.Authorize(ctx, reqSelf, selfAuth, selfIdent)
	require.NoError(t, err)
	require.Nil(t, refusal)
	maSelf, ok := authRes.(*messageAuthorized)
	require.True(t, ok)
	assert.True(t, maSelf.SelfDelivery, "scheduled self-callback with matching recorded agent principal must be self")

	f.spy.reset()
	_, err = act.Fire(ctx, reqSelf, maSelf)
	require.NoError(t, err)
	f.assertDelivered(t, 1)
	assert.Equal(t, int64(0), f.srv.messagePolicySelfExemptions.Load(), "scheduled path has no policy gate to skip; self-exemption counter must stay 0")

	// 2. Schedule whose recorded principal is a DIFFERENT agent -> SelfDelivery == false.
	foreignAgentAuth := FireAuthority{
		ProjectID:     f.proj.ID,
		PrincipalKind: store.DelegationPrincipalAgent,
		PrincipalID:   otherAgent.ID,
		Revision:      1,
		Recorded: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindSchedule,
			DefinitionID:   "sched-foreign-agent",
		},
	}
	otherIdent := sliceBSendAgentIdent(otherAgent)
	reqForeignAgent := makeFireReq(selfAgent, "scheduled from other agent")
	authRes, refusal, err = act.Authorize(ctx, reqForeignAgent, foreignAgentAuth, otherIdent)
	require.NoError(t, err)
	require.Nil(t, refusal)
	maForeignAgent, ok := authRes.(*messageAuthorized)
	require.True(t, ok)
	assert.False(t, maForeignAgent.SelfDelivery, "schedule with foreign agent recorded principal must NOT be self")

	f.spy.reset()
	_, err = act.Fire(ctx, reqForeignAgent, maForeignAgent)
	require.NoError(t, err)
	f.assertDelivered(t, 1)
	assert.Equal(t, int64(0), f.srv.messagePolicySelfExemptions.Load(), "foreign-agent schedule must not increment self-exemption counter")

	// 3. Schedule whose recorded principal is a USER -> SelfDelivery == false.
	userAuth := FireAuthority{
		ProjectID:     f.proj.ID,
		PrincipalKind: store.DelegationPrincipalUser,
		PrincipalID:   f.creator.ID,
		Revision:      1,
		Ceiling: store.EffectCeiling{
			Kind: store.EffectCeilingPrincipal,
		},
		Recorded: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindSchedule,
			DefinitionID:   "sched-user",
		},
	}
	userIdent := NewAuthenticatedUser(f.creator.ID, f.creator.Email, f.creator.DisplayName, f.creator.Role, "")
	reqUser := makeFireReq(selfAgent, "scheduled from user")
	authRes, refusal, err = act.Authorize(ctx, reqUser, userAuth, userIdent)
	require.NoError(t, err)
	require.Nil(t, refusal)
	maUser, ok := authRes.(*messageAuthorized)
	require.True(t, ok)
	assert.False(t, maUser.SelfDelivery, "schedule with user recorded principal must NOT be self")

	f.spy.reset()
	_, err = act.Fire(ctx, reqUser, maUser)
	require.NoError(t, err)
	f.assertDelivered(t, 1)
	assert.Equal(t, int64(0), f.srv.messagePolicySelfExemptions.Load(), "user-authored schedule must not increment self-exemption counter")

	// 4. Delegated identity passed to scheduledMessageSelfDelivery -> always false.
	delegatedSelf := &DelegatedAgentIdentity{
		agentID:           selfAgent.ID,
		agentProjectID:    selfAgent.ProjectID,
		authorizingUserID: f.creator.ID,
		grantID:           tid("sched-del-grant"),
	}
	assert.False(t, scheduledMessageSelfDelivery(selfAuth, delegatedSelf, selfAgent),
		"delegated identity must never classify scheduled delivery as self")
}
