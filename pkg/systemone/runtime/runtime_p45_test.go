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

package runtime_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

type staticAllowlist map[string][]string

func (s staticAllowlist) AllowedInstances(_ context.Context, projectID string) ([]string, error) {
	return s[projectID], nil
}

func TestEligibleCapabilities_CredentialFree(t *testing.T) {
	var credReads atomic.Int32
	fake := &fakeAdapter{
		name:    "cap-fake",
		version: "1.0.0",
		caps: provider.Capabilities{
			Primitives: map[string]provider.PrimitiveLimits{
				spec.PrimitiveBinary: {Supported: true},
				spec.PrimitiveChoice: {Supported: true, MinOptions: 2, MaxOptions: 8},
			},
			MaxQuestionsPerRequest: 4,
			MaxInputTokens:         4096,
			Truncation:             provider.TruncationNever,
			ReturnsDistribution:    true,
			NativeMetrics: []provider.MetricDecl{
				{Name: "vendor.conf", Unit: "probability", Min: 0, Max: 1, Source: "provider-doc"},
			},
			SideEffectFree: true,
			AuthScheme:     provider.AuthBearer,
		},
	}

	reg := provider.NewRegistry()
	require.NoError(t, reg.Register(fake))

	rt := runtime.New(runtime.Config{
		Registry: reg,
		Instances: runtime.StaticInstances(runtime.Instance{
			Name:     "inst-a",
			Adapter:  "cap-fake",
			Model:    "m1",
			Endpoint: "https://example.test",
			Enabled:  true,
		}),
		Credentials: func(context.Context, runtime.Instance) (string, error) {
			credReads.Add(1)
			return "should-not-be-read", nil
		},
		ProjectAllowlist: staticAllowlist{"proj-1": {"inst-a"}},
	})
	t.Cleanup(rt.CloseIdleConnections)

	compiled, err := spec.Compile([]byte(`{
		"spec": {
			"version": 1,
			"binding": {"instance": "inst-a"},
			"questions": [{"id": "q1", "type": "binary", "instructions": "flag?"}]
		},
		"inputs": ["probe.text"]
	}`), spec.CompileOptions{Kind: spec.KindJudgments})
	require.NoError(t, err)

	ctx := runtime.WithEvalProjectID(context.Background(), "proj-1")
	caps, err := rt.EligibleCapabilities(ctx, compiled)
	require.NoError(t, err)
	require.Len(t, caps, 1)
	assert.True(t, caps[0].ReturnsDistribution)
	require.Len(t, caps[0].NativeMetrics, 1)
	assert.Equal(t, "vendor.conf", caps[0].NativeMetrics[0].Name)

	// Strictly credential-free and zero provider calls.
	assert.Zero(t, credReads.Load(), "EligibleCapabilities must never read credentials")
	assert.Zero(t, fake.calls, "EligibleCapabilities must never invoke provider")

	// Disallowed project returns binding error.
	ctxOther := runtime.WithEvalProjectID(context.Background(), "proj-other")
	_, err = rt.EligibleCapabilities(ctxOther, compiled)
	require.Error(t, err)
	assert.Zero(t, credReads.Load())
	assert.Zero(t, fake.calls)
}
