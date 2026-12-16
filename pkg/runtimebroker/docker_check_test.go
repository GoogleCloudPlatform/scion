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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The same projection feeds check admission and ordinary starts. Dropping
// Hub capabilities would change the broker's version-skew checks.
func TestDockerCheckCreateInputsPreserveHubCapabilities(t *testing.T) {
	for _, check := range []bool{false, true} {
		req := CreateAgentRequest{
			Config:          &CreateAgentConfig{DockerCheck: check},
			HubVersion:      "test-build",
			HubCapabilities: []string{api.HubCapEnvClassifications, api.HubCapGitTokenRemote},
		}
		in := req.createInputs()
		require.Equal(t, req.HubVersion, in.HubVersion)
		require.Equal(t, req.HubCapabilities, in.HubCapabilities)
	}
}

func TestDockerCheckHasNoInteractiveEndpoints(t *testing.T) {
	for _, name := range []string{"single", "duplicate"} {
		t.Run(name, func(t *testing.T) {
			s, mgr, _, _, _, _, _, _, _, _ := newMultiRuntimeSameNameFixture(t)
			mgr.agents[0].Labels[runtime.LabelDockerCheck] = "instance"
			if name == "duplicate" {
				first := mgr.agents[0]
				first.Labels = map[string]string{"scion.name": "dev", "scion.project_id": "proj-a"}
				mgr.agents = append([]api.AgentInfo{first}, mgr.agents...)
			}
			for _, tc := range []struct {
				action, body string
				want         int
			}{
				{"logs", "", http.StatusNotImplemented},
				{"start", `{}`, http.StatusBadRequest},
				{"start", `{"projectSlug":"proj-a"}`, http.StatusBadRequest},
				{"start", `{"projectPath":"project"}`, http.StatusBadRequest},
				{"restart", `{}`, http.StatusBadRequest},
				{"exec", `{"command":["unused"]}`, http.StatusBadRequest},
				{"message", `{"message":"fixture"}`, http.StatusBadRequest},
				{"reset-auth", `{"token":"unused"}`, http.StatusBadRequest},
			} {
				method := http.MethodPost
				if tc.body == "" {
					method = http.MethodGet
				}
				w := httptest.NewRecorder()
				req := httptest.NewRequest(method, "/api/v1/agents/dev/"+tc.action+"?projectId=proj-a", strings.NewReader(tc.body))
				s.Handler().ServeHTTP(w, req)
				if w.Code != tc.want || tc.want == http.StatusBadRequest && !strings.Contains(w.Body.String(), "Docker checks") {
					t.Fatalf("%s: status %d: %s", tc.action, w.Code, w.Body.String())
				}
			}
			if mgr.msgCalls.Load() != 0 {
				t.Fatal("interactive message delivered")
			}
			if got, err := s.LookupAgent(t.Context(), "dev", "proj-a"); err == nil || got != nil {
				t.Fatal("check available for PTY attach")
			}
			if id, err := s.LookupContainerID(t.Context(), "dev", "proj-a"); err != nil || id != "cid-def-a" {
				t.Fatal("lifecycle lookup failed")
			}
		})
	}
}

func TestDockerCheckDeleteRuntimeOnly(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		s, mgr, _, _, _, _, _, project, _, _ := newMultiRuntimeSameNameFixture(t)
		check := mgr.agents[0]
		check.RunID = "run"
		check.Labels[runtime.LabelDockerCheck] = "instance"
		check.Labels[api.LabelAgentID] = "check-id"
		plain := check
		plain.Labels = map[string]string{"scion.name": "dev", "scion.project_id": "proj-a"}
		if duplicate {
			mgr.agents = []api.AgentInfo{plain, check}
		} else {
			check.ProjectPath = ""
			mgr.agents = []api.AgentInfo{check}
		}
		// Include both a real project hint and the ordinary destructive
		// defaults. A check has no files, even on a capture-enabled project.
		url := "/api/v1/agents/dev?projectId=proj-a&agentId=check-id&deleteFiles=true&removeBranch=true&softDelete=true&captureHold=true&projectPath=" + project
		for _, run := range []string{"run-old", "run"} {
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodDelete, url+"&runId="+run, nil))
			if run != "run" {
				assertDeleteRunMismatch(t, w, "run")
				require.Zero(t, mgr.DeleteCalls())
				continue
			}
			require.Equal(t, http.StatusNoContent, w.Code)
			require.Equal(t, 1, mgr.DeleteCalls())
			require.Equal(t, "cid-def-a", mgr.LastDeleteContainerID())
			require.Empty(t, mgr.LastDeleteProjectPath())
			require.False(t, mgr.LastDeleteFiles())
			mgr.mu.Lock()
			branch := mgr.lastDeleteRemoveBranch
			mgr.mu.Unlock()
			require.False(t, branch)
			require.DirExists(t, config.GetAgentHomePath(project, "dev"))
		}
	}
}

func TestDockerCheckWorkspace(t *testing.T) {
	cfg := testServerConfig()
	cfg.WorktreeBase = t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(cfg.WorktreeBase, "dev"), 0700))
	plain := api.AgentInfo{Name: "dev", Slug: "check-dev", ContainerID: "cid"}
	check := plain
	check.Labels = map[string]string{runtime.LabelDockerCheck: "instance"}
	mgr := &mockAgentManager{}
	rt := &runtime.MockRuntime{
		NameFunc: func() string { return "docker" },
		GetWorkspacePathFunc: func(context.Context, string) (string, error) {
			t.Error("looked up mounts for a Docker check")
			return "", nil
		},
	}
	s := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	for _, entries := range [][]api.AgentInfo{{check}, {plain, check}} {
		mgr.agents = entries
		for _, target := range []string{"dev", "DEV", "check-dev", "cid"} {
			path, err := s.getAgentWorkspacePath(t.Context(), target)
			require.ErrorIs(t, err, ErrAgentNotFound)
			require.Empty(t, path)
		}
	}
}

func TestDockerCheckLookupConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, action, previous string
		peerID, peerRun        string
		want                   int
	}{
		{"start", "start", "", "ordinary", "current", http.StatusBadRequest},
		{"duplicate view", "start", "", "cid-def-a", "current", http.StatusBadRequest},
		{"restart", "restart", "", "ordinary", "current", http.StatusBadRequest},
		{"same-run duplicates", "restart", "current", "ordinary", "current", http.StatusBadRequest},
		{"other candidate", "restart", "other", "ordinary", "other", http.StatusBadRequest},
		{"other run", "restart", "old", "", "", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv, mgr, _, _, _, _, _, _, _, _ := newMultiRuntimeSameNameFixture(t)
			mgr.agents[0].RunID = "current"
			if tc.peerID != "" {
				other := mgr.agents[0]
				other.ID, other.ContainerID, other.RunID = tc.peerID, tc.peerID, tc.peerRun
				other.Labels = map[string]string{"scion.name": "dev", "scion.project_id": "proj-a"}
				mgr.agents = append([]api.AgentInfo{other}, mgr.agents...)
			}
			mgr.agents[len(mgr.agents)-1].Labels[runtime.LabelDockerCheck] = "check"
			reads := 0
			srv.loadSettings = func(string) (*config.VersionedSettings, []string, error) {
				reads++
				return nil, nil, nil
			}
			path := "/api/v1/agents/dev/" + tc.action + "?projectId=proj-a"
			request := map[string]string{"projectSlug": "proj-a"}
			if tc.previous != "" {
				request["previousRunId"] = tc.previous
			}
			raw, err := json.Marshal(request)
			require.NoError(t, err)
			status, body := postJSON(t, srv, path, string(raw))
			require.Equal(t, tc.want, status)
			if tc.want == http.StatusConflict {
				require.Contains(t, body, "current")
			} else {
				require.Contains(t, body, "Docker checks")
			}
			require.Zero(t, reads, "refuse before start-context resolution")
			require.Zero(t, mgr.StartCalls())
			require.Zero(t, mgr.StopCalls())
		})
	}
}

func TestDockerCheckForcedSettingsFailure(t *testing.T) {
	writeHomeSettings(t, `schema_version: "1"
active_profile: local
profiles:
  local:
    runtime: docker
  checks:
    runtime: docker
    docker_check: {image_id: pinned, harness_config_hash: pinned}
`)
	srv, _, project, _ := newSyncStartTestServer(t)
	for _, forced := range []string{"docker", ""} {
		srv.config.ForceRuntime = forced
		mode := profileLenient
		if forced != "" {
			mode = profileCreate
		}
		for _, failure := range []error{nil, os.ErrPermission} {
			srv.loadSettings = func(string) (*config.VersionedSettings, []string, error) { return nil, nil, failure }
			for _, tc := range []struct {
				profile string
				block   bool
			}{{"local", false}, {"checks", true}, {"", true}} {
				res, err := srv.resolveManagerForOptsStrict(api.StartOptions{ProjectPath: project, Profile: tc.profile}, mode)
				require.NoError(t, err)
				require.Equal(t, tc.block, res.checkProfile, "profile %q with failure %v", tc.profile, failure)
				_, refusal := srv.dockerCheckStart(startContextInputs{}, res)
				require.Equal(t, tc.block, refusal != nil)
			}
		}
	}
}

func TestDockerCheckEarlyRefusal(t *testing.T) {
	srv, _, projectPath, _ := newSyncStartTestServer(t)
	srv.config.WorkstationMode = true
	srv.config.ForceRuntime = "docker"
	srv.config.BrokerID = uuid.NewString()
	srv.durationBackstop = &durationBackstopSweeper{}
	writeHomeSettings(t, `schema_version: "1"
active_profile: checks
runtimes:
  docker:
    type: docker
profiles:
  checks:
    runtime: docker
    docker_check: {image_id: pinned, harness_config_hash: pinned}
`)
	key := launchKey{Slug: "same-name"}
	previous, cancelled, _ := holdRecord(t, srv, key, "previous")
	calls := buildStartContextProbe(t, key.Slug, nil)
	for _, tc := range []struct {
		name, profile      string
		requested, enabled bool
		want               int
	}{
		{"disabled", "checks", true, false, http.StatusPreconditionFailed},
		{"forced", "checks", true, true, http.StatusBadRequest},
		{"ordinary", "checks", false, false, http.StatusBadRequest},
		{"implicit", "", false, false, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &CreateAgentConfig{Profile: tc.profile, DockerCheck: tc.requested}
			if tc.enabled {
				c.HubAgentDefaults = &api.HubAgentDefaults{Experiments: []string{experiments.DockerCheck}}
			}
			req := CreateAgentRequest{ID: uuid.NewString(), RequestID: uuid.NewString(), Name: key.Slug, ProjectPath: projectPath, Config: c}
			data, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			code, body := postJSON(t, srv, "/api/v1/agents", string(data))
			if code != tc.want || !strings.Contains(body, "Docker") {
				t.Fatalf("unexpected admission response: %d", code)
			}
			if calls.Load() != 0 || registryRecord(srv, key) != previous || cancelled.Load() {
				t.Fatal("refused create reached launch preparation or displaced an existing launch")
			}
			if _, err := os.Lstat(projectPath); !os.IsNotExist(err) {
				t.Fatal("refusal created project state")
			}
		})
	}
	for _, profile := range []string{"checks", ""} {
		res, err := srv.resolveManagerForOptsStrict(api.StartOptions{ProjectPath: projectPath, Profile: profile}, profileCreate)
		if err != nil || !res.checkProfile {
			t.Fatalf("forced runtime lost check designation for %q", profile)
		}
	}
}

func TestDockerCheckProjectSelection(t *testing.T) {
	for _, tc := range []struct {
		global, project string
		allowed         bool
	}{
		{"checks", "local", true},
		{"local", "checks", false},
	} {
		t.Run(tc.project, func(t *testing.T) {
			writeHomeSettings(t, `schema_version: "1"
active_profile: `+tc.global+`
runtimes:
  docker:
    type: docker
profiles:
  local:
    runtime: docker
  checks:
    runtime: docker
    docker_check: {image_id: pinned, harness_config_hash: pinned}
`)
			srv, mgr, _, _ := newSyncStartTestServer(t)
			srv.config.WorkstationMode = true
			root := filepath.Join(os.Getenv("HOME"), ".scion", "projects", "fixture")
			dir := filepath.Join(root, ".scion")
			require.NoError(t, os.MkdirAll(dir, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: "+tc.project+"\n"), 0600))
			req := CreateAgentRequest{ID: uuid.NewString(), RunID: uuid.NewString(), RequestID: uuid.NewString(), ProjectID: uuid.NewString(), ProjectSlug: "fixture", WorkspaceMode: "empty-per-agent", Name: "same-name", Config: &CreateAgentConfig{}}
			payload, err := json.Marshal(req)
			require.NoError(t, err)
			if tc.allowed {
				mgr.starts <- func(_ context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
					require.Equal(t, root, opts.ProjectPath)
					return &api.AgentInfo{Name: req.Name, ID: req.ID, Phase: "running"}, nil
				}
				code, _ := postJSON(t, srv, "/api/v1/agents", string(payload))
				require.Equal(t, http.StatusCreated, code)
				require.Empty(t, mgr.starts)
				return
			}
			key := launchKey{ProjectID: req.ProjectID, Slug: req.Name}
			previous, cancelled, _ := holdRecord(t, srv, key, "previous")
			calls := buildStartContextProbe(t, key.Slug, nil)
			code, body := postJSON(t, srv, "/api/v1/agents", string(payload))
			require.Equal(t, http.StatusBadRequest, code)
			require.Contains(t, body, "explicit restricted launch")
			require.Zero(t, calls.Load())
			require.Same(t, previous, registryRecord(srv, key))
			require.False(t, cancelled.Load())
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, "settings.yaml", entries[0].Name())
		})
	}
}

func TestDockerCheckLocalPin(t *testing.T) {
	image, hash := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	writeHomeSettings(t, `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  checks:
    runtime: docker
    default_harness_config: check
    docker_check: {image_id: `+image+`, harness_config_hash: `+hash+"}\n")
	srv, _, _, _ := newSyncStartTestServer(t)
	srv.config.BrokerID = uuid.NewString()
	srv.config.WorkstationMode = true
	srv.durationBackstop = &durationBackstopSweeper{}
	srv.runtime = runtime.NewDockerRuntime()
	local, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir(), Bucket: "local"})
	require.NoError(t, err)
	hc := &hubclient.HarnessConfig{ID: uuid.NewString(), Slug: "check", ContentHash: hash, StoragePath: "check"}
	dir := local.ObjectFSPath(hc.StoragePath)
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("harness: pi\n"), 0600))
	svc := &blobHCService{hc: hc}
	conn := &HubConnection{Name: "local", HubEndpoint: "http://127.0.0.1", LocalStorage: local, Hydrator: newTestHydrator(t), HubClient: &blobHCHubClient{hcs: svc}}
	srv.hubConnections[conn.Name] = conn
	req := CreateAgentRequest{ID: uuid.NewString(), RunID: uuid.NewString(), ProjectID: uuid.NewString(), ProjectSlug: "fixture", Name: "same-name",
		Config: &CreateAgentConfig{DockerCheck: true, AgentRole: "readonly", Profile: "checks", Image: image, HarnessConfig: hc.Slug, HarnessConfigID: hc.ID, HarnessConfigHash: hash,
			HubAgentDefaults: &api.HubAgentDefaults{Experiments: []string{experiments.DockerCheck}}},
		InlineConfig: &api.ScionConfig{Image: image, MaxDuration: "2m"}}
	key := launchKey{ProjectID: req.ProjectID, Slug: req.Name}
	previous, cancelled, _ := holdRecord(t, srv, key, "previous")
	calls := buildStartContextProbe(t, key.Slug, nil)
	for _, reason := range []string{"embedded Hub", "did not match its operator pin", "local pinned harness-config"} {
		if reason == "local pinned harness-config" {
			hc.ContentHash = image
		}
		req.RequestID = uuid.NewString()
		payload, err := json.Marshal(req)
		require.NoError(t, err)
		code, body := postJSON(t, srv, "/api/v1/agents", string(payload))
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, body, reason)
		require.Zero(t, calls.Load())
		require.Same(t, previous, registryRecord(srv, key))
		require.False(t, cancelled.Load())
		require.NoDirExists(t, filepath.Join(os.Getenv("HOME"), ".scion", "projects", "fixture"))
		require.Zero(t, svc.downloads)
		conn.IsColocated = true
	}

	// A pin that changes after admission must still fail at launch. Use a
	// previously resolved directory, as the HTTP handler does.
	hc.ContentHash = hash
	in := req.createInputs()
	in.WorkspaceMode = "empty-per-agent"
	in.HTTPRequest = httptest.NewRequest(http.MethodPost, "/api/v1/agents", nil)
	in.Prehydrated = prehydratedBundle{HarnessConfigDone: true, HarnessConfigPath: dir}
	for _, tc := range []struct {
		colocated bool
		reason    string
	}{
		{false, "requires a colocated"},
		{true, "did not match its operator pin"},
	} {
		conn.IsColocated = tc.colocated
		sc, err := srv.buildStartContext(t.Context(), in)
		require.Nil(t, sc)
		require.ErrorContains(t, err, tc.reason)
		require.NoDirExists(t, filepath.Join(os.Getenv("HOME"), ".scion", "projects", "fixture"))
	}
}

func TestDockerCheckAdmission(t *testing.T) {
	image := "sha256:" + strings.Repeat("a", 64)
	hash := "sha256:" + strings.Repeat("b", 64)
	writeHomeSettings(t, `schema_version: "1"
active_profile: local
runtimes:
  docker:
    type: docker
profiles:
  checks:
    runtime: docker
    default_harness_config: check
    docker_check:
      image_id: `+image+`
      harness_config_hash: `+hash+"\n")
	s := &Server{runtime: runtime.NewDockerRuntime(), config: ServerConfig{BrokerID: uuid.NewString(), WorkstationMode: true}, durationBackstop: &durationBackstopSweeper{}}
	if got, err := s.dockerCheckStart(startContextInputs{}, runtimeResolution{}); got != nil || err != nil {
		t.Fatal("ordinary launch intercepted")
	}
	fresh := func() (startContextInputs, runtimeResolution) {
		in := startContextInputs{Operation: opCreate, RunID: uuid.NewString(), ProjectID: uuid.NewString(), AgentID: uuid.NewString(),
			Config: &CreateAgentConfig{DockerCheck: true, AgentRole: "readonly", Profile: "checks", Image: image, HarnessConfig: "check", HarnessConfigID: uuid.NewString(), HarnessConfigHash: hash,
				HubAgentDefaults: &api.HubAgentDefaults{Experiments: []string{experiments.DockerCheck}}},
			InlineConfig: &api.ScionConfig{Image: image, MaxDuration: "2m"}}
		res := runtimeResolution{checkProfile: true, Runtime: s.runtime, RuntimeType: "docker", Profile: "checks", DispatchEntry: "docker", How: resolutionProfile}
		return in, res
	}
	in, res := fresh()
	got, err := s.dockerCheckStart(in, res)
	if err != nil || got == nil || got.AgentID != in.AgentID || got.BrokerID != s.config.BrokerID || got.HarnessConfigHash != hash {
		t.Fatalf("valid dispatch: %+v, %v", got, err)
	}
	for _, tc := range []struct {
		name   string
		change func(*startContextInputs, *runtimeResolution)
	}{
		{"disabled", func(i *startContextInputs, _ *runtimeResolution) { i.Config.HubAgentDefaults = nil }},
		{"no request", func(i *startContextInputs, _ *runtimeResolution) { i.Config.DockerCheck = false }},
		{"missing role", func(i *startContextInputs, _ *runtimeResolution) { i.Config.AgentRole = "" }},
		{"wrong role", func(i *startContextInputs, _ *runtimeResolution) { i.Config.AgentRole = "baseline" }},
		{"no profile", func(_ *startContextInputs, r *runtimeResolution) { r.checkProfile = false }},
		{"project only", func(i *startContextInputs, r *runtimeResolution) { r.Profile = "project"; i.Config.Profile = r.Profile }},
		{"fallback", func(_ *startContextInputs, r *runtimeResolution) { r.How = resolutionDefaultFallback }},
		{"auxiliary Docker", func(_ *startContextInputs, r *runtimeResolution) { r.Runtime = runtime.NewDockerRuntime() }},
		{"other runtime", func(_ *startContextInputs, r *runtimeResolution) { r.Runtime = nil }},
		{"remote", func(_ *startContextInputs, r *runtimeResolution) { r.Runtime = &runtime.DockerRuntime{Host: "remote"} }},
		{"other image", func(i *startContextInputs, _ *runtimeResolution) { i.Config.Image = hash; i.InlineConfig.Image = hash }},
		{"other harness", func(i *startContextInputs, _ *runtimeResolution) { i.Config.HarnessConfigHash = image }},
		{"missing inline config", func(i *startContextInputs, _ *runtimeResolution) { i.InlineConfig = nil }},
		{"template", func(i *startContextInputs, _ *runtimeResolution) { i.Config.Template = "other" }},
		{"template hash", func(i *startContextInputs, _ *runtimeResolution) { i.Config.TemplateHash = hash }},
		{"template ID", func(i *startContextInputs, _ *runtimeResolution) { i.Config.TemplateID = uuid.NewString() }},
		{"staged template", func(i *startContextInputs, _ *runtimeResolution) { i.Prehydrated.TemplatePath = "other" }},
		{"subsecond", func(i *startContextInputs, _ *runtimeResolution) { i.InlineConfig.MaxDuration = "999ms" }},
		{"no run", func(i *startContextInputs, _ *runtimeResolution) { i.RunID = "" }},
		{"restart", func(i *startContextInputs, _ *runtimeResolution) { i.Operation = "restart" }},
		{"workspace", func(i *startContextInputs, _ *runtimeResolution) { i.Config.Workspace = "/work" }},
		{"extra mount", func(i *startContextInputs, _ *runtimeResolution) {
			i.InlineConfig.Volumes = []api.VolumeMount{{Target: "/work"}}
		}},
		{"extra env", func(i *startContextInputs, _ *runtimeResolution) {
			i.InlineConfig.Env = map[string]string{"UNEXPECTED": "fixture"}
		}},
		{"command", func(i *startContextInputs, _ *runtimeResolution) { i.Config.CommandArgs = []string{"other"} }},
		{"secret", func(i *startContextInputs, _ *runtimeResolution) {
			i.ResolvedSecrets = []api.ResolvedSecret{{Name: "fixture"}}
		}},
		{"unbounded", func(i *startContextInputs, _ *runtimeResolution) { i.InlineConfig.MaxDuration = "0" }},
		{"over an hour", func(i *startContextInputs, _ *runtimeResolution) { i.InlineConfig.MaxDuration = "1h0m1s" }},
		{"metadata", func(i *startContextInputs, _ *runtimeResolution) {
			i.Config.GCPIdentity = &GCPIdentityConfig{MetadataMode: "passthrough"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, res := fresh()
			tc.change(&in, &res)
			if got, err := s.dockerCheckStart(in, res); got != nil || err == nil {
				t.Fatal("incompatible dispatch accepted")
			}
		})
	}
}
