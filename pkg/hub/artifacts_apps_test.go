//go:build !no_sqlite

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

package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestArtifactApp_HubWiringAndSigningKey(t *testing.T) {
	srv, _ := testServer(t)

	// Dedicated app binding signing key is initialized and distinct from
	// SecretKeyArtifactViewKey.
	require.True(t, srv.artifactAppBindingKeys.configured(), "artifactAppBindingKeys must be initialized")
	require.True(t, srv.artifactViewKeys.configured(), "artifactViewKeys must be initialized")
	assert.NotEqual(t, fixedKeyBytes(srv.artifactViewKeys), fixedKeyBytes(srv.artifactAppBindingKeys),
		"app binding key must never reuse artifact view signing key")

	// Signing with app binding key cannot verify under view key.
	appHost := newArtifactAppHost(srv)
	tok, _, err := artifacts.SignAppBinding(appHost.AppBindingKeys(), artifacts.AppBindingClaims{
		ViewerID:       "user-ada",
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ArtifactID:     "00000000-0000-4000-8000-000000000001",
		VersionID:      "00000000-0000-4000-8000-000000000002",
		Seq:            1,
		ManifestDigest: "digest-1",
		MountID:        "mount-1",
		Surface:        artifacts.AppSurfaceWeb,
	})
	require.NoError(t, err)
	viewAsApp := artifacts.AppBindingKeys{
		Ring:    srv.artifactViewKeys.ring,
		Purpose: srv.artifactViewKeys.purpose,
	}
	_, verr := artifacts.VerifyAppBinding(viewAsApp, tok)
	assert.ErrorIs(t, verr, artifacts.ErrAppBindingInvalid)

	// Dispatcher is wired and accepts a custom AppReferenceTransport.
	require.NotNil(t, srv.ArtifactAppDispatcher())
	srv.SetArtifactAppTransport(artifactapps.UnconfiguredTransport{})

	// Evaluate-only message policy seam returns nil when hub.message_policies is off.
	require.NoError(t, evaluateAppInputMessagePolicies(
		context.Background(), srv, "proj-1", "user-ada", "agent-1", "analyst", "explainVariance", `{"quarter":"Q4"}`,
	))
}

type reaperTestAppTransport struct {
	placement  artifactapps.TargetPlacement
	dispatched chan artifactapps.AppReferenceDelivery
}

func (r *reaperTestAppTransport) ResolveTarget(_ context.Context, projectID, agentID string) (artifactapps.TargetPlacement, error) {
	p := r.placement
	if p.ProjectID == "" {
		p.ProjectID = projectID
	}
	if p.AgentID == "" {
		p.AgentID = agentID
	}
	return p, nil
}

func (r *reaperTestAppTransport) DispatchReference(_ context.Context, ref artifactapps.AppReferenceDelivery) (artifactapps.DeliveryOutcome, error) {
	select {
	case r.dispatched <- ref:
	default:
	}
	return artifactapps.DeliveryOutcome{Kind: artifactapps.DeliveryAccepted}, nil
}

func enableArtifactsAppsForTest(t testing.TB, srv *Server) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.ArtifactsApps {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.True(t, srv.experimentEnabled(experiments.ArtifactsApps))
}

func TestArtifactApp_ReaperStartsDispatcher(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	enableArtifactsAppsForTest(t, srv)

	dbPath := filepath.Join(t.TempDir(), "artifacts-reaper-disp.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(ctx))
	srv.SetArtifactStore(artStore)

	projectID := uuid.NewString()
	agentID := uuid.NewString()
	viewerID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "app-reaper-proj",
		Slug: "app-reaper-proj-" + projectID[:8],
	}))
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID:        agentID,
		Slug:      "analyst",
		Name:      "analyst",
		ProjectID: projectID,
		Phase:     "running",
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          viewerID,
		Email:       "viewer-" + viewerID[:8] + "@example.com",
		DisplayName: "Viewer",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}))
	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-invoker-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.invoke", "agent.read", "agent.message"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: appRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      viewerID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        viewerID,
	})
	require.NoError(t, err)

	now := time.Now().UTC()
	artID := uuid.NewString()
	verID := uuid.NewString()
	require.NoError(t, artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "Interactive App",
		CreatedAt: now,
		UpdatedAt: now,
	}, &artifacts.Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          artifacts.VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: artifacts.PrincipalKindAgent,
		CreatedByRef:  agentID,
		CreatedAt:     now,
		State:         artifacts.VersionStatePending,
	}, []artifacts.File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("a", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
	}}, nil))

	claim, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	require.NoError(t, err)
	_, _, err = artStore.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "digest-reaper",
		ContractJSON:   `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"kind":"boolean","type":"boolean"}}}]}`,
	})
	require.NoError(t, err)

	snapJSON, err := json.Marshal(artifacts.AppAuthoritySnapshot{
		PrincipalKind:  artifacts.PrincipalKindUser,
		PrincipalID:    viewerID,
		ProjectID:      projectID,
		CredentialKind: "session",
	})
	require.NoError(t, err)

	req, _, err := artStore.AdmitAppRequest(ctx, artifacts.AdmitAppRequestInput{
		ArtifactID:        artID,
		VersionID:         verID,
		Seq:               1,
		ProjectID:         projectID,
		ViewerID:          viewerID,
		TargetAgentID:     agentID,
		ManifestDigest:    "digest-reaper",
		AuthoritySnapshot: string(snapJSON),
		OperationID:       uuid.NewString(),
		IntentDigest:      uuid.NewString(),
		Action:            "ping",
		InputJSON:         `{}`,
		Now:               now,
	})
	require.NoError(t, err)

	transport := &reaperTestAppTransport{
		placement: artifactapps.TargetPlacement{
			ProjectID:  projectID,
			AgentID:    agentID,
			BrokerID:   "broker-1",
			RunID:      "run-1",
			Running:    true,
			Compatible: true,
		},
		dispatched: make(chan artifactapps.AppReferenceDelivery, 1),
	}
	srv.SetArtifactAppTransport(transport)

	reaperCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	srv.startArtifactReaper(reaperCtx)
	srv.ArtifactAppDispatcher().Nudge(req.ID)

	select {
	case ref := <-transport.dispatched:
		assert.Equal(t, req.ID, ref.RequestID)
		assert.Equal(t, artID, ref.ArtifactID)
		assert.Equal(t, agentID, ref.AgentID)
	case <-time.After(5 * time.Second):
		t.Fatal("expected startArtifactReaper to start artifact-app dispatcher loop and dispatch queued request")
	}

	cancel()
}

func enableMessagePoliciesForAppTest(t testing.TB, srv *Server) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.MessagePolicies {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.True(t, srv.experimentEnabled(experiments.MessagePolicies))
}

func TestEvaluateAppInputMessagePolicies(t *testing.T) {
	baseChain := func() *store.MessagePolicyChain {
		return &store.MessagePolicyChain{
			Version: store.MessagePolicyChainVersion,
			Steps: []store.MessagePolicyStep{
				{
					ID:      "v1",
					Role:    store.MessagePolicyStepRoleViolation,
					Dialect: store.MessagePolicyStepDialectCEL,
					Expr:    "false",
				},
			},
		}
	}

	unmentionedSlugChain := func() *store.MessagePolicyChain {
		return &store.MessagePolicyChain{
			Version: store.MessagePolicyChainVersion,
			Steps: []store.MessagePolicyStep{
				{
					ID:        "j1",
					Role:      store.MessagePolicyStepRoleJudgment,
					Dialect:   store.MessagePolicyStepDialectSystemOne,
					SystemOne: json.RawMessage(`{"dialect":"system_one","inputs":["message.body","conversation.unmentioned_agent_slugs"],"spec":{"version":1,"questions":[{"id":"q1","type":"binary","instructions":"Check?"}]}}`),
				},
				{
					ID:      "v1",
					Role:    store.MessagePolicyStepRoleViolation,
					Dialect: store.MessagePolicyStepDialectCEL,
					Expr:    "false",
				},
			},
		}
	}

	cases := []struct {
		name              string
		startupFailed     bool
		storeListErr      error
		overrideList      func(projectID string) []store.MessagePolicy
		seedEnforcePolicy func(projectID string) *store.MessagePolicy
		evalClass         string
		wantErr           error
		wantEvalCalls     int64
	}{
		{
			name: "enforce_pass_with_shadow_present",
			seedEnforcePolicy: func(projectID string) *store.MessagePolicy {
				return &store.MessagePolicy{
					ProjectID:   projectID,
					Name:        "app-enforce-pass",
					Enabled:     true,
					Mode:        store.MessagePolicyModeEnforce,
					Scope:       store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
					Chain:       baseChain(),
					OnUncertain: store.MessagePolicyOutcomeAdmit,
					OnFailed:    store.MessagePolicyOutcomeAdmit,
				}
			},
			evalClass:     messagepolicy.ClassPass,
			wantErr:       nil,
			wantEvalCalls: 1,
		},
		{
			name: "enforce_reject",
			seedEnforcePolicy: func(projectID string) *store.MessagePolicy {
				return &store.MessagePolicy{
					ProjectID:   projectID,
					Name:        "app-enforce-reject",
					Enabled:     true,
					Mode:        store.MessagePolicyModeEnforce,
					Scope:       store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
					Chain:       baseChain(),
					OnUncertain: store.MessagePolicyOutcomeAdmit,
					OnFailed:    store.MessagePolicyOutcomeAdmit,
				}
			},
			evalClass:     messagepolicy.ClassViolation,
			wantErr:       artifacts.ErrAppPolicyDenied,
			wantEvalCalls: 1,
		},
		{
			name:          "fail_closed_store_list_error",
			storeListErr:  errors.New("injected list policies error"),
			evalClass:     messagepolicy.ClassPass,
			wantErr:       artifacts.ErrAppPolicyDenied,
			wantEvalCalls: 0,
		},
		{
			name:          "fail_closed_startup_failed",
			startupFailed: true,
			evalClass:     messagepolicy.ClassPass,
			wantErr:       artifacts.ErrAppPolicyDenied,
			wantEvalCalls: 0,
		},
		{
			name: "fail_closed_missing_chain",
			overrideList: func(projectID string) []store.MessagePolicy {
				return []store.MessagePolicy{
					{
						ID:        uuid.NewString(),
						ProjectID: projectID,
						Name:      "app-missing-chain",
						Enabled:   true,
						Mode:      store.MessagePolicyModeEnforce,
						Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
						Chain:     nil,
						OnFailed:  store.MessagePolicyOutcomeAdmit,
					},
				}
			},
			evalClass:     messagepolicy.ClassPass,
			wantErr:       artifacts.ErrAppPolicyDenied,
			wantEvalCalls: 0,
		},
		{
			name: "fail_closed_empty_chain",
			overrideList: func(projectID string) []store.MessagePolicy {
				return []store.MessagePolicy{
					{
						ID:        uuid.NewString(),
						ProjectID: projectID,
						Name:      "app-empty-chain",
						Enabled:   true,
						Mode:      store.MessagePolicyModeEnforce,
						Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
						Chain:     &store.MessagePolicyChain{Version: store.MessagePolicyChainVersion, Steps: nil},
						OnFailed:  store.MessagePolicyOutcomeAdmit,
					},
				}
			},
			evalClass:     messagepolicy.ClassPass,
			wantErr:       artifacts.ErrAppPolicyDenied,
			wantEvalCalls: 0,
		},
		{
			name: "fail_closed_unmentioned_slug",
			seedEnforcePolicy: func(projectID string) *store.MessagePolicy {
				return &store.MessagePolicy{
					ProjectID:   projectID,
					Name:        "app-unmentioned-slug",
					Enabled:     true,
					Mode:        store.MessagePolicyModeEnforce,
					Scope:       store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
					Chain:       unmentionedSlugChain(),
					OnUncertain: store.MessagePolicyOutcomeAdmit,
					OnFailed:    store.MessagePolicyOutcomeAdmit,
				}
			},
			evalClass:     messagepolicy.ClassPass,
			wantErr:       artifacts.ErrAppPolicyDenied,
			wantEvalCalls: 0,
		},
		{
			name: "fail_closed_uncertain_class",
			seedEnforcePolicy: func(projectID string) *store.MessagePolicy {
				return &store.MessagePolicy{
					ProjectID:   projectID,
					Name:        "app-uncertain",
					Enabled:     true,
					Mode:        store.MessagePolicyModeEnforce,
					Scope:       store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
					Chain:       baseChain(),
					OnUncertain: store.MessagePolicyOutcomeAdmit,
					OnFailed:    store.MessagePolicyOutcomeAdmit,
				}
			},
			evalClass:     messagepolicy.ClassUncertain,
			wantErr:       artifacts.ErrAppPolicyDenied,
			wantEvalCalls: 1,
		},
		{
			name: "fail_closed_failed_class",
			seedEnforcePolicy: func(projectID string) *store.MessagePolicy {
				return &store.MessagePolicy{
					ProjectID:   projectID,
					Name:        "app-failed",
					Enabled:     true,
					Mode:        store.MessagePolicyModeEnforce,
					Scope:       store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
					Chain:       baseChain(),
					OnUncertain: store.MessagePolicyOutcomeAdmit,
					OnFailed:    store.MessagePolicyOutcomeAdmit,
				}
			},
			evalClass:     messagepolicy.ClassFailed,
			wantErr:       artifacts.ErrAppPolicyDenied,
			wantEvalCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			projectID := uuid.NewString()
			agentID := uuid.NewString()
			viewerID := "user-ada"

			srv, s, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
				}
			})
			enableMessagePoliciesForAppTest(t, srv)

			require.NoError(t, s.CreateProject(ctx, &store.Project{
				ID:   projectID,
				Name: "app-policy-project",
				Slug: "app-policy-project",
			}))
			require.NoError(t, s.CreateAgent(ctx, &store.Agent{
				ID:        agentID,
				Slug:      "analyst",
				Name:      "analyst",
				ProjectID: projectID,
				Phase:     "running",
			}))

			// Always seed a matching Shadow-mode policy to assert it is never
			// evaluated or enqueued onto the shadow worker queue.
			require.NoError(t, s.CreateMessagePolicy(ctx, &store.MessagePolicy{
				ProjectID:   projectID,
				Name:        "app-shadow-observer",
				Enabled:     true,
				Mode:        store.MessagePolicyModeShadow,
				Scope:       store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentDM}},
				Chain:       baseChain(),
				OnUncertain: store.MessagePolicyOutcomeAdmit,
				OnFailed:    store.MessagePolicyOutcomeAdmit,
			}))

			if tc.seedEnforcePolicy != nil {
				require.NoError(t, s.CreateMessagePolicy(ctx, tc.seedEnforcePolicy(projectID)))
			}
			if tc.startupFailed {
				srv.messagePolicyGate.startupFailed.Store(true)
			}
			if tc.storeListErr != nil {
				hook.OnListMessagePolicies = func(context.Context, store.MessagePolicyFilter, store.ListOptions) (*store.ListResult[store.MessagePolicy], error) {
					return nil, tc.storeListErr
				}
				fault.Arm()
			} else if tc.overrideList != nil {
				items := tc.overrideList(projectID)
				hook.OnListMessagePolicies = func(context.Context, store.MessagePolicyFilter, store.ListOptions) (*store.ListResult[store.MessagePolicy], error) {
					return &store.ListResult[store.MessagePolicy]{Items: items}, nil
				}
				fault.Arm()
			}

			var evalCalls atomic.Int64
			srv.messagePolicyGate.evalOverride = func(_ context.Context, _ *store.MessagePolicy, _ messagepolicy.Activation, _ *ruleengine.BudgetTracker) (messagepolicy.Classification, bool) {
				evalCalls.Add(1)
				return messagepolicy.Classification{Class: tc.evalClass}, true
			}
			t.Cleanup(func() { srv.messagePolicyGate.evalOverride = nil })

			err := evaluateAppInputMessagePolicies(
				ctx, srv, projectID, viewerID, agentID, "analyst", "explainVariance", `{"quarter":"Q4"}`,
			)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantEvalCalls, evalCalls.Load())

			// Zero leakage: no chat policy-decision audit rows and no shadow jobs.
			decs, lerr := s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
				ProjectID: projectID,
			}, store.ListOptions{Limit: 50})
			require.NoError(t, lerr)
			assert.Empty(t, decs.Items, "app policy evaluation must write zero MessagePolicyDecision audit rows")

			srv.messagePolicyGate.mu.Lock()
			shadowStarted := srv.messagePolicyGate.started
			shadowQueued := len(srv.messagePolicyGate.shadowCh)
			srv.messagePolicyGate.mu.Unlock()
			assert.False(t, shadowStarted, "app policy evaluation must never start or enqueue shadow workers")
			assert.Zero(t, shadowQueued, "app policy evaluation must enqueue zero shadow jobs")
		})
	}
}

func TestRevalidateDeferredAppViewer_HardenedUATAndCredentialKinds(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	enableArtifactsAppsForTest(t, srv)

	projectA := uuid.NewString()
	projectB := uuid.NewString()
	agentA := uuid.NewString()
	adminID := uuid.NewString()

	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projectA,
		Name: "app-sec2-a",
		Slug: "app-sec2-a-" + projectA[:8],
	}))
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projectB,
		Name: "app-sec2-b",
		Slug: "app-sec2-b-" + projectB[:8],
	}))
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID:          agentA,
		Slug:        "analyst-a",
		Name:        "analyst-a",
		ProjectID:   projectA,
		Phase:       "running",
		MessageMode: store.MessageModeNone, // blocks UAT even for platform admin; unscoped session pierces
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          adminID,
		Email:       "admin-" + adminID[:8] + "@example.com",
		DisplayName: "Platform Admin",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
	}))
	role, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-invoker-" + projectA[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.invoke", "agent.read", "agent.message"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      adminID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectA,
		CreatedBy:        adminID,
	})
	require.NoError(t, err)

	future := time.Now().UTC().Add(time.Hour)
	past := time.Now().UTC().Add(-time.Minute)
	validScopes := []string{"artifact:read", "artifact_app:invoke", "agent:message"}
	validCeilingPerms := []string{"artifact.read", "artifact.app.invoke", "agent.message"}

	// Create valid UAT for projectA, revoked UAT, expired UAT, and wrong-project UAT.
	validTokID := uuid.NewString()
	require.NoError(t, st.CreateUserAccessToken(ctx, &store.UserAccessToken{
		ID:                   validTokID,
		UserID:               adminID,
		Name:                 "valid-uat",
		Prefix:               "scion_uat_valid",
		KeyHash:              "hash-valid-" + validTokID,
		BoundaryKind:         string(BoundaryKindProject),
		ProjectID:            projectA,
		Scopes:               validScopes,
		CeilingVersion:       permissions.CeilingVersionV1,
		CeilingPermissionIDs: validCeilingPerms,
		ExpiresAt:            &future,
	}))

	revokedTokID := uuid.NewString()
	require.NoError(t, st.CreateUserAccessToken(ctx, &store.UserAccessToken{
		ID:                   revokedTokID,
		UserID:               adminID,
		Name:                 "revoked-uat",
		Prefix:               "scion_uat_rev",
		KeyHash:              "hash-rev-" + revokedTokID,
		BoundaryKind:         string(BoundaryKindProject),
		ProjectID:            projectA,
		Scopes:               validScopes,
		CeilingVersion:       permissions.CeilingVersionV1,
		CeilingPermissionIDs: validCeilingPerms,
		Revoked:              true,
		ExpiresAt:            &future,
	}))

	expiredTokID := uuid.NewString()
	require.NoError(t, st.CreateUserAccessToken(ctx, &store.UserAccessToken{
		ID:                   expiredTokID,
		UserID:               adminID,
		Name:                 "expired-uat",
		Prefix:               "scion_uat_exp",
		KeyHash:              "hash-exp-" + expiredTokID,
		BoundaryKind:         string(BoundaryKindProject),
		ProjectID:            projectA,
		Scopes:               validScopes,
		CeilingVersion:       permissions.CeilingVersionV1,
		CeilingPermissionIDs: validCeilingPerms,
		ExpiresAt:            &past,
	}))

	wrongProjTokID := uuid.NewString()
	require.NoError(t, st.CreateUserAccessToken(ctx, &store.UserAccessToken{
		ID:                   wrongProjTokID,
		UserID:               adminID,
		Name:                 "wrong-proj-uat",
		Prefix:               "scion_uat_wp",
		KeyHash:              "hash-wp-" + wrongProjTokID,
		BoundaryKind:         string(BoundaryKindProject),
		ProjectID:            projectB,
		Scopes:               validScopes,
		CeilingVersion:       permissions.CeilingVersionV1,
		CeilingPermissionIDs: validCeilingPerms,
		ExpiresAt:            &future,
	}))

	// 1. Platform admin with unscoped session pierces MessageModeNone -> allowed.
	ok, err := revalidateDeferredAppViewer(ctx, srv, projectA, agentA, artifacts.AppAuthoritySnapshot{
		PrincipalKind:  artifacts.PrincipalKindUser,
		PrincipalID:    adminID,
		CredentialKind: "session",
		ProjectID:      projectA,
	})
	require.NoError(t, err)
	assert.True(t, ok, "unscoped platform admin session should pierce MessageModeNone")

	// 2. Platform admin with scoped UAT must NOT widen to unscoped AuthenticatedUser
	// and must NOT pierce MessageModeNone -> denied!
	ok, err = revalidateDeferredAppViewer(ctx, srv, projectA, agentA, artifacts.AppAuthoritySnapshot{
		PrincipalKind:    artifacts.PrincipalKindUser,
		PrincipalID:      adminID,
		CredentialKind:   string(CredentialKindUAT),
		RevocableGrantID: validTokID,
		ProjectID:        projectA,
		ScopeCeiling:     validScopes,
	})
	require.NoError(t, err)
	assert.False(t, ok, "scoped UAT for platform admin must not pierce MessageModeNone")

	// Relax MessageMode to Project so we can verify UAT allow/deny conditions.
	ag, err := st.GetAgent(ctx, agentA)
	require.NoError(t, err)
	ag.MessageMode = store.MessageModeProject
	require.NoError(t, st.UpdateAgent(ctx, ag))

	// 3. Valid UAT with permissive MessageMode -> allowed.
	ok, err = revalidateDeferredAppViewer(ctx, srv, projectA, agentA, artifacts.AppAuthoritySnapshot{
		PrincipalKind:    artifacts.PrincipalKindUser,
		PrincipalID:      adminID,
		CredentialKind:   string(CredentialKindUAT),
		RevocableGrantID: validTokID,
		ProjectID:        projectA,
		ScopeCeiling:     validScopes,
	})
	require.NoError(t, err)
	assert.True(t, ok, "valid UAT with matching project and scopes should be allowed")

	// 4. Fail-closed cases: revoked UAT, expired UAT, wrong-project UAT,
	// empty RevocableGrantID on UAT, missing scope ceiling, unknown/oauth CredentialKind.
	denyCases := []struct {
		name string
		snap artifacts.AppAuthoritySnapshot
	}{
		{
			name: "revoked_uat",
			snap: artifacts.AppAuthoritySnapshot{
				PrincipalKind:    artifacts.PrincipalKindUser,
				PrincipalID:      adminID,
				CredentialKind:   string(CredentialKindUAT),
				RevocableGrantID: revokedTokID,
				ProjectID:        projectA,
				ScopeCeiling:     validScopes,
			},
		},
		{
			name: "expired_uat",
			snap: artifacts.AppAuthoritySnapshot{
				PrincipalKind:    artifacts.PrincipalKindUser,
				PrincipalID:      adminID,
				CredentialKind:   string(CredentialKindUAT),
				RevocableGrantID: expiredTokID,
				ProjectID:        projectA,
				ScopeCeiling:     validScopes,
			},
		},
		{
			name: "wrong_project_uat",
			snap: artifacts.AppAuthoritySnapshot{
				PrincipalKind:    artifacts.PrincipalKindUser,
				PrincipalID:      adminID,
				CredentialKind:   string(CredentialKindUAT),
				RevocableGrantID: wrongProjTokID,
				ProjectID:        projectA,
				ScopeCeiling:     validScopes,
			},
		},
		{
			name: "uat_missing_grant_id",
			snap: artifacts.AppAuthoritySnapshot{
				PrincipalKind:  artifacts.PrincipalKindUser,
				PrincipalID:    adminID,
				CredentialKind: string(CredentialKindUAT),
				ProjectID:      projectA,
				ScopeCeiling:   validScopes,
			},
		},
		{
			name: "uat_missing_invoke_scope",
			snap: artifacts.AppAuthoritySnapshot{
				PrincipalKind:    artifacts.PrincipalKindUser,
				PrincipalID:      adminID,
				CredentialKind:   string(CredentialKindUAT),
				RevocableGrantID: validTokID,
				ProjectID:        projectA,
				ScopeCeiling:     []string{"artifact:read", "agent:message"},
			},
		},
		{
			name: "unknown_credential_kind_oauth",
			snap: artifacts.AppAuthoritySnapshot{
				PrincipalKind:  artifacts.PrincipalKindUser,
				PrincipalID:    adminID,
				CredentialKind: "oauth",
				ProjectID:      projectA,
			},
		},
		{
			name: "empty_credential_kind",
			snap: artifacts.AppAuthoritySnapshot{
				PrincipalKind:  artifacts.PrincipalKindUser,
				PrincipalID:    adminID,
				CredentialKind: "",
				ProjectID:      projectA,
			},
		},
	}
	for _, tc := range denyCases {
		t.Run(tc.name, func(t *testing.T) {
			allowed, rerr := revalidateDeferredAppViewer(ctx, srv, projectA, agentA, tc.snap)
			require.NoError(t, rerr)
			assert.False(t, allowed, "case %s must fail closed", tc.name)
		})
	}
}

func TestArtifactApp_IdleSuspendedAutoWakeAndUserSuspended503(t *testing.T) {
	ctx := context.Background()
	srv, st := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ArtifactsApps: true,
		experiments.IdleSuspend:   true,
	})
	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	t.Cleanup(func() { srv.autoWakeWork.wg.Wait() })

	projectID := uuid.NewString()
	brokerID := uuid.NewString()
	viewerID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "app-wake-proj",
		Slug: "app-wake-proj-" + projectID[:8],
	}))
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Name:   "App Wake Broker",
		Slug:   "app-wake-broker-" + brokerID[:8],
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			ArtifactAppReferenceV1: true,
		},
	}))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   brokerID,
		BrokerName: "App Wake Broker",
		Status:     store.BrokerStatusOnline,
	}))
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          viewerID,
		Email:       "app-viewer-" + viewerID[:8] + "@example.com",
		DisplayName: "App Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))
	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-wake-viewer-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.invoke", "agent.read", "agent.message"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: appRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      viewerID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        viewerID,
	})
	require.NoError(t, err)

	viewerIdent := NewAuthenticatedUser(viewerID, "app-viewer@example.com", "App Viewer", store.UserRoleMember, "session")
	viewerCtx := contextWithIdentity(ctx, viewerIdent)
	appHost := newArtifactAppHost(srv)

	makeOwner := func(slug, phase string, reason state.SuspendReason) *store.Agent {
		ag := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            slug,
			Name:            slug,
			ProjectID:       projectID,
			RuntimeBrokerID: brokerID,
			Phase:           phase,
			SuspendReason:   string(reason),
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
		return ag
	}

	startedCount := func(agentID string) int {
		n := 0
		for _, c := range disp.getStartCalls() {
			if c.AgentID == agentID {
				n++
			}
		}
		return n
	}

	readyOnStart := func(agentID string) {
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		t.Cleanup(func() { close(done); wg.Wait() })
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				case <-time.After(15 * time.Millisecond):
				}
				a, err := st.GetAgent(context.Background(), agentID)
				if err == nil && a.Phase == string(state.PhaseStarting) {
					_ = st.UpdateAgentStatus(context.Background(), agentID, store.AgentStatusUpdate{
						Phase:    string(state.PhaseRunning),
						Activity: "idle",
					})
				}
			}
		}()
	}

	// 1. Running owner -> available.
	runningOwner := makeOwner("running-owner", string(state.PhaseRunning), "")
	loadRes, err := appHost.CheckViewerCanInvoke(viewerCtx, projectID, runningOwner.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilityAvailable, loadRes.OwnerAvailability)

	// 2. User-suspended owner -> suspended on load, 503 on invoke, never wakes.
	userSusp := makeOwner("user-susp-owner", string(state.PhaseSuspended), state.SuspendReasonUser)
	loadRes, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, userSusp.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilitySuspended, loadRes.OwnerAvailability)
	_, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, userSusp.ID, true)
	assert.ErrorIs(t, err, artifacts.ErrAppAgentTemporarilyUnavailable)
	appHost.NotifyAppRequestAdmitted(userSusp.ID)
	srv.autoWakeWork.wg.Wait()
	assert.Equal(t, 0, startedCount(userSusp.ID), "user-suspended owner must never auto-wake")

	// 3. Stopped owner -> unavailable on load, 503 on invoke, never wakes.
	stoppedOwner := makeOwner("stopped-owner", string(state.PhaseStopped), "")
	loadRes, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, stoppedOwner.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilityUnavailable, loadRes.OwnerAvailability)
	_, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, stoppedOwner.ID, true)
	assert.ErrorIs(t, err, artifacts.ErrAppAgentTemporarilyUnavailable)
	appHost.NotifyAppRequestAdmitted(stoppedOwner.ID)
	srv.autoWakeWork.wg.Wait()
	assert.Equal(t, 0, startedCount(stoppedOwner.ID), "stopped owner must never auto-wake")

	// 4. Idle-suspended owner under lifecycle.idle_suspend -> auto_wake on load,
	// admitted on invoke without lifecycle permission, woken on NotifyAppRequestAdmitted.
	idleSusp := makeOwner("idle-susp-owner", string(state.PhaseSuspended), state.SuspendReasonIdle)
	readyOnStart(idleSusp.ID)
	loadRes, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, idleSusp.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilityAutoWake, loadRes.OwnerAvailability)
	_, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, idleSusp.ID, true)
	require.NoError(t, err, "idle-suspended owner should be admitted for auto-wake")
	appHost.NotifyAppRequestAdmitted(idleSusp.ID)
	require.Eventually(t, func() bool {
		return startedCount(idleSusp.ID) == 1
	}, 5*time.Second, 20*time.Millisecond, "idle-suspended owner should be auto-woken")

	// 5. Stalled-suspended owner under lifecycle.idle_suspend -> auto_wake + wakes.
	stalledSusp := makeOwner("stalled-susp-owner", string(state.PhaseSuspended), state.SuspendReasonStalled)
	readyOnStart(stalledSusp.ID)
	loadRes, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, stalledSusp.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilityAutoWake, loadRes.OwnerAvailability)
	_, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, stalledSusp.ID, true)
	require.NoError(t, err, "stalled-suspended owner should be admitted for auto-wake")
	appHost.NotifyAppRequestAdmitted(stalledSusp.ID)
	require.Eventually(t, func() bool {
		return startedCount(stalledSusp.ID) == 1
	}, 5*time.Second, 20*time.Millisecond, "stalled-suspended owner should be auto-woken")

	// 6. Idle-suspended owner when lifecycle.idle_suspend is OFF -> suspended + 503, no wake.
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ArtifactsApps: true,
		experiments.IdleSuspend:   false,
	})
	idleSuspOff := makeOwner("idle-susp-off-owner", string(state.PhaseSuspended), state.SuspendReasonIdle)
	loadRes, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, idleSuspOff.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilitySuspended, loadRes.OwnerAvailability)
	_, err = appHost.CheckViewerCanInvoke(viewerCtx, projectID, idleSuspOff.ID, true)
	assert.ErrorIs(t, err, artifacts.ErrAppAgentTemporarilyUnavailable)
	appHost.NotifyAppRequestAdmitted(idleSuspOff.ID)
	srv.autoWakeWork.wg.Wait()
	assert.Equal(t, 0, startedCount(idleSuspOff.ID), "idle-suspended owner must not wake when lifecycle.idle_suspend is off")
}

type recordingAppExecTransport struct {
	mu        sync.Mutex
	placement artifactapps.TargetPlacement
	starts    []artifactapps.AppExecDispatch
}

func (t *recordingAppExecTransport) ResolveExecTarget(_ context.Context, projectID, agentID string) (artifactapps.TargetPlacement, error) {
	p := t.placement
	if p.ProjectID == "" {
		p.ProjectID = projectID
	}
	if p.AgentID == "" {
		p.AgentID = agentID
	}
	return p, nil
}

func (t *recordingAppExecTransport) StartExec(_ context.Context, req artifactapps.AppExecDispatch) (artifactapps.AppExecOutcome, error) {
	t.mu.Lock()
	t.starts = append(t.starts, req)
	t.mu.Unlock()
	return artifactapps.AppExecOutcome{Kind: artifactapps.AppExecStarted}, nil
}

func (t *recordingAppExecTransport) PollExecStatus(_ context.Context, _, _, _ string) (artifactapps.AppExecStatusResult, error) {
	return artifactapps.AppExecStatusResult{Running: true}, nil
}

func (t *recordingAppExecTransport) startCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.starts)
}

func TestArtifactApp_ViewerEligibilityParityAndWithdrawal(t *testing.T) {
	ctx := context.Background()
	unknownKindID := uuid.NewString()
	srv, st, hook, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnGetUser: func(ctx context.Context, id string) (*store.User, error) {
				u, err := inner.GetUser(ctx, id)
				if err != nil || id != unknownKindID {
					return u, err
				}
				clone := *u
				clone.Kind = "synthetic_unknown"
				return &clone, nil
			},
		}
	})
	fault.Arm()
	_ = hook
	enableArtifactsAppsForTest(t, srv)

	dbPath := filepath.Join(t.TempDir(), "artifacts-eligibility-parity.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(ctx))
	srv.SetArtifactStore(artStore)

	blobs, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "hub", LocalPath: t.TempDir()})
	require.NoError(t, err)
	srv.SetStorage(blobs)
	srv.SetHubID("hub-dev-test")

	handler := srv.artifactsHandler()
	require.NotNil(t, srv.ArtifactAppDispatcher())

	projectID := uuid.NewString()
	agentID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "app-elig-proj",
		Slug: "app-elig-proj-" + projectID[:8],
	}))
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID:          agentID,
		Slug:        "demo-owner",
		Name:        "demo-owner",
		ProjectID:   projectID,
		Phase:       "running",
		RunID:       "run-elig-1",
		MessageMode: store.MessageModeProject,
	}))

	placement := artifactapps.TargetPlacement{
		ProjectID:  projectID,
		AgentID:    agentID,
		BrokerID:   "broker-elig-1",
		RunID:      "run-elig-1",
		Running:    true,
		Compatible: true,
	}
	refTransport := &reaperTestAppTransport{
		placement:  placement,
		dispatched: make(chan artifactapps.AppReferenceDelivery, 4),
	}
	execTransport := &recordingAppExecTransport{placement: placement}
	srv.SetArtifactAppTransport(refTransport)
	srv.ArtifactAppDispatcher().SetExecTransport(execTransport)

	appRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-elig-viewer-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.invoke", "agent.read", "agent.message"},
	})
	require.NoError(t, err)

	grantViewer := func(userID string) *store.RoleBinding {
		rb, berr := st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: appRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      userID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        userID,
		})
		require.NoError(t, berr)
		return rb
	}

	humanID := uuid.NewString()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          humanID,
		Email:       "human-" + humanID[:8] + "@example.com",
		DisplayName: "Human Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}))
	humanBinding := grantViewer(humanID)

	fixtureExp := time.Now().UTC().Add(time.Hour)
	fixtureID := uuid.NewString()
	require.NoError(t, st.CreateTestFixtureUser(ctx, &store.User{
		ID:          fixtureID,
		Email:       "fixture-" + fixtureID[:8] + "@" + store.TestFixtureEmailDomain,
		DisplayName: "Fixture Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindTestFixture,
		ExpiresAt:   &fixtureExp,
		IssuedBy:    &humanID,
	}))
	grantViewer(fixtureID)

	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          unknownKindID,
		Email:       "unknown-" + unknownKindID[:8] + "@example.com",
		DisplayName: "Unknown Kind Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}))
	grantViewer(unknownKindID)

	inactiveHumanID := uuid.NewString()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          inactiveHumanID,
		Email:       "inactive-" + inactiveHumanID[:8] + "@example.com",
		DisplayName: "Inactive Human",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusSuspended,
		Kind:        store.UserKindHuman,
	}))
	grantViewer(inactiveHumanID)

	// Publish v1 interactive app with a zero-input action and a registered exec handler.
	now := time.Now().UTC()
	artID := uuid.NewString()
	verID := uuid.NewString()
	require.NoError(t, artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "Eligibility Demo App",
		CreatedAt: now,
		UpdatedAt: now,
	}, &artifacts.Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          artifacts.VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: artifacts.PrincipalKindAgent,
		CreatedByRef:  agentID,
		CreatedAt:     now,
		State:         artifacts.VersionStatePending,
	}, []artifacts.File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("b", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
	}}, nil))
	claim, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	require.NoError(t, err)
	_, _, err = artStore.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "digest-elig",
		ContractJSON:   `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"kind":"boolean","type":"boolean"}}}]}`,
	})
	require.NoError(t, err)
	argv := []string{"/bin/true"}
	_, err = artStore.UpsertAppHandler(ctx, artifacts.UpsertAppHandlerInput{
		ArtifactID:   artID,
		Action:       "ping",
		OwnerAgentID: agentID,
		ProjectID:    projectID,
		Argv:         argv,
		ArgvDigest:   agentcontrol.ExecArgvDigest(argv),
		Workdir:      artifacts.DefaultAppHandlerWorkdir,
		TimeoutS:     artifacts.DefaultAppHandlerTimeoutS,
		Now:          now,
	})
	require.NoError(t, err)

	doJSON := func(ident Identity, method, path string, body any) *httptest.ResponseRecorder {
		raw, merr := json.Marshal(body)
		require.NoError(t, merr)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req = req.WithContext(contextWithIdentity(req.Context(), ident))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	parseErrCode := func(rec *httptest.ResponseRecorder) string {
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "body=%s", rec.Body.String())
		return env.Error.Code
	}

	appHost := newArtifactAppHost(srv)

	// 1. Ineligible identities (test_fixture, unknown kind, inactive human, OAuth credential):
	//    refused at load AND admission with 403 viewer_ineligible (never 202, never authority_revoked).
	future := time.Now().UTC().Add(time.Hour)
	validScopes := []string{"artifact:read", "artifact_app:invoke", "agent:message"}
	validCeiling := permissions.FrozenPermissionCeiling{
		Version:       permissions.CeilingVersionV1,
		PermissionIDs: []string{"artifact.read", "artifact.app.invoke", "agent.message"},
	}
	oauthIdent := principal.NewOAuthScopedUserIdentity(
		NewAuthenticatedUser(humanID, "human@example.com", "Human Viewer", store.UserRoleMember, "oauth"),
		TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
		validScopes,
		uuid.NewString(),
		validCeiling,
		"https://hub.example.test/mcp",
		nil,
	)

	ineligibleCases := []struct {
		name  string
		ident Identity
	}{
		{
			name:  "test_fixture",
			ident: NewAuthenticatedUser(fixtureID, "fixture@example.com", "Fixture Viewer", store.UserRoleMember, "session"),
		},
		{
			name:  "unknown_kind",
			ident: NewAuthenticatedUser(unknownKindID, "unknown@example.com", "Unknown Kind Viewer", store.UserRoleMember, "session"),
		},
		{
			name:  "oauth_credential",
			ident: oauthIdent,
		},
	}

	// Inactive human cannot read the artifact (404 non-disclosure on HTTP),
	// and CheckViewerCanInvoke directly reports ErrAppViewerIneligible.
	t.Run("ineligible_inactive_human", func(t *testing.T) {
		inactiveIdent := NewAuthenticatedUser(inactiveHumanID, "inactive@example.com", "Inactive Human", store.UserRoleMember, "session")
		_, cerr := appHost.CheckViewerCanInvoke(contextWithIdentity(ctx, inactiveIdent), projectID, agentID, false)
		assert.ErrorIs(t, cerr, artifacts.ErrAppViewerIneligible)
		loadRec := doJSON(inactiveIdent, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/load", map[string]any{
			"seq":     1,
			"mountId": "mount-inactive",
			"surface": artifacts.AppSurfaceWeb,
		})
		assert.Equal(t, http.StatusNotFound, loadRec.Code, "inactive user must not discover artifact existence")
	})

	for _, tc := range ineligibleCases {
		t.Run("ineligible_"+tc.name, func(t *testing.T) {
			loadRec := doJSON(tc.ident, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/load", map[string]any{
				"seq":     1,
				"mountId": "mount-" + tc.name,
				"surface": artifacts.AppSurfaceWeb,
			})
			assert.Equal(t, http.StatusForbidden, loadRec.Code, "load must refuse ineligible identity, body=%s", loadRec.Body.String())
			assert.Equal(t, "viewer_ineligible", parseErrCode(loadRec), "load must return distinct viewer_ineligible code")
			assert.NotContains(t, loadRec.Body.String(), "authority_revoked")

			// Even if the caller presents a validly signed binding, admission must refuse
			// with 403 viewer_ineligible and never accept with 202.
			preSigned, _, serr := artifacts.SignAppBinding(appHost.AppBindingKeys(), artifacts.AppBindingClaims{
				ViewerID:       tc.ident.ID(),
				ProjectID:      projectID,
				OwnerAgentID:   agentID,
				ArtifactID:     artID,
				VersionID:      verID,
				Seq:            1,
				ManifestDigest: "digest-elig",
				MountID:        "mount-" + tc.name,
				Surface:        artifacts.AppSurfaceWeb,
			})
			require.NoError(t, serr)

			actRec := doJSON(tc.ident, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests", map[string]any{
				"binding":     preSigned,
				"mountId":     "mount-" + tc.name,
				"operationId": uuid.NewString(),
				"action":      "ping",
				"input":       map[string]any{},
			})
			assert.Equal(t, http.StatusForbidden, actRec.Code, "admission must refuse ineligible identity (never 202), body=%s", actRec.Body.String())
			assert.Equal(t, "viewer_ineligible", parseErrCode(actRec), "admission must return distinct viewer_ineligible code")
			assert.NotContains(t, actRec.Body.String(), "authority_revoked")
		})
	}
	assert.Equal(t, 0, execTransport.startCount(), "ineligible identities must trigger zero Exec starts")

	// 2. Positive control: ordinary authorized human (session and scoped UAT)
	//    runs load -> admission (202) -> dispatch -> Exec start end to end.
	uatID := uuid.NewString()
	require.NoError(t, st.CreateUserAccessToken(ctx, &store.UserAccessToken{
		ID:                   uatID,
		UserID:               humanID,
		Name:                 "valid-elig-uat",
		Prefix:               "scion_uat_elig",
		KeyHash:              "hash-elig-" + uatID,
		BoundaryKind:         string(BoundaryKindProject),
		ProjectID:            projectID,
		Scopes:               validScopes,
		CeilingVersion:       permissions.CeilingVersionV1,
		CeilingPermissionIDs: validCeiling.PermissionIDs,
		ExpiresAt:            &future,
	}))
	humanSession := NewAuthenticatedUser(humanID, "human@example.com", "Human Viewer", store.UserRoleMember, "session")
	humanUAT := NewScopedUserIdentityWithBoundary(
		humanSession,
		TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
		validScopes,
		uatID,
		validCeiling,
	)

	for i, tc := range []struct {
		name  string
		ident Identity
	}{
		{name: "human_session", ident: humanSession},
		{name: "human_uat", ident: humanUAT},
	} {
		t.Run("positive_"+tc.name, func(t *testing.T) {
			mountID := "mount-ok-" + tc.name
			loadRec := doJSON(tc.ident, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/load", map[string]any{
				"seq":     1,
				"mountId": mountID,
				"surface": artifacts.AppSurfaceWeb,
			})
			require.Equal(t, http.StatusOK, loadRec.Code, "body=%s", loadRec.Body.String())
			var loaded struct {
				Enabled bool   `json:"enabled"`
				Binding string `json:"binding"`
			}
			require.NoError(t, json.Unmarshal(loadRec.Body.Bytes(), &loaded))
			require.True(t, loaded.Enabled)
			require.NotEmpty(t, loaded.Binding)

			actRec := doJSON(tc.ident, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests", map[string]any{
				"binding":     loaded.Binding,
				"mountId":     mountID,
				"operationId": uuid.NewString(),
				"action":      "ping",
				"input":       map[string]any{},
			})
			require.Equal(t, http.StatusAccepted, actRec.Code, "body=%s", actRec.Body.String())
			var created struct {
				ID    string `json:"id"`
				State string `json:"state"`
			}
			require.NoError(t, json.Unmarshal(actRec.Body.Bytes(), &created))
			require.Equal(t, artifacts.AppRequestStateQueued, created.State)

			require.NoError(t, srv.ArtifactAppDispatcher().DispatchTargetOnce(ctx, agentID))
			assert.Equal(t, i+1, execTransport.startCount(), "authorized human action should dispatch to Exec")

			got, gerr := artStore.GetAppRequest(ctx, artID, created.ID)
			require.NoError(t, gerr)
			assert.Equal(t, artifacts.AppRequestStateSent, got.State)
		})
	}

	// 3. Withdrawal negative control: genuine grant withdrawal after admission (202)
	//    still cancels with authority_revoked and zero Exec starts.
	t.Run("withdrawal_after_admission_cancels_authority_revoked", func(t *testing.T) {
		startsBefore := execTransport.startCount()
		mountID := "mount-withdraw"
		loadRec := doJSON(humanSession, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/load", map[string]any{
			"seq":     1,
			"mountId": mountID,
			"surface": artifacts.AppSurfaceWeb,
		})
		require.Equal(t, http.StatusOK, loadRec.Code, "body=%s", loadRec.Body.String())
		var loaded struct {
			Binding string `json:"binding"`
		}
		require.NoError(t, json.Unmarshal(loadRec.Body.Bytes(), &loaded))

		actRec := doJSON(humanSession, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests", map[string]any{
			"binding":     loaded.Binding,
			"mountId":     mountID,
			"operationId": uuid.NewString(),
			"action":      "ping",
			"input":       map[string]any{},
		})
		require.Equal(t, http.StatusAccepted, actRec.Code, "body=%s", actRec.Body.String())
		var created struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(actRec.Body.Bytes(), &created))

		// Withdraw the viewer's project role binding after admission, before dispatch.
		require.NoError(t, st.DeleteRoleBinding(ctx, humanBinding.ID))

		require.NoError(t, srv.ArtifactAppDispatcher().DispatchTargetOnce(ctx, agentID))
		assert.Equal(t, startsBefore, execTransport.startCount(), "withdrawn grant must cause zero Exec starts")

		got, gerr := artStore.GetAppRequest(ctx, artID, created.ID)
		require.NoError(t, gerr)
		assert.Equal(t, artifacts.AppRequestStateCanceled, got.State)
		assert.Equal(t, artifacts.AppErrorAuthorityRevoked, got.ErrorCode)
	})

	// 4. View-as-member clamp: an admin-role user carrying the view-as-member
	//    context marker on a project where only admin bypass grants agent:message
	//    is denied with 403 at load and create, succeeds without the marker, and
	//    deferred revalidation agrees.
	t.Run("view_as_member_clamp", func(t *testing.T) {
		adminID := uuid.NewString()
		require.NoError(t, st.CreateUser(ctx, &store.User{
			ID:          adminID,
			Email:       "admin-vam-" + adminID[:8] + "@example.com",
			DisplayName: "Admin VAM",
			Role:        store.UserRoleAdmin,
			Status:      store.UserStatusActive,
			Kind:        store.UserKindHuman,
		}))
		superAdminRole, rerr := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
		require.NoError(t, rerr)
		_, berr := st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: superAdminRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      adminID,
			ScopeType:        store.RoleScopeSystem,
			ScopeID:          "",
			CreatedBy:        store.SystemReconcileCreatedBy,
		})
		require.NoError(t, berr)

		// Grant project-level artifact.read and artifact.app.invoke only (no
		// agent.message), and lock the owner agent to MessageModeNone so only
		// unclamped platform-admin bypass grants agent:message.
		invokeOnlyRole, rerr := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
			Name:        "app-invoke-only-" + projectID[:8],
			ScopeType:   store.RoleScopeProject,
			Permissions: []string{"artifact.read", "artifact.app.invoke"},
		})
		require.NoError(t, rerr)
		_, berr = st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: invokeOnlyRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      adminID,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        adminID,
		})
		require.NoError(t, berr)

		ag, gerr := st.GetAgent(ctx, agentID)
		require.NoError(t, gerr)
		ag.MessageMode = store.MessageModeNone
		require.NoError(t, st.UpdateAgent(ctx, ag))

		adminIdent := NewAuthenticatedUser(adminID, "admin-vam@example.com", "Admin VAM", store.UserRoleAdmin, string(ClientTypeWeb))
		doJSONWithCtx := func(reqCtx context.Context, method, path string, body any) *httptest.ResponseRecorder {
			raw, merr := json.Marshal(body)
			require.NoError(t, merr)
			req := httptest.NewRequest(method, path, bytes.NewReader(raw))
			req = req.WithContext(reqCtx)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			return rec
		}

		// With view-as-member marker active: load and create return 403 forbidden.
		vamCtx := contextWithViewAsMember(contextWithIdentity(ctx, adminIdent.WithViewAsMember()), adminID)
		loadVamRec := doJSONWithCtx(vamCtx, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/load", map[string]any{
			"seq":     1,
			"mountId": "mount-vam",
			"surface": artifacts.AppSurfaceWeb,
		})
		assert.Equal(t, http.StatusForbidden, loadVamRec.Code, "view-as-member load must be 403, body=%s", loadVamRec.Body.String())

		preSigned, _, serr := artifacts.SignAppBinding(appHost.AppBindingKeys(), artifacts.AppBindingClaims{
			ViewerID:       adminID,
			ProjectID:      projectID,
			OwnerAgentID:   agentID,
			ArtifactID:     artID,
			VersionID:      verID,
			Seq:            1,
			ManifestDigest: "digest-elig",
			MountID:        "mount-vam",
			Surface:        artifacts.AppSurfaceWeb,
		})
		require.NoError(t, serr)
		actVamRec := doJSONWithCtx(vamCtx, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests", map[string]any{
			"binding":     preSigned,
			"mountId":     "mount-vam",
			"operationId": uuid.NewString(),
			"action":      "ping",
			"input":       map[string]any{},
		})
		assert.Equal(t, http.StatusForbidden, actVamRec.Code, "view-as-member create must be 403, body=%s", actVamRec.Body.String())

		// Without view-as-member marker: load (200), create (202), and deferred
		// revalidation / Exec dispatch all succeed.
		startsBefore := execTransport.startCount()
		unclampedCtx := contextWithIdentity(ctx, adminIdent)
		loadOK := doJSONWithCtx(unclampedCtx, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/load", map[string]any{
			"seq":     1,
			"mountId": "mount-admin-ok",
			"surface": artifacts.AppSurfaceWeb,
		})
		require.Equal(t, http.StatusOK, loadOK.Code, "unclamped admin load must succeed, body=%s", loadOK.Body.String())
		var loaded struct {
			Binding string `json:"binding"`
		}
		require.NoError(t, json.Unmarshal(loadOK.Body.Bytes(), &loaded))
		require.NotEmpty(t, loaded.Binding)

		actOK := doJSONWithCtx(unclampedCtx, http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests", map[string]any{
			"binding":     loaded.Binding,
			"mountId":     "mount-admin-ok",
			"operationId": uuid.NewString(),
			"action":      "ping",
			"input":       map[string]any{},
		})
		require.Equal(t, http.StatusAccepted, actOK.Code, "unclamped admin create must return 202, body=%s", actOK.Body.String())
		var created struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(actOK.Body.Bytes(), &created))

		require.NoError(t, srv.ArtifactAppDispatcher().DispatchTargetOnce(ctx, agentID))
		assert.Equal(t, startsBefore+1, execTransport.startCount(), "unclamped admin request should dispatch to Exec")
		got, gerr := artStore.GetAppRequest(ctx, artID, created.ID)
		require.NoError(t, gerr)
		assert.Equal(t, artifacts.AppRequestStateSent, got.State)
	})
}

func TestArtifactApp_DevUserLoadAdmissionAndDispatch(t *testing.T) {
	ctx := context.Background()
	st, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	srv, err := newTestHubServer(t, ServerConfig{DevAuthToken: "scion_dev_app_testtoken"}, st)
	require.NoError(t, err)
	enableArtifactsAppsForTest(t, srv)

	// Confirm startup seeded the DevUserID store row as active human-kind.
	devRow, err := st.GetUser(ctx, DevUserID)
	require.NoError(t, err)
	require.Equal(t, store.UserStatusActive, devRow.Status)
	require.True(t, devRow.IsHumanKind())

	dbPath := filepath.Join(t.TempDir(), "artifacts-devuser.db")
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(ctx))
	srv.SetArtifactStore(artStore)

	blobs, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "hub", LocalPath: t.TempDir()})
	require.NoError(t, err)
	srv.SetStorage(blobs)
	srv.SetHubID("hub-dev-test")

	handler := srv.artifactsHandler()
	require.NotNil(t, srv.ArtifactAppDispatcher())

	projectID := uuid.NewString()
	agentID := uuid.NewString()
	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "app-devuser-proj",
		Slug: "app-devuser-proj-" + projectID[:8],
	}))
	require.NoError(t, st.CreateAgent(ctx, &store.Agent{
		ID:          agentID,
		Slug:        "dev-owner",
		Name:        "dev-owner",
		ProjectID:   projectID,
		Phase:       "running",
		RunID:       "run-dev-1",
		MessageMode: store.MessageModeProject,
	}))

	placement := artifactapps.TargetPlacement{
		ProjectID:  projectID,
		AgentID:    agentID,
		BrokerID:   "broker-dev-1",
		RunID:      "run-dev-1",
		Running:    true,
		Compatible: true,
	}
	srv.SetArtifactAppTransport(&reaperTestAppTransport{
		placement:  placement,
		dispatched: make(chan artifactapps.AppReferenceDelivery, 2),
	})
	execTransport := &recordingAppExecTransport{placement: placement}
	srv.ArtifactAppDispatcher().SetExecTransport(execTransport)

	now := time.Now().UTC()
	artID := uuid.NewString()
	verID := uuid.NewString()
	require.NoError(t, artStore.CreatePending(ctx, &artifacts.Artifact{
		ID:        artID,
		ScopeKind: artifacts.ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: artifacts.PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "DevUser Demo App",
		CreatedAt: now,
		UpdatedAt: now,
	}, &artifacts.Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          artifacts.VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: artifacts.PrincipalKindAgent,
		CreatedByRef:  agentID,
		CreatedAt:     now,
		State:         artifacts.VersionStatePending,
	}, []artifacts.File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("c", 64),
		MediaType: "text/html",
		Origin:    artifacts.FileOriginUpload,
	}}, nil))
	claim, err := artStore.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	require.NoError(t, err)
	_, _, err = artStore.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &artifacts.AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "digest-devuser",
		ContractJSON:   `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"kind":"boolean","type":"boolean"}}}]}`,
	})
	require.NoError(t, err)
	argv := []string{"/bin/true"}
	_, err = artStore.UpsertAppHandler(ctx, artifacts.UpsertAppHandlerInput{
		ArtifactID:   artID,
		Action:       "ping",
		OwnerAgentID: agentID,
		ProjectID:    projectID,
		Argv:         argv,
		ArgvDigest:   agentcontrol.ExecArgvDigest(argv),
		Workdir:      artifacts.DefaultAppHandlerWorkdir,
		TimeoutS:     artifacts.DefaultAppHandlerTimeoutS,
		Now:          now,
	})
	require.NoError(t, err)

	devIdent := NewDevUser(DevUserConfig{})
	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		raw, merr := json.Marshal(body)
		require.NoError(t, merr)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req = req.WithContext(contextWithIdentity(req.Context(), devIdent))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	loadRec := doJSON(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/load", map[string]any{
		"seq":     1,
		"mountId": "mount-devuser",
		"surface": artifacts.AppSurfaceWeb,
	})
	require.Equal(t, http.StatusOK, loadRec.Code, "DevUser load must succeed, body=%s", loadRec.Body.String())
	var loaded struct {
		Enabled bool   `json:"enabled"`
		Binding string `json:"binding"`
	}
	require.NoError(t, json.Unmarshal(loadRec.Body.Bytes(), &loaded))
	require.True(t, loaded.Enabled)
	require.NotEmpty(t, loaded.Binding)

	actRec := doJSON(http.MethodPost, "/api/v1/artifacts/"+artID+"/app/requests", map[string]any{
		"binding":     loaded.Binding,
		"mountId":     "mount-devuser",
		"operationId": uuid.NewString(),
		"action":      "ping",
		"input":       map[string]any{},
	})
	require.Equal(t, http.StatusAccepted, actRec.Code, "DevUser create must return 202, body=%s", actRec.Body.String())
	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(actRec.Body.Bytes(), &created))

	require.NoError(t, srv.ArtifactAppDispatcher().DispatchTargetOnce(ctx, agentID))
	assert.Equal(t, 1, execTransport.startCount(), "DevUser action should dispatch to Exec")
	got, gerr := artStore.GetAppRequest(ctx, artID, created.ID)
	require.NoError(t, gerr)
	assert.Equal(t, artifacts.AppRequestStateSent, got.State)
}

func TestBuildViewerAuthoritySnapshot_OAuthScopeAndHostTrust(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	const (
		trustedClientID   = "trusted-static-app-host"
		untrustedStaticID = "unrestricted-static-host"
		dcrClientID       = "scion_dcr_unverified"
		canonicalMCPURL   = "https://mcp.example.com/mcp"
	)
	srv.config.MCPPublicURL = canonicalMCPURL
	srv.config.MCPPath = "/mcp"
	srv.config.MCPOAuthStaticClients = []config.MCPOAuthStaticClientConfig{
		{
			ClientID:      trustedClientID,
			ClientName:    "Trusted Static Host",
			RedirectURIs:  []string{"http://127.0.0.1/callback"},
			AllowedScopes: []string{"mcp:artifact:read", "mcp:artifact:invoke"},
		},
		{
			ClientID:     untrustedStaticID,
			ClientName:   "Unrestricted Static Host",
			RedirectURIs: []string{"http://127.0.0.1/callback"},
		},
	}
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.MCPServer || e.Name == experiments.MCPOAuth || e.Name == experiments.ArtifactsApps {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg

	projectID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projectID, Name: "OAuth Trust Proj", Slug: "oauth-trust-" + projectID[:8]}))

	userID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          userID,
		Email:       "viewer-" + userID[:8] + "@example.com",
		DisplayName: "Viewer",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}))
	agentID := uuid.NewString()
	require.NoError(t, s.CreateAgent(ctx, &store.Agent{
		ID:          agentID,
		Slug:        "owner-agent",
		Name:        "Owner Agent",
		ProjectID:   projectID,
		OwnerID:     userID,
		CreatedBy:   userID,
		Phase:       "running",
		MessageMode: store.MessageModeProject,
	}))
	role, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "oauth-trust-role-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "artifact.read", "artifact.app.invoke", "agent.read", "agent.message"},
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: role.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        userID,
	})
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Microsecond)
	seedOAuthToken := func(clientID, clientKind string, scopes []string) (grantID, tokenID string, ident *ScopedUserIdentity) {
		t.Helper()
		grantID = uuid.NewString()
		tokenID = uuid.NewString()
		ceiling := permissions.FrozenPermissionCeiling{
			Version:       permissions.CeilingVersionV1,
			PermissionIDs: []string{"artifact.read", "artifact.app.invoke"},
		}
		if len(scopes) == 1 && scopes[0] == "mcp:artifact:read" {
			ceiling.PermissionIDs = []string{"artifact.read"}
		}
		reqRow := &store.MCPOAuthAuthRequest{
			ID:            uuid.NewString(),
			ClientID:      clientID,
			ClientName:    clientID,
			ClientKind:    clientKind,
			RedirectURI:   "http://127.0.0.1/callback",
			CodeChallenge: strings.Repeat("a", 43),
			Resource:      canonicalMCPURL,
			Scopes:        scopes,
			ExpiresAt:     now.Add(10 * time.Minute),
			CreatedAt:     now,
		}
		require.NoError(t, s.CreateMCPOAuthAuthRequest(ctx, reqRow))
		grant := &store.MCPOAuthGrant{
			ID:                      grantID,
			UserID:                  userID,
			ClientID:                clientID,
			ClientName:              clientID,
			ClientKind:              clientKind,
			Resource:                canonicalMCPURL,
			BoundaryKind:            string(BoundaryKindProject),
			ProjectID:               projectID,
			Scopes:                  scopes,
			CeilingVersion:          int(ceiling.Version),
			CeilingPermissionIDs:    ceiling.PermissionIDs,
			CeilingPermissionIDsSet: true,
			CreatedAt:               now,
			UpdatedAt:               now,
		}
		codeRow := &store.MCPOAuthAuthCode{
			ID:            uuid.NewString(),
			CodeHash:      uuid.NewString(),
			GrantID:       grantID,
			UserID:        userID,
			ClientID:      clientID,
			RedirectURI:   "http://127.0.0.1/callback",
			CodeChallenge: strings.Repeat("a", 43),
			Resource:      canonicalMCPURL,
			Scopes:        scopes,
			ExpiresAt:     now.Add(time.Minute),
			CreatedAt:     now,
		}
		ok, err := s.ApproveMCPOAuthConsent(ctx, reqRow.ID, now, grant, codeRow)
		require.NoError(t, err)
		require.True(t, ok)

		tokRow := &store.MCPOAuthAccessToken{
			ID:                      tokenID,
			GrantID:                 grantID,
			UserID:                  userID,
			ClientID:                clientID,
			KeyHash:                 uuid.NewString(),
			Prefix:                  "scion_oat_test",
			Resource:                canonicalMCPURL,
			BoundaryKind:            string(BoundaryKindProject),
			ProjectID:               projectID,
			Scopes:                  scopes,
			CeilingVersion:          int(ceiling.Version),
			CeilingPermissionIDs:    ceiling.PermissionIDs,
			CeilingPermissionIDsSet: true,
			ExpiresAt:               now.Add(time.Hour),
			CreatedAt:               now,
		}
		minted, err := s.ConsumeMCPOAuthAuthCodeAndMintAccessToken(ctx, codeRow.ID, now, tokRow)
		require.NoError(t, err)
		require.True(t, minted)

		base := NewAuthenticatedUser(userID, "viewer@example.com", "Viewer", store.UserRoleMember, "oauth")
		ident = principal.NewOAuthScopedUserIdentity(
			base,
			TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
			scopes,
			tokenID,
			ceiling,
			canonicalMCPURL,
			nil,
		)
		return grantID, tokenID, ident
	}

	// 1. Scope check in buildViewerAuthoritySnapshot: preview-only or unpaired invoke rejected.
	_, _, readOnlyIdent := seedOAuthToken(trustedClientID, store.MCPOAuthClientKindStatic, []string{"mcp:artifact:read"})
	_, err = buildViewerAuthoritySnapshot(ctx, srv, readOnlyIdent, projectID)
	assert.ErrorIs(t, err, artifacts.ErrAppViewerIneligible)

	_, _, invokeOnlyIdent := seedOAuthToken(trustedClientID, store.MCPOAuthClientKindStatic, []string{"mcp:artifact:invoke"})
	_, err = buildViewerAuthoritySnapshot(ctx, srv, invokeOnlyIdent, projectID)
	assert.ErrorIs(t, err, artifacts.ErrAppViewerIneligible)

	// 2. Dynamic consent eligibility: unrestricted static client and active DCR client
	//    with valid read+invoke grants pass snapshot & deferred revalidation, while
	//    narrowed or expired clients fail closed at deferred revalidation.
	unrestrictedGrantID, unrestrictedTokID, unrestrictedIdent := seedOAuthToken(untrustedStaticID, store.MCPOAuthClientKindStatic, []string{"mcp:artifact:read", "mcp:artifact:invoke"})
	unrestrictedSnap, err := buildViewerAuthoritySnapshot(ctx, srv, unrestrictedIdent, projectID)
	require.NoError(t, err)
	assert.Equal(t, unrestrictedGrantID, unrestrictedSnap.RevocableGrantID)
	assert.Equal(t, unrestrictedTokID, unrestrictedSnap.OAuthAccessTokenID)

	allowed, tempErr := revalidateDeferredAppViewer(ctx, srv, projectID, agentID, unrestrictedSnap)
	require.NoError(t, tempErr)
	assert.True(t, allowed, "unrestricted static client with delegated OAuth grant should pass deferred revalidation")

	// Seed an active DCR client row in the store.
	dcrExp := now.Add(24 * time.Hour)
	require.NoError(t, s.CreateMCPOAuthClient(ctx, &store.MCPOAuthClient{
		ID:            uuid.NewString(),
		ClientID:      dcrClientID,
		ClientName:    "Dynamic App Client",
		RedirectURIs:  []string{"http://127.0.0.1/callback"},
		AllowedScopes: []string{"mcp:messaging:read", "mcp:messaging", "mcp:artifact:read", "mcp:artifact:invoke"},
		CreatedAt:     now,
		ExpiresAt:     &dcrExp,
	}))
	_, _, dcrIdent := seedOAuthToken(dcrClientID, store.MCPOAuthClientKindDCR, []string{"mcp:artifact:read", "mcp:artifact:invoke"})
	dcrSnap, err := buildViewerAuthoritySnapshot(ctx, srv, dcrIdent, projectID)
	require.NoError(t, err)

	allowed, tempErr = revalidateDeferredAppViewer(ctx, srv, projectID, agentID, dcrSnap)
	require.NoError(t, tempErr)
	assert.True(t, allowed, "active DCR client with delegated OAuth grant should pass deferred revalidation")

	// 3. Static client with explicit AllowedScopes succeeds, and narrowing its ceiling
	//    to drop mcp:artifact:invoke denies deferred revalidation.
	_, _, trustedIdent := seedOAuthToken(trustedClientID, store.MCPOAuthClientKindStatic, []string{"mcp:artifact:read", "mcp:artifact:invoke"})
	trustedSnap, err := buildViewerAuthoritySnapshot(ctx, srv, trustedIdent, projectID)
	require.NoError(t, err)
	allowed, tempErr = revalidateDeferredAppViewer(ctx, srv, projectID, agentID, trustedSnap)
	require.NoError(t, tempErr)
	assert.True(t, allowed, "static client allowing read+invoke should pass deferred revalidation")

	srv.config.MCPOAuthStaticClients[0].AllowedScopes = []string{"mcp:artifact:read"}
	allowed, tempErr = revalidateDeferredAppViewer(ctx, srv, projectID, agentID, trustedSnap)
	require.NoError(t, tempErr)
	assert.False(t, allowed, "narrowing static client allowed scopes to drop invoke must fail closed on deferred revalidation")
}

func TestAuthorizeAppOwnerContact_OAuthMessageModeNoneAndBounds(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)

	projectID := uuid.NewString()
	otherProjectID := uuid.NewString()
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: projectID, Name: "Owner Contact Proj", Slug: "owner-contact-" + projectID[:8]}))
	require.NoError(t, s.CreateProject(ctx, &store.Project{ID: otherProjectID, Name: "Other Proj", Slug: "other-contact-" + otherProjectID[:8]}))

	ownerID := uuid.NewString()
	viewerOnlyID := uuid.NewString()
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          ownerID,
		Email:       "owner-" + ownerID[:8] + "@example.com",
		DisplayName: "Project Owner",
		Role:        store.UserRoleAdmin,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}))
	require.NoError(t, s.CreateUser(ctx, &store.User{
		ID:          viewerOnlyID,
		Email:       "viewer-" + viewerOnlyID[:8] + "@example.com",
		DisplayName: "Viewer Only",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
		Kind:        store.UserKindHuman,
	}))

	ownerRole, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-owner-contact-owner-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "artifact.read", "artifact.app.invoke", "agent.read", "agent.message"},
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      ownerID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        ownerID,
	})
	require.NoError(t, err)

	noMsgRole, err := s.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-owner-contact-nomsg-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"project.read", "artifact.read", "artifact.app.invoke"},
	})
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: noMsgRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      viewerOnlyID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        ownerID,
	})
	require.NoError(t, err)

	pairCeiling := permissions.FrozenPermissionCeiling{
		Version:       permissions.CeilingVersionV1,
		PermissionIDs: []string{"artifact.read", "artifact.app.invoke"},
	}
	ownerOAuth := principal.NewOAuthScopedUserIdentity(
		NewAuthenticatedUser(ownerID, "owner@example.com", "Project Owner", store.UserRoleAdmin, "oauth"),
		TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
		[]string{"mcp:artifact:read", "mcp:artifact:invoke"},
		uuid.NewString(),
		pairCeiling,
		"https://mcp.example.com/mcp",
		nil,
	)
	noMsgOAuth := principal.NewOAuthScopedUserIdentity(
		NewAuthenticatedUser(viewerOnlyID, "viewer@example.com", "Viewer Only", store.UserRoleMember, "oauth"),
		TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
		[]string{"mcp:artifact:read", "mcp:artifact:invoke"},
		uuid.NewString(),
		pairCeiling,
		"https://mcp.example.com/mcp",
		nil,
	)
	wrongProjOAuth := principal.NewOAuthScopedUserIdentity(
		NewAuthenticatedUser(ownerID, "owner@example.com", "Project Owner", store.UserRoleAdmin, "oauth"),
		TokenBoundary{Kind: BoundaryKindProject, ProjectID: otherProjectID},
		[]string{"mcp:artifact:read", "mcp:artifact:invoke"},
		uuid.NewString(),
		pairCeiling,
		"https://mcp.example.com/mcp",
		nil,
	)

	targetNone := &store.Agent{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		OwnerID:     ownerID,
		CreatedBy:   ownerID,
		Ancestry:    []string{ownerID},
		MessageMode: store.MessageModeNone,
	}
	targetProject := &store.Agent{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		OwnerID:     ownerID,
		CreatedBy:   ownerID,
		Ancestry:    []string{ownerID},
		MessageMode: store.MessageModeProject,
	}

	authzSvc := srv.authorizeSvc()

	// Pin OAuth message_mode=none guard: denied even when viewer is agent owner/ancestor/admin.
	allowed, reason := authzSvc.AuthorizeAppOwnerContact(ctx, ownerOAuth, targetNone)
	assert.False(t, allowed, "OAuth credential must never pierce message_mode=none")
	assert.Contains(t, reason, "message_mode is none")

	// Allowed for message_mode=project when viewer holds paired scopes + live human agent.message.
	allowed, reason = authzSvc.AuthorizeAppOwnerContact(ctx, ownerOAuth, targetProject)
	assert.True(t, allowed, "expected allowed for eligible OAuth viewer on message_mode=project, got denial: %s", reason)

	// Denied when underlying human lacks agent.message in the project.
	allowed, _ = authzSvc.AuthorizeAppOwnerContact(ctx, noMsgOAuth, targetProject)
	assert.False(t, allowed, "OAuth viewer whose human lacks agent.message must be denied")

	// Denied when token project boundary excludes target agent's project.
	allowed, _ = authzSvc.AuthorizeAppOwnerContact(ctx, wrongProjOAuth, targetProject)
	assert.False(t, allowed, "OAuth token bound to another project must be denied")
}

func TestArtifactAppLoad_CanResumeOwnerAndOwnerWaking(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ArtifactsApps: true,
		experiments.IdleSuspend:   true,
	})

	projectID := uuid.NewString()
	brokerID := uuid.NewString()
	creatorID := uuid.NewString()
	viewerID := uuid.NewString()

	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Slug: "app-resume-perm-" + projectID[:8],
		Name: "App Resume Perm Project",
	}))
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Slug:   "app-resume-broker-" + brokerID[:8],
		Name:   "App Resume Broker",
		Status: store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{
			ArtifactAppReferenceV1: true,
		},
	}))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   brokerID,
		BrokerName: "App Resume Broker",
		Status:     store.BrokerStatusOnline,
	}))
	for _, u := range []struct {
		id, email, name string
	}{
		{creatorID, "creator-" + creatorID[:8] + "@example.com", "Creator"},
		{viewerID, "viewer-" + viewerID[:8] + "@example.com", "Viewer"},
	} {
		require.NoError(t, st.CreateUser(ctx, &store.User{
			ID:          u.id,
			Email:       u.email,
			DisplayName: u.name,
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
		}))
	}

	viewerRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "app-view-only-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.invoke", "agent.read", "agent.message"},
	})
	require.NoError(t, err)
	for _, uid := range []string{creatorID, viewerID} {
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: viewerRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      uid,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        creatorID,
		})
		require.NoError(t, err)
	}

	creatorCtx := contextWithIdentity(ctx, NewAuthenticatedUser(creatorID, "creator@example.com", "Creator", store.UserRoleMember, "session"))
	viewerCtx := contextWithIdentity(ctx, NewAuthenticatedUser(viewerID, "viewer@example.com", "Viewer", store.UserRoleMember, "session"))
	appHost := newArtifactAppHost(srv)

	makeOwner := func(slug, phase string, reason state.SuspendReason) *store.Agent {
		ag := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            slug,
			Name:            slug,
			ProjectID:       projectID,
			RuntimeBrokerID: brokerID,
			Phase:           phase,
			SuspendReason:   string(reason),
			OwnerID:         creatorID,
			CreatedBy:       creatorID,
			MessageMode:     store.MessageModeProject,
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
		return ag
	}

	// Resumable suspended owner: creator has agent.lifecycle (canResumeOwner=true),
	// viewer without agent.lifecycle gets canResumeOwner=false; ownerWaking=false.
	susp := makeOwner("susp-owner", string(state.PhaseSuspended), state.SuspendReasonUser)
	creatorRes, err := appHost.CheckViewerCanInvoke(creatorCtx, projectID, susp.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilitySuspended, creatorRes.OwnerAvailability)
	assert.True(t, creatorRes.CanResumeOwner)
	assert.False(t, creatorRes.OwnerWaking)

	viewerRes, err := appHost.CheckViewerCanInvoke(viewerCtx, projectID, susp.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilitySuspended, viewerRes.OwnerAvailability)
	assert.False(t, viewerRes.CanResumeOwner)
	assert.False(t, viewerRes.OwnerWaking)

	// Idle-suspended owner already waking (PhaseStarting): auto_wake + ownerWaking=true.
	idleWaking := makeOwner("idle-waking-owner", string(state.PhaseStarting), state.SuspendReasonIdle)
	wakingRes, err := appHost.CheckViewerCanInvoke(creatorCtx, projectID, idleWaking.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilityAutoWake, wakingRes.OwnerAvailability)
	assert.True(t, wakingRes.OwnerWaking)

	// User-suspended owner already waking (PhaseStarting): ownerWaking=true so
	// clients recheck instead of dispatching a second start.
	userWaking := makeOwner("user-waking-owner", string(state.PhaseStarting), state.SuspendReasonUser)
	userWakingRes, err := appHost.CheckViewerCanInvoke(creatorCtx, projectID, userWaking.ID, false)
	require.NoError(t, err)
	assert.True(t, userWakingRes.OwnerWaking)

	// Stopped owner: unavailable + ownerWaking=false.
	stopped := makeOwner("stopped-owner", string(state.PhaseStopped), "")
	stoppedRes, err := appHost.CheckViewerCanInvoke(creatorCtx, projectID, stopped.ID, false)
	require.NoError(t, err)
	assert.Equal(t, artifacts.AppOwnerAvailabilityUnavailable, stoppedRes.OwnerAvailability)
	assert.False(t, stoppedRes.OwnerWaking)
}

func TestAgentLifecycleStart_ResumeOnlyGuard(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()

	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)

	projectID := uuid.NewString()
	brokerID := uuid.NewString()
	creatorID := uuid.NewString()
	viewerID := uuid.NewString()

	require.NoError(t, st.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Slug: "resume-only-" + projectID[:8],
		Name: "Resume Only Project",
	}))
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:     brokerID,
		Slug:   "resume-only-broker-" + brokerID[:8],
		Name:   "Resume Only Broker",
		Status: store.BrokerStatusOnline,
	}))
	require.NoError(t, st.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID:  projectID,
		BrokerID:   brokerID,
		BrokerName: "Resume Only Broker",
		Status:     store.BrokerStatusOnline,
	}))
	for _, u := range []struct {
		id, email, name string
	}{
		{creatorID, "creator-" + creatorID[:8] + "@example.com", "Creator"},
		{viewerID, "viewer-" + viewerID[:8] + "@example.com", "Viewer"},
	} {
		require.NoError(t, st.CreateUser(ctx, &store.User{
			ID:          u.id,
			Email:       u.email,
			DisplayName: u.name,
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
		}))
	}

	viewerRole, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		Name:        "resume-viewer-" + projectID[:8],
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"artifact.read", "artifact.app.invoke", "agent.read", "agent.message"},
	})
	require.NoError(t, err)
	for _, uid := range []string{creatorID, viewerID} {
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			RoleDefinitionID: viewerRole.ID,
			PrincipalType:    store.RoleBindingPrincipalUser,
			PrincipalID:      uid,
			ScopeType:        store.RoleScopeProject,
			ScopeID:          projectID,
			CreatedBy:        creatorID,
		})
		require.NoError(t, err)
	}

	creatorIdent := NewAuthenticatedUser(creatorID, "creator@example.com", "Creator", store.UserRoleMember, "session")
	viewerIdent := NewAuthenticatedUser(viewerID, "viewer@example.com", "Viewer", store.UserRoleMember, "session")

	makeAgent := func(slug, phase string) *store.Agent {
		ag := &store.Agent{
			ID:              uuid.NewString(),
			Slug:            slug,
			Name:            slug,
			ProjectID:       projectID,
			RuntimeBrokerID: brokerID,
			Phase:           phase,
			OwnerID:         creatorID,
			CreatedBy:       creatorID,
		}
		require.NoError(t, st.CreateAgent(ctx, ag))
		return ag
	}

	postStart := func(ident UserIdentity, agentID string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/start", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(contextWithIdentity(req.Context(), ident))
		rec := httptest.NewRecorder()
		srv.handleAgentAction(rec, req, agentID, "start")
		return rec
	}

	// 1. suspended -> stopped race: resumeOnly=true MUST be rejected with 409 and zero dispatches.
	stoppedAg := makeAgent("stopped-ag", string(state.PhaseStopped))
	rec := postStart(creatorIdent, stoppedAg.ID, `{"resumeOnly":true,"expectedAgentId":"`+stoppedAg.ID+`"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, "stopped agent must reject resumeOnly start: %s", rec.Body.String())
	assert.Empty(t, disp.getStartCalls(), "stopped agent must not be dispatched on resumeOnly")

	// 2. expectedAgentId mismatch on suspended agent -> 409 and zero dispatches.
	suspAg := makeAgent("susp-ag", string(state.PhaseSuspended))
	rec = postStart(creatorIdent, suspAg.ID, `{"resumeOnly":true,"expectedAgentId":"different-agent-id"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, "mismatched expectedAgentId must return 409: %s", rec.Body.String())
	assert.Empty(t, disp.getStartCalls(), "mismatched expectedAgentId must not dispatch")

	// 3. Unauthorized viewer (no agent.lifecycle) -> 403 and zero dispatches.
	rec = postStart(viewerIdent, suspAg.ID, `{"resumeOnly":true,"expectedAgentId":"`+suspAg.ID+`"}`)
	assert.Equal(t, http.StatusForbidden, rec.Code, "viewer without agent.lifecycle must get 403: %s", rec.Body.String())
	assert.Empty(t, disp.getStartCalls(), "unauthorized viewer must not dispatch")

	// 4. Authorized creator on suspended agent with matching expectedAgentId -> 200 and dispatches resume.
	rec = postStart(creatorIdent, suspAg.ID, `{"resumeOnly":true,"expectedAgentId":"`+suspAg.ID+`"}`)
	assert.Equal(t, http.StatusOK, rec.Code, "authorized resumeOnly on suspended agent should succeed: %s", rec.Body.String())
	calls := disp.getStartCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, suspAg.ID, calls[0].AgentID)
}
