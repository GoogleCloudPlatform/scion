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

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

func TestRegisterTriggerRules_RegistersTriggerChatSystemOneEnv(t *testing.T) {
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

	d, err := eng.DialectFor(triggerrule.ConsumerName, systemone.DialectName)
	require.NoError(t, err)
	soDial, ok := d.(*systemone.Dialect)
	require.True(t, ok)

	chatEnv, hasChatEnv := soDial.Environment(triggerrule.ChatEnvironmentName)
	require.True(t, hasChatEnv, "trigger_chat System One content environment must be registered")
	assert.Equal(t, trigger.SystemOneChatContentEnv(), chatEnv)

	owner, hasOwner := soDial.Environments().Owner(triggerrule.ChatEnvironmentName)
	require.True(t, hasOwner)
	assert.Equal(t, triggerrule.ConsumerName, owner, "trigger_chat must be owned exclusively by trigger consumer")

	// Compile against chat vs webhook source kind through the server's *triggerrule.Rules.
	chatRule := triggerrule.Rule{
		Dialect: systemone.DialectName,
		Expr:    `{"inputs":["event.message.body"],"spec":{"version":1,"questions":[{"id":"q","type":"binary","instructions":"Is this a question?"}],"output":{"question":"q"}}}`,
	}
	ctx := systemone.WithEvalCompile(context.Background())
	require.NoError(t, srv.TriggerRules().CompileMatch(ctx, chatRule, triggerrule.WithCompileSourceKind(store.TriggerSourceKindChat)))

	webhookErr := srv.TriggerRules().CompileMatch(ctx, chatRule, triggerrule.WithCompileSourceKind(store.TriggerSourceKindWebhook))
	require.Error(t, webhookErr)
	var soCE *spec.CompileError
	require.ErrorAs(t, webhookErr, &soCE)
	assert.Equal(t, spec.CategoryInput, soCE.Category)
}

func TestTriggerRuleSourceKindChatMatchesStore(t *testing.T) {
	assert.Equal(t, store.TriggerSourceKindChat, triggerrule.SourceKindChat,
		"leaf constant triggerrule.SourceKindChat must stay identical to store.TriggerSourceKindChat")
}
