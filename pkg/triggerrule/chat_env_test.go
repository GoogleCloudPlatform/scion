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

package triggerrule_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

type recordingEnvDialect struct {
	name            string
	compiledEnvs    []string
	invalidatedEnvs []string
}

func (d *recordingEnvDialect) Name() string { return d.name }

func (d *recordingEnvDialect) Declares() ruleengine.Capabilities {
	return ruleengine.Capabilities{
		PerformsIO:  true,
		MaxEvalTime: time.Second,
		ResultKinds: []ruleengine.Kind{ruleengine.KindFilter},
	}
}

func (d *recordingEnvDialect) Compile(_ context.Context, _ string, kind ruleengine.Kind, env ruleengine.EnvironmentRef) (ruleengine.Compiled, error) {
	d.compiledEnvs = append(d.compiledEnvs, env.Name)
	return ruleengine.NewCompiledWithIdentity(env.Consumer, d.name, kind, env.Name, struct{}{}), nil
}

func (d *recordingEnvDialect) CachedCompile(ctx context.Context, _ celengine.CacheScope, rule string, kind ruleengine.Kind, env ruleengine.EnvironmentRef) (ruleengine.Compiled, error) {
	return d.Compile(ctx, rule, kind, env)
}

func (d *recordingEnvDialect) CachedCompileWithGate(ctx context.Context, _ celengine.CacheScope, rule string, kind ruleengine.Kind, env ruleengine.EnvironmentRef, _ func() error) (ruleengine.Compiled, bool, error) {
	c, err := d.Compile(ctx, rule, kind, env)
	return c, false, err
}

func (d *recordingEnvDialect) Invalidate(envName string, _ celengine.CacheScope) {
	d.invalidatedEnvs = append(d.invalidatedEnvs, envName)
}

func (d *recordingEnvDialect) Evaluate(_ context.Context, c ruleengine.Compiled, _ ruleengine.Input, _ ruleengine.Budget) (ruleengine.Decision, error) {
	return ruleengine.Decision{Kind: c.Kind(), Bool: true}, nil
}

func newRecordingEngineForChatEnv(t *testing.T) (*triggerrule.Rules, *recordingEnvDialect) {
	t.Helper()
	celEng, err := celengine.New(triggerrule.Env(), triggerrule.Stage1Limits(), triggerrule.Stage1CacheConfig())
	require.NoError(t, err)
	celDial, err := ruleengine.NewCELDialect(celEng)
	require.NoError(t, err)

	rec := &recordingEnvDialect{name: "system_one"}
	eng := ruleengine.NewEngine()
	require.NoError(t, eng.Register(celDial))
	require.NoError(t, eng.Register(rec))
	require.NoError(t, eng.AllowConsumerDialects(
		triggerrule.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO("system_one"),
	))
	rules, err := triggerrule.New(eng)
	require.NoError(t, err)
	return rules, rec
}

func TestEnvironmentNameForSourceKind(t *testing.T) {
	assert.Equal(t, triggerrule.ChatEnvironmentName, triggerrule.EnvironmentNameForSourceKind(triggerrule.SourceKindChat))
	assert.Equal(t, triggerrule.ChatEnvironmentName, triggerrule.EnvironmentNameForSourceKind(" chat "))
	assert.Equal(t, triggerrule.EnvironmentName, triggerrule.EnvironmentNameForSourceKind("webhook"))
	assert.Equal(t, triggerrule.EnvironmentName, triggerrule.EnvironmentNameForSourceKind("github"))
	assert.Equal(t, triggerrule.EnvironmentName, triggerrule.EnvironmentNameForSourceKind(""))
}

func TestRules_EnvRefSelectionAndInvalidate(t *testing.T) {
	ctx := context.Background()
	rules, rec := newRecordingEngineForChatEnv(t)

	// CompileMatch selects trigger_chat for chat source, trigger otherwise.
	require.NoError(t, rules.CompileMatch(ctx, triggerrule.Rule{Dialect: "system_one", Expr: "{}"}, triggerrule.WithCompileSourceKind("chat")))
	require.NoError(t, rules.CompileMatch(ctx, triggerrule.Rule{Dialect: "system_one", Expr: "{}"}, triggerrule.WithCompileSourceKind("webhook")))
	require.NoError(t, rules.CompileMatch(ctx, triggerrule.Rule{Dialect: "system_one", Expr: "{}"}))
	assert.Equal(t, []string{
		triggerrule.ChatEnvironmentName,
		triggerrule.EnvironmentName,
		triggerrule.EnvironmentName,
	}, rec.compiledEnvs)

	// CEL always compiles against the single generic "trigger" CEL environment even for chat sources.
	require.NoError(t, rules.CompileMatch(ctx, triggerrule.Rule{Dialect: ruleengine.DialectCEL, Expr: `event.type == "chat.message.created"`}, triggerrule.WithCompileSourceKind("chat")))

	// MatchAllWithTrace selects trigger_chat when activation or eval option has source kind "chat".
	rec.compiledEnvs = nil
	chatAct, err := triggerrule.NewEventActivation(hubfire.FireEvent{
		ID:         "ev-chat-1",
		ProjectID:  "proj-1",
		SourceKind: triggerrule.SourceKindChat,
		Type:       "chat.message.created",
	})
	require.NoError(t, err)
	res, _, err := rules.MatchAllWithTrace(ctx, celengine.CacheScope{ID: "tr-1", Revision: 1}, []triggerrule.Rule{{Dialect: "system_one", Expr: "{}"}}, chatAct)
	require.NoError(t, err)
	assert.True(t, res.Matched)
	assert.Equal(t, []string{triggerrule.ChatEnvironmentName}, rec.compiledEnvs)

	// Explicit WithEvalSourceKind overrides activation source kind.
	rec.compiledEnvs = nil
	res, _, err = rules.MatchAllWithTrace(ctx, celengine.CacheScope{ID: "tr-2", Revision: 1}, []triggerrule.Rule{{Dialect: "system_one", Expr: "{}"}}, chatAct, triggerrule.WithEvalSourceKind("webhook"))
	require.NoError(t, err)
	assert.True(t, res.Matched)
	assert.Equal(t, []string{triggerrule.EnvironmentName}, rec.compiledEnvs)

	// (*Rules).Invalidate must cover "trigger", "trigger_chat", and "trigger_agent".
	rules.Invalidate("system_one", celengine.CacheScope{ProjectID: "proj-1", ID: "tr-1", Revision: 1})
	assert.Equal(t, []string{
		triggerrule.EnvironmentName,
		triggerrule.ChatEnvironmentName,
		triggerrule.AgentEnvironmentName,
	}, rec.invalidatedEnvs)
}
