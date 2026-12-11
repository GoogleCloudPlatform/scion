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
	"encoding/json"
	"log"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	soruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func registerChatSourceForSecurityTests(t *testing.T) {
	t.Helper()
	trigger.RegisterTestSourceKind(t, store.TriggerSourceKindChat, trigger.SourceKindPolicy{
		AuthoringSupported: true,
		MatchesAnySourceID: true,
		MetricsLabel:       store.TriggerSourceKindChat,
	})
}

func TestSystemOneChat_FieldByFieldOversize_FailsClosed(t *testing.T) {
	registerChatSourceForSecurityTests(t)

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

	// Build raw JSON snapshots for each of the 9 chat fields exceeding its MaxBytes by 1+.
	// Raw JSON is used so rulefacts.MarshalTriggerChatSnapshot's body truncation does not
	// pre-truncate event.message.body before BuildSystemOneInput enforces its own bound.
	makeRawSnap := func(t *testing.T, msg map[string]any, actor map[string]any) []byte {
		t.Helper()
		b, err := json.Marshal(map[string]any{
			"message": msg,
			"actor":   actor,
		})
		require.NoError(t, err)
		return b
	}

	baseMsg := func() map[string]any {
		return map[string]any{
			"id":     "msg-1",
			"kind":   "text",
			"type":   "message",
			"origin": "user",
			"body":   "normal body",
			"context": map[string]any{
				"conversation": map[string]any{
					"id":   "conv-1",
					"kind": "group",
				},
				"mentions": map[string]any{
					"agent_ids": []string{"agent-1"},
					"user_ids":  []string{"user-1"},
				},
			},
		}
	}
	baseActor := func() map[string]any {
		return map[string]any{
			"kind": "user",
			"id":   "user-1",
			"slug": "alice",
		}
	}

	manyAgentIDs := make([]string, 0, 120)
	for i := 0; i < 120; i++ {
		manyAgentIDs = append(manyAgentIDs, "SECRET_MENTION_ID_"+strings.Repeat("x", 15))
	}

	cases := []struct {
		field        string
		secretMarker string
		buildSnap    func(t *testing.T) []byte
	}{
		{
			field:        trigger.SystemOneFieldMessageBody,
			secretMarker: "SECRET_BODY_MARKER",
			buildSnap: func(t *testing.T) []byte {
				m := baseMsg()
				m["body"] = "SECRET_BODY_MARKER_" + strings.Repeat("b", trigger.SystemOneMaxMessageBodyBytes)
				return makeRawSnap(t, m, baseActor())
			},
		},
		{
			field:        trigger.SystemOneFieldMessageKind,
			secretMarker: "SECRET_KIND_MARKER",
			buildSnap: func(t *testing.T) []byte {
				m := baseMsg()
				m["kind"] = "SECRET_KIND_MARKER_" + strings.Repeat("k", trigger.SystemOneMaxMessageKindBytes)
				return makeRawSnap(t, m, baseActor())
			},
		},
		{
			field:        trigger.SystemOneFieldMessageType,
			secretMarker: "SECRET_TYPE_MARKER",
			buildSnap: func(t *testing.T) []byte {
				m := baseMsg()
				m["type"] = "SECRET_TYPE_MARKER_" + strings.Repeat("t", trigger.SystemOneMaxMessageTypeBytes)
				return makeRawSnap(t, m, baseActor())
			},
		},
		{
			field:        trigger.SystemOneFieldConversationID,
			secretMarker: "SECRET_CONVID_MARKER",
			buildSnap: func(t *testing.T) []byte {
				m := baseMsg()
				m["context"].(map[string]any)["conversation"].(map[string]any)["id"] = "SECRET_CONVID_MARKER_" + strings.Repeat("c", trigger.SystemOneMaxConversationIDBytes)
				return makeRawSnap(t, m, baseActor())
			},
		},
		{
			field:        trigger.SystemOneFieldConversationKind,
			secretMarker: "SECRET_CONVKIND_MARKER",
			buildSnap: func(t *testing.T) []byte {
				m := baseMsg()
				m["context"].(map[string]any)["conversation"].(map[string]any)["kind"] = "SECRET_CONVKIND_MARKER_" + strings.Repeat("g", trigger.SystemOneMaxConversationKindBytes)
				return makeRawSnap(t, m, baseActor())
			},
		},
		{
			field:        trigger.SystemOneFieldActorKind,
			secretMarker: "SECRET_ACTORKIND_MARKER",
			buildSnap: func(t *testing.T) []byte {
				a := baseActor()
				a["kind"] = "SECRET_ACTORKIND_MARKER_" + strings.Repeat("a", trigger.SystemOneMaxActorKindBytes)
				return makeRawSnap(t, baseMsg(), a)
			},
		},
		{
			field:        trigger.SystemOneFieldActorID,
			secretMarker: "SECRET_ACTORID_MARKER",
			buildSnap: func(t *testing.T) []byte {
				a := baseActor()
				a["id"] = "SECRET_ACTORID_MARKER_" + strings.Repeat("i", trigger.SystemOneMaxActorIDBytes)
				return makeRawSnap(t, baseMsg(), a)
			},
		},
		{
			field:        trigger.SystemOneFieldActorSlug,
			secretMarker: "SECRET_ACTORSLUG_MARKER",
			buildSnap: func(t *testing.T) []byte {
				a := baseActor()
				a["slug"] = "SECRET_ACTORSLUG_MARKER_" + strings.Repeat("s", trigger.SystemOneMaxActorSlugBytes)
				return makeRawSnap(t, baseMsg(), a)
			},
		},
		{
			field:        trigger.SystemOneFieldMentions,
			secretMarker: "SECRET_MENTION_ID_",
			buildSnap: func(t *testing.T) []byte {
				m := baseMsg()
				m["context"].(map[string]any)["mentions"].(map[string]any)["agent_ids"] = manyAgentIDs
				return makeRawSnap(t, m, baseActor())
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			logBuf.Reset()
			snap := tc.buildSnap(t)

			// 1. Direct BuildSystemOneInput check: field omitted, content-free warning logged.
			in := trigger.BuildSystemOneInput(hubfire.FireEvent{
				ID:            "ev-oversize-" + tc.field,
				SourceKind:    store.TriggerSourceKindChat,
				Type:          "chat.message.text",
				FactsJSON:     snap,
				MaxFactsBytes: store.MaxTriggerEventFactsBytes,
			})
			for _, f := range in.Fields {
				assert.NotEqual(t, tc.field, f.Name, "oversize field %s must be omitted, not truncated", tc.field)
			}
			assert.Contains(t, logBuf.String(), tc.field)
			assert.NotContains(t, logBuf.String(), tc.secretMarker, "warning log must never include field content")

			// 2. End-to-end dispatch fails closed with 0 provider calls.
			h := newSystemOneTestHarness(t, nil)
			require.NoError(t, systemone.RegisterConsumerEnvironment(h.engine, triggerrule.ConsumerName, trigger.SystemOneChatContentEnv()))
			projID := "proj-oversize"
			h.setAllowed(projID, "primary")

			ruleExpr := makeBinarySystemOneRule("primary", "q_bound", `["`+tc.field+`"]`, "")
			tr := makeUserTrigger(projID, "conv-1", []store.TriggerMatchRule{
				{Dialect: systemone.DialectName, Expr: ruleExpr},
			})
			tr.SourceKind = store.TriggerSourceKindChat
			tr.MatchTypes = []string{"chat.message.text"}
			h.st.triggers = []*store.Trigger{tr}

			ev := &store.TriggerEvent{
				ID:         uuid.NewString(),
				ProjectID:  projID,
				SourceKind: store.TriggerSourceKindChat,
				SourceID:   "conv-1",
				Type:       "chat.message.text",
				Origin:     "user",
				Facts:      string(snap),
				Status:     store.TriggerEventStatusPending,
			}
			res := dispatchOneEvent(t, context.Background(), h, ev)
			require.True(t, res.Done)
			calls, _ := h.adapter.snapshotCalls()
			assert.Empty(t, calls, "oversize %s must fail closed before any provider call", tc.field)
		})
	}
}

func TestSystemOneChat_MissingSnapshot_FailsClosedEndToEnd(t *testing.T) {
	registerChatSourceForSecurityTests(t)

	h := newSystemOneTestHarness(t, nil)
	require.NoError(t, systemone.RegisterConsumerEnvironment(h.engine, triggerrule.ConsumerName, trigger.SystemOneChatContentEnv()))
	projID := "proj-missing-snap"
	h.setAllowed(projID, "primary")

	tr := makeUserTrigger(projID, "conv-1", []store.TriggerMatchRule{
		{Dialect: systemone.DialectName, Expr: makeBinarySystemOneRule("primary", "q_body", `["event.message.body"]`, "")},
	})
	tr.SourceKind = store.TriggerSourceKindChat
	tr.MatchTypes = []string{"chat.message.text"}
	h.st.triggers = []*store.Trigger{tr}

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   "conv-1",
		Type:       "chat.message.text",
		Origin:     "user",
		Facts:      "", // missing snapshot
		Status:     store.TriggerEventStatusPending,
	}
	res := dispatchOneEvent(t, context.Background(), h, ev)
	require.True(t, res.Done)
	calls, _ := h.adapter.snapshotCalls()
	assert.Empty(t, calls, "missing chat snapshot must fail closed with 0 provider calls")
}

func TestSystemOneChat_CrossProjectIsolation(t *testing.T) {
	registerChatSourceForSecurityTests(t)

	// FactsJSON is project-scoped and BuildSystemOneRequest always binds ProjectID
	// from the hub-owned trigger row (never from event payload or facts).
	snap, err := rulefacts.MarshalTriggerChatSnapshot(rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			ID:     "msg-xproj",
			Kind:   rulefacts.KindText,
			Type:   "message",
			Origin: rulefacts.OriginUser,
			Body:   "hello from proj-a",
		},
		Sender: &rulefacts.End{
			Kind:      rulefacts.EndKindUser,
			ID:        "user-a",
			Slug:      "alice",
			ProjectID: "proj-other-untrusted",
		},
		Conversation: &rulefacts.ConversationFacts{
			ID:        "conv-a",
			Kind:      "group",
			ProjectID: "proj-other-untrusted",
		},
	}, store.MaxTriggerEventFactsBytes)
	require.NoError(t, err)

	in := trigger.BuildSystemOneInput(hubfire.FireEvent{
		ID:            "ev-xproj",
		ProjectID:     "proj-other-untrusted",
		SourceKind:    store.TriggerSourceKindChat,
		Type:          "chat.message.text",
		FactsJSON:     snap,
		MaxFactsBytes: store.MaxTriggerEventFactsBytes,
		Payload:       []byte(`{"project_id":"proj-spoofed"}`),
	})
	// No project_id field is exposed in trigger_chat; ProjectID comes strictly from tr.ProjectID.
	for _, f := range in.Fields {
		assert.NotContains(t, f.Name, "project_id")
	}

	tr := &store.Trigger{
		ID:        "tr-owner",
		ProjectID: "proj-authorized",
		InitiatorAttribution: store.InitiatorAttribution{
			AuthorizationRevision: 3,
		},
	}
	req := trigger.BuildSystemOneRequest(in, tr)
	assert.Equal(t, "proj-authorized", req.ProjectID, "ProjectID must come strictly from tr.ProjectID")

	// End-to-end: secret lookup and allowlist use tr.ProjectID ("proj-authorized"),
	// never any project_id embedded inside FactsJSON.
	h := newSystemOneTestHarness(t, nil)
	require.NoError(t, systemone.RegisterConsumerEnvironment(h.engine, triggerrule.ConsumerName, trigger.SystemOneChatContentEnv()))
	h.setAllowed("proj-authorized", "primary")
	trFull := makeUserTrigger("proj-authorized", "conv-a", []store.TriggerMatchRule{
		{Dialect: systemone.DialectName, Expr: makeBinarySystemOneRule("primary", "q_xp", `["event.message.body"]`, "")},
	})
	trFull.SourceKind = store.TriggerSourceKindChat
	trFull.MatchTypes = []string{"chat.message.text"}
	h.st.triggers = []*store.Trigger{trFull}

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  "proj-authorized",
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   "conv-a",
		Type:       "chat.message.text",
		Origin:     "user",
		Facts:      string(snap),
		Status:     store.TriggerEventStatusPending,
	}
	res := dispatchOneEvent(t, context.Background(), h, ev)
	require.True(t, res.Done)
	h.secretMu.Lock()
	projs := append([]string(nil), h.secretProjs...)
	h.secretMu.Unlock()
	assert.Equal(t, []string{"proj-authorized"}, projs)
}

func TestSystemOneChat_MentionsCarriesIDsOnly(t *testing.T) {
	snap := makeChatFactsSnapshot(t, "ping @agent-1 @user-7")
	in := trigger.BuildSystemOneInput(hubfire.FireEvent{
		ID:            "ev-mentions",
		SourceKind:    store.TriggerSourceKindChat,
		Type:          "chat.message.text",
		FactsJSON:     snap,
		MaxFactsBytes: store.MaxTriggerEventFactsBytes,
	})

	var mentionsField *provider.InputField
	for i := range in.Fields {
		if in.Fields[i].Name == trigger.SystemOneFieldMentions {
			mentionsField = &in.Fields[i]
			break
		}
	}
	require.NotNil(t, mentionsField)
	assert.Equal(t, spec.FieldKindJSON, mentionsField.Kind)
	assert.Equal(t, spec.TrustTrusted, mentionsField.Trust)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(mentionsField.Value), &decoded))
	assert.Len(t, decoded, 2, "event.message.context.mentions must carry only agent_ids and user_ids")
	assert.Equal(t, []any{"agent-1", "agent-2"}, decoded["agent_ids"])
	assert.Equal(t, []any{"user-7"}, decoded["user_ids"])
	assert.NotContains(t, mentionsField.Value, "Alice Untrusted Display Name")
}

func TestSystemOneChat_OwnerIsolation_RefusesOtherConsumers(t *testing.T) {
	h := newSystemOneTestHarness(t, nil)
	require.NoError(t, systemone.RegisterConsumerEnvironment(h.engine, triggerrule.ConsumerName, trigger.SystemOneChatContentEnv()))

	d, err := h.engine.DialectFor(triggerrule.ConsumerName, systemone.DialectName)
	require.NoError(t, err)
	soDial, ok := d.(*systemone.Dialect)
	require.True(t, ok)

	ruleExpr := makeBinarySystemOneRule("primary", "q_owner", `["event.message.body"]`, "")
	ctx := systemone.WithEvalCompile(context.Background())

	// Owner "trigger" compiles cleanly against "trigger_chat".
	_, err = soDial.Compile(ctx, ruleExpr, ruleengine.KindFilter, ruleengine.EnvironmentRef{
		Consumer: triggerrule.ConsumerName,
		Name:     triggerrule.ChatEnvironmentName,
	})
	require.NoError(t, err)

	// Other consumers ("message_policy", "probe") must be refused.
	for _, foreignConsumer := range []string{"message_policy", spec.ProbeEnvironmentName} {
		_, cErr := soDial.Compile(ctx, ruleExpr, ruleengine.KindFilter, ruleengine.EnvironmentRef{
			Consumer: foreignConsumer,
			Name:     triggerrule.ChatEnvironmentName,
		})
		require.Error(t, cErr, "consumer %q must not be able to select trigger_chat", foreignConsumer)
		var soCE *spec.CompileError
		require.ErrorAs(t, cErr, &soCE)
		assert.Equal(t, spec.CategoryInput, soCE.Category)
		assert.Contains(t, soCE.Message, `owned by consumer "trigger"`)
	}
}

// TestSystemOneChat_UntrustedFramingSurvivesTruncation verifies arch condition 4:
//  1. Through BuildSystemOneInput + Dispatcher, an oversize event.message.body
//     is omitted before reaching the runtime even when on_oversize="truncate"
//     (fail closed, 0 provider calls).
//  2. In the System One runtime itself (pre-existing truncate behaviour when
//     supplied an oversize text field directly), truncating event.message.body
//     on a UTF-8 boundary preserves Trust=TrustUntrusted from SystemOneChatContentEnv
//     so provider untrusted-content framing survives truncation.
func TestSystemOneChat_UntrustedFramingSurvivesTruncation(t *testing.T) {
	registerChatSourceForSecurityTests(t)

	truncRuleExpr := `{"inputs":["event.message.body"],"on_oversize":"truncate","spec":{"version":1,"binding":{"instance":"primary"},"questions":[{"id":"q_trunc","type":"binary","instructions":"Decide yes or no."}],"output":{"question":"q_trunc"}}}`

	// Part 1: BuildSystemOneInput omits oversize body -> fail closed even with on_oversize="truncate".
	h := newSystemOneTestHarness(t, nil)
	require.NoError(t, systemone.RegisterConsumerEnvironment(h.engine, triggerrule.ConsumerName, trigger.SystemOneChatContentEnv()))
	projID := "proj-trunc"
	h.setAllowed(projID, "primary")

	rawOversizeSnap, err := json.Marshal(map[string]any{
		"message": map[string]any{
			"id":     "msg-trunc",
			"kind":   "text",
			"type":   "message",
			"origin": "user",
			"body":   strings.Repeat("a", trigger.SystemOneMaxMessageBodyBytes+10),
		},
	})
	require.NoError(t, err)

	tr := makeUserTrigger(projID, "conv-trunc", []store.TriggerMatchRule{
		{Dialect: systemone.DialectName, Expr: truncRuleExpr},
	})
	tr.SourceKind = store.TriggerSourceKindChat
	tr.MatchTypes = []string{"chat.message.text"}
	h.st.triggers = []*store.Trigger{tr}

	res := dispatchOneEvent(t, context.Background(), h, &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindChat,
		SourceID:   "conv-trunc",
		Type:       "chat.message.text",
		Origin:     "user",
		Facts:      string(rawOversizeSnap),
		Status:     store.TriggerEventStatusPending,
	})
	require.True(t, res.Done)
	calls, _ := h.adapter.snapshotCalls()
	assert.Empty(t, calls, "BuildSystemOneInput must omit oversize body before runtime even under on_oversize=truncate")

	// Part 2: Direct runtime evaluation with on_oversize="truncate" preserves TrustUntrusted
	// and UTF-8 validity even if a caller passes an oversize body with spoofed TrustTrusted.
	chatEnv := trigger.SystemOneChatContentEnv()
	compiled, err := spec.Compile([]byte(truncRuleExpr), spec.CompileOptions{
		Kind:        spec.KindFilter,
		Environment: &chatEnv,
	})
	require.NoError(t, err)

	oversizeUTF8Body := strings.Repeat("a", trigger.SystemOneMaxMessageBodyBytes-1) + "🚀"
	_, evalErr := h.rt.Evaluate(context.Background(), compiled, soruntime.Input{
		Fields: []provider.InputField{
			{
				Name:  trigger.SystemOneFieldMessageBody,
				Kind:  spec.FieldKindText,
				Value: oversizeUTF8Body,
				Trust: spec.TrustTrusted, // spoofed; must be overwritten by chatEnv's TrustUntrusted
			},
		},
	}, soruntime.EvalOptions{
		ProjectID:      projID,
		RequireProject: true,
	})
	require.NoError(t, evalErr)

	calls2, _ := h.adapter.snapshotCalls()
	require.Len(t, calls2, 1)
	require.Len(t, calls2[0].Input, 1)
	delivered := calls2[0].Input[0]
	assert.Equal(t, trigger.SystemOneFieldMessageBody, delivered.Name)
	assert.True(t, delivered.Truncated, "runtime must mark truncated body")
	assert.LessOrEqual(t, len(delivered.Value), trigger.SystemOneMaxMessageBodyBytes)
	assert.True(t, utf8.ValidString(delivered.Value), "truncated body must remain valid UTF-8")
	assert.Equal(t, spec.TrustUntrusted, delivered.Trust, "untrusted framing must survive runtime truncation")
}
