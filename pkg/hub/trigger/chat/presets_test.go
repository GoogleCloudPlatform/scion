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

	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPresetCatalog_ListAndCompile(t *testing.T) {
	cat := &PresetCatalog{}
	list := cat.List()
	require.Len(t, list, 1)
	assert.Equal(t, PresetContentRouter, list[0].ID)
	assert.Equal(t, "chat", list[0].Source)
	assert.Equal(t, PresetVersion, list[0].Version)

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
