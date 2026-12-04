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

package jiraapp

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

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type recordingPacer struct {
	calls atomic.Int32
}

func (p *recordingPacer) Wait(ctx context.Context) error {
	p.calls.Add(1)
	return ctx.Err()
}

type fakeOrphanSecretStore struct {
	mu      sync.Mutex
	secrets []OrphanSecretMeta
	deleted []string
}

func (f *fakeOrphanSecretStore) ListJiraASASecrets(_ context.Context) ([]OrphanSecretMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]OrphanSecretMeta, len(f.secrets))
	copy(out, f.secrets)
	return out, nil
}

func (f *fakeOrphanSecretStore) DeleteJiraASASecret(_ context.Context, asaID, field string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, asaID+":"+field)
	return nil
}

func TestHealthSweeper_NoOpWhenDisabledOrUnconfigured(t *testing.T) {
	st := newFakeLinkStore()
	var httpHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	client := NewClient(ClientConfig{
		Endpoints:                  Endpoints{AuthURL: ts.URL, APIBaseURL: ts.URL},
		HTTPClient:                 ts.Client(),
		AllowNonAtlassianEndpoints: true,
	})

	// 1. Disabled experiment -> no-op.
	sOff := NewHealthSweeper(HealthSweeperConfig{
		Store:       st,
		Client:      client,
		Credentials: func(context.Context, string) (string, string, error) { return "cid", "sec", nil },
		SiteConfigFunc: func(context.Context) SiteConfig {
			return SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: "cloud-1"}
		},
		EnabledFunc: func() bool { return false },
		Pacer:       NoopPacer{},
	})
	sum := sOff.RunOnce(context.Background())
	assert.True(t, sum.Skipped)
	assert.Equal(t, "experiment_disabled", sum.SkipReason)
	assert.Equal(t, int32(0), httpHits.Load())

	// 2. Site not configured -> no-op.
	sNoSite := NewHealthSweeper(HealthSweeperConfig{
		Store:          st,
		Client:         client,
		Credentials:    func(context.Context, string) (string, string, error) { return "cid", "sec", nil },
		SiteConfigFunc: func(context.Context) SiteConfig { return SiteConfig{} },
		EnabledFunc:    func() bool { return true },
		Pacer:          NoopPacer{},
	})
	sum = sNoSite.RunOnce(context.Background())
	assert.True(t, sum.Skipped)
	assert.Equal(t, "site_not_configured", sum.SkipReason)
	assert.Equal(t, int32(0), httpHits.Load())
}

func TestHealthSweeper_RefreshesASAsBindingsAndSkipsOldCloud(t *testing.T) {
	ctx := context.Background()
	st := newFakeLinkStore()
	asaOK := uuid.NewString()
	asaFail := uuid.NewString()
	asaTransient := uuid.NewString()
	proj1 := uuid.NewString()

	t0 := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	mcpOK := true
	st.asas[asaOK] = store.JiraServiceAccount{
		ID:            asaOK,
		Name:          "asa-ok",
		ClientID:      "cid-ok",
		AccountID:     "acc-ok",
		DisplayName:   "Old Name",
		GrantedScopes: []string{"read:jira-work"},
		Status: store.JiraServiceAccountStatus{
			State:     store.JiraASAStateOK,
			CheckedAt: &t0,
			MCPOK:     &mcpOK,
		},
	}
	st.asas[asaFail] = store.JiraServiceAccount{
		ID:        asaFail,
		Name:      "asa-fail",
		ClientID:  "cid-fail",
		AccountID: "acc-fail",
		Status: store.JiraServiceAccountStatus{
			State:     store.JiraASAStateOK,
			CheckedAt: &t0,
		},
	}
	st.asas[asaTransient] = store.JiraServiceAccount{
		ID:        asaTransient,
		Name:      "asa-transient",
		ClientID:  "cid-transient",
		AccountID: "acc-transient",
		Status: store.JiraServiceAccountStatus{
			State:     store.JiraASAStateOK,
			CheckedAt: &t0,
		},
	}
	st.links[proj1] = store.JiraProjectLink{
		ProjectID:        proj1,
		ServiceAccountID: asaOK,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		Updated:          t0,
	}
	oldCheck := t0
	st.bindings[proj1] = map[string]store.JiraProjectBinding{
		"10001": {
			ID:                       uuid.NewString(),
			ProjectID:                proj1,
			CloudID:                  "cloud-A",
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedServiceAccountID: asaOK,
			LastErrorCode:            ErrCodeProjectNotVisible, // should be cleared on success
			CheckedAt:                &oldCheck,
		},
		"10002": {
			ID:                       uuid.NewString(),
			ProjectID:                proj1,
			CloudID:                  "cloud-A",
			JiraProjectID:            "10002",
			JiraProjectKey:           "SEC",
			VerifiedServiceAccountID: asaOK,
			CheckedAt:                &oldCheck,
		},
		"10099": {
			ID:                       uuid.NewString(),
			ProjectID:                proj1,
			CloudID:                  "cloud-OLD",
			JiraProjectID:            "10099",
			JiraProjectKey:           "LEGACY",
			VerifiedServiceAccountID: asaOK,
			CheckedAt:                &oldCheck,
		},
	}

	var oldCloudRequested atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			var body struct {
				ClientID string `json:"client_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body.ClientID {
			case "cid-ok":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "tok-ok",
					"expires_in":   3600,
					"scope":        "read:jira-work write:jira-work read:jira-user",
				})
			case "cid-fail":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
			case "cid-transient":
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/ex/jira/cloud-A/rest/api/3/myself":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accountId":   "acc-ok",
				"displayName": "Renamed ASA",
				"active":      true,
			})
		case "/ex/jira/cloud-A/rest/api/3/project/10001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "10001",
				"key":  "ENG_RENAMED",
				"name": "Engineering",
			})
		case "/ex/jira/cloud-A/rest/api/3/project/10002":
			w.WriteHeader(http.StatusForbidden)
		default:
			if r.URL.Path == "/ex/jira/cloud-A/rest/api/3/project/10099" {
				oldCloudRequested.Store(true)
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	now := t0.Add(6 * time.Hour)
	pacer := &recordingPacer{}
	sweeper := NewHealthSweeper(HealthSweeperConfig{
		Store: st,
		Client: NewClient(ClientConfig{
			Endpoints:                  Endpoints{AuthURL: ts.URL, APIBaseURL: ts.URL},
			HTTPClient:                 ts.Client(),
			Now:                        func() time.Time { return now },
			AllowNonAtlassianEndpoints: true,
		}),
		Credentials: func(_ context.Context, id string) (string, string, error) {
			return st.asas[id].ClientID, "secret-" + id, nil
		},
		SiteConfigFunc: func(context.Context) SiteConfig {
			return SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: "cloud-A"}
		},
		EnabledFunc: func() bool { return true },
		Pacer:       pacer,
		Now:         func() time.Time { return now },
	})

	sum := sweeper.RunOnce(ctx)
	assert.False(t, sum.Skipped)
	assert.Equal(t, 3, sum.ASAsChecked)
	assert.Equal(t, 1, sum.ASAsOK)
	assert.Equal(t, 1, sum.ASAsAuthFailed)
	assert.Equal(t, 1, sum.ASAsTransientError)
	assert.Equal(t, 2, sum.BindingsChecked)
	assert.Equal(t, 1, sum.BindingsOK)
	assert.Equal(t, 1, sum.BindingsFailed)
	assert.Equal(t, 1, sum.BindingsSkippedOldCloud)
	assert.False(t, oldCloudRequested.Load(), "old-cloud binding must never be probed")
	// 3 MintToken + 1 GetMyself + 2 GetProject = 6 paced Atlassian calls
	assert.Equal(t, int32(6), pacer.calls.Load())

	// Verify ASA OK was refreshed and MCP status preserved.
	gotOK, err := st.GetJiraServiceAccount(ctx, asaOK)
	require.NoError(t, err)
	assert.Equal(t, store.JiraASAStateOK, gotOK.Status.State)
	assert.Equal(t, "Renamed ASA", gotOK.DisplayName)
	assert.Equal(t, []string{"read:jira-work", "write:jira-work", "read:jira-user"}, gotOK.GrantedScopes)
	require.NotNil(t, gotOK.Status.MCPOK)
	assert.True(t, *gotOK.Status.MCPOK, "existing MCP status must be preserved")

	// Verify ASA fail became auth_failed.
	gotFail, err := st.GetJiraServiceAccount(ctx, asaFail)
	require.NoError(t, err)
	assert.Equal(t, store.JiraASAStateAuthFailed, gotFail.Status.State)
	assert.Equal(t, ErrCodeASAAuthFailed, gotFail.Status.LastErrorCode)

	// Verify transient error did NOT flip ASA to auth_failed.
	gotTrans, err := st.GetJiraServiceAccount(ctx, asaTransient)
	require.NoError(t, err)
	assert.Equal(t, store.JiraASAStateOK, gotTrans.Status.State)

	// Verify bindings: 10001 renamed & error cleared, 10002 marked proof_failed (NOT deleted), 10099 untouched.
	bindings, err := st.ListJiraProjectBindings(ctx, proj1)
	require.NoError(t, err)
	require.Len(t, bindings, 3, "failing bindings must never be deleted by the sweep")
	byID := map[string]store.JiraProjectBinding{}
	for _, b := range bindings {
		byID[b.JiraProjectID] = b
	}
	assert.Equal(t, "ENG_RENAMED", byID["10001"].JiraProjectKey)
	assert.Empty(t, byID["10001"].LastErrorCode)
	assert.Equal(t, ErrCodeProjectNotVisible, byID["10002"].LastErrorCode)
	assert.Equal(t, "cloud-OLD", byID["10099"].CloudID)
	assert.Equal(t, "LEGACY", byID["10099"].JiraProjectKey)
	assert.True(t, byID["10099"].CheckedAt.Equal(oldCheck), "old-cloud binding must remain untouched")
}

func TestHealthSweeper_ConcurrentReassignmentDropsStaleProof(t *testing.T) {
	ctx := context.Background()
	st := newFakeLinkStore()
	asa1 := uuid.NewString()
	asa2 := uuid.NewString()
	proj1 := uuid.NewString()
	t0 := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)

	st.asas[asa1] = store.JiraServiceAccount{
		ID: asa1, Name: "asa-1", ClientID: "cid-1", AccountID: "acc-1",
		Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &t0},
	}
	st.asas[asa2] = store.JiraServiceAccount{
		ID: asa2, Name: "asa-2", ClientID: "cid-2", AccountID: "acc-2",
		Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &t0},
	}
	st.links[proj1] = store.JiraProjectLink{
		ProjectID: proj1, ServiceAccountID: asa1, AccessLevel: store.JiraAccessLevelRead, Updated: t0,
	}
	st.bindings[proj1] = map[string]store.JiraProjectBinding{
		"10001": {
			ID: uuid.NewString(), ProjectID: proj1, CloudID: "cloud-A",
			JiraProjectID: "10001", JiraProjectKey: "ENG",
			VerifiedServiceAccountID: asa1, CheckedAt: &t0,
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600, "scope": "read:jira-work"})
		case "/ex/jira/cloud-A/rest/api/3/myself":
			_ = json.NewEncoder(w).Encode(map[string]any{"accountId": "acc-1", "displayName": "ASA 1", "active": true})
		case "/ex/jira/cloud-A/rest/api/3/project/10001":
			// Simulate concurrent reassignment of proj1 from asa1 -> asa2 while
			// asa1's GetProject proof is in flight.
			st.mu.Lock()
			l := st.links[proj1]
			l.ServiceAccountID = asa2
			st.links[proj1] = l
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "10001", "key": "ENG_STALE", "name": "Eng"})
		}
	}))
	defer ts.Close()

	now := t0.Add(6 * time.Hour)
	sweeper := NewHealthSweeper(HealthSweeperConfig{
		Store: st,
		Client: NewClient(ClientConfig{
			Endpoints:                  Endpoints{AuthURL: ts.URL, APIBaseURL: ts.URL},
			HTTPClient:                 ts.Client(),
			Now:                        func() time.Time { return now },
			AllowNonAtlassianEndpoints: true,
		}),
		Credentials: func(_ context.Context, id string) (string, string, error) {
			return st.asas[id].ClientID, "sec", nil
		},
		SiteConfigFunc: func(context.Context) SiteConfig {
			return SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: "cloud-A"}
		},
		EnabledFunc: func() bool { return true },
		Pacer:       NoopPacer{},
		Now:         func() time.Time { return now },
	})

	sum := sweeper.RunOnce(ctx)
	assert.Equal(t, 1, sum.BindingsStaleSkipped, "stale proof after reassignment must be dropped")
	assert.Equal(t, 0, sum.BindingsOK)

	bindings, err := st.ListJiraProjectBindings(ctx, proj1)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	assert.Equal(t, "ENG", bindings[0].JiraProjectKey, "stale sweep must not overwrite binding after reassignment")
	assert.Equal(t, asa1, bindings[0].VerifiedServiceAccountID)
}

func TestHealthSweeper_OrphanSecretReconcileRespectsGraceWindow(t *testing.T) {
	ctx := context.Background()
	st := newFakeLinkStore()
	liveASA := uuid.NewString()
	oldOrphan := uuid.NewString()
	recentOrphan := uuid.NewString()

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	st.asas[liveASA] = store.JiraServiceAccount{
		ID: liveASA, Name: "live", ClientID: "cid", AccountID: "acc",
	}

	orphans := &fakeOrphanSecretStore{
		secrets: []OrphanSecretMeta{
			{Name: "jira.asa." + liveASA + ".client_secret", ASAID: liveASA, Field: "client_secret", Updated: now.Add(-2 * time.Hour)},
			{Name: "jira.asa." + oldOrphan + ".client_secret", ASAID: oldOrphan, Field: "client_secret", Updated: now.Add(-15 * time.Minute)},
			{Name: "jira.asa." + recentOrphan + ".client_secret", ASAID: recentOrphan, Field: "client_secret", Updated: now.Add(-2 * time.Minute)},
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/oauth/token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600, "scope": "read:jira-work"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"accountId": "acc", "displayName": "Live", "active": true})
	}))
	defer ts.Close()

	sweeper := NewHealthSweeper(HealthSweeperConfig{
		Store: st,
		Client: NewClient(ClientConfig{
			Endpoints:                  Endpoints{AuthURL: ts.URL, APIBaseURL: ts.URL},
			HTTPClient:                 ts.Client(),
			AllowNonAtlassianEndpoints: true,
		}),
		Credentials: func(context.Context, string) (string, string, error) { return "cid", "sec", nil },
		SiteConfigFunc: func(context.Context) SiteConfig {
			return SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: "cloud-A"}
		},
		EnabledFunc:       func() bool { return true },
		OrphanSecrets:     orphans,
		OrphanGraceWindow: 10 * time.Minute,
		Pacer:             NoopPacer{},
		Now:               func() time.Time { return now },
	})

	sum := sweeper.RunOnce(ctx)
	assert.Equal(t, 1, sum.OrphanSecretsDeleted)
	assert.Equal(t, 1, sum.OrphanSecretsSkippedRecent)
	assert.Equal(t, []string{oldOrphan + ":client_secret"}, orphans.deleted)
}

func TestIntervalPacer_EnforcesMinimumSpacing(t *testing.T) {
	p := NewIntervalPacer(25*time.Millisecond, time.Now)
	start := time.Now()
	require.NoError(t, p.Wait(context.Background()))
	require.NoError(t, p.Wait(context.Background()))
	require.NoError(t, p.Wait(context.Background()))
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, 45*time.Millisecond, "3 calls at 25ms spacing must take >= ~50ms")
}

type hookOrphanSecretStore struct {
	onList func()
}

func (h *hookOrphanSecretStore) ListJiraASASecrets(_ context.Context) ([]OrphanSecretMeta, error) {
	if h.onList != nil {
		h.onList()
	}
	return nil, nil
}

func (h *hookOrphanSecretStore) DeleteJiraASASecret(_ context.Context, _, _ string) error {
	return nil
}

func TestHealthSweeper_SiteChangeDuringOrphanReconcileSetsAbortedAndInvalidScopeNotAuthFailed(t *testing.T) {
	ctx := context.Background()

	// 1. Site change landing during orphan-secret reconciliation (both with
	// ASAs present and with 0 ASAs) must set AbortedSiteChanged=true.
	for _, numASAs := range []int{0, 1} {
		name := "with_0_ASAs"
		if numASAs == 1 {
			name = "with_1_ASA"
		}
		t.Run("site_change_in_orphan_reconcile_"+name, func(t *testing.T) {
			st := newFakeLinkStore()
			if numASAs == 1 {
				asaID := uuid.NewString()
				st.asas[asaID] = store.JiraServiceAccount{
					ID: asaID, Name: "asa-1", ClientID: "cid-1", AccountID: "acc-1",
				}
			}

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/oauth/token" {
					_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600, "scope": "read:jira-work"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"accountId": "acc-1", "displayName": "ASA", "active": true})
			}))
			defer ts.Close()

			var mu sync.Mutex
			currentCloud := "cloud-B"
			sweeper := NewHealthSweeper(HealthSweeperConfig{
				Store: st,
				Client: NewClient(ClientConfig{
					Endpoints:                  Endpoints{AuthURL: ts.URL, APIBaseURL: ts.URL},
					HTTPClient:                 ts.Client(),
					AllowNonAtlassianEndpoints: true,
				}),
				Credentials: func(context.Context, string) (string, string, error) { return "cid-1", "sec", nil },
				SiteConfigFunc: func(context.Context) SiteConfig {
					mu.Lock()
					defer mu.Unlock()
					return SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: currentCloud}
				},
				EnabledFunc: func() bool { return true },
				OrphanSecrets: &hookOrphanSecretStore{
					onList: func() {
						mu.Lock()
						currentCloud = "cloud-A"
						mu.Unlock()
					},
				},
				Pacer: NoopPacer{},
			})

			sum := sweeper.RunOnce(ctx)
			assert.True(t, sum.AbortedSiteChanged, "site change during orphan reconcile must set AbortedSiteChanged")
		})
	}

	// 2. invalid_scope on MintToken preserves ASA state and does NOT increment ASAsAuthFailed.
	t.Run("invalid_scope_not_counted_as_auth_failed", func(t *testing.T) {
		st := newFakeLinkStore()
		asaID := uuid.NewString()
		t0 := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
		st.asas[asaID] = store.JiraServiceAccount{
			ID: asaID, Name: "asa-scope", ClientID: "cid-scope", AccountID: "acc-scope",
			Status: store.JiraServiceAccountStatus{State: store.JiraASAStateOK, CheckedAt: &t0},
		}

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_scope"}`))
		}))
		defer ts.Close()

		now := t0.Add(time.Hour)
		sweeper := NewHealthSweeper(HealthSweeperConfig{
			Store: st,
			Client: NewClient(ClientConfig{
				Endpoints:                  Endpoints{AuthURL: ts.URL, APIBaseURL: ts.URL},
				HTTPClient:                 ts.Client(),
				Now:                        func() time.Time { return now },
				AllowNonAtlassianEndpoints: true,
			}),
			Credentials:    func(context.Context, string) (string, string, error) { return "cid-scope", "sec", nil },
			SiteConfigFunc: func(context.Context) SiteConfig { return SiteConfig{SiteURL: "https://acme.atlassian.net", CloudID: "cloud-A"} },
			EnabledFunc:    func() bool { return true },
			Pacer:          NoopPacer{},
			Now:            func() time.Time { return now },
		})

		sum := sweeper.RunOnce(ctx)
		assert.Equal(t, 0, sum.ASAsAuthFailed, "invalid_scope must not increment ASAsAuthFailed")
		got, err := st.GetJiraServiceAccount(ctx, asaID)
		require.NoError(t, err)
		assert.Equal(t, store.JiraASAStateOK, got.Status.State, "invalid_scope must preserve existing ASA state")
		assert.Equal(t, ErrCodeInvalidScope, got.Status.LastErrorCode)
	})
}
