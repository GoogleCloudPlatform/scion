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

//go:build unix

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerlayout"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func installUPGTestFixture(t *testing.T, proven bool) {
	t.Helper()
	euid := os.Geteuid()
	egid := os.Getegid()
	dir := t.TempDir()
	pPath := filepath.Join(dir, "passwd")
	gPath := filepath.Join(dir, "group")

	passwd := fmt.Sprintf("scion:x:%d:%d:Scion:/home/scion:/bin/bash\nroot:x:0:0:root:/root:/bin/bash\n", euid, egid)
	var group string
	if proven {
		group = fmt.Sprintf("scion:x:%d:\nroot:x:0:\n", egid)
	} else {
		group = fmt.Sprintf("shared:x:%d:scion,other\nroot:x:0:\n", egid)
	}
	if err := os.WriteFile(pPath, []byte(passwd), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gPath, []byte(group), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(brokerlayout.SetUPGFilesForTest(pPath, gPath))
}

func newLayoutUpgradeTestServer(t *testing.T, home string) (*Server, *mockManager) {
	t.Helper()
	t.Setenv("HOME", home)
	mgr := &mockManager{}
	rt := &runtime.MockRuntime{NameFunc: func() string { return "mock" }}
	cfg := DefaultServerConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.BrokerAuthEnabled = false
	cfg.BrokerAuthStrictMode = false
	cfg.ForceRuntime = "mock"
	cfg.BrokerID = "test-broker-layout"
	cfg.BrokerName = "test-broker-layout"
	cfg.StateDir = filepath.Join(t.TempDir(), "state")
	srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
	})
	return srv, mgr
}

func dispatchLayoutCreate(t *testing.T, srv *Server, agentName, projID, projSlug string, repairEnabled bool) *httptest.ResponseRecorder {
	t.Helper()
	var exps []string
	if repairEnabled {
		exps = []string{experiments.BrokerLayoutRepair}
	}
	reqBody := CreateAgentRequest{
		Name:          agentName,
		ProjectID:     projID,
		ProjectSlug:   projSlug,
		WorkspaceMode: "shared-plain",
		Config: &CreateAgentConfig{
			HubAgentDefaults: &api.HubAgentDefaults{
				Experiments: exps,
			},
		},
	}
	data, err := json.Marshal(reqBody)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func getHealthzResponse(t *testing.T, srv *Server) HealthResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var hr HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &hr); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	return hr
}

// buildFixtureALayout constructs the 8e6056db retired-marker layout in home.
func buildFixtureALayout(t *testing.T, home, projID, slug string) (globalDir, projDir, cfgDir string) {
	t.Helper()
	globalDir = filepath.Join(home, ".scion")
	m := config.ProjectMarker{ProjectID: projID, ProjectSlug: slug, ProjectName: "Fixture A"}
	projDir = filepath.Join(globalDir, "projects", slug)
	cfgDir = filepath.Join(globalDir, "project-configs", m.DirName(), ".scion")
	for _, d := range []string{
		globalDir,
		filepath.Join(globalDir, "projects"),
		projDir,
		filepath.Join(cfgDir, "agents"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "settings.yaml"), []byte("schema_version: \"1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("project-id: %s\nproject-name: Fixture A\nproject-slug: %s\n", projID, slug)
	if err := os.WriteFile(filepath.Join(projDir, ".scion"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
	return globalDir, projDir, cfgDir
}

func TestDockerCheckRetiredMarker(t *testing.T) {
	installUPGTestFixture(t, true)
	const id, slug = "12345678-1234-1234-1234-1234567890ab", "fixture-checks"
	home := t.TempDir()
	global, project, cfg := buildFixtureALayout(t, home, id, slug)
	settings := `schema_version: "1"
active_profile: local
profiles:
  checks:
    runtime: docker
    docker_check: {image_id: pinned, harness_config_hash: pinned}
`
	if err := os.WriteFile(filepath.Join(global, "settings.yaml"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	srv, mgr := newLayoutUpgradeTestServer(t, home)
	if err := srv.startServices(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	send := func(name, projectID string, repair bool, want int, reason string) {
		t.Helper()
		rec := dispatchLayoutCreate(t, srv, name, projectID, slug, repair)
		if rec.Code != want || !strings.Contains(rec.Body.String(), reason) || strings.Contains(rec.Body.String(), home) {
			t.Fatalf("%s: status %d, want %d with %q and no host path", name, rec.Code, want, reason)
		}
	}
	send("disabled", id, false, http.StatusPreconditionFailed, experiments.BrokerLayoutRepair)
	// A different ID with the same eight-character prefix must not
	// authorize reading the external settings or migrating the marker.
	send("foreign", "12345678-1234-1234-1234-1234567890ac", true, http.StatusPreconditionFailed, api.LaunchCodeRetiredProjectLayout)
	selectProfile := func(profile string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cfg, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: "+profile+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	selectProfile("checks")
	send("implicit", id, true, http.StatusBadRequest, "explicit restricted launch")
	marker := filepath.Join(project, ".scion")
	if info, err := os.Lstat(marker); err != nil || !info.Mode().IsRegular() || mgr.StartCalls() != 0 {
		t.Fatal("refusal changed the marker or started an agent")
	}
	if _, err := os.Lstat(filepath.Join(global, "broker-workspaces", slug)); !os.IsNotExist(err) {
		t.Fatal("refusal migrated the project")
	}
	selectProfile("local")
	send("ordinary", id, true, http.StatusCreated, "")
	if _, err := os.Lstat(marker); !os.IsNotExist(err) || mgr.StartCalls() != 1 {
		t.Fatal("ordinary create did not repair and launch exactly once")
	}
}

func TestBrokerLayoutUpgradeFixtureA_RetiredMarker(t *testing.T) {
	installUPGTestFixture(t, true)
	const projID = "12345678-1234-1234-1234-1234567890ab"
	const slug = "fixture-a"

	home := t.TempDir()
	globalDir, projDir, cfgDir := buildFixtureALayout(t, home, projID, slug)

	srv, _ := newLayoutUpgradeTestServer(t, home)
	if err := srv.startServices(context.Background(), false); err != nil {
		t.Fatalf("startServices: %v", err)
	}

	// Startup must make zero writes: marker still exists, no broker-workspaces.
	if _, err := os.Lstat(filepath.Join(projDir, ".scion")); err != nil {
		t.Fatalf("startup should not remove marker: %v", err)
	}
	if _, err := os.Stat(filepath.Join(globalDir, "broker-workspaces", slug)); !os.IsNotExist(err) {
		t.Fatalf("startup should not create broker-workspaces record: %v", err)
	}

	// Experiment OFF: refused with clear message naming experiment, zero disk changes.
	recOff := dispatchLayoutCreate(t, srv, "agent-off", projID, slug, false)
	if recOff.Code != http.StatusPreconditionFailed {
		t.Fatalf("experiment OFF status = %d, want 412: %s", recOff.Code, recOff.Body.String())
	}
	if !strings.Contains(recOff.Body.String(), experiments.BrokerLayoutRepair) {
		t.Fatalf("experiment OFF response should name %s: %s", experiments.BrokerLayoutRepair, recOff.Body.String())
	}
	if strings.Contains(recOff.Body.String(), home) {
		t.Fatalf("experiment OFF response leaked host path: %s", recOff.Body.String())
	}
	if _, err := os.Lstat(filepath.Join(projDir, ".scion")); err != nil {
		t.Fatalf("experiment OFF modified marker: %v", err)
	}

	// Experiment ON: first launch repairs and succeeds.
	recOn := dispatchLayoutCreate(t, srv, "agent-1", projID, slug, true)
	if recOn.Code != http.StatusCreated && recOn.Code != http.StatusOK {
		t.Fatalf("experiment ON first launch status = %d, want 200/201: %s", recOn.Code, recOn.Body.String())
	}

	// Verify record, backup, marker removal, and HostStateRootFor.
	bwData, err := os.ReadFile(filepath.Join(globalDir, "broker-workspaces", slug))
	if err != nil || string(bwData) != projID {
		t.Fatalf("broker-workspaces record = %q (%v), want %q", string(bwData), err, projID)
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "retired-workspace-marker")); err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(projDir, ".scion")); !os.IsNotExist(err) {
		t.Fatalf("marker should be removed: %v", err)
	}
	if _, err := agent.HostStateRootFor(agent.RunOwnerTarget{ProjectPath: projDir, AgentName: "agent-1", HubProjectID: projID}); err != nil {
		t.Fatalf("HostStateRootFor after migration failed: %v", err)
	}

	// Second launch and restart make zero layout writes.
	var layoutWrites atomic.Int32
	restore := scionfs.SetBeforeStepHookForTest(func(op, _ string) {
		switch op {
		case "fchmod", "write_no_replace", "write_no_replace_link", "remove_regular":
			layoutWrites.Add(1)
		}
	})
	defer restore()

	rec2 := dispatchLayoutCreate(t, srv, "agent-2", projID, slug, true)
	if rec2.Code != http.StatusCreated && rec2.Code != http.StatusOK {
		t.Fatalf("second launch status = %d, want 200/201: %s", rec2.Code, rec2.Body.String())
	}
	srv2, _ := newLayoutUpgradeTestServer(t, home)
	if err := srv2.startServices(context.Background(), false); err != nil {
		t.Fatalf("restart startServices: %v", err)
	}
	if layoutWrites.Load() != 0 {
		t.Fatalf("expected 0 layout writes on second launch and restart, got %d", layoutWrites.Load())
	}
}

func TestBrokerLayoutUpgradeFixtureB_PrivateStatePerms(t *testing.T) {
	const projID = "22345678-1234-1234-1234-1234567890ab"
	const slug = "fixture-b"

	setup0775Tree := func(t *testing.T) (home, globalDir, lmDir string) {
		t.Helper()
		oldMask := syscall.Umask(0o002)
		defer syscall.Umask(oldMask)

		home = t.TempDir()
		globalDir = filepath.Join(home, ".scion")
		m := config.ProjectMarker{ProjectID: projID, ProjectSlug: slug}
		cfgDir := filepath.Join(globalDir, "project-configs", m.DirName(), ".scion")
		lmDir = filepath.Join(cfgDir, "launch-markers")
		bwDir := filepath.Join(globalDir, "broker-workspaces")
		projDir := filepath.Join(globalDir, "projects", slug)
		for _, d := range []string{globalDir, filepath.Join(globalDir, "project-configs"), filepath.Dir(cfgDir), cfgDir, lmDir, bwDir, filepath.Join(globalDir, "projects"), projDir} {
			if err := os.MkdirAll(d, 0o775); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(d, 0o775); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: local\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bwDir, slug), []byte(projID), 0o644); err != nil {
			t.Fatal(err)
		}
		return home, globalDir, lmDir
	}

	t.Run("UPG proven: startup 0 writes, experiment OFF refuses, experiment ON repairs", func(t *testing.T) {
		installUPGTestFixture(t, true)
		home, globalDir, lmDir := setup0775Tree(t)

		srv, _ := newLayoutUpgradeTestServer(t, home)
		if err := srv.startServices(context.Background(), false); err != nil {
			t.Fatalf("startServices: %v", err)
		}
		// Startup leaves 0775 untouched.
		info, err := os.Stat(globalDir)
		if err != nil || info.Mode().Perm() != 0o775 {
			t.Fatalf("startup modified globalDir mode = %v (%v), want 0775", info, err)
		}

		// Experiment OFF refuses without modifying disk.
		recOff := dispatchLayoutCreate(t, srv, "b-off", projID, slug, false)
		if recOff.Code != http.StatusPreconditionFailed {
			t.Fatalf("experiment OFF status = %d, want 412: %s", recOff.Code, recOff.Body.String())
		}
		if !strings.Contains(recOff.Body.String(), experiments.BrokerLayoutRepair) {
			t.Fatalf("expected experiment name in refusal: %s", recOff.Body.String())
		}
		info, _ = os.Stat(lmDir)
		if info.Mode().Perm() != 0o775 {
			t.Fatalf("experiment OFF modified launch-markers mode = %04o", info.Mode().Perm())
		}

		// Experiment ON repairs to 0755 and succeeds.
		recOn := dispatchLayoutCreate(t, srv, "b-on", projID, slug, true)
		if recOn.Code != http.StatusCreated && recOn.Code != http.StatusOK {
			t.Fatalf("experiment ON launch status = %d, want 200/201: %s", recOn.Code, recOn.Body.String())
		}
		for _, d := range []string{globalDir, lmDir} {
			fi, err := os.Stat(d)
			if err != nil || fi.Mode().Perm() != 0o755 {
				t.Fatalf("dir %s mode = %04o (%v), want 0755", d, fi.Mode().Perm(), err)
			}
		}
	})

	t.Run("non-UPG group: degraded healthz, refused launch, chmod g-w recovers without restart", func(t *testing.T) {
		installUPGTestFixture(t, false)
		home, globalDir, _ := setup0775Tree(t)

		srv, _ := newLayoutUpgradeTestServer(t, home)
		if err := srv.startServices(context.Background(), false); err != nil {
			t.Fatalf("startServices: %v", err)
		}

		hz := getHealthzResponse(t, srv)
		if hz.Status != "degraded" {
			t.Fatalf("/healthz status = %q, want degraded", hz.Status)
		}
		if !strings.HasPrefix(hz.Checks[healthCheckLayout], "degraded: ") || !strings.Contains(hz.Checks[healthCheckLayout], brokerlayout.ReasonGroupWritableShared) {
			t.Fatalf("/healthz layout check = %q, want degraded with group_writable_shared", hz.Checks[healthCheckLayout])
		}
		if strings.Contains(hz.Checks[healthCheckLayout], home) {
			t.Fatalf("/healthz leaked host path: %q", hz.Checks[healthCheckLayout])
		}

		// Launch refused even with experiment ON.
		recRef := dispatchLayoutCreate(t, srv, "b-shared", projID, slug, true)
		if recRef.Code != http.StatusPreconditionFailed {
			t.Fatalf("non-UPG launch status = %d, want 412: %s", recRef.Code, recRef.Body.String())
		}
		if strings.Contains(recRef.Body.String(), home) {
			t.Fatalf("refusal leaked host path: %s", recRef.Body.String())
		}

		// Operator fixes permissions externally without restarting broker.
		err := filepath.WalkDir(globalDir, func(p string, d os.DirEntry, wErr error) error {
			if wErr != nil || !d.IsDir() {
				return wErr
			}
			return os.Chmod(p, 0o755)
		})
		if err != nil {
			t.Fatal(err)
		}

		// Next launch succeeds without restart and clears /healthz.
		recOK := dispatchLayoutCreate(t, srv, "b-recovered", projID, slug, true)
		if recOK.Code != http.StatusCreated && recOK.Code != http.StatusOK {
			t.Fatalf("post-chmod launch status = %d, want 200/201: %s", recOK.Code, recOK.Body.String())
		}
		hzAfter := getHealthzResponse(t, srv)
		if hzAfter.Status != "healthy" || hzAfter.Checks[healthCheckLayout] != "ok" {
			t.Fatalf("post-recovery /healthz = %+v, want healthy + layout=ok", hzAfter)
		}
	})
}

func TestBrokerLayoutUpgradeCombined_APlusB(t *testing.T) {
	installUPGTestFixture(t, true)
	const projID = "32345678-1234-1234-1234-1234567890ab"
	const slug = "combined-ab"

	oldMask := syscall.Umask(0o002)
	defer syscall.Umask(oldMask)

	home := t.TempDir()
	globalDir, projDir, cfgDir := buildFixtureALayout(t, home, projID, slug)
	// Make all directories 0775 as well.
	err := filepath.WalkDir(globalDir, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil || !d.IsDir() {
			return wErr
		}
		return os.Chmod(p, 0o775)
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, _ := newLayoutUpgradeTestServer(t, home)
	if err := srv.startServices(context.Background(), false); err != nil {
		t.Fatalf("startServices: %v", err)
	}

	rec := dispatchLayoutCreate(t, srv, "ab-1", projID, slug, true)
	if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("combined A+B launch status = %d, want 200/201: %s", rec.Code, rec.Body.String())
	}

	// Permissions tightened to 0755, marker migrated and backed up.
	fi, err := os.Stat(globalDir)
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("globalDir mode = %04o (%v), want 0755", fi.Mode().Perm(), err)
	}
	if _, err := os.Stat(filepath.Join(globalDir, "broker-workspaces", slug)); err != nil {
		t.Fatalf("broker-workspaces record missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "retired-workspace-marker")); err != nil {
		t.Fatalf("retired-workspace-marker backup missing: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(projDir, ".scion")); !os.IsNotExist(err) {
		t.Fatalf("retired marker should be removed: %v", err)
	}
}

func TestBrokerLayoutUpgradeGlobalAgentScope(t *testing.T) {
	installUPGTestFixture(t, true)

	oldMask := syscall.Umask(0o002)
	defer syscall.Umask(oldMask)

	home := t.TempDir()
	globalDir := filepath.Join(home, ".scion")
	agentsDir := filepath.Join(globalDir, "agents")
	gRepair := filepath.Join(agentsDir, "g-repair")
	gRepairHI := filepath.Join(gRepair, config.HarnessInputsRecordDirName)
	gBad := filepath.Join(agentsDir, "g-bad")
	gClean := filepath.Join(agentsDir, "g-clean")

	for _, d := range []string{globalDir, agentsDir, gClean} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{gRepair, gRepairHI} {
		if err := os.MkdirAll(d, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o775); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(gBad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gBad, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte("schema_version: \"1\"\nactive_profile: local\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv, _ := newLayoutUpgradeTestServer(t, home)
	if err := srv.startServices(context.Background(), false); err != nil {
		t.Fatalf("startServices: %v", err)
	}

	dispatchGlobal := func(agentName string, repairEnabled bool) *httptest.ResponseRecorder {
		var exps []string
		if repairEnabled {
			exps = []string{experiments.BrokerLayoutRepair}
		}
		reqBody := CreateAgentRequest{
			Name:        agentName,
			ProjectPath: globalDir,
			Config: &CreateAgentConfig{
				HubAgentDefaults: &api.HubAgentDefaults{
					Experiments: exps,
				},
			},
		}
		data, err := json.Marshal(reqBody)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. g-repair with experiment OFF -> refused naming experiment, dir stays 0775.
	recOff := dispatchGlobal("g-repair", false)
	if recOff.Code != http.StatusPreconditionFailed || !strings.Contains(recOff.Body.String(), experiments.BrokerLayoutRepair) {
		t.Fatalf("g-repair OFF = %d %s, want 412 naming %s", recOff.Code, recOff.Body.String(), experiments.BrokerLayoutRepair)
	}
	if fi, _ := os.Stat(gRepair); fi.Mode().Perm() != 0o775 {
		t.Fatalf("g-repair mode changed while OFF: %04o", fi.Mode().Perm())
	}

	// 2. g-repair with experiment ON -> repairs g-repair & harness-inputs to 0755 and succeeds.
	recOn := dispatchGlobal("g-repair", true)
	if recOn.Code != http.StatusCreated && recOn.Code != http.StatusOK {
		t.Fatalf("g-repair ON = %d %s, want 200/201", recOn.Code, recOn.Body.String())
	}
	for _, d := range []string{gRepair, gRepairHI} {
		if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("%s mode = %04o (%v), want 0755", d, fi.Mode().Perm(), err)
		}
	}

	// 3. g-bad (0777 world-writable) -> refused with 412 even with experiment ON.
	recBad := dispatchGlobal("g-bad", true)
	if recBad.Code != http.StatusPreconditionFailed {
		t.Fatalf("g-bad = %d %s, want 412", recBad.Code, recBad.Body.String())
	}

	// 4. g-clean (0755) -> succeeds without being blocked by unrelated g-bad.
	recClean := dispatchGlobal("g-clean", true)
	if recClean.Code != http.StatusCreated && recClean.Code != http.StatusOK {
		t.Fatalf("g-clean = %d %s, want 200/201", recClean.Code, recClean.Body.String())
	}
}
