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
	"net/http"
	"os"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectCreate_AutoLinkDoesNotSetDefault(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	b1 := &store.RuntimeBroker{
		ID:          tid("noautoset-create-b1"),
		Name:        "NoAutoSet Create Broker 1",
		Slug:        "noautoset-create-b1",
		Status:      store.BrokerStatusOnline,
		AutoProvide: true,
	}
	b2 := &store.RuntimeBroker{
		ID:          tid("noautoset-create-b2"),
		Name:        "NoAutoSet Create Broker 2",
		Slug:        "noautoset-create-b2",
		Status:      store.BrokerStatusOnline,
		AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, b1))
	require.NoError(t, s.CreateRuntimeBroker(ctx, b2))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
		Name:      "NoAutoSet Create Project",
		GitRemote: "https://github.com/test/noautoset-create.git",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var resp store.Project
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.Empty(t, resp.DefaultRuntimeBrokerID, "create response must not auto-set DefaultRuntimeBrokerID")

	stored, err := s.GetProject(ctx, resp.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.DefaultRuntimeBrokerID, "stored project must not have auto-set DefaultRuntimeBrokerID")

	for _, id := range []string{b1.ID, b2.ID} {
		_, err := s.GetProjectProvider(ctx, resp.ID, id)
		require.NoError(t, err, "auto-provide broker %s must still be linked", id)
	}
}

func TestProjectRegister_BrokerID_DoesNotSetDefault(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:        tid("noautoset-reg-bid"),
		Name:      "NoAutoSet Register BrokerID",
		Slug:      "noautoset-reg-bid",
		Status:    store.BrokerStatusOnline,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name:      "NoAutoSet Register BrokerID Project",
		GitRemote: "https://github.com/test/noautoset-reg-bid.git",
		BrokerID:  broker.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.Project)
	assert.Empty(t, resp.Project.DefaultRuntimeBrokerID, "register with brokerId must not auto-set DefaultRuntimeBrokerID")

	stored, err := s.GetProject(ctx, resp.Project.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.DefaultRuntimeBrokerID)

	_, err = s.GetProjectProvider(ctx, resp.Project.ID, broker.ID)
	require.NoError(t, err, "broker must still be linked as provider")
}

func TestProjectRegister_DeprecatedBroker_DoesNotSetDefault(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	brokerID := tid("noautoset-reg-embedded")
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name:      "NoAutoSet Register Deprecated Project",
		GitRemote: "https://github.com/test/noautoset-reg-deprecated.git",
		Broker: &RegisterProjectBrokerInfo{
			ID:   brokerID,
			Name: "NoAutoSet Embedded Broker",
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.Project)
	assert.Empty(t, resp.Project.DefaultRuntimeBrokerID, "deprecated embedded broker register must not auto-set DefaultRuntimeBrokerID")

	stored, err := s.GetProject(ctx, resp.Project.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.DefaultRuntimeBrokerID)

	_, err = s.GetProjectProvider(ctx, resp.Project.ID, brokerID)
	require.NoError(t, err, "embedded broker must still be linked as provider")
}

func TestProjectAddProvider_DoesNotSetDefault(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{
		ID:        tid("noautoset-addprov-proj"),
		Name:      "NoAutoSet AddProvider Project",
		Slug:      "noautoset-addprov-proj",
		GitRemote: "https://github.com/test/noautoset-addprov.git",
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateProject(ctx, project))

	broker := &store.RuntimeBroker{
		ID:        tid("noautoset-addprov-broker"),
		Name:      "NoAutoSet AddProvider Broker",
		Slug:      "noautoset-addprov-broker",
		Status:    store.BrokerStatusOnline,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/providers", map[string]interface{}{
		"brokerId":  broker.ID,
		"localPath": t.TempDir(),
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	stored, err := s.GetProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Empty(t, stored.DefaultRuntimeBrokerID, "POST /providers must not auto-set DefaultRuntimeBrokerID")

	_, err = s.GetProjectProvider(ctx, project.ID, broker.ID)
	require.NoError(t, err, "broker must still be linked as provider")
}

func TestHubDefault_TakesEffectOnNewProjectWithMultipleProviders(t *testing.T) {
	t.Run("auto-linked on project create", func(t *testing.T) {
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, s := testServer(t)
		srv.SetDispatcher(disp)
		ctx := context.Background()

		b1 := &store.RuntimeBroker{
			ID:          tid("hd-newproj-b1"),
			Name:        "HD NewProj Broker 1",
			Slug:        "hd-newproj-b1",
			Status:      store.BrokerStatusOnline,
			AutoProvide: true,
		}
		b2 := &store.RuntimeBroker{
			ID:          tid("hd-newproj-b2"),
			Name:        "HD NewProj Broker 2",
			Slug:        "hd-newproj-b2",
			Status:      store.BrokerStatusOnline,
			AutoProvide: true,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, b1))
		require.NoError(t, s.CreateRuntimeBroker(ctx, b2))

		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: b2.ID})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
			Name:      "HD NewProj AutoLink",
			GitRemote: "https://github.com/test/hd-newproj-autolink.git",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var project store.Project
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))
		assert.Empty(t, project.DefaultRuntimeBrokerID)

		agentRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "hd-autolink-agent",
			ProjectID: project.ID,
			Task:      "run",
		})
		require.Equal(t, http.StatusCreated, agentRec.Code, agentRec.Body.String())

		var agentResp CreateAgentResponse
		require.NoError(t, json.Unmarshal(agentRec.Body.Bytes(), &agentResp))
		require.NotNil(t, agentResp.Agent)
		assert.Equal(t, b2.ID, agentResp.Agent.RuntimeBrokerID)
		assert.Equal(t, api.BrokerSelectionTierHubDefault, agentResp.BrokerSelectionTier)
		assert.Empty(t, agentResp.Warnings)

		if workspacePath, err := localProjectPath(project.Slug); err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })
		}
	})

	t.Run("linked via POST providers", func(t *testing.T) {
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, s := testServer(t)
		srv.SetDispatcher(disp)
		ctx := context.Background()

		b1 := &store.RuntimeBroker{
			ID:        tid("hd-addprov-b1"),
			Name:      "HD AddProv Broker 1",
			Slug:      "hd-addprov-b1",
			Status:    store.BrokerStatusOnline,
			CreatedBy: DevUserID,
		}
		b2 := &store.RuntimeBroker{
			ID:        tid("hd-addprov-b2"),
			Name:      "HD AddProv Broker 2",
			Slug:      "hd-addprov-b2",
			Status:    store.BrokerStatusOnline,
			CreatedBy: DevUserID,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, b1))
		require.NoError(t, s.CreateRuntimeBroker(ctx, b2))

		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: b2.ID})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects", CreateProjectRequest{
			Name:      "HD AddProv Project",
			GitRemote: "https://github.com/test/hd-addprov.git",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var project store.Project
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&project))

		for _, b := range []*store.RuntimeBroker{b1, b2} {
			addRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/providers", map[string]interface{}{
				"brokerId": b.ID,
			})
			require.Equal(t, http.StatusCreated, addRec.Code, addRec.Body.String())
		}

		stored, err := s.GetProject(ctx, project.ID)
		require.NoError(t, err)
		assert.Empty(t, stored.DefaultRuntimeBrokerID)

		agentRec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "hd-addprov-agent",
			ProjectID: project.ID,
			Task:      "run",
		})
		require.Equal(t, http.StatusCreated, agentRec.Code, agentRec.Body.String())

		var agentResp CreateAgentResponse
		require.NoError(t, json.Unmarshal(agentRec.Body.Bytes(), &agentResp))
		require.NotNil(t, agentResp.Agent)
		assert.Equal(t, b2.ID, agentResp.Agent.RuntimeBrokerID)
		assert.Equal(t, api.BrokerSelectionTierHubDefault, agentResp.BrokerSelectionTier)
		assert.Empty(t, agentResp.Warnings)

		if workspacePath, err := localProjectPath(project.Slug); err == nil {
			t.Cleanup(func() { _ = os.RemoveAll(workspacePath) })
		}
	})
}
