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

//go:build integration

package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRuleProposals_L3BeforeWriteRace_Postgres verifies the L-3 READ COMMITTED
// race on real Postgres (#10676 Phase 3, §3.4, §7 Phase 3, R-2, R-7):
//   - Subtest 1: after step 3's in-tx re-read + digest check passes, an
//     out-of-band name-only edit commits on a separate Postgres connection
//     inside BeforeWrite. The approval tx's CAS write (expectedRevision =
//     *prop.BaseRevision) fails with ErrRevisionConflict, rolls back, transitions
//     the proposal to stale, and returns 409 proposal_stale while preserving the
//     out-of-band edit.
//   - Subtest 2 (R-2): an out-of-band DeleteTrigger commits on a separate
//     Postgres connection inside BeforeWrite. The approval tx's CAS write returns
//     store.ErrNotFound, rolls back, transitions the proposal to stale, and
//     returns 409 proposal_stale (never 404 with the proposal left pending).
func TestRuleProposals_L3BeforeWriteRace_Postgres(t *testing.T) {
	if !enttest.Active() {
		t.Skip("requires -tags integration and SCION_TEST_POSTGRES_URL")
	}
	client := enttest.NewClient(t)
	t.Logf("dialect=%s", client.Driver().Dialect())
	cs := entadapter.NewCompositeStore(client)
	// Second store handle for out-of-band writes inside BeforeWrite (separate
	// Postgres connection from the approval tx; never tx — N-3).
	oobStore := entadapter.NewCompositeStore(client)

	ctx := context.Background()
	srv, _ := testServerWithStore(t, cs)
	f := setupRuleProposalTestFixtureOnServer(t, srv, cs)
	enableExperimentForRuleProposalTest(t, f.srv, experiments.RuleProposals, true)

	epID := oracleCreateWebhookEndpoint(t, f, f.agentAAuth, "l3-pg-ep")

	t.Run("out_of_band_name_only_edit_in_before_write", func(t *testing.T) {
		tr := createProposalTargetTrigger(t, f, epID, "l3-pg-name-race")
		require.Equal(t, int64(1), tr.Revision)

		newDesc := "proposed desc that must not overwrite"
		subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
			UpdateTriggerRequest{Description: &newDesc})
		require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
		var subResp RuleProposalSubmitResponse
		require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))
		require.NotNil(t, subResp.Proposal.BaseRevision)
		require.Equal(t, int64(1), *subResp.Proposal.BaseRevision)

		var hookErr error
		f.srv.ruleProposalApproveBeforeWriteHook = func(hctx context.Context) {
			oob := *tr
			oob.Name = "l3-pg-name-oob-committed"
			hookErr = oobStore.UpdateTrigger(hctx, &oob, store.TriggerFieldMask{Name: true}, 1, nil)
		}
		defer func() { f.srv.ruleProposalApproveBeforeWriteHook = nil }()

		appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
			map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
		require.NoError(t, hookErr, "out-of-band name-only edit inside BeforeWrite must commit on Postgres")
		require.Equal(t, http.StatusConflict, appRec.Code,
			"L-3: out-of-band name-only edit must return 409 proposal_stale: %s", appRec.Body.String())

		code, _ := decodeHubErrorResponse(t, appRec.Body.Bytes())
		assert.Equal(t, ErrCodeProposalStale, code)

		prop, err := cs.GetRuleProposal(ctx, subResp.Proposal.ID)
		require.NoError(t, err)
		assert.Equal(t, store.RuleProposalStatusStale, prop.Status, "R-7: proposal must transition to stale")

		after, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, "l3-pg-name-oob-committed", after.Name)
		assert.Equal(t, "initial desc", after.Description, "rolled-back proposal must not overwrite description")
		assert.Equal(t, int64(2), after.Revision)
		assert.Equal(t, 1, after.AuthorizationRevision)
	})

	t.Run("out_of_band_concurrent_delete_in_before_write_r2", func(t *testing.T) {
		tr := createProposalTargetTrigger(t, f, epID, "l3-pg-delete-race")
		require.Equal(t, int64(1), tr.Revision)

		newDesc := "proposed desc against concurrently deleted trigger"
		subRec := oracleProposalRequest(t, f.srv, f.agentAAuth, http.MethodPatch,
			"/api/v1/projects/"+f.projectID+"/triggers/"+tr.ID,
			UpdateTriggerRequest{Description: &newDesc})
		require.Equal(t, http.StatusAccepted, subRec.Code, subRec.Body.String())
		var subResp RuleProposalSubmitResponse
		require.NoError(t, json.Unmarshal(subRec.Body.Bytes(), &subResp))

		var hookErr error
		f.srv.ruleProposalApproveBeforeWriteHook = func(hctx context.Context) {
			hookErr = oobStore.DeleteTrigger(hctx, tr.ID, 1)
		}
		defer func() { f.srv.ruleProposalApproveBeforeWriteHook = nil }()

		appRec := oracleProposalRequest(t, f.srv, f.ownerAuth, http.MethodPost,
			fmt.Sprintf("/api/v1/projects/%s/rule-proposals/%s/approve", f.projectID, subResp.Proposal.ID),
			map[string]any{"contentDigest": subResp.Proposal.ContentDigest})
		require.NoError(t, hookErr, "out-of-band delete inside BeforeWrite must commit on Postgres")
		require.Equal(t, http.StatusConflict, appRec.Code,
			"R-2: out-of-band delete must return 409 proposal_stale (never 404): %s", appRec.Body.String())

		code, _ := decodeHubErrorResponse(t, appRec.Body.Bytes())
		assert.Equal(t, ErrCodeProposalStale, code)

		prop, err := cs.GetRuleProposal(ctx, subResp.Proposal.ID)
		require.NoError(t, err)
		assert.Equal(t, store.RuleProposalStatusStale, prop.Status,
			"R-2: proposal must transition to stale on concurrent delete (never stay pending)")

		_, err = cs.GetTrigger(ctx, tr.ID)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})
}
