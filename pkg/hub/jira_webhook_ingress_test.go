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
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	trigjira "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/jira"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	testJiraWebhookSiteURL      = "https://acme.atlassian.net"
	testJiraWebhookCloudID      = "11111111-1111-4111-8111-111111111111"
	testJiraWebhookOtherCloudID = "22222222-2222-4222-8222-222222222222"
	testJiraWebhookSecret       = "jira-current-signing-secret-256-bits"
	testJiraPrevSecret          = "jira-previous-signing-secret-256-bits"
)

func signJiraPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func makeJiraIssuePayload(ts time.Time, eventName, selfURL, jiraProjID, jiraProjKey, issueKey, actorAccountID string) []byte {
	projBlock := ""
	if jiraProjID != "" || jiraProjKey != "" {
		projBlock = fmt.Sprintf(`,"project":{"id":%q,"key":%q,"name":"Project"}`, jiraProjID, jiraProjKey)
	}
	selfBlock := ""
	if selfURL != "" {
		selfBlock = fmt.Sprintf(`"self":%q,`, selfURL)
	}
	return []byte(fmt.Sprintf(`{
		"webhookEvent": %q,
		"timestamp": %d,
		"user": {"accountId": %q, "accountType": "atlassian", "displayName": "Test User"},
		"issue": {
			"id": "50001",
			%s
			"key": %q,
			"fields": {
				"summary": "Fix webhook routing",
				"status": {"id": "1", "name": "Open"},
				"issuetype": {"id": "10001", "name": "Bug"},
				"priority": {"id": "2", "name": "High"},
				"labels": ["backend"]
				%s
			}
		}
	}`, eventName, ts.UnixMilli(), actorAccountID, selfBlock, issueKey, projBlock))
}

func makeJiraCommentUpdatedPayload(ts time.Time, selfURL, jiraProjID, jiraProjKey, authorID, updateAuthorID string) []byte {
	return []byte(fmt.Sprintf(`{
		"webhookEvent": "comment_updated",
		"timestamp": %d,
		"user": {"accountId": "712020:top-user", "accountType": "atlassian"},
		"issue": {
			"id": "50002",
			"self": %q,
			"key": "%s-2",
			"fields": {
				"summary": "Comment update test",
				"project": {"id": %q, "key": %q}
			}
		},
		"comment": {
			"id": "9001",
			"author": {"accountId": %q, "accountType": "atlassian"},
			"updateAuthor": {"accountId": %q, "accountType": "atlassian"},
			"body": "Edited comment"
		}
	}`, ts.UnixMilli(), selfURL, jiraProjKey, jiraProjID, jiraProjKey, authorID, updateAuthorID))
}

type jiraTestHarness struct {
	srv      *Server
	store    store.Store
	now      time.Time
	auditBuf *bytes.Buffer
}

func newJiraWebhookTestHarness(t *testing.T) *jiraTestHarness {
	t.Helper()
	srv, s := testServer(t)
	h := &jiraTestHarness{
		srv:      srv,
		store:    s,
		now:      time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
		auditBuf: &bytes.Buffer{},
	}
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.Triggers:        true,
		experiments.JiraIntegration: true,
		experiments.JiraTriggers:    true,
	})
	srv.jiraWebhookIngress.nowFn = func() time.Time { return h.now }
	srv.jiraWebhookIngress.auditLogger = slog.New(slog.NewJSONHandler(h.auditBuf, nil))
	srv.jiraNowFn = func() time.Time { return h.now }

	h.setSiteConfig(testJiraWebhookSiteURL, testJiraWebhookCloudID, true)
	h.setWebhookSecret(t, testJiraWebhookSecret)
	return h
}

func (h *jiraTestHarness) setSiteConfig(siteURL, cloudID string, webhooksEnabled bool) {
	h.srv.mu.Lock()
	h.srv.config.JiraConfig = JiraServerConfig{
		SiteURL:         siteURL,
		CloudID:         cloudID,
		WebhooksEnabled: webhooksEnabled,
	}
	h.srv.mu.Unlock()
}

func (h *jiraTestHarness) setWebhookSecret(t *testing.T, secret string) {
	t.Helper()
	require.NoError(t, h.srv.setHubSecret(context.Background(), JiraSecretWebhookSecret, secret, "Jira webhook signing secret", "admin"))
}

func (h *jiraTestHarness) setPreviousWebhookSecret(t *testing.T, secret string, expiresAt time.Time) {
	t.Helper()
	require.NoError(t, h.srv.setHubSecret(context.Background(), JiraSecretWebhookSecretPrevious, secret, formatJiraPreviousSecretDescription(expiresAt), "admin"))
}

func (h *jiraTestHarness) seedASA(t *testing.T, name, accountID, state string) *store.JiraServiceAccount {
	t.Helper()
	sa := &store.JiraServiceAccount{
		ID:            uuid.NewString(),
		Name:          name,
		ClientID:      "cid-" + name,
		AccountID:     accountID,
		DisplayName:   "ASA " + name,
		GrantedScopes: []string{"read:jira-work", "write:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: state},
	}
	require.NoError(t, h.store.CreateJiraServiceAccount(context.Background(), sa))
	h.srv.invalidateJiraSelfActorCache()
	return sa
}

func (h *jiraTestHarness) seedProjectLinkAndBinding(
	t *testing.T,
	slug string,
	asa *store.JiraServiceAccount,
	triggersEnabled bool,
	cloudID, jiraProjID, jiraProjKey, verifiedASAID, lastErrCode string,
) *store.Project {
	t.Helper()
	ctx := context.Background()
	proj := &store.Project{
		ID:   uuid.NewString(),
		Name: "Project " + slug,
		Slug: slug,
	}
	require.NoError(t, h.store.CreateProject(ctx, proj))
	if asa != nil {
		require.NoError(t, h.store.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
			ProjectID:        proj.ID,
			ServiceAccountID: asa.ID,
			AccessLevel:      store.JiraAccessLevelReadWrite,
			TriggersEnabled:  triggersEnabled,
		}))
		if jiraProjID != "" {
			if verifiedASAID == "" {
				verifiedASAID = asa.ID
			}
			_, err := h.store.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
				Kind:                     store.JiraLinkMutationBind,
				ExpectedServiceAccountID: asa.ID,
				Binding: &store.JiraProjectBinding{
					ProjectID:                proj.ID,
					CloudID:                  cloudID,
					JiraProjectID:            jiraProjID,
					JiraProjectKey:           jiraProjKey,
					VerifiedAt:               h.now,
					VerifiedServiceAccountID: verifiedASAID,
				},
				CheckedAt: h.now,
			})
			require.NoError(t, err)
			if lastErrCode != "" {
				_, err = h.store.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
					Kind:                     store.JiraLinkMutationVerify,
					ExpectedServiceAccountID: asa.ID,
					ProofServiceAccountID:    asa.ID,
					CheckedAt:                h.now.Add(time.Second),
					BindingProofs: []store.JiraBindingProofResult{{
						JiraProjectID: jiraProjID,
						CloudID:       cloudID,
						Succeeded:     false,
						LastErrorCode: lastErrCode,
					}},
				})
				require.NoError(t, err)
			}
		}
	}
	return proj
}

func (h *jiraTestHarness) postWebhook(body []byte, sig, deliveryID, contentType, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if sig != "" {
		req.Header.Set(trigjira.HeaderSignature, sig)
	}
	if deliveryID != "" {
		req.Header.Set(trigjira.HeaderWebhookIdentifier, deliveryID)
	}
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestJiraWebhookIngress_RefusalOrder(t *testing.T) {
	t.Run("404 when hub.jira_integration off (reaches handler unauthenticated)", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		setExperimentOverrides(t, h.srv, map[string]bool{
			experiments.Triggers:        true,
			experiments.JiraIntegration: false,
			experiments.JiraTriggers:    true,
		})
		body := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
		rec := h.postWebhook(body, signJiraPayload(testJiraWebhookSecret, body), "deliv-404", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("405 on GET", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/webhooks/jira", nil)
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		assert.Equal(t, http.MethodPost, rec.Header().Get("Allow"))
	})

	t.Run("503 content-free when unconfigured, webhooks_enabled=false, or secret missing", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			siteURL         string
			cloudID         string
			webhooksEnabled bool
			deleteSecret    bool
		}{
			{"no site_url", "", testJiraWebhookCloudID, true, false},
			{"no cloud_id", testJiraWebhookSiteURL, "", true, false},
			{"webhooks_enabled=false", testJiraWebhookSiteURL, testJiraWebhookCloudID, false, false},
			{"no secret", testJiraWebhookSiteURL, testJiraWebhookCloudID, true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newJiraWebhookTestHarness(t)
				h.setSiteConfig(tc.siteURL, tc.cloudID, tc.webhooksEnabled)
				if tc.deleteSecret {
					require.NoError(t, h.srv.deleteJiraHubSecret(context.Background(), JiraSecretWebhookSecret))
				}
				body := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
				rec := h.postWebhook(body, signJiraPayload(testJiraWebhookSecret, body), "deliv-503", "application/json", "203.0.113.10:1234")
				assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
				assert.NotContains(t, rec.Body.String(), testJiraWebhookSecret)
			})
		}
	})

	t.Run("415 on non-JSON Content-Type", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		body := []byte(`{"webhookEvent":"jira:issue_created"}`)
		rec := h.postWebhook(body, signJiraPayload(testJiraWebhookSecret, body), "deliv-415", "text/plain", "203.0.113.10:1234")
		assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	})

	t.Run("413 on body > 1 MiB", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		bigBody := bytes.Repeat([]byte("a"), int(JiraWebhookMaxBodyBytes)+16)
		rec := h.postWebhook(bigBody, signJiraPayload(testJiraWebhookSecret, bigBody), "deliv-413", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	t.Run("401 on missing/bad signature with per-IP rate-limited audit", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		body := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")

		rec1 := h.postWebhook(body, "", "deliv-401-1", "application/json", "203.0.113.20:1111")
		assert.Equal(t, http.StatusUnauthorized, rec1.Code)

		rec2 := h.postWebhook(body, signJiraPayload("wrong-secret", body), "deliv-401-2", "application/json", "203.0.113.20:2222")
		assert.Equal(t, http.StatusUnauthorized, rec2.Code)

		// Different IP gets its own audit line within the same minute.
		rec3 := h.postWebhook(body, signJiraPayload("wrong-secret", body), "deliv-401-3", "application/json", "203.0.113.21:3333")
		assert.Equal(t, http.StatusUnauthorized, rec3.Code)

		auditLines := strings.Split(strings.TrimSpace(h.auditBuf.String()), "\n")
		require.Len(t, auditLines, 2, "second failure from same IP must be suppressed; different IP audited")
		assert.Contains(t, auditLines[0], `"source_ip":"203.0.113.20"`)
		assert.Contains(t, auditLines[1], `"source_ip":"203.0.113.21"`)

		// After interval elapses, suppressed_count is reported for 203.0.113.20.
		h.now = h.now.Add(2 * time.Minute)
		rec4 := h.postWebhook(body, signJiraPayload("wrong-secret", body), "deliv-401-4", "application/json", "203.0.113.20:4444")
		assert.Equal(t, http.StatusUnauthorized, rec4.Code)
		assert.Contains(t, h.auditBuf.String(), `"suppressed_count":1`)
	})

	t.Run("previous secret rotation: unexpired accepted, expired refused", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		asa := h.seedASA(t, "rot-asa", "712020:asa-rot", store.JiraASAStateOK)
		h.seedProjectLinkAndBinding(t, "rot-proj", asa, true, testJiraWebhookCloudID, "10001", "ENG", asa.ID, "")

		// Unexpired previous secret -> 202 queued.
		h.setPreviousWebhookSecret(t, testJiraPrevSecret, h.now.Add(time.Hour))
		body1 := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
		rec := h.postWebhook(body1, signJiraPayload(testJiraPrevSecret, body1), "deliv-prev-ok", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusAccepted, rec.Code)

		// Expired previous secret -> 401.
		h.setPreviousWebhookSecret(t, testJiraPrevSecret, h.now.Add(-time.Minute))
		body2 := makeJiraIssuePayload(h.now, trigjira.EventIssueUpdated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
		rec = h.postWebhook(body2, signJiraPayload(testJiraPrevSecret, body2), "deliv-prev-exp", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("200 ignored when hub.jira_triggers is off", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		setExperimentOverrides(t, h.srv, map[string]bool{
			experiments.Triggers:        true,
			experiments.JiraIntegration: true,
			experiments.JiraTriggers:    false,
		})
		body := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
		rec := h.postWebhook(body, signJiraPayload(testJiraWebhookSecret, body), "deliv-flag-off", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), `"status":"ignored"`)
	})

	t.Run("400 when X-Atlassian-Webhook-Identifier missing", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		body := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
		rec := h.postWebhook(body, signJiraPayload(testJiraWebhookSecret, body), "", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("503 Retry-After: 5 when verified rate limit exceeded", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		h.srv.jiraWebhookIngress.bucketBurst = 1
		h.srv.jiraWebhookIngress.bucketRate = 0.01

		body1 := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
		rec1 := h.postWebhook(body1, signJiraPayload(testJiraWebhookSecret, body1), "deliv-rl-1", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusAccepted, rec1.Code)

		body2 := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50002", "10001", "ENG", "ENG-2", "712020:human")
		rec2 := h.postWebhook(body2, signJiraPayload(testJiraWebhookSecret, body2), "deliv-rl-2", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusServiceUnavailable, rec2.Code)
		assert.Equal(t, "5", rec2.Header().Get("Retry-After"))
	})

	t.Run("400 on stale timestamp both directions", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		for _, tc := range []struct {
			name string
			ts   time.Time
		}{
			{"too old (>6h)", h.now.Add(-6*time.Hour - time.Second)},
			{"too far in future (>5m)", h.now.Add(5*time.Minute + time.Second)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := makeJiraIssuePayload(tc.ts, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
				rec := h.postWebhook(body, signJiraPayload(testJiraWebhookSecret, body), "deliv-stale-"+tc.name, "application/json", "203.0.113.10:1234")
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Contains(t, rec.Body.String(), `"invalid_request"`)
			})
		}
	})

	t.Run("202 skipped on unsupported event family", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		body := []byte(fmt.Sprintf(`{"webhookEvent":"worklog_created","timestamp":%d}`, h.now.UnixMilli()))
		rec := h.postWebhook(body, signJiraPayload(testJiraWebhookSecret, body), "deliv-unsup", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusAccepted, rec.Code)
		var resp source.AcceptedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, source.RouteStatusSkipped, resp.Status)
		assert.Equal(t, trigjira.IgnoreReasonUnsupportedEvent, resp.Reason)
	})

	t.Run("202 skipped + audit on site mismatch and missing issue.self", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		wrongSelf := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, "https://evil.atlassian.net/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
		rec := h.postWebhook(wrongSelf, signJiraPayload(testJiraWebhookSecret, wrongSelf), "deliv-mismatch", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusAccepted, rec.Code)
		var resp source.AcceptedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, source.RouteStatusSkipped, resp.Status)
		assert.Equal(t, trigjira.IgnoreReasonSiteMismatch, resp.Reason)
		assert.Contains(t, h.auditBuf.String(), `"reason":"site_mismatch"`)

		// Advance clock past audit window and test missing issue.self.
		h.now = h.now.Add(2 * time.Minute)
		h.auditBuf.Reset()
		missingSelf := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, "", "10001", "ENG", "ENG-1", "712020:human")
		rec = h.postWebhook(missingSelf, signJiraPayload(testJiraWebhookSecret, missingSelf), "deliv-missing-self", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusAccepted, rec.Code)
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, source.RouteStatusSkipped, resp.Status)
		assert.Equal(t, trigjira.IgnoreReasonSiteMismatch, resp.Reason)
		assert.Contains(t, h.auditBuf.String(), `missing or non-https issue.self reported as site_mismatch`)
	})

	t.Run("202 no_project on empty key when ProjectIDNeedsResolution and on unbound project", func(t *testing.T) {
		h := newJiraWebhookTestHarness(t)
		noKeyBody := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "", "", "", "712020:human")
		rec := h.postWebhook(noKeyBody, signJiraPayload(testJiraWebhookSecret, noKeyBody), "deliv-nokey", "application/json", "203.0.113.10:1234")
		assert.Equal(t, http.StatusAccepted, rec.Code)
		var resp source.AcceptedResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, source.RouteStatusNoProject, resp.Status)

		// Also verify GET /api/v1/jira readiness surfaces last_delivery_at and last_delivery_result.
		getRec := doJiraAdminReq(t, h.srv, http.MethodGet, "/api/v1/jira", nil)
		require.Equal(t, http.StatusOK, getRec.Code)
		var cfgResp JiraConfigResponse
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &cfgResp))
		require.NotNil(t, cfgResp.Readiness.LastDeliveryAt)
		assert.Equal(t, source.RouteStatusNoProject, cfgResp.Readiness.LastDeliveryResult)
	})
}

func TestJiraWebhookIngress_ReplayProtection(t *testing.T) {
	h := newJiraWebhookTestHarness(t)
	asa := h.seedASA(t, "rep-asa", "712020:asa-rep", store.JiraASAStateOK)
	p1 := h.seedProjectLinkAndBinding(t, "rep-p1", asa, true, testJiraWebhookCloudID, "10001", "ENG", asa.ID, "")
	p2 := h.seedProjectLinkAndBinding(t, "rep-p2", asa, true, testJiraWebhookCloudID, "10001", "ENG", asa.ID, "")

	body := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
	sig := signJiraPayload(testJiraWebhookSecret, body)

	// 1. First delivery queues one event per project.
	rec1 := h.postWebhook(body, sig, "Deliv-Replay-1", "application/json", "203.0.113.10:1234")
	require.Equal(t, http.StatusAccepted, rec1.Code)
	var resp1 source.AcceptedResponse
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &resp1))
	assert.Equal(t, source.RouteStatusQueued, resp1.Status)
	require.Len(t, resp1.Events, 2)

	// 2. Same identifier -> duplicate for both projects.
	rec2 := h.postWebhook(body, sig, "deliv-replay-1", "application/json", "203.0.113.10:1234")
	require.Equal(t, http.StatusAccepted, rec2.Code)
	var resp2 source.AcceptedResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
	assert.Equal(t, source.RouteStatusDuplicate, resp2.Status)
	require.Len(t, resp2.Events, 2)
	for _, ev := range resp2.Events {
		assert.Equal(t, source.TargetStatusDuplicate, ev.Status)
	}

	// 3. Same body with FRESH identifier -> duplicate per project via body_sha256.
	rec3 := h.postWebhook(body, sig, "deliv-replay-fresh-id", "application/json", "203.0.113.10:1234")
	require.Equal(t, http.StatusAccepted, rec3.Code)
	var resp3 source.AcceptedResponse
	require.NoError(t, json.Unmarshal(rec3.Body.Bytes(), &resp3))
	assert.Equal(t, source.RouteStatusDuplicate, resp3.Status)
	require.Len(t, resp3.Events, 2)
	for _, ev := range resp3.Events {
		assert.Equal(t, source.TargetStatusDuplicate, ev.Status)
	}

	// Confirm exactly 1 trigger_events row exists per project.
	ctx := context.Background()
	for _, pid := range []string{p1.ID, p2.ID} {
		list, err := h.store.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:  pid,
			SourceKind: store.TriggerSourceKindJira,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		assert.Len(t, list.Items, 1, "project %s must have exactly one trigger_event row", pid)
	}
}

func TestJiraWebhookIngress_FanOutIsolationKeyFallbackAndSelfDrop(t *testing.T) {
	h := newJiraWebhookTestHarness(t)
	asaOK := h.seedASA(t, "fan-ok", "712020:asa-shared", store.JiraASAStateOK)
	asaOther := h.seedASA(t, "fan-other", "712020:asa-other", store.JiraASAStateOK)
	asaFailed := h.seedASA(t, "fan-failed", "712020:asa-failed", store.JiraASAStateAuthFailed)

	// Eligible projects (both share asaOK).
	pOK1 := h.seedProjectLinkAndBinding(t, "fan-ok-1", asaOK, true, testJiraWebhookCloudID, "10001", "ENG", asaOK.ID, "")
	pOK2 := h.seedProjectLinkAndBinding(t, "fan-ok-2", asaOK, true, testJiraWebhookCloudID, "10001", "ENG", asaOK.ID, "")

	// Ineligible projects.
	pUnbound := h.seedProjectLinkAndBinding(t, "fan-unbound", asaOK, true, testJiraWebhookCloudID, "", "", "", "")
	pTrigOff := h.seedProjectLinkAndBinding(t, "fan-trig-off", asaOK, false, testJiraWebhookCloudID, "10001", "ENG", asaOK.ID, "")
	pASAFail := h.seedProjectLinkAndBinding(t, "fan-asa-fail", asaFailed, true, testJiraWebhookCloudID, "10001", "ENG", asaFailed.ID, "")
	pSiteMis := h.seedProjectLinkAndBinding(t, "fan-site-mis", asaOK, true, testJiraWebhookOtherCloudID, "10001", "ENG", asaOK.ID, "")
	pReproof := h.seedProjectLinkAndBinding(t, "fan-reproof", asaOK, true, testJiraWebhookCloudID, "10001", "ENG", asaOther.ID, "")
	pErrBind := h.seedProjectLinkAndBinding(t, "fan-err-bind", asaOK, true, testJiraWebhookCloudID, "10001", "ENG", asaOK.ID, "jira_project_not_visible")
	pOtherJP := h.seedProjectLinkAndBinding(t, "fan-other-jp", asaOK, true, testJiraWebhookCloudID, "10002", "OPS", asaOK.ID, "")

	// 1. Indexed fan-out by numeric jira_project_id "10001".
	body := makeJiraIssuePayload(h.now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
	rec := h.postWebhook(body, signJiraPayload(testJiraWebhookSecret, body), "deliv-fanout-1", "application/json", "203.0.113.10:1234")
	require.Equal(t, http.StatusAccepted, rec.Code)
	var resp source.AcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, source.RouteStatusQueued, resp.Status)
	require.Len(t, resp.Events, 2)

	gotPIDs := []string{resp.Events[0].ProjectID, resp.Events[1].ProjectID}
	assert.ElementsMatch(t, []string{pOK1.ID, pOK2.ID}, gotPIDs)

	ctx := context.Background()
	for _, ineligible := range []*store.Project{pUnbound, pTrigOff, pASAFail, pSiteMis, pReproof, pErrBind, pOtherJP} {
		list, err := h.store.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:  ineligible.ID,
			SourceKind: store.TriggerSourceKindJira,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		assert.Empty(t, list.Items, "ineligible project %s must receive 0 trigger_events", ineligible.Slug)
	}

	// 2. Key-only payload (fields.project omitted, issue.key="ENG-42") resolves by key and backfills project_id.
	keyOnlyBody := makeJiraIssuePayload(h.now, trigjira.EventIssueUpdated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "", "", "ENG-42", "712020:human")
	recKey := h.postWebhook(keyOnlyBody, signJiraPayload(testJiraWebhookSecret, keyOnlyBody), "deliv-keyonly-1", "application/json", "203.0.113.10:1234")
	require.Equal(t, http.StatusAccepted, recKey.Code)
	var respKey source.AcceptedResponse
	require.NoError(t, json.Unmarshal(recKey.Body.Bytes(), &respKey))
	assert.Equal(t, source.RouteStatusQueued, respKey.Status)
	require.Len(t, respKey.Events, 2)

	evRow, err := h.store.GetTriggerEvent(ctx, respKey.Events[0].EventID)
	require.NoError(t, err)
	assert.Equal(t, "10001", evRow.Attributes["project_id"], "Finalize must backfill resolved jira_project_id for key-only payloads")

	// 3. Shared-ASA self-actor drop: comment_updated where updateAuthor is the shared ASA is dropped for BOTH projects.
	selfBody := makeJiraCommentUpdatedPayload(h.now, testJiraWebhookSiteURL+"/rest/api/3/issue/50002", "10001", "ENG", "712020:human", asaOK.AccountID)
	recSelf := h.postWebhook(selfBody, signJiraPayload(testJiraWebhookSecret, selfBody), "deliv-self-1", "application/json", "203.0.113.10:1234")
	require.Equal(t, http.StatusAccepted, recSelf.Code)
	var respSelf source.AcceptedResponse
	require.NoError(t, json.Unmarshal(recSelf.Body.Bytes(), &respSelf))
	assert.Equal(t, source.RouteStatusIgnored, respSelf.Status)
	assert.Equal(t, "self", respSelf.Reason)
	assert.Empty(t, respSelf.Events)

	// Confirm neither project received an event for the self comment.
	for _, pid := range []string{pOK1.ID, pOK2.ID} {
		list, err := h.store.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:  pid,
			SourceKind: store.TriggerSourceKindJira,
		}, store.ListOptions{Limit: 10})
		require.NoError(t, err)
		assert.Len(t, list.Items, 2, "project %s must still have only the 2 non-self events", pid)
	}
}

func TestJiraAuthorizer_ReadOnlyAndRevocation(t *testing.T) {
	h := newJiraWebhookTestHarness(t)
	ctx := context.Background()
	asa := h.seedASA(t, "authz-asa", "712020:asa-authz", store.JiraASAStateOK)
	proj := h.seedProjectLinkAndBinding(t, "authz-proj", asa, true, testJiraWebhookCloudID, "10001", "ENG", asa.ID, "")

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  proj.ID,
		SourceKind: store.TriggerSourceKindJira,
		SourceID:   testJiraWebhookCloudID,
		Attributes: map[string]string{"project_id": "10001"},
	}

	// Initially authorized.
	allowed, err := authorizeJiraEventSource(ctx, h.srv, ev)
	require.NoError(t, err)
	assert.True(t, allowed)

	// Site cloud_id changed -> derived site_mismatch -> refused (without modifying DB rows).
	h.setSiteConfig(testJiraWebhookSiteURL, testJiraWebhookOtherCloudID, true)
	allowed, err = authorizeJiraEventSource(ctx, h.srv, ev)
	require.NoError(t, err)
	assert.False(t, allowed)
	h.setSiteConfig(testJiraWebhookSiteURL, testJiraWebhookCloudID, true)

	// triggers_enabled turned off -> refused.
	_, err = h.store.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:            store.JiraLinkMutationSetTriggersEnabled,
		TriggersEnabled: false,
	})
	require.NoError(t, err)
	allowed, err = authorizeJiraEventSource(ctx, h.srv, ev)
	require.NoError(t, err)
	assert.False(t, allowed)

	// Re-enable triggers_enabled -> authorized again.
	_, err = h.store.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:            store.JiraLinkMutationSetTriggersEnabled,
		TriggersEnabled: true,
	})
	require.NoError(t, err)
	allowed, err = authorizeJiraEventSource(ctx, h.srv, ev)
	require.NoError(t, err)
	assert.True(t, allowed)

	// ASA state transitions to auth_failed -> refused.
	_, err = h.store.UpdateJiraServiceAccountStatus(ctx, asa.ID, store.JiraServiceAccountStatusUpdate{
		Status:    store.JiraServiceAccountStatus{State: store.JiraASAStateAuthFailed, LastErrorCode: "asa_auth_failed"},
		CheckedAt: h.now.Add(time.Minute),
	})
	require.NoError(t, err)
	allowed, err = authorizeJiraEventSource(ctx, h.srv, ev)
	require.NoError(t, err)
	assert.False(t, allowed)

	// Restore ASA to ok -> authorized again.
	_, err = h.store.UpdateJiraServiceAccountStatus(ctx, asa.ID, store.JiraServiceAccountStatusUpdate{
		Status:    store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		CheckedAt: h.now.Add(2 * time.Minute),
	})
	require.NoError(t, err)
	allowed, err = authorizeJiraEventSource(ctx, h.srv, ev)
	require.NoError(t, err)
	assert.True(t, allowed)

	// Binding removed -> refused.
	_, err = h.store.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:          store.JiraLinkMutationUnbind,
		JiraProjectID: "10001",
	})
	require.NoError(t, err)
	allowed, err = authorizeJiraEventSource(ctx, h.srv, ev)
	require.NoError(t, err)
	assert.False(t, allowed)

	// Link deleted -> refused.
	require.NoError(t, h.store.DeleteJiraProjectLink(ctx, proj.ID))
	allowed, err = authorizeJiraEventSource(ctx, h.srv, ev)
	require.NoError(t, err)
	assert.False(t, allowed)
}

func TestProjectJiraTriggerSettings_GetPutAuthzAndExperiment(t *testing.T) {
	h := newJiraWebhookTestHarness(t)
	ctx := context.Background()
	asa := h.seedASA(t, "set-asa", "712020:asa-set", store.JiraASAStateOK)
	unlinkedProj := h.seedProjectLinkAndBinding(t, "set-unlinked", nil, false, "", "", "", "", "")
	linkedProj := h.seedProjectLinkAndBinding(t, "set-linked", asa, false, testJiraWebhookCloudID, "10001", "ENG", asa.ID, "")

	// 1. GET unlinked -> {triggers_enabled: false, linked: false}.
	rec := doJiraAdminReq(t, h.srv, http.MethodGet, "/api/v1/projects/"+unlinkedProj.ID+"/trigger-sources/jira", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var resp ProjectJiraTriggerSettingsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.TriggersEnabled)
	assert.False(t, resp.Linked)

	// 2. PUT unlinked -> 409 jira_not_linked.
	rec = doJiraAdminReq(t, h.srv, http.MethodPut, "/api/v1/projects/"+unlinkedProj.ID+"/trigger-sources/jira", map[string]any{"triggers_enabled": true})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeJiraNotLinked)

	// 3. PUT linked -> enables triggers_enabled and persists.
	rec = doJiraAdminReq(t, h.srv, http.MethodPut, "/api/v1/projects/"+linkedProj.ID+"/trigger-sources/jira", map[string]any{"triggers_enabled": true})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.TriggersEnabled)
	assert.True(t, resp.Linked)

	link, err := h.store.GetJiraProjectLink(ctx, linkedProj.ID)
	require.NoError(t, err)
	assert.True(t, link.TriggersEnabled)

	// 4. PUT linked -> disables triggers_enabled.
	rec = doJiraAdminReq(t, h.srv, http.MethodPut, "/api/v1/projects/"+linkedProj.ID+"/trigger-sources/jira", map[string]any{"triggers_enabled": false})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.False(t, resp.TriggersEnabled)

	// 5. Agent identity refused on both GET and PUT (matching GitHub).
	agent := &store.Agent{ID: uuid.NewString(), Name: "agent-jira-set", Slug: "agent-jira-set", ProjectID: linkedProj.ID}
	require.NoError(t, h.store.CreateAgent(ctx, agent))
	agentToken, cred, err := h.srv.GetAgentTokenService().SignAgentToken(AgentTokenGrant{
		AgentID:   agent.ID,
		ProjectID: linkedProj.ID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
	}, "run-jira-settings")
	require.NoError(t, err)
	require.NoError(t, h.store.CreateAgentCredential(ctx, cred))

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		var bodyReader *bytes.Reader
		if method == http.MethodPut {
			bodyReader = bytes.NewReader([]byte(`{"triggers_enabled":true}`))
		} else {
			bodyReader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "/api/v1/projects/"+linkedProj.ID+"/trigger-sources/jira", bodyReader)
		req.Header.Set("Authorization", "Bearer "+agentToken)
		req.Header.Set("Content-Type", "application/json")
		aRec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(aRec, req)
		assert.Equal(t, http.StatusForbidden, aRec.Code, "agent must be refused on %s trigger-sources/jira", method)
	}

	// 6. Experiment off -> 404.
	setExperimentOverrides(t, h.srv, map[string]bool{
		experiments.Triggers:        true,
		experiments.JiraIntegration: true,
		experiments.JiraTriggers:    false,
	})
	rec = doJiraAdminReq(t, h.srv, http.MethodGet, "/api/v1/projects/"+linkedProj.ID+"/trigger-sources/jira", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestJiraTriggerAuthoring_CreateValidations(t *testing.T) {
	h := newJiraWebhookTestHarness(t)
	asa := h.seedASA(t, "auth-asa", "712020:asa-auth", store.JiraASAStateOK)
	linkedProj := h.seedProjectLinkAndBinding(t, "auth-linked", asa, true, testJiraWebhookCloudID, "10001", "ENG", asa.ID, "")
	unlinkedProj := h.seedProjectLinkAndBinding(t, "auth-unlinked", nil, false, "", "", "", "", "")

	agent := &store.Agent{ID: uuid.NewString(), Name: "target-agent", Slug: "target-agent", ProjectID: linkedProj.ID}
	require.NoError(t, h.store.CreateAgent(context.Background(), agent))

	baseReq := func(sourceID string) map[string]any {
		return map[string]any{
			"name": "jira-issue-notify",
			"source": map[string]any{
				"kind": store.TriggerSourceKindJira,
				"id":   sourceID,
			},
			"match": map[string]any{
				"types": []string{trigjira.TypeIssueCreated},
			},
			"action": map[string]any{
				"type":      store.TriggerActionMessage,
				"agentName": agent.Name,
				"message":   "Issue created",
			},
		}
	}

	// Non-empty source.id rejected (400).
	rec := doJiraAdminReq(t, h.srv, http.MethodPost, "/api/v1/projects/"+linkedProj.ID+"/triggers", baseReq("10001"))
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Unlinked project rejected (409 jira_not_linked).
	agentUnlinked := &store.Agent{ID: uuid.NewString(), Name: "target-unlinked", Slug: "target-unlinked", ProjectID: unlinkedProj.ID}
	require.NoError(t, h.store.CreateAgent(context.Background(), agentUnlinked))
	unlinkedBody := baseReq("")
	unlinkedBody["action"].(map[string]any)["agentName"] = agentUnlinked.Name
	rec = doJiraAdminReq(t, h.srv, http.MethodPost, "/api/v1/projects/"+unlinkedProj.ID+"/triggers", unlinkedBody)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeJiraNotLinked)

	// Linked + ASA ok + verified binding succeeds (201).
	rec = doJiraAdminReq(t, h.srv, http.MethodPost, "/api/v1/projects/"+linkedProj.ID+"/triggers", baseReq(""))
	assert.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())

	// hub.jira_triggers off -> 400 experiment_disabled.
	setExperimentOverrides(t, h.srv, map[string]bool{
		experiments.Triggers:        true,
		experiments.JiraIntegration: true,
		experiments.JiraTriggers:    false,
	})
	rec = doJiraAdminReq(t, h.srv, http.MethodPost, "/api/v1/projects/"+linkedProj.ID+"/triggers", baseReq(""))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), ErrCodeExperimentDisabled)
}

func TestJiraTransientSiteConfigErrors(t *testing.T) {
	ctx := context.Background()
	dbErr := errors.New("database temporarily unavailable")

	newFaultEnv := func(t *testing.T, onGetHubSetting func(context.Context, store.Store, string) (*store.HubSetting, error)) (*Server, store.Store, *store.Project, *storeFaultSwitch) {
		t.Helper()
		srv, rawStore, hooks, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				Fault: f,
				OnGetHubSetting: func(ctx context.Context, section string) (*store.HubSetting, error) {
					return onGetHubSetting(ctx, inner, section)
				},
			}
		})
		expRaw, err := json.Marshal(map[string]map[string]bool{
			"overrides": {
				experiments.Triggers:        true,
				experiments.JiraIntegration: true,
				experiments.JiraTriggers:    true,
			},
		})
		require.NoError(t, err)
		_, err = rawStore.UpsertHubSetting(ctx, "experiments", json.RawMessage(expRaw), "test", -1, "managed")
		require.NoError(t, err)
		ops := NewOperationalSettings(hooks, emptyKoanf(), emptyKoanf())
		_, err = ops.Refresh(ctx)
		require.NoError(t, err)
		srv.SetOperationalSettings(ops)
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, testJiraWebhookSecret, "Jira webhook signing secret", "admin"))

		asa := &store.JiraServiceAccount{
			ID:            uuid.NewString(),
			Name:          "trans-asa",
			ClientID:      "cid-trans",
			AccountID:     "712020:asa-trans",
			DisplayName:   "Trans ASA",
			GrantedScopes: []string{"read:jira-work", "write:jira-work"},
			Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
		}
		require.NoError(t, rawStore.CreateJiraServiceAccount(ctx, asa))
		proj := &store.Project{ID: uuid.NewString(), Name: "TransProj", Slug: "trans-proj-" + uuid.NewString()[:8]}
		require.NoError(t, rawStore.CreateProject(ctx, proj))
		require.NoError(t, rawStore.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
			ProjectID:        proj.ID,
			ServiceAccountID: asa.ID,
			AccessLevel:      store.JiraAccessLevelReadWrite,
			TriggersEnabled:  true,
		}))
		_, err = rawStore.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
			Kind:                     store.JiraLinkMutationBind,
			ExpectedServiceAccountID: asa.ID,
			Binding: &store.JiraProjectBinding{
				ProjectID:                proj.ID,
				CloudID:                  testJiraWebhookCloudID,
				JiraProjectID:            "10001",
				JiraProjectKey:           "ENG",
				VerifiedAt:               time.Now().UTC(),
				VerifiedServiceAccountID: asa.ID,
			},
			CheckedAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		agent := &store.Agent{ID: uuid.NewString(), Name: "trans-agent", Slug: "trans-agent", ProjectID: proj.ID}
		require.NoError(t, rawStore.CreateAgent(ctx, agent))
		return srv, rawStore, proj, fault
	}

	t.Run("transient DB error returns retryable error in authorizer, 500 in authoring, 500 in webhook ingress", func(t *testing.T) {
		srv, _, proj, fault := newFaultEnv(t, func(ctx context.Context, inner store.Store, section string) (*store.HubSetting, error) {
			if section == "jira" {
				return nil, dbErr
			}
			return inner.GetHubSetting(ctx, section)
		})
		fault.Arm()

		// Authorizer must return non-nil error (retryable), never (false, nil).
		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  proj.ID,
			SourceKind: store.TriggerSourceKindJira,
			SourceID:   testJiraWebhookCloudID,
			Attributes: map[string]string{"project_id": "10001"},
		}
		allowed, err := authorizeJiraEventSource(ctx, srv, ev)
		assert.False(t, allowed)
		require.Error(t, err)
		assert.ErrorIs(t, err, dbErr)

		// Authoring must answer 500 (not 409 jira_not_linked).
		createBody := map[string]any{
			"name":   "jira-trans-err",
			"source": map[string]any{"kind": store.TriggerSourceKindJira, "id": ""},
			"match":  map[string]any{"types": []string{trigjira.TypeIssueCreated}},
			"action": map[string]any{"type": store.TriggerActionMessage, "agentName": "trans-agent", "message": "hi"},
		}
		rec := doJiraAdminReq(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/triggers", createBody)
		assert.Equal(t, http.StatusInternalServerError, rec.Code, "transient GetHubSetting error must return 500, got %d: %s", rec.Code, rec.Body.String())

		// Webhook ingress must answer 500 (not 503 "not configured").
		body := makeJiraIssuePayload(time.Now().UTC(), trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(trigjira.HeaderSignature, signJiraPayload(testJiraWebhookSecret, body))
		req.Header.Set(trigjira.HeaderWebhookIdentifier, "deliv-trans-500")
		whRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(whRec, req)
		assert.Equal(t, http.StatusInternalServerError, whRec.Code, "transient GetHubSetting error at ingress must return 500, got %d: %s", whRec.Code, whRec.Body.String())
	})

	t.Run("context.Canceled returns non-nil error from authorizer and non-409 from authoring", func(t *testing.T) {
		srv, _, proj, fault := newFaultEnv(t, func(ctx context.Context, inner store.Store, section string) (*store.HubSetting, error) {
			if section == "jira" {
				return nil, context.Canceled
			}
			return inner.GetHubSetting(ctx, section)
		})
		fault.Arm()

		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  proj.ID,
			SourceKind: store.TriggerSourceKindJira,
			SourceID:   testJiraWebhookCloudID,
			Attributes: map[string]string{"project_id": "10001"},
		}
		allowed, err := authorizeJiraEventSource(ctx, srv, ev)
		assert.False(t, allowed)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)

		// Authoring hook must not return 409 jira_not_linked on context.Canceled.
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/triggers", nil)
		ok := srv.authorizeJiraTriggerSource(w, req, proj, "")
		assert.False(t, ok)
		assert.NotEqual(t, http.StatusConflict, w.Code)
	})
}

func TestProjectJiraTriggerSettings_ScopedTokensAndRBAC(t *testing.T) {
	srv, s := testServer(t)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.Triggers:        true,
		experiments.JiraIntegration: true,
		experiments.JiraTriggers:    true,
	})

	ctx := context.Background()
	ownerID := tid("jira-tok-owner")
	projID := tid("jira-tok-proj")
	otherProjID := tid("jira-tok-other")
	createRS1Project(t, s, projID, ownerID)
	require.NoError(t, s.CreateProject(ctx, &store.Project{
		ID:      otherProjID,
		Name:    "jira-tok-other",
		Slug:    "jira-tok-other",
		Created: time.Now(),
		Updated: time.Now(),
	}))
	bindProjectRoleForGitHubTriggerTest(t, s, otherProjID, ownerID, store.ProjectRoleOwner)

	// Link projID to a Jira ASA so PUT succeeds when authorized.
	asa := &store.JiraServiceAccount{
		ID:            uuid.NewString(),
		Name:          "jira-tok-asa",
		ClientID:      "cid-jira-tok",
		AccountID:     "712020:asa-tok",
		DisplayName:   "Tok ASA",
		GrantedScopes: []string{"read:jira-work", "write:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, s.CreateJiraServiceAccount(ctx, asa))
	require.NoError(t, s.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        projID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		TriggersEnabled:  false,
	}))

	// 1. Non-admin project reader (viewer): GET 200, PUT 403.
	viewerUser := createUserForGitHubTriggerTest(t, s, "jira-set-viewer", store.UserRoleMember)
	bindProjectRoleForGitHubTriggerTest(t, s, projID, viewerUser.ID, store.ProjectRoleViewer)

	// 2. Non-member user: GET 403, PUT 403.
	nonMemberUser := createUserForGitHubTriggerTest(t, s, "jira-set-nonmember", store.UserRoleMember)

	path := "/api/v1/projects/" + projID + "/trigger-sources/jira"
	putEnabled := true
	putBody := ProjectJiraTriggerSettingsUpdateRequest{TriggersEnabled: &putEnabled}
	putBodyBytes, err := json.Marshal(putBody)
	require.NoError(t, err)

	rec := doRawTriggerSettingsAsUser(t, srv, viewerUser, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, "project viewer must be allowed GET: %s", rec.Body.String())

	rec = doRawTriggerSettingsAsUser(t, srv, viewerUser, http.MethodPut, path, putBodyBytes)
	assert.Equal(t, http.StatusForbidden, rec.Code, "project viewer must be refused PUT: %s", rec.Body.String())

	rec = doRawTriggerSettingsAsUser(t, srv, nonMemberUser, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "non-member must be refused GET: %s", rec.Body.String())

	rec = doRawTriggerSettingsAsUser(t, srv, nonMemberUser, http.MethodPut, path, putBodyBytes)
	assert.Equal(t, http.StatusForbidden, rec.Code, "non-member must be refused PUT: %s", rec.Body.String())

	// 3. Visitor identity refused on both GET and PUT.
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		var bodyReader *bytes.Reader
		if method == http.MethodPut {
			bodyReader = bytes.NewReader(putBodyBytes)
		} else {
			bodyReader = bytes.NewReader(nil)
		}
		vReq := httptest.NewRequest(method, path, bodyReader)
		vReq = vReq.WithContext(contextWithIdentity(vReq.Context(), &VisitorIdentity{userID: "vis-1"}))
		vRec := httptest.NewRecorder()
		srv.handleProjectJiraTriggerSettings(vRec, vReq, projID)
		assert.Equal(t, http.StatusForbidden, vRec.Code, "visitor must be refused on %s", method)
	}

	// 4. Scoped UATs (project-boundary, hub-boundary, cross-project).
	mintHub := func(scopes ...string) string {
		key, _, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(ownerID), CreateTokenParams{
			UserID: ownerID, Name: "jira-hub-" + tid("tok"), Boundary: hubBoundary(), Scopes: scopes,
		})
		require.NoError(t, mErr)
		return key
	}
	mintProj := func(targetProjID string, scopes ...string) string {
		key, _, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(ownerID), CreateTokenParams{
			UserID: ownerID, Name: "jira-proj-" + tid("tok"), Boundary: projectBoundary(targetProjID), Scopes: scopes,
		})
		require.NoError(t, mErr)
		return key
	}

	projReadTok := mintProj(projID, "project:read")
	projUpdateTok := mintProj(projID, "project:update")
	otherProjBothTok := mintProj(otherProjID, "project:read", "project:update")
	hubReadTok := mintHub("project:read")
	hubUpdateTok := mintHub("project:update")
	hubUnrelatedTok := mintHub("template:read")

	// GET requires project:read on a covering boundary (projID or hub).
	rec = doRequestWithToken(t, srv, projReadTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, srv, hubReadTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doRequestWithToken(t, srv, projUpdateTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "project:update without project:read must fail GET: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, otherProjBothTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "cross-project UAT must fail GET: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, hubUnrelatedTok, http.MethodGet, path, nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, "unrelated hub UAT must fail GET: %s", rec.Body.String())

	// PUT requires project:update on a covering boundary (projID or hub).
	rec = doRequestWithToken(t, srv, projReadTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "project:read without project:update must fail PUT: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, otherProjBothTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "cross-project UAT must fail PUT: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, hubUnrelatedTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, "unrelated hub UAT must fail PUT: %s", rec.Body.String())

	rec = doRequestWithToken(t, srv, projUpdateTok, http.MethodPut, path, putBody)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	putDisabled := false
	rec = doRequestWithToken(t, srv, hubUpdateTok, http.MethodPut, path, ProjectJiraTriggerSettingsUpdateRequest{TriggersEnabled: &putDisabled})
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 5. Unsupported methods return 405 Method Not Allowed with Allow: GET, PUT.
	for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodPatch} {
		rec = doRequestWithToken(t, srv, hubUpdateTok, method, path, nil)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "%s must return 405: %s", method, rec.Body.String())
		assert.Contains(t, rec.Header().Get("Allow"), http.MethodGet)
		assert.Contains(t, rec.Header().Get("Allow"), http.MethodPut)
	}
}

func TestJiraSelfActorCache_LostInvalidationRace(t *testing.T) {
	var calls int
	var srvRef *Server
	srv, rawStore, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListJiraServiceAccounts: func(ctx context.Context) ([]store.JiraServiceAccount, error) {
				calls++
				if calls == 1 {
					// Simulate an ASA pool write invalidating the cache while this
					// ListJiraServiceAccounts call is in flight.
					srvRef.invalidateJiraSelfActorCache()
					return []store.JiraServiceAccount{{AccountID: "712020:stale-asa"}}, nil
				}
				return inner.ListJiraServiceAccounts(ctx)
			},
		}
	})
	srvRef = srv
	fault.Arm()
	ctx := context.Background()

	// Seed the real ASA that represents the post-invalidation pool state.
	require.NoError(t, rawStore.CreateJiraServiceAccount(ctx, &store.JiraServiceAccount{
		ID:            uuid.NewString(),
		Name:          "fresh-asa",
		ClientID:      "cid-fresh",
		AccountID:     "712020:fresh-asa",
		DisplayName:   "Fresh ASA",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}))

	// First call returns the in-flight snapshot, but MUST NOT cache it because
	// generation changed while ListJiraServiceAccounts was in flight.
	first, err := srv.jiraSelfActorAccountIDs(ctx)
	require.NoError(t, err)
	assert.Contains(t, first, "712020:stale-asa")

	// Second call must re-query the store and observe the fresh ASA.
	second, err := srv.jiraSelfActorAccountIDs(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "stale snapshot must not have been cached after in-flight invalidation")
	assert.Contains(t, second, "712020:fresh-asa")
	assert.NotContains(t, second, "712020:stale-asa")
}

func TestJiraKeyFallbackTargets_IneligibleFirstBindingDoesNotHideEligibleSecond(t *testing.T) {
	ctx := context.Background()
	var byCloud []store.JiraProjectBinding

	srv, rawStore, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListJiraProjectBindingsByCloud: func(_ context.Context, _ string) ([]store.JiraProjectBinding, error) {
				return byCloud, nil
			},
		}
	})

	asa := &store.JiraServiceAccount{
		ID:            uuid.NewString(),
		Name:          "kf-asa",
		ClientID:      "cid-kf",
		AccountID:     "712020:asa-kf",
		DisplayName:   "KF ASA",
		GrantedScopes: []string{"read:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, rawStore.CreateJiraServiceAccount(ctx, asa))

	proj := &store.Project{ID: uuid.NewString(), Name: "KFProj", Slug: "kf-proj-" + uuid.NewString()[:8]}
	require.NoError(t, rawStore.CreateProject(ctx, proj))

	require.NoError(t, rawStore.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        proj.ID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelRead,
		TriggersEnabled:  true,
	}))

	// Same project has two bindings with key "ENG": first has a proof error
	// (ineligible), second is ok (eligible).
	byCloud = []store.JiraProjectBinding{
		{
			ID:                       uuid.NewString(),
			ProjectID:                proj.ID,
			CloudID:                  testJiraWebhookCloudID,
			JiraProjectID:            "10099",
			JiraProjectKey:           "ENG",
			VerifiedServiceAccountID: asa.ID,
			LastErrorCode:            "jira_project_not_visible",
		},
		{
			ID:                       uuid.NewString(),
			ProjectID:                proj.ID,
			CloudID:                  testJiraWebhookCloudID,
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedServiceAccountID: asa.ID,
		},
	}
	fault.Arm()

	reqState := &jiraWebhookRequestState{
		jiraProjectKey:         "ENG",
		projectNeedsResolution: true,
	}
	res := &jiraInstallationResolver{
		srv:      srv,
		cfg:      JiraServerConfig{SiteURL: testJiraWebhookSiteURL, CloudID: testJiraWebhookCloudID, WebhooksEnabled: true},
		reqState: reqState,
	}

	targets, err := res.Targets(ctx, source.Installation{ID: testJiraWebhookCloudID, Active: true}, nil)
	require.NoError(t, err)
	require.Len(t, targets, 1, "eligible second binding must not be hidden by ineligible first binding for the same project")
	assert.Equal(t, proj.ID, targets[0].ProjectID)
	assert.Equal(t, "10001", reqState.resolvedJiraProjectID)
}

func testBadAckAuthorizeCreate(_ http.ResponseWriter, _ *http.Request, _ *Server, _ *store.Project, _ string) (string, bool) {
	return "", true
}

func TestJiraTriggerAuthoring_AckCommentRefused(t *testing.T) {
	h := newJiraWebhookTestHarness(t)
	asa := h.seedASA(t, "ack-asa", "712020:asa-ack", store.JiraASAStateOK)
	proj := h.seedProjectLinkAndBinding(t, "ack-proj", asa, true, testJiraWebhookCloudID, "10001", "ENG", asa.ID, "")

	// Creating a jira dispatch_agent trigger with ackComment must be refused.
	createBody := map[string]any{
		"name":   "jira-ack-refused",
		"source": map[string]any{"kind": store.TriggerSourceKindJira, "id": ""},
		"match":  map[string]any{"types": []string{trigjira.TypeIssueCreated}},
		"action": map[string]any{
			"type":     store.TriggerActionDispatchAgent,
			"template": "default",
			"task":     "Handle Jira issue",
			"ackComment": map[string]any{
				"body": "Working on it",
			},
		},
	}
	rec := doJiraAdminReq(t, h.srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/triggers", createBody)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "jira dispatch_agent trigger with ackComment must be refused: %s", rec.Body.String())

	// Also pin the fail-closed guard in trigger_authz.go when a source kind
	// registers AckComment with ParsePayload set and AuthorizeAuthoring nil.
	const badAckKind = "test-nil-authz-ack"
	trigger.RegisterTestSourceKind(t, badAckKind, trigger.SourceKindPolicy{
		ReplayProtected:    true,
		AuthoringSupported: true,
	})
	RegisterTestTriggerSourceHub(t, badAckKind, TriggerSourceHubRegistration{
		Authoring: &TriggerSourceAuthoringHooks{
			AuthorizeCreate: testBadAckAuthorizeCreate,
		},
		AckComment: &TriggerSourceAckCommentHook{
			ParsePayload: testAckParsePayload,
			// AuthorizeAuthoring intentionally nil.
			AfterRecord: testAckAfterRecord,
		},
	})

	badAckBody := map[string]any{
		"name":   "bad-ack-refused",
		"source": map[string]any{"kind": badAckKind, "id": ""},
		"match":  map[string]any{"types": []string{"test.event"}},
		"action": map[string]any{
			"type":     store.TriggerActionDispatchAgent,
			"template": "default",
			"task":     "Run",
			"ackComment": map[string]any{
				"body": "Working on it",
			},
		},
	}
	recBad := doJiraAdminReq(t, h.srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/triggers", badAckBody)
	assert.Equal(t, http.StatusForbidden, recBad.Code, "AckComment with nil AuthorizeAuthoring must fail closed with 403: %s", recBad.Body.String())
}

func TestJiraWebhookIngress_TransientASAPoolErrorReturns500(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	dbErr := errors.New("asa pool db blip")

	var failASA atomic.Bool
	srv, rawStore, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
		return &hubstorefakes.HookStore{
			Store: inner,
			Fault: f,
			OnListJiraServiceAccounts: func(ctx context.Context) ([]store.JiraServiceAccount, error) {
				if failASA.Load() {
					return nil, dbErr
				}
				return inner.ListJiraServiceAccounts(ctx)
			},
		}
	})
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.Triggers:        true,
		experiments.JiraIntegration: true,
		experiments.JiraTriggers:    true,
	})
	srv.jiraWebhookIngress.nowFn = func() time.Time { return now }
	srv.jiraNowFn = func() time.Time { return now }
	srv.config.JiraConfig = JiraServerConfig{
		SiteURL:         testJiraWebhookSiteURL,
		CloudID:         testJiraWebhookCloudID,
		WebhooksEnabled: true,
	}
	require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, testJiraWebhookSecret, "Jira webhook signing secret", "admin"))

	asa := &store.JiraServiceAccount{
		ID:            uuid.NewString(),
		Name:          "pool-blip-asa",
		ClientID:      "cid-blip",
		AccountID:     "712020:asa-blip",
		DisplayName:   "Pool Blip ASA",
		GrantedScopes: []string{"read:jira-work", "write:jira-work"},
		Status:        store.JiraServiceAccountStatus{State: store.JiraASAStateOK},
	}
	require.NoError(t, rawStore.CreateJiraServiceAccount(ctx, asa))
	proj := &store.Project{ID: uuid.NewString(), Name: "BlipProj", Slug: "blip-proj-" + uuid.NewString()[:8]}
	require.NoError(t, rawStore.CreateProject(ctx, proj))
	require.NoError(t, rawStore.CreateJiraProjectLink(ctx, &store.JiraProjectLink{
		ProjectID:        proj.ID,
		ServiceAccountID: asa.ID,
		AccessLevel:      store.JiraAccessLevelReadWrite,
		TriggersEnabled:  true,
	}))
	_, err := rawStore.MutateJiraProjectLink(ctx, proj.ID, store.JiraProjectLinkMutation{
		Kind:                     store.JiraLinkMutationBind,
		ExpectedServiceAccountID: asa.ID,
		Binding: &store.JiraProjectBinding{
			ProjectID:                proj.ID,
			CloudID:                  testJiraWebhookCloudID,
			JiraProjectID:            "10001",
			JiraProjectKey:           "ENG",
			VerifiedAt:               now,
			VerifiedServiceAccountID: asa.ID,
		},
		CheckedAt: now,
	})
	require.NoError(t, err)

	postDelivery := func(deliveryID, actorID string) *httptest.ResponseRecorder {
		body := makeJiraIssuePayload(now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", actorID)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(trigjira.HeaderSignature, signJiraPayload(testJiraWebhookSecret, body))
		req.Header.Set(trigjira.HeaderWebhookIdentifier, deliveryID)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Failing ListJiraServiceAccounts must answer 500 (retryable) and enqueue nothing.
	srv.invalidateJiraSelfActorCache()
	failASA.Store(true)
	fault.Arm()
	rec := postDelivery("deliv-asa-blip-1", "712020:human")
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "transient ASA-pool error must answer 500 so Jira retries, got %d: %s", rec.Code, rec.Body.String())

	events, err := rawStore.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, events.Items, "no trigger event should be enqueued on transient ASA-pool error")

	// Healthy path: human delivery accepted (202), ASA self-actor ignored (202).
	failASA.Store(false)
	srv.invalidateJiraSelfActorCache()
	recOK := postDelivery("deliv-asa-healthy-human", "712020:human")
	assert.Equal(t, http.StatusAccepted, recOK.Code, "body: %s", recOK.Body.String())
	assert.Contains(t, recOK.Body.String(), `"status":"queued"`)

	events, err = rawStore.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, events.Items, 1)

	recSelf := postDelivery("deliv-asa-healthy-self", asa.AccountID)
	assert.Equal(t, http.StatusAccepted, recSelf.Code, "body: %s", recSelf.Body.String())
	assert.Contains(t, recSelf.Body.String(), `"status":"ignored"`)

	events, err = rawStore.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: proj.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, events.Items, 1, "self-actor delivery must not enqueue a second event")
}

type jiraWebhookFaultSecretBackend struct {
	secret.SecretBackend
	getFn     func(ctx context.Context, key, scope, scopeID string) (*secret.SecretWithValue, error)
	getMetaFn func(ctx context.Context, key, scope, scopeID string) (*secret.SecretMeta, error)
}

func (f *jiraWebhookFaultSecretBackend) Get(ctx context.Context, key, scope, scopeID string) (*secret.SecretWithValue, error) {
	if f.getFn != nil {
		return f.getFn(ctx, key, scope, scopeID)
	}
	return f.SecretBackend.Get(ctx, key, scope, scopeID)
}

func (f *jiraWebhookFaultSecretBackend) GetMeta(ctx context.Context, key, scope, scopeID string) (*secret.SecretMeta, error) {
	if f.getMetaFn != nil {
		return f.getMetaFn(ctx, key, scope, scopeID)
	}
	return f.SecretBackend.GetMeta(ctx, key, scope, scopeID)
}

func TestJiraWebhookIngress_TransientSecretBackendErrorsReturn500(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	backendErr := errors.New("secret backend unavailable")

	postSigned := func(srv *Server, secretVal, deliveryID string) *httptest.ResponseRecorder {
		body := makeJiraIssuePayload(now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(trigjira.HeaderSignature, signJiraPayload(secretVal, body))
		req.Header.Set(trigjira.HeaderWebhookIdentifier, deliveryID)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct {
		name     string
		faultErr error
	}{
		{name: "store_error", faultErr: backendErr},
		{name: "context_canceled", faultErr: context.Canceled},
	} {
		t.Run("secretBackend_GetMeta_precheck/"+tc.name, func(t *testing.T) {
			srv, s := testServer(t)
			setExperimentOverrides(t, srv, map[string]bool{
				experiments.Triggers:        true,
				experiments.JiraIntegration: true,
				experiments.JiraTriggers:    true,
			})
			srv.jiraWebhookIngress.nowFn = func() time.Time { return now }
			srv.jiraNowFn = func() time.Time { return now }
			srv.config.JiraConfig = JiraServerConfig{
				SiteURL:         testJiraWebhookSiteURL,
				CloudID:         testJiraWebhookCloudID,
				WebhooksEnabled: true,
			}
			localBackend := secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher)
			fb := &jiraWebhookFaultSecretBackend{SecretBackend: localBackend}
			srv.SetSecretBackend(fb)
			require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, testJiraWebhookSecret, "Jira webhook signing secret", "admin"))

			fb.getMetaFn = func(ctx context.Context, key, scope, scopeID string) (*secret.SecretMeta, error) {
				if key == JiraSecretWebhookSecret {
					return nil, tc.faultErr
				}
				return localBackend.GetMeta(ctx, key, scope, scopeID)
			}

			rec := postSigned(srv, testJiraWebhookSecret, "deliv-meta-precheck-"+tc.name)
			assert.Equal(t, http.StatusInternalServerError, rec.Code,
				"transient GetMeta error on pre-check must return 500 (not 503), got %d: %s", rec.Code, rec.Body.String())
		})

		t.Run("secretBackend_GetMeta_previous_expiry/"+tc.name, func(t *testing.T) {
			srv, s := testServer(t)
			setExperimentOverrides(t, srv, map[string]bool{
				experiments.Triggers:        true,
				experiments.JiraIntegration: true,
				experiments.JiraTriggers:    true,
			})
			srv.jiraWebhookIngress.nowFn = func() time.Time { return now }
			srv.jiraNowFn = func() time.Time { return now }
			srv.config.JiraConfig = JiraServerConfig{
				SiteURL:         testJiraWebhookSiteURL,
				CloudID:         testJiraWebhookCloudID,
				WebhooksEnabled: true,
			}
			localBackend := secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher)
			fb := &jiraWebhookFaultSecretBackend{SecretBackend: localBackend}
			srv.SetSecretBackend(fb)
			require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, testJiraWebhookSecret, "Jira webhook signing secret", "admin"))
			require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecretPrevious, "prev-secret-val", formatJiraPreviousSecretDescription(now.Add(time.Hour)), "admin"))

			fb.getMetaFn = func(ctx context.Context, key, scope, scopeID string) (*secret.SecretMeta, error) {
				if key == JiraSecretWebhookSecretPrevious {
					return nil, tc.faultErr
				}
				return localBackend.GetMeta(ctx, key, scope, scopeID)
			}

			rec := postSigned(srv, "prev-secret-val", "deliv-meta-prev-"+tc.name)
			assert.Equal(t, http.StatusInternalServerError, rec.Code,
				"transient GetMeta error on _PREVIOUS expiry must return 500 (not 401), got %d: %s", rec.Code, rec.Body.String())
		})

		t.Run("store_GetSecret_precheck/"+tc.name, func(t *testing.T) {
			var failKey atomic.Value
			failKey.Store("")
			srv, _, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
					OnGetSecret: func(ctx context.Context, key, scope, scopeID string) (*store.Secret, error) {
						if k, _ := failKey.Load().(string); k != "" && key == k {
							return nil, tc.faultErr
						}
						return inner.GetSecret(ctx, key, scope, scopeID)
					},
				}
			})
			srv.SetSecretBackend(nil)
			setExperimentOverrides(t, srv, map[string]bool{
				experiments.Triggers:        true,
				experiments.JiraIntegration: true,
				experiments.JiraTriggers:    true,
			})
			srv.jiraWebhookIngress.nowFn = func() time.Time { return now }
			srv.jiraNowFn = func() time.Time { return now }
			srv.config.JiraConfig = JiraServerConfig{
				SiteURL:         testJiraWebhookSiteURL,
				CloudID:         testJiraWebhookCloudID,
				WebhooksEnabled: true,
			}
			require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, testJiraWebhookSecret, "Jira webhook signing secret", "admin"))

			failKey.Store(JiraSecretWebhookSecret)
			fault.Arm()
			rec := postSigned(srv, testJiraWebhookSecret, "deliv-store-precheck-"+tc.name)
			assert.Equal(t, http.StatusInternalServerError, rec.Code,
				"transient store GetSecret error on pre-check must return 500 (not 503), got %d: %s", rec.Code, rec.Body.String())
		})

		t.Run("store_GetSecret_previous_expiry/"+tc.name, func(t *testing.T) {
			var failKey atomic.Value
			failKey.Store("")
			srv, _, _, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
				return &hubstorefakes.HookStore{
					Store: inner,
					Fault: f,
					OnGetSecret: func(ctx context.Context, key, scope, scopeID string) (*store.Secret, error) {
						if k, _ := failKey.Load().(string); k != "" && key == k {
							return nil, tc.faultErr
						}
						return inner.GetSecret(ctx, key, scope, scopeID)
					},
				}
			})
			srv.SetSecretBackend(nil)
			setExperimentOverrides(t, srv, map[string]bool{
				experiments.Triggers:        true,
				experiments.JiraIntegration: true,
				experiments.JiraTriggers:    true,
			})
			srv.jiraWebhookIngress.nowFn = func() time.Time { return now }
			srv.jiraNowFn = func() time.Time { return now }
			srv.config.JiraConfig = JiraServerConfig{
				SiteURL:         testJiraWebhookSiteURL,
				CloudID:         testJiraWebhookCloudID,
				WebhooksEnabled: true,
			}
			require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, testJiraWebhookSecret, "Jira webhook signing secret", "admin"))
			require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecretPrevious, "prev-secret-val", formatJiraPreviousSecretDescription(now.Add(time.Hour)), "admin"))

			failKey.Store(JiraSecretWebhookSecretPrevious)
			fault.Arm()
			rec := postSigned(srv, "prev-secret-val", "deliv-store-prev-"+tc.name)
			assert.Equal(t, http.StatusInternalServerError, rec.Code,
				"transient store GetSecret error on _PREVIOUS expiry must return 500 (not 401), got %d: %s", rec.Code, rec.Body.String())
		})
	}
}

func TestJiraWebhookIngress_PrecheckSignatureAndSkipExpiredPreviousSecret(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	newCountingHarness := func(t *testing.T) (*Server, *jiraWebhookFaultSecretBackend, *bytes.Buffer, func() map[string]int, func()) {
		t.Helper()
		srv, s := testServer(t)
		setExperimentOverrides(t, srv, map[string]bool{
			experiments.Triggers:        true,
			experiments.JiraIntegration: true,
			experiments.JiraTriggers:    true,
		})
		srv.jiraWebhookIngress.nowFn = func() time.Time { return now }
		srv.jiraNowFn = func() time.Time { return now }
		var auditBuf bytes.Buffer
		srv.jiraWebhookIngress.auditLogger = slog.New(slog.NewJSONHandler(&auditBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		srv.config.JiraConfig = JiraServerConfig{
			SiteURL:         testJiraWebhookSiteURL,
			CloudID:         testJiraWebhookCloudID,
			WebhooksEnabled: true,
		}

		localBackend := secret.NewLocalBackendWithCipher(s, srv.hubID, srv.cipher)
		var getCur, getPrev, getOther atomic.Int64
		fb := &jiraWebhookFaultSecretBackend{
			SecretBackend: localBackend,
			getFn: func(ctx context.Context, key, scope, scopeID string) (*secret.SecretWithValue, error) {
				switch key {
				case JiraSecretWebhookSecret:
					getCur.Add(1)
				case JiraSecretWebhookSecretPrevious:
					getPrev.Add(1)
				default:
					getOther.Add(1)
				}
				return localBackend.Get(ctx, key, scope, scopeID)
			},
		}
		srv.SetSecretBackend(fb)

		counts := func() map[string]int {
			return map[string]int{
				JiraSecretWebhookSecret:         int(getCur.Load()),
				JiraSecretWebhookSecretPrevious: int(getPrev.Load()),
				"other":                         int(getOther.Load()),
			}
		}
		reset := func() {
			getCur.Store(0)
			getPrev.Store(0)
			getOther.Store(0)
		}
		return srv, fb, &auditBuf, counts, reset
	}

	body := makeJiraIssuePayload(now, trigjira.EventIssueCreated, testJiraWebhookSiteURL+"/rest/api/3/issue/50001", "10001", "ENG", "ENG-1", "712020:human")
	validCurSig := signJiraPayload(testJiraWebhookSecret, body)
	validPrevSig := signJiraPayload(testJiraPrevSecret, body)

	t.Run("missing_duplicate_malformed_signature_skips_secret_value_reads", func(t *testing.T) {
		srv, _, auditBuf, counts, reset := newCountingHarness(t)
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, testJiraWebhookSecret, "Jira webhook signing secret", "admin"))
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecretPrevious, testJiraPrevSecret, formatJiraPreviousSecretDescription(now.Add(time.Hour)), "admin"))
		reset()

		cases := []struct {
			name string
			sigs []string
		}{
			{name: "missing", sigs: nil},
			{name: "empty", sigs: []string{""}},
			{name: "duplicate", sigs: []string{validCurSig, validCurSig}},
			{name: "wrong_prefix", sigs: []string{"sha1=" + strings.Repeat("a", 40)}},
			{name: "uppercase_hex", sigs: []string{"sha256=" + strings.Repeat("A", 64)}},
			{name: "short_hex", sigs: []string{"sha256=" + strings.Repeat("a", 63)}},
		}
		for i, tc := range cases {
			reset()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(trigjira.HeaderWebhookIdentifier, fmt.Sprintf("deliv-bad-sig-%d", i))
			for _, s := range tc.sigs {
				req.Header.Add(trigjira.HeaderSignature, s)
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			assert.Equal(t, http.StatusUnauthorized, rec.Code, "case %s: got %d (%s)", tc.name, rec.Code, rec.Body.String())
			got := counts()
			assert.Equal(t, 0, got[JiraSecretWebhookSecret], "case %s must not read current secret value", tc.name)
			assert.Equal(t, 0, got[JiraSecretWebhookSecretPrevious], "case %s must not read previous secret value", tc.name)
			assert.Equal(t, 0, got["other"], "case %s must not read any other secret value", tc.name)
		}
		assert.Contains(t, auditBuf.String(), `"event_type":"`+trigger.AuditEventSignatureFailed+`"`)
		assert.Contains(t, auditBuf.String(), `"reason":"`+trigger.SignatureFailureReasonPrecheck+`"`)
	})

	t.Run("unconfigured_still_returns_503_ahead_of_401_with_zero_secret_reads", func(t *testing.T) {
		srv, _, _, counts, reset := newCountingHarness(t)
		reset()

		// No JIRA_WEBHOOK_SECRET configured, missing signature header -> 503.
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(trigjira.HeaderWebhookIdentifier, "deliv-unconf-1")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		got := counts()
		assert.Equal(t, 0, got[JiraSecretWebhookSecret])
		assert.Equal(t, 0, got[JiraSecretWebhookSecretPrevious])

		// Secret configured, WebhooksEnabled=false, malformed signature -> 503.
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, testJiraWebhookSecret, "Jira webhook signing secret", "admin"))
		srv.config.JiraConfig.WebhooksEnabled = false
		reset()
		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set(trigjira.HeaderSignature, "malformed")
		req2.Header.Set(trigjira.HeaderWebhookIdentifier, "deliv-unconf-2")
		rec2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec2, req2)
		assert.Equal(t, http.StatusServiceUnavailable, rec2.Code)
		got = counts()
		assert.Equal(t, 0, got[JiraSecretWebhookSecret])
		assert.Equal(t, 0, got[JiraSecretWebhookSecretPrevious])
	})

	t.Run("expired_and_zero_expiry_previous_secret_value_not_loaded", func(t *testing.T) {
		srv, _, _, counts, reset := newCountingHarness(t)
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecret, testJiraWebhookSecret, "Jira webhook signing secret", "admin"))

		// 1. Unexpired previous secret: loaded and accepted.
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecretPrevious, testJiraPrevSecret, formatJiraPreviousSecretDescription(now.Add(time.Hour)), "admin"))
		reset()
		reqUnexp := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
		reqUnexp.Header.Set("Content-Type", "application/json")
		reqUnexp.Header.Set(trigjira.HeaderSignature, validPrevSig)
		reqUnexp.Header.Set(trigjira.HeaderWebhookIdentifier, "deliv-prev-unexp")
		recUnexp := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recUnexp, reqUnexp)
		assert.Equal(t, http.StatusAccepted, recUnexp.Code, "unexpired previous secret must be accepted: %s", recUnexp.Body.String())
		got := counts()
		assert.Equal(t, 1, got[JiraSecretWebhookSecret])
		assert.Equal(t, 1, got[JiraSecretWebhookSecretPrevious])

		// 2. Exact expiry (now == exp): previous value NOT loaded; prev sig rejected, current sig accepted.
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecretPrevious, testJiraPrevSecret, formatJiraPreviousSecretDescription(now), "admin"))
		reset()
		reqExact := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
		reqExact.Header.Set("Content-Type", "application/json")
		reqExact.Header.Set(trigjira.HeaderSignature, validPrevSig)
		reqExact.Header.Set(trigjira.HeaderWebhookIdentifier, "deliv-prev-exact")
		recExact := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recExact, reqExact)
		assert.Equal(t, http.StatusUnauthorized, recExact.Code)
		got = counts()
		assert.Equal(t, 1, got[JiraSecretWebhookSecret])
		assert.Equal(t, 0, got[JiraSecretWebhookSecretPrevious], "previous secret value must not be loaded at exact expiry")

		// 3. Past expiry (now > exp): previous value NOT loaded; current sig still accepted.
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecretPrevious, testJiraPrevSecret, formatJiraPreviousSecretDescription(now.Add(-time.Minute)), "admin"))
		reset()
		reqPast := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
		reqPast.Header.Set("Content-Type", "application/json")
		reqPast.Header.Set(trigjira.HeaderSignature, validCurSig)
		reqPast.Header.Set(trigjira.HeaderWebhookIdentifier, "deliv-prev-past")
		recPast := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recPast, reqPast)
		assert.Equal(t, http.StatusAccepted, recPast.Code)
		got = counts()
		assert.Equal(t, 1, got[JiraSecretWebhookSecret])
		assert.Equal(t, 0, got[JiraSecretWebhookSecretPrevious], "previous secret value must not be loaded after expiry")

		// 4. Zero / unparseable expiry metadata: previous value NOT loaded; fail-closed for prev sig.
		require.NoError(t, srv.setHubSecret(ctx, JiraSecretWebhookSecretPrevious, testJiraPrevSecret, "no-expiry-metadata", "admin"))
		reset()
		reqZero := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", bytes.NewReader(body))
		reqZero.Header.Set("Content-Type", "application/json")
		reqZero.Header.Set(trigjira.HeaderSignature, validPrevSig)
		reqZero.Header.Set(trigjira.HeaderWebhookIdentifier, "deliv-prev-zero")
		recZero := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recZero, reqZero)
		assert.Equal(t, http.StatusUnauthorized, recZero.Code)
		got = counts()
		assert.Equal(t, 1, got[JiraSecretWebhookSecret])
		assert.Equal(t, 0, got[JiraSecretWebhookSecretPrevious], "previous secret value must not be loaded when expiry is zero/unparseable")
	})
}

func TestMapJiraSimulateError_ContentFreeAllSentinels(t *testing.T) {
	const canary = "CANARY_SECRET_MAP_ERR_11147"
	wrap := func(sentinel error) error {
		return fmt.Errorf("%w: %s", sentinel, canary)
	}

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{"ErrPayloadTooLarge", wrap(trigjira.ErrPayloadTooLarge), http.StatusRequestEntityTooLarge, ErrCodeInvalidRequest, ""},
		{"ErrUnknownSample", wrap(trigjira.ErrUnknownSample), http.StatusBadRequest, ErrCodeValidationError, "sample"},
		{"ErrInvalidPayload", wrap(trigjira.ErrInvalidPayload), http.StatusBadRequest, "invalid_payload", ""},
		{"ErrMissingWebhookEvent", wrap(trigjira.ErrMissingWebhookEvent), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrMissingTimestamp", wrap(trigjira.ErrMissingTimestamp), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrTimestampTooOld", wrap(trigjira.ErrTimestampTooOld), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrTimestampTooFarInFuture", wrap(trigjira.ErrTimestampTooFarInFuture), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrMissingIssueID", wrap(trigjira.ErrMissingIssueID), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrInvalidIssueID", wrap(trigjira.ErrInvalidIssueID), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrSiteMismatch", wrap(trigjira.ErrSiteMismatch), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrUnsupportedEvent", wrap(trigjira.ErrUnsupportedEvent), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrAttributesCeilingExceeded", wrap(trigjira.ErrAttributesCeilingExceeded), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrListsCeilingExceeded", wrap(trigjira.ErrListsCeilingExceeded), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrPayloadCeilingExceeded", wrap(trigjira.ErrPayloadCeilingExceeded), http.StatusBadRequest, ErrCodeValidationError, "payload"},
		{"ErrInvalidTesterConfig", wrap(trigjira.ErrInvalidTesterConfig), http.StatusBadRequest, ErrCodeValidationError, ""},
		{"ErrMissingExpectedSiteHost", wrap(trigjira.ErrMissingExpectedSiteHost), http.StatusBadRequest, ErrCodeValidationError, ""},
		{"fallback unknown error", errors.New("boom: " + canary), http.StatusBadRequest, ErrCodeValidationError, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapJiraSimulateError(tc.err)
			require.NotNil(t, got)
			assert.Equal(t, tc.wantStatus, got.Status)
			assert.Equal(t, tc.wantCode, got.Code)
			assert.Equal(t, tc.wantField, got.Field)
			assert.NotEmpty(t, got.Message)
			assert.NotContains(t, got.Message, canary, "R1: mapped error message must never echo wrapped error text")
			assert.NotContains(t, got.Code, canary)
			assert.NotContains(t, got.Field, canary)
		})
	}
}
