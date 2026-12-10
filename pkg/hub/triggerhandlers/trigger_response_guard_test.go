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

package triggerhandlers

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTriggerResponseGuard_StructFields(t *testing.T) {
	now := time.Now().UTC()

	epResp := WebhookEndpointResponse{
		ID:            "ep-1",
		ProjectID:     "proj-1",
		Name:          "deploy-hook",
		Description:   "desc",
		URL:           "https://hub.example.com/api/v1/hooks/ep-1",
		Status:        store.WebhookEndpointStatusActive,
		SignatureMode: store.WebhookSignatureModeScionV1,
		SecretVersion: 1,
		CreatedBy:     "user-1",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	epRaw, err := json.Marshal(epResp)
	require.NoError(t, err)
	var epMap map[string]any
	require.NoError(t, json.Unmarshal(epRaw, &epMap))
	for _, forbidden := range []string{
		"secret",
		"ownerPrincipalKind", "ownerPrincipalId",
		"owner_principal_kind", "owner_principal_id",
	} {
		assert.NotContains(t, epMap, forbidden, "WebhookEndpointResponse must not expose %q", forbidden)
	}

	bareCreatedRaw, err := json.Marshal(WebhookEndpointCreatedResponse{
		WebhookEndpointResponse: epResp,
		Secret:                  "sec-once",
	})
	require.NoError(t, err)
	var bareCreatedMap map[string]any
	require.NoError(t, json.Unmarshal(bareCreatedRaw, &bareCreatedMap))
	assert.NotContains(t, bareCreatedMap, "triggerId", "bare WebhookEndpointCreatedResponse must omit triggerId")
	assert.NotContains(t, bareCreatedMap, "trigger", "bare WebhookEndpointCreatedResponse must omit trigger")

	trRespForCreated := BuildTriggerResponse(nil, store.Trigger{
		ID:         "tr-default-1",
		ProjectID:  "proj-1",
		Name:       "deploy-hook",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		MatchTypes: []string{"webhook.received"},
		ActionType: "message",
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind: "user",
			InitiatorPrincipalID:   "user-1",
			AuthorizationRevision:  1,
		},
		AuthorityCeiling: store.EffectCeiling{
			Kind:          store.EffectCeilingBounded,
			Version:       1,
			PermissionIDs: []string{"trigger.create"},
		},
		Fixture: store.FixtureProvenance{
			RootID:   "ti-secret-id",
			IssuerID: "ti-issuer-id",
		},
		CreatedAt: now,
		UpdatedAt: now,
	})
	withTriggerRaw, err := json.Marshal(WebhookEndpointCreatedResponse{
		WebhookEndpointResponse: epResp,
		Secret:                  "sec-once",
		TriggerID:               trRespForCreated.ID,
		Trigger:                 &trRespForCreated,
	})
	require.NoError(t, err)
	var withTriggerMap map[string]any
	require.NoError(t, json.Unmarshal(withTriggerRaw, &withTriggerMap))
	assert.Equal(t, "tr-default-1", withTriggerMap["triggerId"])
	nestedTrMap, ok := withTriggerMap["trigger"].(map[string]any)
	require.True(t, ok, "WebhookEndpointCreatedResponse.trigger must serialize as an object")
	for _, forbidden := range []string{
		"initiatorPrincipalKind", "initiatorPrincipalId",
		"authorityCeiling", "fixture", "actionPayload", "secret",
	} {
		assert.NotContains(t, nestedTrMap, forbidden, "nested TriggerResponse must not expose %q", forbidden)
	}

	trResp := BuildTriggerResponse(nil, store.Trigger{
		ID:             "tr-1",
		ProjectID:      "proj-1",
		Name:           "notify-lead",
		Status:         store.TriggerStatusActive,
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       "ep-1",
		MatchTypes:     []string{"webhook.received"},
		MatchDialect:   "cel",
		ActionType:     "message",
		ActionPayload:  `{"agentId":"ag-1","agentName":"lead","message":"hi","wake":true}`,
		SubjectDialect: "cel",
		SubjectMode:    store.TriggerSubjectModeNew,
		CreatedBy:      "user-1",
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    "user-1",
			InitiatorCredentialKind: store.InitiatorCredentialKindUAT,
			InitiatorCredentialID:   "uat-secret-id",
			AttributionVersion:      1,
			AuthorizationRevision:   3,
		},
		AuthorityCeiling: store.EffectCeiling{
			Kind:          store.EffectCeilingBounded,
			Version:       1,
			PermissionIDs: []string{"trigger.create"},
		},
		Fixture: store.FixtureProvenance{
			RootID:   "ti-secret-id",
			IssuerID: "ti-issuer-id",
		},
		CreatedAt: now,
		UpdatedAt: now,
	})
	trRaw, err := json.Marshal(trResp)
	require.NoError(t, err)
	var trMap map[string]any
	require.NoError(t, json.Unmarshal(trRaw, &trMap))
	for _, forbidden := range []string{
		"initiatorPrincipalKind", "initiatorPrincipalId",
		"initiatorCredentialKind", "initiatorCredentialId",
		"attributionVersion", "authorityCeiling",
		"initiator_principal_kind", "initiator_principal_id",
		"initiator_credential_kind", "initiator_credential_id",
		"authority_ceiling",
		"fixture", "rootId", "issuerId",
		"fixtureRooted", "fixtureTestIdentityId",
		"fixture_rooted", "fixture_test_identity_id",
		"actionPayload", "action_payload",
	} {
		assert.NotContains(t, trMap, forbidden, "TriggerResponse must not expose %q", forbidden)
	}
	assert.Equal(t, float64(3), trMap["authorizationRevision"])
	matchMap, ok := trMap["match"].(map[string]any)
	require.True(t, ok, "TriggerResponse.match must serialize as an object")
	assert.Equal(t, []any{}, matchMap["rules"], "0-element TriggerResponse.match.rules must serialize as []")
	assert.NotContains(t, matchMap, "dialect", "0-element TriggerResponse.match must not mirror dialect")
	assert.NotContains(t, matchMap, "expr", "0-element TriggerResponse.match must not mirror expr")
	assert.NotContains(t, matchMap, "rulesBroken", "healthy TriggerResponse.match must omit rulesBroken")

	corruptRaw, err := json.Marshal(BuildTriggerResponse(nil, store.Trigger{
		ID:                "tr-corrupt",
		ProjectID:         "proj-1",
		Name:              "corrupt-rule",
		Status:            store.TriggerStatusPaused,
		SourceKind:        store.TriggerSourceKindWebhook,
		SourceID:          "ep-1",
		MatchTypes:        []string{"webhook.received"},
		MatchRule:         "legacy-must-not-leak",
		MatchRulesCorrupt: true,
		ActionType:        "message",
	}))
	require.NoError(t, err)
	assert.NotContains(t, string(corruptRaw), "legacy-must-not-leak")
	var corruptMap map[string]any
	require.NoError(t, json.Unmarshal(corruptRaw, &corruptMap))
	corruptMatch := corruptMap["match"].(map[string]any)
	assert.Equal(t, []any{}, corruptMatch["rules"])
	assert.Equal(t, true, corruptMatch["rulesBroken"])
	assert.NotContains(t, corruptMatch, "dialect")
	assert.NotContains(t, corruptMatch, "expr")

	oneRuleRaw, err := json.Marshal(BuildTriggerResponse(nil, store.Trigger{
		ID:         "tr-one",
		ProjectID:  "proj-1",
		Name:       "one-rule",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		MatchTypes: []string{"webhook.received"},
		MatchRules: []store.TriggerMatchRule{{Dialect: "cel", Expr: "event.type == 'webhook.received'"}},
		ActionType: "message",
	}))
	require.NoError(t, err)
	var oneRuleMap map[string]any
	require.NoError(t, json.Unmarshal(oneRuleRaw, &oneRuleMap))
	oneMatch := oneRuleMap["match"].(map[string]any)
	assert.Len(t, oneMatch["rules"], 1)
	assert.Equal(t, "cel", oneMatch["dialect"])
	assert.Equal(t, "event.type == 'webhook.received'", oneMatch["expr"])

	twoRuleRaw, err := json.Marshal(BuildTriggerResponse(nil, store.Trigger{
		ID:         "tr-two",
		ProjectID:  "proj-1",
		Name:       "two-rule",
		Status:     store.TriggerStatusActive,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   "ep-1",
		MatchTypes: []string{"webhook.received"},
		MatchRules: []store.TriggerMatchRule{
			{Dialect: "cel", Expr: "true"},
			{Dialect: "cel", Expr: "has(event.payload.pr)"},
		},
		ActionType: "message",
	}))
	require.NoError(t, err)
	var twoRuleMap map[string]any
	require.NoError(t, json.Unmarshal(twoRuleRaw, &twoRuleMap))
	twoMatch := twoRuleMap["match"].(map[string]any)
	assert.Len(t, twoMatch["rules"], 2)
	assert.NotContains(t, twoMatch, "dialect", "multi-element TriggerResponse.match must not mirror dialect")
	assert.NotContains(t, twoMatch, "expr", "multi-element TriggerResponse.match must not mirror expr")

	fireResp := BuildTriggerFireResponse(store.TriggerFire{
		ID:             "fire-1",
		TriggerID:      "tr-1",
		EventID:        "evt-1",
		ProjectID:      "proj-1",
		ActionType:     "message",
		Status:         store.TriggerFireStatusFired,
		MatchedThrough: "2/2",
		DecidedDialect: "cel",
		RuleTrace:      `{"elements":[{"i":1,"dialect":"cel","class":"matched","duration_ms":1,"expr":"must-not-pass-through"}],"unexecuted":[3],"raw_payload":"must-not-pass-through"}`,
		CreatedAt:      now,
		StartedAt:      now,
		LeaseUntil:     now.Add(time.Minute),
		ResultRef:      "msg-1",
	})
	fireRaw, err := json.Marshal(fireResp)
	require.NoError(t, err)
	assert.NotContains(t, string(fireRaw), "must-not-pass-through", "TriggerFireResponse must strip unknown JSON keys in ruleTrace")
	var fireMap map[string]any
	require.NoError(t, json.Unmarshal(fireRaw, &fireMap))
	for _, forbidden := range []string{"leaseUntil", "lease_until", "executorKind", "executorId", "raw_payload", "expr"} {
		assert.NotContains(t, fireMap, forbidden, "TriggerFireResponse must not expose %q", forbidden)
	}
	assert.Equal(t, "2/2", fireMap["matchedThrough"])
	assert.Equal(t, "cel", fireMap["decidedDialect"])
	require.Contains(t, fireMap, "ruleTrace")

	evtSummary := BuildTriggerEventSummaryResponse(store.TriggerEvent{
		ID:           "evt-1",
		ProjectID:    "proj-1",
		SourceKind:   store.TriggerSourceKindWebhook,
		SourceID:     "ep-1",
		Type:         "webhook.received",
		Subject:      "webhook:ep-1",
		DedupKey:     "d-1",
		OccurredAt:   now,
		ReceivedAt:   now,
		Attributes:   map[string]string{"endpoint_name": "deploy-hook"},
		Headers:      map[string]string{"Content-Type": "application/json"},
		Payload:      `{"secret_body":true}`,
		PayloadBytes: 20,
		Status:       store.TriggerEventStatusProcessed,
		CreatedAt:    now,
	})
	evtSummaryRaw, err := json.Marshal(evtSummary)
	require.NoError(t, err)
	var evtSummaryMap map[string]any
	require.NoError(t, json.Unmarshal(evtSummaryRaw, &evtSummaryMap))
	for _, forbidden := range []string{"payload", "headers", "lists"} {
		assert.NotContains(t, evtSummaryMap, forbidden, "TriggerEventSummaryResponse must not expose %q when omitted", forbidden)
	}

	evtWithLists := BuildTriggerEventDetailResponse(store.TriggerEvent{
		ID:         "evt-gh-1",
		ProjectID:  "proj-1",
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "12345",
		Type:       "github.pull_request.opened",
		Subject:    "github:acme/widgets#7",
		DedupKey:   "72d3162e-cc78-11e3-81ab-4c9367dc0958/proj-1",
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{"provider": "github", "repo": "acme/widgets"},
		Lists:      map[string][]string{"labels": {"bug", "urgent"}},
		Headers:    map[string]string{"X-GitHub-Event": "pull_request"},
		Payload:    `{"action":"opened"}`,
		Status:     store.TriggerEventStatusPending,
		CreatedAt:  now,
	})
	assert.Equal(t, map[string][]string{"labels": {"bug", "urgent"}}, evtWithLists.Lists)
}
