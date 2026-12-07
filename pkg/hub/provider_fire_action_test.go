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
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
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

type recordingFireAuditSink struct {
	mu      sync.Mutex
	records []trigger.FireAuditRecord
}

func (s *recordingFireAuditSink) RecordFire(_ context.Context, rec trigger.FireAuditRecord) {
	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()
}

func (s *recordingFireAuditSink) snapshot() []trigger.FireAuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]trigger.FireAuditRecord, len(s.records))
	copy(out, s.records)
	return out
}

// TestDispatchAgentAckComment_SlowGitHubTimesOutWithoutStarvingAuditNotifyOrSiblingAction
// defeats R1: a hanging GitHub comment POST is bounded by the AfterRecord ack
// timeout, leaves the fire recorded `fired`, does not starve the fire's audit
// or counter updates, and allows remaining matched triggers on the same event
// to fire normally.
func TestDispatchAgentAckComment_SlowGitHubTimesOutWithoutStarvingAuditNotifyOrSiblingAction(t *testing.T) {
	f, _, admin, proj := setupAckCommentFixture(t, "ack-slow-gh")
	ctx := context.Background()
	creatorCtx := f.userAuth(t, f.sched.creator)

	var appFetchCount atomic.Int32
	var tokenMintCount atomic.Int32
	var commentReqStarted atomic.Bool
	var commentCtxCanceled atomic.Bool
	unblockSlow := make(chan struct{})
	slowMux := http.NewServeMux()
	slowMux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		appFetchCount.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          778899,
			"slug":        "scion-bot",
			"name":        "Scion Bot",
			"permissions": map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "metadata": "read"},
		})
	})
	slowMux.HandleFunc("/app/installations/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens") {
			tokenMintCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":       "ghs_slow_ack_tok",
				"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				"permissions": map[string]string{"issues": "write", "metadata": "read", "contents": "read"},
			})
			return
		}
		http.NotFound(w, r)
	})
	slowMux.HandleFunc("/repos/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments") {
			_, _ = io.Copy(io.Discard, r.Body)
			commentReqStarted.Store(true)
			select {
			case <-r.Context().Done():
				commentCtxCanceled.Store(true)
			case <-unblockSlow:
			}
			return
		}
		http.NotFound(w, r)
	})
	slowGH := httptest.NewServer(slowMux)
	t.Cleanup(func() {
		close(unblockSlow)
		slowGH.CloseClientConnections()
		slowGH.Close()
	})

	f.sched.srv.mu.Lock()
	f.sched.srv.config.GitHubAppConfig.APIBaseURL = slowGH.URL
	f.sched.srv.mu.Unlock()
	f.sched.srv.githubTokenCache.invalidateProject(proj.ID)

	// Re-pin project remote to slowGH host so githubOwnerRepo accepts it.
	projReload, err := f.sched.store.GetProject(ctx, proj.ID)
	require.NoError(t, err)
	remote := "https://" + strings.TrimPrefix(slowGH.URL, "http://") + "/acme/widgets"
	projReload.GitRemote = remote
	require.NoError(t, f.sched.store.UpdateProject(ctx, projReload))
	setAdminBinding(t, f.sched.store, projReload, *projReload.GitHubInstallationID, util.NormalizeGitRemote(remote), admin.ID)
	f.sched.srv.invalidateGitHubAssociation(proj.ID)

	// Pre-warm the lazy GitHub App identity (GET /app) and installation token
	// cache before tightening ackCommentTimeout so the 150ms budget exercises
	// only the slow comment POST path and cannot flake under CI CPU load
	// (ptone/scion#10461).
	warmTarget, err := githubTargetFromStoredProject(projReload)
	require.NoError(t, err)
	_, err = f.sched.srv.GitHubSourceIdentityMinter().Mint(ctx, warmTarget, source.CredentialScope{
		Permissions: map[string]string{
			"issues":   "write",
			"metadata": "read",
		},
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), appFetchCount.Load(), "expected pre-warm to populate GitHub App identity cache")
	require.Equal(t, int32(1), tokenMintCount.Load(), "expected pre-warm to populate installation token cache")

	// Set a tight ack timeout so the test proves the AfterRecord bound quickly.
	f.sched.srv.triggers.mu.Lock()
	f.sched.srv.triggers.ackCommentTimeout = 150 * time.Millisecond
	f.sched.srv.triggers.mu.Unlock()

	// Trigger 1: dispatch_agent with ackComment.
	rec1 := f.doJSON(t, creatorCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", proj.ID),
		CreateTriggerRequest{
			Name:   "gh-slow-ack-1",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
			Match:  &TriggerMatchSpec{Types: []string{"github.issue_comment.created"}},
			Action: TriggerActionSpec{
				Type:          store.TriggerActionDispatchAgent,
				AgentName:     "pr-${event.attributes.number}-slow1",
				Task:          "review PR ${event.attributes.number}",
				NoAuth:        true,
				AckComment:    &DispatchAgentAckComment{Body: "Ack ${result.agent_name}"},
				UntrustedVars: []string{"event.attributes.number"},
			},
		})
	require.Equal(t, http.StatusCreated, rec1.Code, rec1.Body.String())
	var tr1 TriggerResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &tr1))

	// Trigger 2: sibling dispatch_agent without ackComment on the same event.
	rec2 := f.doJSON(t, creatorCtx, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/triggers", proj.ID),
		CreateTriggerRequest{
			Name:   "gh-slow-ack-sibling-2",
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
			Match:  &TriggerMatchSpec{Types: []string{"github.issue_comment.created"}},
			Action: TriggerActionSpec{
				Type:          store.TriggerActionDispatchAgent,
				AgentName:     "pr-${event.attributes.number}-sib2",
				Task:          "sibling PR ${event.attributes.number}",
				NoAuth:        true,
				UntrustedVars: []string{"event.attributes.number"},
			},
		})
	require.Equal(t, http.StatusCreated, rec2.Code, rec2.Body.String())
	var tr2 TriggerResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &tr2))

	auditSink := &recordingFireAuditSink{}
	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Store:         f.sched.store,
		Core:          serverTriggerCore{srv: f.sched.srv},
		Storage:       f.sched.srv.GetStorage,
		SubjectClaims: trigger.NewSubjectClaims(f.sched.store, f.sched.store, nil).WithMetrics(serverTriggerMetrics{srv: f.sched.srv}),
		Rules:         f.sched.srv.TriggerRules(),
		FireAudit:     auditSink,
		Metrics:       serverTriggerMetrics{srv: f.sched.srv},
	})
	require.NoError(t, err)

	now := time.Now().UTC()
	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   strconv.FormatInt(*proj.GitHubInstallationID, 10),
		Type:       "github.issue_comment.created",
		Subject:    "acme/widgets#77",
		DedupKey:   "deliv-slow-ack/" + proj.ID,
		Status:     store.TriggerEventStatusPending,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{
			"repo":       "acme/widgets",
			"repo_owner": "acme",
			"repo_name":  "widgets",
			"number":     "77",
			"sender":     "alice",
		},
	}
	require.NoError(t, f.sched.store.CreateTriggerEvent(ctx, ev))
	qp, err := json.Marshal(trigger.EventQueuePayload{
		Version: trigger.EventQueuePayloadVersion,
		EventID: ev.ID,
	})
	require.NoError(t, err)

	start := time.Now()
	res := disp.HandleItem(ctx, durablequeue.Item{Kind: trigger.EventQueueKind, DedupKey: ev.ID, Payload: qp, Attempts: 1}, nil)
	elapsed := time.Since(start)
	require.True(t, res.Done, "err=%v", res.Err)
	assert.Less(t, elapsed, 5*time.Second, "slow GitHub ack must be bounded by ackCommentTimeout")
	assert.Equal(t, int32(1), appFetchCount.Load(), "expected ack path to hit cached GitHub App identity without extra GET /app")
	assert.Equal(t, int32(1), tokenMintCount.Load(), "expected ack path to hit cached installation token without extra mint")
	assert.True(t, commentReqStarted.Load(), "expected ack POST request to be attempted")
	assert.Eventually(t, commentCtxCanceled.Load, 2*time.Second, 10*time.Millisecond, "expected ack POST context to be canceled by timeout")

	// Both triggers must be recorded fired.
	for _, tid := range []string{tr1.ID, tr2.ID} {
		fires, lErr := f.sched.store.ListTriggerFires(ctx, store.TriggerFireFilter{
			ProjectID: proj.ID,
			TriggerID: tid,
			EventID:   ev.ID,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, lErr)
		require.Len(t, fires.Items, 1, "expected 1 fire for trigger %s", tid)
		assert.Equal(t, store.TriggerFireStatusFired, fires.Items[0].Status)
	}

	// Fire audit records must be emitted for both fires.
	audits := auditSink.snapshot()
	auditedTriggers := make(map[string]string, len(audits))
	for _, rec := range audits {
		auditedTriggers[rec.TriggerID] = rec.Status
	}
	assert.Equal(t, store.TriggerFireStatusFired, auditedTriggers[tr1.ID])
	assert.Equal(t, store.TriggerFireStatusFired, auditedTriggers[tr2.ID])

	// Ack failure counter incremented.
	snap := f.sched.srv.TriggerSnapshotMetrics().GetSnapshot()
	assert.Equal(t, int64(1), snap.ProviderActionPosts[store.TriggerActionGitHubComment][ProviderActionPostStatusAckFailed])
}

// TestProviderFireAction_InvalidEventTargetDoesNotSpendRateBucket proves that
// events missing required target attributes fail before consuming the
// per-project comment rate-limit bucket.
func TestProviderFireAction_InvalidEventTargetDoesNotSpendRateBucket(t *testing.T) {
	f, gh, proj, _, instID := setupGitHubCommentFixture(t)
	ctx := context.Background()

	createRec := f.doTrigger(t, f.memberAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "gh-comment-rate-order",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
		Match:  &TriggerMatchSpec{Types: []string{"github.issue_comment.created"}},
		Action: TriggerActionSpec{
			Type:   store.TriggerActionGitHubComment,
			Body:   "hello rate order",
			Target: "event",
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var trResp TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &trResp))
	trRow, err := f.store.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)

	fixedNow := time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC)
	f.srv.githubCommentLimiter = githubCommentRateLimiter{now: func() time.Time { return fixedNow }}

	mkReq := func(fireID string, attrs map[string]string) hubfire.FireRequest {
		return hubfire.FireRequest{
			ProjectID: proj.ID,
			Authority: hubfire.RecordedAuthority{
				Attribution:    trRow.InitiatorAttribution,
				Ceiling:        trRow.AuthorityCeiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   trRow.ID,
				FireID:         fireID,
			},
			ActionType: store.TriggerActionGitHubComment,
			Payload:    firstTriggerAction(*trRow).Payload,
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  proj.ID,
				SourceKind: store.TriggerSourceKindGitHub,
				SourceID:   strconv.FormatInt(instID, 10),
				Type:       "github.issue_comment.created",
				Subject:    "acme/widgets#42",
				OccurredAt: fixedNow,
				ReceivedAt: fixedNow,
				Attributes: attrs,
				Trigger:    &hubfire.FireTriggerRef{ID: trRow.ID, Name: trRow.Name},
			},
			FireAt:   fixedNow,
			Attempts: 1,
		}
	}

	// Fire 6 invalid-target events (missing issue number) against burst-5 bucket.
	for i := 0; i < 6; i++ {
		out := f.srv.fireAction(ctx, mkReq(fmt.Sprintf("bad-target-%d", i), map[string]string{
			"repo": "acme/widgets",
		}))
		require.Equal(t, hubfire.FireStatusFailed, out.Status)
		assert.Equal(t, "github comment failed", out.Error)
	}

	// All 5 burst tokens must still be available for valid-target events.
	for i := 0; i < 5; i++ {
		out := f.srv.fireAction(ctx, mkReq(fmt.Sprintf("good-target-%d", i), map[string]string{
			"repo":   "acme/widgets",
			"number": "42",
		}))
		require.Equal(t, hubfire.FireStatusFired, out.Status, "valid fire %d err=%s", i, out.Error)
	}
	assert.Len(t, gh.snapshotComments(), 5)
}

// TestProviderFireAction_IsolatedAuthzGuards pins each authorization layer in
// providerFireAction independently so mutating any single guard fails its own
// subtest (O5 & O6):
//  1. frozen ceiling alone (live user has github_trigger.comment, ceiling omits it)
//  2. agent principal refusal alone (agent ceiling explicitly grants github_trigger.comment)
//  3. fireStanding alone (live user has permission & ceiling, but user is suspended)
//  4. Preauthorize own-App bot refusal alone (direct fireAction bypassing dispatcher)
func TestProviderFireAction_IsolatedAuthzGuards(t *testing.T) {
	f, gh, proj, _, instID := setupGitHubCommentFixture(t)
	ctx := context.Background()

	createRec := f.doTrigger(t, f.memberAuth, "", http.MethodPost, CreateTriggerRequest{
		Name:   "gh-comment-isolated-authz",
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindGitHub, ID: ""},
		Match:  &TriggerMatchSpec{Types: []string{"github.issue_comment.created"}},
		Action: TriggerActionSpec{
			Type:   store.TriggerActionGitHubComment,
			Body:   "isolated guard body",
			Target: "event",
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	var trResp TriggerResponse
	require.NoError(t, json.Unmarshal(createRec.Body.Bytes(), &trResp))
	trRow, err := f.store.GetTrigger(ctx, trResp.ID)
	require.NoError(t, err)

	baseReq := func(fireID string, attrs map[string]string) hubfire.FireRequest {
		return hubfire.FireRequest{
			ProjectID: proj.ID,
			Authority: hubfire.RecordedAuthority{
				Attribution:    trRow.InitiatorAttribution,
				Ceiling:        trRow.AuthorityCeiling,
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   trRow.ID,
				FireID:         fireID,
			},
			ActionType: store.TriggerActionGitHubComment,
			Payload:    firstTriggerAction(*trRow).Payload,
			Event: &hubfire.FireEvent{
				ID:         uuid.NewString(),
				ProjectID:  proj.ID,
				SourceKind: store.TriggerSourceKindGitHub,
				SourceID:   strconv.FormatInt(instID, 10),
				Type:       "github.issue_comment.created",
				Subject:    "acme/widgets#42",
				OccurredAt: time.Now().UTC(),
				ReceivedAt: time.Now().UTC(),
				Attributes: attrs,
				Trigger:    &hubfire.FireTriggerRef{ID: trRow.ID, Name: trRow.Name},
			},
			FireAt:   time.Now().UTC(),
			Attempts: 1,
		}
	}
	normalAttrs := map[string]string{
		"repo":   "acme/widgets",
		"number": "42",
		"sender": "alice",
	}

	t.Run("frozen_ceiling_alone", func(t *testing.T) {
		before := len(gh.snapshotComments())
		// Create a live UAT whose own scopes and ceiling allow github_trigger.comment
		// so resolveRecordedAuthority and live authzService.Decide both ALLOW,
		// while the fire's frozen Authority.Ceiling omits github_trigger.comment.
		uatExp := time.Now().UTC().Add(time.Hour)
		uat := &store.UserAccessToken{
			ID:                   uuid.NewString(),
			UserID:               f.member.ID,
			ProjectID:            proj.ID,
			Name:                 "iso-ceiling-uat",
			Prefix:               "scion_pat_iso",
			KeyHash:              "hash-" + uuid.NewString(),
			Scopes:               []string{"github_trigger:comment", "project:read"},
			BoundaryKind:         "project",
			CeilingVersion:       permissions.CeilingVersionV1,
			CeilingPermissionIDs: []string{githubTriggerCommentPermission, "project.read"},
			ExpiresAt:            &uatExp,
		}
		require.NoError(t, f.store.CreateUserAccessToken(ctx, uat))

		req := baseReq("fire-iso-ceiling", normalAttrs)
		req.Authority.Attribution.InitiatorCredentialKind = store.InitiatorCredentialKindUAT
		req.Authority.Attribution.InitiatorCredentialID = uat.ID
		req.Authority.Ceiling = store.EffectCeiling{
			Kind:              store.EffectCeilingBounded,
			Version:           permissions.CeilingVersionV1,
			PermissionIDs:     []string{"project.read"},
			BoundaryKind:      "project",
			BoundaryProjectID: proj.ID,
		}
		out := f.srv.fireAction(ctx, req)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status)
		assert.Equal(t, "github.comment refused", out.Error)
		assert.Len(t, gh.snapshotComments(), before)
	})

	t.Run("agent_principal_alone", func(t *testing.T) {
		before := len(gh.snapshotComments())
		req := baseReq("fire-iso-agent", normalAttrs)
		req.Authority.Attribution = store.InitiatorAttribution{
			AttributionVersion:      1,
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    f.agentA.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			InitiatorCredentialID:   f.agentA.ID,
			AuthorizationRevision:   1,
		}
		// Explicitly include github_trigger.comment in ceiling so the ceiling
		// check passes and only the agent-principal refusal stops the fire.
		req.Authority.Ceiling = store.EffectCeiling{
			Kind:              store.EffectCeilingBounded,
			Version:           permissions.CeilingVersionV1,
			PermissionIDs:     []string{githubTriggerCommentPermission},
			BoundaryKind:      "project",
			BoundaryProjectID: proj.ID,
		}
		out := f.srv.fireAction(ctx, req)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status)
		assert.Equal(t, "github.comment refused", out.Error)
		assert.Len(t, gh.snapshotComments(), before)
	})

	t.Run("preauthorize_own_app_bot_refusal_alone", func(t *testing.T) {
		before := len(gh.snapshotComments())
		// Direct fireAction bypasses trigger.Dispatcher's PreFireRefuser,
		// isolating providerFireAction.Preauthorize's own-App guard.
		req := baseReq("fire-iso-ownapp", map[string]string{
			"repo":        "acme/widgets",
			"number":      "42",
			"sender":      "scion-bot[bot]",
			"sender_type": "Bot",
		})
		out := f.srv.fireAction(ctx, req)
		assert.Equal(t, hubfire.FireStatusRefused, out.Status)
		assert.Equal(t, "github own app event", out.Error)
		assert.Len(t, gh.snapshotComments(), before)
	})

	t.Run("fire_standing_alone", func(t *testing.T) {
		// Isolate providerFireAction.Authorize's s.fireStanding(ctx, auth, nil)
		// check directly: user principal has unrestricted ceiling and live
		// github_trigger.comment permission, but the recorded historyCreator
		// agent is suspended (fails agentStanding).
		heldAgent := &store.Agent{
			ID:        uuid.NewString(),
			Slug:      "deleted-author-agent",
			Name:      "deleted-author-agent",
			ProjectID: proj.ID,
			OwnerID:   f.owner.ID,
			Phase:     "stopped",
			DeletedAt: time.Now().UTC(),
		}
		require.NoError(t, f.store.CreateAgent(ctx, heldAgent))

		req := baseReq("fire-iso-standing", normalAttrs)
		auth := FireAuthority{
			ProjectID:      proj.ID,
			PrincipalKind:  store.DelegationPrincipalUser,
			PrincipalID:    f.member.ID,
			Ceiling:        store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
			Recorded:       req.Authority,
			historyCreator: heldAgent.ID,
		}
		userIdent := NewAuthenticatedUser(f.member.ID, f.member.Email, f.member.DisplayName, f.member.Role, "api")
		action := f.srv.newGitHubCommentFireAction()
		authorized, refusal, err := action.Authorize(ctx, req, auth, userIdent)
		require.NoError(t, err)
		assert.Nil(t, authorized)
		require.NotNil(t, refusal, "fireStanding must refuse when authoring agent is suspended")
		assert.Equal(t, "github.comment refused", refusal.Reason)
	})
}

type unregisteredPreFireProviderAction struct {
	kind string
}

func (a unregisteredPreFireProviderAction) Kind() string { return a.kind }
func (a unregisteredPreFireProviderAction) Validate(context.Context, source.ActionValidateRequest) (string, error) {
	return "", nil
}
func (a unregisteredPreFireProviderAction) Fire(context.Context, source.ActionFireRequest) (source.ActionFireResult, error) {
	return source.ActionFireResult{}, nil
}

// TestProviderFireAction_PreauthorizeFailsClosedWhenPreFireGuardPolicyUnregistered
// defeats Security L1: when a providerFireAction requires pre-fire guards
// (subjectToPreFireGuards=true) but its action kind is not registered in
// trigger.ActionSubjectToPreFireGuards, Preauthorize must fail closed.
func TestProviderFireAction_PreauthorizeFailsClosedWhenPreFireGuardPolicyUnregistered(t *testing.T) {
	f, _, proj, _, _ := setupGitHubCommentFixture(t)
	ctx := context.Background()

	const kind = "test.unregistered_prefire_guard"
	require.False(t, trigger.ActionSubjectToPreFireGuards(store.TriggerAction{Type: kind}), "precondition: kind must not be registered")

	action := &providerFireAction{
		srv:                    f.srv,
		action:                 unregisteredPreFireProviderAction{kind: kind},
		subjectToPreFireGuards: true,
	}
	req := hubfire.FireRequest{
		ProjectID:  proj.ID,
		ActionType: kind,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   "trig-unreg",
			FireID:         "fire-unreg",
		},
		Event: &hubfire.FireEvent{
			ID:         "ev-unreg",
			ProjectID:  proj.ID,
			SourceKind: store.TriggerSourceKindGitHub,
			Type:       "github.issue_comment.created",
			Attributes: map[string]string{
				"repo":   "acme/widgets",
				"number": "42",
				"sender": "alice",
			},
		},
	}

	refusal, err := action.Preauthorize(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, refusal, "Preauthorize must fail closed when subjectToPreFireGuards is set but policy is unregistered")
	assert.Equal(t, kind+" refused", refusal.Reason)
}
