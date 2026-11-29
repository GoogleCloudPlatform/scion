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
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestProviderFireAction_TargetProvenanceFromStoredRows enforces carry #7:
// providerFireAction builds source.Target strictly from stored store.Project
// rows, never from event/request input (even if Event.SourceID or attributes
// carry a different installation ID).
func TestProviderFireAction_TargetProvenanceFromStoredRows(t *testing.T) {
	f, gh, proj, _, instID := setupGitHubCommentFixture(t)
	ctx := context.Background()

	var capturedTarget source.Target
	baseMinter := f.srv.GitHubSourceIdentityMinter()
	wrappedAction := f.srv.newGitHubCommentFireAction()
	wrappedAction.minter = func() source.IdentityMinter {
		return &capturingIdentityMinter{
			inner: baseMinter,
			onMint: func(target source.Target) {
				capturedTarget = target
			},
		}
	}
	f.srv.RegisterAction(wrappedAction)

	createRec := f.doTrigger(t, f.memberAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "gh-comment-target-prov",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
		Match:  &TriggerMatchSpec{Types: []string{"github.issue_comment.created"}},
		Action: TriggerActionSpec{
			Type:   store.TriggerActionGitHubComment,
			Body:   "hello from stored target",
			Target: "event",
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var trResp TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &trResp))

	trRow, err := f.store.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)

	// Spoof Event.SourceID to a completely different installation ID; Target
	// passed to IdentityMinter must still come from the stored project row.
	req := hubfire.FireRequest{
		ProjectID: proj.ID,
		Authority: hubfire.RecordedAuthority{
			Attribution:    trRow.InitiatorAttribution,
			Ceiling:        trRow.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   trRow.ID,
			FireID:         "fire-prov-1",
		},
		ActionType: store.TriggerActionGitHubComment,
		Payload:    firstTriggerAction(*trRow).Payload,
		Event: &hubfire.FireEvent{
			ID:         uuid.NewString(),
			ProjectID:  proj.ID,
			SourceKind: store.TriggerSourceKindGitHub,
			SourceID:   "999999999", // spoofed request/event installation ID
			Type:       "github.issue_comment.created",
			Subject:    "acme/widgets#42",
			OccurredAt: time.Now().UTC(),
			ReceivedAt: time.Now().UTC(),
			Attributes: map[string]string{
				"repo":       "acme/widgets",
				"repo_owner": "acme",
				"repo_name":  "widgets",
				"number":     "42",
				"sender":     "alice",
			},
			Trigger: &hubfire.FireTriggerRef{ID: trRow.ID, Name: trRow.Name},
		},
		FireAt:   time.Now().UTC(),
		Attempts: 1,
	}

	out := f.srv.fireAction(ctx, req)
	require.Equal(t, hubfire.FireStatusFired, out.Status, out.Error)
	assert.Equal(t, proj.ID, capturedTarget.ProjectID)
	assert.Equal(t, strconv.FormatInt(instID, 10), capturedTarget.InstallationID,
		"Target.InstallationID must come from stored project row, never spoofed Event.SourceID")
	assert.NotEqual(t, "999999999", capturedTarget.InstallationID)
	assert.Len(t, gh.snapshotComments(), 1)
}

type capturingIdentityMinter struct {
	inner  source.IdentityMinter
	onMint func(source.Target)
}

func (c *capturingIdentityMinter) Mint(ctx context.Context, t source.Target, scope source.CredentialScope) (source.Credential, error) {
	if c.onMint != nil {
		c.onMint(t)
	}
	return c.inner.Mint(ctx, t, scope)
}

// TestDispatchAgentAckComment_AfterRecordDispatcherAndLeaseLoss verifies M4.3
// D-M4-1: the ack post leaves dispatchAgentAction.Fire and runs via
// FireOutcome.AfterRecord after trigger.Dispatcher records the fired row,
// uses marker `<!-- scion fire:<FireID>:ack -->`, leaves the fire `fired` on
// ack failure, posts at most once across duplicate/lease-loss deliveries, and
// emits provider_action.posts ack_posted/ack_failed counters.
func TestDispatchAgentAckComment_AfterRecordDispatcherAndLeaseLoss(t *testing.T) {
	f, gh, _, proj := setupAckCommentFixture(t, "ack-afterrecord")
	ctx := context.Background()
	creatorCtx := f.userAuth(t, f.sched.creator)

	// Create a dispatch_agent trigger with ackComment.
	createRec := f.doJSON(t, creatorCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", proj.ID),
		CreateTriggerRequest{
			Name:   "gh-dispatch-ack-afterrecord",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
			Match:  &TriggerMatchSpec{Types: []string{"github.issue_comment.created"}},
			Action: TriggerActionSpec{
				Type:          store.TriggerActionDispatchAgent,
				AgentName:     "pr-${event.attributes.number}-ack",
				Task:          "review PR ${event.attributes.number}",
				GithubToken:   DispatchAgentGitHubTokenInstallation,
				AckComment:    &DispatchAgentAckComment{Body: "Dispatched **${result.agent_name}** (fire ${result.fire_id})"},
				UntrustedVars: []string{"event.attributes.number"},
			},
		})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var created TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &created))

	disp, err := f.sched.srv.newTriggerDispatcher(nil)
	require.NoError(t, err)

	now := time.Now().UTC()
	instIDStr := strconv.FormatInt(*proj.GitHubInstallationID, 10)
	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   instIDStr,
		Type:       "github.issue_comment.created",
		Subject:    "acme/widgets#42",
		DedupKey:   "deliv-ack-1/" + proj.ID,
		Status:     store.TriggerEventStatusPending,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{
			"repo":       "acme/widgets",
			"repo_owner": "acme",
			"repo_name":  "widgets",
			"number":     "42",
			"sender":     "alice",
		},
	}
	require.NoError(t, f.sched.store.CreateTriggerEvent(ctx, ev))

	qp, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev.ID,
	})
	require.NoError(t, err)

	// 1. Dispatcher drains the event: fire is recorded `fired`, then AfterRecord posts ack with :ack marker.
	res := disp.HandleItem(ctx, durablequeue.Item{Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: qp, Attempts: 1}, nil)
	require.True(t, res.Done, "err=%v", res.Err)

	fires, err := f.sched.store.ListTriggerFires(ctx, store.TriggerFireFilter{
		ProjectID: proj.ID,
		TriggerID: created.ID,
		EventID:   ev.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, fires.Items, 1)
	fire := fires.Items[0]
	assert.Equal(t, store.TriggerFireStatusFired, fire.Status)
	assert.NotEmpty(t, fire.TargetAgentID)

	gh.mu.Lock()
	require.Len(t, gh.comments, 1)
	ackBody := gh.comments[0].Body
	postCount := gh.postCount
	gh.mu.Unlock()
	assert.Equal(t, 1, postCount)
	assert.True(t, strings.HasSuffix(ackBody, "<!-- scion fire:"+fire.ID+":ack -->"), "body: %s", ackBody)

	snap := f.sched.srv.TriggerSnapshotMetrics().GetSnapshot()
	assert.Equal(t, int64(1), snap.ProviderActionPosts[store.TriggerActionGitHubComment][ProviderActionPostStatusAckPosted])

	// 2. Simulated lease-loss redelivery of the same queue item after fire is already recorded `fired`:
	// dispatcher sees the terminal fire row and never re-runs AfterRecord (at-most-once).
	resRedeliver := disp.HandleItem(ctx, durablequeue.Item{Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: qp, Attempts: 2}, nil)
	require.True(t, resRedeliver.Done)
	gh.mu.Lock()
	assert.Equal(t, 1, gh.postCount, "lease-loss redelivery must not double-post ack")
	gh.mu.Unlock()

	// 3. Ack failure (project github-permissions omits issues:write) leaves fire `fired` and increments ack_failed.
	projUpdated, err := f.sched.store.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	projUpdated.GitHubPermissions = &store.GitHubTokenPermissions{Contents: "read", Metadata: "read"}
	require.NoError(t, f.sched.store.UpdateProject(ctx, projUpdated))
	f.sched.srv.githubTokenCache.invalidateProject(proj.ID)

	ev2 := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   instIDStr,
		Type:       "github.issue_comment.created",
		Subject:    "acme/widgets#43",
		DedupKey:   "deliv-ack-2/" + proj.ID,
		Status:     store.TriggerEventStatusPending,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{
			"repo":       "acme/widgets",
			"repo_owner": "acme",
			"repo_name":  "widgets",
			"number":     "43",
			"sender":     "alice",
		},
	}
	require.NoError(t, f.sched.store.CreateTriggerEvent(ctx, ev2))
	qp2, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev2.ID,
	})
	require.NoError(t, err)

	res2 := disp.HandleItem(ctx, durablequeue.Item{Kind: trigger.EventQueueKind, DedupKey: ev2.ID, Payload: qp2, Attempts: 1}, nil)
	require.True(t, res2.Done, "err=%v", res2.Err)

	fires2, err := f.sched.store.ListTriggerFires(ctx, store.TriggerFireFilter{
		ProjectID: proj.ID,
		TriggerID: created.ID,
		EventID:   ev2.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, fires2.Items, 1)
	assert.Equal(t, store.TriggerFireStatusFired, fires2.Items[0].Status, "ack failure must leave fire status fired")
	assert.Empty(t, fires2.Items[0].Error)

	gh.mu.Lock()
	assert.Equal(t, 1, gh.postCount, "refused ack must not post")
	gh.mu.Unlock()

	snap2 := f.sched.srv.TriggerSnapshotMetrics().GetSnapshot()
	assert.Equal(t, int64(1), snap2.ProviderActionPosts[store.TriggerActionGitHubComment][ProviderActionPostStatusAckFailed])
}
