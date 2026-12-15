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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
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
