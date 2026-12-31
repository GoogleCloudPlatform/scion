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
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	harnessesEmbed "github.com/GoogleCloudPlatform/scion/harnesses"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestIsAuthTypeSatisfied_GCPServiceAccountSkipsEnvCheck verifies that when a
// verified GCP service account is assigned, vertex-ai env requirements
// (GOOGLE_CLOUD_PROJECT, GOOGLE_CLOUD_REGION) are treated as satisfied because
// the broker's resolveAuthEnvOverlay and GCP metadata will provide them at
// runtime. This prevents false NoAuth triggers for vertex-ai deployments (#1165).
func TestIsAuthTypeSatisfied_GCPServiceAccountSkipsEnvCheck(t *testing.T) {
	srv, memStore := testServer(t)
	ctx := context.Background()

	projectID := tid("gcp-proj-1")
	project := &store.Project{
		ID:   projectID,
		Name: "vertex-test-project",
		Slug: "vertex-test-project",
	}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Register a verified GCP service account for the project
	sa := &store.GCPServiceAccount{
		ID:                 tid("sa-1"),
		Scope:              "project",
		ScopeID:            projectID,
		Email:              "agent@gcp-project.iam.gserviceaccount.com",
		ProjectID:          "gcp-project",
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: "verified",
		CreatedBy:          tid("user-1"),
		CreatedAt:          time.Now(),
	}
	if err := memStore.CreateGCPServiceAccount(ctx, sa); err != nil {
		t.Fatalf("CreateGCPServiceAccount failed: %v", err)
	}

	// Simulate the Claude harness config for vertex-ai
	authMeta := &config.HarnessAuthMetadata{
		Types: map[string]api.HarnessAuthTypeMetadata{
			"vertex-ai": {
				RequiredEnv: []api.HarnessAuthEnvRequirement{
					{AnyOf: []string{"GOOGLE_CLOUD_PROJECT"}},
					{AnyOf: []string{"GOOGLE_CLOUD_REGION", "CLOUD_ML_REGION", "GOOGLE_CLOUD_LOCATION"}},
				},
				RequiredFiles: []api.HarnessAuthFileRequirement{
					{
						Name:                                 "gcloud-adc",
						Type:                                 "file",
						Field:                                "GoogleAppCredentials",
						AlternativeEnvKeys:                   []string{"GOOGLE_APPLICATION_CREDENTIALS"},
						SkippedWhenGCPServiceAccountAssigned: true,
						Required:                             true,
					},
				},
			},
			"api-key": {
				RequiredEnv: []api.HarnessAuthEnvRequirement{
					{AnyOf: []string{"ANTHROPIC_API_KEY"}},
				},
			},
		},
	}

	t.Run("vertex-ai satisfied when GCP SA assigned even without Hub-stored env vars", func(t *testing.T) {
		agent := &store.Agent{
			ID:            tid("agent-vertex"),
			Name:          "vertex-agent",
			Slug:          "vertex-agent",
			OwnerID:       tid("user-1"),
			ProjectID:     projectID,
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		// With GCP SA assigned, vertex-ai should be satisfied even though
		// GOOGLE_CLOUD_PROJECT and GOOGLE_CLOUD_REGION are not in Hub storage.
		// They will be provided at runtime by broker env overlay / GCP metadata.
		satisfied, err := srv.isAuthTypeSatisfied(ctx, agent, authMeta, "vertex-ai", true)
		if err != nil {
			t.Fatalf("isAuthTypeSatisfied failed: %v", err)
		}
		if !satisfied {
			t.Error("expected vertex-ai to be satisfied when GCP SA is assigned (env vars come from runtime)")
		}
	})

	t.Run("vertex-ai not satisfied without GCP SA and without Hub-stored env vars", func(t *testing.T) {
		agent := &store.Agent{
			ID:            tid("agent-vertex-nosa"),
			Name:          "vertex-no-sa",
			Slug:          "vertex-no-sa",
			OwnerID:       tid("user-1"),
			ProjectID:     projectID,
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		// Without GCP SA, vertex-ai should not be satisfied because
		// GOOGLE_CLOUD_PROJECT is not in Hub storage.
		satisfied, err := srv.isAuthTypeSatisfied(ctx, agent, authMeta, "vertex-ai", false)
		if err != nil {
			t.Fatalf("isAuthTypeSatisfied failed: %v", err)
		}
		if satisfied {
			t.Error("expected vertex-ai to NOT be satisfied without GCP SA and without Hub-stored env vars")
		}
	})

	t.Run("api-key not affected by GCP SA (non-GCP auth type)", func(t *testing.T) {
		agent := &store.Agent{
			ID:            tid("agent-apikey-gcp"),
			Name:          "apikey-gcp",
			Slug:          "apikey-gcp",
			OwnerID:       tid("user-1"),
			ProjectID:     projectID,
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		// api-key has no files with SkippedWhenGCPServiceAccountAssigned,
		// so GCP SA should not affect its env-var check.
		satisfied, err := srv.isAuthTypeSatisfied(ctx, agent, authMeta, "api-key", true)
		if err != nil {
			t.Fatalf("isAuthTypeSatisfied failed: %v", err)
		}
		if satisfied {
			t.Error("expected api-key to NOT be satisfied without ANTHROPIC_API_KEY, even with GCP SA")
		}
	})

	t.Run("hasRequiredAuthCredentials returns true for vertex-ai with GCP SA", func(t *testing.T) {
		agent := &store.Agent{
			ID:            tid("agent-hasreq"),
			Name:          "hasreq-vertex",
			Slug:          "hasreq-vertex",
			OwnerID:       tid("user-1"),
			ProjectID:     projectID,
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		// When iterating all auth types, vertex-ai should be satisfied
		// because of the GCP SA, preventing false NoAuth fallback.
		hasCreds, err := srv.hasRequiredAuthCredentials(ctx, agent, "claude", authMeta)
		if err != nil {
			t.Fatalf("hasRequiredAuthCredentials failed: %v", err)
		}
		if !hasCreds {
			t.Error("expected hasRequiredAuthCredentials to return true — vertex-ai should be satisfied with GCP SA")
		}
	})
}

// TestHasRequiredAuthCredentials_AgentGCPIdentityAutodetect verifies that when
// an agent has a GCPIdentity config with MetadataMode=assign or passthrough
// (e.g. from passthrough-to-assign translation on sandbox runtimes), the hub's
// auth autodetect correctly picks vertex-ai even without a project-scoped
// verified GCP service account record.
//
// This mirrors the broker-side logic at handlers.go:2186-2187.
func TestHasRequiredAuthCredentials_AgentGCPIdentityAutodetect(t *testing.T) {
	srv, memStore := testServer(t)
	ctx := context.Background()

	// Create a project with NO verified GCP service account.
	projectID := tid("gcp-proj-noSA")
	project := &store.Project{
		ID:   projectID,
		Name: "no-sa-project",
		Slug: "no-sa-project",
	}
	if err := memStore.CreateProject(ctx, project); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	// Simulate the Claude harness config with vertex-ai and api-key auth types.
	authMeta := &config.HarnessAuthMetadata{
		Types: map[string]api.HarnessAuthTypeMetadata{
			"vertex-ai": {
				RequiredEnv: []api.HarnessAuthEnvRequirement{
					{AnyOf: []string{"GOOGLE_CLOUD_PROJECT"}},
					{AnyOf: []string{"GOOGLE_CLOUD_REGION", "CLOUD_ML_REGION", "GOOGLE_CLOUD_LOCATION"}},
				},
				RequiredFiles: []api.HarnessAuthFileRequirement{
					{
						Name:                                 "gcloud-adc",
						Type:                                 "file",
						Field:                                "GoogleAppCredentials",
						AlternativeEnvKeys:                   []string{"GOOGLE_APPLICATION_CREDENTIALS"},
						SkippedWhenGCPServiceAccountAssigned: true,
						Required:                             true,
					},
				},
			},
			"api-key": {
				RequiredEnv: []api.HarnessAuthEnvRequirement{
					{AnyOf: []string{"ANTHROPIC_API_KEY"}},
				},
			},
		},
	}

	t.Run("assign mode: autodetect picks vertex-ai without project SA", func(t *testing.T) {
		agent := &store.Agent{
			ID:        tid("agent-assign-noSA"),
			Name:      "assign-agent",
			Slug:      "assign-agent",
			OwnerID:   tid("user-1"),
			ProjectID: projectID,
			AppliedConfig: &store.AgentAppliedConfig{
				GCPIdentity: &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModeAssign,
				},
			},
		}

		hasCreds, err := srv.hasRequiredAuthCredentials(ctx, agent, "claude", authMeta)
		if err != nil {
			t.Fatalf("hasRequiredAuthCredentials failed: %v", err)
		}
		if !hasCreds {
			t.Error("expected hasRequiredAuthCredentials to return true — agent has GCPIdentity with assign mode, vertex-ai should be satisfied")
		}
	})

	t.Run("passthrough mode: autodetect picks vertex-ai without project SA", func(t *testing.T) {
		agent := &store.Agent{
			ID:        tid("agent-passthrough-noSA"),
			Name:      "passthrough-agent",
			Slug:      "passthrough-agent",
			OwnerID:   tid("user-1"),
			ProjectID: projectID,
			AppliedConfig: &store.AgentAppliedConfig{
				GCPIdentity: &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModePassthrough,
				},
			},
		}

		hasCreds, err := srv.hasRequiredAuthCredentials(ctx, agent, "claude", authMeta)
		if err != nil {
			t.Fatalf("hasRequiredAuthCredentials failed: %v", err)
		}
		if !hasCreds {
			t.Error("expected hasRequiredAuthCredentials to return true — agent has GCPIdentity with passthrough mode, vertex-ai should be satisfied")
		}
	})

	t.Run("no GCPIdentity: falls back to projectHasVerifiedGCPSA (returns false)", func(t *testing.T) {
		agent := &store.Agent{
			ID:            tid("agent-no-identity"),
			Name:          "no-identity-agent",
			Slug:          "no-identity-agent",
			OwnerID:       tid("user-1"),
			ProjectID:     projectID,
			AppliedConfig: &store.AgentAppliedConfig{},
		}

		hasCreds, err := srv.hasRequiredAuthCredentials(ctx, agent, "claude", authMeta)
		if err != nil {
			t.Fatalf("hasRequiredAuthCredentials failed: %v", err)
		}
		if hasCreds {
			t.Error("expected hasRequiredAuthCredentials to return false — no GCPIdentity and no project SA")
		}
	})

	t.Run("block mode: does not satisfy GCP SA check", func(t *testing.T) {
		agent := &store.Agent{
			ID:        tid("agent-block-noSA"),
			Name:      "block-agent",
			Slug:      "block-agent",
			OwnerID:   tid("user-1"),
			ProjectID: projectID,
			AppliedConfig: &store.AgentAppliedConfig{
				GCPIdentity: &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModeBlock,
				},
			},
		}

		hasCreds, err := srv.hasRequiredAuthCredentials(ctx, agent, "claude", authMeta)
		if err != nil {
			t.Fatalf("hasRequiredAuthCredentials failed: %v", err)
		}
		if hasCreds {
			t.Error("expected hasRequiredAuthCredentials to return false — block mode should not satisfy GCP SA check")
		}
	})

	t.Run("explicit auth type with assign mode: file secrets skipped", func(t *testing.T) {
		// When an explicit auth type is set AND the agent has GCPIdentity with
		// assign mode, the second gcpSAAssigned computation (file-secret check)
		// should also detect the agent identity and skip the gcloud-adc file
		// requirement. We provide env vars so the env-var check passes and the
		// test reaches the file-secret check (fix site 2).
		agent := &store.Agent{
			ID:        tid("agent-explicit-assign"),
			Name:      "explicit-assign-agent",
			Slug:      "explicit-assign-agent",
			OwnerID:   tid("user-1"),
			ProjectID: projectID,
			AppliedConfig: &store.AgentAppliedConfig{
				HarnessAuth: "vertex-ai",
				Env: map[string]string{
					"GOOGLE_CLOUD_PROJECT": "my-project",
					"GOOGLE_CLOUD_REGION":  "us-central1",
				},
				GCPIdentity: &store.GCPIdentityConfig{
					MetadataMode: store.GCPMetadataModeAssign,
				},
			},
		}

		hasCreds, err := srv.hasRequiredAuthCredentials(ctx, agent, "claude", authMeta)
		if err != nil {
			t.Fatalf("hasRequiredAuthCredentials failed: %v", err)
		}
		if !hasCreds {
			t.Error("expected hasRequiredAuthCredentials to return true — explicit vertex-ai with assign mode should skip file secrets")
		}
	})
}

// TestHasRequiredAuthCredentials_ExplicitBlockIgnoresProjectSA is the
// regression test for ptone/scion#7733: an agent whose GCP identity is
// explicitly block must not count the project's verified service account,
// because the broker will block the metadata server and auto-detect api-key.
// Counting the project SA made the hub skip the no-auth fallback, so create
// failed at the broker on a missing ANTHROPIC_API_KEY.
func TestHasRequiredAuthCredentials_ExplicitBlockIgnoresProjectSA(t *testing.T) {
	srv, memStore := testServer(t)
	ctx := context.Background()

	projectID := tid("gcp-proj-block-sa")
	if err := memStore.CreateProject(ctx, &store.Project{ID: projectID, Name: "block-sa", Slug: "block-sa"}); err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}
	if err := memStore.CreateGCPServiceAccount(ctx, &store.GCPServiceAccount{
		ID:                 tid("sa-block-sa"),
		Scope:              "project",
		ScopeID:            projectID,
		Email:              "agent@proj.iam.gserviceaccount.com",
		ProjectID:          "proj",
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: "verified",
		CreatedBy:          tid("user-1"),
		CreatedAt:          time.Now(),
	}); err != nil {
		t.Fatalf("CreateGCPServiceAccount failed: %v", err)
	}

	authMeta := &config.HarnessAuthMetadata{
		Types: map[string]api.HarnessAuthTypeMetadata{
			"vertex-ai": {
				RequiredEnv: []api.HarnessAuthEnvRequirement{
					{AnyOf: []string{"GOOGLE_CLOUD_PROJECT"}},
				},
				RequiredFiles: []api.HarnessAuthFileRequirement{
					{
						Name:                                 "gcloud-adc",
						Type:                                 "file",
						AlternativeEnvKeys:                   []string{"GOOGLE_APPLICATION_CREDENTIALS"},
						SkippedWhenGCPServiceAccountAssigned: true,
						Required:                             true,
					},
				},
			},
			"api-key": {
				RequiredEnv: []api.HarnessAuthEnvRequirement{
					{AnyOf: []string{"ANTHROPIC_API_KEY"}},
				},
			},
		},
	}

	block := &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModeBlock}
	tests := []struct {
		name string
		cfg  *store.AgentAppliedConfig
		want bool
	}{
		{
			name: "auto-detect, explicit block: project SA ignored",
			cfg:  &store.AgentAppliedConfig{GCPIdentity: block},
			want: false,
		},
		{
			name: "explicit vertex-ai, explicit block: gcloud-adc still required",
			cfg: &store.AgentAppliedConfig{
				HarnessAuth: "vertex-ai",
				Env:         map[string]string{"GOOGLE_CLOUD_PROJECT": "proj"},
				GCPIdentity: block,
			},
			want: false,
		},
		{
			name: "auto-detect, assign: agent identity counts",
			cfg: &store.AgentAppliedConfig{GCPIdentity: &store.GCPIdentityConfig{
				MetadataMode: store.GCPMetadataModeAssign,
			}},
			want: true,
		},
		{
			name: "auto-detect, passthrough: agent identity counts",
			cfg: &store.AgentAppliedConfig{GCPIdentity: &store.GCPIdentityConfig{
				MetadataMode: store.GCPMetadataModePassthrough,
			}},
			want: true,
		},
		{
			// Unchanged by #7733: the hub cannot see the broker runtime, so a
			// nil identity still counts the project SA.
			name: "auto-detect, nil identity: project SA still counts",
			cfg:  &store.AgentAppliedConfig{},
			want: true,
		},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			agent := &store.Agent{
				ID:            tid(fmt.Sprintf("agent-block-sa-%d", i)),
				Name:          "block-sa-agent",
				Slug:          "block-sa-agent",
				OwnerID:       tid("user-1"),
				ProjectID:     projectID,
				AppliedConfig: tc.cfg,
			}
			got, err := srv.hasRequiredAuthCredentials(ctx, agent, "claude", authMeta)
			if err != nil {
				t.Fatalf("hasRequiredAuthCredentials failed: %v", err)
			}
			if got != tc.want {
				t.Errorf("hasRequiredAuthCredentials = %v, want %v", got, tc.want)
			}
		})
	}
}

func loadShippedHarnessAuthMetaForNoAuthTest(t *testing.T, harnessName string) *config.HarnessAuthMetadata {
	t.Helper()
	data, err := fs.ReadFile(harnessesEmbed.FS, harnessName+"/config.yaml")
	if err != nil {
		t.Fatalf("read embedded %s/config.yaml: %v", harnessName, err)
	}
	entry, err := config.ParseHarnessConfigYAML(data)
	if err != nil || entry.Auth == nil {
		t.Fatalf("parse embedded %s/config.yaml: %v", harnessName, err)
	}
	return entry.Auth
}

func writeTestHomeFile(t *testing.T, home, rel, content string) {
	t.Helper()
	p := filepath.Join(home, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

// TestAutoNoAuthFallback_ColocatedWorkstationHostLoginFiles verifies that the
// Hub's auto no-auth fallback (resolveDerivedConfig -> hasRequiredAuthCredentials)
// treats a shipped harness's declared host login file as a credential ONLY on
// an eligible co-located workstation start, and leaves hosted, remote-broker,
// dev-auth-off, use_host_credentials=false, malformed-settings, non-shipped,
// and gcloud-adc paths unchanged.
func TestAutoNoAuthFallback_ColocatedWorkstationHostLoginFiles(t *testing.T) {
	ctx := context.Background()
	embeddedBrokerID := tid("embedded-broker")
	remoteBrokerID := tid("remote-broker")

	newServer := func(t *testing.T, workstation, devAuth bool) (*Server, store.Store, *store.Project) {
		t.Helper()
		s, err := newTestStore(t, ":memory:")
		if err != nil {
			t.Fatalf("newTestStore: %v", err)
		}
		cfg := testServerConfig()
		cfg.Workstation = workstation
		if !devAuth {
			cfg.DevAuthToken = ""
		}
		srv, memStore := testServerWithStoreConfig(t, s, cfg)
		srv.SetEmbeddedBrokerID(embeddedBrokerID)
		project := &store.Project{
			ID:   tid("proj-host-login"),
			Name: "host-login-project",
			Slug: "host-login-project",
		}
		if err := memStore.CreateProject(ctx, project); err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		return srv, memStore, project
	}

	registerDropToShellHC := func(t *testing.T, memStore store.Store, slug, harnessName string, authMeta *config.HarnessAuthMetadata) {
		t.Helper()
		if err := memStore.CreateHarnessConfig(ctx, &store.HarnessConfig{
			ID:      tid("hc-" + slug),
			Name:    slug,
			Slug:    slug,
			Harness: harnessName,
			Scope:   store.HarnessConfigScopeGlobal,
			Status:  store.HarnessConfigStatusActive,
			Config: &store.HarnessConfigData{
				Harness:        harnessName,
				NoAuthBehavior: "drop-to-shell",
				AuthMeta:       authMeta,
			},
		}); err != nil {
			t.Fatalf("CreateHarnessConfig(%s): %v", slug, err)
		}
	}

	runFallback := func(t *testing.T, srv *Server, project *store.Project, hcSlug, brokerID string) *store.Agent {
		t.Helper()
		agent := &store.Agent{
			ID:              tid("agent-" + hcSlug),
			Name:            "agent-" + hcSlug,
			Slug:            "agent-" + hcSlug,
			OwnerID:         tid("user-1"),
			ProjectID:       project.ID,
			RuntimeBrokerID: brokerID,
			AppliedConfig: &store.AgentAppliedConfig{
				HarnessConfig: hcSlug,
			},
		}
		if err := srv.resolveDerivedConfig(ctx, agent, project, nil); err != nil {
			t.Fatalf("resolveDerivedConfig: %v", err)
		}
		return agent
	}

	t.Run("eligible co-located workstation skips no-auth fallback when host login file exists", func(t *testing.T) {
		for _, tc := range []struct {
			harnessName string
			relPath     string
			content     string
		}{
			{"antigravity", filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token"), `{"refresh_token":"placeholder"}`},
			{"claude", filepath.Join(".claude", ".credentials.json"), `{"oauth":"placeholder"}`},
			{"codex", filepath.Join(".codex", "auth.json"), `{"token":"placeholder"}`},
			{"copilot", filepath.Join(".copilot", "config.json"), `{"copilot_tokens":{"https://github.com:octo":"placeholder"}}`},
		} {
			t.Run(tc.harnessName, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				writeTestHomeFile(t, home, tc.relPath, tc.content)

				srv, memStore, project := newServer(t, true, true)
				registerDropToShellHC(t, memStore, tc.harnessName, tc.harnessName, loadShippedHarnessAuthMetaForNoAuthTest(t, tc.harnessName))

				agent := runFallback(t, srv, project, tc.harnessName, embeddedBrokerID)
				if agent.AppliedConfig.NoAuth {
					t.Errorf("NoAuth = true, want false when host login file %s exists on eligible co-located workstation", tc.relPath)
				}
				if agent.AppliedConfig.HarnessAuth != "" {
					t.Errorf("HarnessAuth = %q, want empty", agent.AppliedConfig.HarnessAuth)
				}
			})
		}
	})

	t.Run("eligible co-located workstation falls back to no-auth when host login file is absent", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		srv, memStore, project := newServer(t, true, true)
		registerDropToShellHC(t, memStore, "claude", "claude", loadShippedHarnessAuthMetaForNoAuthTest(t, "claude"))

		agent := runFallback(t, srv, project, "claude", embeddedBrokerID)
		if !agent.AppliedConfig.NoAuth || agent.AppliedConfig.HarnessAuth != harness.AuthTypeNone {
			t.Errorf("got NoAuth=%v HarnessAuth=%q, want true / %q", agent.AppliedConfig.NoAuth, agent.AppliedConfig.HarnessAuth, harness.AuthTypeNone)
		}
	})

	t.Run("eligible co-located workstation falls back to no-auth for copilot settings-only file", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeTestHomeFile(t, home, filepath.Join(".copilot", "config.json"), `{"trusted_folders":["/src"],"logged_in_users":[{"host":"https://github.com","login":"octo"}]}`)

		srv, memStore, project := newServer(t, true, true)
		registerDropToShellHC(t, memStore, "copilot", "copilot", loadShippedHarnessAuthMetaForNoAuthTest(t, "copilot"))

		agent := runFallback(t, srv, project, "copilot", embeddedBrokerID)
		if !agent.AppliedConfig.NoAuth || agent.AppliedConfig.HarnessAuth != harness.AuthTypeNone {
			t.Errorf("got NoAuth=%v HarnessAuth=%q, want true / %q for settings-only copilot config", agent.AppliedConfig.NoAuth, agent.AppliedConfig.HarnessAuth, harness.AuthTypeNone)
		}
	})

	t.Run("ineligible starts still fall back to no-auth even when host login file exists", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			workstation bool
			devAuth     bool
			brokerID    string
			settings    string
		}{
			{"hosted mode", false, true, embeddedBrokerID, ""},
			{"hosted mode without dev auth", false, false, embeddedBrokerID, ""},
			{"workstation without dev auth", true, false, embeddedBrokerID, ""},
			{"remote broker", true, true, remoteBrokerID, ""},
			{"unassigned broker", true, true, "", ""},
			{"use_host_credentials false", true, true, embeddedBrokerID, "schema_version: \"1\"\nuse_host_credentials: false\n"},
			{"malformed settings fails closed", true, true, embeddedBrokerID, ":\x00invalid: [yaml"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				writeTestHomeFile(t, home, filepath.Join(".claude", ".credentials.json"), `{"oauth":"placeholder"}`)
				if tc.settings != "" {
					writeTestHomeFile(t, home, filepath.Join(".scion", "settings.yaml"), tc.settings)
				}

				srv, memStore, project := newServer(t, tc.workstation, tc.devAuth)
				registerDropToShellHC(t, memStore, "claude", "claude", loadShippedHarnessAuthMetaForNoAuthTest(t, "claude"))

				agent := runFallback(t, srv, project, "claude", tc.brokerID)
				if !agent.AppliedConfig.NoAuth || agent.AppliedConfig.HarnessAuth != harness.AuthTypeNone {
					t.Errorf("%s: got NoAuth=%v HarnessAuth=%q, want true / %q", tc.name, agent.AppliedConfig.NoAuth, agent.AppliedConfig.HarnessAuth, harness.AuthTypeNone)
				}
			})
		}
	})

	t.Run("non-shipped arbitrary host file does not satisfy fallback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeTestHomeFile(t, home, filepath.Join(".ssh", "id_ed25519"), "PRIVATE KEY")

		customMeta := &config.HarnessAuthMetadata{
			Types: map[string]api.HarnessAuthTypeMetadata{
				"auth-file": {
					RequiredFiles: []api.HarnessAuthFileRequirement{
						{Name: "SSH_KEY", Type: "file", Field: "SSHKeyFile", TargetSuffix: "/.ssh/id_ed25519"},
					},
				},
			},
		}
		srv, memStore, project := newServer(t, true, true)
		registerDropToShellHC(t, memStore, "custom-ssh", "custom", customMeta)

		agent := runFallback(t, srv, project, "custom-ssh", embeddedBrokerID)
		if !agent.AppliedConfig.NoAuth || agent.AppliedConfig.HarnessAuth != harness.AuthTypeNone {
			t.Errorf("got NoAuth=%v HarnessAuth=%q, want true / %q for non-shipped host file", agent.AppliedConfig.NoAuth, agent.AppliedConfig.HarnessAuth, harness.AuthTypeNone)
		}
	})

	t.Run("host gcloud-adc file alone does not satisfy fallback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		writeTestHomeFile(t, home, filepath.Join(".config", "gcloud", "application_default_credentials.json"), `{"type":"authorized_user"}`)

		adcMeta := &config.HarnessAuthMetadata{
			Types: map[string]api.HarnessAuthTypeMetadata{
				"vertex-ai": {
					RequiredFiles: []api.HarnessAuthFileRequirement{
						{
							Name:         "gcloud-adc",
							Type:         "file",
							Field:        "GoogleAppCredentials",
							TargetSuffix: "/.config/gcloud/application_default_credentials.json",
						},
					},
				},
			},
		}
		srv, memStore, project := newServer(t, true, true)
		registerDropToShellHC(t, memStore, "adc-only", "claude", adcMeta)

		agent := runFallback(t, srv, project, "adc-only", embeddedBrokerID)
		if !agent.AppliedConfig.NoAuth || agent.AppliedConfig.HarnessAuth != harness.AuthTypeNone {
			t.Errorf("got NoAuth=%v HarnessAuth=%q, want true / %q when only gcloud-adc exists on host", agent.AppliedConfig.NoAuth, agent.AppliedConfig.HarnessAuth, harness.AuthTypeNone)
		}
	})
}
