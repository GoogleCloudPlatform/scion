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
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	systemonespec "github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTriggerEnvV3_ScopeNamingCompileError verifies R4-3 (ptone/scion#10050):
// referencing a Schema-known field that is invisible in trigger_chat (such as a
// content-only field) produces the scope-naming CompileError with 1-based line
// and column, while a plain typo keeps the undefined-field wording.
func TestTriggerEnvV3_ScopeNamingCompileError(t *testing.T) {
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
	ctx := context.Background()

	t.Run("match_content_only_field_names_scope", func(t *testing.T) {
		err := rules.CompileMatch(ctx, triggerrule.Rule{
			Dialect: ruleengine.DialectCEL,
			Expr:    `"alice" in event.message.context.conversation.unmentioned_agent_slugs`,
		})
		require.Error(t, err)
		var ce *celengine.CompileError
		require.ErrorAs(t, err, &ce)
		assert.Equal(t, celengine.CategoryType, ce.Category)
		assert.Equal(t, 1, ce.Line)
		assert.Greater(t, ce.Column, 1)
		assert.Equal(t, "event.message.context.conversation.unmentioned_agent_slugs", ce.Path)
		assert.Equal(t, "event.message.context.conversation.unmentioned_agent_slugs is not visible in trigger_chat (content-only field)", ce.Message)
	})

	t.Run("subject_content_only_field_names_scope", func(t *testing.T) {
		err := rules.CompileSubject(ctx, triggerrule.Rule{
			Dialect: ruleengine.DialectCEL,
			Expr:    `event.message.context.conversation.unmentioned_agent_slugs[0]`,
		})
		require.Error(t, err)
		var ce *celengine.CompileError
		require.ErrorAs(t, err, &ce)
		assert.Equal(t, 1, ce.Line)
		assert.Greater(t, ce.Column, 1)
		assert.Contains(t, ce.Message, "is not visible in trigger_chat")
	})

	t.Run("plain_typo_keeps_undefined_field_wording", func(t *testing.T) {
		err := rules.CompileMatch(ctx, triggerrule.Rule{
			Dialect: ruleengine.DialectCEL,
			Expr:    `event.message.bogus == "x"`,
		})
		require.Error(t, err)
		var ce *celengine.CompileError
		require.ErrorAs(t, err, &ce)
		assert.Contains(t, ce.Message, "undefined field 'bogus'")
		assert.NotContains(t, ce.Message, "is not visible in")
	})
}

// TestTriggerEnvV3_DynAdvisoryLint verifies R4-3 / ptone/scion#10022:
// dyn() on a declared object type (trigger.Event, trigger_chat.Message, etc.)
// produces a non-blocking advisory LintWarning and NEVER fails compilation.
func TestTriggerEnvV3_DynAdvisoryLint(t *testing.T) {
	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)
	ctx := context.Background()

	t.Run("dyn_on_event_is_advisory_not_error", func(t *testing.T) {
		rule := triggerrule.Rule{
			Dialect: ruleengine.DialectCEL,
			Expr:    `dyn(event).type == "chat.message.text"`,
		}
		require.NoError(t, rules.CompileMatch(ctx, rule), "dyn() on event must remain compilable (advisory lint only)")
		warns, err := rules.LintMatch(ctx, rule)
		require.NoError(t, err)
		require.Len(t, warns, 1)
		assert.Equal(t, celengine.LintCodeDynOnDeclaredObject, warns[0].Code)
		assert.Equal(t, triggerrule.EventObjectTypeName, warns[0].Type)
		assert.Equal(t, 1, warns[0].Line)
		assert.GreaterOrEqual(t, warns[0].Column, 1)
		assert.Contains(t, warns[0].Message, "static field checking is lost")
	})

	t.Run("dyn_on_event_message_in_subject_is_advisory", func(t *testing.T) {
		rule := triggerrule.Rule{
			Dialect: ruleengine.DialectCEL,
			Expr:    `string(dyn(event.message).id)`,
		}
		require.NoError(t, rules.CompileSubject(ctx, rule))
		warns, err := rules.LintSubject(ctx, rule)
		require.NoError(t, err)
		require.Len(t, warns, 1)
		assert.Equal(t, celengine.LintCodeDynOnDeclaredObject, warns[0].Code)
		assert.Equal(t, "trigger_chat.Message", warns[0].Type)
	})

	t.Run("clean_typed_rules_and_open_maps_produce_no_warnings", func(t *testing.T) {
		for _, expr := range []string{
			`event.message.kind == "text" && event.actor.kind == "user"`,
			`dyn(event.attributes)["k"] == "v"`,
			`dyn(trigger)["name"] == "t"`,
		} {
			warns, err := rules.LintMatch(ctx, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: expr})
			require.NoError(t, err, "expr=%q", expr)
			assert.Empty(t, warns, "expected no advisory warning for %q", expr)
		}
	})
}

// TestTriggerEnvV3_DocsExamplesCompile guards R4-3 (ptone/scion#10050,
// Amendment A1 §A1.2): every CEL code block and CLI `--where` example (both
// single-quoted `--where '...'` and double-quoted `--where "..."`) in the
// user-facing trigger documentation compiles cleanly under trigger env v3.
func TestTriggerEnvV3_DocsExamplesCompile(t *testing.T) {
	require.Equal(t, 4, triggerrule.EnvironmentVersion)

	rules, err := triggerrule.NewDefault()
	require.NoError(t, err)

	docPaths := []string{
		filepath.Join("..", "..", "docs-site", "src", "content", "docs", "hosted", "user", "triggers.md"),
		filepath.Join("..", "..", "docs-site", "src", "content", "docs", "hosted", "user", "github-triggers.md"),
		filepath.Join("..", "..", "docs-site", "src", "content", "docs", "hosted", "user", "chat-content-routing.md"),
		filepath.Join("..", "..", "resources", "platform_skills", "scion-triggers", "SKILL.md"),
	}

	celFenceRe := regexp.MustCompile("(?s)```(?:cel|text)\\n(.*?)\\n```")
	whereFlagRe := regexp.MustCompile(`--where\s+(?:'([^']+)'|"([^"]+)")`)
	inlineWhereRe := regexp.MustCompile("CEL `--where`: `([^`]+)`")

	compiled := 0
	celCompiled := 0
	lifecycleTypedCompiled := 0
	systemOneSeen := 0
	for _, p := range docPaths {
		raw, rErr := os.ReadFile(p)
		require.NoError(t, rErr, "read doc %s", p)
		content := string(raw)

		for _, m := range celFenceRe.FindAllStringSubmatch(content, -1) {
			var lines []string
			for _, ln := range strings.Split(m[1], "\n") {
				if strings.HasPrefix(strings.TrimSpace(ln), "//") {
					continue
				}
				lines = append(lines, ln)
			}
			expr := strings.TrimSpace(strings.Join(lines, "\n"))
			if expr == "" || !strings.Contains(expr, "event.") {
				continue
			}
			cErr := rules.CompileMatch(context.Background(), triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: expr})
			assert.NoError(t, cErr, "doc %s fenced cel block failed v3 compile:\n%s", filepath.Base(p), expr)
			compiled++
			celCompiled++
		}
		for _, loc := range whereFlagRe.FindAllStringSubmatchIndex(content, -1) {
			rawExpr := ""
			if loc[2] >= 0 {
				rawExpr = content[loc[2]:loc[3]]
			} else if loc[4] >= 0 {
				rawExpr = content[loc[4]:loc[5]]
			}
			expr := strings.TrimSpace(rawExpr)
			if expr == "" {
				continue
			}
			cmdStart := strings.LastIndex(content[:loc[0]], "scion trigger ")
			if cmdStart < 0 {
				cmdStart = strings.LastIndex(content[:loc[0]], "```")
				if cmdStart < 0 {
					cmdStart = 0
				}
			}
			cmdPrefix := content[cmdStart:loc[0]]
			isLifecycleCmd := strings.Contains(cmdPrefix, "--lifecycle")

			if rawJSON, ok := strings.CutPrefix(expr, "system_one:"); ok {
				s1Env := trigger.SystemOneContentEnv()
				if strings.Contains(cmdPrefix, "--chat ") {
					s1Env = trigger.SystemOneChatContentEnv()
				} else if isLifecycleCmd {
					s1Env = trigger.SystemOneAgentContentEnv()
				}
				env, pErr := systemonespec.ParseEnvelope([]byte(rawJSON))
				if assert.NoError(t, pErr, "doc %s --where system_one example failed ParseEnvelope: %s", filepath.Base(p), expr) {
					vErr := systemonespec.ValidateInputs(env.Inputs, s1Env)
					assert.NoError(t, vErr, "doc %s --where system_one example failed ValidateInputs: %s", filepath.Base(p), expr)
				}
				compiled++
				systemOneSeen++
				continue
			}
			var compileOpts []triggerrule.CompileOption
			if isLifecycleCmd {
				compileOpts = append(compileOpts, triggerrule.WithCompileSourceKind(triggerrule.SourceKindAgentLifecycle))
			}
			cErr := rules.CompileMatch(context.Background(), triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: expr}, compileOpts...)
			assert.NoError(t, cErr, "doc %s --where example failed compile (lifecycle=%v): %s", filepath.Base(p), isLifecycleCmd, expr)
			if isLifecycleCmd && (strings.Contains(expr, "event.agent.") || strings.Contains(expr, "event.cause.")) {
				// G10: verify the typed lifecycle example genuinely requires the --lifecycle
				// flag (fails if compiled under default trigger v3).
				v3Err := rules.CompileMatch(context.Background(), triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: expr})
				assert.Error(t, v3Err, "typed lifecycle doc example %q must fail under default trigger v3", expr)
				lifecycleTypedCompiled++
			}
			compiled++
			celCompiled++
		}
		for _, m := range inlineWhereRe.FindAllStringSubmatch(content, -1) {
			expr := strings.TrimSpace(m[1])
			if expr == "" {
				continue
			}
			cErr := rules.CompileMatch(context.Background(), triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: expr})
			assert.NoError(t, cErr, "doc %s inline --where example failed v3 compile: %s", filepath.Base(p), expr)
			compiled++
			celCompiled++
		}
	}
	require.GreaterOrEqual(t, celCompiled, 7, "expected at least 7 documented CEL examples (including double-quoted --where) to be verified under v3")
	require.GreaterOrEqual(t, lifecycleTypedCompiled, 2, "expected at least 2 typed --lifecycle CEL examples (triggers.md + SKILL.md) to be verified under trigger_agent")
	require.GreaterOrEqual(t, systemOneSeen, 1, "expected at least 1 documented system_one: --where example to be validated")
	require.GreaterOrEqual(t, compiled, celCompiled+systemOneSeen)
}
