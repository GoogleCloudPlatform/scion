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
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupRuleProposalRevisionFixtureWithHook(t *testing.T) (*ruleProposalTestFixture, *hubstorefakes.HookStore, *storeFaultSwitch) {
	t.Helper()
	srv, rawStore, hs, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{Store: inner, Fault: f}
	})
	f := setupRuleProposalTestFixtureOnServer(t, srv, rawStore)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	return f, hs, fault
}

func createProposalTargetTrigger(t *testing.T, f *ruleProposalTestFixture, epID, name string) *store.Trigger {
	t.Helper()
	// Temporarily turn off hub.rule_proposals so agentA can create a non-keep_direct
	// trigger (targeting agentB) directly, then re-enable so mutations propose.
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, false)
	rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers",
		CreateTriggerRequest{
			Name:        name,
			Description: "initial desc",
			Source:      TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: epID},
			Match:       &TriggerMatchSpec{Types: []string{"webhook.received"}},
			Action:      TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.agentB.ID, Message: "hi"},
		})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)

	tr, err := f.store.GetTriggerByName(context.Background(), f.projectID, name)
	require.NoError(t, err)
	return tr
}

func decodeHubErrorResponse(t *testing.T, body []byte) (code, message string) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &env), "error body: %s", string(body))
	return env.Error.Code, env.Error.Message
}

// TestRuleProposals_RevisionBinding_SubmissionAndEnvelope verifies that
// submitting an existing-target proposal binds BaseRevision and envelope
// base.revision to Trigger.Revision (not AuthorizationRevision) and drops
// authorization_revision from the envelope base (kills mutant (d)).
func TestRuleProposals_RevisionBinding_SubmissionAndEnvelope(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "rev-sub-ep")
	tr := createProposalTargetTrigger(t, f, epID, "rev-sub-trig")
	require.Equal(t, int64(1), tr.Revision)
	require.Equal(t, 1, tr.AuthorizationRevision)

	// Name-only edit bumps Revision (1 -> 2) while AuthorizationRevision stays 1.
	renamed := "rev-sub-trig-renamed"
	patchRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
		UpdateTriggerRequest{Name: &renamed})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())

	afterPatch, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), afterPatch.Revision)
	require.Equal(t, 1, afterPatch.AuthorizationRevision)

	// Submit update, pause, and delete proposals and inspect stored BaseRevision & envelope JSON.
	newDesc := "proposed desc"
	cases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"update", http.MethodPatch, "/api/v1/projects/" + f.projectID + "/triggers/" + tr.ID, UpdateTriggerRequest{Description: &newDesc}},
		{"pause", http.MethodPost, "/api/v1/projects/" + f.projectID + "/triggers/" + tr.ID + "/pause", nil},
		{"delete", http.MethodDelete, "/api/v1/projects/" + f.projectID + "/triggers/" + tr.ID, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := oracleProposalRequest(t, f.srv, f.agentAAuth, tc.method, tc.path, tc.body)
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

			var subResp RuleProposalSubmitResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &subResp))
			require.NotNil(t, subResp.Proposal.BaseRevision)
			assert.Equal(t, int64(2), *subResp.Proposal.BaseRevision, "BaseRevision must record Trigger.Revision (2), not AuthorizationRevision (1)")

			stored, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.BaseRevision)
			assert.Equal(t, int64(2), *stored.BaseRevision)

			var rawEnv struct {
				Base map[string]any `json:"base"`
			}
			require.NoError(t, json.Unmarshal([]byte(stored.Content), &rawEnv))
			require.NotNil(t, rawEnv.Base)
			assert.Equal(t, float64(2), rawEnv.Base["revision"], "envelope base.revision must equal Trigger.Revision")
			assert.NotEmpty(t, rawEnv.Base["target_digest"])
			_, hasAuthzRev := rawEnv.Base["authorization_revision"]
			assert.False(t, hasAuthzRev, "envelope base must not contain authorization_revision")
		})
	}
}

// TestRuleProposals_RevisionBinding_HappyPathsBumpOnce verifies that approving
// update, pause, resume (enable), and delete proposals with an unchanged
// revision applies cleanly, bumps Revision by exactly 1, and passes
// expectedRevision == *prop.BaseRevision (not 0) to the store CAS method
// (kills mutant (b)).
func TestRuleProposals_RevisionBinding_HappyPathsBumpOnce(t *testing.T) {
	f, hs, fault := setupRuleProposalRevisionFixtureWithHook(t)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "rev-happy-ep")
	tr := createProposalTargetTrigger(t, f, epID, "rev-happy-trig")

	// Name-only edit so Revision=2 != AuthorizationRevision=1.
	renamed := "rev-happy-trig-v2"
	patchRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
		UpdateTriggerRequest{Name: &renamed})
	require.Equal(t, http.StatusOK, patchRec.Code, patchRec.Body.String())

	var seenUpdateRev, seenStatusRev, seenDeleteRev atomic.Int64
	hs.OnWithTx = func(wctx context.Context, fn func(tx store.Store) error) error {
		return hs.Store.WithTx(wctx, func(tx store.Store) error {
			wrapped := &hubstorefakes.HookStore{
				Store: tx,
				Fault: fault,
				OnUpdateTrigger: func(uctx context.Context, trigger *store.Trigger, fields store.TriggerFieldMask, expectedRevision int64, attribution *store.InitiatorAttribution) error {
					seenUpdateRev.Store(expectedRevision)
					return tx.UpdateTrigger(uctx, trigger, fields, expectedRevision, attribution)
				},
				OnUpdateTriggerStatus: func(sctx context.Context, id, status, reason string, expectedRevision int64) (int64, error) {
					seenStatusRev.Store(expectedRevision)
					return tx.UpdateTriggerStatus(sctx, id, status, reason, expectedRevision)
				},
				OnDeleteTrigger: func(dctx context.Context, id string, expectedRevision int64) error {
					seenDeleteRev.Store(expectedRevision)
					return tx.DeleteTrigger(dctx, id, expectedRevision)
				},
			}
			return fn(wrapped)
		})
	}
	fault.Arm()
	defer func() { hs.OnWithTx = nil }()

	// 1. Update verb (Revision 2 -> 3).
	newDesc := "updated via proposal"
	subUpd := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
		UpdateTriggerRequest{Description: &newDesc})
	require.Equal(t, http.StatusAccepted, subUpd.Code, subUpd.Body.String())
	var updResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subUpd.Body.Bytes(), &updResp))
	require.NotNil(t, updResp.Proposal.BaseRevision)
	require.Equal(t, int64(2), *updResp.Proposal.BaseRevision)

	seenUpdateRev.Store(-1)
	appUpd := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, updResp.Proposal.ID),
		map[string]any{"contentDigest": updResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, appUpd.Code, appUpd.Body.String())
	assert.Equal(t, int64(2), seenUpdateRev.Load(), "update apply must pass *prop.BaseRevision (2), not 0")

	afterUpd, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), afterUpd.Revision, "update approval must bump Revision by exactly 1")
	assert.Equal(t, newDesc, afterUpd.Description)

	// 2. Pause verb (Revision 3 -> 4).
	subPause := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
	require.Equal(t, http.StatusAccepted, subPause.Code, subPause.Body.String())
	var pauseResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subPause.Body.Bytes(), &pauseResp))
	require.Equal(t, int64(3), *pauseResp.Proposal.BaseRevision)

	seenStatusRev.Store(-1)
	appPause := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, pauseResp.Proposal.ID),
		map[string]any{"contentDigest": pauseResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, appPause.Code, appPause.Body.String())
	assert.Equal(t, int64(3), seenStatusRev.Load(), "pause apply must pass *prop.BaseRevision (3), not 0")

	afterPause, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(4), afterPause.Revision, "pause approval must bump Revision by exactly 1")
	assert.Equal(t, store.TriggerStatusPaused, afterPause.Status)

	// 3. Resume (enable) verb (Revision 4 -> 5).
	subResume := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
		"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/resume", nil)
	require.Equal(t, http.StatusAccepted, subResume.Code, subResume.Body.String())
	var resumeResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subResume.Body.Bytes(), &resumeResp))
	require.Equal(t, int64(4), *resumeResp.Proposal.BaseRevision)

	seenUpdateRev.Store(-1)
	appResume := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, resumeResp.Proposal.ID),
		map[string]any{"contentDigest": resumeResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, appResume.Code, appResume.Body.String())
	assert.Equal(t, int64(4), seenUpdateRev.Load(), "resume apply must pass *prop.BaseRevision (4), not 0")

	afterResume, err := f.store.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(5), afterResume.Revision, "resume approval must bump Revision by exactly 1")
	assert.Equal(t, store.TriggerStatusActive, afterResume.Status)

	// 4. Delete verb on a trigger held by agentA (resume above re-attributed
	// tr to owner, so create a fresh trigger held by agentA and bump it to
	// Revision=2 via a name-only edit first).
	trDel := createProposalTargetTrigger(t, f, epID, "rev-happy-del")
	delRenamed := "rev-happy-del-v2"
	require.Equal(t, http.StatusOK, oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
		"/api/v1/projects/"+f.projectID+"/triggers/"+trDel.ID,
		UpdateTriggerRequest{Name: &delRenamed}).Code)

	subDel := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodDelete,
		"/api/v1/projects/"+f.projectID+"/triggers/"+trDel.ID, nil)
	require.Equal(t, http.StatusAccepted, subDel.Code, subDel.Body.String())
	var delResp RuleProposalSubmitResponse
	require.NoError(t, json.Unmarshal(subDel.Body.Bytes(), &delResp))
	require.Equal(t, int64(2), *delResp.Proposal.BaseRevision)

	seenDeleteRev.Store(-1)
	appDel := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, delResp.Proposal.ID),
		map[string]any{"contentDigest": delResp.Proposal.ContentDigest})
	require.Equal(t, http.StatusOK, appDel.Code, appDel.Body.String())
	assert.Equal(t, int64(2), seenDeleteRev.Load(), "delete apply must pass *prop.BaseRevision (2), not 0")

	_, err = f.store.GetTrigger(ctx, trDel.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestRuleProposals_RevisionBinding_AC5_DriftAndR2ConcurrentDelete verifies:
//   - AC 5: approval against a trigger mutated after submission (name-only edit,
//     pause, concurrent delete, and round-trip edit with identical digest)
//     returns 409 proposal_stale and transitions the proposal to stale.
//   - Kills mutant (a) (approval drops revision compare and checks digest only)
//     both pre-tx and in-tx step 3 via round-trip A -> B -> A edit.
//   - Kills mutant (c) (R-2: store.ErrNotFound from apply write returns 404
//     with proposal left pending instead of 409 proposal_stale + stale).
func TestRuleProposals_RevisionBinding_AC5_DriftAndR2ConcurrentDelete(t *testing.T) {
	f, hs, fault := setupRuleProposalRevisionFixtureWithHook(t)
	ctx := context.Background()
	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "rev-ac5-ep")

	t.Run("pre_tx_round_trip_revision_drift_kills_mutant_a", func(t *testing.T) {
		tr := createProposalTargetTrigger(t, f, epID, "rt-pretx")
		newDesc := "should fail"
		subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
			UpdateTriggerRequest{Description: &newDesc})
		require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
		var subResp RuleProposalSubmitResponse
		require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))

		// Round-trip name edit: "rt-pretx" -> "rt-pretx-tmp" -> "rt-pretx".
		// Canonical projection digest and AuthorizationRevision are identical to
		// submission time; ONLY Revision changed (1 -> 3).
		tmp := "rt-pretx-tmp"
		orig := "rt-pretx"
		require.Equal(t, http.StatusOK, oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, UpdateTriggerRequest{Name: &tmp}).Code)
		require.Equal(t, http.StatusOK, oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, UpdateTriggerRequest{Name: &orig}).Code)

		enteredTx := false
		f.srv.ruleProposalApproveBeforeTxHook = func(context.Context) {
			enteredTx = true
		}
		defer func() { f.srv.ruleProposalApproveBeforeTxHook = nil }()

		appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
			map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
		require.Equal(t, http.StatusConflict, appRec.Code, appRec.Body.String())
		code, _ := decodeHubErrorResponse(t, appRec.Body.Bytes())
		assert.Equal(t, ErrCodeProposalStale, code)
		assert.False(t, enteredTx, "pre-tx revision check must reject round-trip revision drift before entering tx")

		prop, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
		require.NoError(t, err)
		assert.Equal(t, store.RuleProposalStatusStale, prop.Status)
	})

	t.Run("in_tx_round_trip_revision_drift_kills_mutant_a", func(t *testing.T) {
		tr := createProposalTargetTrigger(t, f, epID, "rt-intx")
		newDesc := "should fail in-tx"
		subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
			UpdateTriggerRequest{Description: &newDesc})
		require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
		var subResp RuleProposalSubmitResponse
		require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))

		var updateCalled atomic.Bool
		f.srv.ruleProposalApproveBeforeTxHook = func(context.Context) {
			tmp := "rt-intx-tmp"
			orig := "rt-intx"
			require.Equal(t, http.StatusOK, oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
				"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, UpdateTriggerRequest{Name: &tmp}).Code)
			require.Equal(t, http.StatusOK, oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPatch,
				"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, UpdateTriggerRequest{Name: &orig}).Code)
			// Reset after the out-of-band PATCHes so we only observe calls made
			// inside the approval transaction itself.
			updateCalled.Store(false)
		}
		defer func() { f.srv.ruleProposalApproveBeforeTxHook = nil }()

		hs.OnWithTx = func(wctx context.Context, fn func(tx store.Store) error) error {
			return hs.Store.WithTx(wctx, func(tx store.Store) error {
				wrapped := &hubstorefakes.HookStore{
					Store: tx,
					Fault: fault,
					OnUpdateTrigger: func(uctx context.Context, trigger *store.Trigger, fields store.TriggerFieldMask, expectedRevision int64, attribution *store.InitiatorAttribution) error {
						updateCalled.Store(true)
						return tx.UpdateTrigger(uctx, trigger, fields, expectedRevision, attribution)
					},
				}
				return fn(wrapped)
			})
		}
		fault.Arm()
		defer func() {
			hs.OnWithTx = nil
		}()

		appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
			map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
		require.Equal(t, http.StatusConflict, appRec.Code, appRec.Body.String())
		code, _ := decodeHubErrorResponse(t, appRec.Body.Bytes())
		assert.Equal(t, ErrCodeProposalStale, code)
		assert.False(t, updateCalled.Load(), "in-tx step 3 revision compare must reject round-trip revision drift before calling UpdateTrigger")

		prop, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
		require.NoError(t, err)
		assert.Equal(t, store.RuleProposalStatusStale, prop.Status)
	})

	t.Run("r2_apply_err_not_found_maps_to_409_stale_kills_mutant_c", func(t *testing.T) {
		verbs := []struct {
			name   string
			setup  func(t *testing.T, tr *store.Trigger) RuleProposalSubmitResponse
			inject func(wrapped *hubstorefakes.HookStore)
		}{
			{
				name: "update",
				setup: func(t *testing.T, tr *store.Trigger) RuleProposalSubmitResponse {
					d := "r2-update"
					rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
						"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, UpdateTriggerRequest{Description: &d})
					require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
					var resp RuleProposalSubmitResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
					return resp
				},
				inject: func(wrapped *hubstorefakes.HookStore) {
					wrapped.OnUpdateTrigger = func(context.Context, *store.Trigger, store.TriggerFieldMask, int64, *store.InitiatorAttribution) error {
						return store.ErrNotFound
					}
				},
			},
			{
				name: "pause",
				setup: func(t *testing.T, tr *store.Trigger) RuleProposalSubmitResponse {
					rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
						"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil)
					require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
					var resp RuleProposalSubmitResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
					return resp
				},
				inject: func(wrapped *hubstorefakes.HookStore) {
					wrapped.OnUpdateTriggerStatus = func(context.Context, string, string, string, int64) (int64, error) {
						return 0, store.ErrNotFound
					}
				},
			},
			{
				name: "resume",
				setup: func(t *testing.T, tr *store.Trigger) RuleProposalSubmitResponse {
					require.Equal(t, http.StatusOK, oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
						"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/pause", nil).Code)
					rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPost,
						"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID+"/resume", nil)
					require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
					var resp RuleProposalSubmitResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
					return resp
				},
				inject: func(wrapped *hubstorefakes.HookStore) {
					wrapped.OnUpdateTrigger = func(context.Context, *store.Trigger, store.TriggerFieldMask, int64, *store.InitiatorAttribution) error {
						return store.ErrNotFound
					}
				},
			},
			{
				name: "delete",
				setup: func(t *testing.T, tr *store.Trigger) RuleProposalSubmitResponse {
					rec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodDelete,
						"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID, nil)
					require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
					var resp RuleProposalSubmitResponse
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
					return resp
				},
				inject: func(wrapped *hubstorefakes.HookStore) {
					wrapped.OnDeleteTrigger = func(context.Context, string, int64) error {
						return store.ErrNotFound
					}
				},
			},
		}

		for _, tc := range verbs {
			t.Run(tc.name, func(t *testing.T) {
				tr := createProposalTargetTrigger(t, f, epID, "r2-"+tc.name)
				subResp := tc.setup(t, tr)

				hs.OnWithTx = func(wctx context.Context, fn func(tx store.Store) error) error {
					return hs.Store.WithTx(wctx, func(tx store.Store) error {
						wrapped := &hubstorefakes.HookStore{Store: tx, Fault: fault}
						tc.inject(wrapped)
						return fn(wrapped)
					})
				}
				fault.Arm()
				defer func() {
					hs.OnWithTx = nil
				}()

				appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
					fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
					map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
				require.Equal(t, http.StatusConflict, appRec.Code,
					"R-2: ErrNotFound during %s apply must return 409 proposal_stale, not 404: %s", tc.name, appRec.Body.String())
				code, _ := decodeHubErrorResponse(t, appRec.Body.Bytes())
				assert.Equal(t, ErrCodeProposalStale, code)

				prop, err := f.store.GetRuleProposal(ctx, subResp.Proposal.ID)
				require.NoError(t, err)
				assert.Equal(t, store.RuleProposalStatusStale, prop.Status,
					"R-2: proposal must transition to stale on concurrent delete (never stay pending)")
			})
		}
	})
}

// TestRuleProposals_RevisionBinding_AC6_PreUpgradePendingProposal verifies AC 6:
// a pending existing-target proposal submitted before revision binding (no
// base.revision in its stored envelope) returns 409 proposal_stale with message
// "proposal predates revision binding; re-submit" and transitions to stale.
func TestRuleProposals_RevisionBinding_AC6_PreUpgradePendingProposal(t *testing.T) {
	f := setupRuleProposalTestFixture(t)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)
	ctx := context.Background()

	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "rev-ac6-ep")
	tr := createProposalTargetTrigger(t, f, epID, "rev-ac6-trig")

	targetDigest, err := computeTriggerTargetDigest(tr)
	require.NoError(t, err)

	// Legacy pre-upgrade envelope: has authorization_revision and target_digest,
	// but no "revision" field.
	legacyContent := fmt.Sprintf(
		`{"base":{"authorization_revision":%d,"target_digest":%q},"payload":{"description":"legacy update"}}`,
		tr.AuthorizationRevision, targetDigest,
	)
	now := time.Now().UTC().Truncate(time.Microsecond)
	baseRev := int64(tr.AuthorizationRevision)
	tidCopy := tr.ID
	prop := &store.RuleProposal{
		ID:                    api.NewUUID(),
		ProjectID:             f.projectID,
		Consumer:              store.RuleProposalConsumerTrigger,
		TargetID:              &tidCopy,
		BaseRevision:          &baseRev,
		Verb:                  store.RuleProposalVerbUpdate,
		Content:               legacyContent,
		ContentDigest:         store.ComputeRuleProposalDigest([]byte(legacyContent)),
		ProposerPrincipalKind: store.DelegationPrincipalAgent,
		ProposerPrincipalID:   f.agentA.ID,
		Status:                store.RuleProposalStatusPending,
		CreatedAt:             now,
		ExpiresAt:             now.Add(time.Hour),
	}
	require.NoError(t, f.store.CreateRuleProposal(ctx, prop))

	appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
		fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, prop.ID),
		map[string]any{"contentDigest": prop.ContentDigest})
	require.Equal(t, http.StatusConflict, appRec.Code, appRec.Body.String())

	code, msg := decodeHubErrorResponse(t, appRec.Body.Bytes())
	assert.Equal(t, ErrCodeProposalStale, code)
	assert.Equal(t, "proposal predates revision binding; re-submit", msg)

	after, err := f.store.GetRuleProposal(ctx, prop.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RuleProposalStatusStale, after.Status)
}
