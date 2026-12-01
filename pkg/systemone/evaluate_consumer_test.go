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

package systemone_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider/jevwire"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

func TestEvaluateConsumer_GrantsAndDenyByDefault(t *testing.T) {
	eng := ruleengine.NewEngine()
	d := systemone.NewDialect(systemone.DialectConfig{})
	require.NoError(t, eng.Register(d))

	// Deny-by-default before granting.
	assert.False(t, eng.Supports(systemone.EvaluateConsumerName, systemone.DialectName))
	assert.False(t, eng.Supports(systemone.EvaluateConsumerName, ruleengine.DialectCEL))
	assert.False(t, eng.Supports("unregistered_consumer", systemone.DialectName))

	// Grant ONLY GrantIO(system_one) to system_one_evaluate (no CEL).
	require.NoError(t, eng.AllowConsumerDialects(
		systemone.EvaluateConsumerName,
		ruleengine.GrantIO(systemone.DialectName),
	))
	require.NoError(t, systemone.RegisterConsumerEnvironment(
		eng,
		systemone.EvaluateConsumerName,
		systemone.EvaluateContentEnv(),
	))

	assert.True(t, eng.Supports(systemone.EvaluateConsumerName, systemone.DialectName))
	assert.False(t, eng.Supports(systemone.EvaluateConsumerName, ruleengine.DialectCEL))
	assert.False(t, eng.Supports("unregistered_consumer", systemone.DialectName))

	// Register trigger and message_policy with their own envs and confirm
	// neither can compile against the evaluate environment.
	for _, otherConsumer := range []string{"trigger", "message_policy"} {
		require.NoError(t, eng.AllowConsumerDialects(
			otherConsumer,
			ruleengine.GrantIO(systemone.DialectName),
		))
	}

	rawSpec := []byte(`{
		"dialect": "system_one",
		"inputs": ["input.text"],
		"spec": {
			"version": 1,
			"questions": [{"id": "q1", "type": "binary", "instructions": "Check"}],
			"output": {"question": "q1"}
		}
	}`)
	for _, otherConsumer := range []string{"trigger", "message_policy"} {
		_, err := eng.Compile(
			context.Background(),
			systemone.DialectName,
			string(rawSpec),
			ruleengine.Kind(spec.KindJudgmentBool),
			ruleengine.EnvironmentRef{
				Consumer: otherConsumer,
				Name:     spec.EvaluateEnvironmentName,
			},
		)
		require.Error(t, err, "consumer %q must not compile against evaluate environment", otherConsumer)
	}
}

// TestEvaluateConsumer_InlineOptionsChoiceQuestion verifies S1a item 6 (draft 3
// §4.2): a choice question with inline spec.Question.Options compiles and
// evaluates under consumer system_one_evaluate + evaluate@v1 through a counting
// fake provider and returns the expected choice answer.
func TestEvaluateConsumer_InlineOptionsChoiceQuestion(t *testing.T) {
	var providerCalls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "jev-1.14.0",
			"answers": {
				"route": {
					"type": "choice",
					"choice": "escalate",
					"confidence": 0.85,
					"probabilities": {
						"approve": 0.05,
						"escalate": 0.90,
						"reject": 0.05
					}
				}
			},
			"usage": {"input_tokens": 18, "output_tokens": 4}
		}`))
	}))
	defer srv.Close()

	var secretReads atomic.Int32
	inst := runtime.Instance{
		ID:       "inst-eval-choice",
		Name:     "eval-choice-inst",
		Revision: 1,
		Adapter:  jevwire.AdapterNameTypeSafe,
		Model:    "jev-1.14.0",
		Endpoint: srv.URL,
		Enabled:  true,
		Auth: runtime.InstanceAuth{
			Kind:       provider.InstanceAuthAPIKey,
			SecretName: "systemone.instance.inst-eval-choice",
		},
	}

	rt := runtime.New(
		runtime.Config{
			Instances: runtime.StaticInstances(inst),
			Credentials: func(ctx context.Context, _ runtime.Instance) (string, error) {
				secretReads.Add(1)
				return "synthetic-hub-secret", nil
			},
		},
		runtime.WithEgressOptionsForTesting(
			egress.WithLoopbackServerForTesting(srv.URL, srv.Client()),
		),
	)
	t.Cleanup(rt.CloseIdleConnections)

	eng := ruleengine.NewEngine()
	d := systemone.NewDialect(systemone.DialectConfig{
		RuntimeFunc: func() *runtime.Runtime { return rt },
		Enabled:     func() bool { return true },
	})
	require.NoError(t, eng.Register(d))
	require.NoError(t, eng.AllowConsumerDialects(
		systemone.EvaluateConsumerName,
		ruleengine.GrantIO(systemone.DialectName),
	))
	require.NoError(t, systemone.RegisterConsumerEnvironment(
		eng,
		systemone.EvaluateConsumerName,
		systemone.EvaluateContentEnv(),
	))

	rawRule := []byte(`{
		"dialect": "system_one",
		"inputs": ["input.text", "input.json"],
		"spec": {
			"version": 1,
			"binding": {"instance": "eval-choice-inst"},
			"questions": [
				{
					"id": "route",
					"type": "choice",
					"instructions": "Choose the routing disposition for this request.",
					"options": [
						{"id": "approve", "description": "Safe to proceed"},
						{"id": "escalate", "description": "Needs human review"},
						{"id": "reject", "description": "Must be blocked"}
					]
				}
			],
			"output": {"question": "route"}
		}
	}`)

	ctx := systemone.WithHubScopedCredentialsOnly(systemone.WithProjectID(context.Background(), "proj-eval-1"))
	compiled, err := eng.Compile(
		ctx,
		systemone.DialectName,
		string(rawRule),
		ruleengine.Kind(spec.KindJudgmentChoice),
		ruleengine.EnvironmentRef{
			Consumer: systemone.EvaluateConsumerName,
			Name:     spec.EvaluateEnvironmentName,
		},
	)
	require.NoError(t, err)

	res, err := eng.Evaluate(ctx, compiled, ruleengine.Input{
		Payload: systemone.Request{
			ProjectID: "proj-eval-1",
			RuleID:    "",
			Input: systemone.Input{
				Fields: []provider.InputField{
					{Name: spec.EvaluateFieldText, Kind: spec.FieldKindText, Value: "Please escalate this production change.", Trust: spec.TrustUntrusted},
					{Name: spec.EvaluateFieldJSON, Kind: spec.FieldKindJSON, Value: `{"severity":"high"}`, Trust: spec.TrustUntrusted},
				},
			},
		},
	}, ruleengine.Budget{})
	require.NoError(t, err)
	assert.Equal(t, "escalate", res.String)
	assert.Equal(t, int32(1), secretReads.Load())
	assert.Equal(t, int32(1), providerCalls.Load())
}
