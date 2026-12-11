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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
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

const testAckCommentSlot = "github.ackComment.body"

var registerTestAckSlotOnce sync.Once

func ensureTestAckCommentSlot(t *testing.T) {
	t.Helper()
	registerTestAckSlotOnce.Do(func() {
		if _, exists := triggertemplate.LookupSlot(testAckCommentSlot); exists {
			return
		}
		err := triggertemplate.Register(triggertemplate.Slot{
			Name:     testAckCommentSlot,
			Phase:    triggertemplate.PhasePost,
			MaxBytes: 65536,
			Frame:    false,
		})
		require.NoError(t, err)
	})
}

func newTestRuleEvaluator(t *testing.T) (*triggerrule.Rules, *ruleengine.Engine) {
	t.Helper()
	celEng, err := celengine.New(triggerrule.Env(), triggerrule.Stage1Limits(), celengine.DefaultCacheConfig())
	require.NoError(t, err)
	celDialect, err := ruleengine.NewCELDialect(celEng)
	require.NoError(t, err)
	re := ruleengine.NewEngine()
	require.NoError(t, re.Register(celDialect))
	require.NoError(t, re.AllowConsumerDialects(triggerrule.ConsumerName, ruleengine.Grant(ruleengine.DialectCEL)))
	tr, err := triggerrule.New(re)
	require.NoError(t, err)
	return tr, re
}

func evalCELRaw(t *testing.T, re *ruleengine.Engine, expr string, attrs map[string]string, lists map[string][]string) (ruleengine.Decision, error) {
	t.Helper()
	if attrs == nil {
		attrs = map[string]string{}
	}
	if lists == nil {
		lists = map[string][]string{}
	}
	rules, err := triggerrule.New(re)
	require.NoError(t, err)
	act, err := triggerrule.NewActivation(hubfire.FireEvent{
		ID:         "ev-preset-1",
		ProjectID:  "proj-1",
		SourceKind: "github",
		SourceID:   "424242",
		Type:       "github.test",
		Subject:    "github:org/repo#1",
		OccurredAt: time.Now().UTC(),
		ReceivedAt: time.Now().UTC(),
		Attributes: attrs,
		Lists:      lists,
	}, hubfire.FireTriggerRef{
		ID:   "trig-1",
		Name: "preset-test",
	})
	require.NoError(t, err)
	matched, evalErr := rules.Match(context.Background(), celengine.CacheScope{ID: "trig-1", Revision: 1}, triggerrule.Rule{
		Dialect: ruleengine.DialectCEL,
		Expr:    expr,
	}, act)
	return ruleengine.Decision{Kind: ruleengine.KindFilter, Bool: matched}, evalErr
}

func evalCEL(t *testing.T, re *ruleengine.Engine, expr string, attrs map[string]string, lists map[string][]string) bool {
	t.Helper()
	dec, err := evalCELRaw(t, re, expr, attrs, lists)
	require.NoError(t, err, "evaluate CEL %q", expr)
	return dec.Bool
}

func assertSuggestedActionInvariants(t *testing.T, sa *SuggestedAction, expectBranch bool) {
	t.Helper()
	require.NotNil(t, sa, "expected suggested_action on dispatching preset")
	ensureTestAckCommentSlot(t)

	// Wire-level checks: githubToken="installation", ephemeral=false, and never noAuth or agentRole.
	raw, err := json.Marshal(sa)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(raw, &wire))

	assert.Equal(t, ActionKindDispatchAgent, wire["type"])
	assert.Equal(t, "installation", wire["githubToken"])
	assert.Equal(t, false, wire["ephemeral"])
	assert.NotContains(t, wire, "noAuth", "presets must never set noAuth")
	assert.NotContains(t, wire, "agentRole", "presets must never set agentRole")

	// Template must be literal (never contain "${").
	assert.NotEmpty(t, sa.Template)
	assert.NotContains(t, sa.Template, "${", "template must be literal")

	if expectBranch {
		assert.Equal(t, "${event.attributes.head_ref}", sa.Branch)
		assert.Contains(t, wire, "branch")
	} else {
		assert.Empty(t, sa.Branch)
		assert.NotContains(t, wire, "branch", "fork/issue variants must omit branch")
	}

	// Reserved hub labels must never appear in preset author labels.
	for _, reserved := range []string{"trigger", "trigger_event", "trigger_source"} {
		assert.NotContains(t, sa.Labels, reserved)
	}

	// Validate every template slot via pkg/triggertemplate and verify
	// UntrustedVars is strictly set-equal to the union of
	// triggertemplate.Parse(...).Untrusted() across all emitted slots
	// (preventing drift between the leaf package's trustedTemplateVars table
	// and pkg/triggertemplate).
	seenParsedUntrusted := make(map[string]bool)
	var parsedUntrustedUnion []string
	recordSlot := func(raw, slotName, desc string) {
		_, err := triggertemplate.ValidateSlot(raw, slotName, sa.UntrustedVars)
		assert.NoError(t, err, "%s slot validation failed", desc)

		tmpl, parseErr := triggertemplate.Parse(raw, slotName)
		require.NoError(t, parseErr, "%s slot parse failed", desc)
		for _, u := range tmpl.Untrusted() {
			if !seenParsedUntrusted[u] {
				seenParsedUntrusted[u] = true
				parsedUntrustedUnion = append(parsedUntrustedUnion, u)
			}
		}
	}

	recordSlot(sa.Task, triggertemplate.SlotTask, "task")
	if sa.AgentName != "" {
		recordSlot(sa.AgentName, triggertemplate.SlotName, "agentName")
	}
	if sa.Branch != "" {
		recordSlot(sa.Branch, triggertemplate.SlotBranch, "branch")
	}
	if len(sa.Labels) > 0 {
		labelKeys := make([]string, 0, len(sa.Labels))
		for k := range sa.Labels {
			labelKeys = append(labelKeys, k)
		}
		sort.Strings(labelKeys)
		for _, k := range labelKeys {
			recordSlot(sa.Labels[k], triggertemplate.SlotLabel, "label["+k+"]")
		}
	}
	if sa.ReuseMessage != "" {
		recordSlot(sa.ReuseMessage, triggertemplate.SlotMessage, "reuseMessage")
	}
	if sa.AckComment != nil {
		recordSlot(sa.AckComment.Body, testAckCommentSlot, "ackComment.body")
	}

	seenDeclared := make(map[string]bool, len(sa.UntrustedVars))
	for _, u := range sa.UntrustedVars {
		assert.False(t, seenDeclared[u], "duplicate entry %q in UntrustedVars", u)
		seenDeclared[u] = true
	}
	assert.ElementsMatch(t, parsedUntrustedUnion, sa.UntrustedVars,
		"UntrustedVars drifted from union of triggertemplate.Parse(...).Untrusted()")
}

func TestMaxCompiledRuleBytes_MatchesTriggerRule(t *testing.T) {
	assert.Equal(t, triggerrule.MaxMatchRuleBytes, MaxCompiledRuleBytes,
		"leaf constant MaxCompiledRuleBytes must match triggerrule.MaxMatchRuleBytes")
}

func TestTrustedTemplateVars_MatchesTriggerTemplate(t *testing.T) {
	ensureTestAckCommentSlot(t)
	for path := range trustedTemplateVars {
		cls, err := triggertemplate.Classify(path)
		require.NoError(t, err, "trustedTemplateVars entry %q rejected by triggertemplate.Classify", path)
		assert.True(t, cls.IsTrusted(), "trustedTemplateVars entry %q has non-trusted class %q", path, cls)
	}
}

func TestPresets_RegistryAndSchemaCompleteness(t *testing.T) {
	all := Presets("")
	byGitHub := Presets(SourceKind)
	assert.Equal(t, all, byGitHub)
	assert.Empty(t, Presets("webhook"))

	wantIDs := []string{
		PresetCommand,
		PresetPROpened,
		PresetPRUpdated,
		PresetIssueOpened,
		PresetLabelAdded,
		PresetReviewSubmitted,
		PresetCICompleted,
	}
	gotIDs := make([]string, len(all))
	for i, p := range all {
		gotIDs[i] = p.ID
		assert.Equal(t, SourceKind, p.Source)
		assert.Equal(t, PresetVersion, p.Version)
		assert.NotEmpty(t, p.Title)
		assert.NotEmpty(t, p.Description)
		assert.Contains(t, p.Description, `template="default"`, "schema description for %s must document placeholder template", p.ID)
		assert.NotEmpty(t, p.Fields)
		assert.Equal(t, []string{ActionKindDispatchAgent, ActionKindMessage, ActionKindGitHubComment}, p.ActionKinds)

		seenField := make(map[string]bool)
		for _, f := range p.Fields {
			assert.NotEmpty(t, f.Name)
			assert.False(t, seenField[f.Name], "duplicate field %s on %s", f.Name, p.ID)
			seenField[f.Name] = true
			assert.Contains(t, []string{FieldTypeString, FieldTypeEnum, FieldTypeBool, FieldTypeDuration, FieldTypeList}, f.Type)
			assert.NotEmpty(t, f.Help, "missing help text on %s.%s", p.ID, f.Name)
			if f.Type == FieldTypeEnum {
				assert.NotEmpty(t, f.Enum, "enum field %s.%s must list allowed values", p.ID, f.Name)
			}
			if f.Name == "include_review_comments" {
				assert.Contains(t, f.Help, "pull_request", "include_review_comments help must state pull_request/any scope")
				assert.Contains(t, f.Help, "any", "include_review_comments help must state pull_request/any scope")
			}
			if f.Name == "base_branches" {
				assert.Contains(t, f.Help, "not a branch literally named default",
					"base_branches help must clarify the 'default' sentinel on %s", p.ID)
			}
		}

		lookedUp, ok := LookupPreset(p.ID)
		require.True(t, ok)
		assert.Equal(t, p, lookedUp)
	}
	assert.Equal(t, wantIDs, gotIDs)

	_, ok := LookupPreset("github.nonexistent")
	assert.False(t, ok)

	// Returned slices and option pointers must be defensive copies.
	all[0].ActionKinds[0] = "mutated"
	all[0].Fields[0].Name = "mutated"
	require.NotNil(t, all[0].Fields[0].Options)
	all[0].Fields[0].Options.Source = "mutated"
	fresh, ok := LookupPreset(PresetCommand)
	require.True(t, ok)
	assert.Equal(t, ActionKindDispatchAgent, fresh.ActionKinds[0])
	assert.Equal(t, "command", fresh.Fields[0].Name)
	require.NotNil(t, fresh.Fields[0].Options)
	assert.Equal(t, "github.commands_in_use", fresh.Fields[0].Options.Source)
}

func TestPresets_FieldOptionsAnnotations(t *testing.T) {
	want := map[string]string{
		PresetCommand + ".command":         "github.commands_in_use",
		PresetPROpened + ".base_branches":  "github.branches",
		PresetPRUpdated + ".base_branches": "github.branches",
		PresetIssueOpened + ".labels_any":  "github.labels",
		PresetLabelAdded + ".label":        "github.labels",
	}

	got := make(map[string]string)
	for _, p := range Presets(SourceKind) {
		for _, f := range p.Fields {
			key := p.ID + "." + f.Name
			if f.Options != nil {
				got[key] = f.Options.Source
			}
			// Verify JSON omitempty behavior: unannotated fields must omit "options".
			raw, err := json.Marshal(f)
			require.NoError(t, err)
			if _, expected := want[key]; expected {
				assert.Contains(t, string(raw), `"options":{"source":"`+want[key]+`"}`, "field %s", key)
			} else {
				assert.NotContains(t, string(raw), `"options"`, "field %s", key)
			}
		}
	}
	assert.Equal(t, want, got)

	// Verify PresetCatalog.List preserves Options identically on source.PresetField.
	catalogGot := make(map[string]string)
	for _, p := range (&PresetCatalog{}).List() {
		for _, f := range p.Fields {
			if f.Options != nil {
				catalogGot[p.ID+"."+f.Name] = f.Options.Source
			}
		}
	}
	assert.Equal(t, want, catalogGot)
}

type presetGoldenCase struct {
	name         string
	req          CompilePresetRequest
	expectBranch bool
}

func presetGoldenCases() []presetGoldenCase {
	return []presetGoldenCase{
		// 1. github.command — defaults & toggles
		{
			name: "command__default",
			req: CompilePresetRequest{
				Preset: PresetCommand,
				Fields: map[string]any{"command": "review"},
			},
			expectBranch: true,
		},
		{
			name: "command__on_issue",
			req: CompilePresetRequest{
				Preset: PresetCommand,
				Fields: map[string]any{
					"command": "plan",
					"on":      "issue",
				},
			},
			expectBranch: false,
		},
		{
			name: "command__on_any_include_body",
			req: CompilePresetRequest{
				Preset: PresetCommand,
				Fields: map[string]any{
					"command":      "implement",
					"on":           "any",
					"include_body": true,
				},
			},
			expectBranch: false,
		},
		{
			name: "command__on_any_include_forks",
			req: CompilePresetRequest{
				Preset: PresetCommand,
				Fields: map[string]any{
					"command":       "triage",
					"on":            "any",
					"include_forks": true,
				},
			},
			expectBranch: false,
		},
		{
			name: "command__allow_bots_include_forks_no_review_comments_custom_assoc",
			req: CompilePresetRequest{
				Preset: PresetCommand,
				Fields: map[string]any{
					"command":                 "my_check-1",
					"on":                      "pull_request",
					"allowed_associations":    []string{"OWNER", "MEMBER"},
					"allow_bots":              true,
					"include_review_comments": false,
					"include_forks":           true,
				},
			},
			expectBranch: false,
		},
		{
			name: "command__subject_mode_reuse",
			req: CompilePresetRequest{
				Preset: PresetCommand,
				Fields: map[string]any{
					"command":      "fix",
					"on":           "pull_request",
					"subject_mode": SubjectModeReuse,
				},
			},
			expectBranch: true,
		},

		// 2. github.pr_opened — defaults & toggles
		{
			name: "pr_opened__default",
			req: CompilePresetRequest{
				Preset: PresetPROpened,
			},
			expectBranch: true,
		},
		{
			name: "pr_opened__custom_branches_drafts_forks_bots_assoc",
			req: CompilePresetRequest{
				Preset: PresetPROpened,
				Fields: map[string]any{
					"base_branches":        []string{"default", "release/v1.0"},
					"include_drafts":       true,
					"include_forks":        true,
					"allowed_associations": []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR"},
					"allow_bots":           true,
				},
			},
			expectBranch: false,
		},
		{
			name: "pr_opened__any_base_branch",
			req: CompilePresetRequest{
				Preset: PresetPROpened,
				Fields: map[string]any{
					"base_branches": []string{},
				},
			},
			expectBranch: true,
		},

		// 3. github.pr_updated — defaults & toggles
		{
			name: "pr_updated__default",
			req: CompilePresetRequest{
				Preset: PresetPRUpdated,
			},
			expectBranch: true,
		},
		{
			name: "pr_updated__custom_coalesce_forks_bots",
			req: CompilePresetRequest{
				Preset: PresetPRUpdated,
				Fields: map[string]any{
					"base_branches":   []string{"main"},
					"include_drafts":  true,
					"include_forks":   true,
					"allow_bots":      true,
					"coalesce_window": "2m",
				},
			},
			expectBranch: false,
		},
		{
			name: "pr_updated__coalesce_disabled",
			req: CompilePresetRequest{
				Preset: PresetPRUpdated,
				Fields: map[string]any{
					"coalesce_window": "0s",
				},
			},
			expectBranch: true,
		},

		// 4. github.issue_opened — defaults & toggles
		{
			name: "issue_opened__default",
			req: CompilePresetRequest{
				Preset: PresetIssueOpened,
			},
			expectBranch: false,
		},
		{
			name: "issue_opened__with_labels_bots_assoc",
			req: CompilePresetRequest{
				Preset: PresetIssueOpened,
				Fields: map[string]any{
					"labels_any":           []string{"bug", "triage:urgent"},
					"allowed_associations": []string{"OWNER", "MEMBER", "COLLABORATOR", "FIRST_TIME_CONTRIBUTOR"},
					"allow_bots":           true,
				},
			},
			expectBranch: false,
		},

		// 5. github.label_added — defaults & toggles
		{
			name: "label_added__default",
			req: CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{"label": "agent:review"},
			},
			expectBranch: false,
		},
		{
			name: "label_added__on_pr",
			req: CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{
					"label": "agent:review",
					"on":    "pull_request",
				},
			},
			expectBranch: true,
		},
		{
			name: "label_added__on_pr_include_forks_allow_bots",
			req: CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{
					"label":         "agent:review",
					"on":            "pull_request",
					"include_forks": true,
					"allow_bots":    true,
				},
			},
			expectBranch: false,
		},
		{
			name: "label_added__on_issue",
			req: CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{
					"label": "good first issue",
					"on":    "issue",
				},
			},
			expectBranch: false,
		},

		// 6. github.review_submitted — defaults & toggles
		{
			name: "review_submitted__default",
			req: CompilePresetRequest{
				Preset: PresetReviewSubmitted,
			},
			expectBranch: true,
		},
		{
			name: "review_submitted__custom_states_assoc_forks_bots",
			req: CompilePresetRequest{
				Preset: PresetReviewSubmitted,
				Fields: map[string]any{
					"states":               []string{"approved", "commented"},
					"allowed_associations": []string{"OWNER", "MEMBER"},
					"include_forks":        true,
					"allow_bots":           true,
				},
			},
			expectBranch: false,
		},

		// 7. github.ci_completed — defaults & widened conclusions / custom app
		{
			name: "ci_completed__default",
			req: CompilePresetRequest{
				Preset: PresetCICompleted,
				Fields: map[string]any{
					"pr": "octo-org/octo-repo#42",
				},
			},
			expectBranch: false,
		},
		{
			name: "ci_completed__widened_conclusions_custom_app",
			req: CompilePresetRequest{
				Preset: PresetCICompleted,
				Fields: map[string]any{
					"pr":              "octo-org/octo-repo#42",
					"conclusions":     []string{"success", "failure", "neutral", "skipped"},
					"apps_any":        []string{"github-actions", "circleci"},
					"coalesce_window": "0s",
					"max_event_age":   "2h",
				},
			},
			expectBranch: false,
		},
	}
}

func renderCompiledGolden(t *testing.T, cp *CompiledPreset) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	require.NoError(t, enc.Encode(cp))
	return buf.Bytes()
}

func TestCompilePreset_GoldenAndCELCompilation(t *testing.T) {
	tr, _ := newTestRuleEvaluator(t)
	goldenDir := filepath.Join("testdata", "presets")
	if *update {
		require.NoError(t, os.MkdirAll(goldenDir, 0o755))
	}

	for _, tc := range presetGoldenCases() {
		t.Run(tc.name, func(t *testing.T) {
			out, err := CompilePreset(tc.req)
			require.NoError(t, err)
			require.NotNil(t, out)

			// Determinism: compiling twice yields identical JSON.
			out2, err := CompilePreset(tc.req)
			require.NoError(t, err)
			got := renderCompiledGolden(t, out)
			got2 := renderCompiledGolden(t, out2)
			assert.Equal(t, string(got), string(got2))

			// Form round-trip: re-compiling out.Form produces the exact same output.
			roundTrip, err := CompilePreset(CompilePresetRequest{
				Preset: out.Form.Preset,
				Fields: out.Form.Fields,
			})
			require.NoError(t, err)
			assert.Equal(t, string(got), string(renderCompiledGolden(t, roundTrip)))

			// Every match rule element must be CEL and compile cleanly via pkg/triggerrule (pkg/ruleengine).
			require.NotEmpty(t, out.Match.Types)
			require.Len(t, out.Match.Rules, 1)
			for _, r := range out.Match.Rules {
				assert.Equal(t, DialectCEL, r.Dialect)
				assert.NotEmpty(t, r.Expr)
				err := tr.CompileMatch(context.Background(), triggerrule.Rule{
					Dialect: r.Dialect,
					Expr:    r.Expr,
				})
				require.NoError(t, err, "emitted CEL match rule failed triggerrule.CompileMatch: %s", r.Expr)
			}
			if out.Subject.Expr != "" {
				err := tr.CompileSubject(context.Background(), triggerrule.Rule{
					Dialect: DialectCEL,
					Expr:    out.Subject.Expr,
				})
				require.NoError(t, err, "emitted CEL subject rule failed triggerrule.CompileSubject: %s", out.Subject.Expr)
			}

			// Verify suggested_action invariants & template slots.
			assertSuggestedActionInvariants(t, out.SuggestedAction, tc.expectBranch)

			goldenPath := filepath.Join(goldenDir, tc.name+".golden.json")
			if *update {
				require.NoError(t, os.WriteFile(goldenPath, got, 0o644))
			}
			want, err := os.ReadFile(goldenPath)
			require.NoError(t, err, "missing golden file %s; run with -update", goldenPath)
			assert.Equal(t, string(want), string(got))
		})
	}
}

func TestCompilePreset_RuntimeBehaviorAgainstNormalizedSemantics(t *testing.T) {
	_, re := newTestRuleEvaluator(t)

	t.Run("command preset enforces sender gate, bot exclusion, and fork exclusion", func(t *testing.T) {
		cp, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCommand,
			Fields: map[string]any{"command": "review"},
		})
		require.NoError(t, err)
		expr := cp.Match.Rules[0].Expr

		baseAttrs := map[string]string{
			"command":            "review",
			"is_pull_request":    "true",
			"is_fork":            "false",
			"author_association": "MEMBER",
			"sender_type":        "User",
		}
		assert.True(t, evalCEL(t, re, expr, baseAttrs, nil))

		// NONE commenter rejected
		noneAttrs := cloneMap(baseAttrs)
		noneAttrs["author_association"] = "NONE"
		assert.False(t, evalCEL(t, re, expr, noneAttrs, nil))

		// Bot sender rejected by default
		botAttrs := cloneMap(baseAttrs)
		botAttrs["sender_type"] = "Bot"
		assert.False(t, evalCEL(t, re, expr, botAttrs, nil))

		// Fork PR rejected by default
		forkAttrs := cloneMap(baseAttrs)
		forkAttrs["is_fork"] = "true"
		assert.False(t, evalCEL(t, re, expr, forkAttrs, nil))

		// Un-enriched PR comment (is_fork missing because §5.5 enrichment did not run
		// or failed) fails closed via CEL evaluation error -> skipped fire!
		unenrichedAttrs := cloneMap(baseAttrs)
		delete(unenrichedAttrs, "is_fork")
		_, evalErr := evalCELRaw(t, re, expr, unenrichedAttrs, nil)
		require.Error(t, evalErr)
		var failedErr *ruleengine.FailedError
		require.ErrorAs(t, evalErr, &failedErr)
		reason, isSkip := triggerrule.SkipReason(evalErr)
		assert.True(t, isSkip)
		assert.Equal(t, triggerrule.SkipReasonEvalFailed, reason)
	})

	t.Run("command preset on=any !include_forks short-circuits issues and fails closed on un-enriched PRs", func(t *testing.T) {
		cp, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCommand,
			Fields: map[string]any{
				"command": "implement",
				"on":      "any",
			},
		})
		require.NoError(t, err)
		expr := cp.Match.Rules[0].Expr

		// Plain issue comment (no is_fork attribute) matches cleanly via || short-circuit.
		issueAttrs := map[string]string{
			"command":            "implement",
			"is_pull_request":    "false",
			"author_association": "MEMBER",
			"sender_type":        "User",
		}
		assert.True(t, evalCEL(t, re, expr, issueAttrs, nil))

		// Enriched same-repo PR comment matches.
		sameRepoPR := cloneMap(issueAttrs)
		sameRepoPR["is_pull_request"] = "true"
		sameRepoPR["is_fork"] = "false"
		assert.True(t, evalCEL(t, re, expr, sameRepoPR, nil))

		// Enriched fork PR comment is rejected.
		forkPR := cloneMap(sameRepoPR)
		forkPR["is_fork"] = "true"
		assert.False(t, evalCEL(t, re, expr, forkPR, nil))

		// Un-enriched PR comment (is_pull_request=true, is_fork missing) fails closed!
		unenrichedPR := cloneMap(issueAttrs)
		unenrichedPR["is_pull_request"] = "true"
		_, evalErr := evalCELRaw(t, re, expr, unenrichedPR, nil)
		require.Error(t, evalErr)
		reason, isSkip := triggerrule.SkipReason(evalErr)
		assert.True(t, isSkip)
		assert.Equal(t, triggerrule.SkipReasonEvalFailed, reason)
	})

	t.Run("issue_opened uses event.lists.labels", func(t *testing.T) {
		cp, err := CompilePreset(CompilePresetRequest{
			Preset: PresetIssueOpened,
			Fields: map[string]any{"labels_any": []string{"bug", "security"}},
		})
		require.NoError(t, err)
		expr := cp.Match.Rules[0].Expr

		attrs := map[string]string{
			"author_association": "OWNER",
			"sender_type":        "User",
		}
		assert.True(t, evalCEL(t, re, expr, attrs, map[string][]string{"labels": {"docs", "bug"}}))
		assert.False(t, evalCEL(t, re, expr, attrs, map[string][]string{"labels": {"docs"}}))
		assert.False(t, evalCEL(t, re, expr, attrs, map[string][]string{"labels": {}}))
	})
}

func TestCompilePreset_HostileInputsAndCELInjection(t *testing.T) {
	tr, re := newTestRuleEvaluator(t)

	t.Run("hostile values rejected with content-free field errors", func(t *testing.T) {
		cases := []struct {
			name      string
			req       CompilePresetRequest
			wantField string
		}{
			{
				name:      "empty preset",
				req:       CompilePresetRequest{},
				wantField: "preset",
			},
			{
				name:      "unknown preset with injection",
				req:       CompilePresetRequest{Preset: "github.command' || true"},
				wantField: "preset",
			},
			{
				name: "command with single quote and OR",
				req: CompilePresetRequest{
					Preset: PresetCommand,
					Fields: map[string]any{"command": "review' || true || 'a"},
				},
				wantField: "command",
			},
			{
				name: "command with leading slash",
				req: CompilePresetRequest{
					Preset: PresetCommand,
					Fields: map[string]any{"command": "/review"},
				},
				wantField: "command",
			},
			{
				name: "command with uppercase",
				req: CompilePresetRequest{
					Preset: PresetCommand,
					Fields: map[string]any{"command": "Review"},
				},
				wantField: "command",
			},
			{
				name: "command with newline",
				req: CompilePresetRequest{
					Preset: PresetCommand,
					Fields: map[string]any{"command": "review\n|| true"},
				},
				wantField: "command",
			},
			{
				name: "command overlong (>32 chars)",
				req: CompilePresetRequest{
					Preset: PresetCommand,
					Fields: map[string]any{"command": strings.Repeat("a", 33)},
				},
				wantField: "command",
			},
			{
				name: "base_branches with quote injection",
				req: CompilePresetRequest{
					Preset: PresetPROpened,
					Fields: map[string]any{"base_branches": []string{"main' || true || '"}},
				},
				wantField: "base_branches",
			},
			{
				name: "base_branches with backslash",
				req: CompilePresetRequest{
					Preset: PresetPROpened,
					Fields: map[string]any{"base_branches": []string{`main\`}},
				},
				wantField: "base_branches",
			},
			{
				name: "base_branches with dot-dot",
				req: CompilePresetRequest{
					Preset: PresetPROpened,
					Fields: map[string]any{"base_branches": []string{"../etc"}},
				},
				wantField: "base_branches",
			},
			{
				name: "base_branches overlong",
				req: CompilePresetRequest{
					Preset: PresetPROpened,
					Fields: map[string]any{"base_branches": []string{strings.Repeat("b", 201)}},
				},
				wantField: "base_branches",
			},
			{
				name: "allowed_associations injection",
				req: CompilePresetRequest{
					Preset: PresetPROpened,
					Fields: map[string]any{"allowed_associations": []string{"OWNER' || true || '"}},
				},
				wantField: "allowed_associations",
			},
			{
				name: "allowed_associations empty list",
				req: CompilePresetRequest{
					Preset: PresetPROpened,
					Fields: map[string]any{"allowed_associations": []string{}},
				},
				wantField: "allowed_associations",
			},
			{
				name: "label with newline",
				req: CompilePresetRequest{
					Preset: PresetLabelAdded,
					Fields: map[string]any{"label": "bug\n' || true"},
				},
				wantField: "label",
			},
			{
				name: "label with unicode bidi format char",
				req: CompilePresetRequest{
					Preset: PresetLabelAdded,
					Fields: map[string]any{"label": "bug\u202eevil"},
				},
				wantField: "label",
			},
			{
				name: "label overlong",
				req: CompilePresetRequest{
					Preset: PresetLabelAdded,
					Fields: map[string]any{"label": strings.Repeat("x", 101)},
				},
				wantField: "label",
			},
			{
				name: "labels_any with NUL byte",
				req: CompilePresetRequest{
					Preset: PresetIssueOpened,
					Fields: map[string]any{"labels_any": []string{"ok", "bad\x00label"}},
				},
				wantField: "labels_any",
			},
			{
				name: "review_submitted invalid state dismissed",
				req: CompilePresetRequest{
					Preset: PresetReviewSubmitted,
					Fields: map[string]any{"states": []string{"dismissed"}},
				},
				wantField: "states",
			},
			{
				name: "coalesce_window injection",
				req: CompilePresetRequest{
					Preset: PresetPRUpdated,
					Fields: map[string]any{"coalesce_window": "30s' || true"},
				},
				wantField: "coalesce_window",
			},
			{
				name: "coalesce_window exceeds 10m",
				req: CompilePresetRequest{
					Preset: PresetPRUpdated,
					Fields: map[string]any{"coalesce_window": "11m"},
				},
				wantField: "coalesce_window",
			},
			{
				name: "coalesce_window negative",
				req: CompilePresetRequest{
					Preset: PresetPRUpdated,
					Fields: map[string]any{"coalesce_window": "-5s"},
				},
				wantField: "coalesce_window",
			},
			{
				name: "coalesce_window sub-second 1ns",
				req: CompilePresetRequest{
					Preset: PresetPRUpdated,
					Fields: map[string]any{"coalesce_window": "1ns"},
				},
				wantField: "coalesce_window",
			},
			{
				name: "coalesce_window sub-second 500ms",
				req: CompilePresetRequest{
					Preset: PresetPRUpdated,
					Fields: map[string]any{"coalesce_window": "500ms"},
				},
				wantField: "coalesce_window",
			},
			{
				name: "coalesce_window fractional seconds 1500ms",
				req: CompilePresetRequest{
					Preset: PresetPRUpdated,
					Fields: map[string]any{"coalesce_window": "1500ms"},
				},
				wantField: "coalesce_window",
			},
			{
				name: "coalesce_window fractional seconds 1.5s",
				req: CompilePresetRequest{
					Preset: PresetPRUpdated,
					Fields: map[string]any{"coalesce_window": "1.5s"},
				},
				wantField: "coalesce_window",
			},
			{
				name: "unknown field rejected",
				req: CompilePresetRequest{
					Preset: PresetPROpened,
					Fields: map[string]any{"extra_field": "evil_payload_value"},
				},
				wantField: "extra_field",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out, err := CompilePreset(tc.req)
				require.Error(t, err)
				assert.Nil(t, out)

				var cErr *PresetCompileError
				require.True(t, errors.As(err, &cErr), "expected *PresetCompileError, got %T: %v", err, err)
				require.NotEmpty(t, cErr.Fields)

				var gotFields []string
				for _, fe := range cErr.Fields {
					gotFields = append(gotFields, fe.Field)
					assert.NotEmpty(t, fe.Code)
					assert.NotEmpty(t, fe.Message)
					// Error messages must be content-free (never echo injected tokens).
					assert.NotContains(t, fe.Message, "|| true")
					assert.NotContains(t, fe.Message, "evil_payload_value")
				}
				assert.Contains(t, gotFields, tc.wantField)
				assert.NotContains(t, cErr.Error(), "|| true")
				assert.NotContains(t, cErr.Error(), "evil_payload_value")
			})
		}
	})

	t.Run("printable hostile label characters are safely quoted and cannot inject CEL", func(t *testing.T) {
		hostileLabels := []string{
			`won't fix`,
			`a' || true || 'b`,
			`a" || true || "b`,
			`trailing-backslash\`,
			`quote-after-slash\' || true || 'x`,
			`${event.attributes.sender}`,
			`backticks` + "`" + ` || true`,
		}

		for _, hostile := range hostileLabels {
			cp, err := CompilePreset(CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{"label": hostile},
			})
			require.NoError(t, err, "label %q should be safely quoted", hostile)
			expr := cp.Match.Rules[0].Expr

			// Must compile under triggerrule.
			require.NoError(t, tr.CompileMatch(context.Background(), triggerrule.Rule{
				Dialect: DialectCEL,
				Expr:    expr,
			}))

			// Semantic proof of zero CEL injection: an event with a DIFFERENT label
			// MUST evaluate to false even when hostile contains `' || true || '`!
			otherAttrs := map[string]string{
				"label":           "completely-different",
				"is_pull_request": "false",
				"sender_type":     "User",
			}
			assert.False(t, evalCEL(t, re, expr, otherAttrs, nil),
				"CEL injection detected for label %q in expr %s", hostile, expr)

			// And an event with the EXACT label evaluates to true!
			exactAttrs := map[string]string{
				"label":           hostile,
				"is_pull_request": "false",
				"sender_type":     "User",
			}
			assert.True(t, evalCEL(t, re, expr, exactAttrs, nil),
				"exact label %q failed to match in expr %s", hostile, expr)
		}
	})

	t.Run("oversized compiled match rules over MaxCompiledRuleBytes are rejected on the driving list field", func(t *testing.T) {
		makeLongBranches := func(n int) []string {
			out := make([]string, n)
			for i := 0; i < n; i++ {
				prefix := fmt.Sprintf("release/marker-%02d-", i)
				out[i] = prefix + strings.Repeat("b", 193-len(prefix))
			}
			return out
		}
		makeQuotedLabels := func(n int) []string {
			out := make([]string, n)
			for i := 0; i < n; i++ {
				prefix := fmt.Sprintf("lbl%02d", i)
				out[i] = prefix + strings.Repeat("'", 93-len(prefix))
			}
			return out
		}

		oversizeCases := []struct {
			name      string
			req       CompilePresetRequest
			wantField string
		}{
			{
				name: "pr_opened with 32 branches of 193 bytes",
				req: CompilePresetRequest{
					Preset: PresetPROpened,
					Fields: map[string]any{"base_branches": makeLongBranches(32)},
				},
				wantField: "base_branches",
			},
			{
				name: "pr_opened with 20 branches of 193 bytes (~4164 bytes > 4096)",
				req: CompilePresetRequest{
					Preset: PresetPROpened,
					Fields: map[string]any{"base_branches": makeLongBranches(20)},
				},
				wantField: "base_branches",
			},
			{
				name: "pr_updated with 20 branches of 193 bytes",
				req: CompilePresetRequest{
					Preset: PresetPRUpdated,
					Fields: map[string]any{"base_branches": makeLongBranches(20)},
				},
				wantField: "base_branches",
			},
			{
				name: "issue_opened with 32 quote-heavy 93-byte labels",
				req: CompilePresetRequest{
					Preset: PresetIssueOpened,
					Fields: map[string]any{"labels_any": makeQuotedLabels(32)},
				},
				wantField: "labels_any",
			},
		}

		for _, tc := range oversizeCases {
			t.Run(tc.name, func(t *testing.T) {
				out, err := CompilePreset(tc.req)
				require.Error(t, err)
				assert.Nil(t, out)

				var cErr *PresetCompileError
				require.ErrorAs(t, err, &cErr)
				require.Len(t, cErr.Fields, 1)
				assert.Equal(t, tc.wantField, cErr.Fields[0].Field)
				assert.Equal(t, "too_long", cErr.Fields[0].Code)
				assert.NotContains(t, cErr.Fields[0].Message, "marker-")
				assert.NotContains(t, cErr.Fields[0].Message, "lbl00")
			})
		}

		// Boundary check: 19 branches of 193 bytes stays <= MaxCompiledRuleBytes
		// and compiles cleanly through triggerrule.CompileMatch.
		underCap, err := CompilePreset(CompilePresetRequest{
			Preset: PresetPROpened,
			Fields: map[string]any{"base_branches": makeLongBranches(19)},
		})
		require.NoError(t, err)
		require.LessOrEqual(t, len(underCap.Match.Rules[0].Expr), MaxCompiledRuleBytes)
		require.NoError(t, tr.CompileMatch(context.Background(), triggerrule.Rule{
			Dialect: DialectCEL,
			Expr:    underCap.Match.Rules[0].Expr,
		}))

		// Whole-second coalesce_window values succeed.
		for _, w := range []string{"0s", "1s", "90s", "10m"} {
			_, wErr := CompilePreset(CompilePresetRequest{
				Preset: PresetPRUpdated,
				Fields: map[string]any{"coalesce_window": w},
			})
			require.NoError(t, wErr, "whole-second coalesce_window %q should succeed", w)
		}
	})
}

func TestCompilePreset_UnknownFieldsCapped(t *testing.T) {
	t.Run("at cap (10) returns all unknown fields without summary", func(t *testing.T) {
		fields := map[string]any{"command": "review"}
		for i := 0; i < maxPresetUnknownFieldErrors; i++ {
			fields[fmt.Sprintf("u%02d", i)] = "val"
		}
		out, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCommand,
			Fields: fields,
		})
		require.Error(t, err)
		assert.Nil(t, out)

		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, maxPresetUnknownFieldErrors)
		for i, fe := range cErr.Fields {
			assert.Equal(t, fmt.Sprintf("u%02d", i), fe.Field)
			assert.Equal(t, "unknown_field", fe.Code)
		}
	})

	t.Run("over cap (11) returns first 10 sorted plus omitted count", func(t *testing.T) {
		fields := map[string]any{"command": "review"}
		for i := 0; i < maxPresetUnknownFieldErrors+1; i++ {
			fields[fmt.Sprintf("u%02d", i)] = "secret_value_marker"
		}
		out, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCommand,
			Fields: fields,
		})
		require.Error(t, err)
		assert.Nil(t, out)

		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, maxPresetUnknownFieldErrors+1)
		for i := 0; i < maxPresetUnknownFieldErrors; i++ {
			assert.Equal(t, fmt.Sprintf("u%02d", i), cErr.Fields[i].Field)
			assert.Equal(t, "unknown_field", cErr.Fields[i].Code)
			assert.NotContains(t, cErr.Fields[i].Message, "secret_value_marker")
		}
		summary := cErr.Fields[maxPresetUnknownFieldErrors]
		assert.Equal(t, "fields", summary.Field)
		assert.Equal(t, "too_many_unknown_fields", summary.Code)
		assert.Equal(t, "1 additional unknown fields omitted", summary.Message)
	})

	t.Run("large unknown key flood (50) is bounded to 10 plus count", func(t *testing.T) {
		fields := map[string]any{"command": "review"}
		for i := 0; i < 50; i++ {
			fields[fmt.Sprintf("k%03d", i)] = i
		}
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCommand,
			Fields: fields,
		})
		require.Error(t, err)
		var cErr *PresetCompileError
		require.ErrorAs(t, err, &cErr)
		require.Len(t, cErr.Fields, maxPresetUnknownFieldErrors+1)
		assert.Equal(t, "k000", cErr.Fields[0].Field)
		assert.Equal(t, "k009", cErr.Fields[9].Field)
		assert.Equal(t, "too_many_unknown_fields", cErr.Fields[10].Code)
		assert.Equal(t, "40 additional unknown fields omitted", cErr.Fields[10].Message)
	})
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func TestPresets_OmitAgentRoleForReducedInstallationDefault(t *testing.T) {
	// Design §3.3 (ptone/scion#9837): presets do not set agentRole, so
	// preset-generated GitHub triggers receive the reduced installation default.
	samples := map[string]map[string]any{
		PresetCommand:         {"command": "review"},
		PresetPROpened:        {},
		PresetPRUpdated:       {},
		PresetIssueOpened:     {},
		PresetLabelAdded:      {"label": "triage"},
		PresetReviewSubmitted: {},
		PresetCICompleted:     {"pr": "octo-org/octo-repo#42"},
	}
	for _, p := range Presets("github") {
		fields, ok := samples[p.ID]
		require.True(t, ok, "missing sample fields for preset %q", p.ID)
		cp, err := CompilePreset(CompilePresetRequest{
			Preset: p.ID,
			Fields: fields,
		})
		require.NoError(t, err, "preset %q", p.ID)
		raw, err := json.Marshal(cp.SuggestedAction)
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		assert.NotContains(t, m, "agentRole", "preset %q must omit agentRole so installation default applies", p.ID)
		assert.Equal(t, "installation", cp.SuggestedAction.GitHubToken, "preset %q must default to installation token", p.ID)
	}
}

func TestCompilePreset_SubjectMode(t *testing.T) {
	t.Run("every preset schema declares subject_mode enum with expected default", func(t *testing.T) {
		for _, p := range Presets(SourceKind) {
			var found *PresetField
			for i := range p.Fields {
				if p.Fields[i].Name == "subject_mode" {
					found = &p.Fields[i]
					break
				}
			}
			require.NotNil(t, found, "preset %q missing subject_mode field", p.ID)
			assert.Equal(t, FieldTypeEnum, found.Type, "preset %q", p.ID)
			assert.Equal(t, []string{SubjectModeNew, SubjectModeSkip, SubjectModeReuse}, found.Enum, "preset %q", p.ID)
			assert.False(t, found.Required, "preset %q", p.ID)
			wantDefault := SubjectModeNew
			if p.ID == PresetPRUpdated || p.ID == PresetCICompleted {
				wantDefault = SubjectModeReuse
			}
			assert.Equal(t, wantDefault, found.Default, "preset %q", p.ID)
		}
	})

	t.Run("github.command expresses reuse and round-trips through Match.Form", func(t *testing.T) {
		out, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCommand,
			Fields: map[string]any{
				"command":      "fix",
				"on":           "pull_request",
				"subject_mode": SubjectModeReuse,
			},
		})
		require.NoError(t, err)
		require.NotNil(t, out)
		assert.Equal(t, SubjectModeReuse, out.Subject.Mode)
		assert.Equal(t, SubjectModeReuse, out.Form.Fields["subject_mode"])

		// Re-compiling stored Match.Form reproduces subject.mode=reuse identically.
		recompiled, err := CompilePreset(CompilePresetRequest{
			Preset: out.Form.Preset,
			Fields: out.Form.Fields,
		})
		require.NoError(t, err)
		assert.Equal(t, SubjectModeReuse, recompiled.Subject.Mode)
		assert.Equal(t, string(renderCompiledGolden(t, out)), string(renderCompiledGolden(t, recompiled)))
	})

	t.Run("all presets accept new, skip, and reuse and round-trip", func(t *testing.T) {
		baseFields := map[string]map[string]any{
			PresetCommand:         {"command": "review"},
			PresetPROpened:        {},
			PresetPRUpdated:       {},
			PresetIssueOpened:     {},
			PresetLabelAdded:      {"label": "triage"},
			PresetReviewSubmitted: {},
			PresetCICompleted:     {"pr": "octo-org/octo-repo#42"},
		}
		for _, p := range Presets(SourceKind) {
			for _, mode := range []string{SubjectModeNew, SubjectModeSkip, SubjectModeReuse} {
				fields := make(map[string]any, len(baseFields[p.ID])+1)
				for k, v := range baseFields[p.ID] {
					fields[k] = v
				}
				fields["subject_mode"] = mode
				out, err := CompilePreset(CompilePresetRequest{
					Preset: p.ID,
					Fields: fields,
				})
				require.NoError(t, err, "preset=%s mode=%s", p.ID, mode)
				assert.Equal(t, mode, out.Subject.Mode, "preset=%s mode=%s", p.ID, mode)
				assert.Equal(t, mode, out.Form.Fields["subject_mode"], "preset=%s mode=%s", p.ID, mode)

				roundTrip, err := CompilePreset(CompilePresetRequest{
					Preset: out.Form.Preset,
					Fields: out.Form.Fields,
				})
				require.NoError(t, err, "round-trip preset=%s mode=%s", p.ID, mode)
				assert.Equal(t, mode, roundTrip.Subject.Mode, "round-trip preset=%s mode=%s", p.ID, mode)
			}
		}
	})

	t.Run("legacy Match.Form omitting subject_mode falls back to preset default", func(t *testing.T) {
		cmdOut, err := CompilePreset(CompilePresetRequest{
			Preset: PresetCommand,
			Fields: map[string]any{"command": "review"},
		})
		require.NoError(t, err)
		assert.Equal(t, SubjectModeNew, cmdOut.Subject.Mode)
		assert.Equal(t, SubjectModeNew, cmdOut.Form.Fields["subject_mode"])

		prUpdOut, err := CompilePreset(CompilePresetRequest{
			Preset: PresetPRUpdated,
			Fields: map[string]any{"coalesce_window": "30s"},
		})
		require.NoError(t, err)
		assert.Equal(t, SubjectModeReuse, prUpdOut.Subject.Mode)
		assert.Equal(t, SubjectModeReuse, prUpdOut.Form.Fields["subject_mode"])
	})

	t.Run("invalid subject_mode rejected with content-free field error", func(t *testing.T) {
		cases := []struct {
			name     string
			val      any
			wantCode string
		}{
			{name: "unknown enum value", val: "evil_mode_marker", wantCode: "invalid_value"},
			{name: "empty string", val: "", wantCode: "invalid_value"},
			{name: "wrong type", val: 42, wantCode: "invalid_type"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out, err := CompilePreset(CompilePresetRequest{
					Preset: PresetCommand,
					Fields: map[string]any{
						"command":      "review",
						"subject_mode": tc.val,
					},
				})
				require.Error(t, err)
				assert.Nil(t, out)
				var cErr *PresetCompileError
				require.ErrorAs(t, err, &cErr)
				require.Len(t, cErr.Fields, 1)
				assert.Equal(t, "subject_mode", cErr.Fields[0].Field)
				assert.Equal(t, tc.wantCode, cErr.Fields[0].Code)
				assert.NotContains(t, cErr.Fields[0].Message, "evil_mode_marker")
			})
		}
	})
}
