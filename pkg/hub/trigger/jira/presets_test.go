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

package jira

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRuleEvaluator(t *testing.T) *triggerrule.Rules {
	t.Helper()
	tr, err := triggerrule.NewDefault()
	require.NoError(t, err)
	return tr
}

func TestMaxCompiledRuleBytes_MatchesTriggerRule(t *testing.T) {
	assert.Equal(t, triggerrule.MaxMatchRuleBytes, MaxCompiledRuleBytes)
}

func TestPresetCatalog_ListAndOptions(t *testing.T) {
	cat := &PresetCatalog{}
	listed := cat.List()
	require.Len(t, listed, 4)

	ids := make([]string, len(listed))
	gotOptions := map[string]string{}
	for i, p := range listed {
		ids[i] = p.ID
		assert.Equal(t, SourceKind, p.Source)
		assert.Equal(t, PresetVersion, p.Version)
		assert.Equal(t, []string{ActionKindDispatchAgent, ActionKindMessage}, p.ActionKinds)
		for _, f := range p.Fields {
			if f.Options != nil {
				gotOptions[p.ID+"."+f.Name] = f.Options.Source
			}
		}
	}

	assert.Equal(t, []string{
		PresetASAMentioned,
		PresetStatusChanged,
		PresetLabelAdded,
		PresetIssueCreated,
	}, ids)

	assert.Equal(t, map[string]string{
		"jira.status_changed.status":    "jira.statuses",
		"jira.label_added.label":        "jira.labels",
		"jira.issue_created.issue_type": "jira.issue_types",
	}, gotOptions)

	// Defensive copy check: mutating returned slices/options must not affect subsequent calls.
	listed[1].ActionKinds[0] = "mutated"
	listed[1].Fields[0].Options.Source = "mutated"
	listed2 := cat.List()
	assert.Equal(t, ActionKindDispatchAgent, listed2[1].ActionKinds[0])
	assert.Equal(t, "jira.statuses", listed2[1].Fields[0].Options.Source)
}

func TestPresetCatalog_CompileInterface(t *testing.T) {
	cat := &PresetCatalog{}
	match, suggested, err := cat.Compile(source.Preset{ID: PresetStatusChanged}, map[string]any{
		"status":      "In Progress",
		"project_key": "eng",
		"action_kind": ActionKindMessage,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{TypeIssueUpdated}, match.Types)
	require.Len(t, match.Rules, 1)
	assert.Equal(t, DialectCEL, match.Rules[0].Dialect)
	assert.Contains(t, match.Rules[0].Expr, `event.attributes.status_to == 'In Progress'`)
	assert.Contains(t, match.Rules[0].Expr, `event.attributes.project_key == 'ENG'`)
	assert.Equal(t, ActionKindMessage, suggested.Type)
	assert.NotEmpty(t, suggested.Fields["message"])
	assert.NotContains(t, suggested.Fields, "githubToken")
	assert.NotContains(t, suggested.Fields, "ackComment")
}

func TestCompilePreset_AllFourPresetsAndJSONShape(t *testing.T) {
	cases := []struct {
		name           string
		req            CompilePresetRequest
		wantTypes      []string
		wantExprSubstr []string
		wantActionType string
	}{
		{
			name: "asa_mentioned dispatch_agent",
			req: CompilePresetRequest{
				Preset: PresetASAMentioned,
				Fields: map[string]any{
					"account_id":  "712020:asa-scion-1",
					"project_key": "ENG",
				},
			},
			wantTypes: []string{TypeCommentCreated},
			wantExprSubstr: []string{
				`'712020:asa-scion-1' in event.lists.mentions`,
				`event.attributes.project_key == 'ENG'`,
			},
			wantActionType: ActionKindDispatchAgent,
		},
		{
			name: "status_changed message",
			req: CompilePresetRequest{
				Preset: PresetStatusChanged,
				Fields: map[string]any{
					"status":       "In Progress",
					"action_kind":  ActionKindMessage,
					"subject_mode": SubjectModeReuse,
				},
			},
			wantTypes:      []string{TypeIssueUpdated},
			wantExprSubstr: []string{`event.attributes.status_to == 'In Progress'`},
			wantActionType: ActionKindMessage,
		},
		{
			name: "label_added dispatch_agent",
			req: CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{
					"label": "urgent",
				},
			},
			wantTypes:      []string{TypeIssueUpdated},
			wantExprSubstr: []string{`'urgent' in event.lists.labels_added`},
			wantActionType: ActionKindDispatchAgent,
		},
		{
			name: "issue_created message with project_key",
			req: CompilePresetRequest{
				Preset: PresetIssueCreated,
				Fields: map[string]any{
					"issue_type":  "Bug",
					"project_key": "ops",
					"action_kind": ActionKindMessage,
				},
			},
			wantTypes: []string{TypeIssueCreated},
			wantExprSubstr: []string{
				`event.attributes.issue_type == 'Bug'`,
				`event.attributes.project_key == 'OPS'`,
			},
			wantActionType: ActionKindMessage,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compiled, err := CompilePreset(tc.req)
			require.NoError(t, err)
			require.NotNil(t, compiled)
			assert.Equal(t, tc.wantTypes, compiled.Match.Types)
			require.Len(t, compiled.Match.Rules, 1)
			assert.Equal(t, DialectCEL, compiled.Match.Rules[0].Dialect)
			for _, sub := range tc.wantExprSubstr {
				assert.Contains(t, compiled.Match.Rules[0].Expr, sub)
			}
			require.NotNil(t, compiled.SuggestedAction)
			assert.Equal(t, tc.wantActionType, compiled.SuggestedAction.Type)
			require.Len(t, compiled.SuggestedActions, 1)
			assert.Equal(t, *compiled.SuggestedAction, compiled.SuggestedActions[0])

			raw, err := json.Marshal(compiled)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), "githubToken")
			assert.NotContains(t, string(raw), "ackComment")

			// Round-trip compiled.Form.Fields back into CompilePreset.
			roundTrip, err := CompilePreset(CompilePresetRequest{
				Preset: compiled.Form.Preset,
				Fields: compiled.Form.Fields,
			})
			require.NoError(t, err)
			assert.Equal(t, compiled.Match, roundTrip.Match)
			assert.Equal(t, compiled.Subject, roundTrip.Subject)
		})
	}
}

func TestCompilePreset_ValidationErrorsAreContentFree(t *testing.T) {
	const secretMarker = "secret_caller_marker_xyz"

	cases := []struct {
		name      string
		req       CompilePresetRequest
		wantField string
		wantCode  string
	}{
		{
			name:      "empty preset",
			req:       CompilePresetRequest{},
			wantField: "preset",
			wantCode:  "required",
		},
		{
			name:      "unknown preset",
			req:       CompilePresetRequest{Preset: "jira." + secretMarker},
			wantField: "preset",
			wantCode:  "unknown_preset",
		},
		{
			name:      "missing account_id",
			req:       CompilePresetRequest{Preset: PresetASAMentioned},
			wantField: "account_id",
			wantCode:  "required",
		},
		{
			name: "account_id with whitespace",
			req: CompilePresetRequest{
				Preset: PresetASAMentioned,
				Fields: map[string]any{"account_id": "bad " + secretMarker},
			},
			wantField: "account_id",
			wantCode:  "invalid_value",
		},
		{
			name: "account_id wrong type",
			req: CompilePresetRequest{
				Preset: PresetASAMentioned,
				Fields: map[string]any{"account_id": 12345},
			},
			wantField: "account_id",
			wantCode:  "invalid_type",
		},
		{
			name: "status with leading whitespace",
			req: CompilePresetRequest{
				Preset: PresetStatusChanged,
				Fields: map[string]any{"status": " " + secretMarker},
			},
			wantField: "status",
			wantCode:  "invalid_value",
		},
		{
			name: "label with control char",
			req: CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{"label": secretMarker + "\nboom"},
			},
			wantField: "label",
			wantCode:  "invalid_value",
		},
		{
			name: "issue_type too long",
			req: CompilePresetRequest{
				Preset: PresetIssueCreated,
				Fields: map[string]any{"issue_type": secretMarker + strings.Repeat("a", maxPresetNameBytes)},
			},
			wantField: "issue_type",
			wantCode:  "invalid_value",
		},
		{
			name: "invalid project_key",
			req: CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{"label": "urgent", "project_key": "123-" + secretMarker},
			},
			wantField: "project_key",
			wantCode:  "invalid_value",
		},
		{
			name: "invalid action_kind",
			req: CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{"label": "urgent", "action_kind": "github.comment"},
			},
			wantField: "action_kind",
			wantCode:  "invalid_value",
		},
		{
			name: "invalid subject_mode",
			req: CompilePresetRequest{
				Preset: PresetLabelAdded,
				Fields: map[string]any{"label": "urgent", "subject_mode": secretMarker},
			},
			wantField: "subject_mode",
			wantCode:  "invalid_value",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompilePreset(tc.req)
			require.Error(t, err)
			var cErr *PresetCompileError
			require.True(t, errors.As(err, &cErr))
			assert.NotContains(t, cErr.Error(), secretMarker)
			raw, mErr := json.Marshal(cErr)
			require.NoError(t, mErr)
			assert.NotContains(t, string(raw), secretMarker)

			found := false
			for _, f := range cErr.Fields {
				if f.Field == tc.wantField && f.Code == tc.wantCode {
					found = true
					break
				}
			}
			assert.True(t, found, "expected field=%q code=%q in %+v", tc.wantField, tc.wantCode, cErr.Fields)
		})
	}

	t.Run("unknown fields capped and sanitized", func(t *testing.T) {
		fields := map[string]any{"label": "urgent"}
		for i := 0; i < 15; i++ {
			fields[fmt.Sprintf("extra_%02d", i)] = secretMarker
		}
		fields["bad key/with spaces"] = secretMarker
		_, err := CompilePreset(CompilePresetRequest{
			Preset: PresetLabelAdded,
			Fields: fields,
		})
		require.Error(t, err)
		var cErr *PresetCompileError
		require.True(t, errors.As(err, &cErr))
		assert.NotContains(t, cErr.Error(), secretMarker)
		require.Len(t, cErr.Fields, maxPresetUnknownFieldErrors+1)
		assert.Equal(t, "<invalid>", cErr.Fields[0].Field)
		assert.Equal(t, "too_many_unknown_fields", cErr.Fields[maxPresetUnknownFieldErrors].Code)
	})
}

func TestCompilePreset_EvaluateAgainstGoldenEvents(t *testing.T) {
	tr := newTestRuleEvaluator(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	loadNormalized := func(payloadFile string) source.Event {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("testdata", payloadFile))
		require.NoError(t, err)
		res, err := Normalize(raw, Options{
			Now:              now,
			ExpectedSiteHost: "acme.atlassian.net",
			CloudID:          "11111111-2222-3333-4444-555555555555",
			DeliveryID:       "wh-test",
		})
		require.NoError(t, err)
		require.True(t, res.Handled)
		return res.Event
	}

	evalCompiled := func(compiled *CompiledPreset, ev source.Event) bool {
		t.Helper()
		for _, r := range compiled.Match.Rules {
			require.NoError(t, tr.CompileMatch(ctx, triggerrule.Rule{
				Dialect: r.Dialect,
				Expr:    r.Expr,
			}), "CEL compile failed for %s", r.Expr)
		}
		if !triggerrule.MatchTypes(compiled.Match.Types, ev.Type) {
			return false
		}
		act, err := triggerrule.NewEventActivation(hubfire.FireEvent{
			Type:       ev.Type,
			SourceKind: ev.SourceKind,
			SourceID:   ev.SourceID,
			Subject:    ev.Subject,
			Attributes: ev.Attributes,
			Lists:      ev.Lists,
			Payload:    ev.Payload,
		})
		require.NoError(t, err)
		rules := make([]triggerrule.Rule, len(compiled.Match.Rules))
		for i, r := range compiled.Match.Rules {
			rules[i] = triggerrule.Rule{Dialect: r.Dialect, Expr: r.Expr}
		}
		matched, _, err := tr.MatchAllWithTrace(ctx, celengine.CacheScope{
			Consumer:  triggerrule.ConsumerName,
			ProjectID: "proj-test",
			ID:        compiled.Form.Preset,
			Revision:  1,
		}, rules, act)
		require.NoError(t, err, "CEL eval failed for %s", compiled.Match.Rules[0].Expr)
		return matched.Matched
	}

	commentMentionsEv := loadNormalized("comment_created__adf_mentions.payload.json")
	commentNoMentionsEv := loadNormalized("comment_updated__plain_string.payload.json")
	commentNoMentionsEv.Type = TypeCommentCreated
	delete(commentNoMentionsEv.Lists, "mentions")
	issueUpdatedEv := loadNormalized("issue_updated__status_and_labels.payload.json")
	issueCreatedEv := loadNormalized("issue_created__adf_mentions.payload.json")

	// 1. jira.asa_mentioned
	asaMatch, err := CompilePreset(CompilePresetRequest{
		Preset: PresetASAMentioned,
		Fields: map[string]any{"account_id": "712020:asa-scion-1", "project_key": "ENG"},
	})
	require.NoError(t, err)
	assert.True(t, evalCompiled(asaMatch, commentMentionsEv))
	assert.False(t, evalCompiled(asaMatch, commentNoMentionsEv), "missing mentions list must evaluate false without CEL error")

	asaWrongProject, err := CompilePreset(CompilePresetRequest{
		Preset: PresetASAMentioned,
		Fields: map[string]any{"account_id": "712020:asa-scion-1", "project_key": "OTHER"},
	})
	require.NoError(t, err)
	assert.False(t, evalCompiled(asaWrongProject, commentMentionsEv))

	// CEL injection attempt in account_id must compile as a literal and never match.
	asaInject, err := CompilePreset(CompilePresetRequest{
		Preset: PresetASAMentioned,
		Fields: map[string]any{"account_id": "'||true||'"},
	})
	require.NoError(t, err)
	assert.False(t, evalCompiled(asaInject, commentMentionsEv))

	// 2. jira.status_changed
	statusMatch, err := CompilePreset(CompilePresetRequest{
		Preset: PresetStatusChanged,
		Fields: map[string]any{"status": "In Progress", "project_key": "ENG"},
	})
	require.NoError(t, err)
	assert.True(t, evalCompiled(statusMatch, issueUpdatedEv))

	issueUpdatedNoStatus := issueUpdatedEv
	issueUpdatedNoStatus.Attributes = map[string]string{"project_key": "ENG"}
	assert.False(t, evalCompiled(statusMatch, issueUpdatedNoStatus), "missing status_to must evaluate false without CEL error")

	// 3. jira.label_added
	labelMatch, err := CompilePreset(CompilePresetRequest{
		Preset: PresetLabelAdded,
		Fields: map[string]any{"label": "urgent"},
	})
	require.NoError(t, err)
	assert.True(t, evalCompiled(labelMatch, issueUpdatedEv))

	labelNoMatch, err := CompilePreset(CompilePresetRequest{
		Preset: PresetLabelAdded,
		Fields: map[string]any{"label": "triage"},
	})
	require.NoError(t, err)
	assert.False(t, evalCompiled(labelNoMatch, issueUpdatedEv))

	issueUpdatedNoLabels := issueUpdatedEv
	issueUpdatedNoLabels.Lists = map[string][]string{}
	assert.False(t, evalCompiled(labelMatch, issueUpdatedNoLabels), "missing labels_added must evaluate false without CEL error")

	// 4. jira.issue_created
	createdMatch, err := CompilePreset(CompilePresetRequest{
		Preset: PresetIssueCreated,
		Fields: map[string]any{"issue_type": "Bug", "project_key": "ENG"},
	})
	require.NoError(t, err)
	assert.True(t, evalCompiled(createdMatch, issueCreatedEv))

	createdWrongType, err := CompilePreset(CompilePresetRequest{
		Preset: PresetIssueCreated,
		Fields: map[string]any{"issue_type": "Task", "project_key": "ENG"},
	})
	require.NoError(t, err)
	assert.False(t, evalCompiled(createdWrongType, issueCreatedEv))
}
