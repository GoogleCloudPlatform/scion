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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/notifsecrets"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/ciphertest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// notifTestSecretStore is a minimal in-memory secret store backed by
// hubstorefakes.HookStore (zero store.Store embeds) for notification secret
// end-to-end hub tests.
type notifTestSecretStore struct {
	hook    *hubstorefakes.HookStore
	secrets map[string]*store.Secret
}

func newNotifTestSecretStore() *notifTestSecretStore {
	m := &notifTestSecretStore{secrets: make(map[string]*store.Secret)}
	m.hook = &hubstorefakes.HookStore{
		OnGetSecret: func(_ context.Context, key, scope, scopeID string) (*store.Secret, error) {
			s, ok := m.secrets[notifSecKey(scope, scopeID, key)]
			if !ok {
				return nil, store.ErrNotFound
			}
			cp := *s
			return &cp, nil
		},
		OnGetSecretValue: func(_ context.Context, key, scope, scopeID string) (string, error) {
			s, ok := m.secrets[notifSecKey(scope, scopeID, key)]
			if !ok {
				return "", store.ErrNotFound
			}
			return s.EncryptedValue, nil
		},
		OnUpsertSecret: func(_ context.Context, s *store.Secret) (bool, error) {
			k := notifSecKey(s.Scope, s.ScopeID, s.Key)
			existing, ok := m.secrets[k]
			cp := *s
			if ok {
				cp.Version = existing.Version + 1
				s.Version = cp.Version
				m.secrets[k] = &cp
				return false, nil
			}
			if cp.Version == 0 {
				cp.Version = 1
			}
			s.Version = cp.Version
			m.secrets[k] = &cp
			return true, nil
		},
		OnDeleteSecret: func(_ context.Context, key, scope, scopeID string) error {
			k := notifSecKey(scope, scopeID, key)
			if _, ok := m.secrets[k]; !ok {
				return store.ErrNotFound
			}
			delete(m.secrets, k)
			return nil
		},
		OnGetEncryptionPolicy: func(_ context.Context) (*store.EncryptionPolicy, error) {
			return nil, store.ErrNotFound
		},
		OnListRuntimeBrokers: func(_ context.Context, _ store.RuntimeBrokerFilter, _ store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
			return &store.ListResult[store.RuntimeBroker]{}, nil
		},
	}
	return m
}

func (m *notifTestSecretStore) asStore() store.Store { return m.hook }

func notifSecKey(scope, scopeID, key string) string {
	return scope + "|" + scopeID + "|" + key
}

func TestNotifSecrets_DBPutGetApplyRotateDelete_LocalBackend(t *testing.T) {
	setTempScionHome(t)
	ctx := context.Background()

	secStore := newNotifTestSecretStore()
	srv, fakeStore, ops := newTestDBServerWithStore(t, secStore.asStore())
	cipher := ciphertest.Cipher(t, ciphertest.Ring{Active: "k1", IDs: []string{"k1"}})
	srv.cipher = cipher
	srv.hubID = "hub-test-1"
	srv.secretBackend = secret.NewLocalBackendWithCipher(secStore.asStore(), srv.hubID, cipher)
	ops.server = srv

	// 1. PUT all 5 channel types + an unknown fail-closed key.
	putBody := `{
		"server": {
			"notification_channels": [
				{
					"id": "ops-webhook",
					"type": "webhook",
					"params": {
						"url": "https://hooks.example.com/wh-SECRET",
						"headers": "Authorization: Bearer wh-TOKEN",
						"method": "POST"
					}
				},
				{
					"type": "slack",
					"params": {
						"webhook_url": "https://hooks.slack.com/services/SLACK-SECRET-1",
						"channel": "#ops",
						"mention_on_urgent": "true",
						"unknown_key": "fail-closed-SECRET"
					},
					"filter_urgent_only": true
				},
				{
					"id": "ops-discord",
					"type": "discord",
					"params": {
						"webhook_url": "https://discord.com/api/webhooks/DISCORD-SECRET",
						"username": "scion-bot"
					}
				},
				{
					"id": "ops-teams",
					"type": "teams",
					"params": {
						"app_id": "app-123",
						"app_secret": "TEAMS-SECRET",
						"tenant_id": "11111111-2222-3333-4444-555555555555",
						"conversation_id": "conv-1",
						"service_url": "https://smba.trafficmanager.net/amer/"
					}
				},
				{
					"id": "ops-email",
					"type": "email",
					"params": {
						"host": "smtp.example.com",
						"port": "587",
						"from": "scion@example.com",
						"to": "ops@example.com",
						"username": "smtp-user",
						"password": "EMAIL-PASSWORD-SECRET"
					}
				}
			]
		}
	}`

	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", putBody)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)
	require.Equal(t, http.StatusOK, rr.Code, "PUT response: %s", rr.Body.String())

	// 2. Verify hub_settings["notifications"] contains ZERO plaintext secrets.
	fakeStore.mu.Lock()
	rawRow := fakeStore.settings["notifications"]
	fakeStore.mu.Unlock()
	require.NotNil(t, rawRow)
	rawJSON := string(rawRow.Value)
	for _, secretVal := range []string{
		"wh-SECRET", "wh-TOKEN", "SLACK-SECRET-1", "fail-closed-SECRET",
		"DISCORD-SECRET", "TEAMS-SECRET", "EMAIL-PASSWORD-SECRET",
	} {
		assert.NotContains(t, rawJSON, secretVal, "plaintext secret leaked into hub_settings")
	}

	var storedDoc opsettings.NotificationsSettings
	require.NoError(t, json.Unmarshal(rawRow.Value, &storedDoc))
	require.Len(t, storedDoc.NotificationChannels, 5)
	slackID := storedDoc.NotificationChannels[1].ID
	assert.True(t, notifsecrets.ValidChannelID(slackID), "auto-assigned slack ID should be valid: %q", slackID)
	assert.Equal(t, map[string]string{"channel": "#ops", "mention_on_urgent": "true"}, storedDoc.NotificationChannels[1].Params)
	assert.Equal(t, 1, storedDoc.SecretVersions[slackID]["webhook_url"])
	assert.Equal(t, 1, storedDoc.SecretVersions[slackID]["unknown_key"])

	// All stored secrets must be ScopeHub + SecretTypeInternal + encrypted.
	assert.Len(t, secStore.secrets, 7)
	for _, rec := range secStore.secrets {
		assert.Equal(t, store.ScopeHub, rec.Scope)
		assert.Equal(t, srv.hubID, rec.ScopeID)
		assert.Equal(t, store.SecretTypeInternal, rec.SecretType)
		assert.NotContains(t, rec.EncryptedValue, "SECRET")
		assert.NotContains(t, rec.Description, "SECRET")
	}

	// 3. GET masks sensitive keys, shows non-secret keys, and omits secret_versions.
	getReq := adminRequest(http.MethodGet, "/api/v1/admin/server-config", "")
	getRR := httptest.NewRecorder()
	srv.handleGetServerConfigDB(getRR, getReq, ops)
	require.Equal(t, http.StatusOK, getRR.Code)
	assert.NotContains(t, getRR.Body.String(), "secret_versions")
	assert.NotContains(t, getRR.Body.String(), "SLACK-SECRET-1")

	var getResp ServerConfigResponse
	require.NoError(t, json.Unmarshal(getRR.Body.Bytes(), &getResp))
	require.Len(t, getResp.Server.NotificationChannels, 5)
	assert.Equal(t, "#ops", getResp.Server.NotificationChannels[1].Params["channel"])
	assert.Equal(t, maskedValue, getResp.Server.NotificationChannels[1].Params["webhook_url"])
	assert.Equal(t, maskedValue, getResp.Server.NotificationChannels[1].Params["unknown_key"])

	// 4. ApplySnapshot resolved secrets and built a working ChannelRegistry with all 5 channels.
	reg := srv.currentChannelRegistry()
	require.NotNil(t, reg)
	assert.Equal(t, 5, reg.Len())
	assert.Empty(t, srv.layer1ApplySkips().SkippedChannels)

	// 5. Partial non-secret edit on Slack while echoing "********" succeeds and clears unknown_key.
	partialBody := `{
		"server": {
			"notification_channels": [
				{
					"id": "` + slackID + `",
					"type": "slack",
					"params": {
						"webhook_url": "********",
						"channel": "#alerts"
					},
					"filter_urgent_only": false
				}
			]
		}
	}`
	req2 := adminRequest(http.MethodPut, "/api/v1/admin/server-config", partialBody)
	rr2 := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr2, req2, ops)
	require.Equal(t, http.StatusOK, rr2.Code, "partial edit response: %s", rr2.Body.String())

	// Orphaned secrets from the 4 deleted channels + cleared unknown_key must be deleted.
	assert.Len(t, secStore.secrets, 1)
	hs := notifsecrets.HubSecretStore{Backend: srv.secretBackend, Store: secStore.asStore(), HubID: srv.hubID}
	val, err := notifsecrets.LoadParam(ctx, hs, slackID, "webhook_url")
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.slack.com/services/SLACK-SECRET-1", val)

	// 6. Stale expected_revisions returns 409 and does NOT overwrite the secret.
	staleBody := `{
		"expected_revisions": {"notifications": 1},
		"server": {
			"notification_channels": [
				{
					"id": "` + slackID + `",
					"type": "slack",
					"params": {
						"webhook_url": "https://hooks.slack.com/services/STALE-SHOULD-NOT-WRITE",
						"channel": "#alerts"
					}
				}
			]
		}
	}`
	reqStale := adminRequest(http.MethodPut, "/api/v1/admin/server-config", staleBody)
	rrStale := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rrStale, reqStale, ops)
	require.Equal(t, http.StatusConflict, rrStale.Code)
	val, err = notifsecrets.LoadParam(ctx, hs, slackID, "webhook_url")
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.slack.com/services/SLACK-SECRET-1", val, "stale CAS must not overwrite secret")

	// 7. Rotate secret -> bumps secret_versions and rebuilds registry on both local and simulated HA replica.
	prevReg := srv.currentChannelRegistry()
	rotateBody := `{
		"server": {
			"notification_channels": [
				{
					"id": "` + slackID + `",
					"type": "slack",
					"params": {
						"webhook_url": "https://hooks.slack.com/services/SLACK-SECRET-2",
						"channel": "#alerts"
					}
				}
			]
		}
	}`
	reqRot := adminRequest(http.MethodPut, "/api/v1/admin/server-config", rotateBody)
	rrRot := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rrRot, reqRot, ops)
	require.Equal(t, http.StatusOK, rrRot.Code, "rotate response: %s", rrRot.Body.String())
	assert.NotSame(t, prevReg, srv.currentChannelRegistry(), "rotation must rebuild ChannelRegistry")

	// Simulated second HA replica polling hub_settings.
	replicaSrv, _, _ := newTestDBServerWithStore(t, secStore.asStore())
	replicaSrv.cipher = cipher
	replicaSrv.hubID = srv.hubID
	replicaSrv.secretBackend = srv.secretBackend
	replicaOps := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, err = replicaOps.Refresh(ctx)
	require.NoError(t, err)
	applied := ApplySnapshot(replicaSrv, replicaOps.Snapshot())
	assert.Contains(t, applied["applied"], "notification_channels")
	require.NotNil(t, replicaSrv.currentChannelRegistry())
	assert.Equal(t, 1, replicaSrv.currentChannelRegistry().Len())

	// 8. Validation rejections: changing type with "********" returns 400.
	badTypeBody := `{
		"server": {
			"notification_channels": [
				{
					"id": "` + slackID + `",
					"type": "discord",
					"params": {"webhook_url": "********"}
				}
			]
		}
	}`
	reqBad := adminRequest(http.MethodPut, "/api/v1/admin/server-config", badTypeBody)
	rrBad := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rrBad, reqBad, ops)
	assert.Equal(t, http.StatusBadRequest, rrBad.Code)

	// 9. Explicit empty list deletes the last channel and cleans up its secret.
	clearBody := `{"server": {"notification_channels": []}}`
	reqClear := adminRequest(http.MethodPut, "/api/v1/admin/server-config", clearBody)
	rrClear := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rrClear, reqClear, ops)
	require.Equal(t, http.StatusOK, rrClear.Code)
	assert.Empty(t, secStore.secrets)
	assert.Nil(t, srv.currentChannelRegistry())
}

func TestNotifSecrets_DBPutGetApply_NilSecretBackendFallback(t *testing.T) {
	setTempScionHome(t)
	secStore := newNotifTestSecretStore()
	srv, fakeStore, ops := newTestDBServerWithStore(t, secStore.asStore())
	srv.hubID = "hub-bare-1"
	srv.secretBackend = nil // explicitly exercise bare DB store fallback
	ops.server = srv

	putBody := `{
		"server": {
			"notification_channels": [
				{
					"id": "bare-slack",
					"type": "slack",
					"params": {
						"webhook_url": "https://hooks.slack.com/services/BARE-SECRET",
						"channel": "#bare"
					}
				}
			]
		}
	}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", putBody)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)
	require.Equal(t, http.StatusOK, rr.Code, "PUT response: %s", rr.Body.String())

	fakeStore.mu.Lock()
	rawJSON := string(fakeStore.settings["notifications"].Value)
	fakeStore.mu.Unlock()
	assert.NotContains(t, rawJSON, "BARE-SECRET")

	require.NotNil(t, srv.currentChannelRegistry())
	assert.Equal(t, 1, srv.currentChannelRegistry().Len())
}

func TestNotifSecrets_ApplySnapshot_MissingSecretSkipsChannelWithoutCrashing(t *testing.T) {
	setTempScionHome(t)
	ctx := context.Background()

	secStore := newNotifTestSecretStore()
	srv, fakeStore, ops := newTestDBServerWithStore(t, secStore.asStore())
	cipher := ciphertest.Cipher(t, ciphertest.Ring{Active: "k1", IDs: []string{"k1"}})
	srv.cipher = cipher
	srv.hubID = "hub-skip-1"
	srv.secretBackend = secret.NewLocalBackendWithCipher(secStore.asStore(), srv.hubID, cipher)
	ops.server = srv

	putBody := `{
		"server": {
			"notification_channels": [
				{"id": "ch-broken", "type": "slack", "params": {"webhook_url": "https://hooks.slack.com/services/BROKEN-SECRET"}},
				{"id": "ch-healthy", "type": "slack", "params": {"webhook_url": "https://hooks.slack.com/services/HEALTHY-SECRET"}}
			]
		}
	}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", putBody)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)
	require.Equal(t, http.StatusOK, rr.Code)

	// Delete ch-broken's secret directly from the backend and re-apply on a fresh server.
	hs := notifsecrets.HubSecretStore{Backend: srv.secretBackend, Store: secStore.asStore(), HubID: srv.hubID}
	require.NoError(t, notifsecrets.DeleteParam(ctx, hs, "ch-broken", "webhook_url"))

	srv2, _, _ := newTestDBServerWithStore(t, secStore.asStore())
	srv2.cipher = cipher
	srv2.hubID = srv.hubID
	srv2.secretBackend = srv.secretBackend
	ops2 := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, err := ops2.Refresh(ctx)
	require.NoError(t, err)

	var logBuf bytes.Buffer
	origDefault := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	defer func() {
		slog.SetDefault(origDefault)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	}()

	ApplySnapshot(srv2, ops2.Snapshot())
	require.NotNil(t, srv2.currentChannelRegistry())
	assert.Equal(t, 1, srv2.currentChannelRegistry().Len(), "healthy channel must remain active")
	assert.Equal(t, []int{0}, srv2.layer1ApplySkips().SkippedChannels)
	assert.Contains(t, logBuf.String(), "ch-broken")
	assert.NotContains(t, logBuf.String(), "HEALTHY-SECRET")
	assert.NotContains(t, logBuf.String(), "BROKEN-SECRET")
}

// flakyGetBackend wraps a SecretBackend and fails Get with a transient error
// for the first remainingFails calls before delegating to the real backend.
type flakyGetBackend struct {
	secret.SecretBackend
	remainingFails int
	failErr        error
}

func (f *flakyGetBackend) Get(ctx context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	if f.remainingFails > 0 {
		f.remainingFails--
		return nil, f.failErr
	}
	return f.SecretBackend.Get(ctx, name, scope, scopeID)
}

func TestNotifSecrets_ApplySnapshot_TransientErrorRetriesOnSameSnapshot(t *testing.T) {
	setTempScionHome(t)
	ctx := context.Background()

	secStore := newNotifTestSecretStore()
	srv, fakeStore, ops := newTestDBServerWithStore(t, secStore.asStore())
	cipher := ciphertest.Cipher(t, ciphertest.Ring{Active: "k1", IDs: []string{"k1"}})
	srv.cipher = cipher
	srv.hubID = "hub-retry-1"
	realBackend := secret.NewLocalBackendWithCipher(secStore.asStore(), srv.hubID, cipher)
	srv.secretBackend = realBackend
	ops.server = srv

	putBody := `{
		"server": {
			"notification_channels": [
				{"id": "ch-flaky", "type": "slack", "params": {"webhook_url": "https://hooks.slack.com/services/RETRY-SECRET"}},
				{"id": "ch-ok", "type": "slack", "params": {"webhook_url": "https://hooks.slack.com/services/OK-SECRET"}}
			]
		}
	}`
	req := adminRequest(http.MethodPut, "/api/v1/admin/server-config", putBody)
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, req, ops)
	require.Equal(t, http.StatusOK, rr.Code)

	// Fresh server with a backend whose first Get fails transiently.
	flaky := &flakyGetBackend{
		SecretBackend:  realBackend,
		remainingFails: 1,
		failErr:        errors.New("transient secret backend outage"),
	}
	srv2, _, _ := newTestDBServerWithStore(t, secStore.asStore())
	srv2.cipher = cipher
	srv2.hubID = srv.hubID
	srv2.secretBackend = flaky
	ops2 := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())
	_, err := ops2.Refresh(ctx)
	require.NoError(t, err)
	snap := ops2.Snapshot()

	// First ApplySnapshot: ch-flaky fails transiently, ch-ok still loads.
	applied1 := ApplySnapshot(srv2, snap)
	assert.Contains(t, applied1["applied"], "notification_channels")
	require.NotNil(t, srv2.currentChannelRegistry())
	assert.Equal(t, 1, srv2.currentChannelRegistry().Len())
	assert.Equal(t, []int{0}, srv2.layer1ApplySkips().SkippedChannels)

	// Second ApplySnapshot with the exact same snapshot: retries and loads both channels.
	applied2 := ApplySnapshot(srv2, snap)
	assert.Contains(t, applied2["applied"], "notification_channels")
	require.NotNil(t, srv2.currentChannelRegistry())
	assert.Equal(t, 2, srv2.currentChannelRegistry().Len())
	assert.Empty(t, srv2.layer1ApplySkips().SkippedChannels)

	// Third ApplySnapshot with the exact same snapshot: now clean, short-circuits.
	regAfterRetry := srv2.currentChannelRegistry()
	applied3 := ApplySnapshot(srv2, snap)
	assert.NotContains(t, applied3["applied"], "notification_channels")
	assert.Same(t, regAfterRetry, srv2.currentChannelRegistry())
}

func TestNotifSecrets_RefreshAndApplyResult_RetriesTransientSecretErrorOnUnchangedRevision(t *testing.T) {
	setTempScionHome(t)
	ctx := context.Background()

	secStore := newNotifTestSecretStore()
	srv, fakeStore, ops := newTestDBServerWithStore(t, secStore.asStore())
	cipher := ciphertest.Cipher(t, ciphertest.Ring{Active: "k1", IDs: []string{"k1"}})
	srv.cipher = cipher
	srv.hubID = "hub-poll-retry-1"
	realBackend := secret.NewLocalBackendWithCipher(secStore.asStore(), srv.hubID, cipher)
	srv.secretBackend = realBackend
	ops.server = srv

	putBody := `{
		"server": {
			"notification_channels": [
				{"id": "ch-flaky", "type": "slack", "params": {"webhook_url": "https://hooks.slack.com/services/POLL-RETRY-SECRET"}},
				{"id": "ch-ok", "type": "slack", "params": {"webhook_url": "https://hooks.slack.com/services/POLL-OK-SECRET"}}
			]
		}
	}`
	rr := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr, adminRequest(http.MethodPut, "/api/v1/admin/server-config", putBody), ops)
	require.Equal(t, http.StatusOK, rr.Code)

	// Fresh replica whose secret backend fails Get transiently on the first tick.
	flaky := &flakyGetBackend{
		SecretBackend:  realBackend,
		remainingFails: 1,
		failErr:        errors.New("transient secret backend outage"),
	}
	replicaSrv, _, _ := newTestDBServerWithStore(t, secStore.asStore())
	replicaSrv.cipher = cipher
	replicaSrv.hubID = srv.hubID
	replicaSrv.secretBackend = flaky
	replicaOps := NewOperationalSettings(fakeStore, emptyKoanf(), emptyKoanf())

	// Tick 1: initial refresh detects the notifications section; ch-flaky fails transiently.
	changed1, err := replicaOps.refreshAndApplyResult(ctx, replicaSrv)
	require.NoError(t, err)
	assert.Contains(t, changed1, "notifications")
	require.NotNil(t, replicaSrv.currentChannelRegistry())
	assert.Equal(t, 1, replicaSrv.currentChannelRegistry().Len())
	assert.Equal(t, []int{0}, replicaSrv.layer1ApplySkips().SkippedChannels)
	assert.True(t, replicaSrv.notificationApply.pendingRetry())

	// Tick 2: hub_settings revision is completely unchanged (changed == nil),
	// yet refreshAndApplyResult retries and recovers ch-flaky.
	changed2, err := replicaOps.refreshAndApplyResult(ctx, replicaSrv)
	require.NoError(t, err)
	assert.Empty(t, changed2)
	require.NotNil(t, replicaSrv.currentChannelRegistry())
	assert.Equal(t, 2, replicaSrv.currentChannelRegistry().Len())
	assert.Empty(t, replicaSrv.layer1ApplySkips().SkippedChannels)
	assert.False(t, replicaSrv.notificationApply.pendingRetry())

	// Tick 3: unchanged revision and no pending retry -> does not rebuild registry.
	regAfterRecovery := replicaSrv.currentChannelRegistry()
	changed3, err := replicaOps.refreshAndApplyResult(ctx, replicaSrv)
	require.NoError(t, err)
	assert.Empty(t, changed3)
	assert.Same(t, regAfterRecovery, replicaSrv.currentChannelRegistry())
}

func TestNotifSecrets_DBPut_PlansAgainstLiveRowNotStaleCache(t *testing.T) {
	setTempScionHome(t)
	ctx := context.Background()

	secStore := newNotifTestSecretStore()
	srv, fakeStore, ops := newTestDBServerWithStore(t, secStore.asStore())
	cipher := ciphertest.Cipher(t, ciphertest.Ring{Active: "k1", IDs: []string{"k1"}})
	srv.cipher = cipher
	srv.hubID = "hub-live-row-1"
	srv.secretBackend = secret.NewLocalBackendWithCipher(secStore.asStore(), srv.hubID, cipher)
	ops.server = srv

	// Initial PUT writes channel ch-a (rev 1) and populates ops cache.
	put1 := `{"server":{"notification_channels":[{"id":"ch-a","type":"slack","params":{"webhook_url":"https://hooks.slack.com/services/A1","channel":"#a"}}]}}`
	rr1 := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr1, adminRequest(http.MethodPut, "/api/v1/admin/server-config", put1), ops)
	require.Equal(t, http.StatusOK, rr1.Code)

	// Simulate another HA replica writing ch-b directly to fakeStore + secret store
	// WITHOUT refreshing ops (so ops.Snapshot() is stale and only knows ch-a).
	hs := notifsecrets.HubSecretStore{Backend: srv.secretBackend, Store: secStore.asStore(), HubID: srv.hubID}
	verB, err := notifsecrets.SetParam(ctx, hs, "ch-b", "slack", "webhook_url", "https://hooks.slack.com/services/B1", "other-admin", 0)
	require.NoError(t, err)
	liveDoc := opsettings.NotificationsSettings{
		NotificationChannels: []config.V1NotificationChannelConfig{
			{ID: "ch-a", Type: "slack", Params: map[string]string{"channel": "#a"}},
			{ID: "ch-b", Type: "slack", Params: map[string]string{"channel": "#b"}},
		},
		SecretVersions: map[string]map[string]int{
			"ch-a": {"webhook_url": 1},
			"ch-b": {"webhook_url": verB},
		},
	}
	liveBytes, err := json.Marshal(liveDoc)
	require.NoError(t, err)
	fakeStore.mu.Lock()
	fakeStore.settings["notifications"] = &store.HubSetting{
		Section:  "notifications",
		Value:    liveBytes,
		Revision: 2,
		Origin:   "managed",
	}
	fakeStore.mu.Unlock()

	// PUT without expected_revisions that echoes ch-b with "********" and updates ch-b's channel:
	// Must succeed because PlanPUT reads the live row (rev 2), NOT stale ops.Snapshot() (rev 1)!
	put2 := `{"server":{"notification_channels":[
		{"id":"ch-a","type":"slack","params":{"webhook_url":"********","channel":"#a"}},
		{"id":"ch-b","type":"slack","params":{"webhook_url":"********","channel":"#b-updated"}}
	]}}`
	rr2 := httptest.NewRecorder()
	srv.handlePutServerConfigDB(rr2, adminRequest(http.MethodPut, "/api/v1/admin/server-config", put2), ops)
	require.Equal(t, http.StatusOK, rr2.Code, "PUT against live row failed: %s", rr2.Body.String())

	// Both secrets must still exist and registry must have 2 channels.
	valB, err := notifsecrets.LoadParam(ctx, hs, "ch-b", "webhook_url")
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.slack.com/services/B1", valB)
	require.NotNil(t, srv.currentChannelRegistry())
	assert.Equal(t, 2, srv.currentChannelRegistry().Len())
}
