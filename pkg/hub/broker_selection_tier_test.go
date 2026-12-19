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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type brokerSelectionLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *brokerSelectionLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *brokerSelectionLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureBrokerSelectionSlog swaps slog.Default() for a text logger writing to
// a mutex-backed buffer and restores both slog.Default() and log.Default()'s
// writer/flags on cleanup.
func captureBrokerSelectionSlog(t *testing.T) *brokerSelectionLogBuffer {
	t.Helper()
	buf := &brokerSelectionLogBuffer{}
	origSlog := slog.Default()
	origLogWriter := log.Default().Writer()
	origLogFlags := log.Default().Flags()

	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.Default().SetOutput(origLogWriter)
		log.Default().SetFlags(origLogFlags)
	})
	return buf
}

func TestCreateAgent_BrokerSelectionTier_AllTiersAndPaths(t *testing.T) {
	newProjectWithTwoBrokers := func(t *testing.T, disp AgentDispatcher, slugSuffix string) (*Server, store.Store, *store.Project, *store.RuntimeBroker, *store.RuntimeBroker) {
		t.Helper()
		srv, s := testServer(t)
		srv.SetDispatcher(disp)
		ctx := context.Background()

		project := &store.Project{
			ID:   tid("bst-proj-" + slugSuffix),
			Name: "BST Project " + slugSuffix,
			Slug: "bst-proj-" + slugSuffix,
		}
		require.NoError(t, s.CreateProject(ctx, project))

		localPath, err := localProjectPath(project.Slug)
		require.NoError(t, err)

		b1 := &store.RuntimeBroker{
			ID:          tid("bst-b1-" + slugSuffix),
			Name:        "BST Broker One " + slugSuffix,
			Slug:        "bst-b1-" + slugSuffix,
			Status:      store.BrokerStatusOnline,
			AutoProvide: true,
		}
		b2 := &store.RuntimeBroker{
			ID:          tid("bst-b2-" + slugSuffix),
			Name:        "BST Broker Two " + slugSuffix,
			Slug:        "bst-b2-" + slugSuffix,
			Status:      store.BrokerStatusOnline,
			AutoProvide: true,
		}
		for _, b := range []*store.RuntimeBroker{b1, b2} {
			require.NoError(t, s.CreateRuntimeBroker(ctx, b))
			require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
				ProjectID:  project.ID,
				BrokerID:   b.ID,
				BrokerName: b.Name,
				Status:     store.BrokerStatusOnline,
				LocalPath:  localPath,
			}))
		}
		return srv, s, project, b1, b2
	}

	t.Run("explicit tier", func(t *testing.T) {
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, s, project, b1, b2 := newProjectWithTwoBrokers(t, disp, "explicit")
		project.DefaultRuntimeBrokerID = b1.ID
		require.NoError(t, s.UpdateProject(context.Background(), project))

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:            "explicit-agent",
			ProjectID:       project.ID,
			Task:            "run",
			RuntimeBrokerID: b2.ID,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)
		assert.Equal(t, b2.ID, resp.Agent.RuntimeBrokerID)
		assert.Equal(t, api.BrokerSelectionTierExplicit, resp.BrokerSelectionTier)
		assert.Empty(t, resp.Warnings)
	})

	t.Run("project_default tier takes precedence over hub_default", func(t *testing.T) {
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, s, project, b1, b2 := newProjectWithTwoBrokers(t, disp, "projdef")
		project.DefaultRuntimeBrokerID = b1.ID
		require.NoError(t, s.UpdateProject(context.Background(), project))
		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: b2.ID})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "projdef-agent",
			ProjectID: project.ID,
			Task:      "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)
		assert.Equal(t, b1.ID, resp.Agent.RuntimeBrokerID)
		assert.Equal(t, api.BrokerSelectionTierProjectDefault, resp.BrokerSelectionTier)
		assert.Empty(t, resp.Warnings)
	})

	t.Run("hub_default tier", func(t *testing.T) {
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, _, project, _, b2 := newProjectWithTwoBrokers(t, disp, "hubdef")
		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: b2.ID})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "hubdef-agent",
			ProjectID: project.ID,
			Task:      "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)
		assert.Equal(t, b2.ID, resp.Agent.RuntimeBrokerID)
		assert.Equal(t, api.BrokerSelectionTierHubDefault, resp.BrokerSelectionTier)
		assert.Empty(t, resp.Warnings)
	})

	t.Run("auto tier", func(t *testing.T) {
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, s, project := setupCreateAgentServer(t, disp)
		project.DefaultRuntimeBrokerID = ""
		require.NoError(t, s.UpdateProject(context.Background(), project))

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "auto-agent",
			ProjectID: project.ID,
			Task:      "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)
		assert.Equal(t, api.BrokerSelectionTierAuto, resp.BrokerSelectionTier)
		assert.Empty(t, resp.Warnings)
	})

	t.Run("env_gather 202 includes BrokerSelectionTier and fallback warning", func(t *testing.T) {
		disp := &createAgentDispatcher{
			createPhase: string(state.PhaseProvisioning),
			envReqs: &RemoteEnvRequirementsResponse{
				Required:   []string{"API_KEY"},
				Needs:      []string{"API_KEY"},
				SecretInfo: map[string]SecretKeyInfo{"API_KEY": {}},
			},
		}
		srv, s, project := setupCreateAgentServer(t, disp)
		project.DefaultRuntimeBrokerID = ""
		require.NoError(t, s.UpdateProject(context.Background(), project))
		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: "missing-hub-default"})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "envgather-tier-agent",
			ProjectID: project.ID,
			Task:      "run",
			GatherEnv: true,
		})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.EnvGather)
		assert.Equal(t, api.BrokerSelectionTierAuto, resp.BrokerSelectionTier)
		assert.Contains(t, resp.Warnings, "Hub default runtime broker does not serve this project (or is unavailable); fell back to automatic selection.")
	})

	t.Run("workspace bootstrap 201 includes BrokerSelectionTier and fallback warning", func(t *testing.T) {
		srv, s, _, _ := testBootstrapServer(t)
		projectID, _ := setupProjectAndBroker(t, s)
		proj, err := s.GetProject(context.Background(), projectID)
		require.NoError(t, err)
		proj.DefaultRuntimeBrokerID = ""
		require.NoError(t, s.UpdateProject(context.Background(), proj))
		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: "missing-hub-default"})

		rec := doBootstrapRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "bootstrap-tier-agent",
			ProjectID: projectID,
			Task:      "run",
			WorkspaceFiles: []transfer.FileInfo{
				{Path: "main.go", Size: 10, Hash: "sha256:abc"},
			},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotEmpty(t, resp.UploadURLs)
		assert.Equal(t, api.BrokerSelectionTierAuto, resp.BrokerSelectionTier)
		assert.Contains(t, resp.Warnings, "Hub default runtime broker does not serve this project (or is unavailable); fell back to automatic selection.")
	})

	t.Run("managed agent omits BrokerSelectionTier", func(t *testing.T) {
		srv, s, project := setupCreateAgentServer(t, &createAgentDispatcher{createPhase: string(state.PhaseRunning)})
		useManagedBackend(t, &recordingManagedBackend{s: s, projectID: project.ID})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:         "managed-no-tier",
			ProjectID:    project.ID,
			Task:         "run",
			ManagedAgent: true,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Empty(t, resp.BrokerSelectionTier)

		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		_, hasField := raw["brokerSelectionTier"]
		assert.False(t, hasField, "managed agent response must omit brokerSelectionTier")
	})
}

func TestCreateAgent_HubDefaultFallthrough_AllReasons(t *testing.T) {
	const unifiedNotServingWarning = "Hub default runtime broker does not serve this project (or is unavailable); fell back to automatic selection."

	t.Run("not_dispatchable", func(t *testing.T) {
		logBuf := captureBrokerSelectionSlog(t)
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, s := testServer(t)
		srv.SetDispatcher(disp)
		ctx := context.Background()

		project := &store.Project{ID: tid("ft-nd-proj"), Name: "FT ND", Slug: "ft-nd"}
		require.NoError(t, s.CreateProject(ctx, project))
		localPath, err := localProjectPath(project.Slug)
		require.NoError(t, err)

		member := &store.User{
			ID: tid("ft-nd-member"), Email: "ft-nd-member@example.com", DisplayName: "Member",
			Role: store.UserRoleMember, Status: "active",
		}
		require.NoError(t, s.CreateUser(ctx, member))
		grantProjectRole(t, s, member.ID, project.ID, "project-member")

		// Private broker owned by another user and linked without owner consent (LinkedBy == "").
		privateBroker := &store.RuntimeBroker{
			ID: tid("ft-nd-private"), Name: "Private Hub Def", Slug: "private-hub-def",
			Status: store.BrokerStatusOnline, CreatedBy: tid("ft-nd-other-owner"), AutoProvide: false,
		}
		fallback := &store.RuntimeBroker{
			ID: tid("ft-nd-fallback"), Name: "Fallback Shared", Slug: "fallback-shared",
			Status: store.BrokerStatusOnline, AutoProvide: true,
		}
		for _, b := range []*store.RuntimeBroker{privateBroker, fallback} {
			require.NoError(t, s.CreateRuntimeBroker(ctx, b))
			require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
				ProjectID: project.ID, BrokerID: b.ID, BrokerName: b.Name,
				Status: store.BrokerStatusOnline, LocalPath: localPath,
			}))
		}

		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: privateBroker.ID})

		rec := doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "ft-nd-agent",
			ProjectID: project.ID,
			Task:      "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)
		assert.Equal(t, fallback.ID, resp.Agent.RuntimeBrokerID)
		assert.Equal(t, api.BrokerSelectionTierAuto, resp.BrokerSelectionTier)
		assert.Contains(t, resp.Warnings, "Hub default runtime broker is not permitted for this request; fell back to automatic selection.")

		logged := logBuf.String()
		assert.Contains(t, logged, "level=WARN")
		assert.Contains(t, logged, "reason=not_dispatchable")
		assert.Contains(t, logged, "hubDefault="+privateBroker.ID)
		assert.Contains(t, logged, "project_id="+project.ID)
	})

	t.Run("offline", func(t *testing.T) {
		logBuf := captureBrokerSelectionSlog(t)
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, s := testServer(t)
		srv.SetDispatcher(disp)
		ctx := context.Background()

		project := &store.Project{ID: tid("ft-off-proj"), Name: "FT Off", Slug: "ft-off"}
		require.NoError(t, s.CreateProject(ctx, project))
		localPath, err := localProjectPath(project.Slug)
		require.NoError(t, err)

		offlineBroker := &store.RuntimeBroker{
			ID: tid("ft-off-hubdef"), Name: "Offline Hub Def", Slug: "offline-hub-def",
			Status: store.BrokerStatusOffline, AutoProvide: true,
		}
		fallback := &store.RuntimeBroker{
			ID: tid("ft-off-fallback"), Name: "Online Fallback", Slug: "online-fallback",
			Status: store.BrokerStatusOnline, AutoProvide: true,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, offlineBroker))
		require.NoError(t, s.CreateRuntimeBroker(ctx, fallback))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: offlineBroker.ID, BrokerName: offlineBroker.Name,
			Status: store.BrokerStatusOffline, LocalPath: localPath,
		}))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: fallback.ID, BrokerName: fallback.Name,
			Status: store.BrokerStatusOnline, LocalPath: localPath,
		}))

		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: offlineBroker.ID})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "ft-off-agent",
			ProjectID: project.ID,
			Task:      "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)
		assert.Equal(t, fallback.ID, resp.Agent.RuntimeBrokerID)
		assert.Equal(t, api.BrokerSelectionTierAuto, resp.BrokerSelectionTier)
		assert.Contains(t, resp.Warnings, "Hub default runtime broker is offline; fell back to automatic selection.")

		logged := logBuf.String()
		assert.Contains(t, logged, "level=WARN")
		assert.Contains(t, logged, "reason=offline")
		assert.Contains(t, logged, "hubDefault="+offlineBroker.ID)
		assert.Contains(t, logged, "project_id="+project.ID)
	})

	t.Run("not_serving_no_autolink", func(t *testing.T) {
		logBuf := captureBrokerSelectionSlog(t)
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, s := testServer(t)
		srv.SetDispatcher(disp)
		ctx := context.Background()

		project := &store.Project{ID: tid("ft-ns-proj"), Name: "FT NS", Slug: "ft-ns"}
		require.NoError(t, s.CreateProject(ctx, project))
		localPath, err := localProjectPath(project.Slug)
		require.NoError(t, err)

		unlinked := &store.RuntimeBroker{
			ID: tid("ft-ns-unlinked"), Name: "Unlinked Hub Def", Slug: "unlinked-hub-def",
			Status: store.BrokerStatusOnline, AutoProvide: true,
		}
		fallback := &store.RuntimeBroker{
			ID: tid("ft-ns-fallback"), Name: "Linked Fallback", Slug: "linked-fallback",
			Status: store.BrokerStatusOnline, AutoProvide: true,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, unlinked))
		require.NoError(t, s.CreateRuntimeBroker(ctx, fallback))
		// Only link fallback — unlinked must never be auto-linked.
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: fallback.ID, BrokerName: fallback.Name,
			Status: store.BrokerStatusOnline, LocalPath: localPath,
		}))

		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: unlinked.ID})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "ft-ns-agent",
			ProjectID: project.ID,
			Task:      "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Agent)
		assert.Equal(t, fallback.ID, resp.Agent.RuntimeBrokerID)
		assert.Equal(t, api.BrokerSelectionTierAuto, resp.BrokerSelectionTier)
		assert.Contains(t, resp.Warnings, unifiedNotServingWarning)

		// Verify no auto-linking occurred.
		_, err = s.GetProjectProvider(ctx, project.ID, unlinked.ID)
		assert.True(t, errors.Is(err, store.ErrNotFound), "hub default that does not serve project must never be auto-linked, got %v", err)

		logged := logBuf.String()
		assert.Contains(t, logged, "level=WARN")
		assert.Contains(t, logged, "reason=not_serving_or_unknown")
		assert.Contains(t, logged, "hubDefault="+unlinked.ID)
		assert.Contains(t, logged, "project_id="+project.ID)
	})

	t.Run("unknown_or_deleted_uses_unified_non_leaking_warning", func(t *testing.T) {
		logBuf := captureBrokerSelectionSlog(t)
		disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
		srv, s, project := setupCreateAgentServer(t, disp)
		project.DefaultRuntimeBrokerID = ""
		require.NoError(t, s.UpdateProject(context.Background(), project))

		setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: "deleted-broker-999"})

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "ft-unk-agent",
			ProjectID: project.ID,
			Task:      "run",
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var resp CreateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, api.BrokerSelectionTierAuto, resp.BrokerSelectionTier)
		assert.Contains(t, resp.Warnings, unifiedNotServingWarning)

		logged := logBuf.String()
		assert.Contains(t, logged, "level=WARN")
		assert.Contains(t, logged, "reason=not_serving_or_unknown")
		assert.Contains(t, logged, "hubDefault=deleted-broker-999")
	})
}

func TestCreateAgent_UnavailableProjectDefault_RefusesNoFallthrough(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s := testServer(t)
	srv.SetDispatcher(disp)
	ctx := context.Background()

	project := &store.Project{ID: tid("upd-proj"), Name: "UPD Proj", Slug: "upd-proj"}
	require.NoError(t, s.CreateProject(ctx, project))
	localPath, err := localProjectPath(project.Slug)
	require.NoError(t, err)

	offlineProjDef := &store.RuntimeBroker{
		ID: tid("upd-offline"), Name: "Offline Proj Def", Slug: "offline-proj-def",
		Status: store.BrokerStatusOffline, AutoProvide: true,
	}
	onlineAlt := &store.RuntimeBroker{
		ID: tid("upd-online"), Name: "Online Alt", Slug: "online-alt",
		Status: store.BrokerStatusOnline, AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, offlineProjDef))
	require.NoError(t, s.CreateRuntimeBroker(ctx, onlineAlt))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: offlineProjDef.ID, BrokerName: offlineProjDef.Name,
		Status: store.BrokerStatusOffline, LocalPath: localPath,
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: onlineAlt.ID, BrokerName: onlineAlt.Name,
		Status: store.BrokerStatusOnline, LocalPath: localPath,
	}))

	project.DefaultRuntimeBrokerID = offlineProjDef.ID
	require.NoError(t, s.UpdateProject(ctx, project))
	// Even with hub_default pointing at onlineAlt, unavailable project default must refuse.
	setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: onlineAlt.ID})

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:      "upd-agent",
		ProjectID: project.ID,
		Task:      "run",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, ErrCodeNoRuntimeBroker, errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "Default runtime broker is unavailable")
}

func TestCreateAgent_FlatCloudRunHubDefault_ExperimentOff_Returns412NoSkip(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s := testServer(t)
	srv.SetDispatcher(disp)
	ctx := context.Background()

	project := &store.Project{ID: tid("fcr-proj"), Name: "FCR Proj", Slug: "fcr-proj"}
	require.NoError(t, s.CreateProject(ctx, project))
	localPath, err := localProjectPath(project.Slug)
	require.NoError(t, err)

	flatCloudRun := &store.RuntimeBroker{
		ID:     tid("fcr-cloudrun"),
		Name:   "Flat CloudRun",
		Slug:   "flat-cloudrun",
		Status: store.BrokerStatusOnline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{
			ID:          tid("fcr-target-cr"),
			Type:        "cloudrun",
			DisplayName: "Cloud Run",
		},
	}
	altBroker := &store.RuntimeBroker{
		ID:          tid("fcr-alt"),
		Name:        "Alt Broker",
		Slug:        "alt-broker",
		Status:      store.BrokerStatusOnline,
		AutoProvide: true,
	}
	for _, b := range []*store.RuntimeBroker{flatCloudRun, altBroker} {
		require.NoError(t, s.CreateRuntimeBroker(ctx, b))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: b.ID, BrokerName: b.Name,
			Status: store.BrokerStatusOnline, LocalPath: localPath,
		}))
	}

	// hub.flat_cloudrun_target defaults to off; selecting the flat cloudrun
	// broker via hub_default must fail with 412 experiment_disabled rather than
	// silently skipping to altBroker.
	setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: flatCloudRun.ID})

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:      "fcr-agent",
		ProjectID: project.ID,
		Task:      "run",
	})
	require.Equal(t, http.StatusPreconditionFailed, rec.Code, rec.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, ErrCodeExperimentDisabled, errResp.Error.Code)

	_, err = s.GetAgentBySlug(ctx, project.ID, "fcr-agent")
	assert.True(t, errors.Is(err, store.ErrNotFound), "no agent row should be created on 412 refusal")
}

func TestResolveRuntimeBroker_UnlinkedPrivateBroker_403Before422(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("p403-proj"), Name: "P403 Proj", Slug: "p403-proj"}
	require.NoError(t, s.CreateProject(ctx, project))

	member := &store.User{
		ID: tid("p403-member"), Email: "p403-member@example.com", DisplayName: "Member",
		Role: store.UserRoleMember, Status: "active",
	}
	require.NoError(t, s.CreateUser(ctx, member))
	grantProjectRole(t, s, member.ID, project.ID, "project-member")

	// Unlinked private broker owned by someone else.
	privateBroker := &store.RuntimeBroker{
		ID: tid("p403-private"), Name: "Private Unlinked", Slug: "private-unlinked",
		Status: store.BrokerStatusOnline, CreatedBy: tid("p403-other-owner"), AutoProvide: false,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, privateBroker))

	w := httptest.NewRecorder()
	sel, err := srv.resolveRuntimeBroker(contextWithIdentity(ctx, userIdentityFor(member)), w, privateBroker.ID, project)
	require.Error(t, err)
	assert.Empty(t, sel.BrokerID)
	assert.Equal(t, http.StatusForbidden, w.Code, "dispatch authorization (403) must precede runtime_broker_not_linked (422): %s", w.Body.String())
	assert.NotContains(t, w.Body.String(), ErrCodeRuntimeBrokerNotLinked)
}

func TestResolveScheduledRuntimeBroker_HubDefaultFallthroughWarns(t *testing.T) {
	logBuf := captureBrokerSelectionSlog(t)
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("sched-ft-proj"), Name: "Sched FT", Slug: "sched-ft"}
	require.NoError(t, s.CreateProject(ctx, project))

	offlineHubDef := &store.RuntimeBroker{
		ID: tid("sched-ft-off"), Name: "Sched Offline Hub Def", Slug: "sched-offline-hub-def",
		Status: store.BrokerStatusOffline, AutoProvide: true,
	}
	onlineFallback := &store.RuntimeBroker{
		ID: tid("sched-ft-on"), Name: "Sched Online Fallback", Slug: "sched-online-fallback",
		Status: store.BrokerStatusOnline, AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, offlineHubDef))
	require.NoError(t, s.CreateRuntimeBroker(ctx, onlineFallback))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: offlineHubDef.ID, BrokerName: offlineHubDef.Name,
		Status: store.BrokerStatusOffline,
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: onlineFallback.ID, BrokerName: onlineFallback.Name,
		Status: store.BrokerStatusOnline,
	}))

	setHubAgentDefaults(srv, opsettings.AgentDefaultsSettings{DefaultRuntimeBroker: offlineHubDef.ID})

	authedCtx := devUserContext(ctx)
	brokerID, err := srv.resolveScheduledRuntimeBroker(authedCtx, project)
	require.NoError(t, err)
	assert.Equal(t, onlineFallback.ID, brokerID)

	logged := logBuf.String()
	assert.Contains(t, logged, "level=WARN")
	assert.Contains(t, logged, "reason=offline")
	assert.Contains(t, logged, "hubDefault="+offlineHubDef.ID)
	assert.Contains(t, logged, "project_id="+project.ID)
}
