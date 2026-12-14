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

package auditevent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var scimFixtureTime = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

const scimFixtureEventID = "33333333-3333-4333-8333-333333333333"

func validSCIMEnvelopeFixture(action string) EnvelopeV1 {
	event := EnvelopeV1{
		SchemaVersion: SchemaVersion,
		EventID:       scimFixtureEventID,
		OccurredAt:    scimFixtureTime,
		Family:        SCIMFamily,
		Action:        action,
		Phase:         PhaseCommit,
		Outcome:       OutcomeSucceeded,
		Severity:      SeverityInfo,
		CorrelationID: "corr-scim-1",
		Principal:     &IdentityRef{Kind: IdentityUser, ID: "admin-1"},
		Payload:       SCIMPayload{},
	}
	switch SCIMAction(action) {
	case SCIMActionAuthFailure:
		event.Phase, event.Outcome, event.Severity = PhaseDecision, OutcomeDeny, SeverityWarning
		event.Principal = nil
		event.Resource = &ResourceRef{Kind: SCIMResourceToken, ID: "tok-1", Scope: ResourceScopeSystem}
		event.Payload = SCIMPayload{FailureCode: SCIMFailureInvalidToken}
	case SCIMActionConfigUpdate:
		event.Resource = &ResourceRef{Kind: SCIMResourceConfig, ID: "scim", Scope: ResourceScopeSystem}
		event.Payload = SCIMPayload{ChangedFields: []string{"enabled"}}
	case SCIMActionTokenCreate, SCIMActionTokenRevoke, SCIMActionTokenDelete:
		event.Resource = &ResourceRef{Kind: SCIMResourceToken, ID: "tok-1", Scope: ResourceScopeSystem}
	case SCIMActionUserProvision:
		event.Resource = &ResourceRef{Kind: SCIMResourceUser, ID: "user-1", Scope: ResourceScopeSystem}
		event.Payload = SCIMPayload{Operation: string(SCIMProvisionCreate)}
	case SCIMActionUserUpdate, SCIMActionUserDeactivate:
		event.Resource = &ResourceRef{Kind: SCIMResourceUser, ID: "user-1", Scope: ResourceScopeSystem}
	case SCIMActionUserDelete:
		event.Resource = &ResourceRef{Kind: SCIMResourceUser, ID: "user-1", Scope: ResourceScopeSystem}
		event.Payload = SCIMPayload{DeleteMode: SCIMDeleteModeSafeDelete}
	case SCIMActionGroupSync:
		event.Resource = &ResourceRef{Kind: SCIMResourceGroup, ID: "group-1", Scope: ResourceScopeSystem}
		event.Payload = SCIMPayload{Operation: string(SCIMGroupSyncCreate)}
	}
	return event
}

func TestSCIMCatalogEntriesSnapshot(t *testing.T) {
	t.Parallel()

	entries := Catalog()
	require.Len(t, entries, catalogEntryCount)
	start := catalogIndex(t, entries, SCIMFamily, string(SCIMActionAuthFailure))
	var scimEntries []CatalogEntry
	for _, e := range entries[start:] {
		if e.Family == SCIMFamily {
			scimEntries = append(scimEntries, e)
		}
	}
	require.Len(t, scimEntries, 10)

	wantActions := []string{
		"auth_failure",
		"config_update",
		"token_create",
		"token_revoke",
		"token_delete",
		"user_provision",
		"user_update",
		"user_deactivate",
		"user_delete",
		"group_sync",
	}
	gotActions := make([]string, len(scimEntries))
	for i, e := range scimEntries {
		assert.Equal(t, SCIMFamily, e.Family)
		assert.Equal(t, []Destination{DestinationStructuredLog}, e.Destinations)
		gotActions[i] = e.Action
	}
	assert.Equal(t, wantActions, gotActions)
}

func TestBuildSCIMEvent_ValidAndInvalidContracts(t *testing.T) {
	t.Parallel()

	ctx := ContextWithOperation(context.Background(), AuditOperationContext{CorrelationID: "req-scim-1"})
	cred := mustCredentialRef(t, CredentialRefInput{
		Kind: CredentialSCIM,
		ID:   "tok-uuid-1",
	})

	// Auth failure without principal or resource.
	af, err := BuildSCIMEvent(ctx, SCIMEventInput{
		Action:      SCIMActionAuthFailure,
		FailureCode: SCIMFailureRevoked,
		SourceIP:    "198.51.100.5:44321",
		RequestID:   "req-scim-1",
	})
	require.NoError(t, err)
	assert.Equal(t, PhaseDecision, af.Phase)
	assert.Equal(t, OutcomeDeny, af.Outcome)
	assert.Equal(t, SeverityWarning, af.Severity)
	raw, err := Render(af)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	payload := decoded["payload"].(map[string]any)
	assert.Equal(t, "revoked", payload["failure_code"])
	assert.Equal(t, "198.51.100.5", payload["source_ip"])

	// Config update with allowlisted changed_fields.
	cu, err := BuildSCIMEvent(ctx, SCIMEventInput{
		Action:        SCIMActionConfigUpdate,
		Principal:     &IdentityRef{Kind: IdentityUser, ID: "admin-1"},
		ResourceID:    "scim",
		ChangedFields: []string{"enabled", "delete_mode"},
	})
	require.NoError(t, err)
	assert.Equal(t, PhaseCommit, cu.Phase)
	assert.Equal(t, OutcomeSucceeded, cu.Outcome)

	// User provision with SCIM credential ref.
	up, err := BuildSCIMEvent(ctx, SCIMEventInput{
		Action:             SCIMActionUserProvision,
		Principal:          &IdentityRef{Kind: IdentitySystem, ID: "scim"},
		ResourceID:         "user-1",
		Credential:         &cred,
		ProvisionOperation: SCIMProvisionCreate,
	})
	require.NoError(t, err)
	assert.Equal(t, CredentialSCIM, up.Credential.Kind())

	// Rejections:
	_, err = BuildSCIMEvent(context.Background(), SCIMEventInput{
		Action:      SCIMActionAuthFailure,
		FailureCode: SCIMFailureInvalidToken,
	})
	assert.Error(t, err, "missing operation context must fail")

	_, err = BuildSCIMEvent(ctx, SCIMEventInput{
		Action:      SCIMActionAuthFailure,
		FailureCode: SCIMFailureInvalidToken,
		Principal:   &IdentityRef{Kind: IdentityUser, ID: "u1"},
	})
	assert.Error(t, err, "auth_failure with principal must fail")

	_, err = BuildSCIMEvent(ctx, SCIMEventInput{
		Action:        SCIMActionConfigUpdate,
		Principal:     &IdentityRef{Kind: IdentityUser, ID: "admin-1"},
		ResourceID:    "scim",
		ChangedFields: []string{"bearer_token"},
	})
	assert.Error(t, err, "undeclared changed_fields entry must fail")

	_, err = BuildSCIMEvent(ctx, SCIMEventInput{
		Action:     SCIMActionTokenCreate,
		ResourceID: "tok-1",
	})
	assert.Error(t, err, "token_create without principal must fail")

	_, err = BuildSCIMEvent(ctx, SCIMEventInput{
		Action:     SCIMActionTokenCreate,
		Principal:  &IdentityRef{Kind: IdentityUser, ID: "admin-1"},
		ResourceID: "tok-1",
		DeleteMode: SCIMDeleteModeSafeDelete,
	})
	assert.Error(t, err, "delete_mode on non-user_delete action must fail")
}
