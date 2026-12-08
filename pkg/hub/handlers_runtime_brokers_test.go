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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// Regression tests for the authorization gates on runtime broker handlers
// (getRuntimeBroker, handleBrokerHeartbeat, getBrokerProjects).
//
// These tests cover the four identity scenarios per handler:
//   1. Broker self-access (matching BrokerID) → 200
//   2. No identity → 401
//   3. User with denied CheckAccess →
//        404 for the read handlers (getRuntimeBroker, getBrokerProjects),
//        matching getProject/getAgent elsewhere in this package: a caller
//        who may not read the resource must not be able to tell "exists but
//        denied" from "does not exist" by probing IDs.
//        403 for handleBrokerHeartbeat, a mutation, where that concern
//        doesn't apply.
//   4. Non-user, non-broker identity (agent) → 403 (unchanged; this gate
//      runs before the broker is even fetched, so it can't leak existence)
// ============================================================================

// TestBrokerAuthGates is the regression suite for the authorization gates on
// the three runtime broker handlers. Each handler is tested with 4 scenarios:
// broker-self (200), no-identity (401), denied-user (404 for the two read
// handlers, 403 for the heartbeat mutation), agent (403).
func TestBrokerAuthGates(t *testing.T) {
	type testCase struct {
		name string
		// wantStatus maps a handler name to its expected status for this
		// scenario. Every scenario used below applies uniformly across
		// handlers except "denied-user", which splits by read vs write.
		wantStatus map[string]int
		request    func(t *testing.T, f *brokerAuthFixture, handler string) *httptest.ResponseRecorder
	}

	readHandlers := []string{"getRuntimeBroker", "getBrokerProjects"}
	allHandlers := []string{"getRuntimeBroker", "handleBrokerHeartbeat", "getBrokerProjects"}

	// uniformStatus builds a wantStatus map assigning the same status to
	// every handler in allHandlers.
	uniformStatus := func(status int) map[string]int {
		m := make(map[string]int, len(allHandlers))
		for _, h := range allHandlers {
			m[h] = status
		}
		return m
	}

	scenarios := []testCase{
		{
			name:       "broker-self=200",
			wantStatus: uniformStatus(http.StatusOK),
			request: func(t *testing.T, f *brokerAuthFixture, handler string) *httptest.ResponseRecorder {
				t.Helper()
				switch handler {
				case "getRuntimeBroker":
					return f.asBrokerSelf(t, http.MethodGet,
						"/api/v1/runtime-brokers/"+f.broker.ID, nil)
				case "handleBrokerHeartbeat":
					return f.asBrokerSelf(t, http.MethodPost,
						"/api/v1/runtime-brokers/"+f.broker.ID+"/heartbeat",
						brokerHeartbeatRequest{
							Status: string(store.BrokerStatusOnline),
						})
				case "getBrokerProjects":
					return f.asBrokerSelf(t, http.MethodGet,
						"/api/v1/runtime-brokers/"+f.broker.ID+"/projects", nil)
				default:
					t.Fatalf("unknown handler: %s", handler)
					return nil
				}
			},
		},
		{
			name:       "no-identity=401",
			wantStatus: uniformStatus(http.StatusUnauthorized),
			request: func(t *testing.T, f *brokerAuthFixture, handler string) *httptest.ResponseRecorder {
				t.Helper()
				switch handler {
				case "getRuntimeBroker":
					return doRequestNoAuth(t, f.srv, http.MethodGet,
						"/api/v1/runtime-brokers/"+f.broker.ID, nil)
				case "handleBrokerHeartbeat":
					return doRequestNoAuth(t, f.srv, http.MethodPost,
						"/api/v1/runtime-brokers/"+f.broker.ID+"/heartbeat",
						brokerHeartbeatRequest{Status: string(store.BrokerStatusOnline)})
				case "getBrokerProjects":
					return doRequestNoAuth(t, f.srv, http.MethodGet,
						"/api/v1/runtime-brokers/"+f.broker.ID+"/projects", nil)
				default:
					t.Fatalf("unknown handler: %s", handler)
					return nil
				}
			},
		},
		{
			// The read handlers report a CheckAccess denial as 404, so it is
			// indistinguishable from the broker not existing; the heartbeat
			// mutation keeps reporting 403.
			name: "denied-user",
			wantStatus: func() map[string]int {
				m := uniformStatus(http.StatusForbidden)
				for _, h := range readHandlers {
					m[h] = http.StatusNotFound
				}
				return m
			}(),
			request: func(t *testing.T, f *brokerAuthFixture, handler string) *httptest.ResponseRecorder {
				t.Helper()
				switch handler {
				case "getRuntimeBroker":
					return doRequestAsUser(t, f.srv, f.deniedUser, http.MethodGet,
						"/api/v1/runtime-brokers/"+f.broker.ID, nil)
				case "handleBrokerHeartbeat":
					return doRequestAsUser(t, f.srv, f.deniedUser, http.MethodPost,
						"/api/v1/runtime-brokers/"+f.broker.ID+"/heartbeat",
						brokerHeartbeatRequest{Status: string(store.BrokerStatusOnline)})
				case "getBrokerProjects":
					return doRequestAsUser(t, f.srv, f.deniedUser, http.MethodGet,
						"/api/v1/runtime-brokers/"+f.broker.ID+"/projects", nil)
				default:
					t.Fatalf("unknown handler: %s", handler)
					return nil
				}
			},
		},
		{
			name:       "agent=403",
			wantStatus: uniformStatus(http.StatusForbidden),
			request: func(t *testing.T, f *brokerAuthFixture, handler string) *httptest.ResponseRecorder {
				t.Helper()
				switch handler {
				case "getRuntimeBroker":
					return f.asAgent(t, http.MethodGet,
						"/api/v1/runtime-brokers/"+f.broker.ID, nil)
				case "handleBrokerHeartbeat":
					return f.asAgent(t, http.MethodPost,
						"/api/v1/runtime-brokers/"+f.broker.ID+"/heartbeat",
						brokerHeartbeatRequest{Status: string(store.BrokerStatusOnline)})
				case "getBrokerProjects":
					return f.asAgent(t, http.MethodGet,
						"/api/v1/runtime-brokers/"+f.broker.ID+"/projects", nil)
				default:
					t.Fatalf("unknown handler: %s", handler)
					return nil
				}
			},
		},
	}

	handlers := []struct {
		name   string
		action Action
	}{
		{"getRuntimeBroker", ActionRead},
		{"handleBrokerHeartbeat", ActionUpdate},
		{"getBrokerProjects", ActionRead},
	}

	for _, h := range handlers {
		t.Run(h.name, func(t *testing.T) {
			for _, sc := range scenarios {
				t.Run(sc.name, func(t *testing.T) {
					f := brokerAuthSetup(t)
					rec := sc.request(t, f, h.name)
					want := sc.wantStatus[h.name]

					if want == http.StatusOK {
						// For the broker-self happy path, the auth gate must
						// pass — any non-401/403/404 proves the gate allowed it.
						assert.NotEqual(t, http.StatusUnauthorized, rec.Code,
							"broker self-access must not be rejected as 401; got: %s", rec.Body.String())
						assert.NotEqual(t, http.StatusForbidden, rec.Code,
							"broker self-access must not be rejected as 403; got: %s", rec.Body.String())
						assert.NotEqual(t, http.StatusNotFound, rec.Code,
							"broker self-access must not be rejected as 404; got: %s", rec.Body.String())
					} else {
						assert.Equal(t, want, rec.Code,
							"expected %d; got %d: %s", want, rec.Code, rec.Body.String())
					}
				})
			}
		})
	}
}

// TestBrokerAuthGates_DeniedReadMatchesNotFound proves that a denied
// broker.read is not just status-compatible with a nonexistent broker (that
// alone is what TestBrokerAuthGates checks), but genuinely indistinguishable
// on the wire: same status AND same JSON body, for both
// GET /runtime-brokers/{id} and GET /runtime-brokers/{id}/projects. Before
// getRuntimeBroker/getBrokerProjects's not-found branch used writeStoreErr
// instead of a bare writeErrorFromErr, a denied read returned
// {"message":"RuntimeBroker not found"} while a nonexistent ID returned the
// generic {"message":"Resource not found"} -- same 404 status, different
// body, so a caller could still tell "exists but denied" from "does not
// exist" by probing IDs.
func TestBrokerAuthGates_DeniedReadMatchesNotFound(t *testing.T) {
	scenarios := []struct {
		name   string
		suffix string
	}{
		{"getRuntimeBroker", ""},
		{"getBrokerProjects", "/projects"},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			f := brokerAuthSetup(t)

			deniedRec := doRequestAsUser(t, f.srv, f.deniedUser, http.MethodGet,
				"/api/v1/runtime-brokers/"+f.broker.ID+sc.suffix, nil)
			missingRec := doRequestAsUser(t, f.srv, f.deniedUser, http.MethodGet,
				"/api/v1/runtime-brokers/does-not-exist-xyz"+sc.suffix, nil)

			require.Equal(t, http.StatusNotFound, deniedRec.Code,
				"a denied read must be reported as 404: %s", deniedRec.Body.String())
			require.Equal(t, http.StatusNotFound, missingRec.Code,
				"a lookup against a nonexistent broker ID must be reported as 404: %s", missingRec.Body.String())
			assert.JSONEq(t, missingRec.Body.String(), deniedRec.Body.String(),
				"a denied read and a lookup against a nonexistent ID must return the identical body, "+
					"or the response still discloses that the broker exists")
		})
	}
}

// ============================================================================
// Broker heartbeat request decoding.
// ============================================================================

func TestBrokerHeartbeatRequest_UnmarshalJSON(t *testing.T) {
	data := `{"status":"online","projects":[{"projectId":"p1","agentCount":1}]}`
	var hb brokerHeartbeatRequest
	err := json.Unmarshal([]byte(data), &hb)
	require.NoError(t, err)
	assert.Equal(t, "online", hb.Status)
	require.Len(t, hb.Projects, 1)
	assert.Equal(t, "p1", hb.Projects[0].ProjectID)
}

func TestBrokerProjectHeartbeat_UnmarshalJSON(t *testing.T) {
	data := `{"projectId":"p1","agentCount":1}`
	var p brokerProjectHeartbeat
	err := json.Unmarshal([]byte(data), &p)
	require.NoError(t, err)
	assert.Equal(t, "p1", p.ProjectID)
}

func TestBrokerProjectHeartbeat_UnmarshalJSON_GroveIdKeyIgnored(t *testing.T) {
	// The removed "groveId" name must not populate ProjectID: only
	// "projectId" is decoded.
	data := `{"groveId":"p1","agentCount":1}`
	var p brokerProjectHeartbeat
	err := json.Unmarshal([]byte(data), &p)
	require.NoError(t, err)
	assert.Empty(t, p.ProjectID)
}

func TestBrokerHeartbeatRequest_UnmarshalJSON_GrovesKeyIgnored(t *testing.T) {
	// The removed "groves" name must not populate Projects: only "projects"
	// is decoded. The project entry uses the canonical "projectId" key so
	// this test isolates the outer "groves" decoder from the inner one.
	data := `{"status":"online","groves":[{"projectId":"p1","agentCount":1}]}`
	var hb brokerHeartbeatRequest
	err := json.Unmarshal([]byte(data), &hb)
	require.NoError(t, err)
	assert.Equal(t, "online", hb.Status)
	assert.Empty(t, hb.Projects)
}

// TestBrokerHeartbeat_GroveOnlyPayloadDoesNotRegisterProjects proves that a
// heartbeat body keyed by the removed outer "groves" name no longer updates
// any agent: brokerHeartbeatRequest decodes it into zero projects, so the
// per-project agent loop never runs. The project entry uses the canonical
// "projectId" key so this test isolates the outer "groves" decoder from the
// inner "groveId" decoder (covered separately by
// TestBrokerHeartbeat_ProjectEntryGroveIdFieldIgnored).
func TestBrokerHeartbeat_GroveOnlyPayloadDoesNotRegisterProjects(t *testing.T) {
	srv, s, brokerID, projectID, agentSlug := setupHeartbeatExitCodeTest(t)

	before := getAgentState(t, s, agentSlug, projectID)

	body := []byte(`{"status":"online","groves":[{"projectId":"` + projectID + `","agentCount":1,"agents":[{"slug":"` + agentSlug + `","status":"WORKING","phase":"stopped","activity":"crashed"}]}]}`)
	rec := doRequestRaw(t, srv, http.MethodPost,
		"/api/v1/runtime-brokers/"+brokerID+"/heartbeat", body, "application/json")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	after := getAgentState(t, s, agentSlug, projectID)
	assert.Equal(t, before.Phase, after.Phase, "a grove-only heartbeat must not change agent phase")
	assert.Equal(t, before.Activity, after.Activity, "a grove-only heartbeat must not change agent activity")
}

// TestBrokerHeartbeat_ProjectEntryGroveIdFieldIgnored proves the same for a
// project entry that uses the canonical outer "projects" key but the removed
// "groveId" name on the entry itself: it decodes to an empty ProjectID, so
// the agent lookup inside the per-project loop fails silently and no agent
// state changes.
func TestBrokerHeartbeat_ProjectEntryGroveIdFieldIgnored(t *testing.T) {
	srv, s, brokerID, projectID, agentSlug := setupHeartbeatExitCodeTest(t)

	before := getAgentState(t, s, agentSlug, projectID)

	body := []byte(`{"status":"online","projects":[{"groveId":"` + projectID + `","agentCount":1,"agents":[{"slug":"` + agentSlug + `","status":"WORKING","phase":"stopped","activity":"crashed"}]}]}`)
	rec := doRequestRaw(t, srv, http.MethodPost,
		"/api/v1/runtime-brokers/"+brokerID+"/heartbeat", body, "application/json")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	after := getAgentState(t, s, agentSlug, projectID)
	assert.Equal(t, before.Phase, after.Phase, "a project entry keyed by the removed groveId name must not change agent phase")
	assert.Equal(t, before.Activity, after.Activity, "a project entry keyed by the removed groveId name must not change agent activity")
}

// ============================================================================
// A plain hub member who registers a broker that has auto-provide turned on
// must be able to read the broker record and its provider list back
// immediately, through the same user-authenticated path `scion
// runtime-broker status` uses. Turning auto-provide on needs
// broker.auto_provide, which a hub member does not hold, so the setting is
// written to the store directly after registration.
// ============================================================================
func TestBrokerAuthz_AutoProvideRegistration_StatusSeesProviderImmediately(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	// A plain hub member — not a super-admin, not the broker's HMAC self —
	// standing in for the operator who ran `scion runtime-broker register
	// --auto-provide` and then `scion runtime-broker status`.
	operator := &store.User{
		ID:          tid("user-status-operator"),
		Email:       "status-operator@test.com",
		DisplayName: "Operator",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, operator))
	ensureHubMembership(ctx, s, operator.ID)

	// Phase 1: POST /api/v1/brokers — create the broker registration, then
	// turn auto-provide on in the store.
	createRec := doRequestAsUserLoopback(t, srv, operator, http.MethodPost, "/api/v1/brokers",
		CreateBrokerRegistrationRequest{
			Name: "status-broker",
		})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var createResp CreateBrokerRegistrationResponse
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&createResp))
	require.NotEmpty(t, createResp.BrokerID)
	require.NotEmpty(t, createResp.JoinToken)
	setBrokerAutoProvide(t, s, createResp.BrokerID, true)

	// Phase 2: POST /api/v1/brokers/join — unauthenticated, the join token is
	// the credential.
	joinRec := doRequestNoAuthLoopback(t, srv, http.MethodPost, "/api/v1/brokers/join",
		BrokerJoinRequest{
			BrokerID:  createResp.BrokerID,
			JoinToken: createResp.JoinToken,
			Hostname:  "status-broker",
			Version:   "0.1.0",
		})
	require.Equal(t, http.StatusOK, joinRec.Code, joinRec.Body.String())

	// Link the broker to a project, mirroring the CLI's "If project is
	// linked, offer to add this broker as a provider" step that prints
	// "Broker added as provider to project 'X'".
	registerRec := doRequestAsUser(t, srv, operator, http.MethodPost, "/api/v1/projects/register",
		RegisterProjectRequest{
			Name:     "Global",
			BrokerID: createResp.BrokerID,
		})
	require.Equal(t, http.StatusOK, registerRec.Code, registerRec.Body.String())
	var registerResp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(registerRec.Body).Decode(&registerResp))
	require.NotNil(t, registerResp.Project)

	// Read path: the same operator immediately runs `scion runtime-broker
	// status`, which fetches the broker record and its provider list as a
	// user (never as the broker's own HMAC identity).
	getRec := doRequestAsUser(t, srv, operator, http.MethodGet,
		"/api/v1/runtime-brokers/"+createResp.BrokerID, nil)
	assert.Equal(t, http.StatusOK, getRec.Code,
		"the broker's own registering user must be able to read it back; got: %s", getRec.Body.String())

	projectsRec := doRequestAsUser(t, srv, operator, http.MethodGet,
		"/api/v1/runtime-brokers/"+createResp.BrokerID+"/projects", nil)
	require.Equal(t, http.StatusOK, projectsRec.Code,
		"the broker's own registering user must be able to list its providers; got: %s", projectsRec.Body.String())

	var projectsResp ListBrokerProjectsResponse
	require.NoError(t, json.NewDecoder(projectsRec.Body).Decode(&projectsResp))
	require.Len(t, projectsResp.Projects, 1,
		"the just-linked project must show up immediately, not '(none)'")
	assert.Equal(t, registerResp.Project.ID, projectsResp.Projects[0].ProjectID)
}

// autoProvideBrokerWithProject registers a broker as owner, turns its
// auto-provide setting on in the store, and links it to a new,
// owner-created project via the two-phase register flow (mirroring the
// CLI's `register` + project-link step). It returns the broker ID and the
// created project (with its real name and git remote, for the project
// visibility checks).
func autoProvideBrokerWithProject(t *testing.T, srv *Server, owner *store.User, brokerName, projectName, gitRemote string) (brokerID string, project *store.Project) {
	t.Helper()

	createRec := doRequestAsUserLoopback(t, srv, owner, http.MethodPost, "/api/v1/brokers",
		CreateBrokerRegistrationRequest{Name: brokerName})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var createResp CreateBrokerRegistrationResponse
	require.NoError(t, json.NewDecoder(createRec.Body).Decode(&createResp))
	setBrokerAutoProvide(t, srv.store, createResp.BrokerID, true)

	joinRec := doRequestNoAuthLoopback(t, srv, http.MethodPost, "/api/v1/brokers/join",
		BrokerJoinRequest{
			BrokerID:  createResp.BrokerID,
			JoinToken: createResp.JoinToken,
			Hostname:  brokerName,
			Version:   "0.1.0",
		})
	require.Equal(t, http.StatusOK, joinRec.Code, joinRec.Body.String())

	registerRec := doRequestAsUser(t, srv, owner, http.MethodPost, "/api/v1/projects/register",
		RegisterProjectRequest{
			Name:      projectName,
			GitRemote: gitRemote,
			BrokerID:  createResp.BrokerID,
		})
	require.Equal(t, http.StatusOK, registerRec.Code, registerRec.Body.String())
	var registerResp RegisterProjectResponse
	require.NoError(t, json.NewDecoder(registerRec.Body).Decode(&registerResp))
	require.NotNil(t, registerResp.Project)

	return createResp.BrokerID, registerResp.Project
}

// TestBrokerAuthz_GetBrokerProjects_HidesUnreadableProjects proves that
// broker.read must not double as project.read for every project an
// auto-provide broker happens to serve. A hub member with no access to
// "SecretProj" must not learn its name, slug, or git remote through GET
// /runtime-brokers/{id}/projects, even though they can read the broker
// record itself. The owner, who created both the broker and the project,
// must still see it — that immediate-visibility behavior must keep working
// under the filter.
func TestBrokerAuthz_GetBrokerProjects_HidesUnreadableProjects(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID:          tid("user-provider-filter-owner"),
		Email:       "provider-filter-owner@test.com",
		DisplayName: "Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	outsider := &store.User{
		ID:          tid("user-provider-filter-outsider"),
		Email:       "provider-filter-outsider@test.com",
		DisplayName: "Outsider",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, outsider))
	ensureHubMembership(ctx, s, outsider.ID) // hub member, but not a project member

	brokerID, project := autoProvideBrokerWithProject(t, srv, owner,
		"provider-filter-broker", "SecretProj", "https://github.com/acme/private-repo.git")

	// The owner must still see their own auto-provided project immediately
	// after registration — the filter must not regress that.
	ownerRec := doRequestAsUser(t, srv, owner, http.MethodGet,
		"/api/v1/runtime-brokers/"+brokerID+"/projects", nil)
	require.Equal(t, http.StatusOK, ownerRec.Code, ownerRec.Body.String())
	var ownerResp ListBrokerProjectsResponse
	require.NoError(t, json.NewDecoder(ownerRec.Body).Decode(&ownerResp))
	require.Len(t, ownerResp.Projects, 1, "the owner must still see their own project")
	assert.Equal(t, project.ID, ownerResp.Projects[0].ProjectID)
	assert.Equal(t, "SecretProj", ownerResp.Projects[0].ProjectName)

	// A hub member with no access to the project must get a 200 (broker.read
	// still allows reading the broker's provider list as a concept), but the
	// project itself — including its name and git remote — must not appear.
	outsiderRec := doRequestAsUser(t, srv, outsider, http.MethodGet,
		"/api/v1/runtime-brokers/"+brokerID+"/projects", nil)
	require.Equal(t, http.StatusOK, outsiderRec.Code, outsiderRec.Body.String())
	assert.NotContains(t, outsiderRec.Body.String(), "SecretProj",
		"an outsider must never see the project name through the broker's provider list")
	assert.NotContains(t, outsiderRec.Body.String(), "private-repo",
		"an outsider must never see the project's git remote through the broker's provider list")
	var outsiderResp ListBrokerProjectsResponse
	require.NoError(t, json.NewDecoder(outsiderRec.Body).Decode(&outsiderResp))
	assert.Empty(t, outsiderResp.Projects, "an outsider must not see a project they cannot read")
}

// TestBrokerAuthz_GetBrokerProjects_AdminSeesAll checks that the
// project-read filter goes through the normal authz path: a super-admin
// sees every project a broker serves through the ordinary project.read
// grant, including projects it never joined, the same way it would through
// any other project listing.
func TestBrokerAuthz_GetBrokerProjects_AdminSeesAll(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID:          tid("user-provider-filter-admin-owner"),
		Email:       "provider-filter-admin-owner@test.com",
		DisplayName: "Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	adminID := tid("user-provider-filter-admin")
	createTestUserWithRole(t, s, adminID, "provider-filter-admin@test.com", "admin", store.SystemRoleSuperAdmin)
	admin, err := s.GetUser(ctx, adminID)
	require.NoError(t, err)
	ensureHubMembership(ctx, s, admin.ID)

	brokerID, project := autoProvideBrokerWithProject(t, srv, owner,
		"provider-filter-admin-broker", "AdminVisibleProj", "https://github.com/acme/admin-repo.git")

	adminRec := doRequestAsUser(t, srv, admin, http.MethodGet,
		"/api/v1/runtime-brokers/"+brokerID+"/projects", nil)
	require.Equal(t, http.StatusOK, adminRec.Code, adminRec.Body.String())
	var adminResp ListBrokerProjectsResponse
	require.NoError(t, json.NewDecoder(adminRec.Body).Decode(&adminResp))
	require.Len(t, adminResp.Projects, 1, "a super-admin must keep the usual bypass and see every project")
	assert.Equal(t, project.ID, adminResp.Projects[0].ProjectID)
}

// TestGetBrokerProjects_IsDefault covers ptone/scion#5413: each provider
// row in GET /runtime-brokers/{id}/projects says whether the listed broker is
// the project's default Runtime Broker, so the web needs no per-project
// read. The marker rides on rows that already passed the project read
// filter, so a caller who cannot read the project still sees no row.
func TestGetBrokerProjects_IsDefault(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	owner := &store.User{
		ID:          tid("user-isdefault-owner"),
		Email:       "isdefault-owner@test.com",
		DisplayName: "Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	outsider := &store.User{
		ID:          tid("user-isdefault-outsider"),
		Email:       "isdefault-outsider@test.com",
		DisplayName: "Outsider",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, outsider))
	ensureHubMembership(ctx, s, outsider.ID)

	adminID := tid("user-isdefault-admin")
	createTestUserWithRole(t, s, adminID, "isdefault-admin@test.com", "admin", store.SystemRoleSuperAdmin)
	admin, err := s.GetUser(ctx, adminID)
	require.NoError(t, err)
	ensureHubMembership(ctx, s, admin.ID)

	defaultBrokerID, project := autoProvideBrokerWithProject(t, srv, owner,
		"isdefault-broker", "DefaultProj", "https://github.com/acme/default-repo.git")

	// A second broker also provides for the project but is not its default.
	other := newTestBroker(t, s, "isdefault-other")
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: other.ID, BrokerName: other.Name, Status: store.BrokerStatusOnline,
	}))

	stored, err := s.GetProject(ctx, project.ID)
	require.NoError(t, err)
	stored.DefaultRuntimeBrokerID = defaultBrokerID
	require.NoError(t, s.UpdateProject(ctx, stored))

	list := func(t *testing.T, user *store.User, brokerID string) ListBrokerProjectsResponse {
		t.Helper()
		rec := doRequestAsUser(t, srv, user, http.MethodGet, "/api/v1/runtime-brokers/"+brokerID+"/projects", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ListBrokerProjectsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		return resp
	}

	t.Run("the default broker's row is marked", func(t *testing.T) {
		resp := list(t, owner, defaultBrokerID)
		require.Len(t, resp.Projects, 1)
		assert.Equal(t, project.ID, resp.Projects[0].ProjectID)
		assert.True(t, resp.Projects[0].IsDefault, "the project's default broker must list it with isDefault")
	})

	t.Run("another provider's row is not marked", func(t *testing.T) {
		resp := list(t, admin, other.ID)
		require.Len(t, resp.Projects, 1)
		assert.Equal(t, project.ID, resp.Projects[0].ProjectID)
		assert.False(t, resp.Projects[0].IsDefault, "a broker that is not the project's default must not mark it")
	})

	t.Run("an unreadable project is still filtered out", func(t *testing.T) {
		resp := list(t, outsider, defaultBrokerID)
		assert.Empty(t, resp.Projects, "a caller who cannot read the project gets no row, marked or not")
	})
}

// TestBrokerAuthz_GetBrokerProjects_ToleratesNotFoundProject proves that a
// provider record whose project has since been deleted (omitted from the
// batched ListProjectSummaries read — the row was removed but the provider
// record wasn't yet cleaned up) does not fail the whole request:
// getBrokerProjects must not treat that missing row as an error. The provider
// entry itself is still returned (to a caller who can read it) with no name or
// git remote, since only the enrichment step — not the entry — is skipped.
func TestBrokerAuthz_GetBrokerProjects_ToleratesNotFoundProject(t *testing.T) {
	// The wrapper is installed before autoProvideBrokerWithProject, whose
	// project registration emits a mutation audit that reads srv.store
	// from a goroutine (ptone/scion#3184).
	var missingProjectID atomic.Value
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListProjectSummaries: func(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions) (*store.ListResult[store.Project], error) {
				res, err := inner.ListProjectSummaries(ctx, filter, opts)
				if err != nil {
					return nil, err
				}
				omit, _ := missingProjectID.Load().(string)
				if omit == "" {
					return res, nil
				}
				filtered := make([]store.Project, 0, len(res.Items))
				for _, item := range res.Items {
					if item.ID != omit {
						filtered = append(filtered, item)
					}
				}
				res.Items = filtered
				return res, nil
			},
		}
	})
	ctx := context.Background()

	owner := &store.User{
		ID:          tid("user-getproject-notfound-owner"),
		Email:       "getproject-notfound-owner@test.com",
		DisplayName: "Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	brokerID, project := autoProvideBrokerWithProject(t, srv, owner,
		"notfound-project-broker", "StaleProj", "https://github.com/acme/stale-repo.git")

	missingProjectID.Store(project.ID)
	fault.Arm()

	rec := doRequestAsUser(t, srv, owner, http.MethodGet,
		"/api/v1/runtime-brokers/"+brokerID+"/projects", nil)

	require.Equal(t, http.StatusOK, rec.Code,
		"a provider record whose project row is missing must not fail the whole request: %s", rec.Body.String())

	// The owner's project-owner role binding is scoped to the project ID
	// itself (created at registration), independent of the store.Project
	// record the read filter's authz check would otherwise attach as
	// OwnerID -- so the entry stays in the list even though its project
	// row was missing. The missing-row tolerance ensures no error reaches
	// the client (asserted above via 200), and the entry it could not
	// enrich carries no name or git remote, rather than a stale or
	// fabricated one.
	var resp ListBrokerProjectsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.Len(t, resp.Projects, 1)
	assert.Equal(t, project.ID, resp.Projects[0].ProjectID,
		"the provider entry itself must still be listed; only its project details are unavailable")
	assert.Empty(t, resp.Projects[0].ProjectName,
		"a project whose row was missing must not carry a stale or fabricated name")
	assert.Empty(t, resp.Projects[0].GitRemote,
		"a project whose row was missing must not carry a stale or fabricated git remote")
	assert.False(t, resp.Projects[0].IsDefault,
		"a project whose row was missing cannot be marked as defaulting to this broker")
}

// TestBrokerAuthz_GetBrokerProjects_PropagatesOtherProjectErrors is the other
// side of the same fix: a batched project read failure (a genuine store error,
// e.g. a connection failure) must be reported as an error rather than silently
// treated as missing rows and returning an incomplete list.
func TestBrokerAuthz_GetBrokerProjects_PropagatesOtherProjectErrors(t *testing.T) {
	// Installed before the audited registration; see the previous test.
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListProjectSummaries: func(context.Context, store.ProjectFilter, store.ListOptions) (*store.ListResult[store.Project], error) {
				return nil, errors.New("connection reset by peer")
			},
		}
	})
	ctx := context.Background()

	owner := &store.User{
		ID:          tid("user-getproject-error-owner"),
		Email:       "getproject-error-owner@test.com",
		DisplayName: "Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now(),
	}
	require.NoError(t, s.CreateUser(ctx, owner))
	ensureHubMembership(ctx, s, owner.ID)

	brokerID, _ := autoProvideBrokerWithProject(t, srv, owner,
		"getproject-error-broker", "ErrProj", "https://github.com/acme/err-repo.git")

	fault.Arm()

	rec := doRequestAsUser(t, srv, owner, http.MethodGet,
		"/api/v1/runtime-brokers/"+brokerID+"/projects", nil)

	assert.Equal(t, http.StatusInternalServerError, rec.Code,
		"a genuine store error from ListProjectSummaries must not be silently swallowed into a 200 with an incomplete list, and must map through writeErrorFromErr's default (unrecognized-error) branch: %s", rec.Body.String())
}

// TestGetBrokerProjects_BatchesProjectReads verifies ptone/scion#7300:
// GET /api/v1/runtime-brokers/{id}/projects resolves all providing projects in
// one batched ListProjectSummaries read (zero GetProject calls) while keeping
// per-project read authorization exact (including owner-based and member-based
// visibility) and returning the exact project fields.
func TestGetBrokerProjects_BatchesProjectReads(t *testing.T) {
	var getProjectCalls, listSummariesCalls atomic.Int64
	srv, s, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetProject: func(ctx context.Context, id string) (*store.Project, error) {
				getProjectCalls.Add(1)
				return inner.GetProject(ctx, id)
			},
			OnListProjectSummaries: func(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions) (*store.ListResult[store.Project], error) {
				listSummariesCalls.Add(1)
				return inner.ListProjectSummaries(ctx, filter, opts)
			},
		}
	})
	ctx := context.Background()

	caller := newHubMemberUser(t, s, "broker-batch-caller")
	otherOwner := newHubMemberUser(t, s, "broker-batch-other")
	broker := newTestBroker(t, s, "broker-batch-reads")

	// 1. Owned by caller (project-owner role binding).
	owned := &store.Project{
		ID:                     tid("broker-batch-owned"),
		Name:                   "OwnedProj",
		Slug:                   "broker-batch-owned",
		GitRemote:              "https://github.com/acme/owned.git",
		OwnerID:                caller.ID,
		DefaultRuntimeBrokerID: broker.ID,
	}
	require.NoError(t, s.CreateProject(ctx, owned))
	srv.createProjectMembersGroup(ctx, owned)
	msgAuthzAddProjectMember(t, s, caller.ID, owned.ID, owned.Slug, store.GroupMemberRoleOwner)
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: owned.ID, BrokerID: broker.ID, BrokerName: broker.Name,
		LocalPath: "/tmp/owned", Status: store.BrokerStatusOnline,
	}))

	// 2. Owned by someone else, caller is a project member.
	memberProj := &store.Project{
		ID:        tid("broker-batch-member"),
		Name:      "MemberProj",
		Slug:      "broker-batch-member",
		GitRemote: "https://github.com/acme/member.git",
		OwnerID:   otherOwner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, memberProj))
	srv.createProjectMembersGroup(ctx, memberProj)
	msgAuthzAddProjectMember(t, s, caller.ID, memberProj.ID, memberProj.Slug, store.GroupMemberRoleMember)
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: memberProj.ID, BrokerID: broker.ID, BrokerName: broker.Name,
		LocalPath: "/tmp/member", Status: store.BrokerStatusOnline,
	}))

	// 3. Owned by someone else, caller has no access.
	hidden := &store.Project{
		ID:        tid("broker-batch-hidden"),
		Name:      "HiddenProj",
		Slug:      "broker-batch-hidden",
		GitRemote: "https://github.com/acme/hidden.git",
		OwnerID:   otherOwner.ID,
	}
	require.NoError(t, s.CreateProject(ctx, hidden))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: hidden.ID, BrokerID: broker.ID, BrokerName: broker.Name,
		LocalPath: "/tmp/hidden", Status: store.BrokerStatusOnline,
	}))

	fault.Arm()
	rec := doRequestAsUser(t, srv, caller, http.MethodGet,
		"/api/v1/runtime-brokers/"+broker.ID+"/projects", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, int64(0), getProjectCalls.Load(), "must not call GetProject per providing project")
	assert.Equal(t, int64(1), listSummariesCalls.Load(), "must resolve providing projects in one batched ListProjectSummaries call")

	assert.NotContains(t, rec.Body.String(), hidden.ID)
	assert.NotContains(t, rec.Body.String(), "HiddenProj")
	assert.NotContains(t, rec.Body.String(), "hidden.git")

	var resp ListBrokerProjectsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.Len(t, resp.Projects, 2)
	byID := make(map[string]BrokerProjectInfo, len(resp.Projects))
	for _, p := range resp.Projects {
		byID[p.ProjectID] = p
	}
	assert.Equal(t, BrokerProjectInfo{
		ProjectID:   owned.ID,
		ProjectName: "OwnedProj",
		GitRemote:   "https://github.com/acme/owned.git",
		LocalPath:   "/tmp/owned",
		IsDefault:   true,
	}, byID[owned.ID])
	assert.Equal(t, BrokerProjectInfo{
		ProjectID:   memberProj.ID,
		ProjectName: "MemberProj",
		GitRemote:   "https://github.com/acme/member.git",
		LocalPath:   "/tmp/member",
		IsDefault:   false,
	}, byID[memberProj.ID])
}

// TestBrokerHeartbeat_NoRuntimeGuessPersisted verifies that a heartbeat no
// longer persists a runtime resolved from the agent's profile: the halt
// rule trusts the recorded runtime, so only broker reports write it
// (ptone/scion#4853). The Profile backfill still applies, and display-time
// enrichment (ptone/scion#2262) still resolves the runtime from the
// agent's own profile, not whichever profile is listed first.
func TestBrokerHeartbeat_NoRuntimeGuessPersisted(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:     tid("hb-runtime-broker"),
		Name:   "HB Runtime Broker",
		Slug:   "hb-runtime-broker",
		Status: store.BrokerStatusOnline,
		Profiles: []store.BrokerProfile{
			{Name: "docker-default", Type: "docker", Available: true},
			{Name: "k8s-prod", Type: "kubernetes", Available: true},
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:      tid("hb-runtime-project"),
		Slug:    "hb-runtime-project",
		Name:    "HB Runtime Project",
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     broker.Status,
	}))

	agent := &store.Agent{
		ID:              tid("hb-runtime-agent"),
		Slug:            "hb-runtime-agent",
		Name:            "HB Runtime Agent",
		Template:        "default",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
		Activity:        "working",
		Labels:          map[string]string{},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	code := sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
		Slug:    agent.Slug,
		Status:  "WORKING",
		Phase:   "running",
		Profile: "k8s-prod",
	})
	require.Equal(t, http.StatusOK, code)

	updated := getAgentState(t, s, agent.Slug, project.ID)
	assert.Empty(t, updated.Runtime, "a heartbeat must not persist a runtime guess")
	require.NotNil(t, updated.AppliedConfig)
	assert.Equal(t, "k8s-prod", updated.AppliedConfig.Profile)

	srv.enrichAgentRuntime(ctx, updated)
	assert.Equal(t, "kubernetes", updated.Runtime,
		"display enrichment resolves the agent's own profile, not the broker's first profile")
}

// TestBrokerHeartbeat_UnresolvedProfileDoesNotBackfillRuntime is the
// unresolved-profile counterpart: if the heartbeat's reported profile name
// doesn't match any profile the broker advertises, Runtime must stay empty
// rather than falling back to the broker's docker profile.
func TestBrokerHeartbeat_UnresolvedProfileDoesNotBackfillRuntime(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:     tid("hb-runtime-broker-unresolved"),
		Name:   "HB Runtime Broker Unresolved",
		Slug:   "hb-runtime-broker-unresolved",
		Status: store.BrokerStatusOnline,
		Profiles: []store.BrokerProfile{
			{Name: "docker-default", Type: "docker", Available: true},
			{Name: "k8s-prod", Type: "kubernetes", Available: true},
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:      tid("hb-runtime-project-unresolved"),
		Slug:    "hb-runtime-project-unresolved",
		Name:    "HB Runtime Project Unresolved",
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     broker.Status,
	}))

	agent := &store.Agent{
		ID:              tid("hb-runtime-agent-unresolved"),
		Slug:            "hb-runtime-agent-unresolved",
		Name:            "HB Runtime Agent Unresolved",
		Template:        "default",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
		Activity:        "working",
		Labels:          map[string]string{},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	code := sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
		Slug:    agent.Slug,
		Status:  "WORKING",
		Phase:   "running",
		Profile: "some-other-profile",
	})
	require.Equal(t, http.StatusOK, code)

	updated := getAgentState(t, s, agent.Slug, project.ID)
	assert.Empty(t, updated.Runtime,
		"Runtime must stay empty when the reported profile can't be resolved against the broker's profiles, not fall back to docker")
}

// TestBrokerHeartbeat_NeverOverwritesExplicitRuntime verifies the heartbeat
// backfill never overwrites an already-set Runtime: an agent that already
// has a Runtime and an already-known applied profile is never overwritten,
// even when the broker's profile list would resolve the current profile to
// a different runtime type. The backfill only ever fills in a value that's
// missing.
func TestBrokerHeartbeat_NeverOverwritesExplicitRuntime(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:     tid("hb-runtime-broker-no-overwrite"),
		Name:   "HB Runtime Broker No Overwrite",
		Slug:   "hb-runtime-broker-no-overwrite",
		Status: store.BrokerStatusOnline,
		Profiles: []store.BrokerProfile{
			{Name: "docker-default", Type: "docker", Available: true},
			{Name: "k8s-prod", Type: "kubernetes", Available: true},
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:      tid("hb-runtime-project-no-overwrite"),
		Slug:    "hb-runtime-project-no-overwrite",
		Name:    "HB Runtime Project No Overwrite",
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     broker.Status,
	}))

	agent := &store.Agent{
		ID:              tid("hb-runtime-agent-no-overwrite"),
		Slug:            "hb-runtime-agent-no-overwrite",
		Name:            "HB Runtime Agent No Overwrite",
		Template:        "default",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
		Activity:        "working",
		Labels:          map[string]string{},
		Runtime:         "docker",
		AppliedConfig:   &store.AgentAppliedConfig{Profile: "k8s-prod"},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	// The heartbeat reports the same profile the agent already has on
	// record, so this is not a first-time Profile backfill — Runtime must
	// stay untouched even though "k8s-prod" resolves to kubernetes.
	code := sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
		Slug:    agent.Slug,
		Status:  "WORKING",
		Phase:   "running",
		Profile: "k8s-prod",
	})
	require.Equal(t, http.StatusOK, code)

	updated := getAgentState(t, s, agent.Slug, project.ID)
	assert.Equal(t, "docker", updated.Runtime,
		"an explicitly-set Runtime must not be silently overwritten by the heartbeat backfill")
}

// TestBrokerHeartbeat_RuntimeNotOverwrittenWhenProfileFirstBackfilledSamePass
// proves the backfill is a pure fill-in, not a re-derivation: even when a
// heartbeat backfills AppliedConfig.Profile for the first time (it was
// previously unknown) in the same pass, an already-set Runtime is left
// alone, even though the newly-known profile would resolve to a different
// runtime type. The only writer of a non-empty Runtime elsewhere in the hub
// for a broker-hosted agent (the dispatch response path) sets Runtime from
// the broker's own AgentInfo for the agent it actually started (recording
// Profile too when AppliedConfig exists), so "Runtime set, Profile still
// unknown" is exactly the authoritative case this backfill must not touch.
func TestBrokerHeartbeat_RuntimeNotOverwrittenWhenProfileFirstBackfilledSamePass(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:     tid("hb-runtime-broker-refresh"),
		Name:   "HB Runtime Broker Refresh",
		Slug:   "hb-runtime-broker-refresh",
		Status: store.BrokerStatusOnline,
		Profiles: []store.BrokerProfile{
			{Name: "docker-default", Type: "docker", Available: true},
			{Name: "k8s-prod", Type: "kubernetes", Available: true},
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:      tid("hb-runtime-project-refresh"),
		Slug:    "hb-runtime-project-refresh",
		Name:    "HB Runtime Project Refresh",
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     broker.Status,
	}))

	// Runtime is already authoritatively set to "kubernetes" (e.g. from the
	// dispatch response path), and AppliedConfig is nil so Profile is still
	// unknown to the hub.
	agent := &store.Agent{
		ID:              tid("hb-runtime-agent-refresh"),
		Slug:            "hb-runtime-agent-refresh",
		Name:            "HB Runtime Agent Refresh",
		Template:        "default",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
		Activity:        "working",
		Labels:          map[string]string{},
		Runtime:         "kubernetes",
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	// The heartbeat backfills Profile for the first time, and it resolves to
	// a *different* type (docker) than the Runtime already on record.
	code := sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
		Slug:    agent.Slug,
		Status:  "WORKING",
		Phase:   "running",
		Profile: "docker-default",
	})
	require.Equal(t, http.StatusOK, code)

	updated := getAgentState(t, s, agent.Slug, project.ID)
	require.NotNil(t, updated.AppliedConfig)
	assert.Equal(t, "docker-default", updated.AppliedConfig.Profile)
	assert.Equal(t, "kubernetes", updated.Runtime,
		"an already-set Runtime must be kept even when this same heartbeat pass first backfills a Profile that would resolve to a different type")
}

// TestBrokerHeartbeat_BrokerLoadedOnceForCapabilitiesAndBackfill proves the
// lazy, memoised broker load shared by the Capabilities refresh and the
// Profile backfill's flat-broker check (loadHeartbeatBroker) reads the
// broker row at most once per heartbeat, even when the Capabilities block
// and two agents needing a Profile backfill all call it. Without the
// memoisation (heartbeatBrokerLoaded), this would be three separate reads.
func TestBrokerHeartbeat_BrokerLoadedOnceForCapabilitiesAndBackfill(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:     tid("hb-load-once-broker"),
		Name:   "HB Load Once Broker",
		Slug:   "hb-load-once-broker",
		Status: store.BrokerStatusOnline,
		Profiles: []store.BrokerProfile{
			{Name: "k8s-prod", Type: "kubernetes", Available: true},
		},
		Capabilities: &store.BrokerCapabilities{Sync: true},
		Created:      time.Now(),
		Updated:      time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:      tid("hb-load-once-project"),
		Slug:    "hb-load-once-project",
		Name:    "HB Load Once Project",
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     broker.Status,
	}))

	agent1 := &store.Agent{
		ID:              tid("hb-load-once-agent-1"),
		Slug:            "hb-load-once-agent-1",
		Name:            "HB Load Once Agent 1",
		Template:        "default",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
		Activity:        "working",
		Labels:          map[string]string{},
	}
	require.NoError(t, s.CreateAgent(ctx, agent1))

	agent2 := &store.Agent{
		ID:              tid("hb-load-once-agent-2"),
		Slug:            "hb-load-once-agent-2",
		Name:            "HB Load Once Agent 2",
		Template:        "default",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
		Activity:        "working",
		Labels:          map[string]string{},
	}
	require.NoError(t, s.CreateAgent(ctx, agent2))

	counting := newCountingBrokerLoadStore(s, nil)
	srv.store = counting.asStore()
	defer func() { srv.store = s }()

	hb := brokerHeartbeatRequest{
		Status:       "online",
		Capabilities: &store.BrokerCapabilities{Sync: true, Attach: true},
		Projects: []brokerProjectHeartbeat{
			{
				ProjectID: project.ID,
				Agents: []brokerAgentHeartbeat{
					{Slug: agent1.Slug, Status: "WORKING", Phase: "running", Profile: "k8s-prod"},
					{Slug: agent2.Slug, Status: "WORKING", Phase: "running", Profile: "k8s-prod"},
				},
			},
		},
	}
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+broker.ID+"/heartbeat", hb)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, 1, counting.getRuntimeBrokerCalls,
		"the broker row backing both the Capabilities refresh and the Profile backfill for two agents must be read exactly once per heartbeat")

	updated1 := getAgentState(t, s, agent1.Slug, project.ID)
	updated2 := getAgentState(t, s, agent2.Slug, project.ID)
	for _, u := range []*store.Agent{updated1, updated2} {
		require.NotNil(t, u.AppliedConfig)
		assert.Equal(t, "k8s-prod", u.AppliedConfig.Profile, "the Profile should be backfilled")
		assert.Empty(t, u.Runtime, "a heartbeat must not persist a runtime guess")
	}

	updatedBroker, err := s.GetRuntimeBroker(ctx, broker.ID)
	require.NoError(t, err)
	require.NotNil(t, updatedBroker.Capabilities)
	assert.True(t, updatedBroker.Capabilities.Attach, "capabilities should be refreshed from the heartbeat")
}

// TestBrokerHeartbeat_NoBrokerLoadWhenNothingNeedsIt proves the broker row is
// never read when a heartbeat carries no Capabilities and every agent
// already has a Runtime: the common-case path the lazy load exists to avoid
// regressing back into an unconditional read on every heartbeat.
func TestBrokerHeartbeat_NoBrokerLoadWhenNothingNeedsIt(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:     tid("hb-no-load-broker"),
		Name:   "HB No Load Broker",
		Slug:   "hb-no-load-broker",
		Status: store.BrokerStatusOnline,
		Profiles: []store.BrokerProfile{
			{Name: "k8s-prod", Type: "kubernetes", Available: true},
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:      tid("hb-no-load-project"),
		Slug:    "hb-no-load-project",
		Name:    "HB No Load Project",
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     broker.Status,
	}))

	agent := &store.Agent{
		ID:              tid("hb-no-load-agent"),
		Slug:            "hb-no-load-agent",
		Name:            "HB No Load Agent",
		Template:        "default",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "running",
		Activity:        "working",
		Labels:          map[string]string{},
		Runtime:         "kubernetes",
		AppliedConfig:   &store.AgentAppliedConfig{Profile: "k8s-prod"},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	counting := newCountingBrokerLoadStore(s, nil)
	srv.store = counting.asStore()
	defer func() { srv.store = s }()

	code := sendHeartbeat(t, srv, broker.ID, project.ID, brokerAgentHeartbeat{
		Slug:    agent.Slug,
		Status:  "WORKING",
		Phase:   "running",
		Profile: "k8s-prod",
	})
	require.Equal(t, http.StatusOK, code)

	assert.Equal(t, 0, counting.getRuntimeBrokerCalls,
		"a heartbeat with no Capabilities and no agent needing a Runtime backfill must not read the broker row at all")
}

// TestBrokerHeartbeat_BrokerLoadErrorDoesNotCrashOrBlockStatusUpdate proves
// that a GetRuntimeBroker failure does not crash the handler: the
// Capabilities refresh logs and skips instead of dereferencing a nil broker,
// no Runtime is persisted (Runtime stays empty), and the agent's
// status update — which does not depend on the
// broker row — is still applied.
func TestBrokerHeartbeat_BrokerLoadErrorDoesNotCrashOrBlockStatusUpdate(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	broker := &store.RuntimeBroker{
		ID:     tid("hb-load-err-broker"),
		Name:   "HB Load Err Broker",
		Slug:   "hb-load-err-broker",
		Status: store.BrokerStatusOnline,
		Profiles: []store.BrokerProfile{
			{Name: "k8s-prod", Type: "kubernetes", Available: true},
		},
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	project := &store.Project{
		ID:      tid("hb-load-err-project"),
		Slug:    "hb-load-err-project",
		Name:    "HB Load Err Project",
		Created: time.Now(),
		Updated: time.Now(),
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   broker.ID,
		BrokerName: broker.Name,
		Status:     broker.Status,
	}))

	agent := &store.Agent{
		ID:              tid("hb-load-err-agent"),
		Slug:            "hb-load-err-agent",
		Name:            "HB Load Err Agent",
		Template:        "default",
		ProjectID:       project.ID,
		RuntimeBrokerID: broker.ID,
		Phase:           "provisioning",
		Activity:        "starting",
		Labels:          map[string]string{},
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	counting := newCountingBrokerLoadStore(s, errors.New("connection reset by peer"))
	srv.store = counting.asStore()
	defer func() { srv.store = s }()

	hb := brokerHeartbeatRequest{
		Status:       "online",
		Capabilities: &store.BrokerCapabilities{Sync: true},
		Projects: []brokerProjectHeartbeat{
			{
				ProjectID: project.ID,
				Agents: []brokerAgentHeartbeat{
					{Slug: agent.Slug, Status: "WORKING", Phase: "running", Activity: "working", Profile: "k8s-prod"},
				},
			},
		},
	}

	var rec *httptest.ResponseRecorder
	require.NotPanics(t, func() {
		rec = doRequest(t, srv, http.MethodPost, "/api/v1/runtime-brokers/"+broker.ID+"/heartbeat", hb)
	}, "a GetRuntimeBroker failure must not panic the heartbeat handler")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	updated := getAgentState(t, s, agent.Slug, project.ID)
	assert.Empty(t, updated.Runtime, "a heartbeat must not persist a runtime")
	assert.Equal(t, "running", updated.Phase, "the agent's status update must still apply even though the broker load failed")
	assert.Equal(t, "working", updated.Activity)
}
