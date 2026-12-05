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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// ptone/scion#1965: template and harness-config list scope filtering is pushed
// into the store query before COUNT and LIMIT, removing the bounded
// authorizedListMaxCandidates (2000) in-memory scan. A caller whose own
// accessible items sit behind >2000 hidden rows gets them on page 1 with an
// exact TotalCount, TotalCountApproximate == false, and stable keyset paging
// across every principal type (user, project member, non-member, admin, agent,
// broker, and delegated agent on harness configs).
// ============================================================================

const authorizedListScaleHiddenCount = authorizedListMaxCandidates + 200

func TestAuthorizedList_Template_AboveCandidateCap_PagesToVisibleItem(t *testing.T) {
	srv, s, alice, carol, project := setupTemplateScopeTest(t)

	// Visible: created first, so it sorts last (newest-first ordering). Under
	// the old bounded scan, carol needed multiple requests and got an
	// approximate total; with store push-down, page 1 returns it directly.
	visible := createAuthzTestTemplate(t, s, "scale-visible-tmpl", store.TemplateScopeUser, carol.ID, carol.ID)

	// Hidden: private templates in alice's project, out of carol's scope.
	// More of them, hub-wide, than authorizedListMaxCandidates.
	for i := 0; i < authorizedListScaleHiddenCount; i++ {
		createAuthzTestTemplate(t, s, fmt.Sprintf("scale-hidden-tmpl-%d", i), store.TemplateScopeProject, project.ID, alice.ID)
	}

	found, sawApproximate, pages, totalCount := paginateTemplatesUntilFound(t, srv, carol, visible.ID)
	require.True(t, found, "carol's own visible template must surface directly via pushed-down scope filtering")
	assert.Equal(t, 1, pages, "pushed-down scope filtering must return carol's visible item on page 1")
	assert.False(t, sawApproximate, "pushed-down COUNT must be exact, never approximate")
	assert.Equal(t, 1, totalCount, "carol's exact authorized total must be 1")
}

func TestAuthorizedList_HarnessConfig_AboveCandidateCap_PagesToVisibleItem(t *testing.T) {
	srv, s, alice, carol, project := setupHarnessConfigScopeTest(t)

	visible := createAuthzTestHarnessConfig(t, s, "scale-visible-hc", store.HarnessConfigScopeUser, carol.ID, carol.ID)

	for i := 0; i < authorizedListScaleHiddenCount; i++ {
		createAuthzTestHarnessConfig(t, s, fmt.Sprintf("scale-hidden-hc-%d", i), store.HarnessConfigScopeProject, project.ID, alice.ID)
	}

	found, sawApproximate, pages, totalCount := paginateHarnessConfigsUntilFound(t, srv, carol, visible.ID)
	require.True(t, found, "carol's own visible harness config must surface directly via pushed-down scope filtering")
	assert.Equal(t, 1, pages, "pushed-down scope filtering must return carol's visible item on page 1")
	assert.False(t, sawApproximate, "pushed-down COUNT must be exact, never approximate")
	assert.Equal(t, 1, totalCount, "carol's exact authorized total must be 1")
}

// paginateTemplatesUntilFound walks /api/v1/templates as user, following
// NextCursor, until target's ID appears or the list is exhausted.
func paginateTemplatesUntilFound(t *testing.T, srv *Server, user *store.User, targetID string) (found, sawApproximate bool, pages, totalCount int) {
	t.Helper()
	cursor := ""
	for {
		path := "/api/v1/templates?limit=1"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		rec := doRequestAsUser(t, srv, user, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code, "page %d: got: %s", pages+1, rec.Body.String())
		pages++

		var resp ListTemplatesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		totalCount = resp.TotalCount
		if resp.TotalCountApproximate {
			sawApproximate = true
		}
		for _, tpl := range resp.Templates {
			require.NotContains(t, tpl.Name, "scale-hidden", "no hidden template may leak into any page")
			if tpl.ID == targetID {
				found = true
			}
		}
		if found || resp.NextCursor == "" {
			return found, sawApproximate, pages, totalCount
		}
		cursor = resp.NextCursor
		require.Less(t, pages, 50, "did not converge within a sane number of pages")
	}
}

// paginateHarnessConfigsUntilFound is the harness-config twin of
// paginateTemplatesUntilFound.
func paginateHarnessConfigsUntilFound(t *testing.T, srv *Server, user *store.User, targetID string) (found, sawApproximate bool, pages, totalCount int) {
	t.Helper()
	cursor := ""
	for {
		path := "/api/v1/harness-configs?limit=1"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		rec := doRequestAsUser(t, srv, user, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code, "page %d: got: %s", pages+1, rec.Body.String())
		pages++

		var resp ListHarnessConfigsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		totalCount = resp.TotalCount
		if resp.TotalCountApproximate {
			sawApproximate = true
		}
		for _, hc := range resp.HarnessConfigs {
			require.NotContains(t, hc.Name, "scale-hidden", "no hidden harness config may leak into any page")
			if hc.ID == targetID {
				found = true
			}
		}
		if found || resp.NextCursor == "" {
			return found, sawApproximate, pages, totalCount
		}
		cursor = resp.NextCursor
		require.Less(t, pages, 50, "did not converge within a sane number of pages")
	}
}

// TestCatalogListScopePushdown_PerPrincipalMatrix_AboveCap verifies that both
// GET /api/v1/templates and GET /api/v1/harness-configs return the exact
// authorized set, exact TotalCount, TotalCountApproximate == false, and stable
// multi-page cursor walks across every principal type even when >2000
// out-of-scope rows sort ahead of the visible items (ptone/scion#1965).
func TestCatalogListScopePushdown_PerPrincipalMatrix_AboveCap(t *testing.T) {
	srv, s := bypassAgentsServer(t)
	ctx := context.Background()

	alice := createNamedTestUser(t, s, "mat-alice", store.UserRoleMember)
	ensureHubMembership(ctx, s, alice.ID)
	carol := createNamedTestUser(t, s, "mat-carol", store.UserRoleMember)
	ensureHubMembership(ctx, s, carol.ID)
	admin := createScopeSuperAdmin(t, s, "mat-admin")

	projA := &store.Project{ID: tid("mat-proj-a"), Name: "Matrix A", Slug: "mat-proj-a", Created: time.Now(), Updated: time.Now()}
	require.NoError(t, s.CreateProject(ctx, projA))
	createTestUserWithProjectRole(t, s, alice.ID, alice.Email, projA.ID, store.ProjectRoleMember)

	projB := &store.Project{ID: tid("mat-proj-b"), Name: "Matrix B", Slug: "mat-proj-b", Created: time.Now(), Updated: time.Now()}
	require.NoError(t, s.CreateProject(ctx, projB))
	// Neither alice nor carol is a member of projB.

	// Agent in projA with a real signed agent JWT.
	agentRec := &store.Agent{
		ID: tid("mat-agent-a"), Slug: "mat-agent-a", Name: "Matrix Agent A",
		ProjectID: projA.ID, Phase: string(state.PhaseRunning),
	}
	require.NoError(t, s.CreateAgent(ctx, agentRec))
	agentToken, err := srv.GenerateAgentToken(agentRec.ID, projA.ID, nil, AgentRoleFull, []AgentTokenScope{ScopeProjectRead})
	require.NoError(t, err)

	// Broker providing for projA only (not projB).
	brokerSecret := []byte("matrix-broker-secret-32-bytes!!")
	broker := &store.RuntimeBroker{
		ID: tid("mat-broker-a"), Name: "mat-broker-a", Slug: "mat-broker-a",
		Status: store.BrokerStatusOnline, AutoProvide: true, Created: time.Now(), Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, s.CreateBrokerSecret(ctx, &store.BrokerSecret{
		BrokerID: broker.ID, SecretKey: brokerSecret, Algorithm: store.BrokerSecretAlgorithmHMACSHA256, Status: store.BrokerSecretStatusActive,
	}))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: projA.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
	}))

	// Seed visible rows FIRST (oldest) so the >2000 projB hidden rows sort
	// ahead of them under newest-first ordering.
	tGlobal := createAuthzTestTemplate(t, s, "mat-t-global", store.TemplateScopeGlobal, "", "")
	tProjA := createAuthzTestTemplate(t, s, "mat-t-proja", store.TemplateScopeProject, projA.ID, alice.ID)
	tAlice := createAuthzTestTemplate(t, s, "mat-t-alice", store.TemplateScopeUser, alice.ID, alice.ID)
	// Synthetic mismatched user-scope rows pinning exact parity with AuthorizeReadBatch:
	// - scope_id=carol, owner_id=alice -> visible to alice on unfiltered list, excluded on ?scope=user
	// - scope_id=alice, owner_id="" -> denied to alice (and carol)
	tAliceMismatch := createAuthzTestTemplate(t, s, "mat-t-alice-mismatch", store.TemplateScopeUser, carol.ID, alice.ID)
	tAliceNoOwner := createAuthzTestTemplate(t, s, "mat-t-alice-noowner", store.TemplateScopeUser, alice.ID, "")
	tCarol := createAuthzTestTemplate(t, s, "mat-t-carol", store.TemplateScopeUser, carol.ID, carol.ID)

	hcGlobal := createAuthzTestHarnessConfig(t, s, "mat-hc-global", store.HarnessConfigScopeGlobal, "", "")
	hcProjA := createAuthzTestHarnessConfig(t, s, "mat-hc-proja", store.HarnessConfigScopeProject, projA.ID, alice.ID)
	hcAlice := createAuthzTestHarnessConfig(t, s, "mat-hc-alice", store.HarnessConfigScopeUser, alice.ID, alice.ID)
	hcAliceMismatch := createAuthzTestHarnessConfig(t, s, "mat-hc-alice-mismatch", store.HarnessConfigScopeUser, carol.ID, alice.ID)
	hcAliceNoOwner := createAuthzTestHarnessConfig(t, s, "mat-hc-alice-noowner", store.HarnessConfigScopeUser, alice.ID, "")
	hcCarol := createAuthzTestHarnessConfig(t, s, "mat-hc-carol", store.HarnessConfigScopeUser, carol.ID, carol.ID)

	// Seed >2000 hidden rows in projB for both templates and harness configs.
	const hiddenCount = authorizedListMaxCandidates + 50
	for i := 0; i < hiddenCount; i++ {
		createAuthzTestTemplate(t, s, fmt.Sprintf("mat-t-hidden-%d", i), store.TemplateScopeProject, projB.ID, "")
		createAuthzTestHarnessConfig(t, s, fmt.Sprintf("mat-hc-hidden-%d", i), store.HarnessConfigScopeProject, projB.ID, "")
	}

	doBroker := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, bytes.NewReader(nil))
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		nonce := "mat-nonce-" + uuid.New().String()
		req.Header.Set(HeaderBrokerID, broker.ID)
		req.Header.Set(HeaderTimestamp, ts)
		req.Header.Set(HeaderNonce, nonce)
		mac := hmac.New(sha256.New, brokerSecret)
		mac.Write(srv.brokerAuthService.buildCanonicalString(req, ts, nonce))
		req.Header.Set(HeaderSignature, base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	doAgent := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	walkTemplates := func(t *testing.T, do func(string) *httptest.ResponseRecorder, basePath string, limit int) (ids []string, total int) {
		t.Helper()
		cursor := ""
		seen := map[string]bool{}
		for pages := 0; ; pages++ {
			p := fmt.Sprintf("%s?limit=%d", basePath, limit)
			if basePath == "/api/v1/templates?scope=user" {
				p = fmt.Sprintf("%s&limit=%d", basePath, limit)
			}
			if cursor != "" {
				p += "&cursor=" + cursor
			}
			rec := do(p)
			require.Equal(t, http.StatusOK, rec.Code, "path=%s body=%s", p, rec.Body.String())
			var resp ListTemplatesResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.False(t, resp.TotalCountApproximate, "path=%s must never be approximate", p)
			if pages == 0 {
				total = resp.TotalCount
			} else {
				assert.Equal(t, total, resp.TotalCount, "TotalCount must stay stable across pages")
			}
			for _, item := range resp.Templates {
				assert.False(t, seen[item.ID], "duplicate template %s across pages", item.ID)
				seen[item.ID] = true
				ids = append(ids, item.ID)
			}
			if resp.NextCursor == "" {
				break
			}
			cursor = resp.NextCursor
			require.Less(t, pages, 50, "pagination did not terminate")
		}
		return ids, total
	}

	walkHarnessConfigs := func(t *testing.T, do func(string) *httptest.ResponseRecorder, limit int) (ids []string, total int) {
		t.Helper()
		cursor := ""
		seen := map[string]bool{}
		for pages := 0; ; pages++ {
			p := fmt.Sprintf("/api/v1/harness-configs?limit=%d", limit)
			if cursor != "" {
				p += "&cursor=" + cursor
			}
			rec := do(p)
			require.Equal(t, http.StatusOK, rec.Code, "path=%s body=%s", p, rec.Body.String())
			var resp ListHarnessConfigsResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.False(t, resp.TotalCountApproximate, "path=%s must never be approximate", p)
			if pages == 0 {
				total = resp.TotalCount
			} else {
				assert.Equal(t, total, resp.TotalCount, "TotalCount must stay stable across pages")
			}
			for _, item := range resp.HarnessConfigs {
				assert.False(t, seen[item.ID], "duplicate harness config %s across pages", item.ID)
				seen[item.ID] = true
				ids = append(ids, item.ID)
			}
			if resp.NextCursor == "" {
				break
			}
			cursor = resp.NextCursor
			require.Less(t, pages, 50, "pagination did not terminate")
		}
		return ids, total
	}

	userReq := func(t *testing.T, u *store.User) func(string) *httptest.ResponseRecorder {
		return func(path string) *httptest.ResponseRecorder {
			return doRequestAsUser(t, srv, u, http.MethodGet, path, nil)
		}
	}

	// 1. Non-member user (carol): global + own user scope only.
	t.Run("templates/non_member_carol", func(t *testing.T) {
		ids, total := walkTemplates(t, userReq(t, carol), "/api/v1/templates", 1)
		assert.Equal(t, 2, total)
		assert.ElementsMatch(t, []string{tGlobal.ID, tCarol.ID}, ids)
	})
	t.Run("harness_configs/non_member_carol", func(t *testing.T) {
		ids, total := walkHarnessConfigs(t, userReq(t, carol), 1)
		assert.Equal(t, 2, total)
		assert.ElementsMatch(t, []string{hcGlobal.ID, hcCarol.ID}, ids)
	})

	// 2. Project member (alice): global + projA + own user scope (including
	// synthetic mismatch parity; excluding owner_id==""). Also check ?scope=user
	// preserves filter.ScopeID=alice on templates.
	t.Run("templates/project_member_alice", func(t *testing.T) {
		ids, total := walkTemplates(t, userReq(t, alice), "/api/v1/templates", 2)
		assert.Equal(t, 4, total)
		assert.ElementsMatch(t, []string{tGlobal.ID, tProjA.ID, tAlice.ID, tAliceMismatch.ID}, ids)
		assert.NotContains(t, ids, tAliceNoOwner.ID)
		assert.NotContains(t, ids, tCarol.ID)

		userOnlyIDs, userOnlyTotal := walkTemplates(t, userReq(t, alice), "/api/v1/templates?scope=user", 10)
		assert.Equal(t, 1, userOnlyTotal)
		assert.ElementsMatch(t, []string{tAlice.ID}, userOnlyIDs)
	})
	t.Run("harness_configs/project_member_alice", func(t *testing.T) {
		ids, total := walkHarnessConfigs(t, userReq(t, alice), 2)
		assert.Equal(t, 4, total)
		assert.ElementsMatch(t, []string{hcGlobal.ID, hcProjA.ID, hcAlice.ID, hcAliceMismatch.ID}, ids)
		assert.NotContains(t, ids, hcAliceNoOwner.ID)
		assert.NotContains(t, ids, hcCarol.ID)
	})

	// 3. Agent in projA: global + projA only (never user-scoped or projB).
	t.Run("templates/agent_projA", func(t *testing.T) {
		ids, total := walkTemplates(t, doAgent, "/api/v1/templates", 1)
		assert.Equal(t, 2, total)
		assert.ElementsMatch(t, []string{tGlobal.ID, tProjA.ID}, ids)
	})
	t.Run("harness_configs/agent_projA", func(t *testing.T) {
		ids, total := walkHarnessConfigs(t, doAgent, 1)
		assert.Equal(t, 2, total)
		assert.ElementsMatch(t, []string{hcGlobal.ID, hcProjA.ID}, ids)
	})

	// 4. Broker providing for projA: global + projA only (never projB or user-scoped).
	t.Run("templates/broker_projA", func(t *testing.T) {
		ids, total := walkTemplates(t, doBroker, "/api/v1/templates", 1)
		assert.Equal(t, 2, total)
		assert.ElementsMatch(t, []string{tGlobal.ID, tProjA.ID}, ids)
	})
	t.Run("harness_configs/broker_projA", func(t *testing.T) {
		ids, total := walkHarnessConfigs(t, doBroker, 1)
		assert.Equal(t, 2, total)
		assert.ElementsMatch(t, []string{hcGlobal.ID, hcProjA.ID}, ids)
	})

	// 5. Super-admin: sees all rows (6 + hiddenCount) with exact TotalCount
	// and working cursor paging across the >2000 boundary.
	t.Run("templates/admin_all_exact_count_and_paging", func(t *testing.T) {
		rec1 := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/templates?limit=50", nil)
		require.Equal(t, http.StatusOK, rec1.Code)
		var resp1 ListTemplatesResponse
		require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
		assert.False(t, resp1.TotalCountApproximate)
		assert.Equal(t, 6+hiddenCount, resp1.TotalCount)
		assert.Len(t, resp1.Templates, 50)
		require.NotEmpty(t, resp1.NextCursor)

		rec2 := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/templates?limit=50&cursor="+resp1.NextCursor, nil)
		require.Equal(t, http.StatusOK, rec2.Code)
		var resp2 ListTemplatesResponse
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
		assert.False(t, resp2.TotalCountApproximate)
		assert.Equal(t, 6+hiddenCount, resp2.TotalCount)
		assert.Len(t, resp2.Templates, 50)
		assert.NotEqual(t, resp1.Templates[0].ID, resp2.Templates[0].ID)
	})
	t.Run("harness_configs/admin_all_exact_count_and_paging", func(t *testing.T) {
		rec1 := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/harness-configs?limit=50", nil)
		require.Equal(t, http.StatusOK, rec1.Code)
		var resp1 ListHarnessConfigsResponse
		require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
		assert.False(t, resp1.TotalCountApproximate)
		assert.Equal(t, 6+hiddenCount, resp1.TotalCount)
		assert.Len(t, resp1.HarnessConfigs, 50)
		require.NotEmpty(t, resp1.NextCursor)

		rec2 := doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/harness-configs?limit=50&cursor="+resp1.NextCursor, nil)
		require.Equal(t, http.StatusOK, rec2.Code)
		var resp2 ListHarnessConfigsResponse
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
		assert.False(t, resp2.TotalCountApproximate)
		assert.Equal(t, 6+hiddenCount, resp2.TotalCount)
		assert.Len(t, resp2.HarnessConfigs, 50)
		assert.NotEqual(t, resp1.HarnessConfigs[0].ID, resp2.HarnessConfigs[0].ID)
	})

	// 6. Delegated agent on GET /api/v1/harness-configs: empty 200 (preserving
	// today's catalogListReadBatch denial, not a new restriction).
	t.Run("harness_configs/delegated_agent_denied_empty", func(t *testing.T) {
		d := adtTestIdentity(agentRec.ID, projA.ID)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/harness-configs", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), d))
		rec := httptest.NewRecorder()
		srv.listHarnessConfigs(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp ListHarnessConfigsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Empty(t, resp.HarnessConfigs)
		assert.Zero(t, resp.TotalCount)
		assert.False(t, resp.TotalCountApproximate)
	})

	// 7. Super-admin with a project-scoped AccessConstraint excluding projB:
	// exercises AllExceptProjects through the HTTP handlers and verifies
	// per-item parity for a legacy scope=project row with empty/NULL scope_id.
	constrainedAdmin := createScopeSuperAdmin(t, s, "mat-admin-constrained")
	pType := "user"
	_, err = s.CreateAccessConstraint(ctx, &store.AccessConstraint{
		Name:                 "mat-admin-block-projB",
		SubjectKind:          store.ConstraintSubjectPrincipal,
		SubjectPrincipalType: &pType,
		SubjectPrincipalID:   strPtr(constrainedAdmin.ID),
		ScopeType:            "project",
		ScopeID:              projB.ID,
		MaximumPermissions:   []string{"agent.read"},
		Purpose:              "test AllExceptProjects constraint exclusion",
		CreatedBy:            constrainedAdmin.ID,
	})
	require.NoError(t, err)

	t.Run("templates/admin_project_access_constraint_excludes_projB", func(t *testing.T) {
		ids, total := walkTemplates(t, userReq(t, constrainedAdmin), "/api/v1/templates", 2)
		assert.Equal(t, 6, total)
		assert.ElementsMatch(t, []string{tGlobal.ID, tProjA.ID, tAlice.ID, tAliceMismatch.ID, tAliceNoOwner.ID, tCarol.ID}, ids)

		// Prove per-item AuthorizeReadBatch parity for a legacy row with
		// scope=project and empty/NULL scope_id: templateResource leaves it
		// parentless so the project-scoped AccessConstraint does not exclude it,
		// matching the NULL-safe AllExceptProjects predicate.
		ident := NewAuthenticatedUser(constrainedAdmin.ID, constrainedAdmin.Email, constrainedAdmin.DisplayName, constrainedAdmin.Role, "session")
		legacyNullScope := &store.Template{ID: tid("mat-legacy-null-scope"), Scope: store.TemplateScopeProject, ScopeID: ""}
		allowed, batchErr := srv.authzService.AuthorizeReadBatch(ctx, ident, []Resource{templateResource(legacyNullScope)})
		require.NoError(t, batchErr)
		require.Len(t, allowed, 1)
		assert.True(t, allowed[0], "per-item AuthorizeReadBatch includes legacy scope=project row with empty/NULL scope_id")
	})
	t.Run("harness_configs/admin_project_access_constraint_excludes_projB", func(t *testing.T) {
		ids, total := walkHarnessConfigs(t, userReq(t, constrainedAdmin), 2)
		assert.Equal(t, 6, total)
		assert.ElementsMatch(t, []string{hcGlobal.ID, hcProjA.ID, hcAlice.ID, hcAliceMismatch.ID, hcAliceNoOwner.ID, hcCarol.ID}, ids)

		ident := NewAuthenticatedUser(constrainedAdmin.ID, constrainedAdmin.Email, constrainedAdmin.DisplayName, constrainedAdmin.Role, "session")
		legacyNullScope := &store.HarnessConfig{ID: tid("mat-hc-legacy-null-scope"), Scope: store.HarnessConfigScopeProject, ScopeID: ""}
		allowed, batchErr := srv.authzService.AuthorizeReadBatch(ctx, ident, []Resource{harnessConfigResource(legacyNullScope)})
		require.NoError(t, batchErr)
		require.Len(t, allowed, 1)
		assert.True(t, allowed[0], "per-item AuthorizeReadBatch includes legacy scope=project harness config with empty/NULL scope_id")
	})
}

// TestResolveCatalogListScope_WideAccessFailsClosedOnErrorAndScopeSetNone pins
// the fail-closed contract of resolveCatalogListScope's hasCatalogWideListAccess
// branch: if resolveCatalogReadListScopes returns a store error (for example
// from loadAllAccessConstraints) or ScopeSetNone, the caller must NEVER fall
// through to unrestricted (nil) access.
func TestResolveCatalogListScope_WideAccessFailsClosedOnErrorAndScopeSetNone(t *testing.T) {
	srv, s := bypassAgentsServer(t)
	var listConstraintsCalls atomic.Int32
	var mode atomic.Int32 // 0 = passthrough, 1 = fail on call >= 2, 2 = system constraint on call >= 2
	var targetAdminID atomic.Value
	injectedErr := errors.New("injected ListAccessConstraints failure")

	hook := &hubstorefakes.HookStore{
		Store: s,
		OnListAccessConstraints: func(ctx context.Context, limit, offset int) ([]*store.AccessConstraint, error) {
			m := mode.Load()
			if m == 0 {
				return s.ListAccessConstraints(ctx, limit, offset)
			}
			call := listConstraintsCalls.Add(1)
			if call >= 2 {
				if m == 1 {
					return nil, injectedErr
				}
				if m == 2 {
					adminID, _ := targetAdminID.Load().(string)
					pType := "user"
					return []*store.AccessConstraint{{
						ID:                   tid("sys-constraint-block"),
						Name:                 "sys-constraint-block",
						SubjectKind:          store.ConstraintSubjectPrincipal,
						SubjectPrincipalType: &pType,
						SubjectPrincipalID:   strPtr(adminID),
						ScopeType:            "system",
						ScopeID:              "",
						MaximumPermissions:   []string{"agent.read"},
						Purpose:              "force ScopeSetNone on second call",
						CreatedBy:            adminID,
					}}, nil
				}
			}
			return s.ListAccessConstraints(ctx, limit, offset)
		},
	}
	srv.setTestAuthzStore(hook)
	ctx := context.Background()
	admin := createScopeSuperAdmin(t, s, "wide-fc-admin")
	targetAdminID.Store(admin.ID)
	adminIdent := NewAuthenticatedUser(admin.ID, admin.Email, admin.DisplayName, admin.Role, "session")

	createAuthzTestTemplate(t, s, "wide-fc-tmpl", store.TemplateScopeGlobal, "", "")
	createAuthzTestHarnessConfig(t, s, "wide-fc-hc", store.HarnessConfigScopeGlobal, "", "")

	t.Run("store_error_in_loadAllAccessConstraints_fails_closed", func(t *testing.T) {
		defer mode.Store(0)
		for _, tc := range []struct {
			resourceType, listPerm, readPerm, path string
		}{
			{"template", "template.list", "template.read", "/api/v1/templates"},
			{"harness_config", "harness_config.list", "harness_config.read", "/api/v1/harness-configs"},
		} {
			listConstraintsCalls.Store(0)
			mode.Store(1)
			scope, err := srv.resolveCatalogListScope(ctx, adminIdent, tc.resourceType, tc.listPerm, tc.readPerm)
			require.Error(t, err, "%s: store error in wide-access branch must propagate", tc.resourceType)
			assert.ErrorIs(t, err, injectedErr)
			assert.Nil(t, scope)

			listConstraintsCalls.Store(0)
			rec := doRequestAsUser(t, srv, admin, http.MethodGet, tc.path, nil)
			assert.Equal(t, http.StatusInternalServerError, rec.Code, "%s: HTTP handler must fail closed on store error", tc.path)
			assert.NotContains(t, rec.Body.String(), "wide-fc-tmpl")
			assert.NotContains(t, rec.Body.String(), "wide-fc-hc")
		}
	})

	t.Run("scope_set_none_in_wide_access_branch_returns_empty_scope", func(t *testing.T) {
		defer mode.Store(0)
		for _, tc := range []struct {
			resourceType, listPerm, readPerm, path string
		}{
			{"template", "template.list", "template.read", "/api/v1/templates"},
			{"harness_config", "harness_config.list", "harness_config.read", "/api/v1/harness-configs"},
		} {
			listConstraintsCalls.Store(0)
			mode.Store(2)
			scope, err := srv.resolveCatalogListScope(ctx, adminIdent, tc.resourceType, tc.listPerm, tc.readPerm)
			require.NoError(t, err)
			require.NotNil(t, scope, "%s: ScopeSetNone must return non-nil empty scope, never unrestricted nil", tc.resourceType)
			assert.Equal(t, &store.CatalogAccessScope{}, scope)

			listConstraintsCalls.Store(0)
			rec := doRequestAsUser(t, srv, admin, http.MethodGet, tc.path, nil)
			require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
			if tc.resourceType == "template" {
				var resp ListTemplatesResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.Empty(t, resp.Templates)
				assert.Zero(t, resp.TotalCount)
			} else {
				var resp ListHarnessConfigsResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				assert.Empty(t, resp.HarnessConfigs)
				assert.Zero(t, resp.TotalCount)
			}
		}
	})
}
