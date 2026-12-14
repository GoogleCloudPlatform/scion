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

package notifsecrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/ciphertest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memHubSettingStore is a minimal in-memory store.HubSettingStore for migration
// unit tests, supporting CAS revision checks and injected conflicts.
type memHubSettingStore struct {
	store.HubSettingStore
	rows              map[string]*store.HubSetting
	upsertCalls       int
	conflictsToInject int
}

func newMemHubSettingStore() *memHubSettingStore {
	return &memHubSettingStore{rows: make(map[string]*store.HubSetting)}
}

func (m *memHubSettingStore) GetHubSetting(_ context.Context, section string) (*store.HubSetting, error) {
	r, ok := m.rows[section]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *r
	cp.Value = append(json.RawMessage(nil), r.Value...)
	return &cp, nil
}

func (m *memHubSettingStore) UpsertHubSetting(_ context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, origin string) (*store.HubSetting, error) {
	m.upsertCalls++
	if m.conflictsToInject > 0 {
		m.conflictsToInject--
		return nil, store.ErrRevisionConflict
	}
	cur, ok := m.rows[section]
	var curRev int64
	if ok {
		curRev = cur.Revision
	}
	if expectedRevision >= 0 && curRev != expectedRevision {
		return nil, store.ErrRevisionConflict
	}
	next := &store.HubSetting{
		Section:   section,
		Value:     append(json.RawMessage(nil), value...),
		Revision:  curRev + 1,
		UpdatedBy: updatedBy,
		Origin:    origin,
	}
	m.rows[section] = next
	cp := *next
	cp.Value = append(json.RawMessage(nil), next.Value...)
	return &cp, nil
}

// fakeGCPBackend mimics GCPBackend's secret ID sanitization (non-[A-Za-z0-9_-]
// -> '-', max 255 chars) and version-bumping semantics for migration and seed
// tests without needing GCP credentials.
type fakeGCPBackend struct {
	secret.SecretBackend
	hubID       string
	byGCPID     map[string]string // sanitized GCP SM secret ID -> latest plaintext value
	byKeyMeta   map[string]*secret.SecretMeta
	setCalls    int
	failOnCallN int // 1-based call index on which Set fails (0 = never)
}

var gcpSanitizeRE = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func newFakeGCPBackend(hubID string) *fakeGCPBackend {
	return &fakeGCPBackend{
		hubID:     hubID,
		byGCPID:   make(map[string]string),
		byKeyMeta: make(map[string]*secret.SecretMeta),
	}
}

func (f *fakeGCPBackend) gcpSecretID(scope, scopeID, name string) string {
	raw := "scion-" + f.hubID + "-" + scope + "-" + scopeID + "-" + name
	sanitized := gcpSanitizeRE.ReplaceAllString(raw, "-")
	if len(sanitized) > 255 {
		sanitized = sanitized[:255]
	}
	return sanitized
}

func (f *fakeGCPBackend) Set(_ context.Context, input *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	f.setCalls++
	if f.failOnCallN > 0 && f.setCalls == f.failOnCallN {
		return false, nil, errors.New("simulated GCP Secret Manager unavailable")
	}
	gcpID := f.gcpSecretID(input.Scope, input.ScopeID, input.Name)
	prev, exists := f.byKeyMeta[gcpID]
	ver := 1
	if exists {
		ver = prev.Version + 1
	}
	f.byGCPID[gcpID] = input.Value
	meta := &secret.SecretMeta{
		Name:       input.Name,
		SecretType: input.SecretType,
		Scope:      input.Scope,
		ScopeID:    input.ScopeID,
		Version:    ver,
	}
	f.byKeyMeta[gcpID] = meta
	cp := *meta
	return !exists, &cp, nil
}

func (f *fakeGCPBackend) GetMeta(_ context.Context, name, scope, scopeID string) (*secret.SecretMeta, error) {
	gcpID := f.gcpSecretID(scope, scopeID, name)
	meta, ok := f.byKeyMeta[gcpID]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *meta
	return &cp, nil
}

func (f *fakeGCPBackend) Get(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	gcpID := f.gcpSecretID(scope, scopeID, name)
	val, ok := f.byGCPID[gcpID]
	if !ok {
		return nil, store.ErrNotFound
	}
	meta := f.byKeyMeta[gcpID]
	return &secret.SecretWithValue{
		SecretMeta: *meta,
		Value:      val,
	}, nil
}

func (f *fakeGCPBackend) Delete(_ context.Context, name, scope, scopeID string) error {
	gcpID := f.gcpSecretID(scope, scopeID, name)
	if _, ok := f.byKeyMeta[gcpID]; !ok {
		return store.ErrNotFound
	}
	delete(f.byGCPID, gcpID)
	delete(f.byKeyMeta, gcpID)
	return nil
}

// legacyAllChannelTypesDoc returns a pre-Phase-1 hub_settings["notifications"]
// JSON payload: no channel IDs, plaintext secrets across all 5 channel types
// plus an unknown param key that must fail closed into the secret store.
func legacyAllChannelTypesDoc(t *testing.T) (json.RawMessage, []string) {
	t.Helper()
	secrets := []string{
		"https://hooks.slack.com/services/T00/B00/SLACKSECRET",
		"https://discord.com/api/webhooks/123/DISCORDSECRET",
		"https://example.invalid/webhook/WEBHOOKURLSECRET",
		"Authorization: Bearer WEBHOOKHEADERSECRET",
		"teams-app-secret-value-XYZ",
		"smtp-password-secret-987",
		"unknown-custom-token-ABC",
	}
	doc := opsettings.NotificationsSettings{
		NotificationChannels: []config.V1NotificationChannelConfig{
			{
				Type: "slack",
				Params: map[string]string{
					"channel":     "#ops",
					"webhook_url": secrets[0],
				},
				FilterUrgentOnly: true,
			},
			{
				Type: "discord",
				Params: map[string]string{
					"username":    "scion-bot",
					"webhook_url": secrets[1],
				},
			},
			{
				Type: "webhook",
				Params: map[string]string{
					"method":  "POST",
					"url":     secrets[2],
					"headers": secrets[3],
					"X-Extra": secrets[6],
				},
			},
			{
				Type: "teams",
				Params: map[string]string{
					"tenant_id":  "tenant-1",
					"app_secret": secrets[4],
				},
			},
			{
				Type: "email",
				Params: map[string]string{
					"host":     "smtp.example.test",
					"from":     "alerts@example.test",
					"password": secrets[5],
				},
			},
		},
	}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	return raw, secrets
}

func TestMigrateStoredChannels_LegacyFixture_LocalAndFakeGCP(t *testing.T) {
	const hubID = "hub-migrate-test"

	backends := []struct {
		name  string
		setup func(t *testing.T) (HubSecretStore, func(t *testing.T))
	}{
		{
			name: "LocalBackend",
			setup: func(t *testing.T) (HubSecretStore, func(t *testing.T)) {
				ms := newMemSecretStore()
				cipher := ciphertest.Cipher(t, ciphertest.Ring{Active: "k1", IDs: []string{"k1"}})
				lb := secret.NewLocalBackendWithCipher(ms, hubID, cipher)
				return HubSecretStore{Backend: lb, Store: ms, HubID: hubID}, func(t *testing.T) {
					for _, sec := range ms.secrets {
						assert.Equal(t, store.ScopeHub, sec.Scope)
						assert.Equal(t, hubID, sec.ScopeID)
						assert.Equal(t, store.SecretTypeInternal, sec.SecretType)
					}
				}
			},
		},
		{
			name: "FakeGCPBackend",
			setup: func(t *testing.T) (HubSecretStore, func(t *testing.T)) {
				fb := newFakeGCPBackend(hubID)
				return HubSecretStore{Backend: fb, HubID: hubID}, func(t *testing.T) {
					assert.Len(t, fb.byGCPID, 7, "all 7 sensitive params stored under unique GCP SM secret IDs")
					for gcpID, meta := range fb.byKeyMeta {
						assert.LessOrEqual(t, len(gcpID), 255)
						assert.Equal(t, store.ScopeHub, meta.Scope)
						assert.Equal(t, hubID, meta.ScopeID)
						assert.Equal(t, store.SecretTypeInternal, meta.SecretType)
					}
				}
			},
		},
		{
			name: "BareStoreFallback",
			setup: func(t *testing.T) (HubSecretStore, func(t *testing.T)) {
				ms := newMemSecretStore()
				cipher := ciphertest.Cipher(t, ciphertest.Ring{Active: "k1", IDs: []string{"k1"}})
				return HubSecretStore{
						Store:  ms,
						HubID:  hubID,
						Cipher: cipher,
						OpenHubSecret: func(_ context.Context, stored string) (string, error) {
							return cipher.Decrypt(stored)
						},
					}, func(t *testing.T) {
						assert.Len(t, ms.secrets, 7)
					}
			},
		},
	}

	for _, tc := range backends {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			hs, verifyBackend := tc.setup(t)
			legacyRaw, secretValues := legacyAllChannelTypesDoc(t)

			st := newMemHubSettingStore()
			st.rows["notifications"] = &store.HubSetting{
				Section:   "notifications",
				Value:     legacyRaw,
				Revision:  4,
				UpdatedBy: "admin",
				Origin:    opsettings.OriginManaged,
			}

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, nil))

			// First run: migrates all 5 channels & 7 sensitive params.
			migrated, err := MigrateStoredChannels(ctx, st, hs, logger)
			require.NoError(t, err)
			require.True(t, migrated)

			row, err := st.GetHubSetting(ctx, "notifications")
			require.NoError(t, err)
			assert.Equal(t, int64(5), row.Revision)
			assert.Equal(t, opsettings.OriginManaged, row.Origin, "existing origin must be preserved")

			// Zero plaintext secrets in hub_settings or logs.
			for _, secVal := range secretValues {
				assert.NotContains(t, string(row.Value), secVal, "hub_settings must not retain plaintext secret")
				assert.NotContains(t, logBuf.String(), secVal, "logs must not contain plaintext secret")
			}

			var migratedDoc opsettings.NotificationsSettings
			require.NoError(t, json.Unmarshal(row.Value, &migratedDoc))
			require.Len(t, migratedDoc.NotificationChannels, 5)

			// Verify IDs, preserved non-secret params, and LoadParam round-trip.
			for _, ch := range migratedDoc.NotificationChannels {
				assert.True(t, ValidChannelID(ch.ID), "backfilled ID %q must be valid", ch.ID)
				for k := range ch.Params {
					assert.False(t, IsSensitiveParam(ch.Type, k), "sensitive param %s/%s must be stripped", ch.Type, k)
				}
			}
			assert.Equal(t, "#ops", migratedDoc.NotificationChannels[0].Params["channel"])
			assert.Equal(t, "scion-bot", migratedDoc.NotificationChannels[1].Params["username"])
			assert.Equal(t, "POST", migratedDoc.NotificationChannels[2].Params["method"])
			assert.Equal(t, "tenant-1", migratedDoc.NotificationChannels[3].Params["tenant_id"])
			assert.Equal(t, "smtp.example.test", migratedDoc.NotificationChannels[4].Params["host"])

			gotSlack, err := LoadParam(ctx, hs, migratedDoc.NotificationChannels[0].ID, "webhook_url")
			require.NoError(t, err)
			assert.Equal(t, secretValues[0], gotSlack)

			gotHeaders, err := LoadParam(ctx, hs, migratedDoc.NotificationChannels[2].ID, "headers")
			require.NoError(t, err)
			assert.Equal(t, secretValues[3], gotHeaders)

			gotUnknown, err := LoadParam(ctx, hs, migratedDoc.NotificationChannels[2].ID, "X-Extra")
			require.NoError(t, err)
			assert.Equal(t, secretValues[6], gotUnknown)

			verifyBackend(t)

			// Second run: idempotent fast path, zero DB writes.
			callsBefore := st.upsertCalls
			migrated2, err := MigrateStoredChannels(ctx, st, hs, logger)
			require.NoError(t, err)
			assert.False(t, migrated2)
			assert.Equal(t, callsBefore, st.upsertCalls)
		})
	}
}

func TestMigrateStoredChannels_PartialFailureIsFailClosedAndRetriesCleanly(t *testing.T) {
	ctx := context.Background()
	const hubID = "hub-fail-closed"
	fb := newFakeGCPBackend(hubID)
	fb.failOnCallN = 3 // fail on 3rd secret write
	hs := HubSecretStore{Backend: fb, HubID: hubID}

	legacyRaw, secretValues := legacyAllChannelTypesDoc(t)
	st := newMemHubSettingStore()
	st.rows["notifications"] = &store.HubSetting{
		Section:   "notifications",
		Value:     legacyRaw,
		Revision:  2,
		UpdatedBy: "seed",
		Origin:    opsettings.OriginSeeded,
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	migrated, err := MigrateStoredChannels(ctx, st, hs, logger)
	require.Error(t, err)
	assert.False(t, migrated)
	assert.Equal(t, 0, st.upsertCalls, "hub_settings must not be modified on secret write failure")
	assert.JSONEq(t, string(legacyRaw), string(st.rows["notifications"].Value), "legacy plaintext must stay intact for retry")
	assert.Empty(t, fb.byGCPID, "secrets written for uncommitted new UUIDs must be rolled back")

	// Logs and error must not leak any secret values.
	for _, secVal := range secretValues {
		assert.NotContains(t, err.Error(), secVal)
		assert.NotContains(t, logBuf.String(), secVal)
	}

	// Backend recovers: next startup succeeds cleanly.
	fb.failOnCallN = 0
	migrated, err = MigrateStoredChannels(ctx, st, hs, logger)
	require.NoError(t, err)
	assert.True(t, migrated)
	assert.Equal(t, opsettings.OriginSeeded, st.rows["notifications"].Origin)
	assert.Len(t, fb.byGCPID, 7)
}

func TestMigrateStoredChannels_RetriesOnRevisionConflict(t *testing.T) {
	ctx := context.Background()
	fb := newFakeGCPBackend("hub-cas")
	hs := HubSecretStore{Backend: fb, HubID: "hub-cas"}

	legacyRaw, _ := legacyAllChannelTypesDoc(t)
	st := newMemHubSettingStore()
	st.conflictsToInject = 1
	st.rows["notifications"] = &store.HubSetting{
		Section:  "notifications",
		Value:    legacyRaw,
		Revision: 1,
		Origin:   opsettings.OriginManaged,
	}

	migrated, err := MigrateStoredChannels(ctx, st, hs, nil)
	require.NoError(t, err)
	assert.True(t, migrated)
	assert.Equal(t, 2, st.upsertCalls)
	assert.Equal(t, int64(2), st.rows["notifications"].Revision)
	// First attempt's brand-new UUID secrets were rolled back on conflict, so
	// only the winning attempt's 7 secrets remain.
	assert.Len(t, fb.byGCPID, 7)
}

func TestExtractSeedDoc_DeterministicAndNoChurnOnRestart(t *testing.T) {
	ctx := context.Background()
	const hubID = "hub-seed"
	fb := newFakeGCPBackend(hubID)
	hs := HubSecretStore{Backend: fb, HubID: hubID}

	const slackSecret = "https://hooks.slack.com/services/T1/B1/SEEDSECRET1"
	const rotatedSecret = "https://hooks.slack.com/services/T1/B1/SEEDSECRET2"

	seedInput := opsettings.NotificationsSettings{
		NotificationChannels: []config.V1NotificationChannelConfig{
			{
				Type: "slack",
				Params: map[string]string{
					"channel":     "#alerts",
					"webhook_url": slackSecret,
				},
			},
			{
				ID:   "explicit-hook",
				Type: "webhook",
				Params: map[string]string{
					"method": "POST",
					"url":    "https://example.invalid/hook/SEEDHOOK",
				},
			},
		},
	}
	bootstrapRaw, err := json.Marshal(seedInput)
	require.NoError(t, err)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	// Boot 1: extracts secrets, assigns deterministic ID "seed-0-slack", preserves "explicit-hook".
	doc1, err := ExtractSeedDoc(ctx, hs, bootstrapRaw, nil, logger)
	require.NoError(t, err)
	assert.NotContains(t, string(doc1), slackSecret)
	assert.NotContains(t, string(doc1), "SEEDHOOK")
	assert.NotContains(t, logBuf.String(), slackSecret)
	assert.NotContains(t, logBuf.String(), "SEEDHOOK")
	assert.Contains(t, logBuf.String(), "settings.yaml")

	var parsed1 opsettings.NotificationsSettings
	require.NoError(t, json.Unmarshal(doc1, &parsed1))
	require.Len(t, parsed1.NotificationChannels, 2)
	assert.Equal(t, "seed-0-slack", parsed1.NotificationChannels[0].ID)
	assert.Equal(t, "#alerts", parsed1.NotificationChannels[0].Params["channel"])
	assert.NotContains(t, parsed1.NotificationChannels[0].Params, "webhook_url")
	assert.Equal(t, "explicit-hook", parsed1.NotificationChannels[1].ID)
	assert.Equal(t, 1, parsed1.SecretVersions["seed-0-slack"]["webhook_url"])
	assert.Equal(t, 1, parsed1.SecretVersions["explicit-hook"]["url"])
	assert.Equal(t, 2, fb.setCalls)

	// Boot 2 (unchanged settings.yaml): zero Set calls, identical JSON document!
	doc2, err := ExtractSeedDoc(ctx, hs, bootstrapRaw, doc1, logger)
	require.NoError(t, err)
	assert.Equal(t, 2, fb.setCalls, "unchanged seed secret must not churn SecretBackend versions")
	assert.JSONEq(t, string(doc1), string(doc2), "repeated boot must produce identical doc so syncHubSettings skips write")

	// Boot 3 (rotated secret in settings.yaml): calls Set once and bumps version to 2.
	seedInput.NotificationChannels[0].Params["webhook_url"] = rotatedSecret
	rotatedRaw, err := json.Marshal(seedInput)
	require.NoError(t, err)
	doc3, err := ExtractSeedDoc(ctx, hs, rotatedRaw, doc2, logger)
	require.NoError(t, err)
	assert.Equal(t, 3, fb.setCalls)

	var parsed3 opsettings.NotificationsSettings
	require.NoError(t, json.Unmarshal(doc3, &parsed3))
	assert.Equal(t, 2, parsed3.SecretVersions["seed-0-slack"]["webhook_url"])
	assert.Equal(t, 1, parsed3.SecretVersions["explicit-hook"]["url"])

	gotVal, err := LoadParam(ctx, hs, "seed-0-slack", "webhook_url")
	require.NoError(t, err)
	assert.Equal(t, rotatedSecret, gotVal)
}

func TestExtractSeedDoc_FailClosedOnBackendError(t *testing.T) {
	ctx := context.Background()
	fb := newFakeGCPBackend("hub-seed-fail")
	fb.failOnCallN = 1
	hs := HubSecretStore{Backend: fb, HubID: "hub-seed-fail"}

	const secretVal = "https://hooks.slack.com/services/T1/B1/MUSTNOTLEAK"
	raw, err := json.Marshal(opsettings.NotificationsSettings{
		NotificationChannels: []config.V1NotificationChannelConfig{
			{Type: "slack", Params: map[string]string{"webhook_url": secretVal}},
		},
	})
	require.NoError(t, err)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	out, err := ExtractSeedDoc(ctx, hs, raw, nil, logger)
	require.Error(t, err)
	assert.Nil(t, out)
	assert.NotContains(t, err.Error(), secretVal)
	assert.NotContains(t, logBuf.String(), secretVal)
}

func TestMigrateStoredChannels_NeverOverwritesWithMaskedPlaceholder(t *testing.T) {
	ctx := context.Background()
	const hubID = "hub-masked-mig"
	const realSecret = "https://hooks.slack.com/services/T1/B1/REALMIGSECRET"

	fb := newFakeGCPBackend(hubID)
	hs := HubSecretStore{Backend: fb, HubID: hubID}

	// Pre-populate real secret at version 2 (two writes) for existing-slack.
	_, err := SetParam(ctx, hs, "existing-slack", "slack", "webhook_url", "v1-old", "admin", 0)
	require.NoError(t, err)
	ver, err := SetParam(ctx, hs, "existing-slack", "slack", "webhook_url", realSecret, "admin", 1)
	require.NoError(t, err)
	require.Equal(t, 2, ver)
	setsBefore := fb.setCalls

	// Row contains masked placeholders for both existing-slack (missing from
	// SecretVersions) and orphan-slack (missing from SecretBackend entirely).
	raw, err := json.Marshal(opsettings.NotificationsSettings{
		NotificationChannels: []config.V1NotificationChannelConfig{
			{
				ID:   "existing-slack",
				Type: "slack",
				Params: map[string]string{
					"channel":     "#ops",
					"webhook_url": MaskedValue,
				},
			},
			{
				ID:   "orphan-slack",
				Type: "slack",
				Params: map[string]string{
					"channel":     "#orphan",
					"webhook_url": MaskedValue,
				},
			},
		},
	})
	require.NoError(t, err)

	st := newMemHubSettingStore()
	st.rows["notifications"] = &store.HubSetting{
		Section:  "notifications",
		Value:    raw,
		Revision: 3,
		Origin:   opsettings.OriginManaged,
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	migrated, err := MigrateStoredChannels(ctx, st, hs, logger)
	require.NoError(t, err)
	assert.True(t, migrated)
	assert.Equal(t, setsBefore, fb.setCalls, "masked placeholder must never trigger SecretBackend.Set")

	// Real secret must remain intact.
	got, err := LoadParam(ctx, hs, "existing-slack", "webhook_url")
	require.NoError(t, err)
	assert.Equal(t, realSecret, got)

	// Orphan channel must not have had "********" written to SecretBackend.
	_, err = LoadParam(ctx, hs, "orphan-slack", "webhook_url")
	assert.ErrorIs(t, err, store.ErrNotFound)

	var after opsettings.NotificationsSettings
	require.NoError(t, json.Unmarshal(st.rows["notifications"].Value, &after))
	assert.Equal(t, 2, after.SecretVersions["existing-slack"]["webhook_url"])
	assert.Empty(t, after.SecretVersions["orphan-slack"], "must not fabricate a version when no secret exists")
	assert.NotContains(t, after.NotificationChannels[0].Params, "webhook_url")
	assert.NotContains(t, after.NotificationChannels[1].Params, "webhook_url")
	assert.Contains(t, logBuf.String(), "orphan-slack")
	assert.NotContains(t, logBuf.String(), realSecret)
}

func TestExtractSeedDoc_NeverOverwritesWithMaskedPlaceholder(t *testing.T) {
	ctx := context.Background()
	const hubID = "hub-masked-seed"
	const realSecret = "https://hooks.slack.com/services/T1/B1/REALSEEDSECRET"

	fb := newFakeGCPBackend(hubID)
	hs := HubSecretStore{Backend: fb, HubID: hubID}

	ver, err := SetParam(ctx, hs, "seed-0-slack", "slack", "webhook_url", realSecret, "seed", 0)
	require.NoError(t, err)
	require.Equal(t, 1, ver)
	setsBefore := fb.setCalls

	raw, err := json.Marshal(opsettings.NotificationsSettings{
		NotificationChannels: []config.V1NotificationChannelConfig{
			{
				Type: "slack",
				Params: map[string]string{
					"channel":     "#ops",
					"webhook_url": MaskedValue,
				},
			},
			{
				Type: "discord",
				Params: map[string]string{
					"username":    "bot",
					"webhook_url": MaskedValue,
				},
			},
		},
	})
	require.NoError(t, err)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	out, err := ExtractSeedDoc(ctx, hs, raw, nil, logger)
	require.NoError(t, err)
	assert.Equal(t, setsBefore, fb.setCalls, "masked placeholder must never trigger SecretBackend.Set")

	got, err := LoadParam(ctx, hs, "seed-0-slack", "webhook_url")
	require.NoError(t, err)
	assert.Equal(t, realSecret, got)

	_, err = LoadParam(ctx, hs, "seed-1-discord", "webhook_url")
	assert.ErrorIs(t, err, store.ErrNotFound)

	var parsed opsettings.NotificationsSettings
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, 1, parsed.SecretVersions["seed-0-slack"]["webhook_url"])
	assert.Empty(t, parsed.SecretVersions["seed-1-discord"], "must not fabricate a version when no secret exists")
	assert.NotContains(t, parsed.NotificationChannels[0].Params, "webhook_url")
	assert.NotContains(t, parsed.NotificationChannels[1].Params, "webhook_url")
	assert.Contains(t, logBuf.String(), "seed-1-discord")
	assert.NotContains(t, logBuf.String(), realSecret)
}
