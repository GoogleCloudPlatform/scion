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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokeridentity"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerownership"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ptone/scion#2715: an explicitly named broker that does not exist at all is a
// 404 runtime_broker_not_found whose message names the broker and lists the
// brokers the caller can use — not a misleading 503.
func TestCreateAgent_UnknownBroker_Returns404(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, _, project := setupCreateAgentServer(t, disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:            "unknown-broker-agent",
		ProjectID:       project.ID,
		Task:            "do something",
		RuntimeBrokerID: "no-such-broker",
	})

	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, ErrCodeRuntimeBrokerNotFound, resp.Error.Code)
	assert.Contains(t, resp.Error.Message, `"no-such-broker"`)
	assert.Contains(t, resp.Error.Message, `"Create Test Broker"`,
		"message must list the brokers the caller can use (the CLI prints only the message)")
	assert.Equal(t, "no-such-broker", resp.Error.Details["requestedBrokerId"])
}

// Same as above, through the project-scoped create route the CLI uses.
func TestCreateProjectAgent_UnknownBroker_Returns404(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, _, project := setupCreateAgentServer(t, disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/agents", CreateAgentRequest{
		Name:            "unknown-broker-agent",
		Task:            "do something",
		RuntimeBrokerID: "no-such-broker",
	})

	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, ErrCodeRuntimeBrokerNotFound, resp.Error.Code)
}

// With no usable brokers, the 404 message says so instead of listing nothing.
func TestResolveRuntimeBroker_UnknownBroker_NoUsableBrokers(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	project := &store.Project{ID: tid("nf-empty-project"), Slug: "nf-empty", Name: "NF Empty"}
	require.NoError(t, s.CreateProject(ctx, project))

	w := httptest.NewRecorder()
	sel, err := srv.resolveRuntimeBroker(devUserContext(ctx), w, "ghost", project)
	require.Error(t, err)
	assert.Empty(t, sel.BrokerID)
	require.Equal(t, http.StatusNotFound, w.Code)
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, ErrCodeRuntimeBrokerNotFound, resp.Error.Code)
	assert.Contains(t, resp.Error.Message, `"ghost" not found`)
	assert.Contains(t, resp.Error.Message, "no runtime brokers are currently available")
}

// An explicitly named broker that exists but is offline gets 503
// runtime_broker_unavailable at resolution (not 404), whether it is named by
// ID, name or slug.
func TestResolveRuntimeBroker_ExistingOfflineProvider_Returns503(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("nf-off-project"), Slug: "nf-off", Name: "NF Offline"}
	require.NoError(t, s.CreateProject(ctx, project))
	offline := &store.RuntimeBroker{
		ID: tid("nf-off-broker"), Name: "Offline Broker", Slug: "offline-broker",
		Status: store.BrokerStatusOffline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, offline))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: offline.ID, BrokerName: offline.Name,
		Status: store.BrokerStatusOffline,
	}))

	for _, ref := range []string{offline.ID, offline.Name, offline.Slug} {
		w := httptest.NewRecorder()
		sel, err := srv.resolveRuntimeBroker(devUserContext(ctx), w, ref, project)
		require.Error(t, err, "ref=%q", ref)
		assert.Empty(t, sel.BrokerID, "ref=%q", ref)
		require.Equal(t, http.StatusServiceUnavailable, w.Code, "ref=%q", ref)
		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeRuntimeBrokerUnavail, resp.Error.Code, "ref=%q", ref)
	}
}

// End to end through the create route: an offline explicit broker is refused
// with 503 before any agent row is created, and nothing is dispatched.
func TestCreateAgent_ExplicitOfflineBroker_Returns503NoAgentRow(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s, project := setupCreateAgentServer(t, disp)
	ctx := context.Background()

	offline := &store.RuntimeBroker{
		ID: tid("create-off-broker"), Name: "Create Offline Broker", Slug: "create-offline-broker",
		Status: store.BrokerStatusOffline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, offline))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: offline.ID, BrokerName: offline.Name,
		Status: store.BrokerStatusOffline,
	}))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/agents", CreateAgentRequest{
		Name:            "offline-broker-agent",
		Task:            "do something",
		RuntimeBrokerID: offline.Slug,
	})
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, ErrCodeRuntimeBrokerUnavail, resp.Error.Code)

	_, err := s.GetAgentBySlug(ctx, project.ID, "offline-broker-agent")
	assert.True(t, errors.Is(err, store.ErrNotFound), "no agent row may be created, got %v", err)
}

// An existing offline broker that is not yet a provider is neither linked
// nor reported as not found: 503, and no provider row is written.
func TestResolveRuntimeBroker_ExistingOfflineNonProvider_Returns503NoLink(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("nf-offlink-project"), Slug: "nf-offlink", Name: "NF Offline Link"}
	require.NoError(t, s.CreateProject(ctx, project))
	offline := &store.RuntimeBroker{
		ID: tid("nf-offlink-broker"), Name: "Offline Unlinked Broker", Slug: "offline-unlinked-broker",
		Status: store.BrokerStatusOffline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, offline))

	w := httptest.NewRecorder()
	sel, err := srv.resolveRuntimeBroker(devUserContext(ctx), w, offline.Slug, project)
	require.Error(t, err)
	assert.Empty(t, sel.BrokerID)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())

	_, err = s.GetProjectProvider(ctx, project.ID, offline.ID)
	assert.True(t, errors.Is(err, store.ErrNotFound), "offline broker must not be auto-linked, got %v", err)
	updated, err := s.GetProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Empty(t, updated.DefaultRuntimeBrokerID, "offline broker must not become the project default")
}

// An explicit --broker <slug> for a broker that is not yet linked to the
// project is refused with 422 runtime_broker_not_linked (no auto-link).
func TestResolveRuntimeBroker_ExplicitSlugNotYetProvider_RefusesNotLinked(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("nf-slug-project"), Slug: "nf-slug", Name: "NF Slug"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{
		ID: tid("nf-slug-broker"), Name: "Slug Only Broker", Slug: "slug-only-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	w := httptest.NewRecorder()
	callerCtx := devUserContext(ctx)
	sel, err := srv.resolveRuntimeBroker(callerCtx, w, "slug-only-broker", project)
	require.Error(t, err)
	assert.Empty(t, sel.BrokerID)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), ErrCodeRuntimeBrokerNotLinked)

	_, err = s.GetProjectProvider(ctx, project.ID, broker.ID)
	assert.True(t, errors.Is(err, store.ErrNotFound), "unlinked broker must not be auto-linked")
}

func TestFindBrokerByIDOrSlug(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()
	broker := &store.RuntimeBroker{
		ID: tid("find-broker"), Name: "Find Me Broker", Slug: "find-me-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))

	for _, ref := range []string{broker.ID, "Find Me Broker", "find me broker", "find-me-broker", "FIND-ME-BROKER"} {
		got, err := srv.findBrokerByIDOrSlug(ctx, ref)
		require.NoError(t, err, "ref=%q", ref)
		assert.Equal(t, broker.ID, got.ID, "ref=%q", ref)
	}

	_, err := srv.findBrokerByIDOrSlug(ctx, "does-not-exist")
	assert.True(t, errors.Is(err, store.ErrNotFound), "unknown identifier must be ErrNotFound, got %v", err)
}

// A case variant of an existing provider's slug or name resolves to that
// provider through the provider match, never through the auto-link path:
// the provider row (LocalPath, LinkedBy) is left untouched, and a non-admin
// caller (who may not update the project) is not refused with 403.
func TestResolveRuntimeBroker_ProviderCaseVariant_DoesNotRelink(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("nf-case-project"), Slug: "nf-case", Name: "NF Case"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{
		ID: tid("nf-case-broker"), Name: "Case Broker", Slug: "case-broker",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: broker.ID, BrokerName: broker.Name,
		LocalPath: "/srv/linked/path", LinkedBy: "cli", Status: store.BrokerStatusOnline,
	}))

	callers := map[string]context.Context{
		"admin":     devUserContext(ctx),
		"non-admin": memberContext(ctx),
	}
	for caller, cctx := range callers {
		for _, ref := range []string{"CASE-BROKER", "CASE BROKER", "case broker"} {
			w := httptest.NewRecorder()
			sel, err := srv.resolveRuntimeBroker(cctx, w, ref, project)
			require.NoError(t, err, "caller=%s ref=%q body=%s", caller, ref, w.Body.String())
			assert.Equal(t, broker.ID, sel.BrokerID, "caller=%s ref=%q", caller, ref)

			provider, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
			require.NoError(t, err)
			assert.Equal(t, "/srv/linked/path", provider.LocalPath, "caller=%s ref=%q", caller, ref)
			assert.Equal(t, "cli", provider.LinkedBy, "caller=%s ref=%q", caller, ref)
		}
	}
}

// Error responses for an explicit broker list only the brokers the caller
// may use: an online provider the caller cannot dispatch to is left out of
// both the 503 (offline broker) and the 404 (unknown broker).
func TestResolveRuntimeBroker_ExplicitBrokerErrors_ListOnlyUsableBrokers(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("nf-usable-project"), Slug: "nf-usable", Name: "NF Usable"}
	require.NoError(t, s.CreateProject(ctx, project))
	// As project admin the member may update the project (and so auto-link
	// a broker) but still may not dispatch to a non-AutoProvide broker.
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: tid("nf-member"), Email: "member@example.com", DisplayName: "Member",
		Role: store.UserRoleMember, Status: "active",
	}))
	grantProjectRole(t, s, tid("nf-member"), project.ID, "project-admin")
	addProvider := func(b *store.RuntimeBroker) {
		require.NoError(t, s.CreateRuntimeBroker(ctx, b))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: b.ID, BrokerName: b.Name, Status: b.Status,
		}))
	}
	offline := &store.RuntimeBroker{ID: tid("nf-usable-off"), Name: "Usable Offline", Slug: "usable-offline", Status: store.BrokerStatusOffline}
	shared := &store.RuntimeBroker{ID: tid("nf-usable-shared"), Name: "Shared Broker", Slug: "shared-broker", Status: store.BrokerStatusOnline, AutoProvide: true}
	// Owned by another user and linked without its owner's consent.
	private := &store.RuntimeBroker{ID: tid("nf-usable-private"), Name: "Private Broker", Slug: "private-broker", Status: store.BrokerStatusOnline, CreatedBy: tid("nf-usable-owner")}
	addProvider(offline)
	addProvider(shared)
	addProvider(private)

	listed := func(t *testing.T, resp ErrorResponse) []string {
		t.Helper()
		raw, ok := resp.Error.Details["availableBrokers"].([]interface{})
		require.True(t, ok, "availableBrokers must be a list, got %T", resp.Error.Details["availableBrokers"])
		var ids []string
		for _, entry := range raw {
			m, ok := entry.(map[string]interface{})
			require.True(t, ok)
			ids = append(ids, m["id"].(string))
		}
		return ids
	}

	t.Run("offline provider 503", func(t *testing.T) {
		w := httptest.NewRecorder()
		_, err := srv.resolveRuntimeBroker(memberContext(ctx), w, offline.Slug, project)
		require.Error(t, err)
		require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, []string{shared.ID}, listed(t, resp))
	})

	t.Run("unlinked offline broker refused 422", func(t *testing.T) {
		unlinked := &store.RuntimeBroker{ID: tid("nf-usable-unlinked"), Name: "Usable Unlinked", Slug: "usable-unlinked", Status: store.BrokerStatusOffline, CreatedBy: tid("nf-member")}
		require.NoError(t, s.CreateRuntimeBroker(ctx, unlinked))
		w := httptest.NewRecorder()
		_, err := srv.resolveRuntimeBroker(memberContext(ctx), w, unlinked.Slug, project)
		require.Error(t, err)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
		_, err = s.GetProjectProvider(ctx, project.ID, unlinked.ID)
		assert.True(t, errors.Is(err, store.ErrNotFound), "unlinked broker must not be linked, got %v", err)
	})

	t.Run("unknown broker 404", func(t *testing.T) {
		w := httptest.NewRecorder()
		_, err := srv.resolveRuntimeBroker(memberContext(ctx), w, "ghost", project)
		require.Error(t, err)
		require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, []string{shared.ID}, listed(t, resp))
		assert.Contains(t, resp.Error.Message, `"Shared Broker"`)
		assert.False(t, strings.Contains(resp.Error.Message, "Private Broker"), resp.Error.Message)
	})
}

// A provider requested by its broker's current name after a rename (provider
// rows keep the name from link time) resolves to the existing provider
// instead of re-linking it: the provider row is unchanged and a caller
// without project-update rights is not refused. Offline is still a 503.
func TestResolveRuntimeBroker_RenamedProvider_DoesNotRelink(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("nf-rename-project"), Slug: "nf-rename", Name: "NF Rename"}
	require.NoError(t, s.CreateProject(ctx, project))
	broker := &store.RuntimeBroker{
		ID: tid("nf-rename-broker"), Name: "Old Name", Slug: "old-name",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, broker))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: broker.ID, BrokerName: broker.Name,
		LocalPath: "/srv/linked", LinkedBy: "cli", Status: store.BrokerStatusOnline,
	}))
	broker.Name = "New Name"
	require.NoError(t, s.UpdateRuntimeBroker(ctx, broker))

	callers := map[string]context.Context{
		"admin":     devUserContext(ctx),
		"non-admin": memberContext(ctx),
	}
	for caller, cctx := range callers {
		for _, ref := range []string{"New Name", "new name"} {
			w := httptest.NewRecorder()
			sel, err := srv.resolveRuntimeBroker(cctx, w, ref, project)
			require.NoError(t, err, "caller=%s ref=%q body=%s", caller, ref, w.Body.String())
			assert.Equal(t, broker.ID, sel.BrokerID, "caller=%s ref=%q", caller, ref)

			provider, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
			require.NoError(t, err)
			assert.Equal(t, "/srv/linked", provider.LocalPath, "caller=%s ref=%q", caller, ref)
			assert.Equal(t, "cli", provider.LinkedBy, "caller=%s ref=%q", caller, ref)
		}
	}

	broker.Status = store.BrokerStatusOffline
	require.NoError(t, s.UpdateRuntimeBroker(ctx, broker))
	w := httptest.NewRecorder()
	_, err := srv.resolveRuntimeBroker(memberContext(ctx), w, "New Name", project)
	require.Error(t, err)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	provider, err := s.GetProjectProvider(ctx, project.ID, broker.ID)
	require.NoError(t, err)
	assert.Equal(t, "cli", provider.LinkedBy)
}

// ptone/scion#2910: --broker <name> must match the live runtime broker record's
// name rather than the denormalized p.BrokerName copied at link time. After a
// broker is renamed, its old name must not match the stale provider row, and
// another broker that now holds that name must be resolved (or auto-linked).
// A provider whose broker record is missing must be skipped without panicking.
func TestResolveRuntimeBroker_RenamedProvider_StaleNameDoesNotMatch(t *testing.T) {
	t.Run("old name reused by another linked provider resolves to new owner", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		project := &store.Project{ID: tid("rn-linked-proj"), Slug: "rn-linked", Name: "RN Linked"}
		require.NoError(t, s.CreateProject(ctx, project))

		brokerA := &store.RuntimeBroker{
			ID: tid("rn-linked-a"), Name: "Alpha", Slug: "broker-a",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, brokerA))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: brokerA.ID, BrokerName: brokerA.Name,
			Status: store.BrokerStatusOnline,
		}))

		// Rename A; its provider row still has stale BrokerName "Alpha".
		brokerA.Name = "Alpha Renamed"
		require.NoError(t, s.UpdateRuntimeBroker(ctx, brokerA))

		brokerB := &store.RuntimeBroker{
			ID: tid("rn-linked-b"), Name: "Alpha", Slug: "broker-b",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, brokerB))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: brokerB.ID, BrokerName: brokerB.Name,
			Status: store.BrokerStatusOnline,
		}))

		w := httptest.NewRecorder()
		got, err := srv.resolveRuntimeBroker(memberContext(ctx), w, "Alpha", project)
		require.NoError(t, err, w.Body.String())
		assert.Equal(t, brokerB.ID, got.BrokerID, "old name must resolve to broker B, not renamed broker A")

		w2 := httptest.NewRecorder()
		gotRenamed, err := srv.resolveRuntimeBroker(memberContext(ctx), w2, "Alpha Renamed", project)
		require.NoError(t, err, w2.Body.String())
		assert.Equal(t, brokerA.ID, gotRenamed.BrokerID, "new name must resolve to renamed broker A")
	})

	t.Run("old name reused by unlinked broker refuses 422", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		project := &store.Project{ID: tid("rn-autolink-proj"), Slug: "rn-autolink", Name: "RN Autolink"}
		require.NoError(t, s.CreateProject(ctx, project))

		brokerA := &store.RuntimeBroker{
			ID: tid("rn-autolink-a"), Name: "Beta", Slug: "beta-a",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, brokerA))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: brokerA.ID, BrokerName: brokerA.Name,
			Status: store.BrokerStatusOnline,
		}))

		brokerA.Name = "Beta Renamed"
		require.NoError(t, s.UpdateRuntimeBroker(ctx, brokerA))

		brokerB := &store.RuntimeBroker{
			ID: tid("rn-autolink-b"), Name: "Beta", Slug: "beta-b",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, brokerB))

		w := httptest.NewRecorder()
		got, err := srv.resolveRuntimeBroker(devUserContext(ctx), w, "Beta", project)
		require.Error(t, err)
		assert.Empty(t, got.BrokerID)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())

		_, err = s.GetProjectProvider(ctx, project.ID, brokerB.ID)
		assert.True(t, errors.Is(err, store.ErrNotFound), "broker B must not be auto-linked")
	})

	t.Run("stale name with no replacement returns 404", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		project := &store.Project{ID: tid("rn-404-proj"), Slug: "rn-404", Name: "RN 404"}
		require.NoError(t, s.CreateProject(ctx, project))

		brokerA := &store.RuntimeBroker{
			ID: tid("rn-404-a"), Name: "Gamma", Slug: "broker-gamma",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, brokerA))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: brokerA.ID, BrokerName: brokerA.Name,
			Status: store.BrokerStatusOnline,
		}))

		// Rename to a name that does not share the old name as a prefix
		// (findBrokerByPrefix would otherwise match a unique prefix).
		brokerA.Name = "Epsilon"
		require.NoError(t, s.UpdateRuntimeBroker(ctx, brokerA))

		w := httptest.NewRecorder()
		got, err := srv.resolveRuntimeBroker(devUserContext(ctx), w, "Gamma", project)
		require.Error(t, err)
		assert.Empty(t, got.BrokerID)
		assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	})

	t.Run("missing broker record for a provider is skipped without panic", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		missingID := tid("rn-missing-a")
		_, fault := installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnGetRuntimeBroker: func(ctx context.Context, id string) (*store.RuntimeBroker, error) {
					if id == missingID {
						return nil, store.ErrNotFound
					}
					return inner.GetRuntimeBroker(ctx, id)
				},
			}
		})

		project := &store.Project{ID: tid("rn-missing-proj"), Slug: "rn-missing", Name: "RN Missing"}
		require.NoError(t, s.CreateProject(ctx, project))

		brokerA := &store.RuntimeBroker{
			ID: missingID, Name: "Delta", Slug: "delta-a",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, brokerA))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: brokerA.ID, BrokerName: "StaleDelta",
			Status: store.BrokerStatusOnline,
		}))

		brokerB := &store.RuntimeBroker{
			ID: tid("rn-missing-b"), Name: "Delta", Slug: "delta-b",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, brokerB))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: brokerB.ID, BrokerName: brokerB.Name,
			Status: store.BrokerStatusOnline,
		}))

		fault.Arm()

		w := httptest.NewRecorder()
		got, err := srv.resolveRuntimeBroker(memberContext(ctx), w, "Delta", project)
		require.NoError(t, err, w.Body.String())
		assert.Equal(t, brokerB.ID, got.BrokerID, "missing broker record must be skipped so matching live broker B resolves")

		// A missing record with no other live match must not fall back to its
		// stale p.BrokerName.
		w2 := httptest.NewRecorder()
		got2, err := srv.resolveRuntimeBroker(devUserContext(ctx), w2, "StaleDelta", project)
		require.Error(t, err)
		assert.Empty(t, got2.BrokerID)
		assert.Equal(t, http.StatusNotFound, w2.Code, w2.Body.String())
	})

	t.Run("later provider live name wins over earlier provider live slug", func(t *testing.T) {
		srv, s := testServer(t)
		ctx := context.Background()

		project := &store.Project{ID: tid("rn-prec-proj"), Slug: "rn-prec", Name: "RN Precedence"}
		require.NoError(t, s.CreateProject(ctx, project))

		b1 := &store.RuntimeBroker{
			ID: tid("rn-prec-1"), Name: "Temp One", Slug: "temp-one",
			Status: store.BrokerStatusOnline,
		}
		b2 := &store.RuntimeBroker{
			ID: tid("rn-prec-2"), Name: "Temp Two", Slug: "temp-two",
			Status: store.BrokerStatusOnline,
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, b1))
		require.NoError(t, s.CreateRuntimeBroker(ctx, b2))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: b1.ID, BrokerName: b1.Name,
			Status: store.BrokerStatusOnline,
		}))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: b2.ID, BrokerName: b2.Name,
			Status: store.BrokerStatusOnline,
		}))

		// Assign the colliding Slug to whichever provider GetProjectProviders
		// returns first, and the colliding Name to the second, so ordering is
		// deterministic regardless of store sort order.
		providers, err := s.GetProjectProviders(ctx, project.ID)
		require.NoError(t, err)
		require.Len(t, providers, 2)

		earlier, err := s.GetRuntimeBroker(ctx, providers[0].BrokerID)
		require.NoError(t, err)
		later, err := s.GetRuntimeBroker(ctx, providers[1].BrokerID)
		require.NoError(t, err)

		earlier.Name = "Earlier Broker"
		earlier.Slug = "shared-ref"
		require.NoError(t, s.UpdateRuntimeBroker(ctx, earlier))

		later.Name = "shared-ref"
		later.Slug = "later-broker"
		require.NoError(t, s.UpdateRuntimeBroker(ctx, later))

		w := httptest.NewRecorder()
		got, err := srv.resolveRuntimeBroker(memberContext(ctx), w, "shared-ref", project)
		require.NoError(t, err, w.Body.String())
		assert.Equal(t, later.ID, got.BrokerID, "live Name match on later provider must win over live Slug match on earlier provider")
	})
}

// Without an explicit broker, the 422 no_runtime_broker responses (default
// unusable, several to choose from, none usable) list only the brokers the
// caller may use, and degrade to an empty list with a permission message when
// every online provider is filtered out.
func TestResolveRuntimeBroker_NoRuntimeBroker_ListsOnlyUsableBrokers(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	newProject := func(name string, brokers ...*store.RuntimeBroker) *store.Project {
		t.Helper()
		project := &store.Project{ID: tid("nrb-" + name), Slug: "nrb-" + name, Name: "NRB " + name}
		require.NoError(t, s.CreateProject(ctx, project))
		for _, b := range brokers {
			require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
				ProjectID: project.ID, BrokerID: b.ID, BrokerName: b.Name, Status: b.Status,
			}))
		}
		return project
	}
	newBroker := func(name string, autoProvide bool) *store.RuntimeBroker {
		t.Helper()
		b := &store.RuntimeBroker{ID: tid("nrb-broker-" + name), Name: "NRB " + name, Slug: "nrb-" + name,
			Status: store.BrokerStatusOnline, AutoProvide: autoProvide}
		if !autoProvide {
			// Owned by another user, and linked without its owner's
			// consent, so the caller may not use it.
			b.CreatedBy = tid("nrb-broker-owner")
		}
		require.NoError(t, s.CreateRuntimeBroker(ctx, b))
		return b
	}
	sharedA, sharedB := newBroker("shared-a", true), newBroker("shared-b", true)
	privateA, privateB := newBroker("private-a", false), newBroker("private-b", false)

	resolve422 := func(t *testing.T, project *store.Project) ErrorResponse {
		t.Helper()
		w := httptest.NewRecorder()
		sel, err := srv.resolveRuntimeBroker(memberContext(ctx), w, "", project)
		require.Error(t, err)
		assert.Empty(t, sel.BrokerID)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeNoRuntimeBroker, resp.Error.Code)
		return resp
	}
	listedIDs := func(t *testing.T, resp ErrorResponse) []string {
		t.Helper()
		raw, ok := resp.Error.Details["availableBrokers"].([]interface{})
		require.True(t, ok, "availableBrokers must be a JSON list (even when empty), got %T", resp.Error.Details["availableBrokers"])
		ids := []string{}
		for _, entry := range raw {
			ids = append(ids, entry.(map[string]interface{})["id"].(string))
		}
		return ids
	}

	t.Run("several to choose from", func(t *testing.T) {
		resp := resolve422(t, newProject("multi", sharedA, sharedB, privateA))
		assert.ElementsMatch(t, []string{sharedA.ID, sharedB.ID}, listedIDs(t, resp))
		assert.Contains(t, resp.Error.Message, "Multiple runtime brokers")
	})

	t.Run("default not usable", func(t *testing.T) {
		project := newProject("default", privateA, sharedA)
		project.DefaultRuntimeBrokerID = privateA.ID
		require.NoError(t, s.UpdateProject(ctx, project))
		resp := resolve422(t, project)
		assert.Equal(t, []string{sharedA.ID}, listedIDs(t, resp))
		assert.Contains(t, resp.Error.Message, "specify an alternative")
	})

	t.Run("all filtered out", func(t *testing.T) {
		resp := resolve422(t, newProject("none", privateA, privateB))
		assert.Empty(t, listedIDs(t, resp))
		assert.Contains(t, resp.Error.Message, "permission to use")
	})

	t.Run("single provider online, not dispatchable", func(t *testing.T) {
		resp := resolve422(t, newProject("single-private", privateA))
		assert.Empty(t, listedIDs(t, resp))
		assert.Contains(t, resp.Error.Message, "permission to use")
	})

	t.Run("single provider offline", func(t *testing.T) {
		offline := &store.RuntimeBroker{ID: tid("nrb-broker-offline-a"), Name: "NRB offline a", Slug: "nrb-offline-a",
			Status: store.BrokerStatusOffline, AutoProvide: true}
		require.NoError(t, s.CreateRuntimeBroker(ctx, offline))
		resp := resolve422(t, newProject("single-offline", offline))
		assert.Empty(t, listedIDs(t, resp))
		assert.Contains(t, resp.Error.Message, "only runtime broker is offline")
		assert.NotContains(t, resp.Error.Message, "permission")
	})

	t.Run("several providers all offline", func(t *testing.T) {
		offB := &store.RuntimeBroker{ID: tid("nrb-broker-offline-b"), Name: "NRB offline b", Slug: "nrb-offline-b", Status: store.BrokerStatusOffline}
		offC := &store.RuntimeBroker{ID: tid("nrb-broker-offline-c"), Name: "NRB offline c", Slug: "nrb-offline-c", Status: store.BrokerStatusOffline}
		require.NoError(t, s.CreateRuntimeBroker(ctx, offB))
		require.NoError(t, s.CreateRuntimeBroker(ctx, offC))
		resp := resolve422(t, newProject("all-offline", offB, offC))
		assert.Empty(t, listedIDs(t, resp))
		assert.Contains(t, resp.Error.Message, "None of this project's runtime brokers are online")
	})

	t.Run("no providers", func(t *testing.T) {
		resp := resolve422(t, newProject("empty"))
		assert.Empty(t, listedIDs(t, resp))
		assert.Contains(t, resp.Error.Message, "register a runtime broker first")
	})

	t.Run("default not usable and no alternatives", func(t *testing.T) {
		project := newProject("default-none", privateA, privateB)
		project.DefaultRuntimeBrokerID = privateA.ID
		require.NoError(t, s.UpdateProject(ctx, project))
		resp := resolve422(t, project)
		assert.Empty(t, listedIDs(t, resp))
		assert.Contains(t, resp.Error.Message, "no alternatives found")
	})
}

func memberContext(ctx context.Context) context.Context {
	return contextWithIdentity(ctx, NewAuthenticatedUser(tid("nf-member"), "member@example.com", "Member", "member", "cli"))
}

func devUserContext(ctx context.Context) context.Context {
	return contextWithIdentity(ctx, NewDevUser(DevUserConfig{
		Username:    "dev",
		DisplayName: "Development User",
		Email:       "dev@localhost",
	}))
}

func agentCreateContext(t *testing.T, srv *Server, projectID string) context.Context {
	t.Helper()
	tok, _, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
		AgentID:   tid("nf-caller-agent"),
		ProjectID: projectID,
		Scopes:    []AgentTokenScope{ScopeAgentCreate},
	}, "")
	require.NoError(t, err)
	claims, err := srv.agentTokenService.ValidateAgentToken(tok)
	require.NoError(t, err)
	return contextWithIdentity(context.Background(), &agentIdentityWrapper{AgentTokenClaims: claims})
}

// ptone/scion#8453: an unambiguous broker name or slug prefix resolves to the
// matching broker (case-insensitively), reusing an existing provider link
// without relinking for admin, member, and agent callers, and auto-linking an
// unlinked broker when authorized.
func TestResolveRuntimeBroker_UniqueNamePrefix(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("nf-pfx-project"), Slug: "nf-pfx", Name: "NF Prefix"}
	require.NoError(t, s.CreateProject(ctx, project))
	linked := &store.RuntimeBroker{
		ID: tid("nf-pfx-linked"), Name: "GPU US Central", Slug: "gpu-us-central",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, linked))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: linked.ID, BrokerName: linked.Name,
		LocalPath: "/srv/gpu-linked", LinkedBy: "cli", Status: store.BrokerStatusOnline,
	}))

	callers := map[string]context.Context{
		"admin":     devUserContext(ctx),
		"non-admin": memberContext(ctx),
		"agent":     agentCreateContext(t, srv, project.ID),
	}
	for caller, cctx := range callers {
		for _, ref := range []string{"GPU US", "gpu us", "gpu-us"} {
			w := httptest.NewRecorder()
			sel, err := srv.resolveRuntimeBroker(cctx, w, ref, project)
			require.NoError(t, err, "caller=%s ref=%q body=%s", caller, ref, w.Body.String())
			assert.Equal(t, linked.ID, sel.BrokerID, "caller=%s ref=%q", caller, ref)

			provider, err := s.GetProjectProvider(ctx, project.ID, linked.ID)
			require.NoError(t, err)
			assert.Equal(t, "/srv/gpu-linked", provider.LocalPath, "caller=%s ref=%q", caller, ref)
			assert.Equal(t, "cli", provider.LinkedBy, "caller=%s ref=%q", caller, ref)
		}
	}

	// An unlinked broker matched by a unique prefix is refused with 422 (no auto-link).
	unlinked := &store.RuntimeBroker{
		ID: tid("nf-pfx-unlinked"), Name: "TPU Europe West", Slug: "tpu-europe-west",
		Status: store.BrokerStatusOnline,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, unlinked))

	w := httptest.NewRecorder()
	sel, err := srv.resolveRuntimeBroker(devUserContext(ctx), w, "TPU Europe", project)
	require.Error(t, err)
	assert.Empty(t, sel.BrokerID)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	_, err = s.GetProjectProvider(ctx, project.ID, unlinked.ID)
	assert.True(t, errors.Is(err, store.ErrNotFound), "unique prefix on unlinked broker must not auto-link")
}

// End-to-end through the project-scoped create route used by `scion start --broker`.
func TestCreateProjectAgent_UniqueBrokerNamePrefix_Resolves(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, _, project := setupCreateAgentServer(t, disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/agents", CreateAgentRequest{
		Name:            "prefix-broker-agent",
		Task:            "do something",
		RuntimeBrokerID: "Create Test",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

// An exact canonical name or slug match always wins even when it is a prefix
// of another broker's name.
func TestResolveRuntimeBroker_ExactMatchBeatsPrefix(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("nf-exact-project"), Slug: "nf-exact", Name: "NF Exact"}
	require.NoError(t, s.CreateProject(ctx, project))
	shortBroker := &store.RuntimeBroker{
		ID: tid("nf-exact-short"), Name: "gpu", Slug: "gpu",
		Status: store.BrokerStatusOnline, AutoProvide: true,
	}
	longBroker := &store.RuntimeBroker{
		ID: tid("nf-exact-long"), Name: "gpu-large", Slug: "gpu-large",
		Status: store.BrokerStatusOnline, AutoProvide: true,
	}
	for _, b := range []*store.RuntimeBroker{shortBroker, longBroker} {
		require.NoError(t, s.CreateRuntimeBroker(ctx, b))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: b.ID, BrokerName: b.Name, Status: b.Status,
		}))
	}

	// "gpu" matches shortBroker exactly, so it is not rejected as ambiguous.
	w := httptest.NewRecorder()
	sel, err := srv.resolveRuntimeBroker(devUserContext(ctx), w, "gpu", project)
	require.NoError(t, err, w.Body.String())
	assert.Equal(t, shortBroker.ID, sel.BrokerID)

	// "gpu-" only matches longBroker by prefix.
	w = httptest.NewRecorder()
	sel, err = srv.resolveRuntimeBroker(devUserContext(ctx), w, "gpu-", project)
	require.NoError(t, err, w.Body.String())
	assert.Equal(t, longBroker.ID, sel.BrokerID)
}

// An ambiguous prefix fails with 409 runtime_broker_ambiguous and suggests
// only the canonical names of matching brokers the caller may use (excluding
// private unusable brokers and message-broker plugins).
func TestResolveRuntimeBroker_AmbiguousPrefix_Returns409(t *testing.T) {
	srv, s := testServer(t)
	ctx := context.Background()

	project := &store.Project{ID: tid("nf-amb-project"), Slug: "nf-amb", Name: "NF Ambiguous"}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID: tid("nf-member"), Email: "member@example.com", DisplayName: "Member",
		Role: store.UserRoleMember, Status: "active",
	}))
	grantProjectRole(t, s, tid("nf-member"), project.ID, "project-admin")

	alpha := &store.RuntimeBroker{
		ID: tid("nf-amb-alpha"), Name: "gpu-us-central1", Slug: "gpu-us-central1",
		Status: store.BrokerStatusOnline, AutoProvide: true,
	}
	beta := &store.RuntimeBroker{
		ID: tid("nf-amb-beta"), Name: "gpu-us-west1", Slug: "gpu-us-west1",
		Status: store.BrokerStatusOnline, AutoProvide: true,
	}
	// Owned by another user and not AutoProvide: invisible/unusable to member.
	private := &store.RuntimeBroker{
		ID: tid("nf-amb-private"), Name: "gpu-us-secret", Slug: "gpu-us-secret",
		Status: store.BrokerStatusOnline, CreatedBy: tid("nf-amb-other-owner"),
	}
	// Message-broker plugin record: never a runtime broker candidate.
	plugin := &store.RuntimeBroker{
		ID: tid("nf-amb-plugin"), Name: "gpu-us-plugin", Slug: "gpu-us-plugin",
		Status: store.BrokerStatusOnline, AutoProvide: true,
		Labels: map[string]string{pluginBrokerLabel: "slack"},
	}
	for _, b := range []*store.RuntimeBroker{alpha, beta, private, plugin} {
		require.NoError(t, s.CreateRuntimeBroker(ctx, b))
	}

	w := httptest.NewRecorder()
	sel, err := srv.resolveRuntimeBroker(memberContext(ctx), w, "gpu-us", project)
	require.Error(t, err)
	assert.Empty(t, sel.BrokerID)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())

	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, ErrCodeRuntimeBrokerAmbiguous, resp.Error.Code)
	assert.Contains(t, resp.Error.Message, `"gpu-us"`)
	assert.Contains(t, resp.Error.Message, `"gpu-us-central1"`)
	assert.Contains(t, resp.Error.Message, `"gpu-us-west1"`)
	assert.NotContains(t, resp.Error.Message, "gpu-us-secret", "must not disclose unusable private broker")
	assert.NotContains(t, resp.Error.Message, "gpu-us-plugin", "must not include plugin broker")

	// When only one usable broker shares a prefix with an unusable private
	// broker, the usable broker resolves unambiguously instead of failing, and
	// a prefix matching only the private broker returns 404.
	solo := &store.RuntimeBroker{
		ID: tid("nf-amb-solo"), Name: "priv-shared", Slug: "priv-shared",
		Status: store.BrokerStatusOnline, AutoProvide: true,
	}
	hidden := &store.RuntimeBroker{
		ID: tid("nf-amb-hidden"), Name: "priv-hidden", Slug: "priv-hidden",
		Status: store.BrokerStatusOnline, CreatedBy: tid("nf-amb-other-owner"),
	}
	for _, b := range []*store.RuntimeBroker{solo, hidden} {
		require.NoError(t, s.CreateRuntimeBroker(ctx, b))
		require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID: project.ID, BrokerID: b.ID, BrokerName: b.Name, Status: b.Status,
		}))
	}

	w = httptest.NewRecorder()
	sel, err = srv.resolveRuntimeBroker(memberContext(ctx), w, "priv-", project)
	require.NoError(t, err, w.Body.String())
	assert.Equal(t, solo.ID, sel.BrokerID)

	w = httptest.NewRecorder()
	sel, err = srv.resolveRuntimeBroker(memberContext(ctx), w, "priv-hid", project)
	require.Error(t, err)
	assert.Empty(t, sel.BrokerID)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), "priv-hidden")
}

// End-to-end through the create route: an ambiguous broker prefix returns 409
// suggesting the matching canonical names without creating an agent row.
func TestCreateProjectAgent_AmbiguousBrokerPrefix_Returns409NoAgentRow(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s, project := setupCreateAgentServer(t, disp)
	ctx := context.Background()

	sibling := &store.RuntimeBroker{
		ID: tid("create-sibling-broker"), Name: "Create Test Sibling", Slug: "create-test-sibling",
		Status: store.BrokerStatusOnline, AutoProvide: true,
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, sibling))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: project.ID, BrokerID: sibling.ID, BrokerName: sibling.Name,
		Status: store.BrokerStatusOnline,
	}))

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+project.ID+"/agents", CreateAgentRequest{
		Name:            "ambiguous-prefix-agent",
		Task:            "do something",
		RuntimeBrokerID: "Create Test",
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, ErrCodeRuntimeBrokerAmbiguous, resp.Error.Code)
	assert.Contains(t, resp.Error.Message, `"Create Test Broker"`)
	assert.Contains(t, resp.Error.Message, `"Create Test Sibling"`)

	_, err := s.GetAgentBySlug(ctx, project.ID, "ambiguous-prefix-agent")
	assert.True(t, errors.Is(err, store.ErrNotFound), "no agent row may be created, got %v", err)
}

// Regression test: migrating a single-node Hub from a legacy co-located broker
// to a flat co-located broker must retire the legacy broker row and its online
// provider link so POST /api/v1/agents without runtimeBrokerId does not fail
// with 422 "Multiple runtime brokers available".
func TestCreateAgent_AfterLegacyToFlatEmbeddedMigration_NoTwoBrokerAmbiguity(t *testing.T) {
	disp := &createAgentDispatcher{createPhase: string(state.PhaseRunning)}
	srv, s, _ := setupCreateAgentServer(t, disp)
	ctx := context.Background()

	legacy := &store.RuntimeBroker{
		ID:              tid("legacy-colocated-broker"),
		Name:            "Hosted Broker",
		Slug:            "hosted-broker",
		Status:          store.BrokerStatusOnline,
		ConnectionState: "connected",
		AutoProvide:     true,
		Labels:          map[string]string{brokerownership.LabelBrokerRole: brokerownership.BrokerRoleEmbedded},
	}
	require.NoError(t, s.CreateRuntimeBroker(ctx, legacy))

	flat, err := srv.RegisterEmbeddedFlatRuntimeBroker(ctx,
		&brokeridentity.Identity{
			RuntimeBrokerID: tid("flat-colocated-broker"),
			RuntimeTarget:   api.RuntimeTargetDescriptor{ID: "docker-local-1", Type: "docker", DisplayName: "Docker"},
		},
		config.V1RuntimeBrokerInstanceConfig{
			Key:           "local-docker",
			Name:          "Local Docker",
			RuntimeTarget: &config.V1RuntimeTargetConfig{Type: "docker"},
		},
		EmbeddedFlatRegistrationOptions{AutoProvide: true},
	)
	require.NoError(t, err)

	// Existing project with no explicit DefaultRuntimeBrokerID, linked to the
	// legacy co-located broker while its record was still online.
	project := &store.Project{
		ID:   tid("single-node-migrated-proj"),
		Name: "Single Node Migrated",
		Slug: "single-node-migrated",
	}
	require.NoError(t, s.CreateProject(ctx, project))
	require.NoError(t, s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  project.ID,
		BrokerID:   legacy.ID,
		BrokerName: legacy.Name,
		Status:     store.BrokerStatusOnline,
		LinkedBy:   "auto-provide",
	}))

	_, err = brokerownership.MigrateLegacyEmbeddedLinks(ctx, s, flat.ID)
	require.NoError(t, err)

	// Default agent creation (no runtimeBrokerId) must succeed and select the
	// flat co-located broker rather than failing with 422 "Multiple runtime brokers".
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
		Name:      "post-migration-agent",
		ProjectID: project.ID,
		Task:      "verify default broker selection",
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	created, err := s.GetAgentBySlug(ctx, project.ID, "post-migration-agent")
	require.NoError(t, err)
	assert.Equal(t, flat.ID, created.RuntimeBrokerID)
}
