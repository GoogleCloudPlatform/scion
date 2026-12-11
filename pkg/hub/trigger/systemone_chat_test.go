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

package trigger_test

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func makeChatFactsSnapshot(t *testing.T, body string) []byte {
	t.Helper()
	snap, err := rulefacts.MarshalTriggerChatSnapshot(rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			ID:     "msg-1",
			Kind:   rulefacts.KindText,
			Type:   "message",
			Origin: rulefacts.OriginUser,
			Body:   body,
		},
		Sender: &rulefacts.End{
			Kind:      rulefacts.EndKindUser,
			ID:        "user-42",
			Slug:      "alice",
			ProjectID: "proj-chat-s1",
			Attributes: rulefacts.EndAttributes{
				Name: "Alice Untrusted Display Name",
			},
		},
		Conversation: &rulefacts.ConversationFacts{
			ID:        "conv-99",
			Kind:      "group",
			Surface:   "web",
			ProjectID: "proj-chat-s1",
		},
		Mentions: rulefacts.MentionsFacts{
			AgentIDs:   []string{"agent-1", "agent-2"},
			UserIDs:    []string{"user-7"},
			AgentCount: 2,
			UserCount:  1,
		},
	}, store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)
	return snap
}

func TestSystemOneChatContentEnv_V1ExactTable(t *testing.T) {
	gotEnv := trigger.SystemOneChatContentEnv()
	require.NoError(t, gotEnv.Validate())

	wantEnv := spec.ContentEnvironment{
		Name:    triggerrule.ChatEnvironmentName,
		Version: 1,
		Fields: []spec.FieldDecl{
			{Name: "event.type", Kind: spec.FieldKindText, MaxBytes: 128, Trust: spec.TrustUntrusted},
			{Name: "event.source_kind", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.subject", Kind: spec.FieldKindText, MaxBytes: 256, Trust: spec.TrustUntrusted},
			{Name: "event.attributes", Kind: spec.FieldKindJSON, MaxBytes: 8192, Trust: spec.TrustUntrusted},
			{Name: "event.payload", Kind: spec.FieldKindJSON, MaxBytes: 24576, Trust: spec.TrustUntrusted},
			{Name: "event.message.body", Kind: spec.FieldKindText, MaxBytes: rulefacts.MaxBodyBytes, Trust: spec.TrustUntrusted},
			{Name: "event.message.kind", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.message.type", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.message.context.conversation.id", Kind: spec.FieldKindText, MaxBytes: 64, Trust: spec.TrustTrusted},
			{Name: "event.message.context.conversation.kind", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.actor.kind", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.actor.id", Kind: spec.FieldKindText, MaxBytes: 64, Trust: spec.TrustTrusted},
			{Name: "event.actor.slug", Kind: spec.FieldKindText, MaxBytes: 128, Trust: spec.TrustTrusted},
			{Name: "event.message.context.mentions", Kind: spec.FieldKindJSON, MaxBytes: 2048, Trust: spec.TrustTrusted},
		},
		MaxTotalBytes: 32 * 1024,
	}
	assert.Equal(t, wantEnv, gotEnv)
	assert.Empty(t, gotEnv.ChoiceSets)

	// Untrusted display names are intentionally omitted.
	_, hasActorName := gotEnv.Field("event.actor.name")
	assert.False(t, hasActorName)
	_, hasActorAttrName := gotEnv.Field("event.actor.attributes.name")
	assert.False(t, hasActorAttrName)
	_, hasConvName := gotEnv.Field("event.message.context.conversation.name")
	assert.False(t, hasConvName)

	assert.Equal(t, wantEnv, trigger.SystemOneContentEnvFor(store.TriggerSourceKindChat))
	assert.Equal(t, trigger.SystemOneContentEnv(), trigger.SystemOneContentEnvFor(store.TriggerSourceKindWebhook))
	assert.Equal(t, trigger.SystemOneContentEnv(), trigger.SystemOneContentEnvFor(""))
}

func TestSystemOneChatContentEnv_EndToEndOracle_AndWebhookNegative(t *testing.T) {
	trigger.RegisterTestSourceKind(t, store.TriggerSourceKindChat, trigger.SourceKindPolicy{
		AuthoringSupported: true,
		MatchesAnySourceID: true,
		MetricsLabel:       store.TriggerSourceKindChat,
	})

	h := newSystemOneTestHarness(t, nil)
	var fireCount atomic.Int32
	h.core.fireFn = func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
		fireCount.Add(1)
		return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
	}
	require.NoError(t, systemone.RegisterConsumerEnvironment(h.engine, triggerrule.ConsumerName, trigger.SystemOneChatContentEnv()))

	projID := "proj-chat-s1"
	h.setAllowed(projID, "primary")

	bodyRuleExpr := makeBinarySystemOneRule("primary", "q_trivia", `["event.message.body"]`, "")
	rule := triggerrule.Rule{Dialect: systemone.DialectName, Expr: bodyRuleExpr}

	// Compile succeeds for chat source kind.
	compileCtx := systemone.WithProjectID(context.Background(), projID)
	require.NoError(t, h.rules.CompileMatch(compileCtx, rule, triggerrule.WithCompileSourceKind(store.TriggerSourceKindChat)))

	// Negative: the exact same rule fails compile on a webhook trigger with the declared-field error.
	webhookErr := h.rules.CompileMatch(compileCtx, rule, triggerrule.WithCompileSourceKind(store.TriggerSourceKindWebhook))
	require.Error(t, webhookErr)
	var soCE *spec.CompileError
	require.ErrorAs(t, webhookErr, &soCE)
	assert.Equal(t, spec.CategoryInput, soCE.Category)
	assert.Contains(t, soCE.Message, "event.message.body")

	// End-to-end: chat trigger fires on a chat event and the dialect receives the bounded body.
	tr := makeUserTrigger(projID, "conv-99", []store.TriggerMatchRule{
		{Dialect: systemone.DialectName, Expr: bodyRuleExpr},
	})
	tr.SourceKind = store.TriggerSourceKindChat
	tr.MatchTypes = []string{"chat.message.created"}
	h.st.triggers = []*store.Trigger{tr}

	wantBody := "What is the capital of France?"
	snap := makeChatFactsSnapshot(t, wantBody)
	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   "conv-99",
		Type:       "chat.message.created",
		Origin:     "user",
		Facts:      string(snap),
		Payload:    `{"body":"fallback payload body"}`,
		Status:     store.TriggerEventStatusPending,
	}

	res := dispatchOneEvent(t, context.Background(), h, ev)
	require.True(t, res.Done)
	assert.Equal(t, int32(1), fireCount.Load(), "chat trigger must fire when System One matches")

	calls, _ := h.adapter.snapshotCalls()
	require.Len(t, calls, 1)
	require.Len(t, calls[0].Input, 1)
	assert.Equal(t, trigger.SystemOneFieldMessageBody, calls[0].Input[0].Name)
	assert.Equal(t, wantBody, calls[0].Input[0].Value)
	assert.Equal(t, spec.TrustUntrusted, calls[0].Input[0].Trust)
	assert.False(t, calls[0].Input[0].Truncated)

	// Existing event.payload + payload_paths still works on chat triggers (superset).
	h2 := newSystemOneTestHarness(t, nil)
	var fireCount2 atomic.Int32
	h2.core.fireFn = func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
		fireCount2.Add(1)
		return hubfire.FireOutcome{Status: hubfire.FireStatusFired}
	}
	require.NoError(t, systemone.RegisterConsumerEnvironment(h2.engine, triggerrule.ConsumerName, trigger.SystemOneChatContentEnv()))
	h2.setAllowed(projID, "primary")
	payloadRuleExpr := makeBinarySystemOneRule("primary", "q_payload", `["event.payload"]`, `["body"]`)
	tr2 := makeUserTrigger(projID, "conv-99", []store.TriggerMatchRule{
		{Dialect: systemone.DialectName, Expr: payloadRuleExpr},
	})
	tr2.SourceKind = store.TriggerSourceKindChat
	tr2.MatchTypes = []string{"chat.message.created"}
	h2.st.triggers = []*store.Trigger{tr2}
	ev2 := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   "conv-99",
		Type:       "chat.message.created",
		Origin:     "user",
		Facts:      string(snap),
		Payload:    `{"body":"legacy payload path body"}`,
		Status:     store.TriggerEventStatusPending,
	}
	res2 := dispatchOneEvent(t, context.Background(), h2, ev2)
	require.True(t, res2.Done)
	assert.Equal(t, int32(1), fireCount2.Load(), "legacy event.payload + payload_paths must keep working on chat triggers")
}

func TestBuildSystemOneInput_ChatMissingAndOversizeFailClosed(t *testing.T) {
	origLogger := slog.Default()
	origWriter := log.Writer()
	origFlags := log.Flags()
	var logBuf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
		log.SetOutput(origWriter)
		log.SetFlags(origFlags)
	})

	// 1. Missing FactsJSON omits all chat fields and logs content-free warning.
	inMissing := trigger.BuildSystemOneInput(hubfire.FireEvent{
		ID:         "ev-missing-facts",
		SourceKind: store.TriggerSourceKindChat,
		Type:       "chat.message.created",
	})
	for _, f := range inMissing.Fields {
		assert.False(t, strings.HasPrefix(f.Name, "event.message."), "missing snapshot must omit chat field %s", f.Name)
		assert.False(t, strings.HasPrefix(f.Name, "event.actor."), "missing snapshot must omit chat field %s", f.Name)
	}
	assert.Contains(t, logBuf.String(), "ev-missing-facts")

	// 2. Oversize snapshot (> MaxFactsBytes) omits all chat fields and logs content-free warning.
	logBuf.Reset()
	secretBody := "TOP_SECRET_CHAT_TEXT_NEVER_LOGGED"
	snap := makeChatFactsSnapshot(t, secretBody)
	inOversizeSnap := trigger.BuildSystemOneInput(hubfire.FireEvent{
		ID:            "ev-oversize-snap",
		SourceKind:    store.TriggerSourceKindChat,
		Type:          "chat.message.created",
		FactsJSON:     snap,
		MaxFactsBytes: len(snap) - 1,
	})
	for _, f := range inOversizeSnap.Fields {
		assert.False(t, strings.HasPrefix(f.Name, "event.message."), "oversize snapshot must omit chat field %s", f.Name)
		assert.False(t, strings.HasPrefix(f.Name, "event.actor."), "oversize snapshot must omit chat field %s", f.Name)
	}
	assert.NotContains(t, logBuf.String(), secretBody, "warning log must be content-free")
	assert.Contains(t, logBuf.String(), "snapshot_too_large")

	// 3. Oversize individual chat field is omitted (not truncated) and logged content-free.
	logBuf.Reset()
	oversizeSlug := "SECRET_SLUG_" + strings.Repeat("a", trigger.SystemOneMaxActorSlugBytes)
	snapBigSlug, err := rulefacts.MarshalTriggerChatSnapshot(rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			ID:     "msg-2",
			Kind:   rulefacts.KindText,
			Type:   "message",
			Origin: rulefacts.OriginUser,
			Body:   "ok body",
		},
		Sender: &rulefacts.End{
			Kind: rulefacts.EndKindUser,
			ID:   "user-1",
			Slug: oversizeSlug,
		},
	}, store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)

	inBigSlug := trigger.BuildSystemOneInput(hubfire.FireEvent{
		ID:            "ev-big-slug",
		SourceKind:    store.TriggerSourceKindChat,
		Type:          "chat.message.created",
		FactsJSON:     snapBigSlug,
		MaxFactsBytes: store.MaxTriggerEventFactsBytes,
	})
	byName := make(map[string]provider.InputField, len(inBigSlug.Fields))
	for _, f := range inBigSlug.Fields {
		byName[f.Name] = f
	}
	assert.NotContains(t, byName, trigger.SystemOneFieldActorSlug, "oversize actor.slug must be omitted, not truncated")
	assert.Equal(t, "ok body", byName[trigger.SystemOneFieldMessageBody].Value, "in-bounds sibling fields remain present")
	assert.NotContains(t, logBuf.String(), oversizeSlug, "oversize field log must be content-free")
	assert.Contains(t, logBuf.String(), trigger.SystemOneFieldActorSlug)

	// 4. Non-chat source ignores FactsJSON completely.
	inWebhook := trigger.BuildSystemOneInput(hubfire.FireEvent{
		ID:            "ev-webhook",
		SourceKind:    store.TriggerSourceKindWebhook,
		Type:          "webhook.received",
		FactsJSON:     snap,
		MaxFactsBytes: store.MaxTriggerEventFactsBytes,
	})
	for _, f := range inWebhook.Fields {
		assert.False(t, strings.HasPrefix(f.Name, "event.message."), "non-chat event must not expose chat field %s", f.Name)
		assert.False(t, strings.HasPrefix(f.Name, "event.actor."), "non-chat event must not expose chat field %s", f.Name)
	}
}
