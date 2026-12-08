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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// Regression tests for ptone/scion#1853: defense-in-depth path trust on broker
// agent deletion (copied markers/project-id in untrusted dirs, project-configs
// directory-name-only trust, empty projectId on Hub-connected brokers, and
// projectPath hints outside managed roots).

func TestDeleteAgent_PathTrust_CopiedMarkerInUntrustedDir_Ignored(t *testing.T) {
	t.Run("copied project-id in untrusted dir outside managed roots", func(t *testing.T) {
		mgr := &filteringMockManager{}
		srv, home := newScopeTestServer(t, mgr)
		scionB, _ := makeHubProject(t, home, "proj-b", scopeProjB, "dev")

		untrustedRoot := filepath.Join(t.TempDir(), "untrusted")
		untrustedScion := filepath.Join(untrustedRoot, ".scion")
		untrustedAgentDir := filepath.Join(untrustedScion, "agents", "dev")
		if err := os.MkdirAll(untrustedAgentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := config.WriteProjectID(untrustedScion, scopeProjB); err != nil {
			t.Fatal(err)
		}

		// Runtime entry label points at the untrusted dir with a copied project-id.
		mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", scopeProjB, untrustedScion)}
		rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.LastDeleteProjectPath() == untrustedScion {
			t.Fatalf("file deletion used untrusted copied-marker dir %q", untrustedScion)
		}
		if mgr.LastDeleteProjectPath() != scionB {
			t.Errorf("file deletion project path = %q, want real hub project %q", mgr.LastDeleteProjectPath(), scionB)
		}
	})

	t.Run("settings.yaml with project_id is not trusted", func(t *testing.T) {
		mgr := &filteringMockManager{}
		srv, _ := newScopeTestServer(t, mgr)

		untrustedScion := filepath.Join(t.TempDir(), "settings-only", ".scion")
		if err := os.MkdirAll(filepath.Join(untrustedScion, "agents", "dev"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(untrustedScion, "settings.yaml"),
			[]byte("project_id: "+scopeProjB+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", scopeProjB, untrustedScion)}
		rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.LastDeleteProjectPath() != "" || mgr.LastDeleteFiles() {
			t.Errorf("settings.yaml project_id must not be trusted, got path=%q files=%v",
				mgr.LastDeleteProjectPath(), mgr.LastDeleteFiles())
		}
	})

	t.Run("retired regular .scion marker file is not trusted", func(t *testing.T) {
		mgr := &filteringMockManager{}
		srv, _ := newScopeTestServer(t, mgr)

		untrustedRoot := filepath.Join(t.TempDir(), "retired-marker")
		if err := os.MkdirAll(untrustedRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(untrustedRoot, ".scion"),
			[]byte("project-id: "+scopeProjB+"\nproject-slug: retired\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if trustedEntryProjectPath(untrustedRoot, scopeProjB) {
			t.Fatalf("retired regular .scion marker file must not be trusted")
		}
		mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", scopeProjB, untrustedRoot)}
		rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.LastDeleteProjectPath() != "" || mgr.LastDeleteFiles() {
			t.Errorf("retired marker must not be trusted, got path=%q files=%v",
				mgr.LastDeleteProjectPath(), mgr.LastDeleteFiles())
		}
	})

	t.Run("symlinked project-id file is not followed", func(t *testing.T) {
		mgr := &filteringMockManager{}
		srv, home := newScopeTestServer(t, mgr)
		realScion, _ := makeHubProject(t, home, "proj-b", scopeProjB, "dev")

		// A project dir under ~/.scion/projects/fake-b whose .scion/project-id
		// is a symlink to proj-b's project-id.
		fakeScion := filepath.Join(home, ".scion", "projects", "fake-b", ".scion")
		if err := os.MkdirAll(filepath.Join(fakeScion, "agents", "dev"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(
			filepath.Join(realScion, projectkeys.ProjectIDFile),
			filepath.Join(fakeScion, projectkeys.ProjectIDFile),
		); err != nil {
			t.Fatal(err)
		}

		if trustedEntryProjectPath(fakeScion, scopeProjB) {
			t.Fatalf("symlinked project-id file escaping .scion must not be trusted")
		}
		mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", scopeProjB, fakeScion)}
		rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.LastDeleteProjectPath() == fakeScion {
			t.Fatalf("file deletion used fake dir with symlinked project-id %q", fakeScion)
		}
	})
}

func TestDeleteAgent_PathTrust_ExternalProjectConfigDirValidation(t *testing.T) {
	const samePrefixProjA = "11111111-aaaa-aaaa-aaaa-111111111111"
	const samePrefixProjB = "11111111-bbbb-bbbb-bbbb-111111111111"

	t.Run("empty or non-scion dir under project-configs is rejected", func(t *testing.T) {
		mgr := &filteringMockManager{}
		srv, home := newScopeTestServer(t, mgr)

		shortB := (config.ProjectMarker{ProjectID: scopeProjB}).ShortUUID()
		bogusScion := filepath.Join(home, ".scion", config.ProjectConfigsDir, "anything__"+shortB, config.DotScion)
		if err := os.MkdirAll(bogusScion, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bogusScion, "unrelated.txt"), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}

		if trustedEntryProjectPath(bogusScion, scopeProjB) {
			t.Fatalf("project-configs dir without scion content must not be trusted")
		}
		mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", scopeProjB, bogusScion)}
		rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.LastDeleteProjectPath() != "" || mgr.LastDeleteFiles() {
			t.Errorf("non-scion project-configs dir must not be used, got path=%q files=%v",
				mgr.LastDeleteProjectPath(), mgr.LastDeleteFiles())
		}
	})

	t.Run("conflicting project-id file does not fall through to short ID", func(t *testing.T) {
		mgr := &filteringMockManager{}
		srv, home := newScopeTestServer(t, mgr)

		short := (config.ProjectMarker{ProjectID: samePrefixProjA}).ShortUUID()
		extScion := filepath.Join(home, ".scion", config.ProjectConfigsDir, "shared-prefix__"+short, config.DotScion)
		if err := os.MkdirAll(filepath.Join(extScion, "agents", "dev"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := config.WriteProjectID(extScion, samePrefixProjA); err != nil {
			t.Fatal(err)
		}

		if !trustedEntryProjectPath(extScion, samePrefixProjA) {
			t.Fatalf("expected matching full project ID to be trusted")
		}
		if trustedEntryProjectPath(extScion, samePrefixProjB) {
			t.Fatalf("conflicting project-id file must not fall through to matching 8-hex short ID")
		}
		mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", samePrefixProjB, extScion)}
		rec := doDelete(t, srv, "dev", "projectId="+samePrefixProjB+"&deleteFiles=true")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.LastDeleteProjectPath() == extScion {
			t.Fatalf("file deletion used another project's external dir sharing short ID prefix")
		}
	})

	t.Run("corrupt project-id file fails closed", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		short := (config.ProjectMarker{ProjectID: samePrefixProjA}).ShortUUID()
		extScion := filepath.Join(home, ".scion", config.ProjectConfigsDir, "corrupt__"+short, config.DotScion)
		if err := os.MkdirAll(filepath.Join(extScion, "agents", "dev"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extScion, projectkeys.ProjectIDFile), []byte("../evil\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if trustedEntryProjectPath(extScion, samePrefixProjA) {
			t.Fatalf("corrupt project-id file must fail closed rather than fall through to short ID")
		}
	})

	t.Run("conflicting sibling broker-workspace record rejects short ID match", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		extA, _ := makeHubMarkerProject(t, home, "proj-a", samePrefixProjA, "dev")
		if !trustedEntryProjectPath(extA, samePrefixProjA) {
			t.Fatalf("expected owner project to trust its external config dir")
		}
		if trustedEntryProjectPath(extA, samePrefixProjB) {
			t.Fatalf("sibling broker-workspace record for another project must reject short ID collision")
		}
	})

	t.Run("symlinked dir under project-configs is rejected", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		outside := filepath.Join(t.TempDir(), "victim")
		if err := os.MkdirAll(filepath.Join(outside, config.DotScion, "agents", "dev"), 0o755); err != nil {
			t.Fatal(err)
		}
		shortB := (config.ProjectMarker{ProjectID: scopeProjB}).ShortUUID()
		configsDir := filepath.Join(home, ".scion", config.ProjectConfigsDir)
		if err := os.MkdirAll(configsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(configsDir, "evil__"+shortB)
		if err := os.Symlink(outside, linkDir); err != nil {
			t.Fatal(err)
		}

		if trustedEntryProjectPath(filepath.Join(linkDir, config.DotScion), scopeProjB) {
			t.Fatalf("symlinked directory under project-configs must not be trusted")
		}
	})
}

func TestDeleteAgent_PathTrust_EmptyProjectID(t *testing.T) {
	t.Run("hub-connected broker rejects empty projectId on DELETE", func(t *testing.T) {
		mgr := &filteringMockManager{}
		home := t.TempDir()
		t.Setenv("HOME", home)
		scionB, infoB := makeHubProject(t, home, "proj-b", scopeProjB, "dev")
		mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", scopeProjB, scionB)}

		cfg := testServerConfig()
		cfg.BrokerID = "test-broker-id"
		cfg.BrokerName = "test-host"
		cfg.HubEnabled = true
		rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
		srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})

		rec := doDelete(t, srv, "dev", "deleteFiles=true")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for empty projectId on hub-connected broker, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.DeleteCalls() != 0 {
			t.Fatalf("expected no delete calls, got %d", mgr.DeleteCalls())
		}
		assertUntouched(t, scionB, "dev", infoB)
	})

	t.Run("unscoped trustedEntryProjectPath rejects untrusted dir outside managed roots", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWd) })

		untrustedScion := filepath.Join(t.TempDir(), "untrusted", ".scion")
		if err := os.MkdirAll(untrustedScion, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := config.WriteProjectID(untrustedScion, scopeProjB); err != nil {
			t.Fatal(err)
		}
		if trustedEntryProjectPath(untrustedScion, "") {
			t.Fatalf("unscoped trustedEntryProjectPath must reject untrusted dir outside managed roots")
		}

		managedScion, _ := makeHubProject(t, home, "proj-b", scopeProjB, "dev")
		if !trustedEntryProjectPath(managedScion, "") {
			t.Fatalf("unscoped trustedEntryProjectPath should accept managed hub project dir")
		}
		globalDir := filepath.Join(home, ".scion")
		if !trustedEntryProjectPath(globalDir, "") {
			t.Fatalf("unscoped trustedEntryProjectPath should accept global dir")
		}
	})
}

func TestDeleteAgent_PathTrust_ProjectPathHintOutsideManagedRoots(t *testing.T) {
	t.Run("hosted broker ignores projectPath hint outside managed roots", func(t *testing.T) {
		mgr := &filteringMockManager{}
		home := t.TempDir()
		t.Setenv("HOME", home)
		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWd) })

		cfg := testServerConfig()
		cfg.BrokerID = "test-broker-id"
		cfg.BrokerName = "test-host"
		cfg.HubEnabled = true
		cfg.WorkstationMode = false
		rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
		srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})

		outsideRoot := makeLinkedGitProject(t, scopeProjB, "dev")
		rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true&projectPath="+url.QueryEscape(outsideRoot))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 on hosted broker for projectPath hint outside managed roots, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.DeleteCalls() != 0 {
			t.Fatalf("expected no delete calls, got %d", mgr.DeleteCalls())
		}
		if _, err := os.Stat(filepath.Join(outsideRoot, ".scion", "agents", "dev")); err != nil {
			t.Errorf("outside agent dir was touched: %v", err)
		}
	})

	t.Run("workstation broker accepts registered projectPath hint but rejects unrelated untrusted entry path", func(t *testing.T) {
		mgr := &filteringMockManager{}
		home := t.TempDir()
		t.Setenv("HOME", home)
		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWd) })

		cfg := testServerConfig()
		cfg.BrokerID = "test-broker-id"
		cfg.BrokerName = "test-host"
		cfg.HubEnabled = true
		cfg.WorkstationMode = true
		rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
		srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})

		linkedRoot := makeLinkedGitProject(t, scopeProjB, "dev")
		unrelatedRoot := makeLinkedGitProject(t, scopeProjB, "dev")

		// Runtime entry points to unrelatedRoot (copied marker), while Hub sends linkedRoot as projectPath hint.
		mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", scopeProjB, filepath.Join(unrelatedRoot, ".scion"))}
		rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true&projectPath="+url.QueryEscape(linkedRoot))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
		}
		if want := resolvedScionDir(t, linkedRoot); mgr.LastDeleteProjectPath() != want {
			t.Errorf("file deletion project path = %q, want registered hint %q (not unrelated %q)",
				mgr.LastDeleteProjectPath(), want, unrelatedRoot)
		}
	})

	t.Run("global dir rejected as linked projectPath hint", func(t *testing.T) {
		mgr := &filteringMockManager{}
		srv, home := newScopeTestServer(t, mgr)
		globalDir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(filepath.Join(globalDir, "agents", "dev"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := config.WriteProjectID(globalDir, scopeProjB); err != nil {
			t.Fatal(err)
		}

		rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true&projectPath="+url.QueryEscape(globalDir))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 when global dir is passed as projectPath hint, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.DeleteCalls() != 0 {
			t.Fatalf("expected no delete calls, got %d", mgr.DeleteCalls())
		}
	})
}

func TestProjectConfigPathContained_PathContainment(t *testing.T) {
	home := t.TempDir()
	globalDir := filepath.Join(home, ".scion")
	configsDir := filepath.Join(globalDir, config.ProjectConfigsDir)
	validDir := filepath.Join(configsDir, "proj-a__11111111", config.DotScion)
	if err := os.MkdirAll(validDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if !projectConfigPathContained(globalDir, validDir) {
		t.Errorf("expected real dir strictly under project-configs to be contained")
	}
	if projectConfigPathContained(globalDir, configsDir) {
		t.Errorf("project-configs root itself must not be considered strictly contained")
	}
	if projectConfigPathContained(globalDir, filepath.Join(configsDir, "..", "projects", "proj-a")) {
		t.Errorf("traversal path outside project-configs must not be contained")
	}

	// Symlink inside project-configs pointing outside must be rejected.
	outside := t.TempDir()
	symEntry := filepath.Join(configsDir, "sym__11111111")
	if err := os.Symlink(outside, symEntry); err != nil {
		t.Fatal(err)
	}
	if projectConfigPathContained(globalDir, symEntry) {
		t.Errorf("symlink inside project-configs pointing outside must not be contained")
	}
}

func TestDeleteAgent_PathTrust_UntrustedUUIDDirNotTreatedAsSharedLayout(t *testing.T) {
	t.Run("local-layout hosted broker rejects untrusted <UUID>/.scion everywhere", func(t *testing.T) {
		mgr := &filteringMockManager{}
		home := t.TempDir()
		t.Setenv("HOME", home)
		origWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWd) })

		cfg := testServerConfig()
		cfg.BrokerID = "test-broker-id"
		cfg.BrokerName = "test-host"
		cfg.HubEnabled = true
		cfg.WorkstationMode = false
		rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
		srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})

		// Untrusted dir outside managed roots named after scopeProjB with a
		// matching project-id file (matches config.IsSharedProjectConfigDir shape).
		untrustedRoot := filepath.Join(t.TempDir(), scopeProjB)
		untrustedScion := filepath.Join(untrustedRoot, config.DotScion)
		if err := os.MkdirAll(filepath.Join(untrustedScion, "agents", "dev"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := config.WriteProjectID(untrustedScion, scopeProjB); err != nil {
			t.Fatal(err)
		}

		if isManagedProjectPath(untrustedScion) {
			t.Fatalf("standalone isManagedProjectPath must reject untrusted <UUID>/.scion")
		}
		if srv.isManagedProjectPath(untrustedScion) {
			t.Fatalf("local-layout server isManagedProjectPath must reject untrusted <UUID>/.scion")
		}
		if trustedEntryProjectPath(untrustedScion, "") {
			t.Fatalf("unscoped trustedEntryProjectPath must reject untrusted <UUID>/.scion")
		}
		if srv.trustedEntryProjectPath(untrustedScion, "") {
			t.Fatalf("unscoped server trustedEntryProjectPath must reject untrusted <UUID>/.scion")
		}
		if srv.trustedEntryProjectPath(untrustedScion, scopeProjB) {
			t.Fatalf("hosted server trustedEntryProjectPath must reject untrusted <UUID>/.scion")
		}
		if srv.trustedDeleteProjectPath(untrustedScion, scopeProjB, "") {
			t.Fatalf("trustedDeleteProjectPath must reject untrusted <UUID>/.scion")
		}

		// Hosted broker DELETE with ?projectPath=<untrustedRoot> must reject the hint (404).
		rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true&projectPath="+url.QueryEscape(untrustedRoot))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for untrusted <UUID> projectPath hint on local-layout hosted broker, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.DeleteCalls() != 0 {
			t.Fatalf("expected 0 delete calls, got %d", mgr.DeleteCalls())
		}
		if _, err := os.Stat(filepath.Join(untrustedScion, "agents", "dev")); err != nil {
			t.Errorf("untrusted agent dir was touched: %v", err)
		}

		// Runtime entry pointing at untrusted <UUID>/.scion must not be used for file deletion.
		realScion, _ := makeHubProject(t, home, "proj-b", scopeProjB, "dev")
		mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", scopeProjB, untrustedScion)}
		rec = doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
		}
		if mgr.LastDeleteProjectPath() == untrustedScion {
			t.Fatalf("file deletion used untrusted <UUID>/.scion dir %q", untrustedScion)
		}
		if mgr.LastDeleteProjectPath() != realScion {
			t.Errorf("file deletion project path = %q, want real hub project %q", mgr.LastDeleteProjectPath(), realScion)
		}
	})

	t.Run("shared-layout broker accepts only <HostBase>/<SubPathRoot>/<UUID>/.scion", func(t *testing.T) {
		mgr := &filteringMockManager{}
		home := t.TempDir()
		t.Setenv("HOME", home)
		shareBase := t.TempDir()

		cfg := testServerConfig()
		cfg.BrokerID = "test-broker-id"
		cfg.BrokerName = "test-host"
		cfg.HubEnabled = true
		cfg.WorkstationMode = false
		cfg.StorageLayout = projectfs.Layout{
			Backend:     projectfs.BackendNFS,
			HostBase:    shareBase,
			SubPathRoot: "projects",
		}
		rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
		srv := New(cfg, mgr, rt, config.RuntimeBuildRecord{})

		validScion := filepath.Join(shareBase, "projects", scopeProjB, config.DotScion)
		if err := os.MkdirAll(validScion, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := config.WriteProjectID(validScion, scopeProjB); err != nil {
			t.Fatal(err)
		}
		if !srv.isManagedProjectPath(validScion) {
			t.Fatalf("expected shared-layout project dir under HostBase to be accepted")
		}
		if !srv.trustedDeleteProjectPath(validScion, scopeProjB, "") {
			t.Fatalf("expected shared-layout project dir under HostBase to pass trustedDeleteProjectPath")
		}

		// Untrusted <UUID>/.scion outside HostBase must be rejected.
		outsideScion := filepath.Join(t.TempDir(), "projects", scopeProjB, config.DotScion)
		if err := os.MkdirAll(outsideScion, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := config.WriteProjectID(outsideScion, scopeProjB); err != nil {
			t.Fatal(err)
		}
		if srv.isManagedProjectPath(outsideScion) {
			t.Fatalf("shared-layout broker must reject <UUID>/.scion outside HostBase")
		}
		if srv.trustedDeleteProjectPath(outsideScion, scopeProjB, "") {
			t.Fatalf("shared-layout broker must reject outside <UUID>/.scion in trustedDeleteProjectPath")
		}

		// Symlink outside HostBase pointing at valid shared project root must be rejected.
		symRoot := filepath.Join(t.TempDir(), scopeProjB)
		if err := os.Symlink(filepath.Dir(validScion), symRoot); err != nil {
			t.Fatal(err)
		}
		if srv.isManagedProjectPath(filepath.Join(symRoot, config.DotScion)) {
			t.Fatalf("shared-layout broker must reject symlink outside HostBase pointing into share")
		}
	})
}

func TestDeleteAgent_PathTrust_ExternalConfigSymlinkBoundary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	shortB := (config.ProjectMarker{ProjectID: scopeProjB}).ShortUUID()
	configsDir := filepath.Join(home, ".scion", config.ProjectConfigsDir)
	realProjDir := filepath.Join(configsDir, "proj-b__"+shortB)
	realScion := filepath.Join(realProjDir, config.DotScion)
	if err := os.MkdirAll(filepath.Join(realScion, "agents", "dev"), 0o755); err != nil {
		t.Fatal(err)
	}

	if !pathIdentifiesAs(realScion, scopeProjB) || !isManagedProjectPath(realScion) {
		t.Fatalf("expected real external config dir %q to be trusted", realScion)
	}

	// Symlink outside ~/.scion pointing to ~/.scion/project-configs/<slug>__<short>.
	outsideLink := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realProjDir, outsideLink); err != nil {
		t.Fatal(err)
	}
	outsideLinkScion := filepath.Join(outsideLink, config.DotScion)
	if _, ok := externalConfigShortID(outsideLinkScion); ok {
		t.Errorf("symlink outside ~/.scion pointing to project-configs entry must not pass externalConfigShortID")
	}
	if pathIdentifiesAs(outsideLinkScion, scopeProjB) {
		t.Errorf("symlink outside ~/.scion pointing to project-configs entry must not pass pathIdentifiesAs")
	}
	if isManagedProjectPath(outsideLinkScion) {
		t.Errorf("symlink outside ~/.scion pointing to project-configs entry must not pass isManagedProjectPath")
	}

	// Symlink outside ~/.scion pointing to ~/.scion/project-configs itself.
	outsideConfigsLink := filepath.Join(t.TempDir(), "configs-link")
	if err := os.Symlink(configsDir, outsideConfigsLink); err != nil {
		t.Fatal(err)
	}
	viaOutsideConfigs := filepath.Join(outsideConfigsLink, "proj-b__"+shortB, config.DotScion)
	if _, ok := externalConfigShortID(viaOutsideConfigs); ok {
		t.Errorf("path through symlink outside ~/.scion pointing to project-configs must not pass externalConfigShortID")
	}

	// Symlink inside project-configs pointing to another dir inside project-configs.
	innerLink := filepath.Join(configsDir, "alias__"+shortB)
	if err := os.Symlink(realProjDir, innerLink); err != nil {
		t.Fatal(err)
	}
	innerLinkScion := filepath.Join(innerLink, config.DotScion)
	if _, ok := externalConfigShortID(innerLinkScion); ok {
		t.Errorf("symlink below project-configs pointing to another project-configs dir must be rejected")
	}
	if pathIdentifiesAs(innerLinkScion, scopeProjB) {
		t.Errorf("symlink below project-configs must not pass pathIdentifiesAs")
	}

	// Symlinked .scion child inside a real project-configs entry.
	symChildProj := filepath.Join(configsDir, "symscion__"+shortB)
	if err := os.MkdirAll(symChildProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realScion, filepath.Join(symChildProj, config.DotScion)); err != nil {
		t.Fatal(err)
	}
	if _, ok := externalConfigShortID(filepath.Join(symChildProj, config.DotScion)); ok {
		t.Errorf("symlinked .scion child under project-configs must be rejected")
	}

	// Pre-migration ~/.scion/grove-configs/<name> -> ../project-configs/<name> still works.
	legacyDir := filepath.Join(home, ".scion", "grove-configs")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyLink := filepath.Join(legacyDir, "proj-b__"+shortB)
	if err := os.Symlink(filepath.Join("..", config.ProjectConfigsDir, "proj-b__"+shortB), legacyLink); err != nil {
		t.Fatal(err)
	}
	if _, ok := externalConfigShortID(filepath.Join(legacyLink, config.DotScion)); !ok {
		t.Errorf("pre-migration grove-configs symlink under ~/.scion should remain accepted")
	}
}

func TestDeleteAgent_PathTrust_SymlinkedDotScionInHubManagedProject(t *testing.T) {
	mgr := &filteringMockManager{}
	srv, home := newScopeTestServer(t, mgr)

	// Hub-managed project ~/.scion/projects/proj-a with a valid
	// ~/.scion/broker-workspaces/proj-a record for scopeProjB.
	_, _ = makeHubMarkerProject(t, home, "proj-a", scopeProjB, "dev")
	wsDir := filepath.Join(home, ".scion", config.ProjectsDir, "proj-a")

	// Place a symlinked .scion inside ~/.scion/projects/proj-a pointing outside.
	outsideVictim := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outsideVictim, "agents", "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	poisonedScion := filepath.Join(wsDir, config.DotScion)
	if err := os.Symlink(outsideVictim, poisonedScion); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{poisonedScion, wsDir} {
		if pathIdentifiesAs(p, scopeProjB) {
			t.Errorf("pathIdentifiesAs(%q, %q) = true; symlinked .scion must fail closed", p, scopeProjB)
		}
		if got := projectIDAtPath(p); got != "" {
			t.Errorf("projectIDAtPath(%q) = %q; symlinked .scion must fail closed", p, got)
		}
		if isManagedProjectPath(p) {
			t.Errorf("isManagedProjectPath(%q) = true; symlinked .scion must fail closed", p)
		}
		if srv.trustedDeleteProjectPath(p, scopeProjB, "") {
			t.Errorf("trustedDeleteProjectPath(%q) = true; symlinked .scion must fail closed", p)
		}
	}

	// DELETE with runtime entry pointing at poisonedScion must fail closed
	// without deleting files from poisonedScion or outsideVictim.
	mgr.agents = []api.AgentInfo{labelled("dev", "cid-b", scopeProjB, poisonedScion)}
	rec := doDelete(t, srv, "dev", "projectId="+scopeProjB+"&deleteFiles=true")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
	if mgr.LastDeleteProjectPath() != "" || mgr.LastDeleteFiles() {
		t.Fatalf("symlinked .scion must fail closed, got path=%q files=%v", mgr.LastDeleteProjectPath(), mgr.LastDeleteFiles())
	}
	if _, err := os.Stat(filepath.Join(outsideVictim, "agents", "dev")); err != nil {
		t.Errorf("outside victim dir was touched: %v", err)
	}
}

func TestKnownAgentProjectDir_HostedBrokerGatesHintAndCWD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	linkedRoot := makeLinkedGitProject(t, scopeProjB, "dev")

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(linkedRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	// Hosted broker (HubEnabled && !WorkstationMode) ignores non-managed hint and CWD.
	hostedCfg := testServerConfig()
	hostedCfg.BrokerID = "test-broker-id"
	hostedCfg.BrokerName = "test-host"
	hostedCfg.HubEnabled = true
	hostedCfg.WorkstationMode = false
	rt := &runtime.MockRuntime{NameFunc: func() string { return "docker" }}
	hostedSrv := New(hostedCfg, &filteringMockManager{}, rt, config.RuntimeBuildRecord{})

	if got := hostedSrv.knownAgentProjectDir(context.Background(), "dev", scopeProjB, linkedRoot); got != "" {
		t.Errorf("hosted broker knownAgentProjectDir with non-managed hint = %q, want empty", got)
	}
	if got := hostedSrv.knownAgentProjectDir(context.Background(), "dev", scopeProjB, ""); got != "" {
		t.Errorf("hosted broker knownAgentProjectDir from CWD = %q, want empty", got)
	}

	// Workstation broker still accepts the linked project hint.
	wsCfg := hostedCfg
	wsCfg.WorkstationMode = true
	wsSrv := New(wsCfg, &filteringMockManager{}, rt, config.RuntimeBuildRecord{})
	if got := wsSrv.knownAgentProjectDir(context.Background(), "dev", scopeProjB, linkedRoot); got == "" {
		t.Errorf("workstation broker knownAgentProjectDir with linked hint = empty, want resolved project dir")
	}
}
