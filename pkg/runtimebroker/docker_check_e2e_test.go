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

//go:build !no_sqlite && !windows

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Hub, broker, manager and runtime use their production request paths.
// The only container engine available to either server is a local fixture.
func TestDockerCheckHTTP(t *testing.T) {
	t.Run("managed", func(t *testing.T) { testDockerCheckHTTP(t, false) })
	t.Run("linked", func(t *testing.T) { testDockerCheckHTTP(t, true) })
}

func testDockerCheckHTTP(t *testing.T, linked bool) {
	testutil.ScrubHubEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(dir, "disabled.sock"))
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("FIXTURE", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	image, id := "sha256:"+strings.Repeat("a", 64), strings.Repeat("b", 64)
	t.Setenv("CID", id)
	t.Setenv("IMAGE", image)
	cli := filepath.Join(dir, "docker")
	require.NoError(t, os.WriteFile(cli, []byte(checkDockerCLI), 0700))

	ctx := t.Context()
	local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: dir, Bucket: "objects"})
	require.NoError(t, err)
	hc := &store.HarnessConfig{ID: uuid.NewString(), Name: "check", Slug: "check", Harness: "pi", Scope: store.HarnessConfigScopeGlobal,
		Status: store.HarnessConfigStatusActive, StoragePath: "check", Config: &store.HarnessConfigData{}}
	hcDir := local.ObjectFSPath(hc.StoragePath)
	require.NoError(t, os.MkdirAll(hcDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(hcDir, "config.yaml"), []byte("harness: pi\n"), 0600))
	hc.ContentHash, err = hubCompatibleContentHash(hcDir)
	require.NoError(t, err)
	writeHomeSettings(t, `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
  checks:
    runtime: docker
    default_harness_config: check
    docker_check: {image_id: `+image+`, harness_config_hash: `+hc.ContentHash+"}\n")
	db, err := entc.OpenSQLite("file:"+uuid.NewString()+"?mode=memory&cache=shared", entc.PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	require.NoError(t, entc.AutoMigrate(ctx, db))
	st := entadapter.NewCompositeStore(db)
	t.Cleanup(func() { _ = st.Close() })
	cfg := hub.DefaultServerConfig()
	cfg.DevAuthToken, err = apiclient.GenerateDevToken()
	require.NoError(t, err)
	cfg.Workstation = true
	cfg.DisableCloudLogQuery = true
	cfg.DevUserConfig = hub.DevUserConfig{Username: "dev", DisplayName: "Development User", Email: "dev@localhost"}
	srv, err := hub.New(cfg, st)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	_, err = st.UpsertHubSetting(ctx, "experiments", json.RawMessage(`{"overrides":{"broker.docker_check":true}}`), "test", -1, "managed")
	require.NoError(t, err)
	ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	srv.SetOperationalSettings(ops)
	srv.SetStorage(local)
	h := httptest.NewServer(srv.Handler())
	t.Cleanup(h.Close)
	client, err := hubclient.New(h.URL, hubclient.WithDevToken(cfg.DevAuthToken))
	require.NoError(t, err)

	bcfg := testServerConfig()
	bcfg.BrokerID = uuid.NewString()
	bcfg.WorkstationMode = true
	rt := &runtime.DockerRuntime{Command: cli}
	broker := New(bcfg, agent.NewManager(rt), rt, config.RuntimeBuildRecord{Present: true, EntryName: "docker"})
	broker.hubConnections["local"] = &HubConnection{Name: "local", IsColocated: true, HubEndpoint: h.URL, HubClient: client, LocalStorage: local, Hydrator: newTestHydrator(t)}
	broker.startDurationBackstopSweep(ctx)
	t.Cleanup(func() { _ = broker.Shutdown(context.Background()) })
	var wrongRun atomic.Bool
	var creates atomic.Int32
	handler := broker.Handler()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		create := r.Method == http.MethodPost && r.URL.Path == "/api/v1/agents"
		if create {
			creates.Add(1)
		}
		if !wrongRun.Load() || !create {
			handler.ServeHTTP(w, r)
			return
		}
		// A broker that accepted the launch but lost its identity reply.
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != http.StatusCreated {
			w.WriteHeader(rec.Code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(`{"agent":{"runId":"prior"}}`))
	}))
	t.Cleanup(b.Close)
	br := &store.RuntimeBroker{ID: bcfg.BrokerID, Slug: "broker", Name: "broker", Endpoint: b.URL, Status: store.BrokerStatusOnline,
		Profiles:     []store.BrokerProfile{{Name: "checks", Type: "docker", Available: true}},
		Capabilities: &store.BrokerCapabilities{EmptyPerAgentWorkspace: true}}
	require.NoError(t, st.CreateRuntimeBroker(ctx, br))
	p := &store.Project{ID: uuid.NewString(), Name: "fixture", Slug: "fixture", OwnerID: hub.DevUserID, DefaultRuntimeBrokerID: br.ID,
		Labels: map[string]string{store.LabelWorkspaceMode: string(store.SharingModeEmptyPerAgent)}}
	p.Annotations = map[string]string{"scion.io/default-template": "unavailable"}
	require.NoError(t, st.CreateProject(ctx, p))
	provider := &store.ProjectProvider{ProjectID: p.ID, BrokerID: br.ID, BrokerName: br.Name, Status: store.BrokerStatusOnline}
	projectDir, ok := config.ConfinedProjectConfigRoot(p.Slug, p.ID)
	require.True(t, ok)
	if linked {
		projectDir = filepath.Join(dir, "linked")
		provider.LocalPath = projectDir
		require.NoError(t, os.MkdirAll(filepath.Join(projectDir, ".scion"), 0700))
	}
	markers := filepath.Join(projectDir, ".scion", "launch-markers")
	require.NoError(t, st.AddProjectProvider(ctx, provider))
	require.NoError(t, st.CreateHarnessConfig(ctx, hc))
	srv.SetEmbeddedBrokerID(br.ID)
	disp := hub.NewHTTPAgentDispatcher(st, false, nil)
	disp.SetHubEndpoint(h.URL)
	disp.SetDispatchExperimentsProvider(func() []string { return []string{experiments.DockerCheck} })
	srv.SetDispatcher(disp)
	do := func(method, route string, payload any, want int) []byte {
		t.Helper()
		var buf bytes.Buffer
		if payload != nil {
			require.NoError(t, json.NewEncoder(&buf).Encode(payload))
		}
		r := httptest.NewRequest(method, "/api/v1/"+route, &buf)
		r.Header.Set("Authorization", "Bearer "+cfg.DevAuthToken)
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		require.Equal(t, want, rec.Code, "%s %s", method, route)
		return rec.Body.Bytes()
	}
	launch := func(name string, want int) {
		t.Helper()
		body := do(http.MethodPost, "projects/"+p.ID+"/agents", hub.CreateAgentRequest{Name: name, DockerCheck: true,
			Profile: "checks", RuntimeBrokerID: br.ID, HarnessConfig: "check", AgentRole: "readonly", MessageMode: "owner",
			Config: &api.ScionConfig{Image: image, MaxDuration: "2m"}}, want)
		require.NotContains(t, string(body), id)
		assert.NoDirExists(t, markers)
	}
	create := func(name string, want int) *store.Agent {
		t.Helper()
		launch(name, want)
		a, err := st.GetAgentBySlug(ctx, p.ID, name)
		require.NoError(t, err)
		return a
	}
	a := create("probe", http.StatusCreated)
	path := "agents/" + a.ID
	get := func() *hub.AgentWithCapabilities {
		t.Helper()
		var got hub.AgentWithCapabilities
		require.NoError(t, json.Unmarshal(do(http.MethodGet, path, nil, http.StatusOK), &got))
		return &got
	}
	running := get()
	require.NotNil(t, running.EffectiveConfig)
	require.NotNil(t, running.EffectiveConfig.DockerCheck)
	require.Equal(t, id, running.EffectiveConfig.DockerCheck.ContainerID)
	require.Empty(t, a.RuntimeState)
	require.Empty(t, running.RuntimeState)
	for _, route := range []string{"agents", "projects/" + p.ID + "/agents"} {
		listed := string(do(http.MethodGet, route, nil, http.StatusOK))
		require.Contains(t, listed, a.ID)
		require.NotContains(t, listed, id)
	}
	require.Equal(t, a.RunID, running.EffectiveConfig.DockerCheck.RunID)
	require.Empty(t, a.Template)
	require.Empty(t, a.AppliedConfig.TemplateID)
	require.Empty(t, a.AppliedConfig.Model)
	require.Empty(t, a.AppliedConfig.Env)
	require.False(t, a.AppliedConfig.NoAuth)
	require.True(t, a.AppliedConfig.InlineConfig.IsDockerCheckConfig())
	for _, route := range []string{path, "projects/" + p.ID + "/agents/" + a.Slug} {
		for _, tc := range []struct {
			method, suffix string
			body           any
			want           int
		}{
			{http.MethodPatch, "", map[string]string{"name": "replacement"}, http.StatusConflict},
			{http.MethodPatch, "/labels", hub.PatchAgentLabelsRequest{Set: map[string]string{"test": "value"}}, http.StatusConflict},
			{http.MethodPost, "/" + api.AgentActionSetMessageMode, hub.SetMessageModeRequest{Mode: "project"}, http.StatusConflict},
			{http.MethodPost, "/reset-auth", nil, http.StatusConflict},
			{http.MethodPost, "/exec", map[string]any{"command": []string{"unused"}}, http.StatusConflict},
			// Every message path answers a check with the shared 422 refusal.
			{http.MethodPost, "/message", map[string]string{"message": "fixture"}, http.StatusUnprocessableEntity},
		} {
			resp := do(tc.method, route+tc.suffix, tc.body, tc.want)
			require.Contains(t, string(resp), "Docker check")
		}
	}
	do(http.MethodGet, path+"/pty", nil, http.StatusConflict)
	do(http.MethodPost, path+"/reset-auth", map[string]bool{"reissue_scopes": true}, http.StatusConflict)
	do(http.MethodPost, path+"/ports", map[string]int{"port": 8181}, http.StatusForbidden)
	require.Contains(t, string(do(http.MethodPost, path+"/keys", map[string]string{"keys": "fixture"}, http.StatusUnprocessableEntity)), "keys_unsupported")
	require.Contains(t, string(do(http.MethodGet, path+"/logs", nil, http.StatusNotImplemented)), "runtime_logs_unsupported")
	workspace := path + "/workspace"
	require.Contains(t, string(do(http.MethodGet, workspace, nil, http.StatusConflict)), "Docker checks")
	files := []transfer.FileInfo{{Path: "data"}}
	for _, tc := range []struct {
		action string
		body   any
	}{
		{"sync-from", hub.SyncFromRequest{}},
		{"sync-to", hub.SyncToRequest{Files: files}},
		{"sync-to/finalize", hub.SyncToFinalizeRequest{Manifest: &transfer.Manifest{Files: files}}},
	} {
		resp := do(http.MethodPost, workspace+"/"+tc.action, tc.body, http.StatusConflict)
		require.Contains(t, string(resp), "Docker checks")
	}
	require.Equal(t, int32(1), creates.Load())
	require.NoDirExists(t, filepath.Join(os.Getenv("HOME"), ".scion", "projects", p.Slug))
	do(http.MethodPost, path+"/stop", nil, http.StatusOK)
	stopped := get()
	require.NotEqual(t, "running", stopped.Phase)
	require.Empty(t, stopped.RuntimeState)
	require.NotContains(t, string(do(http.MethodGet, path, nil, http.StatusOK)), id)
	if stopped.EffectiveConfig != nil {
		require.Nil(t, stopped.EffectiveConfig.DockerCheck)
	}
	do(http.MethodDelete, path, nil, http.StatusNoContent)
	require.NoFileExists(t, filepath.Join(dir, "state"))
	// A check has no project files to clean up, even if Docker refuses
	// to create its container and a previous owner's files share its name.
	keep := filepath.Join(projectDir, ".scion", "agents", "failed", "keep")
	require.NoError(t, os.MkdirAll(filepath.Dir(keep), 0700))
	require.NoError(t, os.WriteFile(keep, []byte("previous"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "refuse"), nil, 0600))
	launch("failed", http.StatusBadGateway)
	require.FileExists(t, filepath.Join(dir, "refused"))
	data, err := os.ReadFile(keep)
	require.NoError(t, err)
	require.Equal(t, "previous", string(data))
	require.NoError(t, os.Remove(filepath.Join(dir, "refuse")))

	wrongRun.Store(true)
	pending := create("unconfirmed", http.StatusGatewayTimeout)
	require.Nil(t, pending.EffectiveConfig)
	require.Contains(t, pending.Message, "did not confirm the Docker check identity")
	require.NotEmpty(t, pending.StartClaimID)
	require.FileExists(t, filepath.Join(dir, "state"))
	// The unconfirmed run must stay addressable even if someone tries
	// the second pass of the ordinary environment-gathering flow.
	for _, route := range []string{"agents/" + pending.ID + "/env", "projects/" + p.ID + "/agents/" + pending.Slug + "/env"} {
		resp := do(http.MethodPost, route, hub.SubmitEnvRequest{Env: map[string]string{"FIXTURE": "test"}}, http.StatusConflict)
		require.Contains(t, string(resp), "Docker checks")
		after, err := st.GetAgent(ctx, pending.ID)
		require.NoError(t, err)
		require.Equal(t, pending.RunID, after.RunID)
		require.Equal(t, pending.StartClaimID, after.StartClaimID)
		require.Equal(t, int32(3), creates.Load(), "environment submission reached the broker")
		require.Nil(t, after.EffectiveConfig)
		require.FileExists(t, filepath.Join(dir, "state"))
	}
}

// Fake only the CLI boundary, with no fallback to a real engine.
const checkDockerCLI = `#!/bin/sh
set -eu
cd "$FIXTURE"
printf '%s\n' "$1" >> calls
case "$1" in
  create)
    test ! -e state
    if test -f refuse; then : > refused; exit 1; fi
    shift
    : > labels
    while test "$#" -gt 1; do
      case "$1" in
        --name) shift; printf '%s' "$1" > name ;;
        --label) shift; printf '%s\n' "$1" >> labels ;;
        --volume*|--mount*|--privileged*) exit 1 ;;
      esac
      shift
    done
    test "$1" = "$IMAGE"
    echo created > state; echo "$CID" ;;
  inspect)
    test -f state
    test "$2" = --type=container && test "$3" = "$CID" || exit 1
    running=false
    if test "$(cat state)" = running; then running=true; fi
    labels=$(sed 's/^\([^=]*\)=\(.*\)$/"\1":"\2"/' labels | paste -sd, -)
    cat <<EOF
[{"Id":"$CID","Name":"/$(cat name)","Image":"$IMAGE","Path":"/check",
 "State":{"Status":"$(cat state)","Running":$running},
 "Config":{"User":"1000:1000","WorkingDir":"/tmp","OpenStdin":true,"Env":["HOME=/tmp"],
 "Labels":{$labels},"Healthcheck":{"Test":["NONE"]}},
 "HostConfig":{"ReadonlyRootfs":true,"NetworkMode":"none","IpcMode":"private","CapDrop":["ALL"],
 "SecurityOpt":["no-new-privileges"],"Tmpfs":{"/tmp":"rw,noexec,nosuid,nodev,size=32m,mode=1777"},
 "Memory":536870912,"MemorySwap":536870912,"NanoCpus":500000000,"PidsLimit":48,
 "LogConfig":{"Type":"none"},"RestartPolicy":{"Name":"no"}}}]
EOF
    ;;
  ps)
    test -f state || exit 0
    status="Up 1 second"
    if test "$(cat state)" != running; then status="Exited (0)"; fi
    printf '{"ID":"%s","Names":"%s","Image":"%s","Status":"%s","Labels":"%s"}\n' "$CID" "$(cat name)" "$IMAGE" "$status" "$(paste -sd, labels)" ;;
  start) test "$2" = "$CID"; echo running > state ;;
  stop|rm)
    for last do :; done
    test "$last" = "$CID"
    if test "$1" = stop; then echo exited > state; else rm state; fi ;;
  *) exit 1 ;;
esac
`
