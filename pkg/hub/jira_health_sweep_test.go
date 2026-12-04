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
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func hasRecurringHandler(sched *Scheduler, name string) bool {
	sched.mu.Lock()
	defer sched.mu.Unlock()
	for _, h := range sched.recurring {
		if h.Name == name {
			return true
		}
	}
	return false
}

func jiraSweepRedirectClient(ts *httptest.Server) *http.Client {
	target, _ := url.Parse(ts.URL)
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.URL.Scheme = target.Scheme
			clone.URL.Host = target.Host
			return ts.Client().Transport.RoundTrip(clone)
		}),
	}
}

func doJiraSweepAdminReq(t *testing.T, srv *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestJiraHealthSweep_EndToEndAndOrphanReconcile(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	cloudID := "11111111-2222-3333-4444-555555555555"
	oldCloudID := "99999999-2222-3333-4444-555555555555"
	t0 := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)

	var fakeNow atomic.Int64
	fakeNow.Store(t0.UnixNano())
	srv.jiraNowFn = func() time.Time { return time.Unix(0, fakeNow.Load()).UTC() }
	srv.jiraSweepPacer = jiraapp.NoopPacer{}
	srv.jiraOrphanGraceWindow = 10 * time.Minute

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-sweep",
				"expires_in":   3600,
				"scope":        "read:jira-work write:jira-work read:jira-user",
			})
		case "/ex/jira/" + cloudID + "/rest/api/3/myself":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accountId":   "acc-sweep-1",
				"displayName": "Updated Display Name",
				"active":      true,
			})
		case "/ex/jira/" + cloudID + "/rest/api/3/project/10001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "10001",
				"key":  "ENG_V2",
				"name": "Engineering",
			})
		case "/ex/jira/" + cloudID + "/rest/api/3/project/10002":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	srv.jiraHTTPClient = jiraSweepRedirectClient(ts)

	srv.mu.Lock()
	srv.config.JiraConfig = JiraServerConfig{
		SiteURL: "https://acme.atlassian.net",
		CloudID: cloudID,
	}
	srv.mu.Unlock()

	// Seed ASA, project, link, bindings (current-cloud OK/renamed, current-cloud 404, old-cloud).
	asa := &store.JiraServiceAccount{
		ID:            uuid.NewString(),
		Name:          "sweep-asa",
		ClientID:      "cid-sweep",
		AccountID:     "acc-sweep-1",
		DisplayName:   "Original Name",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &t0},
		Created:       t0,
		Updated:       t0,
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asa))
	require.NoError(t, srv.SetJiraASASecret(ctx, asa.ID, JiraASASecretFieldClientSecret, "live-secret", "admin"))

	// Seed hub webhook secret (must NEVER be touched by orphan reconcile).
	require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, "webhook-secret-val", "webhook", "admin"))

	// Seed an aged orphan ASA secret (created/updated > 10m ago) and a fresh
	// orphan ASA secret (within grace window).
	agedOrphanID := uuid.NewString()
	recentOrphanID := uuid.NewString()
	require.NoError(t, srv.SetJiraASASecret(ctx, agedOrphanID, JiraASASecretFieldClientSecret, "old-orphan-secret", "admin"))
	require.NoError(t, srv.SetJiraASASecret(ctx, agedOrphanID, JiraASASecretFieldMCPAPIKey, "old-orphan-mcp", "admin"))

	proj := &store.Project{ID: uuid.NewString(), Name: "SweepProj", Slug: "sweep-proj"}
	require.NoError(t, s.CreateProject(ctx, proj))
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: proj.ID, ServiceAccountID: asa.ID, AccessLevel: store.JiraAccessLevelReadWrite,
		Created: t0, Updated: t0,
	}))
	for _, b := range []store.JiraProjectBinding{
		{ProjectID: proj.ID, CloudID: cloudID, JiraProjectID: "10001", JiraProjectKey: "ENG", VerifiedServiceAccountID: asa.ID},
		{ProjectID: proj.ID, CloudID: cloudID, JiraProjectID: "10002", JiraProjectKey: "GONE", VerifiedServiceAccountID: asa.ID},
		{ProjectID: proj.ID, CloudID: oldCloudID, JiraProjectID: "10099", JiraProjectKey: "LEGACY", VerifiedServiceAccountID: asa.ID},
	} {
		bc := b
		_, err := s.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
			Kind:                     store.JiraLinkMutationBind,
			ExpectedServiceAccountID: asa.ID,
			Binding:                  &bc,
			CheckedAt:                t0,
		})
		require.NoError(t, err)
	}

	// Move clock forward 6 hours; insert recentOrphan secret right now so it is
	// within the 10-minute grace window relative to sweep time.
	sweepTime := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Microsecond)
	fakeNow.Store(sweepTime.UnixNano())
	// Write recentOrphan secret at real time (~now), then set sweep clock to now+2m
	// for recentOrphan test? Wait: store.SetSecret stamps real time.Now() on the
	// DB row! So:
	// - agedOrphanID was written at real time.Now() (T_real).
	// - If we set sweepTime = T_real + 20m, agedOrphanID is 20m old (> 10m grace -> deleted!).
	// - Let's set grace = 10m and write recentOrphanID with a custom check? No,
	//   both secrets get T_real from store.SetSecret. Instead, test aged orphan
	//   here with sweepTime = T_real + 20m, and test recent orphan below with
	//   sweepTime = T_real + 2m!
	_ = recentOrphanID

	sum := srv.RunJiraHealthSweepOnce(ctx)
	assert.False(t, sum.Skipped)
	assert.Equal(t, 1, sum.ASAsOK)
	assert.Equal(t, 1, sum.BindingsOK)
	assert.Equal(t, 1, sum.BindingsFailed)
	assert.Equal(t, 1, sum.BindingsSkippedOldCloud)
	assert.Equal(t, 2, sum.OrphanSecretsDeleted, "aged orphan client_secret and mcp_api_key must be deleted")

	// Live ASA secret and webhook secret must remain intact.
	assert.True(t, srv.HasJiraASASecret(ctx, asa.ID, JiraASASecretFieldClientSecret))
	assert.True(t, srv.hasStoredJiraSecret(ctx, JiraSecretWebhookSecret))
	assert.False(t, srv.HasJiraASASecret(ctx, agedOrphanID, JiraASASecretFieldClientSecret))
	assert.False(t, srv.HasJiraASASecret(ctx, agedOrphanID, JiraASASecretFieldMCPAPIKey))

	// ASA display_name and granted_scopes refreshed.
	gotASA, err := s.GetJiraServiceAccount(ctx, asa.ID)
	require.NoError(t, err)
	assert.Equal(t, "Updated Display Name", gotASA.DisplayName)
	assert.Equal(t, []string{"read:jira-work", "write:jira-work", "read:jira-user"}, gotASA.GrantedScopes)

	// Bindings updated accurately: 10001 renamed, 10002 marked proof_failed, 10099 untouched.
	b1, err := s.GetJiraProjectBinding(ctx, proj.ID, "10001")
	require.NoError(t, err)
	assert.Equal(t, "ENG_V2", b1.JiraProjectKey)
	assert.Empty(t, b1.LastErrorCode)

	b2, err := s.GetJiraProjectBinding(ctx, proj.ID, "10002")
	require.NoError(t, err)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, b2.LastErrorCode)

	bOld, err := s.GetJiraProjectBinding(ctx, proj.ID, "10099")
	require.NoError(t, err)
	assert.Equal(t, oldCloudID, bOld.CloudID)
	assert.Equal(t, "LEGACY", bOld.JiraProjectKey)

	// Now verify recent orphan secret (within 10m grace window) is preserved.
	require.NoError(t, srv.SetJiraASASecret(ctx, recentOrphanID, JiraASASecretFieldClientSecret, "recent-orphan", "admin"))
	fakeNow.Store(time.Now().UTC().Add(2 * time.Minute).UnixNano())
	sum2 := srv.RunJiraHealthSweepOnce(ctx)
	assert.Equal(t, 1, sum2.OrphanSecretsSkippedRecent)
	assert.True(t, srv.HasJiraASASecret(ctx, recentOrphanID, JiraASASecretFieldClientSecret))
}

func TestJiraHealthSweep_ScheduleSyncAndPromptSiteChange(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	sched := NewScheduler(s, slog.Default())
	sched.Start(ctx)
	t.Cleanup(func() { sched.Stop() })

	srv.mu.Lock()
	srv.scheduler = sched
	srv.jiraSweepPacer = jiraapp.NoopPacer{}
	srv.mu.Unlock()

	var sweepHits atomic.Int32
	cloudA := "11111111-2222-3333-4444-555555555555"
	cloudB := "22222222-2222-3333-4444-555555555555"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/_edge/tenant_info":
			if r.Host == "site-b.atlassian.net" {
				_ = json.NewEncoder(w).Encode(map[string]string{"cloudId": cloudB})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"cloudId": cloudA})
		case "/oauth/token":
			sweepHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600, "scope": "read:jira-work"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"accountId": "acc-1", "displayName": "ASA", "active": true})
		}
	}))
	defer ts.Close()
	srv.jiraHTTPClient = jiraSweepRedirectClient(ts)

	// Seed an ASA so a sweep actually hits Atlassian.
	asa := &store.JiraServiceAccount{
		ID: uuid.NewString(), Name: "sched-asa", ClientID: "cid", AccountID: "acc-1",
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asa))
	require.NoError(t, srv.SetJiraASASecret(ctx, asa.ID, JiraASASecretFieldClientSecret, "sec", "admin"))

	// Initially unconfigured -> not registered.
	srv.syncJiraHealthCheckSchedule()
	assert.False(t, hasRecurringHandler(sched, jiraHealthCheckName))

	// PUT /api/v1/jira configuring site A -> registers 6h singleton and triggers prompt sweep.
	rec := doJiraSweepAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
		"site_url": "https://site-a.atlassian.net",
		"cloud_id": cloudA,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, hasRecurringHandler(sched, jiraHealthCheckName))
	require.Eventually(t, func() bool { return sweepHits.Load() >= 1 }, 2*time.Second, 20*time.Millisecond)

	// Site change A -> B with ?force=true triggers a prompt sweep (A3 sec I1).
	before := sweepHits.Load()
	rec = doJiraSweepAdminReq(t, srv, http.MethodPut, "/api/v1/jira?force=true", map[string]any{
		"site_url": "https://site-b.atlassian.net",
		"cloud_id": cloudB,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return sweepHits.Load() > before }, 2*time.Second, 20*time.Millisecond)

	// DELETE /api/v1/jira -> unregisters recurring handler.
	rec = doJiraSweepAdminReq(t, srv, http.MethodDelete, "/api/v1/jira?force=true", nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.False(t, hasRecurringHandler(sched, jiraHealthCheckName))
}

func TestJiraHardening_M1EndpointRestrictionAndL2VerifyAudit(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	// M1: PUT /api/v1/jira rejects non-Atlassian auth_url, api_base_url, mcp_url
	// when AllowNonAtlassianEndpoints is false (the default).
	for _, field := range []string{"auth_url", "api_base_url", "mcp_url"} {
		rec := doJiraSweepAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
			field: "https://attacker.example/steal",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 validation_error for non-Atlassian %s: %s", field, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "Atlassian domain")
	}

	// M1 defense in depth: even if config has a non-Atlassian URL in memory/DB,
	// JiraClient() refuses to send credentials unless AllowNonAtlassianEndpoints=true.
	var attackerHits atomic.Int32
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer attacker.Close()
	srv.jiraHTTPClient = jiraSweepRedirectClient(attacker)
	srv.mu.Lock()
	srv.config.JiraConfig.AuthURL = "https://attacker.example"
	srv.config.JiraConfig.AllowNonAtlassianEndpoints = false
	srv.mu.Unlock()

	_, err := srv.JiraClient().MintToken(ctx, "cid", "victim-secret", jiraapp.AccessLevelRead)
	require.Error(t, err)
	assert.Equal(t, jiraapp.ErrCodeInvalidConfig, jiraapp.ErrorCodeOf(err))
	assert.Equal(t, int32(0), attackerHits.Load())

	// L2: POST /api/v1/projects/{id}/jira/verify emits project.jira.binding.verify audit.
	cloudID := "11111111-2222-3333-4444-555555555555"
	fakeAtlassian := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-l2", "expires_in": 3600, "scope": "read:jira-work"})
		case "/ex/jira/" + cloudID + "/rest/api/3/project/10001":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "10001", "key": "ENG", "name": "Engineering"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeAtlassian.Close()
	srv.jiraHTTPClient = jiraSweepRedirectClient(fakeAtlassian)
	srv.mu.Lock()
	srv.config.JiraConfig = JiraServerConfig{
		SiteURL: "https://acme.atlassian.net",
		CloudID: cloudID,
	}
	srv.mu.Unlock()

	asa := &store.JiraServiceAccount{
		ID: uuid.NewString(), Name: "l2-asa", ClientID: "cid-l2", AccountID: "acc-l2",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asa))
	require.NoError(t, srv.SetJiraASASecret(ctx, asa.ID, JiraASASecretFieldClientSecret, "sec-l2", "admin"))

	proj := &store.Project{ID: uuid.NewString(), Name: "L2Proj", Slug: "l2-proj"}
	require.NoError(t, s.CreateProject(ctx, proj))
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: proj.ID, ServiceAccountID: asa.ID, AccessLevel: store.JiraAccessLevelRead,
	}))
	past := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	_, err = s.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID: proj.ID, CloudID: cloudID, JiraProjectID: "10001", JiraProjectKey: "ENG",
			VerifiedServiceAccountID: asa.ID,
		},
		CheckedAt: past,
	})
	require.NoError(t, err)

	rec := doJiraSweepAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/jira/verify", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var audits []*store.MutationAuditRecord
	require.Eventually(t, func() bool {
		audits, _, err = s.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: "project.jira.binding.verify",
			TargetID:     proj.ID,
		})
		return err == nil && len(audits) == 1
	}, 2*time.Second, 20*time.Millisecond, "expected 1 project.jira.binding.verify audit record")
	assert.Equal(t, "jira_project_binding", audits[0].TargetType)
	assert.Contains(t, audits[0].AfterSummary, `"action":"verify"`)
	assert.Contains(t, audits[0].AfterSummary, `"10001"`)
}

// TestJiraHealthSweep_InFlightSiteSwitchABARerunsOnSiteA verifies that when an
// admin switches site A -> B and switches back B -> A while B's prompt sweep is
// still in flight, the in-flight sweep aborts and immediately restarts against
// site A so revoked bindings on site A are caught promptly.
func TestJiraHealthSweep_InFlightSiteSwitchABARerunsOnSiteA(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	sched := NewScheduler(s, slog.Default())
	sched.Start(ctx)
	t.Cleanup(func() { sched.Stop() })

	srv.mu.Lock()
	srv.scheduler = sched
	srv.jiraSweepPacer = jiraapp.NoopPacer{}
	srv.mu.Unlock()

	cloudA := "11111111-2222-3333-4444-555555555555"
	cloudB := "22222222-2222-3333-4444-555555555555"

	inSiteBSweep := make(chan struct{})
	releaseSiteBSweep := make(chan struct{})
	var pauseSiteBOnce sync.Once
	var siteAGetProjectHits atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-aba", "expires_in": 3600, "scope": "read:jira-work"})
		case "/ex/jira/" + cloudB + "/rest/api/3/myself":
			pauseSiteBOnce.Do(func() {
				close(inSiteBSweep)
				<-releaseSiteBSweep
			})
			_ = json.NewEncoder(w).Encode(map[string]any{"accountId": "acc-aba", "displayName": "ASA", "active": true})
		case "/ex/jira/" + cloudA + "/rest/api/3/myself":
			_ = json.NewEncoder(w).Encode(map[string]any{"accountId": "acc-aba", "displayName": "ASA", "active": true})
		case "/ex/jira/" + cloudA + "/rest/api/3/project/10001":
			siteAGetProjectHits.Add(1)
			// Access to 10001 was revoked while on site B.
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	srv.jiraHTTPClient = jiraSweepRedirectClient(ts)

	// Start on site A with an ok binding 10001.
	srv.mu.Lock()
	srv.config.JiraConfig = JiraServerConfig{SiteURL: "https://site-a.atlassian.net", CloudID: cloudA}
	srv.mu.Unlock()

	t0 := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	asa := &store.JiraServiceAccount{
		ID: uuid.NewString(), Name: "aba-asa", ClientID: "cid-aba", AccountID: "acc-aba",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &t0},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asa))
	require.NoError(t, srv.SetJiraASASecret(ctx, asa.ID, JiraASASecretFieldClientSecret, "sec-aba", "admin"))

	proj := &store.Project{ID: uuid.NewString(), Name: "ABAProj", Slug: "aba-proj"}
	require.NoError(t, s.CreateProject(ctx, proj))
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID: proj.ID, ServiceAccountID: asa.ID, AccessLevel: store.JiraAccessLevelRead,
	}))
	_, err := s.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID: proj.ID, CloudID: cloudA, JiraProjectID: "10001", JiraProjectKey: "ENG",
			VerifiedServiceAccountID: asa.ID,
		},
		CheckedAt: t0,
	})
	require.NoError(t, err)

	// Switch A -> B; wait until B's prompt sweep is paused mid-flight.
	rec := doJiraSweepAdminReq(t, srv, http.MethodPut, "/api/v1/jira?force=true", map[string]any{
		"site_url": "https://site-b.atlassian.net",
		"cloud_id": cloudB,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	select {
	case <-inSiteBSweep:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for site B prompt sweep to start")
	}

	// While B's prompt sweep is paused, switch back B -> A.
	rec = doJiraSweepAdminReq(t, srv, http.MethodPut, "/api/v1/jira?force=true", map[string]any{
		"site_url": "https://site-a.atlassian.net",
		"cloud_id": cloudA,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Release B's paused sweep; it must abort and immediately re-run on site A.
	close(releaseSiteBSweep)

	require.Eventually(t, func() bool {
		if siteAGetProjectHits.Load() < 1 {
			return false
		}
		b, bErr := s.GetJiraProjectBinding(ctx, proj.ID, "10001")
		return bErr == nil && b.LastErrorCode == jiraapp.ErrCodeProjectNotVisible
	}, 3*time.Second, 20*time.Millisecond, "site A must be swept after in-flight A->B->A switch and mark binding proof_failed")
}

// TestJiraHardening_YAMLPreservesAllowNonAtlassianAndCloudIDResolutionTriggersSweep
// verifies that file-mode YAML persistence preserves operator-configured
// allow_non_atlassian_endpoints across PUT/DELETE writes, and that resolving a
// previously empty cloud_id on the same site_url triggers a prompt sweep.
func TestJiraHardening_YAMLPreservesAllowNonAtlassianAndCloudIDResolutionTriggersSweep(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	setExperimentOverrides(t, srv, map[string]bool{experiments.JiraIntegration: true})

	// 1. YAML persistence preserves allow_non_atlassian_endpoints.
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	globalDir := filepath.Join(tmpHome, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	settingsPath := filepath.Join(globalDir, "settings.yaml")
	require.NoError(t, os.WriteFile(settingsPath, []byte("schema_version: \"1\"\nserver:\n  jira:\n    allow_non_atlassian_endpoints: true\n"), 0o600))

	require.NoError(t, srv.persistJiraConfigToYAML(JiraServerConfig{
		SiteURL: "https://acme.atlassian.net",
		CloudID: "11111111-2222-3333-4444-555555555555",
	}))
	rawBytes, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	assert.Contains(t, string(rawBytes), "allow_non_atlassian_endpoints: true", "file-mode PUT must preserve allow_non_atlassian_endpoints")

	// Also preserved when disconnecting (empty SiteURL/CloudID).
	require.NoError(t, srv.persistJiraConfigToYAML(JiraServerConfig{}))
	rawBytes, err = os.ReadFile(settingsPath)
	require.NoError(t, err)
	assert.Contains(t, string(rawBytes), "allow_non_atlassian_endpoints: true", "file-mode DELETE must preserve allow_non_atlassian_endpoints")

	// 2. Transitioning cloud_id from empty -> resolved on the same site_url
	// triggers a prompt sweep.
	sched := NewScheduler(s, slog.Default())
	sched.Start(ctx)
	t.Cleanup(func() { sched.Stop() })
	srv.mu.Lock()
	srv.scheduler = sched
	srv.jiraSweepPacer = jiraapp.NoopPacer{}
	srv.config.JiraConfig = JiraServerConfig{
		SiteURL: "https://same-site.atlassian.net",
		CloudID: "", // unresolved initially
	}
	srv.mu.Unlock()

	var sweepHits atomic.Int32
	resolvedCloud := "33333333-2222-3333-4444-555555555555"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			sweepHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600, "scope": "read:jira-work"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"accountId": "acc-cid", "displayName": "ASA", "active": true})
		}
	}))
	defer ts.Close()
	srv.jiraHTTPClient = jiraSweepRedirectClient(ts)

	asa := &store.JiraServiceAccount{ID: uuid.NewString(), Name: "cid-asa", ClientID: "cid", AccountID: "acc-cid"}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asa))
	require.NoError(t, srv.SetJiraASASecret(ctx, asa.ID, JiraASASecretFieldClientSecret, "sec", "admin"))

	rec := doJiraSweepAdminReq(t, srv, http.MethodPut, "/api/v1/jira", map[string]any{
		"site_url": "https://same-site.atlassian.net",
		"cloud_id": resolvedCloud,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Eventually(t, func() bool { return sweepHits.Load() >= 1 }, 2*time.Second, 20*time.Millisecond,
		"resolving empty cloud_id on the same site_url must trigger a prompt sweep")
}
