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

package desktopse2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/knadh/koanf/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// disconnectRecorder records every DisconnectPrincipal the Hub issues.
type disconnectRecorder struct {
	desktops.BrokerAdapter
	mu    sync.Mutex
	calls map[string]bool // desktopID + "|" + principalID
}

func (r *disconnectRecorder) DisconnectPrincipal(ctx context.Context, brokerID, desktopID, principalID string) error {
	r.mu.Lock()
	if r.calls == nil {
		r.calls = map[string]bool{}
	}
	r.calls[desktopID+"|"+principalID] = true
	r.mu.Unlock()
	return r.BrokerAdapter.DisconnectPrincipal(ctx, brokerID, desktopID, principalID)
}

func (r *disconnectRecorder) disconnected(desktopID, principalID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[desktopID+"|"+principalID]
}

// TestComponent_RealHubServer_ProjectMemberRemovalRevokesDesktopStreams boots
// the real Hub and removes a project member through the membership service
// (admin removal and self-leave); the Hub must disconnect that member's
// principal on every desktop of the project, and only that member's.
func TestComponent_RealHubServer_ProjectMemberRemovalRevokesDesktopStreams(t *testing.T) {
	for _, mode := range []string{"remove_member", "leave_project"} {
		t.Run(mode, func(t *testing.T) {
			client := enttest.NewClient(t)
			st := entadapter.NewCompositeStore(client)
			ctx := context.Background()

			expPayload, err := json.Marshal(map[string]any{
				"overrides": map[string]bool{
					experiments.Desktops:         true,
					experiments.ProjectSelfLeave: true,
				},
			})
			require.NoError(t, err)
			_, err = st.UpsertHubSetting(ctx, "experiments", expPayload, "test", 0, "managed")
			require.NoError(t, err)

			proj := &store.Project{
				ID:     uuid.NewString(),
				Name:   "member-removal-" + mode,
				Slug:   "member-removal-" + mode,
				Labels: map[string]string{desktops.ProjectExperimentOptInLabel: "true"},
			}
			require.NoError(t, st.CreateProject(ctx, proj))

			broker := &store.RuntimeBroker{
				ID:     uuid.NewString(),
				Name:   "flat-linux-member-removal",
				Slug:   "flat-linux-member-removal-" + mode,
				Status: store.BrokerStatusOnline,
				Capabilities: &store.BrokerCapabilities{
					SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
					EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
				},
			}
			require.NoError(t, st.CreateRuntimeBroker(ctx, broker))
			require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
				ProjectID: proj.ID, BrokerID: broker.ID, BrokerName: broker.Name, Status: store.BrokerStatusOnline,
			}))

			local := desktops.NewLocalBrokerAdapter()
			local.RegisterBroker(broker.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
				BrokerID:           broker.ID,
				TargetID:           "linux:" + broker.ID,
				SupportedWorkloads: []string{store.BrokerWorkloadDesktops},
				EnabledWorkloads:   []string{store.BrokerWorkloadDesktops},
				MaxDesktops:        3,
				SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
					return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
				},
			}))
			recorder := &disconnectRecorder{BrokerAdapter: local}

			cfg := hub.DefaultServerConfig()
			cfg.DevAuthToken = "scion_dev_0123456789abcdef0123456789abcdef"
			cfg.Debug = true
			cfg.DesktopBrokerAdapter = recorder
			srv, err := hub.New(cfg, st)
			require.NoError(t, err)
			ops := hub.NewOperationalSettings(st, koanf.New("."), koanf.New("."))
			_, err = ops.Refresh(ctx)
			require.NoError(t, err)
			srv.SetOperationalSettings(ops)
			t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
			httpSrv := httptest.NewServer(srv.Handler())
			t.Cleanup(httpSrv.Close)

			doReq := func(token, method, path string, body any) *http.Response {
				t.Helper()
				var buf bytes.Buffer
				if body != nil {
					require.NoError(t, json.NewEncoder(&buf).Encode(body))
				}
				req, reqErr := http.NewRequest(method, httpSrv.URL+path, &buf)
				require.NoError(t, reqErr)
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				resp, doErr := http.DefaultClient.Do(req)
				require.NoError(t, doErr)
				return resp
			}

			mkUser := func(name string) *store.User {
				u := &store.User{
					ID:          uuid.NewString(),
					Email:       name + "-" + mode + "@example.com",
					DisplayName: name,
					Role:        store.UserRoleMember,
					Status:      store.UserStatusActive,
				}
				require.NoError(t, st.CreateUser(ctx, u))
				return u
			}
			bob, carol := mkUser("bob"), mkUser("carol")

			memberRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
			require.NoError(t, err)
			bindings := map[string]string{}
			for _, u := range []*store.User{bob, carol} {
				id := uuid.NewString()
				_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
					ID:               id,
					RoleDefinitionID: memberRD.ID,
					PrincipalType:    store.RoleBindingPrincipalUser,
					PrincipalID:      u.ID,
					ScopeType:        store.RoleScopeProject,
					ScopeID:          proj.ID,
				})
				require.NoError(t, err)
				bindings[u.ID] = id
			}

			// Two desktops in the project, both with bob and carol enrolled.
			var ids []string
			for _, name := range []string{"Desk A", "Desk B"} {
				resp := doReq(cfg.DevAuthToken, http.MethodPost, "/api/v1/projects/"+proj.ID+"/desktops", desktops.CreateDesktopRequest{RequestID: newRequestID(), Name: name})
				require.Equal(t, http.StatusCreated, resp.StatusCode)
				var created desktops.DesktopResponse
				require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
				_ = resp.Body.Close()
				ids = append(ids, created.ID)
				for _, u := range []*store.User{bob, carol} {
					require.NoError(t, st.UpsertDesktopParticipant(ctx, &store.DesktopParticipant{
						DesktopID: created.ID, PrincipalID: u.ID, PrincipalKind: store.DesktopPrincipalHuman,
						Role: store.DesktopRoleViewer, GrantSource: "owner_grant",
					}))
				}
			}

			switch mode {
			case "remove_member":
				resp := doReq(cfg.DevAuthToken, http.MethodDelete, "/api/v1/projects/"+proj.ID+"/members/"+bindings[bob.ID], nil)
				require.Equal(t, http.StatusNoContent, resp.StatusCode)
				_ = resp.Body.Close()
			case "leave_project":
				bobJWT, _, mintErr := srv.GetUserTokenService().MintAccessToken(hub.UserTokenSubject{
					UserID: bob.ID, Email: bob.Email, DisplayName: bob.DisplayName, Role: bob.Role, ClientType: hub.ClientTypeWeb,
				})
				require.NoError(t, mintErr)
				resp := doReq(bobJWT, http.MethodPost, "/api/v1/projects/"+proj.ID+"/leave", nil)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				_ = resp.Body.Close()
			}

			for _, id := range ids {
				assert.True(t, recorder.disconnected(id, bob.ID), "removed member must be disconnected on desktop %s", id)
				assert.False(t, recorder.disconnected(id, carol.ID), "other members must not be disconnected on desktop %s", id)
			}
		})
	}
}
