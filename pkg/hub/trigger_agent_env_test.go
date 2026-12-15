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

package hub

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// TestRegisterTriggerRules_RegistersTriggerAgentEnvs verifies G5 (ptone/scion#11882):
// registerTriggerRules registers both the trigger_agent CEL environment v1 and
// the trigger_agent System One content environment v1 owned exclusively by
// consumer "trigger".
func TestRegisterTriggerRules_RegistersTriggerAgentEnvs(t *testing.T) {
	eng, cel, err := newRuleEngine()
	require.NoError(t, err)
	srv := &Server{
		config: ServerConfig{
			StartupServerSettings: &config.V1ServerConfig{
				Hub: &config.V1ServerHubConfig{
					SystemOne: &config.V1ServerHubSystemOneConfig{
						MaxEvalTime: "6s",
					},
				},
			},
		},
		rules:      eng,
		celDialect: cel,
	}
	srv.initSystemOneRuntime()
	require.NoError(t, registerRuleConsumers(srv))

	cur := srv.experimentRegistry()
	active := make([]experiments.Experiment, 0, len(cur.All()))
	for _, e := range cur.All() {
		if e.Name == experiments.SystemOne {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)
	srv.setExperimentRegistry(reg)

	// 1. CEL environment "trigger_agent" is registered on s.celDialect.
	agentCEL, hasAgentCEL := cel.CELEngine(triggerrule.AgentEnvironmentName)
	require.True(t, hasAgentCEL, "trigger_agent CEL environment must be registered")
	require.NotNil(t, agentCEL)

	// 2. System One content environment "trigger_agent" is registered and owned by "trigger".
	d, err := eng.DialectFor(triggerrule.ConsumerName, systemone.DialectName)
	require.NoError(t, err)
	soDial, ok := d.(*systemone.Dialect)
	require.True(t, ok)

	agentS1Env, hasAgentS1Env := soDial.Environment(triggerrule.AgentEnvironmentName)
	require.True(t, hasAgentS1Env, "trigger_agent System One content environment must be registered")
	assert.Equal(t, trigger.SystemOneAgentContentEnv(), agentS1Env)

	owner, hasOwner := soDial.Environments().Owner(triggerrule.AgentEnvironmentName)
	require.True(t, hasOwner)
	assert.Equal(t, triggerrule.ConsumerName, owner, "trigger_agent must be owned exclusively by trigger consumer")

	// 3. Compile CEL rule against agent_lifecycle vs webhook through srv.TriggerRules().
	ctx := systemone.WithEvalCompile(context.Background())
	celRule := triggerrule.Rule{
		Dialect: ruleengine.DialectCEL,
		Expr:    `event.agent.stage == "stopped" && event.cause.depth < 2`,
	}
	require.NoError(t, srv.TriggerRules().CompileMatch(ctx, celRule, triggerrule.WithCompileSourceKind(store.TriggerSourceKindAgentLifecycle)))
	celWebhookErr := srv.TriggerRules().CompileMatch(ctx, celRule, triggerrule.WithCompileSourceKind(store.TriggerSourceKindWebhook))
	require.Error(t, celWebhookErr)
	var celCE *celengine.CompileError
	require.ErrorAs(t, celWebhookErr, &celCE)
	assert.Equal(t, "event.agent is only available on agent_lifecycle triggers (trigger_agent)", celCE.Message)

	// 4. Compile System One rule against agent_lifecycle vs webhook.
	s1Rule := triggerrule.Rule{
		Dialect: systemone.DialectName,
		Expr:    `{"inputs":["event.agent.stage","event.cause.depth"],"spec":{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Is this a fresh stop?"}],"output":{"question":"q"}}}`,
	}
	require.NoError(t, srv.TriggerRules().CompileMatch(ctx, s1Rule, triggerrule.WithCompileSourceKind(store.TriggerSourceKindAgentLifecycle)))
	s1WebhookErr := srv.TriggerRules().CompileMatch(ctx, s1Rule, triggerrule.WithCompileSourceKind(store.TriggerSourceKindWebhook))
	require.Error(t, s1WebhookErr)
	var soCE *spec.CompileError
	require.ErrorAs(t, s1WebhookErr, &soCE)
	assert.Equal(t, spec.CategoryInput, soCE.Category)
}

func TestTriggerRuleSourceKindAgentLifecycleMatchesStore(t *testing.T) {
	assert.Equal(t, store.TriggerSourceKindAgentLifecycle, triggerrule.SourceKindAgentLifecycle,
		"leaf constant triggerrule.SourceKindAgentLifecycle must stay identical to store.TriggerSourceKindAgentLifecycle")
}
