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

package trigger_test

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func TestSystemOneAgentContentEnv_V1ExactTable(t *testing.T) {
	gotEnv := trigger.SystemOneAgentContentEnv()
	require.NoError(t, gotEnv.Validate())

	wantEnv := spec.ContentEnvironment{
		Name:    triggerrule.AgentEnvironmentName,
		Version: 1,
		Fields: []spec.FieldDecl{
			{Name: "event.type", Kind: spec.FieldKindText, MaxBytes: 128, Trust: spec.TrustUntrusted},
			{Name: "event.source_kind", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.subject", Kind: spec.FieldKindText, MaxBytes: 256, Trust: spec.TrustUntrusted},
			{Name: "event.attributes", Kind: spec.FieldKindJSON, MaxBytes: 8192, Trust: spec.TrustUntrusted},
			{Name: "event.payload", Kind: spec.FieldKindJSON, MaxBytes: 24576, Trust: spec.TrustUntrusted},
			{Name: "event.agent.id", Kind: spec.FieldKindText, MaxBytes: 128, Trust: spec.TrustTrusted},
			{Name: "event.agent.slug", Kind: spec.FieldKindText, MaxBytes: 128, Trust: spec.TrustTrusted},
			{Name: "event.agent.template", Kind: spec.FieldKindText, MaxBytes: 128, Trust: spec.TrustTrusted},
			{Name: "event.agent.parent_id", Kind: spec.FieldKindText, MaxBytes: 128, Trust: spec.TrustTrusted},
			{Name: "event.agent.stage", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.agent.transition", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.agent.activity", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.agent.previous_activity", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.agent.stop_kind", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.agent.error_code", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.agent.delete_mode", Kind: spec.FieldKindText, MaxBytes: 32, Trust: spec.TrustTrusted},
			{Name: "event.cause.depth", Kind: spec.FieldKindText, MaxBytes: 8, Trust: spec.TrustTrusted},
			{Name: "event.cause.fire_id", Kind: spec.FieldKindText, MaxBytes: 128, Trust: spec.TrustTrusted},
			{Name: "event.cause.trigger_id", Kind: spec.FieldKindText, MaxBytes: 128, Trust: spec.TrustTrusted},
		},
		MaxTotalBytes: 32 * 1024,
	}
	assert.Equal(t, wantEnv, gotEnv)

	// SystemOneContentEnvFor selects trigger_agent for agent_lifecycle only.
	assert.Equal(t, gotEnv, trigger.SystemOneContentEnvFor(store.TriggerSourceKindAgentLifecycle))
	assert.Equal(t, trigger.SystemOneContentEnv(), trigger.SystemOneContentEnvFor(store.TriggerSourceKindWebhook))
	assert.Equal(t, trigger.SystemOneChatContentEnv(), trigger.SystemOneContentEnvFor(store.TriggerSourceKindChat))

	// ValidateInputs accepts agent fields on trigger_agent and refuses them on webhook/chat.
	err := spec.ValidateInputs([]string{"event.agent.stage", "event.cause.depth"}, gotEnv)
	require.NoError(t, err)
	for _, otherEnv := range []spec.ContentEnvironment{trigger.SystemOneContentEnv(), trigger.SystemOneChatContentEnv()} {
		vErr := spec.ValidateInputs([]string{"event.agent.stage"}, otherEnv)
		require.Error(t, vErr)
		var ce *spec.CompileError
		require.ErrorAs(t, vErr, &ce)
		assert.Equal(t, spec.CategoryInput, ce.Category)
	}
}

func TestBuildSystemOneInput_AgentLifecycleHydrationAndCaps(t *testing.T) {
	fieldMap := func(fields []provider.InputField) map[string]provider.InputField {
		out := make(map[string]provider.InputField, len(fields))
		for _, f := range fields {
			out[f.Name] = f
		}
		return out
	}

	t.Run("all_keys_mapped_and_trusted", func(t *testing.T) {
		ev := hubfire.FireEvent{
			ID:         "ev-s1-all",
			ProjectID:  "proj-1",
			SourceKind: store.TriggerSourceKindAgentLifecycle,
			Type:       "agent.stopped",
			Subject:    "agent:ag-1",
			Attributes: map[string]string{
				"agent_id":          "ag-1",
				"agent_slug":        "worker-1",
				"template":          "dev-go",
				"parent_agent_id":   "ag-parent",
				"stage":             "stopped",
				"transition":        "stopped",
				"activity":          "idle",
				"previous_activity": "thinking",
				"stop_kind":         "stopped",
				"error_code":        "E_NONE",
				"delete_mode":       "soft",
				"cause_depth":       "2",
				"cause_fire_id":     "fire-9",
				"cause_trigger_id":  "trig-4",
			},
			// Even if payload were somehow non-empty, typed fields must never read payload.
			Payload: []byte(`{"agent":{"slug":"attacker-controlled"}}`),
		}
		got := fieldMap(trigger.BuildSystemOneInput(ev).Fields)
		wantValues := map[string]string{
			"event.agent.id":                "ag-1",
			"event.agent.slug":              "worker-1",
			"event.agent.template":          "dev-go",
			"event.agent.parent_id":         "ag-parent",
			"event.agent.stage":             "stopped",
			"event.agent.transition":        "stopped",
			"event.agent.activity":          "idle",
			"event.agent.previous_activity": "thinking",
			"event.agent.stop_kind":         "stopped",
			"event.agent.error_code":        "E_NONE",
			"event.agent.delete_mode":       "soft",
			"event.cause.depth":             "2",
			"event.cause.fire_id":           "fire-9",
			"event.cause.trigger_id":        "trig-4",
		}
		for name, wantVal := range wantValues {
			f, ok := got[name]
			require.Truef(t, ok, "missing field %q", name)
			assert.Equal(t, wantVal, f.Value, "field %q", name)
			assert.Equal(t, spec.FieldKindText, f.Kind, "field %q", name)
			assert.Equal(t, spec.TrustTrusted, f.Trust, "field %q", name)
		}
	})

	t.Run("absent_keys_and_garbage_cause_depth_and_old_row", func(t *testing.T) {
		ev := hubfire.FireEvent{
			ID:         "ev-s1-absent",
			ProjectID:  "proj-1",
			SourceKind: store.TriggerSourceKindAgentLifecycle,
			Type:       "agent.stalled",
			Subject:    "agent:ag-2",
			Attributes: map[string]string{
				"agent_id":    "ag-2",
				"stage":       "stalled",
				"cause_depth": "garbage",
			},
			FactsJSON: nil,
		}
		got := fieldMap(trigger.BuildSystemOneInput(ev).Fields)
		assert.Equal(t, "ag-2", got["event.agent.id"].Value)
		assert.Equal(t, "stalled", got["event.agent.stage"].Value)
		assert.Equal(t, "0", got["event.cause.depth"].Value)
		_, hasSlug := got["event.agent.slug"]
		assert.False(t, hasSlug)
		_, hasFire := got["event.cause.fire_id"]
		assert.False(t, hasFire)
	})

	t.Run("over_cap_fields_omitted_with_warning", func(t *testing.T) {
		origLogger := slog.Default()
		origWriter := log.Writer()
		origFlags := log.Flags()
		var buf bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		t.Cleanup(func() {
			slog.SetDefault(origLogger)
			log.SetOutput(origWriter)
			log.SetFlags(origFlags)
		})

		ev := hubfire.FireEvent{
			ID:         "ev-s1-cap",
			ProjectID:  "proj-1",
			SourceKind: store.TriggerSourceKindAgentLifecycle,
			Type:       "agent.errored",
			Subject:    "agent:ag-3",
			Attributes: map[string]string{
				"agent_id":   "ag-3",
				"agent_slug": strings.Repeat("a", 129), // > 128 B
				"stage":      strings.Repeat("s", 33),  // > 32 B
				"error_code": "E_OK",                   // <= 32 B
			},
		}
		got := fieldMap(trigger.BuildSystemOneInput(ev).Fields)
		assert.Equal(t, "ag-3", got["event.agent.id"].Value)
		assert.Equal(t, "E_OK", got["event.agent.error_code"].Value)
		_, hasSlug := got["event.agent.slug"]
		assert.False(t, hasSlug, "over-cap event.agent.slug must be omitted")
		_, hasStage := got["event.agent.stage"]
		assert.False(t, hasStage, "over-cap event.agent.stage must be omitted")
		assert.Contains(t, buf.String(), "exceeds max_bytes")
	})

	t.Run("non_lifecycle_source_omits_agent_fields", func(t *testing.T) {
		ev := hubfire.FireEvent{
			ID:         "ev-s1-webhook",
			ProjectID:  "proj-1",
			SourceKind: store.TriggerSourceKindWebhook,
			Type:       "custom.event",
			Attributes: map[string]string{"agent_id": "ag-1", "stage": "stopped"},
		}
		got := fieldMap(trigger.BuildSystemOneInput(ev).Fields)
		_, hasAgentID := got["event.agent.id"]
		assert.False(t, hasAgentID)
		_, hasDepth := got["event.cause.depth"]
		assert.False(t, hasDepth)
	})

	t.Run("huge_cause_depth_clamped_to_8_bytes_not_omitted", func(t *testing.T) {
		ev := hubfire.FireEvent{
			ID:         "ev-s1-huge-depth",
			ProjectID:  "proj-1",
			SourceKind: store.TriggerSourceKindAgentLifecycle,
			Type:       "agent.stopped",
			Attributes: map[string]string{
				"agent_id":    "ag-4",
				"cause_depth": "100000000", // 9 bytes raw; must clamp to "99999999" (8 bytes)
			},
		}
		got := fieldMap(trigger.BuildSystemOneInput(ev).Fields)
		f, ok := got["event.cause.depth"]
		require.True(t, ok, "clamped event.cause.depth must not be omitted")
		assert.Equal(t, "99999999", f.Value)
		assert.LessOrEqual(t, len(f.Value), trigger.SystemOneMaxCauseDepthBytes)
	})
}
