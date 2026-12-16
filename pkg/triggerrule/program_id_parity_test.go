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

package triggerrule

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
)

// TestMatchChainElementSource_ProgramIDParity verifies that pre-compile
// Source.ProgramID() matches post-compile Compiled.ProgramID() for both
// trigger v3 (webhook) and trigger_agent v1 (agent_lifecycle) rules.
func TestMatchChainElementSource_ProgramIDParity(t *testing.T) {
	r, err := NewDefault()
	require.NoError(t, err)

	ctx := context.Background()
	scope := celengine.CacheScope{
		Consumer:  ConsumerName,
		ProjectID: "proj-1",
		ID:        "trig-1",
		Revision:  1,
	}

	cases := []struct {
		name       string
		sourceKind string
		expr       string
		wantEnv    string
		wantVer    int
	}{
		{
			name:       "trigger_v3_webhook",
			sourceKind: "webhook",
			expr:       `event.type == "webhook.event"`,
			wantEnv:    EnvironmentName,
			wantVer:    3,
		},
		{
			name:       "trigger_agent_v1_lifecycle",
			sourceKind: SourceKindAgentLifecycle,
			expr:       `event.agent.stage == "stopped" && event.cause.depth < 2`,
			wantEnv:    AgentEnvironmentName,
			wantVer:    1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := matchChainElementSource(ruleengine.DialectCEL, tc.sourceKind, scope, tc.expr, nil, nil)
			require.NotNil(t, src)
			assert.Equal(t, tc.wantEnv, src.EnvRef.Name)
			assert.Equal(t, tc.wantVer, src.EnvVersion)

			preCompileID := ruleengine.ComputeSourceProgramID(ruleengine.DialectCEL, *src)
			compiled, err := r.engine.CachedCompile(ctx, ruleengine.DialectCEL, src.Scope, src.Expr, src.Kind, src.EnvRef)
			require.NoError(t, err)
			postCompileID := compiled.ProgramID()

			assert.Equal(t, postCompileID, preCompileID,
				"pre-compile Source.ProgramID() must equal post-compile Compiled.ProgramID() for %s", tc.wantEnv)
		})
	}
}

// TestMatchAllWithTrace_CompileCacheHitParity verifies compile-cache hit
// behavior along the real (*Rules).MatchAllWithTrace path for both a
// default-env source kind (trigger) and an agent-event source kind
// (trigger_agent). Each case uses a fresh Rules instance so the cache starts
// empty and evaluates the same rule twice in the same scope, asserting exactly
// one compile miss on the first call and zero on the second via
// WithCompileMissObserver.
func TestMatchAllWithTrace_CompileCacheHitParity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 4, 0, 0, 0, time.UTC)
	scope := celengine.CacheScope{
		Consumer:  ConsumerName,
		ProjectID: "proj-1",
		ID:        "trig-1",
		Revision:  1,
	}

	cases := []struct {
		name  string
		event hubfire.FireEvent
		rules []Rule
	}{
		{
			name: "default_env_webhook",
			event: hubfire.FireEvent{
				ID:         "ev-wh-1",
				ProjectID:  "proj-1",
				SourceKind: "webhook",
				SourceID:   "ep-1",
				Type:       "webhook.event",
				OccurredAt: now,
				ReceivedAt: now,
			},
			rules: []Rule{
				{Dialect: ruleengine.DialectCEL, Expr: `event.type == "webhook.event"`},
			},
		},
		{
			name: "agent_env_lifecycle",
			event: hubfire.FireEvent{
				ID:         "ev-ag-1",
				ProjectID:  "proj-1",
				SourceKind: SourceKindAgentLifecycle,
				SourceID:   "proj-1",
				Type:       "agent.stopped",
				Subject:    "agent:ag-1",
				OccurredAt: now,
				ReceivedAt: now,
				Attributes: map[string]string{
					"agent_id":    "ag-1",
					"stage":       "stopped",
					"cause_depth": "1",
				},
			},
			rules: []Rule{
				{Dialect: ruleengine.DialectCEL, Expr: `event.agent.stage == "stopped" && event.cause.depth < 2`},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewDefault()
			require.NoError(t, err)

			act, err := NewEventActivation(tc.event)
			require.NoError(t, err)

			var firstMisses []string
			res1, _, err := r.MatchAllWithTrace(ctx, scope, tc.rules, act, WithCompileMissObserver(func(dialect string) {
				firstMisses = append(firstMisses, dialect)
			}))
			require.NoError(t, err)
			assert.True(t, res1.Matched)
			assert.Equal(t, []string{ruleengine.DialectCEL}, firstMisses,
				"first MatchAllWithTrace call must compile each rule once with dialect %q", ruleengine.DialectCEL)

			var secondMisses []string
			res2, _, err := r.MatchAllWithTrace(ctx, scope, tc.rules, act, WithCompileMissObserver(func(dialect string) {
				secondMisses = append(secondMisses, dialect)
			}))
			require.NoError(t, err)
			assert.True(t, res2.Matched)
			assert.Empty(t, secondMisses,
				"second MatchAllWithTrace call must hit the compile cache (total misses=%d, want %d)",
				len(firstMisses)+len(secondMisses), len(tc.rules))
		})
	}
}
