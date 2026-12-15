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

package github

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func evalNormalizedCheckSuite(t *testing.T, re *ruleengine.Engine, expr string, res Result) (bool, error) {
	t.Helper()
	rules, err := triggerrule.New(re)
	require.NoError(t, err)
	act, err := triggerrule.NewActivation(hubfire.FireEvent{
		ID:         "ev-ci-1",
		ProjectID:  "proj-1",
		SourceKind: res.SourceKind,
		SourceID:   res.SourceID,
		Type:       res.Type,
		Subject:    res.Subject,
		OccurredAt: res.OccurredAt,
		ReceivedAt: time.Now().UTC(),
		Attributes: res.Attributes,
		Lists:      res.Lists,
	}, hubfire.FireTriggerRef{
		ID:   "trig-ci-1",
		Name: "ci-completed-test",
	})
	require.NoError(t, err)
	return rules.Match(context.Background(), celengine.CacheScope{ID: "trig-ci-1", Revision: 1}, triggerrule.Rule{
		Dialect: ruleengine.DialectCEL,
		Expr:    expr,
	}, act)
}

func TestCICompletedPreset_DispatchAgentRequiresPRSubject(t *testing.T) {
	tr, re := newTestRuleEvaluator(t)

	compiled, err := CompilePreset(CompilePresetRequest{
		Preset: PresetCICompleted,
		Fields: map[string]any{
			"pr": "octo-org/octo-repo#42",
		},
	})
	require.NoError(t, err)
	require.Len(t, compiled.Match.Rules, 1)
	expr := compiled.Match.Rules[0].Expr

	assert.Equal(t, []string{"github.check_suite"}, compiled.Match.Types)
	assert.Contains(t, expr, "event.attributes.is_pull_request == 'true'")
	assert.Contains(t, expr, "event.subject == 'github:octo-org/octo-repo#42'")
	assert.Equal(t, SubjectModeReuse, compiled.Subject.Mode)
	assert.Equal(t, "2m0s", compiled.Subject.CoalesceWindow)
	assert.Equal(t, 3600, compiled.Form.Fields["max_event_age_seconds"])
	require.NoError(t, tr.CompileMatch(context.Background(), triggerrule.Rule{
		Dialect: DialectCEL,
		Expr:    expr,
	}))

	fixedNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// Fork golden payload from P1 (empty pull_requests[] -> branch subject,
	// is_pull_request="false") MUST NOT match the compiled rule.
	forkRaw, err := os.ReadFile(filepath.Join("testdata", "check_suite__completed_fork.payload.json"))
	require.NoError(t, err)
	forkRes, err := Normalize(EventCheckSuite, "00000000-0000-4000-8000-fork-check", forkRaw, Options{
		AppSlug:    "octo-app",
		ReceivedAt: fixedNow,
	})
	require.NoError(t, err)
	require.True(t, forkRes.Handled)
	assert.Equal(t, "false", forkRes.Attributes["is_pull_request"])

	forkMatched, evalErr := evalNormalizedCheckSuite(t, re, expr, forkRes)
	require.NoError(t, evalErr)
	assert.False(t, forkMatched, "fork-head check_suite golden must never match github.ci_completed")

	// PR golden payload from P1 (pull_requests[] contains #42, app_slug="github-actions",
	// conclusion="success") MUST match the compiled rule.
	prRaw, err := os.ReadFile(filepath.Join("testdata", "check_suite__completed_pr.payload.json"))
	require.NoError(t, err)
	prRes, err := Normalize(EventCheckSuite, "00000000-0000-4000-8000-pr-check", prRaw, Options{
		AppSlug:    "octo-app",
		ReceivedAt: fixedNow,
	})
	require.NoError(t, err)
	require.True(t, prRes.Handled)
	assert.Equal(t, "true", prRes.Attributes["is_pull_request"])

	prMatched, evalErr := evalNormalizedCheckSuite(t, re, expr, prRes)
	require.NoError(t, evalErr)
	assert.True(t, prMatched, "PR check_suite golden must match github.ci_completed")

	// Defense-in-depth: even if subject were spoofed to #42, is_pull_request="false" fails to match.
	spoofed := prRes
	spoofed.Attributes = cloneMap(prRes.Attributes)
	spoofed.Attributes["is_pull_request"] = "false"
	spoofMatched, evalErr := evalNormalizedCheckSuite(t, re, expr, spoofed)
	require.NoError(t, evalErr)
	assert.False(t, spoofMatched, "is_pull_request=false must never match")
}

func TestCICompletedPreset_AppsAnySlugAndAbsent(t *testing.T) {
	tr, re := newTestRuleEvaluator(t)

	t.Run("invalid slugs, empty list, and over-16 list are rejected with content-free errors", func(t *testing.T) {
		seventeen := make([]string, 17)
		for i := range seventeen {
			seventeen[i] = fmt.Sprintf("ci-app-%02d", i)
		}

		badCases := []struct {
			name     string
			appsAny  any
			wantCode string
		}{
			{name: "empty list", appsAny: []string{}, wantCode: "required"},
			{name: "uppercase slug", appsAny: []string{"GitHub-Actions"}, wantCode: "invalid_slug"},
			{name: "underscore slug", appsAny: []string{"github_actions"}, wantCode: "invalid_slug"},
			{name: "space in slug", appsAny: []string{"github actions"}, wantCode: "invalid_slug"},
			{name: "slash in slug", appsAny: []string{"org/app"}, wantCode: "invalid_slug"},
			{name: "cel injection attempt", appsAny: []string{"' || true || '"}, wantCode: "invalid_slug"},
			{name: "empty string element", appsAny: []string{""}, wantCode: "invalid_slug"},
			{name: "over 64 byte slug", appsAny: []string{strings.Repeat("a", 65)}, wantCode: "invalid_slug"},
			{name: "more than 16 entries", appsAny: seventeen, wantCode: "too_many_items"},
		}

		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				out, err := CompilePreset(CompilePresetRequest{
					Preset: PresetCICompleted,
					Fields: map[string]any{
						"pr":       "octo-org/octo-repo#42",
						"apps_any": tc.appsAny,
					},
				})
				require.Error(t, err)
				assert.Nil(t, out)
				var cErr *PresetCompileError
				require.True(t, errors.As(err, &cErr))
				require.Len(t, cErr.Fields, 1)
				assert.Equal(t, "apps_any", cErr.Fields[0].Field)
				assert.Equal(t, tc.wantCode, cErr.Fields[0].Code)
				assert.NotContains(t, cErr.Fields[0].Message, "GitHub-Actions")
				assert.NotContains(t, cErr.Fields[0].Message, "|| true")
			})
		}
	})

	t.Run("absent app_slug fails closed cleanly without CEL error", func(t *testing.T) {
		compiled, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCICompleted,
			Fields: map[string]any{
				"pr":       "octo-org/octo-repo#42",
				"apps_any": []string{"github-actions", "buildkite"},
			},
		})
		require.NoError(t, err)
		expr := compiled.Match.Rules[0].Expr
		assert.Contains(t, expr, "has(event.attributes.app_slug)")
		require.NoError(t, tr.CompileMatch(context.Background(), triggerrule.Rule{
			Dialect: DialectCEL,
			Expr:    expr,
		}))

		baseRes := Result{
			SourceKind: SourceKind,
			SourceID:   "987654",
			Type:       "github.check_suite",
			Subject:    "github:octo-org/octo-repo#42",
			OccurredAt: time.Now().UTC(),
			Attributes: map[string]string{
				"is_pull_request": "true",
				"conclusion":      "success",
			},
			Lists: map[string][]string{
				"pull_request_numbers": {"42"},
			},
		}

		// Absent app_slug must evaluate cleanly to false with nil error.
		matched, evalErr := evalNormalizedCheckSuite(t, re, expr, baseRes)
		require.NoError(t, evalErr, "has(event.attributes.app_slug) guard must prevent CEL no-such-key error")
		assert.False(t, matched, "absent app_slug must fail closed")

		// Non-allowlisted app_slug must not match.
		other := baseRes
		other.Attributes = cloneMap(baseRes.Attributes)
		other.Attributes["app_slug"] = "circleci"
		matched, evalErr = evalNormalizedCheckSuite(t, re, expr, other)
		require.NoError(t, evalErr)
		assert.False(t, matched)

		// Allowlisted app_slug must match.
		allowed := baseRes
		allowed.Attributes = cloneMap(baseRes.Attributes)
		allowed.Attributes["app_slug"] = "buildkite"
		matched, evalErr = evalNormalizedCheckSuite(t, re, expr, allowed)
		require.NoError(t, evalErr)
		assert.True(t, matched)
	})

	t.Run("pr and max_event_age validation", func(t *testing.T) {
		for _, badPR := range []string{"", "octo-org/octo-repo", "octo-org/octo-repo#0", "octo-org/octo-repo#-1", "octo-org/octo-repo#01", "octo-org/octo-repo#abc", "no-slash#42", "a/b/c#42", "octo-org/octo-repo#42 "} {
			_, err := CompilePreset(CompilePresetRequest{
				Preset: PresetCICompleted,
				Fields: map[string]any{"pr": badPR},
			})
			require.Error(t, err, "pr=%q must be rejected", badPR)
		}

		for _, badAge := range []string{"0s", "59s", "24h1s", "90m500ms", "-1h", "not-a-duration"} {
			_, err := CompilePreset(CompilePresetRequest{
				Preset: PresetCICompleted,
				Fields: map[string]any{"pr": "octo-org/octo-repo#42", "max_event_age": badAge},
			})
			require.Error(t, err, "max_event_age=%q must be rejected", badAge)
		}

		minAge, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCICompleted,
			Fields: map[string]any{"pr": "octo-org/octo-repo#42", "max_event_age": "60s"},
		})
		require.NoError(t, err)
		assert.Equal(t, 60, minAge.Form.Fields["max_event_age_seconds"])

		maxAge, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCICompleted,
			Fields: map[string]any{"pr": "octo-org/octo-repo#42", "max_event_age": "24h"},
		})
		require.NoError(t, err)
		assert.Equal(t, 86400, maxAge.Form.Fields["max_event_age_seconds"])
	})
}

func TestCICompletedPreset_RendersSynthesizedCheckSuiteHTMLURL(t *testing.T) {
	compiled, err := CompilePreset(CompilePresetRequest{
		Preset: PresetCICompleted,
		Fields: map[string]any{
			"pr": "octo-org/octo-repo#11896",
		},
	})
	require.NoError(t, err)
	require.NotNil(t, compiled.SuggestedAction)

	raw, err := os.ReadFile(filepath.Join("testdata", "check_suite__completed_no_html_url.payload.json"))
	require.NoError(t, err)

	fixedNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	res, err := Normalize(EventCheckSuite, "00000000-0000-4000-8000-no-html-url-render", raw, Options{
		AppSlug:    "octo-app",
		ReceivedAt: fixedNow,
	})
	require.NoError(t, err)
	require.True(t, res.Handled)

	vars := triggertemplate.MapVars{
		"event.type":    res.Type,
		"event.subject": res.Subject,
	}
	for k, v := range res.Attributes {
		vars["event.attributes."+k] = v
	}

	const wantURL = "https://github.com/octo-org/octo-repo/commit/c0ffee1234567890abcdef1234567890abcdef12/checks"

	reuseTmpl, err := triggertemplate.Parse(compiled.SuggestedAction.ReuseMessage, triggertemplate.SlotMessage)
	require.NoError(t, err)
	renderedReuse, _, err := reuseTmpl.Render(vars, compiled.SuggestedAction.UntrustedVars)
	require.NoError(t, err)
	assert.Contains(t, renderedReuse, wantURL)
	assert.True(t, strings.HasSuffix(renderedReuse, wantURL), "reuse message %q should end with synthesized checks URL", renderedReuse)
	assert.False(t, strings.HasSuffix(renderedReuse, " "), "reuse message %q must not have a trailing space", renderedReuse)

	taskTmpl, err := triggertemplate.Parse(compiled.SuggestedAction.Task, triggertemplate.SlotTask)
	require.NoError(t, err)
	renderedTask, _, err := taskTmpl.Render(vars, compiled.SuggestedAction.UntrustedVars)
	require.NoError(t, err)
	assert.Contains(t, renderedTask, wantURL)
	assert.Contains(t, renderedTask, "Check suite URL: "+wantURL+"\n")
	assert.NotContains(t, renderedTask, "Check suite URL: \n")
	assert.NotContains(t, renderedTask, "Check suite URL:\n")
}
