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

package rulefacts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
)

func newScopedPolicyEngine(t *testing.T, scope rulefacts.Scope) *celengine.Engine {
	t.Helper()
	types := rulefacts.TypeSet(scope)
	require.NotEmpty(t, types, "expected non-empty TypeSet for scope %s", scope)
	vars := rulefacts.Declarations(scope, rulefacts.NamingPolicy)
	require.NotEmpty(t, vars, "expected non-empty Declarations for scope %s", scope)

	env := celengine.Environment{
		Name:       "test_r3b_" + string(scope),
		Version:    rulefacts.Schema.Version,
		Types:      types,
		Variables:  vars,
		Extensions: []celengine.Extension{celengine.ExtensionStrings},
		Macros:     celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	return eng
}

func newScopedTriggerEngine(t *testing.T) *celengine.Engine {
	t.Helper()
	types := rulefacts.TypeSet(rulefacts.ScopeTriggerChat)
	require.NotEmpty(t, types)
	vars := rulefacts.Declarations(rulefacts.ScopeTriggerChat, rulefacts.NamingTrigger)
	require.NotEmpty(t, vars)

	env := celengine.Environment{
		Name:       "test_r3b_trigger_chat_event",
		Version:    rulefacts.Schema.Version,
		Types:      types,
		Variables:  vars,
		Extensions: []celengine.Extension{celengine.ExtensionStrings},
		Macros:     celengine.MacrosStandard,
	}
	eng, err := celengine.New(env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	return eng
}

type goldenTypeDecl struct {
	Name   string            `json:"name"`
	Fields map[string]string `json:"fields"`
}

func serializeTypeSet(decls []celengine.ObjectTypeDecl) []goldenTypeDecl {
	out := make([]goldenTypeDecl, 0, len(decls))
	for _, d := range decls {
		fields := make(map[string]string, len(d.Fields))
		for k, v := range d.Fields {
			fields[k] = v.String()
		}
		out = append(out, goldenTypeDecl{
			Name:   d.Name,
			Fields: fields,
		})
	}
	return out
}

func assertTypeSetGolden(t *testing.T, scope rulefacts.Scope) {
	t.Helper()
	decls := rulefacts.TypeSet(scope)
	require.NotEmpty(t, decls)
	prefix := string(scope) + "."
	for _, d := range decls {
		assert.True(t, strings.HasPrefix(d.Name, prefix), "type %q must carry %q prefix", d.Name, prefix)
	}

	gotBytes, err := json.MarshalIndent(serializeTypeSet(decls), "", "  ")
	require.NoError(t, err)
	gotBytes = append(gotBytes, '\n')

	path := filepath.Join("testdata", "types."+string(scope)+".golden.json")
	if *updateGoldens {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, gotBytes, 0o644))
		return
	}

	wantBytes, err := os.ReadFile(path)
	require.NoErrorf(t, err, "golden file %s missing; run with -update to generate", path)
	assert.Equal(t, string(wantBytes), string(gotBytes), "TypeSet golden mismatch for %s", scope)
}

func TestTypeSet_Golden_PolicyOut(t *testing.T) {
	assertTypeSetGolden(t, rulefacts.ScopePolicyOut)
}

func TestTypeSet_Golden_PolicyIn(t *testing.T) {
	assertTypeSetGolden(t, rulefacts.ScopePolicyIn)
}

func TestTypeSet_Golden_PolicyA2A(t *testing.T) {
	assertTypeSetGolden(t, rulefacts.ScopePolicyA2A)
}

func TestTypeSet_Golden_TriggerChat(t *testing.T) {
	assertTypeSetGolden(t, rulefacts.ScopeTriggerChat)
}

func TestTypeSet_InvalidScopeIsNil(t *testing.T) {
	assert.Nil(t, rulefacts.TypeSet(rulefacts.Scope("legacy_policy_v1")))
	assert.Nil(t, rulefacts.TypeSet(rulefacts.Scope("unknown")))
}

// TestTypeSet_InvisibleFieldsOmitted pins R3 design §6 & G2:
// every statically invisible path (A1/TA-2 event fields, A2 cross_project, A3
// thread_id, opposite-end roots, third-party identity lists, post-persist-only
// message fields, content-only fields) is omitted from TypeSet in every scope
// where it is invisible, and present in every scope where it is visible.
func TestTypeSet_InvisibleFieldsOmitted(t *testing.T) {
	typeByScope := make(map[rulefacts.Scope]map[string]celengine.ObjectTypeDecl, len(rulefacts.AllScopes))
	varsByScope := make(map[rulefacts.Scope]map[string]celengine.Variable, len(rulefacts.AllScopes))
	for _, sc := range rulefacts.AllScopes {
		tm := make(map[string]celengine.ObjectTypeDecl)
		for _, d := range rulefacts.TypeSet(sc) {
			tm[d.Name] = d
		}
		typeByScope[sc] = tm

		vm := make(map[string]celengine.Variable)
		for _, v := range rulefacts.Declarations(sc, rulefacts.NamingPolicy) {
			vm[v.Name] = v
		}
		varsByScope[sc] = vm
	}

	hasField := func(sc rulefacts.Scope, objName, fieldName string) bool {
		decl, ok := typeByScope[sc][rulefacts.ScopedTypeName(sc, objName)]
		if !ok {
			return false
		}
		_, found := decl.Fields[fieldName]
		return found
	}

	// 1. A1/TA-2 event fields: absent in out/in, present in a2a/trigger_chat.
	for _, fn := range []string{"subject", "reason", "templated_vars"} {
		assert.False(t, hasField(rulefacts.ScopePolicyOut, "Event", fn), "policy_out.Event must omit %s", fn)
		assert.False(t, hasField(rulefacts.ScopePolicyIn, "Event", fn), "policy_in.Event must omit %s", fn)
		assert.True(t, hasField(rulefacts.ScopePolicyA2A, "Event", fn), "policy_a2a.Event must include %s", fn)
		assert.True(t, hasField(rulefacts.ScopeTriggerChat, "Event", fn), "trigger_chat.Event must include %s", fn)
	}

	// 2. A2 delivery.cross_project: absent in out/in, present in a2a/trigger_chat.
	assert.False(t, hasField(rulefacts.ScopePolicyOut, "Delivery", "cross_project"))
	assert.False(t, hasField(rulefacts.ScopePolicyIn, "Delivery", "cross_project"))
	assert.True(t, hasField(rulefacts.ScopePolicyA2A, "Delivery", "cross_project"))
	assert.True(t, hasField(rulefacts.ScopeTriggerChat, "Delivery", "cross_project"))

	// 3. A3 conversation.thread_id: absent in out/in, present in a2a/trigger_chat.
	assert.False(t, hasField(rulefacts.ScopePolicyOut, "Conversation", "thread_id"))
	assert.False(t, hasField(rulefacts.ScopePolicyIn, "Conversation", "thread_id"))
	assert.True(t, hasField(rulefacts.ScopePolicyA2A, "Conversation", "thread_id"))
	assert.True(t, hasField(rulefacts.ScopeTriggerChat, "Conversation", "thread_id"))

	// 4. Opposite-end roots: recipient absent in out, sender absent in in.
	assert.Contains(t, varsByScope[rulefacts.ScopePolicyOut], "sender")
	assert.NotContains(t, varsByScope[rulefacts.ScopePolicyOut], "recipient")
	assert.Contains(t, varsByScope[rulefacts.ScopePolicyIn], "recipient")
	assert.NotContains(t, varsByScope[rulefacts.ScopePolicyIn], "sender")
	assert.Contains(t, varsByScope[rulefacts.ScopePolicyA2A], "sender")
	assert.Contains(t, varsByScope[rulefacts.ScopePolicyA2A], "recipient")
	assert.Contains(t, varsByScope[rulefacts.ScopeTriggerChat], "sender")
	assert.Contains(t, varsByScope[rulefacts.ScopeTriggerChat], "recipient")

	// 5. Third-party identity lists: absent in out/in, present in a2a/trigger_chat.
	for _, pair := range [][2]string{
		{"Mentions", "agent_ids"},
		{"Mentions", "user_ids"},
		{"Conversation", "agent_participant_ids"},
		{"Conversation", "user_participant_ids"},
	} {
		assert.False(t, hasField(rulefacts.ScopePolicyOut, pair[0], pair[1]), "policy_out.%s must omit %s", pair[0], pair[1])
		assert.False(t, hasField(rulefacts.ScopePolicyIn, pair[0], pair[1]), "policy_in.%s must omit %s", pair[0], pair[1])
		assert.True(t, hasField(rulefacts.ScopePolicyA2A, pair[0], pair[1]), "policy_a2a.%s must include %s", pair[0], pair[1])
		assert.True(t, hasField(rulefacts.ScopeTriggerChat, pair[0], pair[1]), "trigger_chat.%s must include %s", pair[0], pair[1])
	}

	// 6. Post-persist-only fields: absent in policy scopes, present in trigger_chat.
	for _, fn := range []string{"id", "created_at"} {
		assert.False(t, hasField(rulefacts.ScopePolicyOut, "Message", fn))
		assert.False(t, hasField(rulefacts.ScopePolicyIn, "Message", fn))
		assert.False(t, hasField(rulefacts.ScopePolicyA2A, "Message", fn))
		assert.True(t, hasField(rulefacts.ScopeTriggerChat, "Message", fn))
	}

	// 7. Content-only field: absent in ALL scopes.
	for _, sc := range rulefacts.AllScopes {
		assert.False(t, hasField(sc, "Conversation", "unmentioned_agent_slugs"), "%s must omit content-only field", sc)
	}

	// 8. Exhaustive sweep over every field in Schema × every canonical scope.
	for _, sc := range rulefacts.AllScopes {
		for _, f := range rulefacts.Schema.Fields {
			dot := strings.LastIndexByte(f.Path, '.')
			if dot < 0 {
				_, declared := varsByScope[sc][f.Path]
				want := f.Visible.Has(sc) && (f.Content == nil || !f.Content.ContentOnly)
				assert.Equal(t, want, declared, "root %q visibility mismatch in %s", f.Path, sc)
				continue
			}
			parentField, ok := rulefacts.Schema.Lookup(f.Path[:dot])
			require.True(t, ok, "missing parent for %q", f.Path)
			if !parentField.Visible.Has(sc) {
				continue
			}
			fieldName := f.Path[dot+1:]
			want := f.Visible.Has(sc) && (f.Content == nil || !f.Content.ContentOnly)
			assert.Equal(t, want, hasField(sc, parentField.Type.ObjectName, fieldName),
				"field %q (%s.%s) visibility mismatch in %s", f.Path, parentField.Type.ObjectName, fieldName, sc)
		}
	}
}

func fullSampleFacts() rulefacts.Facts {
	ts := time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC)
	sender := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID:            "agent-1",
			Slug:          "dev-worker",
			Name:          "Dev Worker",
			ProjectID:     "proj-1",
			CreatedByKind: "user",
			CreatedByID:   "user-1",
			RootUserID:    "user-1",
			Labels:        map[string]string{"role": "developer"},
		},
		&rulefacts.AppliedConfigInput{
			TemplateID:   "tmpl-1",
			TemplateHash: "sha256:abc",
		},
		func() (string, rulefacts.TemplateLookupStatus) {
			return "developer", rulefacts.TemplateLookupOK
		},
	)
	recipient := rulefacts.End{
		Kind:      rulefacts.EndKindAgent,
		ID:        "agent-2",
		Slug:      "reviewer",
		ProjectID: "proj-2",
		Attributes: rulefacts.EndAttributes{
			Name:   "Reviewer",
			Labels: map[string]string{"role": "reviewer"},
		},
	}
	return rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			ID:         "msg-1",
			CreatedAt:  ts,
			Kind:       rulefacts.KindEvent,
			Type:       "system",
			Origin:     rulefacts.OriginTrigger,
			Body:       "deploy finished",
			Bytes:      15,
			BodySource: rulefacts.BodySourcePersisted,
			Event: &rulefacts.EventFacts{
				Type:          "trigger.fired",
				EventType:     "webhook.deploy",
				EventID:       "evt-1",
				FireID:        "fire-1",
				Status:        "SUCCEEDED",
				Reason:        "deploy succeeded",
				Subject:       "deploy:prod",
				TemplatedVars: []string{"event.payload.sha"},
				Source: &rulefacts.EventSource{
					Kind: "agent",
					ID:   "agent-1",
					Name: "dev-worker",
				},
			},
		},
		Sender:    &sender,
		Recipient: &recipient,
		Conversation: &rulefacts.ConversationFacts{
			Ref:                 "conv-1",
			ID:                  "conv-1",
			Kind:                "group",
			Surface:             "native",
			ProjectID:           "proj-1",
			ThreadID:            "thread-1",
			AgentCount:          2,
			UserCount:           1,
			AgentParticipantIDs: []string{"agent-1", "agent-2"},
			UserParticipantIDs:  []string{"user-1"},
		},
		Mentions: rulefacts.MentionsFacts{
			AgentCount: 1,
			UserCount:  1,
			AgentIDs:   []string{"agent-2"},
			UserIDs:    []string{"user-1"},
		},
		Delivery: rulefacts.DeliveryFacts{
			Surface:      "agent_dm",
			Via:          "direct",
			CrossProject: true,
		},
	}
}

// TestCompile_InvisibleFieldIs400 and TestInvisibleField_ErrorNamesScope pin
// R3 design §3.2 & §6 across ALL canonical scopes using registry-generated
// TypeSet and Declarations (no hand-built test env).
func TestInvisibleField_ErrorNamesScope(t *testing.T) {
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}
	facts := fullSampleFacts()

	engines := map[rulefacts.Scope]*celengine.Engine{
		rulefacts.ScopePolicyOut:   newScopedPolicyEngine(t, rulefacts.ScopePolicyOut),
		rulefacts.ScopePolicyIn:    newScopedPolicyEngine(t, rulefacts.ScopePolicyIn),
		rulefacts.ScopePolicyA2A:   newScopedPolicyEngine(t, rulefacts.ScopePolicyA2A),
		rulefacts.ScopeTriggerChat: newScopedPolicyEngine(t, rulefacts.ScopeTriggerChat),
	}

	type pathCase struct {
		name            string
		expr            string
		wantPath        string
		invisibleScopes []rulefacts.Scope
		visibleScopes   []rulefacts.Scope
		wantCategory    string
		wantReason      string
	}

	cases := []pathCase{
		// A1/TA-2 event fields
		{
			name:            "A1 event.subject",
			expr:            `message.event.subject == "deploy:prod"`,
			wantPath:        "message.event.subject",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "opposite-end/third-party rule",
		},
		{
			name:            "A1 event.reason",
			expr:            `message.event.reason == "deploy succeeded"`,
			wantPath:        "message.event.reason",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "opposite-end/third-party rule",
		},
		{
			name:            "A1 event.templated_vars",
			expr:            `"event.payload.sha" in message.event.templated_vars`,
			wantPath:        "message.event.templated_vars",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "opposite-end/third-party rule",
		},
		// A2 delivery.cross_project
		{
			name:            "A2 delivery.cross_project",
			expr:            `delivery.cross_project == true`,
			wantPath:        "delivery.cross_project",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "opposite-end rule",
		},
		// A3 conversation.thread_id
		{
			name:            "A3 conversation.thread_id",
			expr:            `conversation.thread_id == "thread-1"`,
			wantPath:        "conversation.thread_id",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "opposite-end/third-party rule",
		},
		// Opposite-end roots
		{
			name:            "opposite-end recipient in policy_out",
			expr:            `recipient.slug == "reviewer"`,
			wantPath:        "recipient",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyIn, rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryUnknownVariable,
			wantReason:      "opposite-end rule",
		},
		{
			name:            "opposite-end sender in policy_in",
			expr:            `sender.slug == "dev-worker"`,
			wantPath:        "sender",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryUnknownVariable,
			wantReason:      "opposite-end rule",
		},
		// Third-party identity lists
		{
			name:            "third-party mentions.agent_ids",
			expr:            `"agent-2" in mentions.agent_ids`,
			wantPath:        "mentions.agent_ids",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "third-party rule",
		},
		{
			name:            "third-party mentions.user_ids",
			expr:            `"user-1" in mentions.user_ids`,
			wantPath:        "mentions.user_ids",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "third-party rule",
		},
		{
			name:            "third-party conversation.agent_participant_ids",
			expr:            `"agent-2" in conversation.agent_participant_ids`,
			wantPath:        "conversation.agent_participant_ids",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "third-party rule",
		},
		{
			name:            "third-party conversation.user_participant_ids",
			expr:            `"user-1" in conversation.user_participant_ids`,
			wantPath:        "conversation.user_participant_ids",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "third-party rule",
		},
		// Post-persist-only fields
		{
			name:            "post-persist message.id",
			expr:            `message.id == "msg-1"`,
			wantPath:        "message.id",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn, rulefacts.ScopePolicyA2A},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "post-persist only",
		},
		{
			name:            "post-persist message.created_at",
			expr:            `message.created_at == timestamp("2026-11-28T19:00:00Z")`,
			wantPath:        "message.created_at",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn, rulefacts.ScopePolicyA2A},
			visibleScopes:   []rulefacts.Scope{rulefacts.ScopeTriggerChat},
			wantCategory:    celengine.CategoryType,
			wantReason:      "post-persist only",
		},
		// Content-only field
		{
			name:            "content-only conversation.unmentioned_agent_slugs",
			expr:            `"x" in conversation.unmentioned_agent_slugs`,
			wantPath:        "conversation.unmentioned_agent_slugs",
			invisibleScopes: []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyIn, rulefacts.ScopePolicyA2A, rulefacts.ScopeTriggerChat},
			visibleScopes:   nil,
			wantCategory:    celengine.CategoryType,
			wantReason:      "content-only field",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, sc := range tc.invisibleScopes {
				_, rawErr := engines[sc].Compile(tc.expr, boolKind)
				require.Error(t, rawErr, "%s must fail compile in %s", tc.wantPath, sc)
				formatted := rulefacts.FormatCompileError(sc, rawErr)
				var ce *celengine.CompileError
				require.ErrorAs(t, formatted, &ce)
				assert.Equal(t, tc.wantCategory, ce.Category, "scope %s", sc)
				assert.GreaterOrEqual(t, ce.Line, 1, "scope %s", sc)
				assert.GreaterOrEqual(t, ce.Column, 1, "scope %s", sc)
				wantMsg := tc.wantPath + " is not visible in " + string(sc) + " (" + tc.wantReason + ")"
				assert.Equal(t, wantMsg, ce.Message, "scope %s", sc)
			}

			for _, sc := range tc.visibleScopes {
				prog, err := engines[sc].Compile(tc.expr, boolKind)
				require.NoError(t, err, "%s must compile in %s", tc.wantPath, sc)

				var act map[string]any
				if sc == rulefacts.ScopeTriggerChat {
					// NamingPolicy binds top-level sender/recipient/message/conversation/mentions/delivery.
					act = map[string]any{
						"message":      rulefacts.MessageObject(sc, facts.Message, nil),
						"sender":       rulefacts.EndObject(sc, *facts.Sender),
						"recipient":    rulefacts.EndObject(sc, *facts.Recipient),
						"conversation": rulefacts.ConversationObject(sc, *facts.Conversation),
						"mentions":     rulefacts.MentionsObject(sc, facts.Mentions),
						"delivery":     rulefacts.DeliveryObject(sc, facts.Delivery),
					}
				} else {
					act = rulefacts.ProjectObjects(facts, sc)
				}
				res, _, err := prog.Eval(context.Background(), act)
				require.NoError(t, err, "%s must evaluate cleanly in %s", tc.wantPath, sc)
				b, err := res.Bool()
				require.NoError(t, err)
				assert.True(t, b, "%s must evaluate to true in %s", tc.expr, sc)
			}
		})
	}

	// Plain typo keeps bare undefined-field wording (not rewritten as scope invisibility).
	for _, sc := range []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyA2A} {
		_, rawErr := engines[sc].Compile(`sender.bogus == "x"`, boolKind)
		require.Error(t, rawErr)
		formatted := rulefacts.FormatCompileError(sc, rawErr)
		var ce *celengine.CompileError
		require.ErrorAs(t, formatted, &ce)
		assert.Contains(t, ce.Message, "undefined field 'bogus'")
		assert.NotContains(t, ce.Message, "is not visible in")
	}
}

type envTypesVersionGoldenEntry struct {
	EnvName      string           `json:"env_name"`
	Version      int              `json:"version"`
	Declarations []goldenDecl     `json:"declarations"`
	Types        []goldenTypeDecl `json:"types"`
}

func currentEnvTypesVersionEntries(version int) map[string]envTypesVersionGoldenEntry {
	entries := make(map[string]envTypesVersionGoldenEntry, len(rulefacts.AllScopes))
	for _, sc := range rulefacts.AllScopes {
		naming := rulefacts.NamingPolicy
		if sc == rulefacts.ScopeTriggerChat {
			naming = rulefacts.NamingTrigger
		}
		rawDecls := rulefacts.Declarations(sc, naming)
		gd := make([]goldenDecl, 0, len(rawDecls))
		for _, d := range rawDecls {
			gd = append(gd, goldenDecl{Name: d.Name, Type: d.Type.String()})
		}
		key := fmt.Sprintf("%s@v%d", sc, version)
		entries[key] = envTypesVersionGoldenEntry{
			EnvName:      string(sc),
			Version:      version,
			Declarations: gd,
			Types:        serializeTypeSet(rulefacts.TypeSet(sc)),
		}
	}
	return entries
}

// verifyAppendOnlyEnvTypesGolden checks current entries against the append-only
// golden file at path. Existing (env_name, version) entries are IMMUTABLE:
// if an entry already exists with different content, this returns an error EVEN
// WHEN update is true. update may ONLY append entries for a brand-new version.
func verifyAppendOnlyEnvTypesGolden(path string, current map[string]envTypesVersionGoldenEntry, update bool) error {
	existing := make(map[string]envTypesVersionGoldenEntry)
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) || !update {
			return fmt.Errorf("golden file %s missing or unreadable (%w); bump SchemaVersion and run with -update", path, err)
		}
	} else if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &existing); err != nil {
			return fmt.Errorf("golden file %s invalid JSON: %w", path, err)
		}
	}

	keys := make([]string, 0, len(current))
	for k := range current {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	added := false
	for _, k := range keys {
		got := current[k]
		if want, ok := existing[k]; ok {
			wantJSON, err := json.MarshalIndent(want, "", "  ")
			if err != nil {
				return err
			}
			gotJSON, err := json.MarshalIndent(got, "", "  ")
			if err != nil {
				return err
			}
			if string(wantJSON) != string(gotJSON) {
				return fmt.Errorf("type set/declarations changed for %s without bumping SchemaVersion (currently %d): existing golden entries are append-only and cannot be overwritten with -update; bump SchemaVersion first", k, got.Version)
			}
			continue
		}
		if !update {
			return fmt.Errorf("missing version entry %s in %s; run with -update after bumping SchemaVersion", k, path)
		}
		existing[k] = got
		added = true
	}

	if added {
		out, err := json.MarshalIndent(existing, "", "  ")
		if err != nil {
			return err
		}
		out = append(out, '\n')
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, out, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// TestEnvTypesChangeRequiresVersionBump pins R3 design §3.2 & §6 (and R1):
// the env-version golden is APPEND-ONLY and keyed by "<env_name>@v<version>".
// Any change to TypeSet or Declarations without bumping SchemaVersion fails
// BOTH normal test runs AND `-update` runs (existing version entries are never
// overwritten).
func TestEnvTypesChangeRequiresVersionBump(t *testing.T) {
	path := filepath.Join("testdata", "env_types_versions.golden.json")
	current := currentEnvTypesVersionEntries(rulefacts.Schema.Version)
	err := verifyAppendOnlyEnvTypesGolden(path, current, *updateGoldens)
	require.NoError(t, err)
}

// TestEnvTypesVersionGolden_EnforcesAppendOnly pins all four R1 cases:
// (a) visibility-only change + -update without bump -> FAIL;
// (b) added field + -update without bump -> FAIL;
// (c) changed field type + -update without bump -> FAIL;
// (d) version bump + -update -> PASS with v1 entry preserved byte-identical.
func TestEnvTypesVersionGolden_EnforcesAppendOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env_types_versions.golden.json")

	// Seed v1.
	v1 := currentEnvTypesVersionEntries(1)
	require.NoError(t, verifyAppendOnlyEnvTypesGolden(path, v1, true))
	v1BytesBefore, err := os.ReadFile(path)
	require.NoError(t, err)

	// (a) Visibility-only change (e.g. thread_id leaked into policy_out.Conversation), no bump, with update=true.
	mutVis := currentEnvTypesVersionEntries(1)
	entry := mutVis["policy_out@v1"]
	for i := range entry.Types {
		if entry.Types[i].Name == "policy_out.Conversation" {
			entry.Types[i].Fields["thread_id"] = "string"
		}
	}
	mutVis["policy_out@v1"] = entry
	err = verifyAppendOnlyEnvTypesGolden(path, mutVis, true)
	require.Error(t, err, "visibility-only change without bump must fail even with -update")
	assert.Contains(t, err.Error(), "without bumping SchemaVersion")

	// (b) Added field without bump, with update=true.
	mutAdd := currentEnvTypesVersionEntries(1)
	entry = mutAdd["policy_out@v1"]
	for i := range entry.Types {
		if entry.Types[i].Name == "policy_out.Delivery" {
			entry.Types[i].Fields["extra"] = "string"
		}
	}
	mutAdd["policy_out@v1"] = entry
	err = verifyAppendOnlyEnvTypesGolden(path, mutAdd, true)
	require.Error(t, err, "added field without bump must fail even with -update")

	// (c) Changed field type without bump, with update=true.
	mutType := currentEnvTypesVersionEntries(1)
	entry = mutType["policy_out@v1"]
	for i := range entry.Types {
		if entry.Types[i].Name == "policy_out.Message" {
			entry.Types[i].Fields["artifact_count"] = "string"
		}
	}
	mutType["policy_out@v1"] = entry
	err = verifyAppendOnlyEnvTypesGolden(path, mutType, true)
	require.Error(t, err, "changed field type without bump must fail even with -update")

	// File must be completely unchanged after all three rejected updates.
	v1BytesAfter, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(v1BytesBefore), string(v1BytesAfter), "rejected -update must not modify the golden file")

	// (d) Version bump to v2 + update=true succeeds and preserves v1 byte-identical.
	v2 := currentEnvTypesVersionEntries(2)
	entry = v2["policy_out@v2"]
	for i := range entry.Types {
		if entry.Types[i].Name == "policy_out.Delivery" {
			entry.Types[i].Fields["extra"] = "string"
		}
	}
	v2["policy_out@v2"] = entry
	require.NoError(t, verifyAppendOnlyEnvTypesGolden(path, v2, true))

	// Re-read and verify v1 is still intact alongside v2.
	require.NoError(t, verifyAppendOnlyEnvTypesGolden(path, v1, false))
	require.NoError(t, verifyAppendOnlyEnvTypesGolden(path, v2, false))
}

// TestCompile_InvisibleFieldIs400 pins design §6: statically invisible fields
// fail at compile time with CategoryType, line >= 1, column >= 1 in policy_out
// and policy_in, and compile cleanly in policy_a2a.
func TestCompile_InvisibleFieldIs400(t *testing.T) {
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}
	outEng := newScopedPolicyEngine(t, rulefacts.ScopePolicyOut)
	inEng := newScopedPolicyEngine(t, rulefacts.ScopePolicyIn)
	a2aEng := newScopedPolicyEngine(t, rulefacts.ScopePolicyA2A)

	for _, expr := range []string{
		`message.event.subject == "deploy:prod"`,
		`delivery.cross_project == true`,
		`conversation.thread_id == "thread-1"`,
	} {
		for _, eng := range []*celengine.Engine{outEng, inEng} {
			_, err := eng.Compile(expr, boolKind)
			require.Error(t, err, expr)
			var ce *celengine.CompileError
			require.ErrorAs(t, err, &ce)
			assert.Equal(t, celengine.CategoryType, ce.Category)
			assert.GreaterOrEqual(t, ce.Line, 1)
			assert.GreaterOrEqual(t, ce.Column, 1)
		}
		_, err := a2aEng.Compile(expr, boolKind)
		require.NoError(t, err, "%s must compile in policy_a2a", expr)
	}
}

// TestCompile_UnknownFieldIs400 pins design §6: unknown field names fail at
// compile time with CategoryType and line/column, keeping bare undefined-field
// wording (not rewritten as scope invisibility).
func TestCompile_UnknownFieldIs400(t *testing.T) {
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}
	for _, sc := range []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyA2A} {
		eng := newScopedPolicyEngine(t, sc)
		_, rawErr := eng.Compile(`message.totally_unknown == "x"`, boolKind)
		require.Error(t, rawErr)
		formatted := rulefacts.FormatCompileError(sc, rawErr)
		var ce *celengine.CompileError
		require.ErrorAs(t, formatted, &ce)
		assert.Equal(t, celengine.CategoryType, ce.Category)
		assert.GreaterOrEqual(t, ce.Line, 1)
		assert.GreaterOrEqual(t, ce.Column, 1)
		assert.Contains(t, ce.Message, "undefined field 'totally_unknown'")
		assert.NotContains(t, ce.Message, "is not visible in")
	}
}

// TestCompile_NoObjectConstruction pins design §6 on the rulefacts side:
// constructing any generated scope object type in a rule is refused at compile.
func TestCompile_NoObjectConstruction(t *testing.T) {
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}
	for _, tc := range []struct {
		scope rulefacts.Scope
		expr  string
	}{
		{rulefacts.ScopePolicyOut, `policy_out.End{id: "forged"}.id == "forged"`},
		{rulefacts.ScopePolicyIn, `policy_in.Delivery{surface: "x"}.surface == "x"`},
		{rulefacts.ScopePolicyA2A, `policy_a2a.PrincipalRef{id: "u1"}.id == "u1"`},
	} {
		eng := newScopedPolicyEngine(t, tc.scope)
		_, err := eng.Compile(tc.expr, boolKind)
		require.Error(t, err, tc.expr)
		var ce *celengine.CompileError
		require.ErrorAs(t, err, &ce)
		assert.Equal(t, celengine.CategoryType, ce.Category)
		assert.Contains(t, ce.Message, "cannot be constructed")
	}
}

func TestVerticalSlice_R3b_AllScopes(t *testing.T) {
	facts := fullSampleFacts()
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	// policy_a2a
	a2aEng := newScopedPolicyEngine(t, rulefacts.ScopePolicyA2A)
	expr := `sender.kind == "agent" && sender.id == "agent-1" && sender.slug == "dev-worker" && sender.created_by.id == "user-1" && sender.root_user_id == "user-1" && sender.attributes.template == "developer" && sender.attributes.template_lookup == "ok" && sender.attributes.labels["role"] == "developer" && has(sender.attributes.template) && !has(recipient.created_by) && !has(recipient.root_user_id) && !has(recipient.attributes.template) && delivery.cross_project && conversation.thread_id == "thread-1" && message.event.subject == "deploy:prod"`
	prog, err := a2aEng.Compile(expr, boolKind)
	require.NoError(t, err)
	res, _, err := prog.Eval(context.Background(), rulefacts.ProjectObjects(facts, rulefacts.ScopePolicyA2A))
	require.NoError(t, err)
	matched, err := res.Bool()
	require.NoError(t, err)
	assert.True(t, matched)

	// trigger_chat with NamingTrigger (`event` map carrying typed objects matching contract v1 §3.6)
	trigEng := newScopedTriggerEngine(t)
	tProg, err := trigEng.Compile(
		`event.message.id == "msg-1" && has(event.message.created_at) && event.actor.attributes.template == "developer" && event.target.slug == "reviewer" && event.message.context.delivery.cross_project && event.message.context.conversation.thread_id == "thread-1" && "agent-2" in event.message.context.mentions.agent_ids`,
		boolKind,
	)
	require.NoError(t, err)
	tRes, _, err := tProg.Eval(context.Background(), map[string]any{
		"event": rulefacts.ProjectObjects(facts, rulefacts.ScopeTriggerChat),
	})
	require.NoError(t, err)
	tMatched, err := tRes.Bool()
	require.NoError(t, err)
	assert.True(t, tMatched)
}

func objectActivationToMap(v any) any {
	switch x := v.(type) {
	case *rulefacts.Object:
		return x.ObjectFields()
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, mv := range x {
			out[k] = objectActivationToMap(mv)
		}
		return out
	default:
		return v
	}
}

func collectMapPaths(prefix string, v any, out map[string]struct{}) {
	m, ok := v.(map[string]any)
	if !ok {
		if prefix != "" {
			out[prefix] = struct{}{}
		}
		return
	}
	if prefix != "" {
		out[prefix] = struct{}{}
	}
	for k, mv := range m {
		p := k
		if prefix != "" {
			p = prefix + "." + k
		}
		collectMapPaths(p, mv, out)
	}
}

// TestTriggerChat_ProjectAndProjectObjectsPathParity pins O1 (contract v1 §3.6):
// the same fixture through Project(trigger_chat).Map() and
// ProjectObjects(trigger_chat) exposes the exact same path set (with
// conversation, mentions, and delivery under message.context).
func TestTriggerChat_ProjectAndProjectObjectsPathParity(t *testing.T) {
	full := fullSampleFacts()
	noConv := fullSampleFacts()
	noConv.Conversation = nil
	noConv.Recipient = nil

	for _, tc := range []struct {
		name  string
		facts rulefacts.Facts
	}{
		{name: "full", facts: full},
		{name: "without_conversation_and_target", facts: noConv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapProj := rulefacts.Project(tc.facts, rulefacts.ScopeTriggerChat).Map()
			objProj := objectActivationToMap(rulefacts.ProjectObjects(tc.facts, rulefacts.ScopeTriggerChat))

			mapPaths := make(map[string]struct{})
			objPaths := make(map[string]struct{})
			collectMapPaths("", mapProj, mapPaths)
			collectMapPaths("", objProj, objPaths)

			assert.Equal(t, mapPaths, objPaths, "Project and ProjectObjects must expose identical paths for trigger_chat")
		})
	}
}

// TestObject_AbsentIsError_NeverZero pins R3 design §3.3 (G3 / constraint 5)
// across all canonical scopes: lookup failure or absent optional fields yield
// has() == false and missing_input on direct read, NEVER a zero value.
func TestObject_AbsentIsError_NeverZero(t *testing.T) {
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	failedLookupEnd := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID:        "agent-2",
			Slug:      "worker-2",
			Name:      "Worker 2",
			ProjectID: "proj-1",
		},
		&rulefacts.AppliedConfigInput{TemplateID: "tmpl-2"},
		func() (string, rulefacts.TemplateLookupStatus) {
			return "", rulefacts.TemplateLookupError
		},
	)

	for _, sc := range []rulefacts.Scope{rulefacts.ScopePolicyOut, rulefacts.ScopePolicyA2A} {
		t.Run(string(sc), func(t *testing.T) {
			eng := newScopedPolicyEngine(t, sc)
			act := rulefacts.ProjectObjects(rulefacts.Facts{
				Message: rulefacts.MessageFacts{
					Kind:       rulefacts.KindText,
					Type:       "chat",
					Origin:     rulefacts.OriginAgent,
					Body:       "hi",
					BodySource: rulefacts.BodySourceEvaluatedInput,
				},
				Sender: &failedLookupEnd,
			}, sc)

			// has() must be false on every absent field.
			for _, expr := range []string{
				`has(sender.attributes.template)`,
				`has(sender.created_by)`,
				`has(sender.created_by) && has(sender.created_by.id)`,
				`has(sender.root_user_id)`,
				`has(message.event)`,
			} {
				prog, err := eng.Compile(expr, boolKind)
				require.NoError(t, err, expr)
				res, _, err := prog.Eval(context.Background(), act)
				require.NoError(t, err, expr)
				b, err := res.Bool()
				require.NoError(t, err)
				assert.False(t, b, "expected has() == false for %s", expr)
			}

			// Direct read of any absent field must return ReasonMissingInput, never "".
			for _, expr := range []string{
				`sender.attributes.template == ""`,
				`sender.created_by.id == ""`,
				`sender.root_user_id == ""`,
				`message.event.type == ""`,
			} {
				prog, err := eng.Compile(expr, boolKind)
				require.NoError(t, err, expr)
				res, _, err := prog.Eval(context.Background(), act)
				require.Error(t, err, "expected missing_input error for %s", expr)
				assert.Nil(t, res)
				var evalErr *celengine.EvalError
				require.ErrorAs(t, err, &evalErr)
				assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
			}
		})
	}
}

// TestValueDependent_AbsentByValue pins R3 design §3.4 & §6:
// value_dependent fields (message.event.source.id/name, conversation.id/ref)
// stay declared in policy_out/policy_in, are absent at runtime when their value
// would reveal an opposite end or third party, and are present otherwise.
func TestValueDependent_AbsentByValue(t *testing.T) {
	eng := newScopedPolicyEngine(t, rulefacts.ScopePolicyOut)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	sender := rulefacts.End{Kind: rulefacts.EndKindAgent, ID: "agent-1", Slug: "dev", ProjectID: "proj-1"}

	// 1. Third-party event source -> source.id absent in policy_out.
	thirdPartyFacts := rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			Kind:       rulefacts.KindEvent,
			Type:       "system",
			Origin:     rulefacts.OriginTrigger,
			BodySource: rulefacts.BodySourceEvaluatedInput,
			Event: &rulefacts.EventFacts{
				Type: "trigger.fired",
				Source: &rulefacts.EventSource{
					Kind: "agent",
					ID:   "agent-other",
					Name: "other-agent",
				},
			},
		},
		Sender: &sender,
		Conversation: &rulefacts.ConversationFacts{
			Ref:       "dm:agent:agent-1:agent:agent-other",
			ID:        "conv-dm-1",
			Kind:      "direct",
			Surface:   "native",
			ProjectID: "proj-1",
		},
	}
	tpAct := rulefacts.ProjectObjects(thirdPartyFacts, rulefacts.ScopePolicyOut)

	guardExpr := `has(message.event.source.id) && message.event.source.id == sender.id`
	guardProg, err := eng.Compile(guardExpr, boolKind)
	require.NoError(t, err)
	res, _, err := guardProg.Eval(context.Background(), tpAct)
	require.NoError(t, err)
	b, err := res.Bool()
	require.NoError(t, err)
	assert.False(t, b, "third-party source.id must yield false under has() guard")

	// Direct unguarded read yields missing_input.
	for _, expr := range []string{
		`message.event.source.id == ""`,
		`conversation.id == ""`,
		`conversation.ref == ""`,
	} {
		p, err := eng.Compile(expr, boolKind)
		require.NoError(t, err)
		_, _, err = p.Eval(context.Background(), tpAct)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr, expr)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
	}

	// 2. Visible-end event source + group conversation -> present in policy_out.
	selfFacts := thirdPartyFacts
	selfFacts.Message.Event = &rulefacts.EventFacts{
		Type: "trigger.fired",
		Source: &rulefacts.EventSource{
			Kind: "agent",
			ID:   "agent-1",
			Name: "dev",
		},
	}
	selfFacts.Conversation = &rulefacts.ConversationFacts{
		Ref:       "conv-group-1",
		ID:        "conv-group-1",
		Kind:      "group",
		Surface:   "native",
		ProjectID: "proj-1",
	}
	selfAct := rulefacts.ProjectObjects(selfFacts, rulefacts.ScopePolicyOut)

	res, _, err = guardProg.Eval(context.Background(), selfAct)
	require.NoError(t, err)
	b, err = res.Bool()
	require.NoError(t, err)
	assert.True(t, b, "visible-end source.id must match under has() guard")

	convProg, err := eng.Compile(`has(conversation.id) && conversation.id == "conv-group-1" && conversation.ref == "conv-group-1"`, boolKind)
	require.NoError(t, err)
	res, _, err = convProg.Eval(context.Background(), selfAct)
	require.NoError(t, err)
	b, err = res.Bool()
	require.NoError(t, err)
	assert.True(t, b)

	// 3. policy_in (visible end = recipient; N2): third-party/sender source.id
	// and direct-DM conversation.id/ref are absent; recipient source.id and
	// group conversation.id/ref are present.
	inEng := newScopedPolicyEngine(t, rulefacts.ScopePolicyIn)
	recipient := rulefacts.End{Kind: rulefacts.EndKindAgent, ID: "agent-2", Slug: "reviewer", ProjectID: "proj-1"}

	inAbsentFacts := rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			Kind:       rulefacts.KindEvent,
			Type:       "system",
			Origin:     rulefacts.OriginTrigger,
			BodySource: rulefacts.BodySourceEvaluatedInput,
			Event: &rulefacts.EventFacts{
				Type: "trigger.fired",
				Source: &rulefacts.EventSource{
					Kind: "agent",
					ID:   "agent-1", // sender, NOT visible end (recipient)
					Name: "dev",
				},
			},
		},
		Sender:    &sender,
		Recipient: &recipient,
		Conversation: &rulefacts.ConversationFacts{
			Ref:       "dm:agent:agent-1:agent:agent-2",
			ID:        "conv-dm-1",
			Kind:      "direct",
			Surface:   "native",
			ProjectID: "proj-1",
		},
	}
	inAbsentAct := rulefacts.ProjectObjects(inAbsentFacts, rulefacts.ScopePolicyIn)
	inGuardProg, err := inEng.Compile(`has(message.event.source.id) && message.event.source.id == recipient.id`, boolKind)
	require.NoError(t, err)
	res, _, err = inGuardProg.Eval(context.Background(), inAbsentAct)
	require.NoError(t, err)
	b, err = res.Bool()
	require.NoError(t, err)
	assert.False(t, b, "policy_in must omit sender's event.source.id")

	for _, expr := range []string{`message.event.source.id == ""`, `conversation.id == ""`, `conversation.ref == ""`} {
		p, err := inEng.Compile(expr, boolKind)
		require.NoError(t, err)
		_, _, err = p.Eval(context.Background(), inAbsentAct)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr, expr)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
	}

	inSelfFacts := inAbsentFacts
	inSelfFacts.Message.Event = &rulefacts.EventFacts{
		Type: "trigger.fired",
		Source: &rulefacts.EventSource{
			Kind: "agent",
			ID:   "agent-2", // matches visible end (recipient)
			Name: "reviewer",
		},
	}
	inSelfFacts.Conversation = &rulefacts.ConversationFacts{
		Ref:       "conv-group-2",
		ID:        "conv-group-2",
		Kind:      "group",
		Surface:   "native",
		ProjectID: "proj-1",
	}
	inSelfAct := rulefacts.ProjectObjects(inSelfFacts, rulefacts.ScopePolicyIn)
	res, _, err = inGuardProg.Eval(context.Background(), inSelfAct)
	require.NoError(t, err)
	b, err = res.Bool()
	require.NoError(t, err)
	assert.True(t, b, "policy_in must expose recipient's own event.source.id")

	inConvProg, err := inEng.Compile(`has(conversation.id) && conversation.id == "conv-group-2" && conversation.ref == "conv-group-2"`, boolKind)
	require.NoError(t, err)
	res, _, err = inConvProg.Eval(context.Background(), inSelfAct)
	require.NoError(t, err)
	b, err = res.Bool()
	require.NoError(t, err)
	assert.True(t, b)
}

func TestCanonicalScopeDeclarations_MatchTypeSet(t *testing.T) {
	// Canonical scopes under NamingPolicy emit declared object types matching TypeSet.
	for _, sc := range rulefacts.AllScopes {
		vars := rulefacts.Declarations(sc, rulefacts.NamingPolicy)
		require.NotEmpty(t, vars, "expected policy declarations for %s", sc)
		typeNames := make([]string, 0)
		for _, d := range rulefacts.TypeSet(sc) {
			typeNames = append(typeNames, d.Name)
		}
		for _, v := range vars {
			assert.True(t, strings.HasPrefix(v.Type.String(), "object("+string(sc)+"."),
				"scope %s variable %q must be object-typed, got %s", sc, v.Name, v.Type.String())
			inner := strings.TrimSuffix(strings.TrimPrefix(v.Type.String(), "object("), ")")
			assert.True(t, slices.Contains(typeNames, inner),
				"scope %s variable %q references type %q not in TypeSet", sc, v.Name, inner)
		}
	}

	// NamingTrigger keeps `event` as map(string, dyn).
	trigVars := rulefacts.Declarations(rulefacts.ScopeTriggerChat, rulefacts.NamingTrigger)
	require.Len(t, trigVars, 1)
	assert.Equal(t, "event", trigVars[0].Name)
	assert.Equal(t, "map(string, dyn)", trigVars[0].Type.String())
}

// TestObject_NilFieldIsAbsent pins R1: NewObject treats both untyped nil and
// typed-nil *Object values as absent so Has/has() return false and reads yield
// ReasonMissingInput — never null.
func TestObject_NilFieldIsAbsent(t *testing.T) {
	eng := newScopedPolicyEngine(t, rulefacts.ScopePolicyA2A)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	obj := rulefacts.NewObject("policy_a2a.End", map[string]any{
		"id":           "x",
		"root_user_id": nil,
		"created_by":   (*rulefacts.Object)(nil),
	})

	assert.False(t, obj.Has("root_user_id"))
	assert.False(t, obj.Has("created_by"))
	_, ok := obj.Get("root_user_id")
	assert.False(t, ok)
	_, ok = obj.Get("created_by")
	assert.False(t, ok)

	act := map[string]any{"sender": obj}
	for _, expr := range []string{
		`has(sender.root_user_id)`,
		`has(sender.created_by)`,
		`has(sender.created_by) && has(sender.created_by.id)`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.NoError(t, err, expr)
		b, err := res.Bool()
		require.NoError(t, err)
		assert.False(t, b, "nil field must yield has()==false for %s", expr)
	}

	for _, expr := range []string{
		`sender.root_user_id == ""`,
		`string(sender.root_user_id) == "null"`,
		`sender.created_by.id == ""`,
		`has(sender.created_by.id)`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.Error(t, err, "nil field must yield missing_input for %s", expr)
		assert.Nil(t, res)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
	}
}

// TestObjectBuilders_RN2_NilVsEmptyMapsAndSlices pins RN2 at NewObject and the
// rulefacts Object builders: an empty non-nil map or slice is PRESENT
// (has() == true, size() == 0); a nil map or slice is ABSENT (has() == false,
// direct read yields missing_input).
func TestObjectBuilders_RN2_NilVsEmptyMapsAndSlices(t *testing.T) {
	eng := newScopedPolicyEngine(t, rulefacts.ScopePolicyA2A)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	// 1. Direct NewObject: nil map/slice omitted; empty non-nil map/slice retained.
	nilAttrs := rulefacts.NewObject("policy_a2a.EndAttributes", map[string]any{
		"name":   "nil-labels",
		"labels": map[string]string(nil),
	})
	assert.False(t, nilAttrs.Has("labels"), "nil map must be absent in NewObject")

	emptyAttrs := rulefacts.NewObject("policy_a2a.EndAttributes", map[string]any{
		"name":   "empty-labels",
		"labels": map[string]string{},
	})
	assert.True(t, emptyAttrs.Has("labels"), "empty non-nil map must be present in NewObject")

	nilEvent := rulefacts.NewObject("policy_a2a.Event", map[string]any{
		"type":           "trigger.fired",
		"templated_vars": []string(nil),
	})
	assert.False(t, nilEvent.Has("templated_vars"), "nil slice must be absent in NewObject")

	emptyEvent := rulefacts.NewObject("policy_a2a.Event", map[string]any{
		"type":           "trigger.fired",
		"templated_vars": []string{},
	})
	assert.True(t, emptyEvent.Has("templated_vars"), "empty non-nil slice must be present in NewObject")

	// Verify CEL eval distinguishes nil (absent -> missing_input) vs empty non-nil (present -> size 0).
	nilEnd := rulefacts.NewObject("policy_a2a.End", map[string]any{"id": "a1", "attributes": nilAttrs})
	emptyEnd := rulefacts.NewObject("policy_a2a.End", map[string]any{"id": "a2", "attributes": emptyAttrs})

	hasLabelsProg, err := eng.Compile(`has(sender.attributes.labels)`, boolKind)
	require.NoError(t, err)
	sizeLabelsProg, err := eng.Compile(`size(sender.attributes.labels) == 0`, boolKind)
	require.NoError(t, err)

	res, _, err := hasLabelsProg.Eval(context.Background(), map[string]any{"sender": nilEnd})
	require.NoError(t, err)
	b, _ := res.Bool()
	assert.False(t, b)

	_, _, err = sizeLabelsProg.Eval(context.Background(), map[string]any{"sender": nilEnd})
	var evalErr *celengine.EvalError
	require.ErrorAs(t, err, &evalErr)
	assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason)

	res, _, err = hasLabelsProg.Eval(context.Background(), map[string]any{"sender": emptyEnd})
	require.NoError(t, err)
	b, _ = res.Bool()
	assert.True(t, b)

	res, _, err = sizeLabelsProg.Eval(context.Background(), map[string]any{"sender": emptyEnd})
	require.NoError(t, err)
	b, _ = res.Bool()
	assert.True(t, b)

	// 2. Object builders (EndObject, ConversationObject, MentionsObject, MessageObject):
	// EndObject normalizes Labels to empty non-nil map (present, size 0).
	builtEnd := rulefacts.EndObject(rulefacts.ScopePolicyA2A, rulefacts.End{
		Kind: rulefacts.EndKindAgent, ID: "a-1", Slug: "s",
	})
	builtAttrsAny, ok := builtEnd.Get("attributes")
	require.True(t, ok)
	assert.True(t, builtAttrsAny.(*rulefacts.Object).Has("labels"))

	// ConversationObject and MentionsObject emit empty non-nil slices in a2a (present, size 0),
	// and omit them completely in policy_out (absent).
	convA2A := rulefacts.ConversationObject(rulefacts.ScopePolicyA2A, rulefacts.ConversationFacts{Kind: "group"})
	assert.True(t, convA2A.Has("agent_participant_ids"))
	assert.True(t, convA2A.Has("user_participant_ids"))
	convOut := rulefacts.ConversationObject(rulefacts.ScopePolicyOut, rulefacts.ConversationFacts{Kind: "group"})
	assert.False(t, convOut.Has("agent_participant_ids"))
	assert.False(t, convOut.Has("user_participant_ids"))

	mentionsA2A := rulefacts.MentionsObject(rulefacts.ScopePolicyA2A, rulefacts.MentionsFacts{})
	assert.True(t, mentionsA2A.Has("agent_ids"))
	assert.True(t, mentionsA2A.Has("user_ids"))
	mentionsOut := rulefacts.MentionsObject(rulefacts.ScopePolicyOut, rulefacts.MentionsFacts{})
	assert.False(t, mentionsOut.Has("agent_ids"))
	assert.False(t, mentionsOut.Has("user_ids"))

	// MessageObject omits templated_vars when empty/nil even in a2a.
	msgA2A := rulefacts.MessageObject(rulefacts.ScopePolicyA2A, rulefacts.MessageFacts{
		Kind:  rulefacts.KindEvent,
		Event: &rulefacts.EventFacts{Type: "trigger.fired"},
	}, nil)
	evAny, ok := msgA2A.Get("event")
	require.True(t, ok)
	assert.False(t, evAny.(*rulefacts.Object).Has("templated_vars"))
}

// TestObject_Immutability pins O5: nested *Object values are returned directly
// without deep-cloning, while mutating input or returned maps/slices cannot
// mutate the Object.
func TestObject_Immutability(t *testing.T) {
	labels := map[string]string{"role": "developer"}
	attrs := rulefacts.NewObject("policy_a2a.EndAttributes", map[string]any{
		"name":   "Dev Worker",
		"labels": labels,
	})
	end := rulefacts.NewObject("policy_a2a.End", map[string]any{
		"id":         "agent-1",
		"attributes": attrs,
	})

	// 1. Mutating the input map passed to NewObject must not affect the Object.
	labels["role"] = "mutated-input"
	gotAttrsAny, ok := end.Get("attributes")
	require.True(t, ok)
	gotAttrs, ok := gotAttrsAny.(*rulefacts.Object)
	require.True(t, ok)

	// 2. Get returns the same immutable *Object pointer without deep-cloning.
	gotAttrsAgain, ok := end.Get("attributes")
	require.True(t, ok)
	assert.Same(t, gotAttrs, gotAttrsAgain, "nested *Object should be returned without cloning")

	// 3. Mutating a map returned by Get must not affect the Object.
	gotLabelsAny, ok := gotAttrs.Get("labels")
	require.True(t, ok)
	gotLabels, ok := gotLabelsAny.(map[string]string)
	require.True(t, ok)
	assert.Equal(t, "developer", gotLabels["role"])
	gotLabels["role"] = "mutated-return"

	gotLabelsAgainAny, ok := gotAttrs.Get("labels")
	require.True(t, ok)
	assert.Equal(t, "developer", gotLabelsAgainAny.(map[string]string)["role"])
}

// TestTypeSet_StructuralEqualityCheck pins O7 across all canonical scopes:
// typeSetForFields succeeds when two paths share a scoped type name with
// identical visible fields (sender and recipient in policy_a2a/trigger_chat),
// and fails when two paths with the same scoped type name have conflicting
// field sets.
func TestTypeSet_StructuralEqualityCheck(t *testing.T) {
	allRoots := []string{"message", "sender", "recipient", "conversation", "mentions", "delivery"}
	for _, sc := range rulefacts.AllScopes {
		decls, err := rulefacts.ExportTypeSetForFields(sc, rulefacts.Schema.Fields, allRoots)
		require.NoError(t, err, "scope %s must pass structural equality across all roots", sc)
		require.NotEmpty(t, decls, "scope %s must produce types", sc)
	}

	// Conflicting definitions for the same scoped type name must error in every canonical scope.
	for _, sc := range rulefacts.AllScopes {
		conflicting := []rulefacts.Field{
			{Path: "a", Type: rulefacts.TypeObject("Dup"), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: sc.Bit(), Since: 1},
			{Path: "a.x", Type: rulefacts.TypeString(), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: sc.Bit(), Since: 1},
			{Path: "b", Type: rulefacts.TypeObject("Dup"), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: sc.Bit(), Since: 1},
			{Path: "b.x", Type: rulefacts.TypeString(), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: sc.Bit(), Since: 1},
			{Path: "b.y", Type: rulefacts.TypeInt(), Grade: rulefacts.GradeAuthority, IdentityRef: rulefacts.IdentityRefNone, Producer: "test", Visible: sc.Bit(), Since: 1},
		}
		_, err := rulefacts.ExportTypeSetForFields(sc, conflicting, []string{"a", "b"})
		require.Error(t, err, "scope %s must reject conflicting field sets", sc)
		assert.Contains(t, err.Error(), "conflicting field sets")
	}
}

// TestDynErasure_UndeclaredRootStillCompileError pins O4 (R3 design §1 G1, §6)
// using registry-generated TypeSet and Declarations: CEL dyn() erasure only
// affects field selects on declared roots; an undeclared root (recipient in
// policy_out, sender in policy_in) is still a compile error.
func TestDynErasure_UndeclaredRootStillCompileError(t *testing.T) {
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	outEng := newScopedPolicyEngine(t, rulefacts.ScopePolicyOut)
	_, err := outEng.Compile(`dyn(recipient).id == ""`, boolKind)
	require.Error(t, err)
	formatted := rulefacts.FormatCompileError(rulefacts.ScopePolicyOut, err)
	var ce *celengine.CompileError
	require.ErrorAs(t, formatted, &ce)
	assert.Equal(t, celengine.CategoryUnknownVariable, ce.Category)
	assert.Equal(t, "recipient is not visible in policy_out (opposite-end rule)", ce.Message)

	inEng := newScopedPolicyEngine(t, rulefacts.ScopePolicyIn)
	_, err = inEng.Compile(`dyn(sender).bogus == ""`, boolKind)
	require.Error(t, err)
	formatted = rulefacts.FormatCompileError(rulefacts.ScopePolicyIn, err)
	require.ErrorAs(t, formatted, &ce)
	assert.Equal(t, celengine.CategoryUnknownVariable, ce.Category)
	assert.Equal(t, "sender is not visible in policy_in (opposite-end rule)", ce.Message)
}

// TestObject_GetUndeclaredIsAbsent pins R3 design §6: Object.Get on an
// undeclared name returns (nil, false) directly.
func TestObject_GetUndeclaredIsAbsent(t *testing.T) {
	sender := rulefacts.EndObject(rulefacts.ScopePolicyA2A, rulefacts.End{
		Kind: rulefacts.EndKindAgent,
		ID:   "agent-1",
		Slug: "worker-1",
	})

	v, ok := sender.Get("bogus")
	assert.False(t, ok)
	assert.Nil(t, v)
}

// TestDynErasure_FailsClosedAtRuntime pins O4 (R3 design §1 G1, §6) across all
// canonical scopes using registry-generated TypeSet: when an author opts into
// dyn() or heterogeneous list erasure on a declared root, undeclared or
// scope-invisible field selects fail closed at runtime with missing_input (and
// has() returns false), never returning a value or zero value — even if an
// untrusted backing object carries the undeclared field.
func TestDynErasure_FailsClosedAtRuntime(t *testing.T) {
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	assertMissingInput := func(t *testing.T, eng *celengine.Engine, act map[string]any, expr string) {
		t.Helper()
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.Error(t, err, expr)
		assert.Nil(t, res)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr, expr)
		assert.Equal(t, celengine.ReasonMissingInput, evalErr.Reason, expr)
	}

	assertHasFalse := func(t *testing.T, eng *celengine.Engine, act map[string]any, expr string) {
		t.Helper()
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.NoError(t, err, expr)
		b, err := res.Bool()
		require.NoError(t, err)
		assert.False(t, b, expr)
	}

	t.Run("policy_a2a", func(t *testing.T) {
		eng := newScopedPolicyEngine(t, rulefacts.ScopePolicyA2A)
		act := map[string]any{
			"sender": rulefacts.EndObject(rulefacts.ScopePolicyA2A, rulefacts.End{
				Kind: rulefacts.EndKindAgent, ID: "agent-1", Slug: "worker-1",
			}),
			"message": rulefacts.NewObject("policy_a2a.Message", map[string]any{
				"body": "hi",
				"id":   "undeclared-in-a2a",
			}),
			"conversation": rulefacts.NewObject("policy_a2a.Conversation", map[string]any{
				"kind":                    "group",
				"unmentioned_agent_slugs": []string{"secret-slug"},
			}),
		}
		assertHasFalse(t, eng, act, `has(dyn(sender).bogus)`)
		assertHasFalse(t, eng, act, `has(dyn(message).id)`)
		assertHasFalse(t, eng, act, `has(dyn(conversation).unmentioned_agent_slugs)`)
		assertMissingInput(t, eng, act, `dyn(sender).bogus == ""`)
		assertMissingInput(t, eng, act, `[sender, 1][0].bogus == ""`)
		assertMissingInput(t, eng, act, `dyn(message).id == ""`)
		assertMissingInput(t, eng, act, `size(dyn(conversation).unmentioned_agent_slugs) == 0`)
	})

	t.Run("policy_out", func(t *testing.T) {
		eng := newScopedPolicyEngine(t, rulefacts.ScopePolicyOut)
		// Deliberately inject undeclared fields onto the backing objects to prove
		// celObjectVal's declared-field filter enforces fail-closed at eval time.
		act := map[string]any{
			"message": rulefacts.NewObject("policy_out.Message", map[string]any{
				"id": "undeclared-msg-id",
				"event": rulefacts.NewObject("policy_out.Event", map[string]any{
					"type":           "trigger.fired",
					"subject":        "secret-subject",
					"reason":         "secret-reason",
					"templated_vars": []string{"secret-var"},
				}),
			}),
			"delivery": rulefacts.NewObject("policy_out.Delivery", map[string]any{
				"surface":       "agent_dm",
				"cross_project": true,
			}),
			"conversation": rulefacts.NewObject("policy_out.Conversation", map[string]any{
				"kind":                  "group",
				"thread_id":             "secret-thread",
				"agent_participant_ids": []string{"agent-2"},
			}),
			"mentions": rulefacts.NewObject("policy_out.Mentions", map[string]any{
				"agent_count": int64(1),
				"agent_ids":   []string{"agent-2"},
			}),
		}
		for _, expr := range []string{
			`has(dyn(message.event).subject)`,
			`has(dyn(message.event).reason)`,
			`has(dyn(message.event).templated_vars)`,
			`has(dyn(delivery).cross_project)`,
			`has(dyn(conversation).thread_id)`,
			`has(dyn(conversation).agent_participant_ids)`,
			`has(dyn(mentions).agent_ids)`,
			`has(dyn(message).id)`,
		} {
			assertHasFalse(t, eng, act, expr)
		}
		for _, expr := range []string{
			`dyn(message.event).subject == ""`,
			`dyn(message.event).reason == ""`,
			`size(dyn(message.event).templated_vars) == 0`,
			`dyn(delivery).cross_project == false`,
			`dyn(conversation).thread_id == ""`,
			`size(dyn(conversation).agent_participant_ids) == 0`,
			`size(dyn(mentions).agent_ids) == 0`,
			`dyn(message).id == ""`,
		} {
			assertMissingInput(t, eng, act, expr)
		}
	})

	t.Run("policy_in", func(t *testing.T) {
		eng := newScopedPolicyEngine(t, rulefacts.ScopePolicyIn)
		act := map[string]any{
			"recipient": rulefacts.EndObject(rulefacts.ScopePolicyIn, rulefacts.End{
				Kind: rulefacts.EndKindAgent, ID: "agent-2", Slug: "worker-2",
			}),
			"message": rulefacts.NewObject("policy_in.Message", map[string]any{
				"event": rulefacts.NewObject("policy_in.Event", map[string]any{
					"type":   "trigger.fired",
					"reason": "secret-reason",
				}),
			}),
			"delivery": rulefacts.NewObject("policy_in.Delivery", map[string]any{
				"surface":       "agent_dm",
				"cross_project": true,
			}),
			"conversation": rulefacts.NewObject("policy_in.Conversation", map[string]any{
				"kind":      "group",
				"thread_id": "secret-thread",
			}),
		}
		assertHasFalse(t, eng, act, `has(dyn(recipient).bogus)`)
		assertHasFalse(t, eng, act, `has(dyn(message.event).reason)`)
		assertHasFalse(t, eng, act, `has(dyn(delivery).cross_project)`)
		assertHasFalse(t, eng, act, `has(dyn(conversation).thread_id)`)
		assertMissingInput(t, eng, act, `dyn(recipient).bogus == ""`)
		assertMissingInput(t, eng, act, `dyn(message.event).reason == ""`)
		assertMissingInput(t, eng, act, `dyn(delivery).cross_project == false`)
		assertMissingInput(t, eng, act, `dyn(conversation).thread_id == ""`)
	})

	t.Run("trigger_chat", func(t *testing.T) {
		eng := newScopedTriggerEngine(t)
		act := map[string]any{
			"event": map[string]any{
				"actor": rulefacts.EndObject(rulefacts.ScopeTriggerChat, rulefacts.End{
					Kind: rulefacts.EndKindAgent, ID: "agent-1", Slug: "worker-1",
				}),
				"message": rulefacts.NewObject("trigger_chat.Message", map[string]any{
					"context": rulefacts.NewObject("trigger_chat.MessageContext", map[string]any{
						"conversation": rulefacts.NewObject("trigger_chat.Conversation", map[string]any{
							"kind":                    "group",
							"unmentioned_agent_slugs": []string{"secret-slug"},
						}),
					}),
				}),
			},
		}
		assertHasFalse(t, eng, act, `has(dyn(event.actor).bogus)`)
		assertHasFalse(t, eng, act, `has(dyn(event.message.context.conversation).unmentioned_agent_slugs)`)
		assertMissingInput(t, eng, act, `dyn(event.actor).bogus == ""`)
		assertMissingInput(t, eng, act, `size(dyn(event.message.context.conversation).unmentioned_agent_slugs) == 0`)
	})
}

// TestCrossScopeActivation_FailsClosed pins O2 (security, reviewer probe
// TestR3bProbe_CrossScopeActivation): passing policy_a2a typed objects into a
// narrower policy_out environment must fail closed (missing_input / false) on
// every read, never leaking invisible fields through an undeclared type name.
func TestCrossScopeActivation_FailsClosed(t *testing.T) {
	f := fullSampleFacts()
	eng := newScopedPolicyEngine(t, rulefacts.ScopePolicyOut)
	boolKind := celengine.Kind{Name: "filter", Result: celengine.Bool()}

	// Mis-paired activation: policy_a2a objects supplied to a policy_out engine.
	act := rulefacts.ProjectObjects(f, rulefacts.ScopePolicyA2A)
	delete(act, "recipient")

	for _, expr := range []string{
		`dyn(message.event).subject == "deploy:prod"`,
		`has(dyn(message.event).subject)`,
		`dyn(delivery).cross_project`,
		`dyn(conversation).thread_id == "thread-1"`,
		`sender.id == "agent-1"`,
		`has(dyn(message).event)`,
		`has(dyn(delivery).cross_project)`,
		`has(dyn(conversation).thread_id)`,
		`has(sender.id)`,
	} {
		prog, err := eng.Compile(expr, boolKind)
		require.NoError(t, err, expr)
		res, _, err := prog.Eval(context.Background(), act)
		require.Error(t, err, "cross-scope object must fail closed for %s (got %v)", expr, res)
		var evalErr *celengine.EvalError
		require.ErrorAs(t, err, &evalErr, expr)
		assert.Equal(t, celengine.ReasonInvalidActivation, evalErr.Reason, expr)
	}
}

func assertNoSecretSubstringInValue(t *testing.T, path string, v any, forbidden []string) {
	t.Helper()
	switch x := v.(type) {
	case string:
		for _, secret := range forbidden {
			assert.NotContainsf(t, x, secret, "path %s leaked forbidden value %q in %q", path, secret, x)
		}
	case []string:
		for i, s := range x {
			assertNoSecretSubstringInValue(t, fmt.Sprintf("%s[%d]", path, i), s, forbidden)
		}
	case []any:
		for i, elem := range x {
			assertNoSecretSubstringInValue(t, fmt.Sprintf("%s[%d]", path, i), elem, forbidden)
		}
	case map[string]string:
		for k, mv := range x {
			assertNoSecretSubstringInValue(t, path+"."+k, mv, forbidden)
		}
	case map[string]any:
		for k, mv := range x {
			assertNoSecretSubstringInValue(t, path+"."+k, mv, forbidden)
		}
	case *rulefacts.Object:
		assertNoSecretSubstringInValue(t, path, x.ObjectFields(), forbidden)
	}
}

// TestProjectObjects_NoOppositeEndLeak pins O3 (v1 §3.4, D1, defeats M8):
// ProjectObjects omits opposite-end roots and third-party/opposite-end data
// from the activation itself (recursive walk via ObjectFields()), not merely
// from CEL declarations.
func TestProjectObjects_NoOppositeEndLeak(t *testing.T) {
	sender := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID: "sender-secret-uuid", Slug: "sender-secret-slug", Name: "Sender Secret",
			ProjectID: "proj-sender-secret", Labels: map[string]string{"owner": "sender-secret-label"},
		},
		nil,
		func() (string, rulefacts.TemplateLookupStatus) { return "sender-tmpl", rulefacts.TemplateLookupOK },
	)
	recipient := rulefacts.EndFromAgentWithLookup(
		rulefacts.AgentInput{
			ID: "recip-secret-uuid", Slug: "recip-secret-slug", Name: "Recip Secret",
			ProjectID: "proj-recip-secret", Labels: map[string]string{"owner": "recip-secret-label"},
		},
		nil,
		func() (string, rulefacts.TemplateLookupStatus) { return "recip-tmpl", rulefacts.TemplateLookupOK },
	)
	dmFacts := rulefacts.Facts{
		Message: rulefacts.MessageFacts{
			Kind: rulefacts.KindEvent, Type: "system", Origin: rulefacts.OriginTrigger,
			Body: "clean body", BodySource: rulefacts.BodySourceEvaluatedInput,
			Event: &rulefacts.EventFacts{
				Type: "trigger.fired", Subject: "recip-secret-uuid", Reason: "sender-secret-uuid",
				TemplatedVars: []string{"recip-secret-slug"},
				Source:        &rulefacts.EventSource{Kind: "agent", ID: "third-party-uuid", Name: "third-party-name"},
			},
		},
		Sender:    &sender,
		Recipient: &recipient,
		Conversation: &rulefacts.ConversationFacts{
			Ref: "dm:agent:sender-secret-uuid:agent:recip-secret-uuid", ID: "conv-dm-recip-secret-uuid",
			Kind: "direct", Surface: "native", ProjectID: "proj-shared", ThreadID: "dm-thread-recip-secret-uuid",
			AgentCount: 2, AgentParticipantIDs: []string{"sender-secret-uuid", "recip-secret-uuid"},
		},
		Mentions: rulefacts.MentionsFacts{AgentCount: 1, AgentIDs: []string{"recip-secret-uuid"}},
		Delivery: rulefacts.DeliveryFacts{Surface: "agent_dm", Via: "direct", CrossProject: true},
	}

	outAct := rulefacts.ProjectObjects(dmFacts, rulefacts.ScopePolicyOut)
	assert.NotContains(t, outAct, "recipient", "policy_out activation must omit recipient root")
	assertNoSecretSubstringInValue(t, "policy_out", objectActivationToMap(outAct), []string{
		"recip-secret-uuid", "recip-secret-slug", "Recip Secret", "proj-recip-secret", "recip-secret-label", "recip-tmpl", "third-party-uuid",
	})

	inAct := rulefacts.ProjectObjects(dmFacts, rulefacts.ScopePolicyIn)
	assert.NotContains(t, inAct, "sender", "policy_in activation must omit sender root")
	assertNoSecretSubstringInValue(t, "policy_in", objectActivationToMap(inAct), []string{
		"sender-secret-uuid", "sender-secret-slug", "Sender Secret", "proj-sender-secret", "sender-secret-label", "sender-tmpl", "third-party-uuid",
	})
}

// TestProjectObjects_OppositeEndAndA2A3Invariance pins O3 (A2 §2.1 & A3 §2.1):
// ProjectObjects(facts, policy_out) is JSON-canonical byte-identical when only
// the recipient, Delivery.CrossProject, and Conversation.ThreadID vary;
// symmetrically for policy_in when only the sender, CrossProject, and ThreadID vary.
func TestProjectObjects_OppositeEndAndA2A3Invariance(t *testing.T) {
	f1 := fullSampleFacts()
	f2 := fullSampleFacts()
	altRecip := rulefacts.End{
		Kind: rulefacts.EndKindUser, ID: "user-alt", Slug: "alt-user", ProjectID: "proj-alt",
		Attributes: rulefacts.EndAttributes{Name: "Alt User", Labels: map[string]string{"x": "y"}},
	}
	f2.Recipient = &altRecip
	f2.Delivery.CrossProject = !f1.Delivery.CrossProject
	f2.Conversation.ThreadID = "different-thread-id"

	b1, err := json.Marshal(objectActivationToMap(rulefacts.ProjectObjects(f1, rulefacts.ScopePolicyOut)))
	require.NoError(t, err)
	b2, err := json.Marshal(objectActivationToMap(rulefacts.ProjectObjects(f2, rulefacts.ScopePolicyOut)))
	require.NoError(t, err)
	assert.Equal(t, string(b1), string(b2), "policy_out ProjectObjects must be invariant to recipient, cross_project, and thread_id")

	f3 := fullSampleFacts()
	altSender := rulefacts.End{
		Kind: rulefacts.EndKindUser, ID: "sender-alt", Slug: "alt-sender", ProjectID: "proj-alt-sender",
		Attributes: rulefacts.EndAttributes{Name: "Alt Sender", Labels: map[string]string{"k": "v"}},
	}
	f3.Sender = &altSender
	f3.Delivery.CrossProject = !f1.Delivery.CrossProject
	f3.Conversation.ThreadID = "another-thread-id"

	i1, err := json.Marshal(objectActivationToMap(rulefacts.ProjectObjects(f1, rulefacts.ScopePolicyIn)))
	require.NoError(t, err)
	i3, err := json.Marshal(objectActivationToMap(rulefacts.ProjectObjects(f3, rulefacts.ScopePolicyIn)))
	require.NoError(t, err)
	assert.Equal(t, string(i1), string(i3), "policy_in ProjectObjects must be invariant to sender, cross_project, and thread_id")
}

func TestFormatCompileError_TriggerChatNamingPaths(t *testing.T) {
	rawErr := &celengine.CompileError{
		Line:     1,
		Column:   15,
		Kind:     "filter",
		Category: celengine.CategoryType,
		Path:     "event.message.context.conversation.unmentioned_agent_slugs",
		Message:  "undefined field 'unmentioned_agent_slugs'",
	}
	formatted := rulefacts.FormatCompileError(rulefacts.ScopeTriggerChat, rawErr)
	var ce *celengine.CompileError
	require.ErrorAs(t, formatted, &ce)
	assert.Equal(t, 1, ce.Line)
	assert.Equal(t, 15, ce.Column)
	assert.Equal(t, "event.message.context.conversation.unmentioned_agent_slugs", ce.Path)
	assert.Equal(t, "event.message.context.conversation.unmentioned_agent_slugs is not visible in trigger_chat (content-only field)", ce.Message)

	typoErr := &celengine.CompileError{
		Line:     1,
		Column:   10,
		Kind:     "filter",
		Category: celengine.CategoryType,
		Path:     "event.message.bogus",
		Message:  "undefined field 'bogus'",
	}
	formattedTypo := rulefacts.FormatCompileError(rulefacts.ScopeTriggerChat, typoErr)
	var ceTypo *celengine.CompileError
	require.ErrorAs(t, formattedTypo, &ceTypo)
	assert.Equal(t, "undefined field 'bogus'", ceTypo.Message)
}
