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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type recoverLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *recoverLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *recoverLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *recoverLogCapture) Records(t *testing.T) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(c.String())
	if raw == "" {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "invalid JSON log line: %s", line)
		out = append(out, rec)
	}
	return out
}

func captureRecoverLogs(t *testing.T) *recoverLogCapture {
	t.Helper()
	cap := &recoverLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(cap, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

func findRecoverLogRecord(records []map[string]any, msg string) map[string]any {
	for _, rec := range records {
		if m, _ := rec["msg"].(string); m == msg {
			return rec
		}
	}
	return nil
}

type panicSkillDoer struct {
	val any
}

func (d panicSkillDoer) Open(context.Context, scmfetch.Request) (*scmfetch.Response, error) {
	panic(d.val)
}

type panicSecretPayload struct {
	Token string
}

type panicSentinelCase struct {
	name          string
	val           any
	wantPanicType string
}

func panicSentinelCases(secret string) []panicSentinelCase {
	return []panicSentinelCase{
		{name: "string", val: secret, wantPanicType: "string"},
		{name: "error", val: errors.New("upstream failed: " + secret), wantPanicType: "*errors.errorString"},
		{name: "struct", val: panicSecretPayload{Token: secret}, wantPanicType: "hub.panicSecretPayload"},
	}
}

func TestRecoverRedaction_SkillResolveFlight(t *testing.T) {
	const secret = "ghp_SUPERSECRET_SKILL_RESOLVE_9876543210"
	const uri = "gh://acme/skills/my-skill@main"

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)
			srv, _ := testServer(t)
			srv.skillGitHubDoer = panicSkillDoer{val: tc.val}

			// 1. Direct caller path (resolveGitHubSkill).
			_, err := srv.resolveGitHubSkill(context.Background(), uri, "", nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), secret, "returned error must not contain panic value")
			assert.NotContains(t, err.Error(), "ref:api.github.com/", "returned error must not contain flightKey")
			assert.Equal(t, agent.SkillErrCodeResolveFailed, ghErrorCode(err))
			assert.Equal(t, 0, ghErrorStatus(err))

			// 2. HTTP skill-resolve endpoint path.
			body := `{"skills":[{"uri":"` + uri + `"}]}`
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/skills/resolve", json.RawMessage(body))
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.NotContains(t, rec.Body.String(), secret, "HTTP response must not contain panic value")
			assert.NotContains(t, rec.Body.String(), "ref:api.github.com/", "HTTP response must not contain flightKey")

			var resp ResolveSkillsResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Len(t, resp.Errors, 1)
			assert.Equal(t, agent.SkillErrCodeResolveFailed, resp.Errors[0].Code)
			assert.Equal(t, 0, resp.Errors[0].Status)

			// 3. Scan ALL captured log records.
			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
			assert.NotContains(t, allLogs, "ref:api.github.com/", "captured logs must never contain flightKey")

			panicRec := findRecoverLogRecord(logs.Records(t), "github_resolution_cache: panic during skill resolution")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, agent.LoggedSkillRef(uri).String(), panicRec["uri"])
		})
	}
}

func TestRecoverRedaction_SkillBackgroundRefresh(t *testing.T) {
	const secret = "ghp_SUPERSECRET_BG_REFRESH_9876543210"
	const flightKeyMarker = "tokhash-LEAKME-123456"
	const uri = "gh://acme/skills/bg-skill@main"

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)
			srv, _ := testServer(t)
			srv.skillGitHubDoer = panicSkillDoer{val: tc.val}

			ghRef, err := agent.ParseGitHubSkillURI(uri)
			require.NoError(t, err)

			ep := githubfetch.DefaultEndpoint()
			cred := githubfetch.Credential{Kind: githubfetch.CredAnonymous}
			flightKey := "gh:" + flightKeyMarker + ":acme/skills/bg-skill@main"
			refKey := githubfetch.RefCacheKey(ep.APIHost(), ghRef.Owner, ghRef.Repo, ghRef.Ref, cred.EffectiveScope())

			assert.NotPanics(t, func() {
				srv.refreshGitHubSkillInBackground(ep, flightKey, refKey, uri, ghRef, cred, nil, nil)
			})

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
			assert.NotContains(t, allLogs, flightKeyMarker, "captured logs must never contain flightKey")

			panicRec := findRecoverLogRecord(logs.Records(t), "github_resolution_cache: panic during background skill refresh")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, agent.LoggedSkillRef(uri).String(), panicRec["uri"])
		})
	}
}

func TestRecoverRedaction_GitHubAppAssociationReadModel(t *testing.T) {
	const secret = "ghs_SUPERSECRET_ASSOC_PANIC_9876543210"
	const instID int64 = 777123

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)
			srv, s := testServer(t)
			ctx := context.Background()

			require.NoError(t, s.CreateGitHubInstallation(ctx, &store.GitHubInstallation{
				InstallationID: instID,
				AccountLogin:   "acme",
				AccountType:    "Organization",
				Status:         store.GitHubInstallationStatusActive,
			}))

			proj := &store.Project{
				ID:                   "proj-recover-assoc-" + tc.name,
				Name:                 "recover-assoc-" + tc.name,
				GitRemote:            "https://github.com/acme/widgets.git",
				GitHubInstallationID: ptrInt64(instID),
			}

			var calls int
			srv.githubAssociationExtraCheck = func(context.Context, *store.Project, int64) error {
				calls++
				panic(tc.val)
			}

			eval, err := srv.evaluateGitHubAssociationReadModel(ctx, proj, instID, githubAssociationCachedEval{})
			require.NoError(t, err)
			assert.Equal(t, 1, calls)
			assert.False(t, eval.Authorized)
			assert.False(t, eval.Verified)
			assert.Equal(t, githubAppErrAssociationUnverified, eval.ErrorCode)
			assert.NotContains(t, eval.Reason, secret, "eval reason must not contain panic value")

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")

			panicRec := findRecoverLogRecord(logs.Records(t), "Panic recovered in GitHub App association read-model check")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, proj.ID, panicRec["project_id"])
			_, hasRawPanicAttr := panicRec["panic"]
			assert.False(t, hasRawPanicAttr, "log record must not carry raw panic attribute")
		})
	}
}

func TestRecoverRedaction_GitHubAppStartupIdentity(t *testing.T) {
	const secret = "ghp_SUPERSECRET_IDENTITY_PANIC_9876543210"

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)
			srv, _ := testServer(t)
			t.Cleanup(srv.stopGitHubAppIdentityInit)
			setGitHubTriggersExperiment(t, srv, true)

			srv.mu.Lock()
			srv.config.GitHubAppConfig = GitHubAppServerConfig{
				AppID:      42,
				PrivateKey: testGitHubAppPrivateKeyPEM(t),
			}
			srv.mu.Unlock()

			srv.githubAppIdentity.nowFn = func() time.Time {
				panic(tc.val)
			}

			srv.startGitHubAppIdentityInit(context.Background())
			srv.githubAppIdentity.startupWG.Wait()

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")

			panicRec := findRecoverLogRecord(logs.Records(t), "GitHub App startup identity fetch: recovered from panic")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			_, hasRawPanicAttr := panicRec["panic"]
			assert.False(t, hasRawPanicAttr, "log record must not carry raw panic attribute")
		})
	}
}

func TestRecoverRedaction_ScheduleFireHandler(t *testing.T) {
	const secret = "ghp_SUPERSECRET_SCHED_PANIC_9876543210"

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)
			srv, s, projectID := setupScheduleTest(t)
			ctx := context.Background()
			past := time.Now().UTC().Add(-time.Minute)
			sched := createDueWakeTestSchedule(t, srv, s, projectID, "panicky-secret-"+tc.name, true, past)

			srv.RegisterAction(newTestFireAction("message", func(_ context.Context, req hubfire.FireRequest) error {
				if req.Authority.DefinitionKind == hubfire.DefinitionKindSchedule && req.Authority.DefinitionID == sched.ID {
					panic(tc.val)
				}
				return nil
			}))

			srv.executeSchedule(ctx, sched, time.Now().UTC())
			srv.scheduledDetachedFires.wg.Wait()

			got, err := s.GetSchedule(ctx, sched.ID)
			require.NoError(t, err)
			assert.Equal(t, store.ScheduleRunError, got.LastRunStatus)
			assert.Equal(t, "handler panicked", got.LastRunError)
			assert.NotContains(t, got.LastRunError, secret, "schedule LastRunError must not contain panic value")

			events, err := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{ProjectID: projectID, ScheduleID: sched.ID}, store.ListOptions{})
			require.NoError(t, err)
			require.Len(t, events.Items, 1)
			assert.Equal(t, store.ScheduledEventFailed, events.Items[0].Status)
			assert.Equal(t, "handler panicked", events.Items[0].Error)
			assert.NotContains(t, events.Items[0].Error, secret, "scheduled event Error must not contain panic value")

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")

			panicRec := findRecoverLogRecord(logs.Records(t), "schedule-evaluator: event handler panicked")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			_, hasRawPanicAttr := panicRec["panic"]
			assert.False(t, hasRawPanicAttr, "log record must not carry raw panic attribute")
		})
	}
}

func TestRecoverRedaction_RecoveryMiddleware(t *testing.T) {
	const secret = "ghp_SUPERSECRET_MIDDLEWARE_PANIC_9876543210"

	for _, tc := range panicSentinelCases(secret) {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureRecoverLogs(t)
			srv := &Server{}
			h := srv.recoveryMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				panic(tc.val)
			}))

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/test-panic?token=query-secret", nil)
			assert.NotPanics(t, func() { h.ServeHTTP(rec, req) })
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.NotContains(t, rec.Body.String(), secret, "HTTP 500 body must not contain panic value")

			allLogs := logs.String()
			assert.NotContains(t, allLogs, secret, "captured logs must never contain panic value")
			assert.NotContains(t, allLogs, "query-secret", "captured logs must not contain query string")

			panicRec := findRecoverLogRecord(logs.Records(t), "Panic recovered")
			require.NotNil(t, panicRec, "expected panic log record; got:\n%s", allLogs)
			assert.Equal(t, tc.wantPanicType, panicRec["panic_type"])
			assert.Equal(t, "/api/v1/test-panic", panicRec["path"])
			_, hasRawErrorAttr := panicRec["error"]
			assert.False(t, hasRawErrorAttr, "log record must not carry raw error attribute")
		})
	}

	t.Run("err_abort_handler_repanics", func(t *testing.T) {
		logs := captureRecoverLogs(t)
		srv := &Server{}
		abortHandler := srv.recoveryMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		}))
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			abortHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/stream", nil))
		}()
		assert.Equal(t, http.ErrAbortHandler, recovered)
		assert.Empty(t, logs.String(), "ErrAbortHandler must not be logged as a recovered panic")
	})
}
