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

// TestHealthSweep_PreservesConcurrentMCPStatusRotateAndClear_RealDB verifies
// that a health sweep paused on an earlier ASA does not overwrite concurrent
// MCP key rotation (MCPOK=true) or clear (MCPOK=nil) on a later ASA from a
// stale initial ListJiraServiceAccounts snapshot. Runs on both SQLite and
// PostgreSQL 17.
func TestHealthSweep_PreservesConcurrentMCPStatusRotateAndClear_RealDB(t *testing.T) {
	cases := []struct {
		name         string
		concurrentOK *bool
	}{
		{name: "rotate to MCPOK=true", concurrentOK: func() *bool { v := true; return &v }()},
		{name: "clear to MCPOK=nil", concurrentOK: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cs := entadapter.NewCompositeStore(enttest.NewClient(t))
			cloudID := "11111111-2222-3333-4444-555555555555"
			suffix := uuid.NewString()[:8]
			t0 := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)

			initMCPFalse := false
			asa1 := &store.JiraServiceAccount{
				ID:            uuid.NewString(),
				Name:          "a-asa1-" + suffix,
				ClientID:      "cid-1",
				AccountID:     "acc-1-" + suffix,
				DisplayName:   "ASA 1",
				GrantedScopes: []string{"read:jira-work"},
				Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &t0},
				Created:       t0,
				Updated:       t0,
			}
			asa2 := &store.JiraServiceAccount{
				ID:            uuid.NewString(),
				Name:          "b-asa2-" + suffix,
				ClientID:      "cid-2",
				AccountID:     "acc-2-" + suffix,
				DisplayName:   "ASA 2 Old",
				GrantedScopes: []string{"read:jira-work"},
				Status: store.JiraServiceAccountStatus{
					State:        store.JiraASAStateOK,
					CheckedAt:    &t0,
					MCPOK:        &initMCPFalse,
					MCPErrorCode: jiraapp.ErrCodeMCPAuthFailed,
				},
				Created: t0,
				Updated: t0,
			}
			require.NoError(t, cs.CreateJiraServiceAccount(ctx, asa1))
			require.NoError(t, cs.CreateJiraServiceAccount(ctx, asa2))

			inASA1Mint := make(chan struct{})
			releaseASA1Mint := make(chan struct{})
			var pauseOnce sync.Once

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/oauth/token":
					var body struct {
						ClientID string `json:"client_id"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					if body.ClientID == "cid-1" {
						pauseOnce.Do(func() {
							close(inASA1Mint)
							<-releaseASA1Mint
						})
						_ = json.NewEncoder(w).Encode(map[string]any{
							"access_token": "tok-1",
							"expires_in":   3600,
							"scope":        "read:jira-work",
						})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token": "tok-2",
						"expires_in":   3600,
						"scope":        "read:jira-work write:jira-work",
					})
				case "/ex/jira/" + cloudID + "/rest/api/3/myself":
					if r.Header.Get("Authorization") == "Bearer tok-1" {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"accountId":   asa1.AccountID,
							"displayName": "ASA 1",
							"active":      true,
						})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"accountId":   asa2.AccountID,
						"displayName": "ASA 2 Refreshed",
						"active":      true,
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer ts.Close()

			// Monotonic test clock advancing 1 second per call so b-asa2's sweep
			// proofStart is strictly newer than the concurrent MCP status update.
			var clockSec atomic.Int64
			clockSec.Store(t0.Add(time.Hour).Unix())
			nowFn := func() time.Time {
				return time.Unix(clockSec.Add(1), 0).UTC()
			}

			sweeper := jiraapp.NewHealthSweeper(jiraapp.HealthSweeperConfig{
				Store: cs,
				Client: jiraapp.NewClient(jiraapp.ClientConfig{
					Endpoints:                  jiraapp.Endpoints{AuthURL: ts.URL, APIBaseURL: ts.URL},
					HTTPClient:                 ts.Client(),
					Now:                        nowFn,
					AllowNonAtlassianEndpoints: true,
				}),
				Credentials: func(ctx context.Context, id string) (string, string, error) {
					a, err := cs.GetJiraServiceAccount(ctx, id)
					if err != nil {
						return "", "", err
					}
					return a.ClientID, "sec-" + a.ClientID, nil
				},
				SiteConfigFunc: func(context.Context) jiraapp.SiteConfig {
					return jiraapp.SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: cloudID}
				},
				EnabledFunc: func() bool { return true },
				Pacer:       jiraapp.NoopPacer{},
				Now:         nowFn,
			})

			sweepDone := make(chan jiraapp.HealthSweepSummary, 1)
			go func() {
				sweepDone <- sweeper.RunOnce(ctx)
			}()

			// Wait until sweep is paused on a-asa1 (after initial ListJiraServiceAccounts
			// snapshotted b-asa2 with MCPOK=false).
			<-inASA1Mint

			// Concurrently rotate or clear b-asa2's MCP status.
			concurrentAt := nowFn()
			applied, err := cs.UpdateJiraServiceAccountStatus(ctx, asa2.ID, store.JiraServiceAccountStatusUpdate{
				Status: store.JiraServiceAccountStatus{
					State:        store.JiraASAStateOK,
					MCPOK:        tc.concurrentOK,
					MCPErrorCode: "",
				},
				CheckedAt: concurrentAt,
			})
			require.NoError(t, err)
			require.True(t, applied)

			// Resume sweep so it reaches b-asa2 and commits its OAuth refresh.
			close(releaseASA1Mint)
			sum := <-sweepDone
			assert.Equal(t, 2, sum.ASAsOK)

			got, err := cs.GetJiraServiceAccount(ctx, asa2.ID)
			require.NoError(t, err)
			assert.Equal(t, store.JiraASAStateOK, got.Status.State)
			assert.Equal(t, "ASA 2 Refreshed", got.DisplayName)
			assert.Equal(t, []string{"read:jira-work", "write:jira-work"}, got.GrantedScopes)
			assert.Empty(t, got.Status.MCPErrorCode, "sweep must not revert concurrent MCP error clear")
			if tc.concurrentOK == nil {
				assert.Nil(t, got.Status.MCPOK, "sweep must preserve concurrent MCP clear to nil")
			} else {
				require.NotNil(t, got.Status.MCPOK)
				assert.True(t, *got.Status.MCPOK, "sweep must preserve concurrent MCP rotation to true")
			}
			require.NotNil(t, got.Status.CheckedAt)
			assert.True(t, got.Status.CheckedAt.After(concurrentAt), "sweep CheckedAt must advance past concurrent MCP update")
		})
	}
}
