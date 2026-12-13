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
	"log"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/ciphertest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memSecretStore is a minimal in-memory store.SecretStore for unit tests.
type memSecretStore struct {
	store.SecretStore
	secrets map[string]*store.Secret
	failSet bool
	failDel bool
}

func newMemSecretStore() *memSecretStore {
	return &memSecretStore{secrets: make(map[string]*store.Secret)}
}

func memKey(scope, scopeID, key string) string {
	return scope + "|" + scopeID + "|" + key
}

func (m *memSecretStore) CreateSecret(_ context.Context, s *store.Secret) error {
	k := memKey(s.Scope, s.ScopeID, s.Key)
	if _, ok := m.secrets[k]; ok {
		return store.ErrAlreadyExists
	}
	cp := *s
	if cp.Version == 0 {
		cp.Version = 1
	}
	m.secrets[k] = &cp
	return nil
}

func (m *memSecretStore) GetSecret(_ context.Context, key, scope, scopeID string) (*store.Secret, error) {
	s, ok := m.secrets[memKey(scope, scopeID, key)]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (m *memSecretStore) GetSecretByID(_ context.Context, id string) (*store.Secret, error) {
	for _, s := range m.secrets {
		if s.ID == id {
			cp := *s
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (m *memSecretStore) GetSecretValue(_ context.Context, key, scope, scopeID string) (string, error) {
	s, ok := m.secrets[memKey(scope, scopeID, key)]
	if !ok {
		return "", store.ErrNotFound
	}
	return s.EncryptedValue, nil
}

func (m *memSecretStore) UpdateSecret(_ context.Context, s *store.Secret) error {
	k := memKey(s.Scope, s.ScopeID, s.Key)
	if _, ok := m.secrets[k]; !ok {
		return store.ErrNotFound
	}
	cp := *s
	m.secrets[k] = &cp
	return nil
}

func (m *memSecretStore) UpsertSecret(_ context.Context, s *store.Secret) (bool, error) {
	if m.failSet {
		return false, errors.New("injected upsert failure")
	}
	k := memKey(s.Scope, s.ScopeID, s.Key)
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
}

func (m *memSecretStore) DeleteSecret(_ context.Context, key, scope, scopeID string) error {
	if m.failDel {
		return errors.New("injected delete failure")
	}
	k := memKey(scope, scopeID, key)
	if _, ok := m.secrets[k]; !ok {
		return store.ErrNotFound
	}
	delete(m.secrets, k)
	return nil
}

func (m *memSecretStore) ListSecrets(_ context.Context, filter store.SecretFilter) ([]store.Secret, error) {
	var out []store.Secret
	for _, s := range m.secrets {
		if filter.Scope != "" && s.Scope != filter.Scope {
			continue
		}
		if filter.ScopeID != "" && s.ScopeID != filter.ScopeID {
			continue
		}
		if filter.Key != "" && s.Key != filter.Key {
			continue
		}
		out = append(out, *s)
	}
	return out, nil
}

func (m *memSecretStore) ListSecretsByScope(_ context.Context, scope, scopeID string) ([]store.Secret, error) {
	return m.ListSecrets(context.Background(), store.SecretFilter{Scope: scope, ScopeID: scopeID})
}

func (m *memSecretStore) CountSecrets(_ context.Context, filter store.SecretFilter) (int, error) {
	list, err := m.ListSecrets(context.Background(), filter)
	return len(list), err
}

func newTestCipher(t *testing.T) *secret.ValueCipher {
	t.Helper()
	return ciphertest.Cipher(t, ciphertest.Ring{Active: "k1", IDs: []string{"k1"}})
}

func TestIsSensitiveParam_ClosedTableAndFailClosed(t *testing.T) {
	nonSensitive := map[string][]string{
		"webhook": {"method"},
		"slack":   {"channel", "mention_on_urgent"},
		"discord": {"mention_on_urgent", "username", "avatar_url"},
		"teams":   {"app_id", "tenant_id", "conversation_id", "service_url"},
		"email":   {"host", "port", "from", "to", "username"},
	}
	sensitive := map[string][]string{
		"webhook": {"url", "headers", "unknown_token"},
		"slack":   {"webhook_url", "api_key", "extra"},
		"discord": {"webhook_url", "token"},
		"teams":   {"app_secret", "webhook_url"},
		"email":   {"password", "api_key"},
		"custom":  {"anything", "channel", "host"},
		"":        {"url"},
	}

	for chType, keys := range nonSensitive {
		for _, k := range keys {
			assert.False(t, IsSensitiveParam(chType, k), "%s.%s should be non-sensitive", chType, k)
		}
	}
	for chType, keys := range sensitive {
		for _, k := range keys {
			assert.True(t, IsSensitiveParam(chType, k), "%s.%s should be sensitive (fail-closed)", chType, k)
		}
	}
}

func TestValidChannelID(t *testing.T) {
	assert.True(t, ValidChannelID("ops-slack"))
	assert.True(t, ValidChannelID("a"))
	assert.True(t, ValidChannelID("550e8400-e29b-41d4-a716-446655440000"))
	assert.True(t, ValidChannelID(strings.Repeat("a", 63)))

	assert.False(t, ValidChannelID(""))
	assert.False(t, ValidChannelID("-leading-hyphen"))
	assert.False(t, ValidChannelID("has_underscore"))
	assert.False(t, ValidChannelID("HasUpperCase"))
	assert.False(t, ValidChannelID("has.dot"))
	assert.False(t, ValidChannelID(strings.Repeat("a", 64)))
}

func TestSecretKey_CollisionFreeAcrossGCPSanitization(t *testing.T) {
	// Mirror GCPBackend.gcpSecretName sanitization: invalid chars -> '-', max 255 chars.
	invalidGCPChars := regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	gcpSanitize := func(key string) string {
		// Prefix length: "scion-<12>-hub-<12>-" = 35 chars.
		raw := "scion-0123456789ab-hub-0123456789ab-" + key
		return invalidGCPChars.ReplaceAllString(raw, "-")
	}

	k1, err := SecretKey("a-b", "c")
	require.NoError(t, err)
	k2, err := SecretKey("a", "b-c")
	require.NoError(t, err)
	assert.NotEqual(t, k1, k2)
	assert.NotEqual(t, gcpSanitize(k1), gcpSanitize(k2))
	assert.Equal(t, "notif_channel__a-b__c", k1)
	assert.True(t, strings.HasPrefix(k2, "notif_channel__a__k-"))

	// Disjointness: a literal param key matching the hashed prefix + hex digest
	// uses "__k_..." whereas the hashed key uses "__k-...", so they can never collide.
	hashSuffix := strings.TrimPrefix(k2, "notif_channel__a__k-")
	kLiteral, err := SecretKey("a", "k_"+hashSuffix)
	require.NoError(t, err)
	assert.Equal(t, "notif_channel__a__k_"+hashSuffix, kLiteral)
	assert.NotEqual(t, k2, kLiteral)
	assert.NotEqual(t, gcpSanitize(k2), gcpSanitize(kLiteral))

	// Maximum-length channel ID (63) + max safe param key (64) stays well under 255 in GCP SM.
	maxID := strings.Repeat("a", 63)
	maxParam := strings.Repeat("p", 64)
	kMax, err := SecretKey(maxID, maxParam)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(gcpSanitize(kMax)), 255)

	// Long/arbitrary param key (>64 chars or special chars) hashes cleanly and stays under 255.
	longParam := "X-Custom-Auth-Header:" + strings.Repeat("x", 100)
	kLong, err := SecretKey(maxID, longParam)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(kLong, "notif_channel__"+maxID+"__k-"))
	assert.LessOrEqual(t, len(gcpSanitize(kLong)), 255)

	// Invalid ID or empty param key errors.
	_, err = SecretKey("bad_id", "url")
	assert.Error(t, err)
	_, err = SecretKey("good-id", "")
	assert.Error(t, err)
}

func TestSetLoadDeleteParam_LocalBackend(t *testing.T) {
	ctx := context.Background()
	st := newMemSecretStore()
	cipher := newTestCipher(t)
	lb := secret.NewLocalBackendWithCipher(st, "hub-1", cipher)

	hs := HubSecretStore{
		Backend: lb,
		Store:   st,
		HubID:   "hub-1",
	}

	ver1, err := SetParam(ctx, hs, "ops-slack", "slack", "webhook_url", "https://hooks.slack.com/secret-1", "admin-1", 0)
	require.NoError(t, err)
	assert.Equal(t, 1, ver1)

	// Verify stored record metadata and encryption at rest.
	key, err := SecretKey("ops-slack", "webhook_url")
	require.NoError(t, err)
	rec, err := st.GetSecret(ctx, key, store.ScopeHub, "hub-1")
	require.NoError(t, err)
	assert.Equal(t, store.SecretTypeInternal, rec.SecretType)
	assert.Equal(t, store.ScopeHub, rec.Scope)
	assert.Equal(t, "hub-1", rec.ScopeID)
	assert.NotContains(t, rec.EncryptedValue, "https://hooks.slack.com/secret-1")
	assert.NotContains(t, rec.Description, "https://hooks.slack.com/secret-1")

	val, err := LoadParam(ctx, hs, "ops-slack", "webhook_url")
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.slack.com/secret-1", val)

	// Rotate bumps version.
	ver2, err := SetParam(ctx, hs, "ops-slack", "slack", "webhook_url", "https://hooks.slack.com/secret-2", "admin-1", ver1)
	require.NoError(t, err)
	assert.Greater(t, ver2, ver1)

	val, err = LoadParam(ctx, hs, "ops-slack", "webhook_url")
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.slack.com/secret-2", val)

	// Non-internal secret is refused by LoadParam.
	rec.SecretType = store.SecretTypeEnvironment
	require.NoError(t, st.UpdateSecret(ctx, rec))
	_, err = LoadParam(ctx, hs, "ops-slack", "webhook_url")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Restore internal type and delete.
	rec.SecretType = store.SecretTypeInternal
	require.NoError(t, st.UpdateSecret(ctx, rec))
	require.NoError(t, DeleteParam(ctx, hs, "ops-slack", "webhook_url"))
	_, err = LoadParam(ctx, hs, "ops-slack", "webhook_url")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Deleting missing secret is idempotent.
	require.NoError(t, DeleteParam(ctx, hs, "ops-slack", "webhook_url"))
}

func TestSetLoadDeleteParam_NilBackendFallback(t *testing.T) {
	ctx := context.Background()
	st := newMemSecretStore()
	cipher := newTestCipher(t)

	hs := HubSecretStore{
		Backend: nil,
		Store:   st,
		HubID:   "hub-bare",
		Cipher:  cipher,
		OpenHubSecret: func(_ context.Context, stored string) (string, error) {
			return cipher.Decrypt(stored)
		},
	}

	ver1, err := SetParam(ctx, hs, "ops-email", "email", "password", "smtp-super-secret", "admin-1", 0)
	require.NoError(t, err)
	assert.Equal(t, 1, ver1)

	// Stored value must be sealed when cipher is managed.
	key, err := SecretKey("ops-email", "password")
	require.NoError(t, err)
	raw, err := st.GetSecretValue(ctx, key, store.ScopeHub, "hub-bare")
	require.NoError(t, err)
	assert.NotEqual(t, "smtp-super-secret", raw)

	val, err := LoadParam(ctx, hs, "ops-email", "password")
	require.NoError(t, err)
	assert.Equal(t, "smtp-super-secret", val)

	// Non-internal secret refused in nil-backend path too.
	rec, err := st.GetSecret(ctx, key, store.ScopeHub, "hub-bare")
	require.NoError(t, err)
	rec.SecretType = store.SecretTypeEnvironment
	require.NoError(t, st.UpdateSecret(ctx, rec))
	_, err = LoadParam(ctx, hs, "ops-email", "password")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// OpenHubSecret error (e.g. ErrPlaintextNotAdmitted) propagates.
	rec.SecretType = store.SecretTypeInternal
	require.NoError(t, st.UpdateSecret(ctx, rec))
	hs.OpenHubSecret = func(_ context.Context, _ string) (string, error) {
		return "", secret.ErrPlaintextNotAdmitted
	}
	_, err = LoadParam(ctx, hs, "ops-email", "password")
	assert.ErrorIs(t, err, secret.ErrPlaintextNotAdmitted)

	require.NoError(t, DeleteParam(ctx, hs, "ops-email", "password"))
	_, err = st.GetSecret(ctx, key, store.ScopeHub, "hub-bare")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestPlanPUT_ExtractAndStore_PartialEdit_Rotation_Orphans(t *testing.T) {
	ctx := context.Background()
	st := newMemSecretStore()
	lb := secret.NewLocalBackendWithCipher(st, "hub-1", newTestCipher(t))
	hs := HubSecretStore{Backend: lb, Store: st, HubID: "hub-1"}

	// 1. Initial create without ID (auto-assigned UUIDv4) + unknown fail-closed key.
	incoming1 := []config.V1NotificationChannelConfig{
		{
			Type: "slack",
			Params: map[string]string{
				"channel":      "#ops",
				"webhook_url":  "https://hooks.slack.com/services/SECRET1",
				"custom_token": "custom-secret-val",
			},
			FilterUrgentOnly: true,
		},
	}
	plan1, err := PlanPUT(incoming1, nil, nil)
	require.NoError(t, err)
	require.Len(t, plan1.StrippedChannels, 1)
	chID := plan1.StrippedChannels[0].ID
	assert.True(t, ValidChannelID(chID))

	doc1, created1, err := ExtractAndStore(ctx, hs, plan1, "admin-1")
	require.NoError(t, err)
	assert.Len(t, created1, 2)

	// Verify DB document has zero plaintext secrets.
	doc1JSON, err := json.Marshal(doc1)
	require.NoError(t, err)
	assert.NotContains(t, string(doc1JSON), "SECRET1")
	assert.NotContains(t, string(doc1JSON), "custom-secret-val")
	assert.Equal(t, map[string]string{"channel": "#ops"}, doc1.NotificationChannels[0].Params)
	assert.Equal(t, 1, doc1.SecretVersions[chID]["webhook_url"])
	assert.Equal(t, 1, doc1.SecretVersions[chID]["custom_token"])

	// SynthesizeMaskedParams produces expected GET view without mutating doc1.
	masked := SynthesizeMaskedParams(doc1.NotificationChannels, doc1.SecretVersions)
	assert.Equal(t, map[string]string{
		"channel":      "#ops",
		"webhook_url":  MaskedValue,
		"custom_token": MaskedValue,
	}, masked[0].Params)
	assert.Equal(t, map[string]string{"channel": "#ops"}, doc1.NotificationChannels[0].Params)

	// 2. Partial non-secret edit (change channel #ops -> #alerts, toggle FilterUrgentOnly)
	// while echoing "********" for webhook_url and clearing custom_token.
	incoming2 := []config.V1NotificationChannelConfig{
		{
			ID:   chID,
			Type: "slack",
			Params: map[string]string{
				"channel":     "#alerts",
				"webhook_url": MaskedValue,
			},
			FilterUrgentOnly: false,
		},
	}
	plan2, err := PlanPUT(incoming2, doc1.NotificationChannels, doc1.SecretVersions)
	require.NoError(t, err)
	assert.Empty(t, plan2.Writes)
	assert.Equal(t, []SecretRef{{ChannelID: chID, ParamKey: "custom_token"}}, plan2.Orphans)

	doc2, _, err := ExtractAndStore(ctx, hs, plan2, "admin-1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"channel": "#alerts"}, doc2.NotificationChannels[0].Params)
	assert.Equal(t, map[string]int{"webhook_url": 1}, doc2.SecretVersions[chID])

	DeleteOrphans(ctx, hs, plan2.Orphans)
	_, err = LoadParam(ctx, hs, chID, "custom_token")
	assert.ErrorIs(t, err, store.ErrNotFound)
	v, err := LoadParam(ctx, hs, chID, "webhook_url")
	require.NoError(t, err)
	assert.Equal(t, "https://hooks.slack.com/services/SECRET1", v)

	// 3. Rotate webhook_url -> version bumps from 1 to 2.
	incoming3 := []config.V1NotificationChannelConfig{
		{
			ID:   chID,
			Type: "slack",
			Params: map[string]string{
				"channel":     "#alerts",
				"webhook_url": "https://hooks.slack.com/services/SECRET2",
			},
		},
	}
	plan3, err := PlanPUT(incoming3, doc2.NotificationChannels, doc2.SecretVersions)
	require.NoError(t, err)
	doc3, _, err := ExtractAndStore(ctx, hs, plan3, "admin-1")
	require.NoError(t, err)
	assert.Equal(t, 2, doc3.SecretVersions[chID]["webhook_url"])

	// 4. Delete channel -> webhook_url becomes orphan and is deleted.
	plan4, err := PlanPUT([]config.V1NotificationChannelConfig{}, doc3.NotificationChannels, doc3.SecretVersions)
	require.NoError(t, err)
	assert.Equal(t, []SecretRef{{ChannelID: chID, ParamKey: "webhook_url"}}, plan4.Orphans)
	DeleteOrphans(ctx, hs, plan4.Orphans)
	_, err = LoadParam(ctx, hs, chID, "webhook_url")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestPlanPUT_ValidationErrors(t *testing.T) {
	stored := []config.V1NotificationChannelConfig{
		{ID: "ops-slack", Type: "slack", Params: map[string]string{"channel": "#ops"}},
	}
	storedVers := map[string]map[string]int{
		"ops-slack": {"webhook_url": 1},
	}

	cases := []struct {
		name     string
		incoming []config.V1NotificationChannelConfig
	}{
		{
			name: "invalid id with underscore",
			incoming: []config.V1NotificationChannelConfig{
				{ID: "ops_slack", Type: "slack", Params: map[string]string{"webhook_url": "https://example.com"}},
			},
		},
		{
			name: "duplicate id",
			incoming: []config.V1NotificationChannelConfig{
				{ID: "ops-slack", Type: "slack", Params: map[string]string{"webhook_url": MaskedValue}},
				{ID: "ops-slack", Type: "slack", Params: map[string]string{"webhook_url": "https://example.com"}},
			},
		},
		{
			name: "masked secret on unknown id",
			incoming: []config.V1NotificationChannelConfig{
				{ID: "other-id", Type: "slack", Params: map[string]string{"webhook_url": MaskedValue}},
			},
		},
		{
			name: "masked secret when channel type changed",
			incoming: []config.V1NotificationChannelConfig{
				{ID: "ops-slack", Type: "discord", Params: map[string]string{"webhook_url": MaskedValue}},
			},
		},
		{
			name: "masked secret for unstored param",
			incoming: []config.V1NotificationChannelConfig{
				{ID: "ops-slack", Type: "slack", Params: map[string]string{"webhook_url": MaskedValue, "extra": MaskedValue}},
			},
		},
		{
			name: "masked placeholder in non-secret param",
			incoming: []config.V1NotificationChannelConfig{
				{ID: "ops-slack", Type: "slack", Params: map[string]string{"channel": MaskedValue, "webhook_url": MaskedValue}},
			},
		},
		{
			name: "empty param key rejected",
			incoming: []config.V1NotificationChannelConfig{
				{ID: "ops-slack", Type: "slack", Params: map[string]string{"": "some-val", "webhook_url": MaskedValue}},
			},
		},
		{
			name: "id-less masked channel with changed field fails legacy match",
			incoming: []config.V1NotificationChannelConfig{
				{Type: "slack", Params: map[string]string{"channel": "#changed", "webhook_url": MaskedValue}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PlanPUT(tc.incoming, stored, storedVers)
			var valErr *ValidationError
			require.ErrorAs(t, err, &valErr)
		})
	}

	// Legacy ID-less unchanged echo succeeds and adopts stored ID.
	plan, err := PlanPUT([]config.V1NotificationChannelConfig{
		{Type: "slack", Params: map[string]string{"channel": "#ops", "webhook_url": MaskedValue}},
	}, stored, storedVers)
	require.NoError(t, err)
	require.Len(t, plan.StrippedChannels, 1)
	assert.Equal(t, "ops-slack", plan.StrippedChannels[0].ID)
	assert.Equal(t, 1, plan.KeptVersions["ops-slack"]["webhook_url"])
}

func TestDeleteOrphans_LogsNoSecretValues(t *testing.T) {
	ctx := context.Background()
	st := newMemSecretStore()
	st.failDel = true
	hs := HubSecretStore{Store: st, HubID: "hub-1"}

	var buf bytes.Buffer
	origDefault := slog.Default()
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer func() {
		slog.SetDefault(origDefault)
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	}()

	DeleteOrphans(ctx, hs, []SecretRef{{ChannelID: "ops-slack", ParamKey: "webhook_url"}})
	assert.Contains(t, buf.String(), "ops-slack")
	assert.Contains(t, buf.String(), "webhook_url")
	assert.Contains(t, buf.String(), "injected delete failure")
}
