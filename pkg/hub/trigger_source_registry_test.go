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
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func testDummyAuthorizerA(context.Context, *Server, *store.TriggerEvent) (bool, error) {
	return true, nil
}

func testDummyAuthorizerB(context.Context, *Server, *store.TriggerEvent) (bool, error) {
	return false, nil
}

func testDummySettingsHandler(*Server, http.ResponseWriter, *http.Request, string) {}

func TestTriggerSourceHubRegistry_LookupConflictAndTestCleanup(t *testing.T) {
	_, ok := LookupTriggerSourceHub("unregistered-hub-source-kind")
	assert.False(t, ok)

	const kind = "test-hub-registry-kind"
	reg := TriggerSourceHubRegistration{
		Authorizer:      testDummyAuthorizerA,
		SettingsHandler: testDummySettingsHandler,
		Dispatch: &TriggerSourceDispatchHooks{
			DefaultCredentialModeOnAuthoring: "mode_a",
			DefaultCredentialModeAtRuntime:   "mode_a",
		},
	}
	RegisterTestTriggerSourceHub(t, kind, reg)

	got, ok := LookupTriggerSourceHub(kind)
	require.True(t, ok)
	assert.NotNil(t, got.Authorizer)
	assert.NotNil(t, got.SettingsHandler)
	require.NotNil(t, got.Dispatch)
	assert.Equal(t, "mode_a", got.Dispatch.DefaultCredentialModeOnAuthoring)

	// Identical re-registration is a no-op.
	assert.NotPanics(t, func() {
		RegisterTriggerSourceHub(kind, reg)
	})

	// Conflicting authorizer panics.
	conflictAuth := reg
	conflictAuth.Authorizer = testDummyAuthorizerB
	assert.Panics(t, func() {
		RegisterTriggerSourceHub(kind, conflictAuth)
	})

	// Conflicting dispatch credential mode panics.
	conflictDispatch := reg
	conflictDispatch.Dispatch = &TriggerSourceDispatchHooks{
		DefaultCredentialModeOnAuthoring: "mode_b",
		DefaultCredentialModeAtRuntime:   "mode_a",
	}
	assert.Panics(t, func() {
		RegisterTriggerSourceHub(kind, conflictDispatch)
	})
}

func TestGitHubTriggerSourceRegistration_PreservesBehaviour(t *testing.T) {
	// Idempotent re-registration from registerGitHubTriggerSource must not panic.
	assert.NotPanics(t, registerGitHubTriggerSource)

	policy, ok := trigger.LookupSourceKind(store.TriggerSourceKindGitHub)
	require.True(t, ok)
	assert.Equal(t, experiments.GitHubTriggers, policy.ExperimentName)
	assert.Equal(t, []string{experiments.Triggers, experiments.GitHubTriggers}, policy.RequiredExperiments)
	assert.True(t, policy.RequiresAssociationAuth)
	assert.True(t, policy.MatchesAnySourceID)
	assert.True(t, policy.ReplayProtected)
	assert.True(t, policy.AuthoringSupported)
	assert.Equal(t, store.TriggerSourceKindGitHub, policy.MetricsLabel)
	assert.Equal(t, "GitHub", policy.DisplayName)
	assert.Equal(t, "GitHub App", policy.FrameSourceLabel)
	assert.True(t, policy.AgentCallerSelfTargetOnly)
	assert.Equal(t,
		"GitHub triggers require the hub.github_triggers experiment to be enabled",
		policy.ExperimentDisabledMessage(store.TriggerSourceKindGitHub),
	)

	// Authoring order stays ["webhook", "github"].
	assert.Equal(t,
		[]string{store.TriggerSourceKindWebhook, store.TriggerSourceKindGitHub},
		trigger.SupportedAuthoringSourceKinds(),
	)

	// Metrics labels stay closed and identical.
	assert.Equal(t, store.TriggerSourceKindWebhook, normalizeTriggerSourceKindLabel(store.TriggerSourceKindWebhook))
	assert.Equal(t, store.TriggerSourceKindGitHub, normalizeTriggerSourceKindLabel(store.TriggerSourceKindGitHub))
	assert.Equal(t, triggerMetricLabelOther, normalizeTriggerSourceKindLabel("unknown-provider"))

	// Verified label hook preserves GitHub and webhook behaviour.
	assert.Equal(t,
		messaging.ExternalVerifiedGitHubHMACSHA256Projected,
		verifiedLabelForFireEvent(&hubfire.FireEvent{SourceKind: store.TriggerSourceKindGitHub}),
	)
	assert.Equal(t,
		messaging.ExternalVerifiedScionV1,
		verifiedLabelForFireEvent(&hubfire.FireEvent{
			SourceKind: store.TriggerSourceKindWebhook,
			Attributes: map[string]string{"signature_mode": store.WebhookSignatureModeScionV1},
		}),
	)
	assert.Equal(t,
		messaging.ExternalVerifiedUnverified,
		verifiedLabelForFireEvent(&hubfire.FireEvent{SourceKind: "unknown"}),
	)

	// Dispatch credential-mode defaults and frame label preserve GitHub behaviour.
	assert.Equal(t,
		DispatchAgentGitHubTokenInstallation,
		resolveEffectiveDispatchGitHubToken("", store.TriggerSourceKindGitHub),
	)
	assert.Equal(t,
		"",
		resolveEffectiveDispatchGitHubToken("", store.TriggerSourceKindWebhook),
	)
	assert.Equal(t,
		"GitHub App",
		buildDispatchFrameContext(store.TriggerSourceKindGitHub, "", "", "ev-1", false).Source,
	)
	assert.Equal(t,
		"",
		buildDispatchFrameContext(store.TriggerSourceKindWebhook, "ep", "", "ev-1", false).Source,
	)

	// Active-trigger limit messages stay identical.
	assert.Contains(t, triggerSourceLimitMessage(store.TriggerSourceKindGitHub), "GitHub trigger source has reached the maximum")
	assert.Contains(t, triggerSourceLimitMessage(store.TriggerSourceKindWebhook), "webhook endpoint has reached the maximum")

	// Hub registration populates every expected hook.
	reg, ok := LookupTriggerSourceHub(store.TriggerSourceKindGitHub)
	require.True(t, ok)
	assert.NotNil(t, reg.Authorizer)
	assert.NotNil(t, reg.PostEvalHook)
	assert.NotNil(t, reg.Authoring)
	assert.NotNil(t, reg.AckComment)
	assert.NotNil(t, reg.Dispatch)
	assert.NotNil(t, reg.Presets)
	assert.NotNil(t, reg.Presets.Catalog)
	assert.NotNil(t, reg.Presets.Compile)
	assert.NotNil(t, reg.SettingsHandler)
}

func TestTriggerSourceEventSink_ValidationErrors(t *testing.T) {
	ctx := context.Background()

	var nilSink *triggerSourceEventSink
	_, err := nilSink.EnqueueForTargets(ctx, source.Event{SourceKind: "custom"}, "sha", nil)
	assert.ErrorIs(t, err, source.ErrUnavailable)

	emptyServerSink := &triggerSourceEventSink{srv: &Server{}}
	_, err = emptyServerSink.EnqueueForTargets(ctx, source.Event{SourceKind: "custom"}, "sha", nil)
	assert.ErrorIs(t, err, source.ErrUnavailable)
}
