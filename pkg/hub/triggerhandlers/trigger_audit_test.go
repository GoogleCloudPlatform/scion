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
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func decodeAuthoringAuditSummary(t *testing.T, rec *store.MutationAuditRecord) TriggerAuthoringAuditSummary {
	t.Helper()
	var sum TriggerAuthoringAuditSummary
	require.NoError(t, json.Unmarshal([]byte(rec.AfterSummary), &sum))
	return sum
}

func TestTriggerAuthoringAudit_CreateProveIt(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "audit-prove-it-ep")

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "audit-prove-it-tr",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:  &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hello"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())

	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	audits, total, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: TriggerMutationTypeCreate,
		TargetType:   "trigger",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Equal(t, 1, total, "POST /triggers must emit exactly one trigger.create mutation audit")
	require.Len(t, audits, 1)
	assert.Equal(t, TriggerMutationTypeCreate, audits[0].MutationType)
	assert.Equal(t, created.ID, audits[0].TargetID)
	assert.Equal(t, "user", audits[0].ActorPrincipalKind)
	assert.Equal(t, f.owner.ID, audits[0].ActorPrincipalID)

	sum := decodeAuthoringAuditSummary(t, audits[0])
	assert.Equal(t, created.ID, sum.TriggerID)
	assert.Equal(t, f.projectID, sum.ProjectID)
	assert.Equal(t, TriggerMutationTypeCreate, sum.Kind)
	assert.Equal(t, int64(0), sum.RevisionBefore)
	assert.Equal(t, int64(1), sum.RevisionAfter)
	assert.Equal(t, "principal", sum.Actor)
	assert.False(t, sum.Reattributed)
	assert.Equal(t, store.TriggerSourceKindWebhook, sum.SourceKind)
	assert.Equal(t, ep.ID, sum.SourceID)
	assert.Equal(t, []string{store.TriggerActionMessage}, sum.ActionTypes)
	assert.Equal(t, []string{f.targetAgent.ID}, sum.TargetAgentIDs)
	assert.Contains(t, sum.ChangedFields, TriggerAuditFieldActions)
	assert.Contains(t, sum.ChangedFields, TriggerAuditFieldMatch)
	assert.Contains(t, sum.ChangedFields, TriggerAuditFieldSource)
	assert.Contains(t, sum.ChangedFields, TriggerAuditFieldName)
}

func TestTriggerAuthoringAudit_NoOpPatchAndResumeSystem(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	ep := f.seedWebhookEndpoint(t, f.ownerAuth, "audit-noop-ep")

	createRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:        "audit-noop-tr",
		Description: "initial desc",
		Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Match:       &TriggerMatchSpec{Types: []string{"webhook.received"}},
		Action:      TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hello"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	// 1. Empty PATCH {} is a no-op and emits 0 trigger.update audits.
	emptyRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{})
	require.Equal(t, http.StatusOK, emptyRec.Code, emptyRec.Body.String())
	var afterEmpty TriggerResponse
	require.NoError(t, json.Unmarshal(emptyRec.Body.Bytes(), &afterEmpty))
	assert.Equal(t, created.Revision, afterEmpty.Revision)

	// 2. Same-value metadata PATCH is also a no-op and emits 0 trigger.update audits.
	sameName := "audit-noop-tr"
	sameDesc := "initial desc"
	sameRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Name:        &sameName,
		Description: &sameDesc,
	})
	require.Equal(t, http.StatusOK, sameRec.Code, sameRec.Body.String())
	var afterSame TriggerResponse
	require.NoError(t, json.Unmarshal(sameRec.Body.Bytes(), &afterSame))
	assert.Equal(t, created.Revision, afterSame.Revision)

	updateAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: TriggerMutationTypeUpdate,
		TargetType:   "trigger",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	assert.Empty(t, updateAudits, "no-op PATCHes must emit 0 trigger.update records")

	// 3. Real metadata-only PATCH emits 1 trigger.update with reattributed=false.
	newDesc := "changed desc"
	metaRec := f.doTrigger(t, f.ownerAuth, created.ID, http.MethodPatch, UpdateTriggerRequest{
		Description: &newDesc,
	})
	require.Equal(t, http.StatusOK, metaRec.Code, metaRec.Body.String())
	updateAudits, _, err = f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: TriggerMutationTypeUpdate,
		TargetType:   "trigger",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Len(t, updateAudits, 1)
	metaSum := decodeAuthoringAuditSummary(t, updateAudits[0])
	assert.Equal(t, []string{TriggerAuditFieldDescription}, metaSum.ChangedFields)
	assert.Equal(t, created.Revision, metaSum.RevisionBefore)
	assert.Equal(t, created.Revision+1, metaSum.RevisionAfter)
	assert.False(t, metaSum.Reattributed)
	assert.Equal(t, "principal", metaSum.Actor)
	assert.NotContains(t, updateAudits[0].AfterSummary, "changed desc")

	// 4. Pause + system PR-closed resume emits trigger.resume with actor=system, reattributed=false.
	stored, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	require.NoError(t, f.svc.PauseTriggerWithReason(ctx, f.store, *stored, store.TriggerStatusReasonPRClosed))
	pausedRow, err := f.store.GetTrigger(ctx, created.ID)
	require.NoError(t, err)
	require.NoError(t, f.svc.resumePRClosedTrigger(ctx, f.store, *pausedRow))

	resumeAudits, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: TriggerMutationTypeResume,
		TargetType:   "trigger",
		TargetID:     created.ID,
	})
	require.NoError(t, err)
	require.Len(t, resumeAudits, 1)
	assert.Equal(t, "system", resumeAudits[0].ActorPrincipalKind)
	assert.Equal(t, "system", resumeAudits[0].ActorPrincipalID)
	sysSum := decodeAuthoringAuditSummary(t, resumeAudits[0])
	assert.Equal(t, TriggerMutationTypeResume, sysSum.Kind)
	assert.Equal(t, "system", sysSum.Actor)
	assert.False(t, sysSum.Reattributed)
	assert.Equal(t, pausedRow.Revision, sysSum.RevisionBefore)
	assert.Equal(t, pausedRow.Revision+1, sysSum.RevisionAfter)
	assert.Equal(t, []string{TriggerAuditFieldStatus}, sysSum.ChangedFields)
}

func TestTriggerAuthoringAudit_ExecDigestCanonical(t *testing.T) {
	argv := []string{"/bin/sh", "-c", "echo a&b<c>d"}
	tr := store.Trigger{
		ID:         "00000000-0000-0000-0000-000000000001",
		ProjectID:  "00000000-0000-0000-0000-000000000002",
		SourceKind: store.TriggerSourceKindWebhook,
		Actions: []store.TriggerAction{{
			Type:    store.TriggerActionExec,
			Payload: `{"agentId":"00000000-0000-0000-0000-000000000003","agentName":"secret-agent-name","command":["/bin/sh","-c","echo a&b<c>d"]}`,
		}},
	}
	actionTypes, targetIDs, execActions := extractTriggerAuditActionMetadata(tr)
	assert.Equal(t, []string{store.TriggerActionExec}, actionTypes)
	assert.Equal(t, []string{"00000000-0000-0000-0000-000000000003"}, targetIDs)
	require.Len(t, execActions, 1)
	assert.Equal(t, 3, execActions[0].Argc)
	assert.Equal(t, agentcontrol.ExecArgvDigest(argv), execActions[0].CommandSHA256)
}
