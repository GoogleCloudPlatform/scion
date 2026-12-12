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

package cmd

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerPresetWideningReasons_CICompleted(t *testing.T) {
	t.Run("defaults produce no widening reasons", func(t *testing.T) {
		compiled := &hubclient.CompiledTriggerPreset{
			Form: hubclient.CompiledTriggerForm{
				Preset:  "github.ci_completed",
				Version: 1,
				Fields: map[string]any{
					"pr":          "octo-org/octo-repo#42",
					"apps_any":    []string{"github-actions"},
					"conclusions": []string{"success", "failure", "cancelled", "timed_out"},
				},
			},
		}
		reasons := triggerPresetWideningReasons(compiled, hubclient.TriggerActionSpec{Type: "message"})
		assert.Empty(t, reasons)
	})

	t.Run("extra app in apps_any produces widening reason", func(t *testing.T) {
		compiled := &hubclient.CompiledTriggerPreset{
			Form: hubclient.CompiledTriggerForm{
				Preset:  "github.ci_completed",
				Version: 1,
				Fields: map[string]any{
					"pr":          "octo-org/octo-repo#42",
					"apps_any":    []any{"github-actions", "circleci", "buildkite"},
					"conclusions": []any{"success", "failure"},
				},
			},
		}
		reasons := triggerPresetWideningReasons(compiled, hubclient.TriggerActionSpec{Type: "message"})
		require.Len(t, reasons, 1)
		assert.Equal(t, "apps_any includes circleci, buildkite beyond github-actions", reasons[0])
	})

	t.Run("extra conclusion outside default four produces widening reason", func(t *testing.T) {
		compiled := &hubclient.CompiledTriggerPreset{
			Form: hubclient.CompiledTriggerForm{
				Preset:  "github.ci_completed",
				Version: 1,
				Fields: map[string]any{
					"pr":          "octo-org/octo-repo#42",
					"apps_any":    []any{"github-actions"},
					"conclusions": []any{"success", "neutral", "skipped"},
				},
			},
		}
		reasons := triggerPresetWideningReasons(compiled, hubclient.TriggerActionSpec{Type: "message"})
		require.Len(t, reasons, 1)
		assert.Equal(t, "conclusions includes neutral, skipped beyond success, failure, cancelled, timed_out", reasons[0])
	})

	t.Run("strict refuses widened apps_any and conclusions", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		t.Setenv("SCION_AGENT_ID", "00000000-0000-4000-8000-000000000042")

		schema := hubclient.TriggerPreset{
			ID:     "github.ci_completed",
			Source: "github",
			Fields: []hubclient.TriggerPresetField{
				{Name: "pr", Type: "string", Required: true},
				{Name: "apps_any", Type: "list"},
				{Name: "conclusions", Type: "list"},
			},
		}
		compiledResp := hubclient.CompiledTriggerPreset{
			Match: hubclient.CompiledTriggerMatch{
				Types: []string{"github.check_suite"},
				Rules: []hubclient.CompiledTriggerRule{{Dialect: "cel", Expr: "event.attributes.is_pull_request == 'true'"}},
			},
			Subject: hubclient.CompiledTriggerSubject{Mode: "reuse", CoalesceWindow: "2m0s"},
			Form: hubclient.CompiledTriggerForm{
				Preset:  "github.ci_completed",
				Version: 1,
				Fields: map[string]any{
					"pr":          "octo-org/octo-repo#42",
					"apps_any":    []string{"github-actions", "circleci"},
					"conclusions": []string{"success", "neutral"},
				},
			},
		}

		var createCalled bool
		withMockTriggerPresetHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/trigger-presets":
				_ = json.NewEncoder(w).Encode([]hubclient.TriggerPreset{schema})
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/trigger-presets/compile":
				_ = json.NewEncoder(w).Encode(compiledResp)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
				createCalled = true
				w.WriteHeader(http.StatusCreated)
			default:
				http.NotFound(w, r)
			}
		}, hubsync.CredentialKindOAuth)

		triggerPresetApplyPR = "octo-org/octo-repo#42"
		triggerPresetApplyMessageSelf = true
		triggerPresetApplyStrict = true

		var runErr error
		stderr := captureStderr(t, func() {
			_ = captureStdout(t, func() {
				runErr = runTriggerPresetApply(triggerPresetApplyCmd, []string{"github.ci_completed"})
			})
		})
		require.Error(t, runErr)
		assert.EqualError(t, runErr, "preset apply refused by --strict")
		assert.Contains(t, stderr, "apps_any includes circleci beyond github-actions")
		assert.Contains(t, stderr, "conclusions includes neutral beyond success, failure, cancelled, timed_out")
		assert.False(t, createCalled)
	})
}

func TestTriggerPresetApply_MessageSelfDefaultName(t *testing.T) {
	t.Run("owner and repo with dots and uppercase are lowercased and slugified", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		triggerPresetApplyMessageSelf = true
		got := resolveTriggerPresetApplyName("Google.Cloud_Org/My.Repo--Name#10930")
		assert.Equal(t, "ci-google-cloud-org-my-repo-name-10930", got)
		_, err := triggerhandlers.ValidateTriggerResourceName(got, maxPresetTriggerNameLen)
		assert.NoError(t, err)
	})

	t.Run("200-char repo name is capped at 128 preserving -<n> suffix", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		triggerPresetApplyMessageSelf = true
		longRepo := strings.Repeat("r", 200)
		got := resolveTriggerPresetApplyName("octo-org/" + longRepo + "#98765")
		assert.LessOrEqual(t, len(got), maxPresetTriggerNameLen)
		assert.True(t, strings.HasPrefix(got, "ci-octo-org-"), "got=%s", got)
		assert.True(t, strings.HasSuffix(got, "-98765"), "got=%s", got)
		_, err := triggerhandlers.ValidateTriggerResourceName(got, maxPresetTriggerNameLen)
		assert.NoError(t, err)
	})

	t.Run("explicit --name wins over default", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		triggerPresetApplyMessageSelf = true
		triggerPresetApplyName = "my-custom-ci-trigger"
		got := resolveTriggerPresetApplyName("octo-org/octo-repo#42")
		assert.Equal(t, "my-custom-ci-trigger", got)
	})
}

func TestDefaultMessageSelfTriggerName_Boundaries(t *testing.T) {
	cases := []struct {
		name      string
		owner     string
		repo      string
		prNum     string
		wantExact string
	}{
		// 1-digit suffix "-1" (len 2): availOwner = 123, exact boundary len(ownerSlug) == availOwner-1 (availRepo == 0) is 122
		{name: "1-digit suffix boundary-1 (availRepo==1)", owner: strings.Repeat("a", 121), repo: "repo", prNum: "1"},
		{name: "1-digit suffix exact boundary (availRepo==0, len==availOwner-1)", owner: strings.Repeat("a", 122), repo: "repo", prNum: "1"},
		{name: "1-digit suffix boundary+1 (len==availOwner)", owner: strings.Repeat("a", 123), repo: "repo", prNum: "1"},

		// 2-digit suffix "-42" (len 3): availOwner = 122, exact boundary len(ownerSlug) == availOwner-1 (availRepo == 0) is 121
		{name: "2-digit suffix boundary-1 (availRepo==1)", owner: strings.Repeat("a", 120), repo: "repo", prNum: "42"},
		{name: "2-digit suffix exact boundary (availRepo==0, len==availOwner-1)", owner: strings.Repeat("a", 121), repo: "repo", prNum: "42"},
		{name: "2-digit suffix boundary+1 (len==availOwner)", owner: strings.Repeat("a", 122), repo: "repo", prNum: "42"},

		// 5-digit suffix "-12345" (len 6): availOwner = 119, exact boundary len(ownerSlug) == availOwner-1 (availRepo == 0) is 118
		{name: "5-digit suffix boundary-1 (availRepo==1)", owner: strings.Repeat("a", 117), repo: "repo", prNum: "12345"},
		{name: "5-digit suffix exact boundary (availRepo==0, len==availOwner-1)", owner: strings.Repeat("a", 118), repo: "repo", prNum: "12345"},
		{name: "5-digit suffix boundary+1 (len==availOwner)", owner: strings.Repeat("a", 119), repo: "repo", prNum: "12345"},

		// All-hyphen inputs: slugifyTriggerNamePart trims '-' to "" which falls back to "owner"/"repo"
		{name: "all-hyphen repo input", owner: "owner", repo: "---", prNum: "5", wantExact: "ci-owner-repo-5"},
		{name: "all-hyphen owner input", owner: "---", repo: "repo", prNum: "5", wantExact: "ci-owner-repo-5"},

		// Very long owner and repo
		{name: "very long owner and repo", owner: strings.Repeat("o", 200), repo: strings.Repeat("r", 200), prNum: "42"},
		{name: "very long owner with hyphen at cut and long repo", owner: strings.Repeat("o", 121) + "-" + strings.Repeat("x", 80), repo: strings.Repeat("r", 200), prNum: "42"},

		// Very long PR numbers
		{name: "pr number fills fallback within cap", owner: "octo", repo: "repo", prNum: strings.Repeat("9", 124)},
		{name: "pr number hits exact fallback cap", owner: "octo", repo: "repo", prNum: strings.Repeat("9", 125)},
		{name: "very long pr number exceeds cap", owner: "octo", repo: "repo", prNum: strings.Repeat("9", 200)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prRef := tc.owner + "/" + tc.repo + "#" + tc.prNum
			got := defaultMessageSelfTriggerName(prRef)
			assert.NotEmpty(t, got)
			assert.LessOrEqual(t, len(got), maxPresetTriggerNameLen)
			if tc.wantExact != "" {
				assert.Equal(t, tc.wantExact, got)
			}
			suffix := "-" + tc.prNum
			if len(suffix) <= maxPresetTriggerNameLen {
				assert.True(t, strings.HasSuffix(got, suffix), "expected suffix %q in %q", suffix, got)
			}
			assert.Equal(t, got, defaultMessageSelfTriggerName(prRef), "output must be deterministic")
		})
	}
}

func TestTriggerPresetApply_MessageSelfAndPRSugar(t *testing.T) {
	t.Run("message-self outside agent context is a usage error", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		t.Setenv("SCION_AGENT_ID", "")
		triggerPresetApplyPR = "octo-org/octo-repo#42"
		triggerPresetApplyMessageSelf = true
		_, _, err := validateTriggerPresetApplyAction(nil, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--message-self requires an agent context")
	})

	t.Run("message-self conflicts with --agent, --dispatch, and --comment", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			setup   func()
			wantSub string
		}{
			{
				name: "with --agent",
				setup: func() {
					triggerPresetApplyAgent = "other"
				},
				wantSub: "--message-self cannot be used with --agent",
			},
			{
				name: "with --dispatch",
				setup: func() {
					triggerPresetApplyDispatch = true
				},
				wantSub: "--message-self cannot be used with --action dispatch-agent",
			},
			{
				name: "with --action dispatch-agent",
				setup: func() {
					triggerPresetApplyAction = "dispatch-agent"
				},
				wantSub: "--message-self cannot be used with --action dispatch-agent",
			},
			{
				name: "with --comment",
				setup: func() {
					triggerPresetApplyComment = "hi"
				},
				wantSub: "--message-self cannot be used with --action github.comment",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetTriggerPresetFlags(t)
				t.Setenv("SCION_AGENT_ID", "00000000-0000-4000-8000-000000000042")
				triggerPresetApplyPR = "octo-org/octo-repo#42"
				triggerPresetApplyMessageSelf = true
				tc.setup()
				_, _, err := validateTriggerPresetApplyAction(nil, false)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantSub)
			})
		}
	})

	t.Run("pr sugar and message-self wire up agentId, wake, offline=queue, queueTTL, and untrustedVars", func(t *testing.T) {
		resetTriggerPresetFlags(t)
		const selfID = "00000000-0000-4000-8000-000000000042"
		t.Setenv("SCION_AGENT_ID", selfID)
		triggerPresetApplyPR = "octo-org/octo-repo#42"
		triggerPresetApplyMessageSelf = true

		action, _, err := validateTriggerPresetApplyAction(nil, false)
		require.NoError(t, err)
		assert.Equal(t, "message", action.Type)
		assert.Equal(t, selfID, action.AgentID)
		assert.True(t, action.Wake)
		assert.Equal(t, "queue", action.Offline)
		assert.Equal(t, defaultCIMessageSelfQueueTTL, action.QueueTTLSeconds)
		assert.Equal(t, defaultCIMessageSelfBody, action.Message)
		assert.Contains(t, action.Message, "${event.attributes.html_url?}")
		assert.ElementsMatch(t, []string{
			"event.attributes.conclusion",
			"event.subject",
			"event.attributes.app_slug",
			"event.attributes.html_url",
		}, action.UntrustedVars)
	})
}

func TestBuildTriggerCreateRequestFromPreset_MaxEventAgeSeconds(t *testing.T) {
	baseCompiled := func(fields map[string]any) *hubclient.CompiledTriggerPreset {
		return &hubclient.CompiledTriggerPreset{
			Match: hubclient.CompiledTriggerMatch{
				Types: []string{"github.check_suite"},
				Rules: []hubclient.CompiledTriggerRule{{Dialect: "cel", Expr: "event.attributes.is_pull_request == 'true'"}},
			},
			Subject: hubclient.CompiledTriggerSubject{Mode: "reuse", CoalesceWindow: "2m0s"},
			Form: hubclient.CompiledTriggerForm{
				Preset:  "github.ci_completed",
				Version: 1,
				Fields:  fields,
			},
		}
	}
	action := hubclient.TriggerActionSpec{Type: "message", AgentID: "00000000-0000-4000-8000-000000000042", Message: "hi"}

	t.Run("default 3600 from JSON float64 sets MaxEventAgeSeconds", func(t *testing.T) {
		req, err := buildTriggerCreateRequestFromPreset("ci-default", "", "github", baseCompiled(map[string]any{
			"pr":                    "octo-org/octo-repo#42",
			"max_event_age":         "1h0m0s",
			"max_event_age_seconds": float64(3600),
		}), action)
		require.NoError(t, err)
		require.NotNil(t, req.MaxEventAgeSeconds)
		assert.Equal(t, 3600, *req.MaxEventAgeSeconds)
	})

	t.Run("non-default 7200 from int sets MaxEventAgeSeconds", func(t *testing.T) {
		req, err := buildTriggerCreateRequestFromPreset("ci-custom", "", "github", baseCompiled(map[string]any{
			"pr":                    "octo-org/octo-repo#42",
			"max_event_age":         "2h0m0s",
			"max_event_age_seconds": 7200,
		}), action)
		require.NoError(t, err)
		require.NotNil(t, req.MaxEventAgeSeconds)
		assert.Equal(t, 7200, *req.MaxEventAgeSeconds)
	})

	t.Run("absent max_event_age_seconds leaves MaxEventAgeSeconds nil", func(t *testing.T) {
		req, err := buildTriggerCreateRequestFromPreset("other-preset", "", "github", baseCompiled(map[string]any{
			"pr": "octo-org/octo-repo#42",
		}), action)
		require.NoError(t, err)
		assert.Nil(t, req.MaxEventAgeSeconds)
	})

	t.Run("json.Number 3600 sets MaxEventAgeSeconds", func(t *testing.T) {
		req, err := buildTriggerCreateRequestFromPreset("ci-json-num", "", "github", baseCompiled(map[string]any{
			"pr":                    "octo-org/octo-repo#42",
			"max_event_age_seconds": json.Number("3600"),
		}), action)
		require.NoError(t, err)
		require.NotNil(t, req.MaxEventAgeSeconds)
		assert.Equal(t, 3600, *req.MaxEventAgeSeconds)
	})

	malformedCases := []struct {
		name string
		val  any
	}{
		{name: "fractional float64 3600.5", val: float64(3600.5)},
		{name: "zero int", val: 0},
		{name: "negative int -60", val: -60},
		{name: "string 3600", val: "3600"},
		{name: "non-integer json.Number", val: json.Number("3600.5")},
		{name: "int64 MaxInt32+1", val: int64(math.MaxInt32) + 1},
		{name: "float64 MaxInt32+1", val: float64(math.MaxInt32 + 1)},
		{name: "json.Number MaxInt32+1", val: json.Number("2147483648")},
	}
	if math.MaxInt > math.MaxInt32 {
		overMaxInt32 := int64(math.MaxInt32) + 1
		malformedCases = append(malformedCases, struct {
			name string
			val  any
		}{name: "int MaxInt32+1", val: int(overMaxInt32)})
	}
	for _, tc := range malformedCases {
		t.Run("malformed "+tc.name+" returns error", func(t *testing.T) {
			req, err := buildTriggerCreateRequestFromPreset("ci-bad", "", "github", baseCompiled(map[string]any{
				"pr":                    "octo-org/octo-repo#42",
				"max_event_age_seconds": tc.val,
			}), action)
			require.Error(t, err)
			assert.Nil(t, req)
			assert.Contains(t, err.Error(), "max_event_age_seconds")
		})
	}
}
