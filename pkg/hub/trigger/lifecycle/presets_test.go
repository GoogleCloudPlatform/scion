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

package lifecycle

import (
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

func TestLifecyclePresets_Catalog(t *testing.T) {
	cat := &PresetCatalog{}
	list := cat.List()
	if len(list) != 3 {
		t.Fatalf("got %d presets, want 3", len(list))
	}
	wantIDs := []string{PresetAgentStalled, PresetAgentErrored, PresetAgentStopped}
	for i, wantID := range wantIDs {
		p := list[i]
		if p.ID != wantID {
			t.Errorf("preset[%d].ID = %q, want %q", i, p.ID, wantID)
		}
		if p.Source != SourceKind {
			t.Errorf("preset[%d].Source = %q, want %q", i, p.Source, SourceKind)
		}
		if p.Version != PresetVersion {
			t.Errorf("preset[%d].Version = %d, want %d", i, p.Version, PresetVersion)
		}
		if len(p.Fields) != 2 || p.Fields[0].Name != "agent_slug" || p.Fields[1].Name != "label" {
			t.Errorf("preset[%d].Fields = %+v, want [agent_slug, label]", i, p.Fields)
		}
		if p.Fields[0].Required || p.Fields[1].Required {
			t.Errorf("preset[%d] fields must both be optional", i)
		}
		if len(p.ActionKinds) != 2 || p.ActionKinds[0] != ActionKindMessage || p.ActionKinds[1] != ActionKindDispatchAgent {
			t.Errorf("preset[%d].ActionKinds = %v, want [message dispatch_agent]", i, p.ActionKinds)
		}
	}

	// Verify source.Presets.Compile adapter works end-to-end.
	match, suggested, err := cat.Compile(source.Preset{ID: PresetAgentStalled}, map[string]any{
		"agent_slug": "worker-1",
		"label":      "team=triggers",
	})
	if err != nil {
		t.Fatalf("Catalog.Compile: %v", err)
	}
	if len(match.Types) != 1 || match.Types[0] != "agent.stalled" {
		t.Errorf("match.Types = %v, want [agent.stalled]", match.Types)
	}
	if len(match.Rules) != 1 || match.Rules[0].Dialect != DialectCEL {
		t.Fatalf("match.Rules = %+v, want 1 cel rule", match.Rules)
	}
	if suggested.Type != ActionKindMessage || suggested.Fields["wake"] != true {
		t.Errorf("suggested = %+v, want message with wake=true", suggested)
	}
}

func TestLifecyclePresets_Compile(t *testing.T) {
	cases := []struct {
		name      string
		preset    string
		fields    map[string]any
		wantType  string
		wantExpr  string
		wantForm  map[string]any
	}{
		{
			name:     "stalled no filters",
			preset:   PresetAgentStalled,
			fields:   nil,
			wantType: "agent.stalled",
			wantExpr: `event.attributes["stage"] == "stalled"`,
			wantForm: map[string]any{},
		},
		{
			name:     "errored with agent_slug only",
			preset:   PresetAgentErrored,
			fields:   map[string]any{"agent_slug": "  lead-dev-1  "},
			wantType: "agent.errored",
			wantExpr: `event.attributes["stage"] == "errored" && has(event.attributes.agent_slug) && event.attributes["agent_slug"] == "lead-dev-1"`,
			wantForm: map[string]any{"agent_slug": "lead-dev-1"},
		},
		{
			name:     "stopped with label only",
			preset:   PresetAgentStopped,
			fields:   map[string]any{"label": "team=triggers"},
			wantType: "agent.stopped",
			wantExpr: `event.attributes["stage"] == "stopped" && has(event.lists.labels) && "team=triggers" in event.lists.labels`,
			wantForm: map[string]any{"label": "team=triggers"},
		},
		{
			name:   "stalled with both filters and CEL escaping on label",
			preset: PresetAgentStalled,
			fields: map[string]any{
				"agent_slug": "worker-2",
				"label":      `note=a"b\c`,
			},
			wantType: "agent.stalled",
			wantExpr: `event.attributes["stage"] == "stalled" && has(event.attributes.agent_slug) && event.attributes["agent_slug"] == "worker-2" && has(event.lists.labels) && "note=a\"b\\c" in event.lists.labels`,
			wantForm: map[string]any{"agent_slug": "worker-2", "label": `note=a"b\c`},
		},
		{
			name:     "empty string filters omitted cleanly",
			preset:   PresetAgentStopped,
			fields:   map[string]any{"agent_slug": "   ", "label": ""},
			wantType: "agent.stopped",
			wantExpr: `event.attributes["stage"] == "stopped"`,
			wantForm: map[string]any{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CompilePreset(CompilePresetRequest{
				Preset: tc.preset,
				Fields: tc.fields,
			})
			if err != nil {
				t.Fatalf("CompilePreset: %v", err)
			}
			if len(got.Match.Types) != 1 || got.Match.Types[0] != tc.wantType {
				t.Errorf("Match.Types = %v, want [%s]", got.Match.Types, tc.wantType)
			}
			if len(got.Match.Rules) != 1 || got.Match.Rules[0].Expr != tc.wantExpr {
				t.Errorf("Match.Rules = %+v, want expr %q", got.Match.Rules, tc.wantExpr)
			}
			if got.Subject.Mode != SubjectModeReuse || got.Subject.Expr != "event.subject" {
				t.Errorf("Subject = %+v, want reuse/event.subject", got.Subject)
			}
			if got.Form.Preset != tc.preset || got.Form.Version != PresetVersion {
				t.Errorf("Form meta = %+v", got.Form)
			}
			if len(got.Form.Fields) != len(tc.wantForm) {
				t.Errorf("Form.Fields = %+v, want %+v", got.Form.Fields, tc.wantForm)
			}
			for k, wv := range tc.wantForm {
				if got.Form.Fields[k] != wv {
					t.Errorf("Form.Fields[%q] = %v, want %v", k, got.Form.Fields[k], wv)
				}
			}
			if got.SuggestedAction == nil || got.SuggestedAction.Type != ActionKindMessage || !got.SuggestedAction.Wake {
				t.Errorf("SuggestedAction = %+v, want message with wake=true", got.SuggestedAction)
			}
		})
	}
}

func TestLifecyclePresets_CompileErrors(t *testing.T) {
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
			req:       CompilePresetRequest{Preset: "agent_lifecycle.nonexistent"},
			wantField: "preset",
			wantCode:  "unknown_preset",
		},
		{
			name:      "unknown field",
			req:       CompilePresetRequest{Preset: PresetAgentStalled, Fields: map[string]any{"bogus": "x"}},
			wantField: "bogus",
			wantCode:  "unknown_field",
		},
		{
			name:      "agent_slug non-string",
			req:       CompilePresetRequest{Preset: PresetAgentStalled, Fields: map[string]any{"agent_slug": 42}},
			wantField: "agent_slug",
			wantCode:  "invalid_type",
		},
		{
			name:      "agent_slug uppercase rejected",
			req:       CompilePresetRequest{Preset: PresetAgentStalled, Fields: map[string]any{"agent_slug": "Worker-1"}},
			wantField: "agent_slug",
			wantCode:  "invalid_format",
		},
		{
			name:      "agent_slug underscore rejected",
			req:       CompilePresetRequest{Preset: PresetAgentStalled, Fields: map[string]any{"agent_slug": "worker_1"}},
			wantField: "agent_slug",
			wantCode:  "invalid_format",
		},
		{
			name:      "agent_slug double dash rejected",
			req:       CompilePresetRequest{Preset: PresetAgentStalled, Fields: map[string]any{"agent_slug": "worker--1"}},
			wantField: "agent_slug",
			wantCode:  "invalid_format",
		},
		{
			name:      "agent_slug over 63 bytes rejected",
			req:       CompilePresetRequest{Preset: PresetAgentStalled, Fields: map[string]any{"agent_slug": strings.Repeat("a", 64)}},
			wantField: "agent_slug",
			wantCode:  "invalid_format",
		},
		{
			name:      "label non-string",
			req:       CompilePresetRequest{Preset: PresetAgentErrored, Fields: map[string]any{"label": true}},
			wantField: "label",
			wantCode:  "invalid_type",
		},
		{
			name:      "label missing equals",
			req:       CompilePresetRequest{Preset: PresetAgentErrored, Fields: map[string]any{"label": "teamtriggers"}},
			wantField: "label",
			wantCode:  "invalid_format",
		},
		{
			name:      "label empty key",
			req:       CompilePresetRequest{Preset: PresetAgentErrored, Fields: map[string]any{"label": "=val"}},
			wantField: "label",
			wantCode:  "invalid_format",
		},
		{
			name:      "label control char",
			req:       CompilePresetRequest{Preset: PresetAgentErrored, Fields: map[string]any{"label": "team=a\nb"}},
			wantField: "label",
			wantCode:  "invalid_format",
		},
		{
			name:      "label too long",
			req:       CompilePresetRequest{Preset: PresetAgentErrored, Fields: map[string]any{"label": "k=" + strings.Repeat("v", 130)}},
			wantField: "label",
			wantCode:  "too_long",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompilePreset(tc.req)
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			var cErr *PresetCompileError
			if !errors.As(err, &cErr) {
				t.Fatalf("expected *PresetCompileError, got %T: %v", err, err)
			}
			found := false
			for _, f := range cErr.Fields {
				if f.Field == tc.wantField && f.Code == tc.wantCode {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("fields = %+v, want field=%q code=%q", cErr.Fields, tc.wantField, tc.wantCode)
			}
		})
	}

	t.Run("unknown fields capped at 10", func(t *testing.T) {
		fields := map[string]any{}
		for i := range 13 {
			fields[strings.Repeat("k", i+1)] = "v"
		}
		_, err := CompilePreset(CompilePresetRequest{Preset: PresetAgentStopped, Fields: fields})
		var cErr *PresetCompileError
		if !errors.As(err, &cErr) {
			t.Fatalf("expected *PresetCompileError, got %v", err)
		}
		if len(cErr.Fields) != 11 || cErr.Fields[10].Code != "too_many_unknown_fields" {
			t.Errorf("got %d field errors (%+v), want 11 with too_many_unknown_fields", len(cErr.Fields), cErr.Fields)
		}
	})
}
