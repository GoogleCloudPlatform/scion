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
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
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
