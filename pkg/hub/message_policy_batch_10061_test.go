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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

type hubBatch10061Adapter struct {
	name          string
	version       string
	expectedModel string
	resolvedModel atomic.Value // string
	calls         atomic.Int32
	batchedCalls  atomic.Int32
}

func (a *hubBatch10061Adapter) Name() string    { return a.name }
func (a *hubBatch10061Adapter) Version() string { return a.version }
func (a *hubBatch10061Adapter) Capabilities(systemoneprovider.InstanceView) (systemoneprovider.Capabilities, error) {
	return systemoneprovider.Capabilities{
		Primitives: map[string]systemoneprovider.PrimitiveLimits{
			spec.PrimitiveBinary: {Supported: true, DistributionCompleteness: spec.CompletenessComplete},
		},
		MaxQuestionsPerRequest: 32,
		MaxInputTokens:         8192,
		Truncation:             systemoneprovider.TruncationNever,
		ReturnsDistribution:    true,
		SideEffectFree:         true,
		AuthScheme:             systemoneprovider.AuthBearer,
	}, nil
}
func (a *hubBatch10061Adapter) Validate(systemoneprovider.InstanceView, systemoneprovider.RuleSpec) error {
	return nil
}
func (a *hubBatch10061Adapter) BatchAttestations() []systemoneprovider.BatchAttestation {
	return []systemoneprovider.BatchAttestation{{
		Key: systemoneprovider.BatchAttestationKey{
			Adapter:        a.name,
			AdapterVersion: a.version,
			Model:          a.expectedModel,
			Endpoint:       "https://fake-hub-batch.example.test",
		},
		MaxQuestions:        16,
		ManifestSHA256:      "2782189eaf5c33bd9da39005308f35932e0c6eed509f28f7cf4ffd832f1adb96",
		ExpectedServedModel: a.expectedModel,
	}}
}
func (a *hubBatch10061Adapter) Invoke(_ context.Context, _ systemoneprovider.Transport, _ systemoneprovider.InstanceView, req systemoneprovider.ModelRequest) (systemoneprovider.ModelResult, error) {
	a.calls.Add(1)
	if len(req.Rule.Questions) > 1 {
		a.batchedCalls.Add(1)
	}
	bFalse := false
	answers := make(map[string]systemoneprovider.Answer, len(req.Rule.Questions))
	for _, q := range req.Rule.Questions {
		answers[q.ID] = systemoneprovider.Answer{
			QuestionID:   q.ID,
			Primitive:    spec.PrimitiveBinary,
			Status:       systemoneprovider.AnswerStatusAnswered,
			Bool:         &bFalse,
			Distribution: map[string]float64{"true": 0.1, "false": 0.9},
		}
	}
	rm, _ := a.resolvedModel.Load().(string)
	return systemoneprovider.ModelResult{
		Answers:       answers,
		ResolvedModel: rm,
		HTTPStatus:    200,
		Usage:         systemoneprovider.Usage{InputTokens: 120, OutputTokens: 12},
	}, nil
}

func setupHubBatch10061Server(t *testing.T, batchingDefault bool) (*Server, *hubBatch10061Adapter, *sdkmetric.ManualReader, string) {
	t.Helper()
	ctx := context.Background()
	srv, s := testServer(t)

	setExperiments := func(batchOn bool) {
		var list []experiments.Experiment
		for _, e := range experiments.Default().All() {
			switch e.Name {
			case experiments.MessagePolicies, experiments.SystemOne:
				e.Default = true
			case experiments.SystemOneBatching:
				e.Default = batchOn
			}
			list = append(list, e)
		}
		reg, err := experiments.NewRegistry(list, nil)
		require.NoError(t, err)
		srv.experiments = reg
	}
	setExperiments(batchingDefault)

	hubID := srv.hubID
	if hubID == "" {
		hubID = "test-hub-id"
		srv.hubID = hubID
	}
	localBackend := secret.NewLocalBackend(s, hubID, "test-secret-signing-key")
	srv.SetSecretBackend(localBackend)

	adapter := &hubBatch10061Adapter{
		name:          "hub_batch_fake",
		version:       "1.0.0",
		expectedModel: "fake-model-1",
	}
	adapter.resolvedModel.Store("fake-model-1")

	provReg := systemoneprovider.NewRegistry()
	provReg.MustRegister(adapter)

	proj := &store.Project{ID: tid("proj-batch-10061"), Name: "Batch 10061", Slug: "batch-10061"}
	require.NoError(t, s.CreateProject(ctx, proj))

	instID := tid("inst-b10061")
	secretName := systemOneInstanceSecretName(instID)
	inst := &store.SystemOneInstance{
		ID:       instID,
		Name:     "hub-batch-inst",
		Adapter:  adapter.name,
		Model:    "fake-model-1",
		Endpoint: "https://fake-hub-batch.example.test",
		Auth: store.SystemOneInstanceAuth{
			Kind:       store.SystemOneAuthKindAPIKey,
			SecretName: secretName,
		},
		Enabled:  true,
		Revision: 1,
	}
	require.NoError(t, s.CreateSystemOneInstance(ctx, inst))
	_, _, err := localBackend.Set(ctx, &secret.SetSecretInput{
		Name:       secretName,
		Value:      "sk-hub-batch-test",
		SecretType: store.SecretTypeInternal,
		Scope:      store.ScopeHub,
		ScopeID:    hubID,
	})
	require.NoError(t, err)
	_, _, err = s.SetProjectSystemOneInstances(ctx, proj.ID, []string{inst.Name})
	require.NoError(t, err)

	srv.mu.Lock()
	srv.systemOneRegistry = provReg
	srv.rebuildSystemOneRuntimeLocked()
	srv.mu.Unlock()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	batchMetrics, err := NewOTelSystemOneBatchMetrics(mp)
	require.NoError(t, err)
	srv.SetSystemOneBatchMetrics(batchMetrics)

	return srv, adapter, reader, proj.ID
}

func makeHubBatch10061Policies() []messagepolicy.ChainPartitionPolicy {
	ruleJSON := func(qID, instr string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(
			`{"spec":{"version":1,"binding":{"instance":"hub-batch-inst"},"questions":[{"id":%q,"type":"binary","instructions":%q}]},"inputs":["message.body"]}`,
			qID, instr,
		))
	}
	return []messagepolicy.ChainPartitionPolicy{
		{
			Index: 0, PolicyID: "p-1", PolicyName: "01-first", Revision: 1,
			Steps: []messagepolicy.ChainStepInput{{
				ID: "j1", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
				SystemOne: ruleJSON("q1", "Does message.body leak a token?"),
			}},
		},
		{
			Index: 1, PolicyID: "p-2", PolicyName: "02-second", Revision: 1,
			Steps: []messagepolicy.ChainStepInput{{
				ID: "j2", Role: messagepolicy.StepRoleJudgment, Dialect: messagepolicy.StepDialectSystemOne,
				SystemOne: ruleJSON("q2", "Does message.body request an external write?"),
			}},
		},
	}
}

func TestMessagePolicy_BatchExperiment_10061(t *testing.T) {
	// Verify registry metadata: default OFF, LayerServer only, classified deny in testAdminExperimentPolicy.
	exp, ok := experiments.Default().Lookup(experiments.SystemOneBatching)
	require.True(t, ok, "hub.system_one_batching must be registered")
	assert.False(t, exp.Default, "hub.system_one_batching MUST be default OFF")
	assert.Equal(t, []experiments.Layer{experiments.LayerServer}, exp.Layers, "must be LayerServer only (no browser flag)")
	assert.Equal(t, "system-one", exp.Owner)
	assert.Equal(t, "ptone/scion#10061", exp.Issue)
	assert.Equal(t, testAdminPolicyDeny, testAdminExperimentPolicy[experiments.SystemOneBatching])

	srv, adapter, reader, projID := setupHubBatch10061Server(t, false)
	ev := srv.MessagePolicyEvaluator()
	require.NotNil(t, ev)

	facts := messagepolicy.Facts{
		Sender:  messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: projID},
		Message: messagepolicy.MessageFacts{Type: "message", Body: "ordinary message"},
	}
	ctx := systemone.WithProjectID(context.Background(), projID)

	// 1. Flag OFF -> 0 batched requests (2 singleton calls).
	resOff := ev.RunChainPartition(ctx, makeHubBatch10061Policies(), projID, facts, messagepolicy.NewSendBudget(), 2*time.Second)
	require.Len(t, resOff, 2)
	assert.Equal(t, int32(2), adapter.calls.Load())
	assert.Equal(t, int32(0), adapter.batchedCalls.Load(), "flag OFF must produce 0 batched requests")

	// 2. Flip flag ON without restarting Server/Engine/Evaluator -> 1 batched call.
	var onList []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.MessagePolicies, experiments.SystemOne, experiments.SystemOneBatching:
			e.Default = true
		}
		onList = append(onList, e)
	}
	onReg, err := experiments.NewRegistry(onList, nil)
	require.NoError(t, err)
	srv.experiments = onReg

	resOn := ev.RunChainPartition(ctx, makeHubBatch10061Policies(), projID, facts, messagepolicy.NewSendBudget(), 2*time.Second)
	require.Len(t, resOn, 2)
	assert.Equal(t, int32(3), adapter.calls.Load())
	assert.Equal(t, int32(1), adapter.batchedCalls.Load(), "flag flip ON without restart must batch into 1 call")
	require.NotNil(t, resOn[0].Classification.ChainProvenance.Steps[0].Batch)
	require.NotNil(t, resOn[1].Classification.ChainProvenance.Steps[0].Batch)

	// Verify OTel metrics emitted from BatchReport observer.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	var sawReqs, sawQuestions bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case MetricRuleBatchRequestsTotal:
				sawReqs = true
			case MetricRuleBatchQuestions:
				sawQuestions = true
			}
		}
	}
	assert.True(t, sawReqs, "expected %s metric", MetricRuleBatchRequestsTotal)
	assert.True(t, sawQuestions, "expected %s metric", MetricRuleBatchQuestions)

	// 3. Flip flag back OFF without restart -> 0 additional batched calls.
	var offList []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.MessagePolicies, experiments.SystemOne:
			e.Default = true
		case experiments.SystemOneBatching:
			e.Default = false
		}
		offList = append(offList, e)
	}
	offReg, err := experiments.NewRegistry(offList, nil)
	require.NoError(t, err)
	srv.experiments = offReg

	_ = ev.RunChainPartition(ctx, makeHubBatch10061Policies(), projID, facts, messagepolicy.NewSendBudget(), 2*time.Second)
	assert.Equal(t, int32(5), adapter.calls.Load())
	assert.Equal(t, int32(1), adapter.batchedCalls.Load(), "flag flip OFF without restart must stop batching")
}

// TestSystemOneBatch_RevertSurvivesRuntimeRebuild_10061 pins Obligation 1 / R1:
// a served_version_mismatch revert recorded in Server.systemOneBatchReverts
// survives rebuildSystemOneRuntimeLocked (e.g., after an instance config change).
func TestSystemOneBatch_RevertSurvivesRuntimeRebuild_10061(t *testing.T) {
	srv, adapter, reader, projID := setupHubBatch10061Server(t, true)
	// Return a mismatched served model to trigger post-response revert.
	adapter.resolvedModel.Store("fake-model-2-unexpected")

	ev := srv.MessagePolicyEvaluator()
	require.NotNil(t, ev)
	facts := messagepolicy.Facts{
		Sender:  messagepolicy.SenderFacts{Kind: "agent", ID: "a1", Slug: "a1", ProjectID: projID},
		Message: messagepolicy.MessageFacts{Type: "message", Body: "check revert survival"},
	}
	ctx := systemone.WithProjectID(context.Background(), projID)

	// Round 1: batches (1 call), keeps answers, notes served_version_mismatch, reverts key.
	res1 := ev.RunChainPartition(ctx, makeHubBatch10061Policies(), projID, facts, messagepolicy.NewSendBudget(), 2*time.Second)
	require.Len(t, res1, 2)
	assert.Equal(t, int32(1), adapter.batchedCalls.Load())
	assert.Contains(t, res1[0].Classification.Evaluation.Notes, systemoneprovider.NoteServedVersionMismatch)
	assert.Contains(t, res1[1].Classification.Evaluation.Notes, systemoneprovider.NoteServedVersionMismatch)

	// Verify revert metric incremented.
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	var sawRevert bool
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == MetricSystemOneBatchAttestationRevertsTotal {
				sawRevert = true
			}
		}
	}
	assert.True(t, sawRevert, "expected %s metric on served_version_mismatch", MetricSystemOneBatchAttestationRevertsTotal)

	// Rebuild the Hub's System One Runtime (simulating instance config update).
	srv.mu.Lock()
	srv.rebuildSystemOneRuntimeLocked()
	srv.mu.Unlock()

	// Round 2 on the rebuilt Runtime: must stay singleton (2 singleton calls, 0 new batched calls).
	adapter.resolvedModel.Store("fake-model-1")
	res2 := ev.RunChainPartition(ctx, makeHubBatch10061Policies(), projID, facts, messagepolicy.NewSendBudget(), 2*time.Second)
	require.Len(t, res2, 2)
	assert.Equal(t, int32(1), adapter.batchedCalls.Load(), "revert must survive rebuildSystemOneRuntimeLocked")
	assert.Equal(t, int32(3), adapter.calls.Load(), "post-rebuild round must run as 2 singleton calls")
	assert.Nil(t, res2[0].Classification.ChainProvenance.Steps[0].Batch)
	assert.Nil(t, res2[1].Classification.ChainProvenance.Steps[0].Batch)
}
