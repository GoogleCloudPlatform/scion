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

package chat

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPresetCatalog_ListAndCompile(t *testing.T) {
	cat := &PresetCatalog{}
	list := cat.List()
	require.Len(t, list, 2)
	assert.Equal(t, PresetContentRouter, list[0].ID)
	assert.Equal(t, "chat", list[0].Source)
	assert.Equal(t, PresetVersion, list[0].Version)

	assert.Equal(t, PresetAutoReact, list[1].ID)
	assert.Equal(t, "chat", list[1].Source)
	assert.Equal(t, PresetAutoReactVersion, list[1].Version)
	assert.Equal(t, []string{ActionKindReact}, list[1].ActionKinds)

	match, suggested, err := cat.Compile(list[0], map[string]any{
		"pattern": `(?i)deploy\s+prod`,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{EventTypeMessageText}, match.Types)
	require.Len(t, match.Rules, 1)
	assert.Equal(t, DialectCEL, match.Rules[0].Dialect)
	assert.Equal(t, `event.message.body.matches("(?i)deploy\\s+prod")`, match.Rules[0].Expr)
	assert.Equal(t, ActionKindMessage, suggested.Type)
	assert.Equal(t, true, suggested.Fields["wake"])

	arMatch, arSuggested, err := cat.Compile(list[1], map[string]any{
		"instance": "fast-classifier",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{EventTypeMessageText}, arMatch.Types)
	require.Len(t, arMatch.Rules, 2)
	assert.Equal(t, DialectCEL, arMatch.Rules[0].Dialect)
	assert.Equal(t, DialectSystemOne, arMatch.Rules[1].Dialect)
	assert.Equal(t, ActionKindReact, arSuggested.Type)
	assert.Nil(t, arSuggested.Fields["emoji"], "preset v2 must not emit emoji fallback")
	assert.Equal(t, map[string]string{
		"ack":   "👍",
		"agree": "❤️",
		"humor": "😄",
	}, arSuggested.Fields["by_answer"])
}

func TestCompilePreset_Goldens(t *testing.T) {
	cases := []struct {
		name   string
		golden string
		req    CompilePresetRequest
	}{
		{
			name:   "default",
			golden: "content_router_default.golden.json",
			req: CompilePresetRequest{
				Preset: PresetContentRouter,
				Fields: map[string]any{
					"pattern": `(?i)deploy\s+prod`,
				},
			},
		},
		{
			name:   "scoped_conversation_conv_prefix",
			golden: "content_router_scoped.golden.json",
			req: CompilePresetRequest{
				Preset: PresetContentRouter,
				Fields: map[string]any{
					"pattern":         `^sev[12]:`,
					"conversation_id": "conv:11111111-1111-1111-1111-111111111111",
					"event_type":      EventTypeMessageAny,
					"subject_mode":    SubjectModeSkip,
				},
			},
		},
		{
			name:   "auto_react_direct",
			golden: filepath.Join("..", "auto_react", "auto_react_direct.golden.json"),
			req: CompilePresetRequest{
				Preset: PresetAutoReact,
				Fields: map[string]any{
					"instance":          "fast-classifier",
					"conversation_kind": ConversationKindDirect,
				},
			},
		},
		{
			name:   "auto_react_group",
			golden: filepath.Join("..", "auto_react", "auto_react_group.golden.json"),
			req: CompilePresetRequest{
				Preset: PresetAutoReact,
				Fields: map[string]any{
					"instance":          "fast-classifier",
					"conversation_kind": ConversationKindGroup,
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := CompilePreset(tc.req)
			require.NoError(t, err)
			gotBytes, err := json.MarshalIndent(compiled, "", "  ")
			require.NoError(t, err)
			wantBytes, err := os.ReadFile(filepath.Join("testdata", "presets", tc.golden))
			require.NoError(t, err)
			assert.JSONEq(t, string(wantBytes), string(gotBytes))
		})
	}
}

func TestCompilePreset_ValidationErrors(t *testing.T) {
	t.Run("missing_preset", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "preset", cErr.Fields[0].Field)
		assert.Equal(t, "required", cErr.Fields[0].Code)
	})

	t.Run("unknown_preset", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{Preset: "chat.nope"})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "unknown_preset", cErr.Fields[0].Code)
	})

	t.Run("missing_pattern", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{Preset: PresetContentRouter, Fields: map[string]any{}})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "pattern", cErr.Fields[0].Field)
		assert.Equal(t, "required", cErr.Fields[0].Code)
	})

	t.Run("invalid_regex", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetContentRouter,
			Fields: map[string]any{"pattern": "[unclosed"},
		})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "invalid_regex", cErr.Fields[0].Code)
	})

	t.Run("pattern_too_long", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetContentRouter,
			Fields: map[string]any{"pattern": strings.Repeat("a", maxPresetPatternBytes+1)},
		})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "too_long", cErr.Fields[0].Code)
	})

	t.Run("non_printable_control_runes_rejected", func(t *testing.T) {
		for _, bad := range []string{"deploy\x01prod", "deploy\nprod", "deploy\u202eprod"} {
			_, err := CompilePreset(CompilePresetRequest{
				Preset: PresetContentRouter,
				Fields: map[string]any{"pattern": bad},
			})
			var cErr *PresetCompileError
			require.ErrorAs(t, err, &cErr)
			require.Len(t, cErr.Fields, 1)
			assert.Equal(t, "pattern", cErr.Fields[0].Field)
			assert.Equal(t, "invalid_characters", cErr.Fields[0].Code)
		}
	})

	t.Run("invalid_conversation_id", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetContentRouter,
			Fields: map[string]any{"pattern": "deploy", "conversation_id": "not-a-uuid"},
		})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "conversation_id", cErr.Fields[0].Field)
		assert.Equal(t, "invalid_uuid", cErr.Fields[0].Code)
	})

	t.Run("invalid_enum_and_unknown_field", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetContentRouter,
			Fields: map[string]any{
				"pattern":      "deploy",
				"subject_mode": "invalid",
				"extra":        "nope",
			},
		})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 2)
	})
}

func TestCompilePreset_CELInjectionQuoteEscaping(t *testing.T) {
	tr, err := triggerrule.NewDefault()
	require.NoError(t, err)

	cases := []struct {
		name     string
		pattern  string
		wantExpr string
	}{
		{
			name:     "quoted_word",
			pattern:  `say "deploy"`,
			wantExpr: `event.message.body.matches("say \"deploy\"")`,
		},
		{
			name:     "cel_breakout_payload",
			pattern:  `(a") || true || "".matches("b)`,
			wantExpr: `event.message.body.matches("(a\") || true || \"\".matches(\"b)")`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := CompilePreset(CompilePresetRequest{
				Preset: PresetContentRouter,
				Fields: map[string]any{"pattern": tc.pattern},
			})
			require.NoError(t, err)
			require.Len(t, compiled.Match.Rules, 1)

			expr := compiled.Match.Rules[0].Expr
			assert.Equal(t, tc.wantExpr, expr)
			assert.Contains(t, expr, `\"`)
			const prefix = `event.message.body.matches(`
			const suffix = `)`
			require.True(t, strings.HasPrefix(expr, prefix), "expected single matches() call prefix: %s", expr)
			require.True(t, strings.HasSuffix(expr, suffix), "expected single matches() call suffix: %s", expr)
			// The argument must be a single double-quoted literal with no unescaped
			// quotes breaking out into a second call or boolean clause.
			lit := strings.TrimSuffix(strings.TrimPrefix(expr, prefix), suffix)
			decoded, uErr := strconv.Unquote(lit)
			require.NoError(t, uErr, "matches() argument must be a single valid string literal: %s", expr)
			assert.Equal(t, tc.pattern, decoded)

			err = tr.CompileMatch(context.Background(), triggerrule.Rule{
				Dialect: compiled.Match.Rules[0].Dialect,
				Expr:    expr,
			})
			require.NoError(t, err, "compiled CEL rule must pass triggerrule.CompileMatch: %s", expr)
		})
	}

	t.Run("celStringLiteral_escapes_unbalanced_breakout_payload", func(t *testing.T) {
		got := celStringLiteral(`") || true || "".matches("`)
		assert.Equal(t, `"\") || true || \"\".matches(\""`, got)
		assert.Contains(t, got, `\"`)
	})
}

func TestCompilePreset_AutoReactV2_CompiledChainAndInvariants(t *testing.T) {
	tr, err := triggerrule.NewDefault()
	require.NoError(t, err)

	req := CompilePresetRequest{
		Preset: PresetAutoReact,
		Fields: map[string]any{
			"pool": "triage-pool",
		},
	}
	compiled, err := CompilePreset(req)
	require.NoError(t, err)

	// Determinism check (zero I/O, byte-identical JSON).
	compiled2, err := CompilePreset(req)
	require.NoError(t, err)
	b1, err := json.Marshal(compiled)
	require.NoError(t, err)
	b2, err := json.Marshal(compiled2)
	require.NoError(t, err)
	assert.Equal(t, string(b1), string(b2))

	// Form metadata.
	assert.Equal(t, PresetAutoReact, compiled.Form.Preset)
	assert.Equal(t, PresetAutoReactVersion, compiled.Form.Version)
	assert.Equal(t, "triage-pool", compiled.Form.Fields["pool"])
	assert.Equal(t, ReactionsSetCore, compiled.Form.Fields["reactions"])
	assert.Equal(t, "false", compiled.Form.Fields["strict_direct_address"])

	// Schema uses only string and enum field types (no bool or structured list types).
	var autoReactPreset *Preset
	for _, p := range Presets() {
		if p.ID == PresetAutoReact {
			cp := p
			autoReactPreset = &cp
			break
		}
	}
	require.NotNil(t, autoReactPreset)
	for _, f := range autoReactPreset.Fields {
		assert.Contains(t, []string{FieldTypeString, FieldTypeEnum}, f.Type, "field %s must be string or enum", f.Name)
		assert.NotEqual(t, "sensitivity", f.Name, "sensitivity must not ship in Phase 2a")
		assert.NotEqual(t, "event_type", f.Name, "event_type must not be a field on auto_react v2")
	}

	// Match types and [cel, system_one] chain.
	assert.Equal(t, []string{EventTypeMessageText}, compiled.Match.Types)
	require.Len(t, compiled.Match.Rules, 2)
	assert.Equal(t, DialectCEL, compiled.Match.Rules[0].Dialect)
	assert.Equal(t, DialectSystemOne, compiled.Match.Rules[1].Dialect)

	celExpr := compiled.Match.Rules[0].Expr
	assert.Equal(t,
		`event.type == "chat.message.text" && event.attributes.origin == "user" && event.attributes.addressee_basis != "none" && size(event.message.body) >= 2 && size(event.message.body) <= 4000`,
		celExpr,
	)
	require.NoError(t, tr.CompileMatch(context.Background(), triggerrule.Rule{
		Dialect: DialectCEL,
		Expr:    celExpr,
	}))

	// System One choice envelope invariants.
	sysExpr := compiled.Match.Rules[1].Expr
	assert.LessOrEqual(t, len(sysExpr), MaxCompiledRuleBytes)
	env, err := spec.ParseEnvelope([]byte(sysExpr))
	require.NoError(t, err)
	assert.Equal(t, DialectSystemOne, env.Dialect)
	assert.Equal(t, spec.OversizeReject, env.OnOversize)
	assert.Equal(t, []string{"event.message.body", "event.message.context.conversation.kind"}, env.Inputs)
	assert.Equal(t, spec.CurrentVersion, env.Spec.Version)
	assert.Equal(t, spec.FormPortable, env.Spec.Form)
	assert.Equal(t, spec.Binding{Pool: "triage-pool"}, env.Spec.Binding)
	assert.Nil(t, env.Spec.UncertainIf, "Phase 2a must not emit uncertain_if")

	require.Len(t, env.Spec.Questions, 1)
	q := env.Spec.Questions[0]
	assert.Equal(t, "reaction_kind", q.ID)
	assert.Equal(t, spec.PrimitiveChoice, q.Type)
	require.Len(t, q.Options, 4)
	assert.Equal(t, "ack", q.Options[0].ID)
	assert.False(t, q.Options[0].Abstain)
	assert.Equal(t, "agree", q.Options[1].ID)
	assert.False(t, q.Options[1].Abstain)
	assert.Equal(t, "humor", q.Options[2].ID)
	assert.False(t, q.Options[2].Abstain)
	assert.Equal(t, "none", q.Options[3].ID)
	assert.True(t, q.Options[3].Abstain)

	require.NotNil(t, env.Spec.Output)
	assert.Equal(t, "reaction_kind", env.Spec.Output.Question)
	assert.Equal(t, []string{"ack", "agree", "humor"}, env.Spec.Output.Match)
	assert.NotContains(t, env.Spec.Output.Match, "none", "abstain option must be excluded from output.match")

	// Validate portable grammar and filter projection.
	require.NoError(t, spec.ValidatePortable(&env.Spec, nil))
	require.NoError(t, spec.ValidateProjection(&env.Spec, spec.KindFilter))

	// SuggestedAction: react with by_answer and NO emoji fallback.
	require.NotNil(t, compiled.SuggestedAction)
	assert.Equal(t, ActionKindReact, compiled.SuggestedAction.Type)
	assert.Equal(t, map[string]string{
		"ack":   "👍",
		"agree": "❤️",
		"humor": "😄",
	}, compiled.SuggestedAction.ByAnswer)
	_, hasNone := compiled.SuggestedAction.ByAnswer["none"]
	assert.False(t, hasNone, "abstain option must never appear in by_answer")
	rawSA, err := json.Marshal(compiled.SuggestedAction)
	require.NoError(t, err)
	assert.NotContains(t, string(rawSA), `"emoji"`, "preset v2 suggested_action must omit emoji fallback")
}

func TestCompilePreset_AutoReactV2_ExtendedOptionsAndStrictDirectAddress(t *testing.T) {
	tr, err := triggerrule.NewDefault()
	require.NoError(t, err)

	compiled, err := CompilePreset(CompilePresetRequest{
		Preset: PresetAutoReact,
		Fields: map[string]any{
			"instance":              "my-inst",
			"conversation_id":       "conv:11111111-1111-1111-1111-111111111111",
			"reactions":             ReactionsSetAll,
			"strict_direct_address": "true",
			"subject_mode":          SubjectModeSkip,
		},
	})
	require.NoError(t, err)
	require.Len(t, compiled.Match.Rules, 2)

	celExpr := compiled.Match.Rules[0].Expr
	assert.Contains(t, celExpr, `event.message.context.conversation.id == "11111111-1111-1111-1111-111111111111"`)
	assert.Contains(t, celExpr, `event.attributes.mention_user_count == "0"`)
	require.NoError(t, tr.CompileMatch(context.Background(), triggerrule.Rule{
		Dialect: DialectCEL,
		Expr:    celExpr,
	}))

	env, err := spec.ParseEnvelope([]byte(compiled.Match.Rules[1].Expr))
	require.NoError(t, err)
	assert.Equal(t, spec.Binding{Instance: "my-inst"}, env.Spec.Binding)
	assert.Equal(t, []string{"ack", "agree", "humor", "celebrate", "looking"}, env.Spec.Output.Match)
	assert.NotContains(t, env.Spec.Output.Match, "none")
	require.Len(t, env.Spec.Questions[0].Options, 6)
	assert.Equal(t, "none", env.Spec.Questions[0].Options[5].ID)
	assert.True(t, env.Spec.Questions[0].Options[5].Abstain)

	assert.Equal(t, map[string]string{
		"ack":       "👍",
		"agree":     "❤️",
		"humor":     "😄",
		"celebrate": "🎉",
		"looking":   "👀",
	}, compiled.SuggestedAction.ByAnswer)
	assert.Equal(t, SubjectModeSkip, compiled.Subject.Mode)

	// Verify core_celebrate and core_looking sets individually.
	celbOnly, err := CompilePreset(CompilePresetRequest{
		Preset: PresetAutoReact,
		Fields: map[string]any{"instance": "my-inst", "reactions": ReactionsSetCoreCelebrate},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"ack": "👍", "agree": "❤️", "humor": "😄", "celebrate": "🎉"}, celbOnly.SuggestedAction.ByAnswer)

	lookOnly, err := CompilePreset(CompilePresetRequest{
		Preset: PresetAutoReact,
		Fields: map[string]any{"instance": "my-inst", "reactions": ReactionsSetCoreLooking},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"ack": "👍", "agree": "❤️", "humor": "😄", "looking": "👀"}, lookOnly.SuggestedAction.ByAnswer)
}

func TestCompilePreset_AutoReactV2_ValidationErrors(t *testing.T) {
	t.Run("missing_binding", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetAutoReact,
			Fields: map[string]any{},
		})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "instance", cErr.Fields[0].Field)
		assert.Equal(t, "binding_required", cErr.Fields[0].Code)
	})

	t.Run("both_instance_and_pool_rejected", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetAutoReact,
			Fields: map[string]any{
				"instance": "inst-a",
				"pool":     "pool-a",
			},
		})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "pool", cErr.Fields[0].Field)
		assert.Equal(t, "binding_conflict", cErr.Fields[0].Code)
	})

	t.Run("invalid_reactions_enum_rejected", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetAutoReact,
			Fields: map[string]any{
				"instance":  "inst-a",
				"reactions": "custom",
			},
		})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "reactions", cErr.Fields[0].Field)
		assert.Equal(t, "invalid_enum", cErr.Fields[0].Code)
	})

	t.Run("unshipped_2b_fields_and_invalid_strict_direct_address_rejected", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetAutoReact,
			Fields: map[string]any{
				"instance":              "inst-a",
				"strict_direct_address": "yes",
				"sensitivity":           "abstain_only",
				"min_p_top":             0.8,
			},
		})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 3)
	})

	t.Run("invalid_conversation_kind_type_and_enum", func(t *testing.T) {
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetAutoReact,
			Fields: map[string]any{
				"instance":          "inst-a",
				"conversation_kind": 123,
			},
		})
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "conversation_kind", cErr.Fields[0].Field)
		assert.Equal(t, "invalid_type", cErr.Fields[0].Code)

		_, err = CompilePreset(CompilePresetRequest{
			Preset: PresetAutoReact,
			Fields: map[string]any{
				"instance":          "inst-a",
				"conversation_kind": "channel",
			},
		})
		cErr = nil
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, 1)
		assert.Equal(t, "conversation_kind", cErr.Fields[0].Field)
		assert.Equal(t, "invalid_enum", cErr.Fields[0].Code)
	})
}

func TestCompilePreset_AutoReactV2_ConversationKind(t *testing.T) {
	tr, err := triggerrule.NewDefault()
	require.NoError(t, err)

	// Default (omitted) and explicit "any" must produce byte-identical JSON,
	// omit conversation_kind from Form.Fields, and emit no conversation.kind clause.
	omitted, err := CompilePreset(CompilePresetRequest{
		Preset: PresetAutoReact,
		Fields: map[string]any{"instance": "fast-classifier"},
	})
	require.NoError(t, err)
	explicitAny, err := CompilePreset(CompilePresetRequest{
		Preset: PresetAutoReact,
		Fields: map[string]any{"instance": "fast-classifier", "conversation_kind": ConversationKindAny},
	})
	require.NoError(t, err)

	bOmitted, err := json.Marshal(omitted)
	require.NoError(t, err)
	bAny, err := json.Marshal(explicitAny)
	require.NoError(t, err)
	assert.Equal(t, string(bOmitted), string(bAny), "conversation_kind=any must be byte-identical to omitted")
	_, hasKey := omitted.Form.Fields["conversation_kind"]
	assert.False(t, hasKey, "conversation_kind must be omitted from Form.Fields when any")
	assert.NotContains(t, omitted.Match.Rules[0].Expr, "conversation.kind", "conversation_kind=any must emit no kind clause")
	assert.NotContains(t, omitted.Match.Rules[0].Expr, "conversation_kind", "conversation_kind=any must emit no attributes clause")

	for _, kind := range []string{ConversationKindGroup, ConversationKindDirect} {
		compiled, err := CompilePreset(CompilePresetRequest{
			Preset: PresetAutoReact,
			Fields: map[string]any{
				"instance":          "fast-classifier",
				"conversation_kind": kind,
			},
		})
		require.NoError(t, err)
		assert.Equal(t, PresetAutoReactVersion, compiled.Form.Version)
		assert.Equal(t, kind, compiled.Form.Fields["conversation_kind"])
		celExpr := compiled.Match.Rules[0].Expr
		assert.Contains(t, celExpr, `event.message.context.conversation.kind == "`+kind+`"`)
		assert.NotContains(t, celExpr, "event.attributes.conversation_kind")
		require.NoError(t, tr.CompileMatch(context.Background(), triggerrule.Rule{
			Dialect: DialectCEL,
			Expr:    celExpr,
		}))
	}
}
