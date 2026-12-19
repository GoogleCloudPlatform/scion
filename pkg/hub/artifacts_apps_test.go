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
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifactapps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
