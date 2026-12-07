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

package hubsync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ensureProviderPath sends the project's own path as the provider path.
func TestEnsureProviderPath_SendsProjectPath(t *testing.T) {
	const projectID = "p-web"
	var (
		mu    sync.Mutex
		added []map[string]interface{}
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/projects/"+projectID+"/providers" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"providers": []interface{}{}})
		case r.URL.Path == "/api/v1/projects/"+projectID+"/providers" && r.Method == http.MethodPost:
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			added = append(added, body)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"provider": body})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	projectPath := "/home/brokeruser/src/web-app/.scion"
	require.NoError(t, ensureProviderPath(context.Background(), &HubContext{
		Client: client, ProjectID: projectID, BrokerID: "broker-1", ProjectPath: projectPath,
	}))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, added, 1)
	assert.Equal(t, "broker-1", added[0]["brokerId"])
	assert.Equal(t, projectPath, added[0]["localPath"])
}

type providerPathHub struct {
	mu        sync.Mutex
	project   *hubclient.Project
	getStatus int
	providers []hubclient.ProjectProvider
	added     []hubclient.AddProviderRequest
}

func newProviderPathHub(t *testing.T, project *hubclient.Project, providers []hubclient.ProjectProvider) (*providerPathHub, *httptest.Server) {
	t.Helper()
	h := &providerPathHub{
		project:   project,
		providers: providers,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		case h.project != nil && r.URL.Path == "/api/v1/projects/"+h.project.ID && r.Method == http.MethodGet:
			if h.getStatus != 0 {
				w.WriteHeader(h.getStatus)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]string{"code": "error", "message": "project lookup failed"}})
				return
			}
			_ = json.NewEncoder(w).Encode(h.project)
		case h.project != nil && r.URL.Path == "/api/v1/projects/"+h.project.ID+"/providers" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(hubclient.ListProvidersResponse{Providers: h.providers})
		case h.project != nil && r.URL.Path == "/api/v1/projects/"+h.project.ID+"/providers" && r.Method == http.MethodPost:
			var req hubclient.AddProviderRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				assert.NoError(t, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			h.added = append(h.added, req)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(hubclient.AddProviderResponse{
				Provider: &hubclient.ProjectProvider{BrokerID: req.BrokerID, LocalPath: req.LocalPath},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return h, srv
}

func TestEnsureProviderPath_GlobalDirLinkedToNonGlobalProject_OmitsLocalPath(t *testing.T) {
	home := clearHubCredentialEnv(t)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	cases := []struct {
		name        string
		projectPath string
		isGlobal    bool
	}{
		{name: "global dir with IsGlobal=true", projectPath: globalDir, isGlobal: true},
		{name: "global dir with IsGlobal=false", projectPath: globalDir, isGlobal: false},
		{name: "home dir containing global .scion", projectPath: home, isGlobal: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub, srv := newProviderPathHub(t, &hubclient.Project{
				ID:   "p-web",
				Name: "web-app",
				Slug: "web-app",
			}, nil)
			client, err := hubclient.New(srv.URL)
			require.NoError(t, err)

			err = ensureProviderPath(context.Background(), &HubContext{
				Client:      client,
				ProjectID:   "p-web",
				BrokerID:    "broker-1",
				ProjectPath: tc.projectPath,
				IsGlobal:    tc.isGlobal,
			})
			require.NoError(t, err)

			hub.mu.Lock()
			defer hub.mu.Unlock()
			require.Equal(t, []hubclient.AddProviderRequest{{BrokerID: "broker-1", LocalPath: ""}}, hub.added,
				"global directory must not be registered as localPath for a non-global project")
		})
	}
}

func TestEnsureProviderPath_GlobalDirLinkedToGlobalProject_SendsGlobalPath(t *testing.T) {
	home := clearHubCredentialEnv(t)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	hub, srv := newProviderPathHub(t, &hubclient.Project{
		ID:   "p-global",
		Name: "Global",
		Slug: "global",
	}, nil)
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	err = ensureProviderPath(context.Background(), &HubContext{
		Client:      client,
		ProjectID:   "p-global",
		BrokerID:    "broker-1",
		ProjectPath: globalDir,
		IsGlobal:    true,
	})
	require.NoError(t, err)

	hub.mu.Lock()
	defer hub.mu.Unlock()
	require.Equal(t, []hubclient.AddProviderRequest{{BrokerID: "broker-1", LocalPath: globalDir}}, hub.added)
}

func TestEnsureProviderPath_GlobalDirLinkedToNonGlobalProject_AlreadyEmptyIsNoop(t *testing.T) {
	home := clearHubCredentialEnv(t)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	hub, srv := newProviderPathHub(t, &hubclient.Project{
		ID:   "p-web",
		Name: "web-app",
		Slug: "web-app",
	}, []hubclient.ProjectProvider{
		{BrokerID: "broker-1", LocalPath: ""},
	})
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	err = ensureProviderPath(context.Background(), &HubContext{
		Client:      client,
		ProjectID:   "p-web",
		BrokerID:    "broker-1",
		ProjectPath: globalDir,
		IsGlobal:    true,
	})
	require.NoError(t, err)

	hub.mu.Lock()
	defer hub.mu.Unlock()
	assert.Empty(t, hub.added)
}

func TestEnsureProviderPath_GlobalDirLinkedToNonGlobalProject_ClearsStaleGlobalPath(t *testing.T) {
	home := clearHubCredentialEnv(t)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	hub, srv := newProviderPathHub(t, &hubclient.Project{
		ID:   "p-web",
		Name: "web-app",
		Slug: "web-app",
	}, []hubclient.ProjectProvider{
		{BrokerID: "broker-1", LocalPath: globalDir},
	})
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	err = ensureProviderPath(context.Background(), &HubContext{
		Client:      client,
		ProjectID:   "p-web",
		BrokerID:    "broker-1",
		ProjectPath: globalDir,
		IsGlobal:    true,
	})
	require.NoError(t, err)

	hub.mu.Lock()
	defer hub.mu.Unlock()
	require.Equal(t, []hubclient.AddProviderRequest{{BrokerID: "broker-1", LocalPath: ""}}, hub.added,
		"stale global-dir localPath should be replaced with an empty localPath request")
}

func TestEnsureProviderPath_GlobalDirProjectLookupFails_FailsClosed(t *testing.T) {
	home := clearHubCredentialEnv(t)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	hub, srv := newProviderPathHub(t, &hubclient.Project{
		ID:   "p-web",
		Name: "web-app",
		Slug: "web-app",
	}, nil)
	hub.getStatus = http.StatusInternalServerError

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	err = ensureProviderPath(context.Background(), &HubContext{
		Client:      client,
		ProjectID:   "p-web",
		BrokerID:    "broker-1",
		ProjectPath: globalDir,
		IsGlobal:    true,
	})
	require.Error(t, err)

	hub.mu.Lock()
	defer hub.mu.Unlock()
	assert.Empty(t, hub.added, "must not register provider path when project lookup fails")
}

type nilProjectClient struct {
	hubclient.Client
}

func (nilProjectClient) Projects() hubclient.ProjectService {
	return nilProjectService{}
}

type nilProjectService struct {
	hubclient.ProjectService
}

func (nilProjectService) Get(context.Context, string) (*hubclient.Project, error) {
	return nil, nil
}

func TestEnsureProviderPath_GlobalDirProjectLookupReturnsNil_FailsClosed(t *testing.T) {
	home := clearHubCredentialEnv(t)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))

	err := ensureProviderPath(context.Background(), &HubContext{
		Client:      nilProjectClient{},
		ProjectID:   "p-web",
		BrokerID:    "broker-1",
		ProjectPath: globalDir,
		IsGlobal:    true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "project is nil")
}

func TestEnsureHubReady_GlobalSettingsLinkedToNonGlobalProject_OmitsProviderLocalPath(t *testing.T) {
	home := clearHubCredentialEnv(t)
	t.Setenv("SCION_HUB_PROJECT_ID", "")
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(
		"schema_version: \"1\"\nhub:\n  enabled: true\n  linked: true\n  project_id: \"p-web\"\nserver:\n  broker:\n    broker_id: \"broker-1\"\n"), 0o644))

	t.Chdir(home)

	hub, srv := newProviderPathHub(t, &hubclient.Project{
		ID:   "p-web",
		Name: "web-app",
		Slug: "web-app",
	}, nil)
	withPromptIO(t, strings.NewReader(""), false)

	hubCtx, err := EnsureHubReady("", EnsureHubReadyOptions{EndpointOverride: srv.URL})
	require.NoError(t, err)
	assert.Equal(t, "p-web", hubCtx.ProjectID)
	assert.Equal(t, globalDir, hubCtx.ProjectPath)

	hub.mu.Lock()
	defer hub.mu.Unlock()
	require.Equal(t, []hubclient.AddProviderRequest{{BrokerID: "broker-1", LocalPath: ""}}, hub.added,
		"EnsureHubReady must not register ~/.scion as localPath for a non-global project linked from global settings")
}
