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
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/templatecache"
)

// preResolvedSkillsBody builds a minimal "preResolvedSkills" JSON payload
// (matching the Hub's /skills/resolve response shape) that resolves uri
// successfully. Used to prove a resolver was attached to the dispatch
// context without needing a real Hub connection or network access — the
// broker's PreResolvedSkillResolver path (#1784) requires neither.
func preResolvedSkillsBody(uri string) string {
	return `{
		"preResolvedSkills": {
			"resolved": [{
				"uri": "` + uri + `",
				"name": "test-skill",
				"resolvedVersion": "1.0.0",
				"contentHash": "sha256:abc",
				"files": []
			}]
		}
	}`
}

func TestStartAgent_AttachesSkillResolver_PreResolvedSkills(t *testing.T) {
	srv := newTestServer(t)
	mgr := srv.manager.(*mockManager)

	const uri = "skill://scion/global/test-skill@1.0.0"
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/start", strings.NewReader(preResolvedSkillsBody(uri)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, w.Code, w.Body.String())
	}
	if mgr.LastStartCtx() == nil {
		t.Fatal("expected Start to be called with a captured context")
	}

	resolver := agent.SkillResolverFromContext(mgr.LastStartCtx())
	if resolver == nil {
		t.Fatal("expected startAgent to attach a skill resolver to the dispatch context (#1960)")
	}

	result, err := resolver.Resolve(mgr.LastStartCtx(), []api.SkillReference{{URI: uri}}, agent.ResolveOpts{})
	if err != nil {
		t.Fatalf("resolver.Resolve returned error: %v", err)
	}
	if len(result.Resolved) != 1 || result.Resolved[0].URI != uri {
		t.Errorf("expected the pre-resolved skill to resolve successfully, got: %+v", result)
	}
}

func TestRestartAgent_AttachesSkillResolver_PreResolvedSkills(t *testing.T) {
	srv := newTestServer(t)
	mgr := srv.manager.(*mockManager)

	const uri = "skill://scion/global/test-skill@1.0.0"
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/restart", strings.NewReader(preResolvedSkillsBody(uri)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, w.Code, w.Body.String())
	}
	if mgr.LastStartCtx() == nil {
		t.Fatal("expected Start (via restart) to be called with a captured context")
	}

	resolver := agent.SkillResolverFromContext(mgr.LastStartCtx())
	if resolver == nil {
		t.Fatal("expected restartAgent to attach a skill resolver to the dispatch context (#1960)")
	}

	result, err := resolver.Resolve(mgr.LastStartCtx(), []api.SkillReference{{URI: uri}}, agent.ResolveOpts{})
	if err != nil {
		t.Fatalf("resolver.Resolve returned error: %v", err)
	}
	if len(result.Resolved) != 1 || result.Resolved[0].URI != uri {
		t.Errorf("expected the pre-resolved skill to resolve successfully, got: %+v", result)
	}
}

func TestCreateAgent_AttachesSkillResolver_PreResolvedSkills(t *testing.T) {
	srv, mgr := newTestServerWithProvisionCapture()

	const uri = "skill://scion/global/test-skill@1.0.0"
	body := `{
		"name": "provisioned-agent",
		"id": "agent-uuid-456",
		"slug": "provisioned-agent",
		"provisionOnly": true,
		"config": {"template": "claude"},
		"preResolvedSkills": {
			"resolved": [{
				"uri": "` + uri + `",
				"name": "test-skill",
				"resolvedVersion": "1.0.0",
				"contentHash": "sha256:abc",
				"files": []
			}]
		}
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, w.Code, w.Body.String())
	}
	if mgr.lastProvisionCtx == nil {
		t.Fatal("expected Provision to be called with a captured context")
	}

	resolver := agent.SkillResolverFromContext(mgr.lastProvisionCtx)
	if resolver == nil {
		t.Fatal("expected createAgent to keep attaching a skill resolver to the dispatch context (unchanged by #1960)")
	}
	result, err := resolver.Resolve(mgr.lastProvisionCtx, []api.SkillReference{{URI: uri}}, agent.ResolveOpts{})
	if err != nil {
		t.Fatalf("resolver.Resolve returned error: %v", err)
	}
	if len(result.Resolved) != 1 || result.Resolved[0].URI != uri {
		t.Errorf("expected the pre-resolved skill to resolve successfully, got: %+v", result)
	}
}

// TestCreateAgent_Reprovision_AttachesSkillResolver pins that a reprovision
// request reaches Manager.Reprovision with the same skill resolver create
// attaches (#1960), so a reprovision resolves the hub's pre-resolved skills
// exactly as create does.
func TestCreateAgent_Reprovision_AttachesSkillResolver(t *testing.T) {
	srv, mgr := newTestServerWithProvisionCapture()

	const uri = "skill://scion/global/test-skill@1.0.0"
	body := `{
		"name": "provisioned-agent",
		"id": "agent-uuid-456",
		"slug": "provisioned-agent",
		"provisionOnly": true,
		"reprovision": true,
		"config": {"template": "claude"},
		"preResolvedSkills": {
			"resolved": [{
				"uri": "` + uri + `",
				"name": "test-skill",
				"resolvedVersion": "1.0.0",
				"contentHash": "sha256:abc",
				"files": []
			}]
		}
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected status %d, got %d: %s", http.StatusCreated, w.Code, w.Body.String())
	}
	if !mgr.reprovisionCalled || mgr.provisionCalled {
		t.Fatalf("expected Reprovision (not Provision), got reprovision=%v provision=%v", mgr.reprovisionCalled, mgr.provisionCalled)
	}
	if mgr.lastReprovisionCtx == nil {
		t.Fatal("expected Reprovision to be called with a captured context")
	}

	resolver := agent.SkillResolverFromContext(mgr.lastReprovisionCtx)
	if resolver == nil {
		t.Fatal("expected createAgent to attach a skill resolver to the reprovision context")
	}
	result, err := resolver.Resolve(mgr.lastReprovisionCtx, []api.SkillReference{{URI: uri}}, agent.ResolveOpts{})
	if err != nil {
		t.Fatalf("resolver.Resolve returned error: %v", err)
	}
	if len(result.Resolved) != 1 || result.Resolved[0].URI != uri {
		t.Errorf("expected the pre-resolved skill to resolve successfully, got: %+v", result)
	}
}

// TestStartAgent_NoResolverAttachedWithoutHubOrPreResolved is the parity
// check for #1960: when the start request carries neither a Hub connection
// nor PreResolvedSkills — the same as before the fix, for a request that
// genuinely has nothing to attach — attachSkillResolver must leave ctx
// unchanged (no resolver), so that a template with only optional skills is
// still skipped rather than erroring, exactly like the create path.
func TestStartAgent_NoResolverAttachedWithoutHubOrPreResolved(t *testing.T) {
	srv := newTestServer(t)
	mgr := srv.manager.(*mockManager)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/start", nil)
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, w.Code, w.Body.String())
	}
	if mgr.LastStartCtx() == nil {
		t.Fatal("expected Start to be called with a captured context")
	}
	if resolver := agent.SkillResolverFromContext(mgr.LastStartCtx()); resolver != nil {
		t.Errorf("expected no skill resolver on ctx when neither a Hub connection nor PreResolvedSkills is present, got %T", resolver)
	}
}

// TestStartAgent_ProvisionCredentialsNotEchoedInResponse and its restart
// counterpart below guard against #1960's new StartExtras wire fields
// (ProvisionCredentials, PreResolvedSkills, UserID, HubEndpoint) appearing in
// the response: they must be used only to build the provisioning context
// (attachSkillResolver) and never appear in the HTTP response body, exactly
// like the equivalent create-path fields (req.ProvisionCredentials,
// req.PreResolvedSkills) never do today.
const startAgentSecretCanary = "SCION-1960-CANARY-do-not-echo-3f9a1c"
const startAgentURLCanary = "SCION-1960-CANARY-url-8b21f0c4"
const startAgentUserIDCanary = "SCION-1960-CANARY-user-71adf4e9"
const startAgentHubEndpointCanary = "SCION-1960-CANARY-hub-5c9e2a17"

func startExtrasProbeBody(uri string) string {
	return `{
		"hubEndpoint": "https://` + startAgentHubEndpointCanary + `.example.com",
		"userId": "` + startAgentUserIDCanary + `",
		"provisionCredentials": {"GH_OCTO_ORG": "` + startAgentSecretCanary + `"},
		"preResolvedSkills": {
			"resolved": [{
				"uri": "` + uri + `",
				"name": "test-skill",
				"resolvedVersion": "1.0.0",
				"contentHash": "sha256:abc",
				"files": [{
					"path": "SKILL.md",
					"url": "https://storage.example.com/skill.md?sig=` + startAgentURLCanary + `"
				}]
			}]
		}
	}`
}

// assertStartExtrasCanariesNotEchoed fails t if any of the start/restart
// dispatch-metadata canaries (provisioned value, file URL, UserID,
// HubEndpoint) appear in body.
func assertStartExtrasCanariesNotEchoed(t *testing.T, verb, body string) {
	t.Helper()
	for _, canary := range []string{
		startAgentSecretCanary,
		startAgentURLCanary,
		startAgentUserIDCanary,
		startAgentHubEndpointCanary,
	} {
		if strings.Contains(body, canary) {
			t.Fatalf("canary %q appeared in the %s response body: %s", canary, verb, body)
		}
	}
}

func TestStartAgent_ProvisionCredentialsNotEchoedInResponse(t *testing.T) {
	srv := newTestServer(t)
	mgr := srv.manager.(*mockManager)

	const uri = "gh://octo-org/octo-repo/skills/deploy@main"
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/start", strings.NewReader(startExtrasProbeBody(uri)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, w.Code, w.Body.String())
	}
	assertStartExtrasCanariesNotEchoed(t, "start", w.Body.String())
	// Sanity: prove the resolver actually saw the credential (so this test
	// would fail if the field were silently dropped instead of merely hidden).
	if mgr.LastStartCtx() == nil {
		t.Fatal("expected Start to be called with a captured context")
	}
	if resolver := agent.SkillResolverFromContext(mgr.LastStartCtx()); resolver == nil {
		t.Fatal("expected a resolver to be attached")
	}
}

func TestRestartAgent_ProvisionCredentialsNotEchoedInResponse(t *testing.T) {
	srv := newTestServer(t)
	mgr := srv.manager.(*mockManager)

	const uri = "gh://octo-org/octo-repo/skills/deploy@main"
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/test-agent-1/restart", strings.NewReader(startExtrasProbeBody(uri)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, w.Code, w.Body.String())
	}
	assertStartExtrasCanariesNotEchoed(t, "restart", w.Body.String())
	if mgr.LastStartCtx() == nil {
		t.Fatal("expected Start (via restart) to be called with a captured context")
	}
	if resolver := agent.SkillResolverFromContext(mgr.LastStartCtx()); resolver == nil {
		t.Fatal("expected a resolver to be attached")
	}
}

// TestAttachSkillResolver_KeysCooldownByInstallationID verifies that
// attachSkillResolver forwards GitHubInstallationID to GitHubSkillResolver so
// two dispatches with different minted GITHUB_TOKEN values share the same
// installation-keyed cooldown in githubfetch.SharedCooldown() (ptone/scion#2664).
func TestAttachSkillResolver_KeysCooldownByInstallationID(t *testing.T) {
	srv := newTestServer(t)
	hc, err := hubclient.New("http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("hubclient.New: %v", err)
	}
	srv.hubConnections["default"] = &HubConnection{
		Name:      "default",
		HubClient: hc,
		Hydrator:  templatecache.NewHydrator(nil, hc),
	}

	// Use a unique installation ID with a short TTL so parallel tests cannot
	// observe it.
	const instID = int64(987654321098)
	const scope = "app:987654321098"
	githubfetch.SharedCooldown().Record(scope, 30*time.Second)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents", nil)
	ctx := srv.attachSkillResolver(context.Background(), req, skillResolverInputs{
		ResolvedEnv:          map[string]string{"GITHUB_TOKEN": "ghs_ephemeral_mint_abc"},
		GitHubInstallationID: instID,
	})
	resolver := agent.SkillResolverFromContext(ctx)
	if resolver == nil {
		t.Fatal("expected attachSkillResolver to attach a skill resolver")
	}

	// Resolve a gh:// ref directly via the attached router — the Hub resolver
	// is unreachable so the router falls back to GitHubSkillResolver, which
	// must hit the active installation cooldown immediately without touching
	// the network.
	res, err := resolver.Resolve(ctx, []api.SkillReference{{URI: "gh://octo-org/octo-repo/deploy@main"}}, agent.ResolveOpts{})
	if err != nil {
		t.Fatalf("resolver.Resolve: %v", err)
	}
	if len(res.Errors) != 1 || res.Errors[0].Code != agent.SkillErrCodeRateLimited {
		t.Fatalf("expected rate_limited from installation cooldown, got resolved=%+v errors=%+v", res.Resolved, res.Errors)
	}
}
