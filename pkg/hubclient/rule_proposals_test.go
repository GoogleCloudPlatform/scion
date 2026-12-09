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

package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRuleProposalService_CRUDAndActions(t *testing.T) {
	now := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	expires := now.Add(72 * time.Hour)
	targetID := "trg-11111111-2222-3333-4444-555555555555"
	baseRev := int64(3)
	decRef := "dec-row-123"

	sampleView := RuleProposalView{
		ID:                    "prop-1111-2222",
		ProjectID:             "proj-1",
		Consumer:              "trigger",
		TargetID:              &targetID,
		BaseRevision:          &baseRev,
		BaseTargetDigest:      "basetargetdigest123",
		Verb:                  "update",
		Content:               `{"payload":{"name":"updated"}}`,
		ContentDigest:         "sha256abcdef0123456789",
		ProposerPrincipalKind: "agent",
		ProposerPrincipalID:   "agent-1",
		ProposerLabel:         "worker-1",
		Status:                "pending",
		DecisionRef:           &decRef,
		CreatedAt:             now,
		UpdatedAt:             now,
		ExpiresAt:             expires,
		Summary:               "Update trigger deploy-hook",
	}

	var lastMethod, lastPath, lastQuery string
	var lastBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		lastBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/rule-proposals":
			_ = json.NewEncoder(w).Encode(ListRuleProposalsResponse{
				Scope:      "caller",
				Proposals:  []RuleProposalView{sampleView},
				NextCursor: "cur-2",
				TotalCount: 1,
				ServerTime: now,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/proj-1/rule-proposals/prop-1111-2222":
			_ = json.NewEncoder(w).Encode(map[string]any{"proposal": sampleView})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/rule-proposals/prop-1111-2222/approve":
			approved := sampleView
			approved.Status = "approved"
			_ = json.NewEncoder(w).Encode(ApproveRuleProposalResponse{
				Proposal: approved,
				Trigger:  &Trigger{ID: targetID, Name: "deploy-hook", Status: "active"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/rule-proposals/prop-1111-2222/reject":
			rejected := sampleView
			rejected.Status = "rejected"
			_ = json.NewEncoder(w).Encode(map[string]any{"proposal": rejected})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/rule-proposals/prop-1111-2222/withdraw":
			withdrawn := sampleView
			withdrawn.Status = "withdrawn"
			_ = json.NewEncoder(w).Encode(map[string]any{"proposal": withdrawn})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "not_found", "message": "not found"}})
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)
	svc := c.RuleProposals("proj-1")
	ctx := context.Background()

	t.Run("List", func(t *testing.T) {
		resp, err := svc.List(ctx, &ListRuleProposalsOptions{
			Consumer: "trigger",
			Status:   "pending",
			TargetID: targetID,
			Page:     apiclient.PageOptions{Limit: 25, Cursor: "cur-1"},
		})
		require.NoError(t, err)
		assert.Equal(t, http.MethodGet, lastMethod)
		assert.Equal(t, "/api/v1/projects/proj-1/rule-proposals", lastPath)
		assert.Contains(t, lastQuery, "consumer=trigger")
		assert.Contains(t, lastQuery, "status=pending")
		assert.Contains(t, lastQuery, "targetId="+targetID)
		assert.Contains(t, lastQuery, "limit=25")
		assert.Contains(t, lastQuery, "cursor=cur-1")
		assert.Equal(t, "caller", resp.Scope)
		assert.Equal(t, "cur-2", resp.NextCursor)
		require.Len(t, resp.Proposals, 1)
		assert.Equal(t, sampleView.ID, resp.Proposals[0].ID)
		assert.Equal(t, sampleView.ContentDigest, resp.Proposals[0].ContentDigest)
	})

	t.Run("Get", func(t *testing.T) {
		prop, err := svc.Get(ctx, sampleView.ID)
		require.NoError(t, err)
		assert.Equal(t, http.MethodGet, lastMethod)
		assert.Equal(t, sampleView.ID, prop.ID)
		assert.Equal(t, "worker-1", prop.ProposerLabel)
	})

	t.Run("Approve", func(t *testing.T) {
		resp, err := svc.Approve(ctx, sampleView.ID, &ApproveRuleProposalRequest{
			ContentDigest: sampleView.ContentDigest,
			BaseRevision:  &baseRev,
		})
		require.NoError(t, err)
		assert.Equal(t, http.MethodPost, lastMethod)
		assert.Equal(t, sampleView.ContentDigest, lastBody["contentDigest"])
		assert.Equal(t, float64(3), lastBody["baseRevision"])
		assert.Equal(t, "approved", resp.Proposal.Status)
		require.NotNil(t, resp.Trigger)
		assert.Equal(t, targetID, resp.Trigger.ID)
	})

	t.Run("Reject with reason", func(t *testing.T) {
		prop, err := svc.Reject(ctx, sampleView.ID, &RejectRuleProposalRequest{Reason: "too broad"})
		require.NoError(t, err)
		assert.Equal(t, http.MethodPost, lastMethod)
		assert.Equal(t, "too broad", lastBody["reason"])
		assert.Equal(t, "rejected", prop.Status)
	})

	t.Run("Withdraw without reason", func(t *testing.T) {
		prop, err := svc.Withdraw(ctx, sampleView.ID, nil)
		require.NoError(t, err)
		assert.Equal(t, http.MethodPost, lastMethod)
		assert.Nil(t, lastBody)
		assert.Equal(t, "withdrawn", prop.Status)
	})
}

func TestTriggerService_RuleProposal202Accepted(t *testing.T) {
	decRef := "dec-row-xyz"
	make202 := func(verb string) RuleProposalSubmitResponse {
		return RuleProposalSubmitResponse{
			Proposed: true,
			Proposal: RuleProposalView{
				ID:            "prop-" + verb,
				ProjectID:     "proj-1",
				Consumer:      "trigger",
				Verb:          verb,
				Status:        "pending",
				ContentDigest: "digest-" + verb,
				DecisionRef:   &decRef,
			},
			DecisionRef: decRef,
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(make202("create"))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/projects/proj-1/triggers/trg-1":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(make202("update"))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers/trg-1/pause":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(make202("enable"))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/triggers/trg-1/resume":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(make202("enable"))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/projects/proj-1/triggers/trg-1":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(make202("delete"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)
	svc := c.Triggers("proj-1")
	ctx := context.Background()

	assertProposalErr := func(t *testing.T, err error, wantID string) {
		t.Helper()
		require.Error(t, err)
		var propErr *RuleProposalSubmittedError
		require.True(t, errors.As(err, &propErr), "expected RuleProposalSubmittedError, got %T: %v", err, err)
		assert.True(t, propErr.Response.Proposed)
		assert.Equal(t, wantID, propErr.Response.Proposal.ID)
		assert.Equal(t, decRef, propErr.EffectiveDecisionRef())
		assert.Equal(t, "submitted for approval (proposal "+wantID+", decision "+decRef+")", propErr.Error())
	}

	t.Run("Create 202", func(t *testing.T) {
		tr, err := svc.Create(ctx, &CreateTriggerRequest{Name: "t1"})
		assert.Nil(t, tr)
		assertProposalErr(t, err, "prop-create")
	})

	t.Run("Update 202", func(t *testing.T) {
		name := "t2"
		tr, err := svc.Update(ctx, "trg-1", &UpdateTriggerRequest{Name: &name})
		assert.Nil(t, tr)
		assertProposalErr(t, err, "prop-update")
	})

	t.Run("Pause 202", func(t *testing.T) {
		tr, err := svc.Pause(ctx, "trg-1", nil)
		assert.Nil(t, tr)
		assertProposalErr(t, err, "prop-enable")
	})

	t.Run("Resume 202", func(t *testing.T) {
		tr, err := svc.Resume(ctx, "trg-1", nil)
		assert.Nil(t, tr)
		assertProposalErr(t, err, "prop-enable")
	})

	t.Run("Delete 202", func(t *testing.T) {
		err := svc.Delete(ctx, "trg-1", nil)
		assertProposalErr(t, err, "prop-delete")
	})
}
