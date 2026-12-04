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

package jiraapp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/jiraapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// TestHealthSweep_ConcurrentReassignmentAndVerify_RealDB exercises
// HealthSweeper.RunOnce racing against concurrent AssignLink (reassignment)
// and VerifyProject against a real Ent store (SQLite by default; PostgreSQL 17
// when run with -tags integration and SCION_TEST_POSTGRES_URL).
func TestHealthSweep_ConcurrentReassignmentAndVerify_RealDB(t *testing.T) {
	ctx := context.Background()
	cs := entadapter.NewCompositeStore(enttest.NewClient(t))
	cloudID := "11111111-2222-3333-4444-555555555555"

	// Seed project + two ASAs + link on asa1 + binding 10001 on cloudID.
	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "SweepRaceProj",
		Slug: "sweep-race-" + projID[:8],
	}))

	t0 := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)
	asa1 := &store.JiraServiceAccount{
		ID:            uuid.NewString(),
		Name:          "sweep-asa-1-" + projID[:8],
		ClientID:      "cid-1",
		AccountID:     "acc-1-" + projID[:8],
		DisplayName:   "ASA 1",
		GrantedScopes: []string{"read:jira-work", "write:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &t0},
		Created:       t0,
		Updated:       t0,
	}
	asa2 := &store.JiraServiceAccount{
		ID:            uuid.NewString(),
		Name:          "sweep-asa-2-" + projID[:8],
		ClientID:      "cid-2",
		AccountID:     "acc-2-" + projID[:8],
		DisplayName:   "ASA 2",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &t0},
		Created:       t0,
		Updated:       t0,
	}
	require.NoError(t, cs.CreateJiraServiceAccount(ctx, asa1))
	require.NoError(t, cs.CreateJiraServiceAccount(ctx, asa2))

	require.NoError(t, cs.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        projID,
		ServiceAccountID: asa1.ID,
		AccessLevel:      store.JiraAccessLevelRead,
		Created:          t0,
		Updated:          t0,
	}))
	_, err := cs.MutateJiraProjectLink(ctx, projID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa1.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                projID,
			CloudID:                  cloudID,
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedServiceAccountID: asa1.ID,
		},
		CheckedAt: t0,
	})
	require.NoError(t, err)

	// Gate inside GetProject so we deterministically pause asa1's sweep proof
	// while a concurrent AssignLink reassigns projID from asa1 -> asa2.
	inGetProject := make(chan struct{})
	releaseGetProject := make(chan struct{})
	var gatedOnce sync.Once

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			var body struct {
				ClientID string `json:"client_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			tok := "tok-1"
			if body.ClientID == "cid-2" {
				tok = "tok-2"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": tok,
				"expires_in":   3600,
				"scope":        "read:jira-work write:jira-work",
			})
		case "/ex/jira/" + cloudID + "/rest/api/3/myself":
			acc := asa1.AccountID
			if r.Header.Get("Authorization") == "Bearer tok-2" {
				acc = asa2.AccountID
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accountId":   acc,
				"displayName": "Refreshed",
				"active":      true,
			})
		case "/ex/jira/" + cloudID + "/rest/api/3/project/10001":
			if r.Header.Get("Authorization") == "Bearer tok-1" {
				gatedOnce.Do(func() {
					close(inGetProject)
					<-releaseGetProject
				})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":   "10001",
					"key":  "ENG_FROM_STALE_ASA1",
					"name": "Engineering",
				})
				return
			}
			// asa2 cannot see project 10001!
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	var clockNanos atomic.Int64
	clockNanos.Store(t0.Add(time.Hour).UnixNano())
	nowFn := func() time.Time {
		return time.Unix(0, clockNanos.Add(int64(time.Millisecond))).UTC()
	}

	client := jiraapp.NewClient(jiraapp.ClientConfig{
		Endpoints:                  jiraapp.Endpoints{AuthURL: ts.URL, APIBaseURL: ts.URL},
		HTTPClient:                 ts.Client(),
		Now:                        nowFn,
		AllowNonAtlassianEndpoints: true,
	})
	creds := func(ctx context.Context, id string) (string, string, error) {
		a, err := cs.GetJiraServiceAccount(ctx, id)
		if err != nil {
			return "", "", err
		}
		return a.ClientID, "sec-" + a.ClientID, nil
	}

	sweeper := jiraapp.NewHealthSweeper(jiraapp.HealthSweeperConfig{
		Store:       cs,
		Client:      client,
		Credentials: creds,
		SiteConfigFunc: func(context.Context) jiraapp.SiteConfig {
			return jiraapp.SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: cloudID}
		},
		EnabledFunc: func() bool { return true },
		Pacer:       jiraapp.NoopPacer{},
		Now:         nowFn,
	})

	minter := jiraapp.NewMinter(jiraapp.MinterConfig{
		Client:         client,
		Credentials:    creds,
		StatusRecorder: cs,
		Now:            nowFn,
	})
	linkSvc := jiraapp.NewLinkService(jiraapp.LinkServiceConfig{
		Store:  cs,
		Minter: minter,
		Client: client,
		SiteConfigFunc: func(context.Context) jiraapp.SiteConfig {
			return jiraapp.SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: cloudID}
		},
		Now: nowFn,
	})

	var sweepSummary jiraapp.HealthSweepSummary
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		sweepSummary = sweeper.RunOnce(ctx)
	}()

	// Wait until asa1's GetProject call is in flight, then reassign projID -> asa2.
	<-inGetProject
	_, err = linkSvc.AssignLink(ctx, jiraapp.AssignLinkInput{
		ProjectID:        projID,
		ServiceAccountID: asa2.ID,
		AccessLevel:      store.JiraAccessLevelRead,
	})
	require.NoError(t, err)

	// Unblock asa1's stale GetProject response.
	close(releaseGetProject)
	<-sweepDone

	assert.Equal(t, 1, sweepSummary.BindingsStaleSkipped, "stale sweep proof for asa1 must drop after reassignment to asa2")

	// Final binding must NOT have been stamped by stale asa1's response; asa2
	// failed its proof so binding must carry jira_project_not_visible and old key.
	b, err := cs.GetJiraProjectBinding(ctx, projID, "10001")
	require.NoError(t, err)
	assert.Equal(t, "ENG", b.JiraProjectKey)
	assert.Equal(t, jiraapp.ErrCodeProjectNotVisible, b.LastErrorCode)
	assert.Equal(t, jiraapp.DerivedBindingStateReproofRequired, jiraapp.DeriveBindingState(*b, asa2.ID, cloudID))
}
