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

package runtimebroker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

func TestOwnership_SubstrateActorHandleAndReconcileAbsent(t *testing.T) {
	t.Cleanup(runtime.WipeSubstrateAgentStateForTest())
	t.Cleanup(runtime.ResetSubstrateTemplateUsageForTest())

	const (
		brokerID  = "broker-sub-1"
		projectID = "550e8400-e29b-41d4-a716-446655440000"
		agentID   = "agent-sub-1"
		slug      = "worker"
		runID     = "run-sub-1"
		atespace  = "scion-550e8400"
		actorName = "proj--worker"
	)

	fc := newFakeSubstrateControlClient(&substrateEgressRecorder{})
	fc.actors[atespace+"/"+actorName] = &ateapipb.Actor{
		Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: "uid-new"},
		Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
	}
	rt := runtime.NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient("https://router.invalid"), nil, config.V1SubstrateConfig{})

	oldHandle := api.ResourceHandle{
		Kind:      api.ResourceKindSubstrateActor,
		Namespace: atespace,
		Name:      actorName,
		UID:       "uid-old",
	}
	newHandle := api.ResourceHandle{
		Kind:      api.ResourceKindSubstrateActor,
		Namespace: atespace,
		Name:      actorName,
		UID:       "uid-new",
	}

	assert.True(t, knownResourceKinds[api.ResourceKindSubstrateActor], "substrate_actor must be a known resource kind")

	s := NewOwnershipStore(t.TempDir(), brokerID)
	require.NoError(t, s.BeginRun(projectID, agentID, slug, runID))
	require.NoError(t, s.AddResource(projectID, agentID, runID, oldHandle))
	require.NoError(t, s.SetRunState(projectID, agentID, runID, OwnershipStateCreated))

	listed := []api.AgentInfo{{
		ID:                agentID,
		Name:              slug,
		ContainerID:       atespace + "/" + actorName,
		SubstrateActorUID: "uid-new",
		Runtime:           "substrate",
		RunID:             runID,
		Labels: map[string]string{
			api.LabelRuntimeBrokerID: brokerID,
			"scion.project_id":       projectID,
			"agent_id":               agentID,
			"scion.name":             slug,
			api.LabelRunID:           runID,
		},
	}}

	assert.Equal(t, newHandle, rt.ListedObjectHandle(listed[0]))
	assert.False(t, objectListed(OwnedResource{
		Kind: api.ResourceKindSubstrateActor, Namespace: atespace, Name: actorName, UID: "uid-old", State: OwnedResourceRecorded,
	}, listed), "a replacement actor with a different UID must not satisfy objectListed for an old UID")
	assert.True(t, objectListed(OwnedResource{
		Kind: api.ResourceKindSubstrateActor, Namespace: atespace, Name: actorName, UID: "uid-new", State: OwnedResourceRecorded,
	}, listed))

	// ReconcileAbsent checks exact absence via ResourceAbsent and marks uid-old absent.
	changed, err := s.ReconcileAbsent(listed, func(h api.ResourceHandle) (bool, error) {
		return rt.ResourceAbsent(context.Background(), h)
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, changed)

	rec, ok, err := s.Get(projectID, agentID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.False(t, rec.OwnsUID("uid-old"))

	// Reconstruct adds uid-new cleanly without error.
	require.NoError(t, s.Reconstruct(listed[0], rt))
	rec, _, err = s.Get(projectID, agentID)
	require.NoError(t, err)
	assert.True(t, rec.OwnsUID("uid-new"))
}
