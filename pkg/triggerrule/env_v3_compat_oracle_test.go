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

package triggerrule_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTriggerEnvV3_VersionAndTypedEventRoot is the R4-1 oracle test for
// r4-typed-trigger-env-design.v1.md §3.1 + Amendment A1 §A1.2:
// EnvironmentVersion is 3, `event` is declared as a typed object carrying
// trigger_chat.{Message,MessageContext,End,Reaction,...}, and `trigger` stays
// map(string, dyn).
func TestTriggerEnvV3_VersionAndTypedEventRoot(t *testing.T) {
	assert.Equal(t, 3, triggerrule.EnvironmentVersion, "R4-1 bumps EnvironmentVersion 2 -> 3 in place")

	env := triggerrule.Env()
	assert.Equal(t, triggerrule.EnvironmentName, env.Name)
	assert.Equal(t, 3, env.Version)

	var eventVar, triggerVar *celengine.Variable
	for i := range env.Variables {
		switch env.Variables[i].Name {
		case "event":
			eventVar = &env.Variables[i]
		case "trigger":
			triggerVar = &env.Variables[i]
		}
	}
	require.NotNil(t, eventVar, "event variable must be declared")
	require.NotNil(t, triggerVar, "trigger variable must be declared")
	assert.NotEqual(t, "map(string, dyn)", eventVar.Type.String(), "event root must be a declared object type in v3, not map(string, dyn)")
	assert.Equal(t, "map(string, dyn)", triggerVar.Type.String(), "trigger root stays map(string, dyn)")

	typeNames := make(map[string]celengine.ObjectTypeDecl, len(env.Types))
	for _, td := range env.Types {
		typeNames[td.Name] = td
	}
	for _, wantType := range []string{
		"trigger_chat.Message",
		"trigger_chat.MessageContext",
		"trigger_chat.Conversation",
		"trigger_chat.Mentions",
		"trigger_chat.Delivery",
		"trigger_chat.End",
		"trigger_chat.EventSource",
		"trigger_chat.Reaction",
	} {
		_, ok := typeNames[wantType]
		assert.True(t, ok, "v3 trigger env must declare %s from rulefacts.TypeSet(trigger_chat)", wantType)
	}
}

// TestTriggerEnvV3_RootMapOnlyFormsRefused is the R4-1 oracle test for
// Amendment A1 §A1.2 / §A1.4: root map-only forms on `event` and unknown /
// opposite-end paths fail compilation under v3, while open maps under
// event.attributes and event.lists still compile.
func TestTriggerEnvV3_RootMapOnlyFormsRefused(t *testing.T) {
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	ctx := context.Background()

	mustFail := []struct {
		name string
		expr string
	}{
		{"index_on_event", `event["type"] == "webhook.test"`},
		{"in_operator_on_event", `"type" in event`},
		{"size_of_event", `size(event) > 0`},
		{"comprehension_over_event", `event.exists(k, k == "type")`},
		{"unknown_message_field", `event.message.bogus == "x"`},
		{"opposite_end_recipient", `event.recipient.kind == "agent"`},
	}
	for _, tc := range mustFail {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			cErr := rules.CompileMatch(ctx, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: tc.expr})
			assert.Error(t, cErr, "v3 must refuse %q at compile time", tc.expr)
		})
	}

	mustCompile := []struct {
		name string
		expr string
	}{
		{"attributes_index", `event.attributes["k"] == "v"`},
		{"attributes_in", `"k" in event.attributes`},
		{"lists_in", `"bug" in event.lists.labels`},
		{"payload_dotted", `has(event.payload) && has(event.payload.env) && event.payload.env == "prod"`},
		{"chat_typed_message", `event.message.kind == "text" && event.actor.kind == "user"`},
		{"chat_typed_reaction", `event.message.kind == "reaction" && event.message.reaction.type == "reaction.added"`},
	}
	for _, tc := range mustCompile {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			cErr := rules.CompileMatch(ctx, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: tc.expr})
			assert.NoError(t, cErr, "v3 must compile %q", tc.expr)
		})
	}
}

// TestTriggerEnvV3_CompatGuard_ByteIdenticalTraces is the R4-1 compat guard
// oracle (Amendment A1 §A1.2): representative dotted-path webhook and GitHub
// trigger rules compile and evaluate under v3 with identical MatchResult,
// matched_through, decided_dialect, and normalized RuleTrace JSON.
func TestTriggerEnvV3_CompatGuard_ByteIdenticalTraces(t *testing.T) {
	require.Equal(t, 3, triggerrule.EnvironmentVersion, "compat guard requires env v3")

	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	ev := hubfire.FireEvent{
		ID:         "ev-compat-1",
		ProjectID:  "proj-1",
		SourceKind: "github",
		SourceID:   "424242",
		Type:       "github.issue_comment.created",
		Subject:    "github:org/repo#12",
		OccurredAt: time.Date(2026, 12, 4, 7, 0, 0, 0, time.UTC),
		ReceivedAt: time.Date(2026, 12, 4, 7, 0, 1, 0, time.UTC),
		Attributes: map[string]string{
			"repo":        "org/repo",
			"author_role": "maintainer",
		},
		Lists: map[string][]string{
			"labels": {"bug", "triage"},
		},
		Payload: []byte(`{"env":"prod","action":"created","number":12}`),
	}
	act, err := triggerrule.NewActivation(ev, hubfire.FireTriggerRef{ID: "tr-1", Name: "compat-trig"})
	require.NoError(t, err)

	matchRules := []triggerrule.Rule{
		{Dialect: ruleengine.DialectCEL, Expr: `event.type == "github.issue_comment.created" && event.source.kind == "github"`},
		{Dialect: ruleengine.DialectCEL, Expr: `event.attributes["author_role"] == "maintainer" && "bug" in event.lists.labels`},
		{Dialect: ruleengine.DialectCEL, Expr: `has(event.payload) && has(event.payload.env) && event.payload.env == "prod"`},
	}

	res, trace, evalErr := rules.MatchAllWithTrace(context.Background(), celengine.CacheScope{ID: "tr-1", Revision: 1}, matchRules, act)
	require.NoError(t, evalErr)
	assert.Equal(t, triggerrule.MatchResult{
		Matched: true,
		Through: 3,
		Dialect: ruleengine.DialectCEL,
		Class:   triggerrule.MatchClassMatched,
	}, res)
	assert.Equal(t,
		`{"elements":[{"i":1,"dialect":"cel","class":"matched","duration_ms":0},{"i":2,"dialect":"cel","class":"matched","duration_ms":0},{"i":3,"dialect":"cel","class":"matched","duration_ms":0}]}`,
		triggerrule.EncodeRuleTrace(normalizeTraceDuration(trace)),
	)
}

// TestTriggerEnvV3_CompatGuard_AllRepoPresetsAndFixtures enforces Amendment A1
// §A1.2 & §A1.4 (rev10048 R5): enumerates EVERY shipped preset golden and
// GitHub/Jira event golden in the repository, compiles every rule under v3,
// and asserts byte-identical MatchResult (Matched, Through, Dialect, Class) and
// normalized RuleTrace JSON against a reference v2 map(string, dyn) environment.
func TestTriggerEnvV3_CompatGuard_AllRepoPresetsAndFixtures(t *testing.T) {
	require.Equal(t, 3, triggerrule.EnvironmentVersion)

	v3Rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	// Reference v2 CEL engine: identical to pre-R4-1 env v2 where event is map(string, dyn).
	v2Env := celengine.Environment{
		Name:    "trigger_v2_ref",
		Version: 2,
		Variables: []celengine.Variable{
			{Name: "event", Type: celengine.Map(celengine.String(), celengine.Dyn())},
			{Name: "trigger", Type: celengine.Map(celengine.String(), celengine.Dyn())},
		},
		Macros: celengine.MacrosStandard,
	}
	v2CEL, err := celengine.New(v2Env, celengine.DefaultLimits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	v2Kind := celengine.Kind{Name: "match", Result: celengine.Bool()}

	type goldenRule struct {
		Dialect string `json:"dialect"`
		Expr    string `json:"expr"`
	}
	type presetGolden struct {
		Match struct {
			Types []string     `json:"types"`
			Rules []goldenRule `json:"rules"`
		} `json:"match"`
	}
	type eventGolden struct {
		SourceKind       string              `json:"source_kind"`
		SourceID         string              `json:"source_id"`
		Type             string              `json:"type"`
		Subject          string              `json:"subject"`
		OccurredAt       string              `json:"occurred_at"`
		Attributes       map[string]string   `json:"attributes"`
		Lists            map[string][]string `json:"lists"`
		ProjectedPayload json.RawMessage     `json:"projected_payload"`
	}

	presetFiles, err := filepath.Glob(filepath.Join("..", "hub", "trigger", "github", "testdata", "presets", "*.golden.json"))
	require.NoError(t, err)
	require.NotEmpty(t, presetFiles, "expected shipped preset goldens in pkg/hub/trigger/github/testdata/presets")

	ghEventFiles, err := filepath.Glob(filepath.Join("..", "hub", "trigger", "github", "testdata", "*.golden.json"))
	require.NoError(t, err)
	jiraEventFiles, err := filepath.Glob(filepath.Join("..", "hub", "trigger", "jira", "testdata", "*.golden.json"))
	require.NoError(t, err)
	allEventFiles := append(ghEventFiles, jiraEventFiles...)
	require.NotEmpty(t, allEventFiles, "expected shipped event goldens in github/jira testdata")

	// Parse all event goldens into FireEvents.
	var events []hubfire.FireEvent
	for _, ef := range allEventFiles {
		raw, rErr := os.ReadFile(ef)
		require.NoError(t, rErr, "read %s", ef)
		var eg eventGolden
		if err := json.Unmarshal(raw, &eg); err != nil || eg.Type == "" {
			continue
		}
		occ := time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC)
		if eg.OccurredAt != "" {
			if parsed, pErr := time.Parse(time.RFC3339, eg.OccurredAt); pErr == nil {
				occ = parsed.UTC()
			}
		}
		events = append(events, hubfire.FireEvent{
			ID:         filepath.Base(ef),
			ProjectID:  "proj-compat",
			SourceKind: eg.SourceKind,
			SourceID:   eg.SourceID,
			Type:       eg.Type,
			Subject:    eg.Subject,
			OccurredAt: occ,
			ReceivedAt: occ,
			Attributes: eg.Attributes,
			Lists:      eg.Lists,
			Payload:    eg.ProjectedPayload,
		})
	}
	require.NotEmpty(t, events, "expected parsed event goldens")

	// Build a v2-shape raw map activation for any FireEvent.
	buildV2Activation := func(ev hubfire.FireEvent) map[string]any {
		attrs := ev.Attributes
		if attrs == nil {
			attrs = map[string]string{}
		}
		lists := ev.Lists
		if lists == nil {
			lists = map[string][]string{}
		}
		evMap := map[string]any{
			"id":          ev.ID,
			"type":        ev.Type,
			"subject":     ev.Subject,
			"occurred_at": ev.OccurredAt,
			"received_at": ev.ReceivedAt,
			"source": map[string]any{
				"kind": ev.SourceKind,
				"id":   ev.SourceID,
			},
			"attributes": attrs,
			"lists":      lists,
		}
		if len(ev.Payload) > 0 {
			var p any
			if json.Unmarshal(ev.Payload, &p) == nil {
				if pm, ok := p.(map[string]any); ok {
					evMap["payload"] = pm
				}
			}
		}
		return map[string]any{
			"event":   evMap,
			"trigger": map[string]any{"id": "tr-compat", "name": "compat"},
		}
	}

	compiledRules := 0
	evaluatedPairs := 0
	for _, pf := range presetFiles {
		raw, rErr := os.ReadFile(pf)
		require.NoError(t, rErr, "read %s", pf)
		var pg presetGolden
		require.NoError(t, json.Unmarshal(raw, &pg), "unmarshal %s", pf)
		if len(pg.Match.Rules) == 0 {
			continue
		}
		rules := make([]triggerrule.Rule, 0, len(pg.Match.Rules))
		for _, r := range pg.Match.Rules {
			dialect := strings.TrimSpace(r.Dialect)
			if dialect == "" {
				dialect = ruleengine.DialectCEL
			}
			rules = append(rules, triggerrule.Rule{Dialect: dialect, Expr: r.Expr})
			// Must compile cleanly under v3.
			cErr := v3Rules.CompileMatch(context.Background(), triggerrule.Rule{Dialect: dialect, Expr: r.Expr})
			require.NoError(t, cErr, "preset %s rule failed v3 compile: %s", filepath.Base(pf), r.Expr)
			compiledRules++
		}

		// Evaluate against every event golden and assert byte-identical MatchResult & RuleTrace.
		for _, ev := range events {
			act, aErr := triggerrule.NewActivation(ev, hubfire.FireTriggerRef{ID: "tr-compat", Name: "compat"})
			require.NoError(t, aErr)
			v3Res, v3Trace, v3Err := v3Rules.MatchAllWithTrace(context.Background(), celengine.CacheScope{ID: filepath.Base(pf), Revision: 1}, rules, act)

			// Compute reference v2 result & trace.
			v2Act := buildV2Activation(ev)
			var v2Elems []triggerrule.RuleTraceElement
			v2Matched := true
			v2Through := 0
			v2Class := triggerrule.MatchClassMatched
			v2Reason := ""
			for i, r := range rules {
				prog, cErr := v2CEL.Compile(r.Expr, v2Kind)
				require.NoError(t, cErr, "v2 ref compile failed for %s: %s", filepath.Base(pf), r.Expr)
				out, _, eErr := prog.Eval(context.Background(), v2Act)
				el := triggerrule.RuleTraceElement{Index: i + 1, Dialect: ruleengine.DialectCEL}
				if eErr != nil {
					v2Matched = false
					v2Through = i + 1
					v2Class = triggerrule.MatchClassFailed
					el.Class = triggerrule.MatchClassFailed
					if ee, ok := eErr.(*celengine.EvalError); ok {
						el.Reason = ee.Reason
					} else {
						el.Reason = celengine.ReasonRuntime
					}
					v2Reason = el.Reason
					v2Elems = append(v2Elems, el)
					break
				}
				b, _ := out.Bool()
				if !b {
					v2Matched = false
					v2Through = i + 1
					v2Class = triggerrule.MatchClassFalse
					el.Class = triggerrule.MatchClassFalse
					v2Elems = append(v2Elems, el)
					break
				}
				v2Through = i + 1
				el.Class = triggerrule.MatchClassMatched
				v2Elems = append(v2Elems, el)
			}
			v2Res := triggerrule.MatchResult{
				Matched: v2Matched,
				Through: v2Through,
				Dialect: ruleengine.DialectCEL,
				Class:   v2Class,
				Reason:  v2Reason,
			}
			v2TraceJSON := triggerrule.EncodeRuleTrace(triggerrule.RuleTrace{Elements: v2Elems})
			v3TraceJSON := triggerrule.EncodeRuleTrace(normalizeTraceDuration(v3Trace))

			assert.Equal(t, v2Class == triggerrule.MatchClassFailed, v3Err != nil, "preset=%s event=%s error presence diverged between v2 and v3 (v3Err=%v)", filepath.Base(pf), ev.ID, v3Err)
			assert.Equal(t, v2Res, v3Res, "preset=%s event=%s MatchResult diverged between v2 and v3", filepath.Base(pf), ev.ID)
			assert.Equal(t, v2TraceJSON, v3TraceJSON, "preset=%s event=%s RuleTrace JSON diverged between v2 and v3", filepath.Base(pf), ev.ID)
			evaluatedPairs++
		}
	}
	require.Greater(t, compiledRules, 20, "expected >20 shipped preset rules compiled")
	require.Greater(t, evaluatedPairs, 500, "expected >500 (preset x event golden) pairs verified")

	// Chat presets target env v3 typed facts (event.message.*) directly: compile
	// and lint every shipped chat preset golden under v3 with zero advisory warnings.
	chatPresetFiles, err := filepath.Glob(filepath.Join("..", "hub", "trigger", "chat", "testdata", "presets", "*.golden.json"))
	require.NoError(t, err)
	require.NotEmpty(t, chatPresetFiles, "expected shipped chat preset goldens in pkg/hub/trigger/chat/testdata/presets")
	chatCompiled := 0
	for _, pf := range chatPresetFiles {
		raw, rErr := os.ReadFile(pf)
		require.NoError(t, rErr, "read %s", pf)
		var pg struct {
			Match struct {
				Types []string     `json:"types"`
				Rules []goldenRule `json:"rules"`
			} `json:"match"`
			Subject struct {
				Expr string `json:"expr"`
			} `json:"subject"`
		}
		require.NoError(t, json.Unmarshal(raw, &pg), "unmarshal %s", pf)
		require.NotEmpty(t, pg.Match.Rules, "chat preset %s must emit at least one match rule", filepath.Base(pf))
		for _, r := range pg.Match.Rules {
			dialect := strings.TrimSpace(r.Dialect)
			if dialect == "" {
				dialect = ruleengine.DialectCEL
			}
			rule := triggerrule.Rule{Dialect: dialect, Expr: r.Expr}
			require.NoError(t, v3Rules.CompileMatch(context.Background(), rule), "chat preset %s rule failed v3 compile: %s", filepath.Base(pf), r.Expr)
			warns, lErr := v3Rules.LintMatch(context.Background(), rule)
			require.NoError(t, lErr, "chat preset %s rule failed v3 lint: %s", filepath.Base(pf), r.Expr)
			assert.Empty(t, warns, "chat preset %s rule must emit zero v3 advisory lint warnings: %s", filepath.Base(pf), r.Expr)
			assert.NotContains(t, r.Expr, "event.payload", "chat preset %s must use typed v3 event.message.*, never map-root event.payload", filepath.Base(pf))
			chatCompiled++
		}
		if strings.TrimSpace(pg.Subject.Expr) != "" {
			require.NoError(t, v3Rules.CompileSubject(context.Background(), triggerrule.Rule{
				Dialect: ruleengine.DialectCEL,
				Expr:    pg.Subject.Expr,
			}), "chat preset %s subject failed v3 compile: %s", filepath.Base(pf), pg.Subject.Expr)
		}
	}
	require.GreaterOrEqual(t, chatCompiled, 2, "expected chat preset goldens verified under v3")
}

// TestTriggerEnvV3_ReactionEvent_A4 is the R4-1 oracle test for Amendment A4:
// a reaction event projected in trigger_chat exposes message.kind == "reaction"
// with message.reaction.{type,emoji,emoji_name,target_message_id} and NO
// message.body (has(event.message.body) == false).
func TestTriggerEnvV3_ReactionEvent_A4(t *testing.T) {
	require.Equal(t, 3, triggerrule.EnvironmentVersion, "A4 reaction oracle requires env v3")

	now := time.Date(2026, 12, 4, 7, 0, 0, 0, time.UTC)
	facts, err := rulefacts.FromMessage(
		rulefacts.MessageInput{
			ID:        "msg-react-1",
			CreatedAt: now,
			Type:      "reaction",
			Sender:    "user:u-1",
			SenderID:  "u-1",
			Body:      "Alice reacted 👍", // fallback text must NEVER appear in facts per A4 §1.2
			SenderEnd: &rulefacts.End{
				Kind:      rulefacts.EndKindUser,
				ID:        "u-1",
				Slug:      "alice",
				ProjectID: "proj-1",
			},
			Reaction: &rulefacts.ReactionInput{
				Type:            rulefacts.ReactionTypeAdded,
				Emoji:           "👍",
				EmojiName:       "+1",
				TargetMessageID: "msg-target-1",
			},
		},
		&rulefacts.ConversationInfo{
			Ref:       "conv:c-1",
			ID:        "c-1",
			Kind:      "group",
			Surface:   "native",
			ProjectID: "proj-1",
			UserCount: 2,
		},
		rulefacts.DeliveryInfo{
			Surface: "web_chat",
			Via:     "explicit",
		},
	)
	require.NoError(t, err)

	projected := rulefacts.ProjectObjects(facts, rulefacts.ScopeTriggerChat)
	require.Contains(t, projected, "message")
	msgObj, ok := projected["message"].(*rulefacts.Object)
	require.True(t, ok)
	assert.False(t, msgObj.Has("body"), "A4: reaction message must not carry body")

	// Compile & evaluate against triggerrule v3 engine using the serialized FactsJSON snapshot.
	snapBytes, err := rulefacts.MarshalTriggerChatSnapshot(facts, 64*1024)
	require.NoError(t, err)

	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	act, err := triggerrule.NewActivation(hubfire.FireEvent{
		ID:         "ev-react-1",
		ProjectID:  "proj-1",
		SourceKind: "chat",
		SourceID:   "c-1",
		Type:       "chat.message.reaction",
		Subject:    "chat:c-1",
		OccurredAt: now,
		ReceivedAt: now,
		FactsJSON:  snapBytes,
	}, hubfire.FireTriggerRef{ID: "tr-react", Name: "react-trig"})
	require.NoError(t, err)

	expr := `event.message.kind == "reaction" && event.message.reaction.type == "reaction.added" && event.message.reaction.emoji_name == "+1" && !has(event.message.body)`
	require.NoError(t, rules.CompileMatch(context.Background(), triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: expr}))
	matched, evalErr := rules.Match(context.Background(), celengine.CacheScope{ID: "tr-react", Revision: 1}, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: expr}, act)
	require.NoError(t, evalErr)
	assert.True(t, matched, "A4: reaction event must match kind==reaction with message.reaction and no body")

	textGuardMatched, evalErr := rules.Match(context.Background(), celengine.CacheScope{ID: "tr-react", Revision: 1}, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: `event.message.kind == "text"`}, act)
	require.NoError(t, evalErr)
	assert.False(t, textGuardMatched, "A4: text-guarded rule must not match reaction")
}
