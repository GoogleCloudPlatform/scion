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
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/ciphertest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Phase 2 (ptone/scion#1530 §5, §6) integration of the shared ValueCipher
// with real stores: signing-key backups, OIDC key and keyset, the conduit
// grant ring, the startup audit and the encryption policy check. Every key
// here is a synthetic ciphertest fixture.

const encTestHubID = "enc-test-hub"

// encSigningKeys are the eight ensureSigningKey backups New creates.
var encSigningKeys = []string{
	SecretKeyAgentSigningKey, SecretKeyUserSigningKey, SecretKeyDownloadSigningKey,
	SecretKeyArtifactViewKey, SecretKeyArtifactAppBindingKey, SecretKeyAttachmentDeliveryKey, SecretKeyListCursorKey,
	SecretKeyPortViewKey, SecretKeyGitHubScopeKey,
}

// newOIDCHubTestStore creates an in-memory SQLite store for the OIDC key
// manager tests that stay in package hub.
func newOIDCHubTestStore(t *testing.T) store.Store {
	t.Helper()
	s, err := newTestStore(t, ":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}
	return s
}

// v2Cipher is a managed cipher writing enc:v2: under active, holding ids.
func v2Cipher(t *testing.T, active string, ids ...string) *secret.ValueCipher {
	t.Helper()
	return ciphertest.Cipher(t, ciphertest.Ring{Active: active, IDs: ids, WriteFormat: keyring.WriteV2,
		V1Readers: keepIf(ids, keyring.LegacyID)})
}

func keepIf(ids []string, want string) []string {
	out := []string{}
	for _, id := range ids {
		if id == want {
			out = append(out, id)
		}
	}
	return out
}

// encServer builds a hub on st with cipher c and, when withBackend, a
// local secret backend sharing c.
func encServer(t *testing.T, st store.Store, c *secret.ValueCipher, withBackend bool) *Server {
	t.Helper()
	srv, err := encServerErr(t, st, c, withBackend)
	require.NoError(t, err)
	return srv
}

func encServerErr(t *testing.T, st store.Store, c *secret.ValueCipher, withBackend bool) (*Server, error) {
	t.Helper()
	cfg := DefaultServerConfig()
	cfg.HubID = encTestHubID
	cfg.ValueCipher = c
	if withBackend {
		cfg.SecretBackend = secret.NewLocalBackendWithCipher(st, encTestHubID, c)
	}
	return newTestHubServer(t, cfg, st)
}

// legacyServer builds a legacy-mode hub over sharedSecret (no ValueCipher
// injected: New builds it).
func legacyServer(t *testing.T, st store.Store, sharedSecret string) *Server {
	t.Helper()
	cfg := DefaultServerConfig()
	cfg.HubID = encTestHubID
	cfg.SharedSigningSecret = sharedSecret
	cfg.SecretBackend = secret.NewLocalBackend(st, encTestHubID, sharedSecret)
	srv, err := newTestHubServer(t, cfg, st)
	require.NoError(t, err)
	return srv
}

func encStore(t *testing.T) store.Store {
	t.Helper()
	st, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	return st
}

type rowSnap struct {
	value   string
	version int
	ref     string
}

func snapRows(t *testing.T, st store.Store, keys ...string) map[string]rowSnap {
	t.Helper()
	out := map[string]rowSnap{}
	for _, k := range keys {
		r, err := st.GetSecret(context.Background(), k, store.ScopeHub, encTestHubID)
		require.NoError(t, err, k)
		out[k] = rowSnap{r.EncryptedValue, r.Version, r.SecretRef}
	}
	return out
}

func signingKeyBytes(t *testing.T, srv *Server) map[string][]byte {
	t.Helper()
	// The download key is held by srv.downloadKeys (capability_keys.go).
	// These test servers run without a keyring file, so it is the fixed
	// legacy key resolved from the signing-key backup, and the active key
	// of that one-key ring is exactly those bytes.
	var download []byte
	if srv.downloadKeys.ring != nil {
		if k, err := srv.downloadKeys.ring.Active(srv.downloadKeys.purpose, time.Now()); err == nil {
			download = append([]byte{}, k.Bytes()...)
		}
	}
	keys := map[string][]byte{
		SecretKeyAgentSigningKey:    append([]byte{}, srv.agentTokenService.config.SigningKey...),
		SecretKeyUserSigningKey:     append([]byte{}, srv.userTokenService.config.SigningKey...),
		SecretKeyDownloadSigningKey: download,
	}
	// Every signing key is 32 bytes. A missing key must fail here rather than
	// compare equal to another missing key in the callers' round-trip checks.
	for name, key := range keys {
		require.Len(t, key, 32, "%s", name)
	}
	return keys
}

func readyz(t *testing.T, srv *Server) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body["reason"]
}

// sealForeign seals plaintext with a cipher whose key the servers under
// test do not hold (same key ID, different bytes).
func sealForeign(t *testing.T, kid, plaintext string) string {
	t.Helper()
	foreign := ciphertest.Cipher(t, ciphertest.Ring{Active: kid, IDs: []string{kid},
		Keys: map[string][]byte{kid: []byte("FAKE-FOREIGN-KEY-0000000000000000")[:32]}})
	v, err := foreign.Encrypt(plaintext)
	require.NoError(t, err)
	return v
}

func seedInfraRow(t *testing.T, st store.Store, key, value, ref string) {
	t.Helper()
	_, err := st.UpsertSecret(context.Background(), &store.Secret{
		ID: signingKeySecretID(key, encTestHubID), Key: key, EncryptedValue: value, SecretRef: ref,
		Scope: store.ScopeHub, ScopeID: encTestHubID, SecretType: store.SecretTypeInternal,
		Description: "seeded " + key,
	})
	require.NoError(t, err)
}

func randomB64Key(t *testing.T) (string, []byte) {
	t.Helper()
	k := make([]byte, 32)
	_, err := rand.Read(k)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(k), k
}

// Acceptance: full real-store roundtrip of the signing backups under an
// independent v2 encryption key, across a restart.
func TestEncryptionRing_SigningBackupRoundTrip(t *testing.T) {
	st := encStore(t)
	c := v2Cipher(t, "k2", "k2")
	srv1 := encServer(t, st, c, true)
	before := signingKeyBytes(t, srv1)
	rows := snapRows(t, st, encSigningKeys...)
	for k, r := range rows {
		assert.True(t, strings.HasPrefix(r.value, "enc:v2:k2:"), "%s backup is not enc:v2:k2", k)
	}
	assert.Empty(t, srv1.EncryptionAudit().Unreadable)

	srv2 := encServer(t, st, c, true)
	after := signingKeyBytes(t, srv2)
	for k, b := range before {
		assert.True(t, bytes.Equal(b, after[k]), "%s changed across restart", k)
	}
	code, reason := readyz(t, srv2)
	assert.NotEqual(t, readyReasonBackupUnreadable, reason)
	_ = code
}

// Acceptance: a wrong or missing decrypt key never overwrites an existing
// record, in managed and legacy mode; managed mode is not ready
// (backup_unreadable), legacy mode keeps serving with the diagnostic.
func TestWrongKey_NoOverwrite_SigningBackup(t *testing.T) {
	t.Run("managed", func(t *testing.T) {
		st := encStore(t)
		encServer(t, st, v2Cipher(t, "k2", "k2"), true)
		before := snapRows(t, st, encSigningKeys...)

		// The k2 key is missing from the new ring.
		srv := encServer(t, st, v2Cipher(t, "k3", "k3"), true)
		assert.Equal(t, before, snapRows(t, st, encSigningKeys...), "an unreadable backup was overwritten")
		audit := srv.EncryptionAudit()
		assert.Len(t, audit.BackupUnreadable, len(encSigningKeys))
		for _, r := range audit.BackupUnreadable {
			assert.Equal(t, secret.FailureUnknownKeyID, r.Kind)
		}
		code, reason := readyz(t, srv)
		assert.Equal(t, http.StatusServiceUnavailable, code)
		assert.Equal(t, readyReasonBackupUnreadable, reason)

		// A second restart with the wrong key still changes nothing.
		encServer(t, st, v2Cipher(t, "k3", "k3"), true)
		assert.Equal(t, before, snapRows(t, st, encSigningKeys...))

		// Restoring the original key recovers every record unchanged.
		ok := encServer(t, st, v2Cipher(t, "k2", "k2"), true)
		assert.Empty(t, ok.EncryptionAudit().BackupUnreadable)
	})
	t.Run("legacy", func(t *testing.T) {
		st := encStore(t)
		// Generated (not derived) keys, encrypted under secret A.
		cfg := DefaultServerConfig()
		cfg.HubID = encTestHubID
		cfg.ValueCipher = secret.NewLegacyValueCipher("FAKE-legacy-secret-A")
		cfg.SecretBackend = secret.NewLocalBackendWithCipher(st, encTestHubID, cfg.ValueCipher)
		_, err := newTestHubServer(t, cfg, st)
		require.NoError(t, err)
		before := snapRows(t, st, encSigningKeys...)

		// The server secret changed: derived keys are synced, but every
		// unreadable backup is preserved.
		srv := legacyServer(t, st, "FAKE-legacy-secret-B")
		assert.Equal(t, before, snapRows(t, st, encSigningKeys...), "an unreadable backup was overwritten")
		audit := srv.EncryptionAudit()
		assert.Len(t, audit.BackupUnreadable, len(encSigningKeys))
		_, reason := readyz(t, srv)
		assert.NotEqual(t, readyReasonBackupUnreadable, reason, "legacy mode reports, it does not block readiness")
	})
}

// externalBackend stands in for an authoritative external secret backend
// that resolves the agent signing key itself.
type externalBackend struct {
	secret.SecretBackend
	values map[string]string
	types  map[string]string
}

func (b *externalBackend) Get(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	if v, ok := b.values[name]; ok {
		return &secret.SecretWithValue{SecretMeta: secret.SecretMeta{Name: name, Scope: scope, ScopeID: scopeID, SecretType: b.types[name]}, Value: v}, nil
	}
	return nil, store.ErrNotFound
}

func (b *externalBackend) Set(_ context.Context, in *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	if b.types != nil && in.SecretType != "" {
		b.types[in.Name] = in.SecretType
	}
	return true, &secret.SecretMeta{Name: in.Name, Scope: in.Scope, ScopeID: in.ScopeID, SecretType: in.SecretType}, nil
}

func (b *externalBackend) SetIfNotExists(_ context.Context, in *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	if b.values == nil {
		b.values = map[string]string{}
	}
	if b.types == nil {
		b.types = map[string]string{}
	}
	if _, exists := b.values[in.Name]; exists {
		return false, &secret.SecretMeta{Name: in.Name, Scope: in.Scope, ScopeID: in.ScopeID, SecretType: b.types[in.Name]}, nil
	}
	b.values[in.Name] = in.Value
	b.types[in.Name] = in.SecretType
	return true, &secret.SecretMeta{Name: in.Name, Scope: in.Scope, ScopeID: in.ScopeID, SecretType: in.SecretType}, nil
}

func (b *externalBackend) SetIfVersion(context.Context, *secret.SetSecretInput, int) (*secret.SecretMeta, error) {
	return nil, store.ErrNotFound
}

func (b *externalBackend) Delete(context.Context, string, string, string) error { return nil }

// Acceptance: a pre-existing unreadable backup is reported even when the
// external backend loading succeeds, and it is not overwritten.
func TestAudit_UnreadableBackupReportedWithExternalBackend(t *testing.T) {
	for _, mode := range []string{"managed", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			st := encStore(t)
			encoded, raw := randomB64Key(t)
			seedInfraRow(t, st, SecretKeyAgentSigningKey, sealForeign(t, "k2", encoded), "")
			before := snapRows(t, st, SecretKeyAgentSigningKey)

			cfg := DefaultServerConfig()
			cfg.HubID = encTestHubID
			cfg.SecretBackend = &externalBackend{values: map[string]string{SecretKeyAgentSigningKey: encoded}}
			if mode == "managed" {
				cfg.ValueCipher = v2Cipher(t, "k2", "k2")
			} else {
				cfg.ValueCipher = secret.NewLegacyValueCipher("FAKE-legacy-secret-A")
			}
			srv, err := newTestHubServer(t, cfg, st)
			require.NoError(t, err)

			// The external backend supplied the key...
			assert.True(t, bytes.Equal(raw, srv.agentTokenService.config.SigningKey))
			// ...but the unreadable local backup is reported and preserved.
			audit := srv.EncryptionAudit()
			require.Len(t, audit.BackupUnreadable, 1)
			assert.Equal(t, SecretKeyAgentSigningKey, audit.BackupUnreadable[0].Key)
			assert.Equal(t, before, snapRows(t, st, SecretKeyAgentSigningKey))
			code, reason := readyz(t, srv)
			if mode == "managed" {
				assert.Equal(t, http.StatusServiceUnavailable, code)
				assert.Equal(t, readyReasonBackupUnreadable, reason)
			} else {
				assert.NotEqual(t, readyReasonBackupUnreadable, reason)
			}
		})
	}
}

// Restart with a partially migrated, mixed-format database: v1 (legacy
// key), v2 under two keys and a plaintext (non-infrastructure) secret. The managed ring
// holding every key reads all infrastructure rows unchanged across two
// restarts; the plaintext row is reported, not admitted, and does not gate
// readiness (it is not an infrastructure backup).
func TestRestartMixedFormatDatabase(t *testing.T) {
	st := encStore(t)
	ctx := context.Background()
	legacyKeyring := ciphertest.Cipher(t, ciphertest.Ring{Active: keyring.LegacyID, IDs: []string{keyring.LegacyID},
		WriteFormat: keyring.WriteV1, V1Readers: []string{keyring.LegacyID}})
	writers := map[string]*secret.ValueCipher{
		SecretKeyAgentSigningKey:    legacyKeyring,
		SecretKeyUserSigningKey:     v2Cipher(t, "k1", "k1"),
		SecretKeyDownloadSigningKey: v2Cipher(t, "k2", "k2"),
	}
	want := map[string][]byte{}
	for key, w := range writers {
		encoded, raw := randomB64Key(t)
		v, err := w.Encrypt(encoded)
		require.NoError(t, err)
		seedInfraRow(t, st, key, v, "")
		want[key] = raw
	}
	// A hub-scope (not infrastructure) plaintext row: user-scope rows of
	// users that do not exist are removed by the asynchronous startup
	// sweep, which would race the second restart's audit.
	_, err := st.UpsertSecret(ctx, &store.Secret{ID: "00000000-0000-4000-8000-0000000000aa", Key: "HUB_PLAIN",
		EncryptedValue: "fake-plaintext", Scope: store.ScopeHub, ScopeID: encTestHubID, SecretType: store.SecretTypeEnvironment})
	require.NoError(t, err)

	ring := ciphertest.Cipher(t, ciphertest.Ring{Active: "k2", IDs: []string{keyring.LegacyID, "k1", "k2"},
		WriteFormat: keyring.WriteV2, V1Readers: []string{keyring.LegacyID}})
	var seeded map[string]rowSnap
	for i := range 2 {
		srv := encServer(t, st, ring, false)
		got := signingKeyBytes(t, srv)
		for key, raw := range want {
			assert.True(t, bytes.Equal(raw, got[key]), "restart %d: %s differs", i, key)
		}
		rows := snapRows(t, st, SecretKeyAgentSigningKey, SecretKeyUserSigningKey, SecretKeyDownloadSigningKey)
		if seeded == nil {
			seeded = rows
		}
		assert.Equal(t, seeded, rows, "restart %d rewrote a stored backup", i)
		audit := srv.EncryptionAudit()
		assert.Empty(t, audit.BackupUnreadable)
		require.Len(t, audit.Unreadable, 1)
		assert.Equal(t, "HUB_PLAIN", audit.Unreadable[0].Key)
		assert.Equal(t, secret.FailurePlaintextNotAdmitted, audit.Unreadable[0].Kind)
		assert.Equal(t, 1, audit.ByFormat["v1"])
		assert.Zero(t, audit.ByFormat["plaintext"], "an unreadable payload is not counted by format")
		assert.GreaterOrEqual(t, audit.ByKID["k1"], 1)
		_, reason := readyz(t, srv)
		assert.NotEqual(t, readyReasonBackupUnreadable, reason)
	}
}

// Acceptance: Version, refs and signing identities survive ciphertext
// replacement. Every infrastructure row written under the legacy v1 key is
// re-encrypted to v2 with ReplaceSecretCiphertext; after a restart on the
// new ring every key, Version and ref is unchanged.
func TestCiphertextReplacementKeepsIdentities(t *testing.T) {
	st := encStore(t)
	ctx := context.Background()
	oldRing := ciphertest.Cipher(t, ciphertest.Ring{Active: keyring.LegacyID, IDs: []string{keyring.LegacyID},
		WriteFormat: keyring.WriteV1, V1Readers: []string{keyring.LegacyID}})
	srv1 := encServer(t, st, oldRing, true)
	keysBefore := signingKeyBytes(t, srv1)
	ringBefore, _, err := srv1.conduitGrantKeySet().store.Load(ctx)
	if errors.Is(err, store.ErrNotFound) {
		_, err = srv1.conduitGrantKeySet().signer(ctx)
		require.NoError(t, err)
		ringBefore, _, err = srv1.conduitGrantKeySet().store.Load(ctx)
	}
	require.NoError(t, err)
	// Give one backup a ref, as the GCP backend would.
	ref := "gcpsm:projects/fake/secrets/agent"
	agent, err := st.GetSecret(ctx, SecretKeyAgentSigningKey, store.ScopeHub, encTestHubID)
	require.NoError(t, err)
	applied, err := st.UpdateSecretRefIfMatches(ctx, agent.Key, agent.Scope, agent.ScopeID, store.SecretRefCondition{
		ID: agent.ID, Ref: "", Version: agent.Version, SecretType: agent.SecretType,
	}, ref)
	require.NoError(t, err)
	require.True(t, applied)

	newRing := ciphertest.Cipher(t, ciphertest.Ring{Active: "k2", IDs: []string{keyring.LegacyID, "k2"},
		WriteFormat: keyring.WriteV2, V1Readers: []string{keyring.LegacyID}})
	type ident struct {
		version int
		ref     string
	}
	before := map[string]ident{}
	rewritten := 0
	page, err := st.ScanSecretPayloads(ctx, "", store.MaxSecretPayloadScan)
	require.NoError(t, err)
	for _, p := range page {
		if p.EncryptedValue == "" {
			continue
		}
		require.True(t, strings.HasPrefix(p.EncryptedValue, "enc:v1:"), "%s is not v1 before the rewrap", p.Key)
		plain, err := newRing.Decrypt(p.EncryptedValue)
		require.NoError(t, err)
		repl, err := newRing.Encrypt(plain)
		require.NoError(t, err)
		ok, err := st.ReplaceSecretCiphertext(ctx, p.ID, p.Version, p.EncryptedValue, repl)
		require.NoError(t, err)
		require.True(t, ok)
		before[p.ID] = ident{p.Version, p.SecretRef}
		rewritten++
	}
	require.GreaterOrEqual(t, rewritten, len(encSigningKeys)+1, "the signing backups and the grant ring were rewrapped")
	// ReplaceSecretCiphertext itself preserves Version and refs (§6).
	page, err = st.ScanSecretPayloads(ctx, "", store.MaxSecretPayloadScan)
	require.NoError(t, err)
	for _, p := range page {
		if b, ok := before[p.ID]; ok {
			assert.Equal(t, b.version, p.Version, "%s version changed by the replacement", p.Key)
			assert.Equal(t, b.ref, p.SecretRef, "%s ref changed by the replacement", p.Key)
			assert.True(t, strings.HasPrefix(p.EncryptedValue, "enc:v2:k2:"), "%s is not v2 after the replacement", p.Key)
		}
	}

	srv2 := encServer(t, st, newRing, true)
	keysAfter := signingKeyBytes(t, srv2)
	for k, b := range keysBefore {
		assert.True(t, bytes.Equal(b, keysAfter[k]), "%s changed across rewrap", k)
	}
	ringAfter, _, err := srv2.conduitGrantKeySet().store.Load(ctx)
	require.NoError(t, err)
	assertSameGrantRing(t, ringBefore, ringAfter)
	page, err = st.ScanSecretPayloads(ctx, "", store.MaxSecretPayloadScan)
	require.NoError(t, err)
	for _, p := range page {
		b, ok := before[p.ID]
		if !ok {
			continue
		}
		// The replacement already sealed every backup under the new
		// writer, so the restart's backend path (backupSigningKeyToStore
		// after a backend Get) re-saves nothing: Version, refs and the
		// payload format hold for every row.
		assert.Equal(t, b.version, p.Version, "%s version changed", p.Key)
		assert.Equal(t, b.ref, p.SecretRef, "%s ref changed", p.Key)
		assert.True(t, strings.HasPrefix(p.EncryptedValue, "enc:v2:k2:"), "%s is not v2 after the restart", p.Key)
	}
	assert.Empty(t, srv2.EncryptionAudit().Unreadable)
}

func assertSameGrantRing(t *testing.T, a, b interface{ Validate() error }) {
	t.Helper()
	ja, err := json.Marshal(a)
	require.NoError(t, err)
	jb, err := json.Marshal(b)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(ja, jb), "grant ring keys, activation or retention changed")
}

// Startup refuses an instance the database encryption policy does not
// admit (§6): legacy mode, a stale writer, a missing required reader.
func TestStartupRefusesIncompatiblePolicy(t *testing.T) {
	st := encStore(t)
	ctx := context.Background()
	applied, err := st.UpdateEncryptionPolicy(ctx, 0, store.EncryptionPolicy{
		Generation: 1, MinReaderVersion: store.EncryptionPolicyMinReaderVersion,
		AllowedWriteKIDs: []string{"k2"}, RequiredReadKIDs: []string{"k1", "k2"}, State: store.EncryptionPolicyPrepared,
	})
	require.NoError(t, err)
	require.True(t, applied)

	for name, c := range map[string]*secret.ValueCipher{
		"legacy mode":             secret.NewLegacyValueCipher("FAKE-legacy-secret-A"),
		"disabled mode":           secret.NewLegacyValueCipher(""),
		"stale writer":            v2Cipher(t, "k1", "k1", "k2"),
		"v1 writer":               ciphertest.Cipher(t, ciphertest.Ring{Active: "k2", IDs: []string{"k1", "k2"}, WriteFormat: keyring.WriteV1, V1Readers: []string{"k2"}}),
		"missing required reader": v2Cipher(t, "k2", "k2"),
	} {
		_, err := encServerErr(t, st, c, true)
		assert.ErrorIs(t, err, store.ErrEncryptionPolicyMismatch, name)
		if err != nil {
			for _, leak := range []string{"FAKE-KEY", "FAKE-legacy"} {
				assert.NotContains(t, err.Error(), leak, name)
			}
		}
	}
	srv, err := encServerErr(t, st, v2Cipher(t, "k2", "k1", "k2"), true)
	require.NoError(t, err)
	for _, k := range encSigningKeys {
		r, err := st.GetSecret(ctx, k, store.ScopeHub, encTestHubID)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(r.EncryptedValue, "enc:v2:k2:"), "%s was not written under the allowed writer", k)
	}
	_ = srv
}

// A configured ValueCipher must be the one the local backend holds, and
// must wrap the keyring file's encryption ring.
func TestServerValueCipher_SharedObject(t *testing.T) {
	st := encStore(t)
	c := v2Cipher(t, "k2", "k2")
	cfg := DefaultServerConfig()
	cfg.HubID = encTestHubID
	cfg.ValueCipher = c
	cfg.SecretBackend = secret.NewLocalBackendWithCipher(st, encTestHubID, v2Cipher(t, "k2", "k2"))
	_, err := newTestHubServer(t, cfg, st)
	require.Error(t, err, "a backend with a different cipher object must be refused")

	k := ciphertest.Keyring(t, ciphertest.Ring{Active: keyring.LegacyID, IDs: []string{keyring.LegacyID},
		WriteFormat: keyring.WriteV1, V1Readers: []string{keyring.LegacyID}})
	_, err = serverValueCipher(ServerConfig{Keyring: k, ValueCipher: c})
	require.Error(t, err, "a cipher over another ring must be refused in keyring mode")
	got, err := serverValueCipher(ServerConfig{Keyring: k})
	require.NoError(t, err)
	assert.True(t, got.Managed() && got.UsesRing(k.Encryption()))
	legacy, err := serverValueCipher(ServerConfig{SharedSigningSecret: "FAKE-legacy-secret-A"})
	require.NoError(t, err)
	assert.True(t, legacy.Enabled() && !legacy.Managed())
}

// D1: an unreadable stored keyset is not replaced at startup (it used to
// be saved over after a failed restore).
func TestOIDCRestoreFailureDoesNotSaveKeyset(t *testing.T) {
	st := newOIDCHubTestStore(t)
	ctx := context.Background()
	c := v2Cipher(t, "k2", "k2")
	_, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{Store: st, HubID: encTestHubID,
		IssuerURL: "https://example.com", ValueCipher: c})
	require.NoError(t, err)
	// Replace the keyset with one sealed under a key this ring lacks.
	ks, err := st.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, encTestHubID)
	require.NoError(t, err)
	ks.EncryptedValue = sealForeign(t, "k2", "[]")
	require.NoError(t, st.UpdateSecret(ctx, ks))
	before, err := st.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, encTestHubID)
	require.NoError(t, err)

	_, err = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{Store: st, HubID: encTestHubID,
		IssuerURL: "https://example.com", ValueCipher: c})
	require.NoError(t, err)
	after, err := st.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, encTestHubID)
	require.NoError(t, err)
	assert.Equal(t, before.EncryptedValue, after.EncryptedValue, "the unreadable keyset was overwritten")
	assert.Equal(t, before.Version, after.Version)
}

// Grant ring: v2 roundtrip and CAS through the shared cipher; a node
// without the key cannot read, mint or overwrite the stored ring.
func TestConduitGrantRing_IndependentV2RoundTripAndCAS(t *testing.T) {
	_, st := testServer(t)
	ctx := context.Background()
	clock := &conduitTestClock{now: time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)}
	c := v2Cipher(t, "k2", "k2")
	db, err := newDBConduitGrantKeyStore(st, c)
	require.NoError(t, err)
	k := newConduitGrantKeys(db, clock.Now)
	_, err = k.signer(ctx)
	require.NoError(t, err)

	row, err := st.GetSecret(ctx, conduitGrantKeySecretName, store.ScopeHub, conduitGrantKeyScopeID)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(row.EncryptedValue, "enc:v2:k2:"))

	other, err := newDBConduitGrantKeyStore(st, c)
	require.NoError(t, err)
	ring, rev, err := other.Load(ctx)
	require.NoError(t, err)
	ring2, _, err := db.Load(ctx)
	require.NoError(t, err)
	assertSameGrantRing(t, ring, ring2)

	applied, err := other.CompareAndSwap(ctx, ring, rev)
	require.NoError(t, err)
	assert.True(t, applied)
	applied, err = other.CompareAndSwap(ctx, ring, rev)
	require.NoError(t, err)
	assert.False(t, applied, "a stale revision must not apply")

	before, err := st.GetSecret(ctx, conduitGrantKeySecretName, store.ScopeHub, conduitGrantKeyScopeID)
	require.NoError(t, err)
	wrong, err := newDBConduitGrantKeyStore(st, v2Cipher(t, "k3", "k3"))
	require.NoError(t, err)
	_, _, err = wrong.Load(ctx)
	assert.ErrorIs(t, err, errConduitGrantRingUnreadable)
	assert.ErrorIs(t, err, secret.ErrUnknownKeyID)
	_, err = newConduitGrantKeys(wrong, clock.Now).signer(ctx)
	assert.Error(t, err)
	after, err := st.GetSecret(ctx, conduitGrantKeySecretName, store.ScopeHub, conduitGrantKeyScopeID)
	require.NoError(t, err)
	assert.Equal(t, before.EncryptedValue, after.EncryptedValue, "the unreadable ring was overwritten")
	assert.Equal(t, before.Version, after.Version)
}

// D1, the case only the restore-failure branch protects: the stored keyset
// decrypts with the manager's own cipher (so the overwrite guard's decrypt
// check passes) but does not parse. The failed restore must leave it in
// place instead of saving the in-memory keyset over it.
func TestOIDCRestoreFailureDoesNotSaveUnparseableKeyset(t *testing.T) {
	st := newOIDCHubTestStore(t)
	ctx := context.Background()
	c := v2Cipher(t, "k2", "k2")
	_, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{Store: st, HubID: encTestHubID,
		IssuerURL: "https://example.com", ValueCipher: c})
	require.NoError(t, err)
	notJSON, err := c.Encrypt("not-json")
	require.NoError(t, err)
	ks, err := st.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, encTestHubID)
	require.NoError(t, err)
	ks.EncryptedValue = notJSON
	require.NoError(t, st.UpdateSecret(ctx, ks))
	before, err := st.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, encTestHubID)
	require.NoError(t, err)

	_, err = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{Store: st, HubID: encTestHubID,
		IssuerURL: "https://example.com", ValueCipher: c})
	require.NoError(t, err)
	after, err := st.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, encTestHubID)
	require.NoError(t, err)
	assert.Equal(t, before.EncryptedValue, after.EncryptedValue, "the unparseable keyset was saved over")
	assert.Equal(t, before.Version, after.Version)
}

// The audit log lists record IDs and classifications only, capped.
func TestAuditRecordIDs_Capped(t *testing.T) {
	var recs []AuditRecord
	for i := 0; i < 23; i++ {
		recs = append(recs, AuditRecord{ID: fmt.Sprintf("id-%02d", i), Key: "SECRET_KEY_NAME", Scope: "user", ScopeID: "u", Kind: secret.FailureDecrypt})
	}
	got := auditRecordIDs(recs, 20)
	assert.True(t, strings.HasPrefix(got, "id-00 (decrypt_failed), id-01 (decrypt_failed)"))
	assert.True(t, strings.HasSuffix(got, "id-19 (decrypt_failed), and 3 more"))
	assert.NotContains(t, got, "SECRET_KEY_NAME")
	assert.Equal(t, "id-00 (decrypt_failed)", auditRecordIDs(recs[:1], 20))
}

// TestEncryptionAudit_CoversEveryEnsureSigningKeyBackup: every signing key
// that production code in this package resolves through ensureSigningKey (or
// directly through ensureSigningKeyWithSource / ensureSigningKeyWith*) is a
// backup New creates, so it must be classed and validated by the startup
// encryption audit (infraPayloadValidators) and listed in encSigningKeys,
// which the backup round-trip and no-overwrite tests iterate. A new
// ensureSigningKey or ensureSigningKeyWithSource call site that is missing
// from either fails here.
func TestEncryptionAudit_CoversEveryEnsureSigningKeyBackup(t *testing.T) {
	fset := token.NewFileSet()
	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs: pkg/hub and every area moved out of it.
	files, err := globGuardScanDirs(".", "*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	used := map[string]string{} // key constant -> first call site
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		require.NoError(t, err, f)
		for _, msg := range collectEnsureSigningKeyUses(fset, af, used) {
			t.Error(msg)
		}
	}
	require.GreaterOrEqual(t, len(used), 7, "input assertion: the ensureSigningKey call sites were found")

	// compositeKeys returns the identifier keys (map literal) or elements
	// (slice literal) of the package-level var name declared in file.
	compositeKeys := func(file, name string) map[string]bool {
		af, err := parser.ParseFile(fset, file, nil, 0)
		require.NoError(t, err, file)
		out := map[string]bool{}
		for _, d := range af.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if n.Name != name || i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.CompositeLit)
					require.True(t, ok, "%s: %s is not a composite literal", file, name)
					for _, e := range lit.Elts {
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							e = kv.Key
						}
						if id, ok := e.(*ast.Ident); ok {
							out[id.Name] = true
						}
					}
				}
			}
		}
		require.NotEmpty(t, out, "input assertion: %s found in %s", name, file)
		return out
	}
	audited := compositeKeys("encryption_audit.go", "infraPayloadValidators")
	listed := compositeKeys("encryption_ring_test.go", "encSigningKeys")
	for key, site := range used {
		assert.True(t, audited[key], "%s (%s) is an ensureSigningKey backup missing from infraPayloadValidators", key, site)
		assert.True(t, listed[key], "%s (%s) is an ensureSigningKey backup missing from encSigningKeys", key, site)
	}
	for key := range listed {
		_, ok := used[key]
		assert.True(t, ok, "encSigningKeys lists %s, which no ensureSigningKey call site uses", key)
	}
}

// isEnsureSigningKeyCall reports whether name is ensureSigningKey or an
// ensureSigningKeyWith* variant (such as ensureSigningKeyWithSource).
func isEnsureSigningKeyCall(name string) bool {
	return name == "ensureSigningKey" || strings.HasPrefix(name, "ensureSigningKeyWith")
}

// isEnsureSigningKeyWrapper reports whether fn is hub's (*Server).ensureSigningKey,
// which forwards its keyName parameter to ensureSigningKeyWithSource.
func isEnsureSigningKeyWrapper(af *ast.File, fn *ast.FuncDecl) bool {
	if af.Name.Name != "hub" || fn == nil || fn.Name.Name != "ensureSigningKey" || fn.Recv == nil || len(fn.Recv.List) != 1 {
		return false
	}
	star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	recv, ok := star.X.(*ast.Ident)
	return ok && recv.Name == "Server"
}

// collectEnsureSigningKeyUses scans af for calls to ensureSigningKey and
// ensureSigningKeyWith* (skipping only (*Server).ensureSigningKey's own
// keyName forwarding call to ensureSigningKeyWithSource), recording each key
// identifier's first call site in used and returning errors for non-identifier
// keyName arguments.
func collectEnsureSigningKeyUses(fset *token.FileSet, af *ast.File, used map[string]string) []string {
	var errs []string
	for _, decl := range af.Decls {
		fn, _ := decl.(*ast.FuncDecl)
		inWrapper := isEnsureSigningKeyWrapper(af, fn)
		ast.Inspect(decl, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !isEnsureSigningKeyCall(sel.Sel.Name) || len(call.Args) < 2 {
				return true
			}
			arg, ok := call.Args[1].(*ast.Ident)
			if inWrapper && sel.Sel.Name == "ensureSigningKeyWithSource" && ok && arg.Name == "keyName" {
				return true
			}
			if !ok {
				errs = append(errs, fmt.Sprintf("%s: %s key name must be a constant", fset.Position(call.Pos()), sel.Sel.Name))
				return true
			}
			if _, seen := used[arg.Name]; !seen {
				used[arg.Name] = fset.Position(call.Pos()).String()
			}
			return true
		})
	}
	return errs
}

func TestCollectEnsureSigningKeyUses_MatchesDirectWithSource(t *testing.T) {
	const src = `package hub

func (s *Server) ensureSigningKey(ctx context.Context, keyName string, existingKey []byte) ([]byte, error) {
	key, source, err := s.ensureSigningKeyWithSource(ctx, keyName, existingKey)
	return key, err
}

func (s *Server) callerViaWrapper(ctx context.Context) {
	_, _ = s.ensureSigningKey(ctx, SecretKeyViaWrapper, nil)
}

func (s *Server) callerDirectWithSource(ctx context.Context) {
	_, _, _ = s.ensureSigningKeyWithSource(ctx, SecretKeyDirectWithSource, nil)
}

func (s *Server) callerDirectWithVariant(ctx context.Context) {
	_, _ = s.ensureSigningKeyWithCustom(ctx, SecretKeyDirectWithVariant, nil)
}

func (s *Server) otherHelperForwardingParam(ctx context.Context, keyName string) {
	_, _, _ = s.ensureSigningKeyWithSource(ctx, keyName, nil)
}
`
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "planted.go", src, 0)
	require.NoError(t, err)

	used := map[string]string{}
	errs := collectEnsureSigningKeyUses(fset, af, used)
	assert.Empty(t, errs)
	assert.Equal(t, map[string]string{
		"SecretKeyViaWrapper":        "planted.go:9:9",
		"SecretKeyDirectWithSource":  "planted.go:13:12",
		"SecretKeyDirectWithVariant": "planted.go:17:9",
		"keyName":                    "planted.go:21:12",
	}, used)

	const badSrc = `package hub

func (s *Server) badDirectWithSource(ctx context.Context) {
	_, _, _ = s.ensureSigningKeyWithSource(ctx, "literal_key", nil)
}
`
	fsetBad := token.NewFileSet()
	afBad, err := parser.ParseFile(fsetBad, "bad.go", badSrc, 0)
	require.NoError(t, err)
	badUsed := map[string]string{}
	badErrs := collectEnsureSigningKeyUses(fsetBad, afBad, badUsed)
	require.Len(t, badErrs, 1)
	assert.Contains(t, badErrs[0], "bad.go:4:12: ensureSigningKeyWithSource key name must be a constant")
	assert.Empty(t, badUsed)
}

// versions returns each backup row's Version.
func versions(t *testing.T, st store.Store, keys ...string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for k, r := range snapRows(t, st, keys...) {
		out[k] = r.version
	}
	return out
}

// bumped returns versions with every entry increased by one.
func bumped(v map[string]int) map[string]int {
	out := map[string]int{}
	for k, n := range v {
		out[k] = n + 1
	}
	return out
}

// Acceptance: a restart with an unchanged ring re-saves no signing-key
// backup: no Version bump and the stored ciphertext is unchanged.
func TestBackupResave_UnchangedRingNoVersionBump(t *testing.T) {
	for name, c := range map[string]*secret.ValueCipher{
		"managed v2": v2Cipher(t, "k2", "k2"),
		"legacy v1":  secret.NewLegacyValueCipher("FAKE-legacy-secret-A"),
	} {
		t.Run(name, func(t *testing.T) {
			st := encStore(t)
			srv1 := encServer(t, st, c, true)
			keys := signingKeyBytes(t, srv1)
			first := snapRows(t, st, encSigningKeys...)
			for i := range 3 {
				srv := encServer(t, st, c, true)
				assert.Equal(t, first, snapRows(t, st, encSigningKeys...), "restart %d re-saved a backup", i)
				got := signingKeyBytes(t, srv)
				for k, b := range keys {
					assert.True(t, bytes.Equal(b, got[k]), "restart %d: %s changed", i, k)
				}
			}
		})
	}
}

// Acceptance: after a rewrap of the ring to a new writer, the first
// restart re-saves each backup once under the new writer; later restarts
// write nothing.
func TestBackupResave_NewWriterResavesOnce(t *testing.T) {
	st := encStore(t)
	srv1 := encServer(t, st, v2Cipher(t, "k1", "k1"), true)
	keys := signingKeyBytes(t, srv1)
	before := versions(t, st, encSigningKeys...)

	next := v2Cipher(t, "k2", "k1", "k2")
	encServer(t, st, next, true)
	assert.Equal(t, bumped(before), versions(t, st, encSigningKeys...), "the first restart on the new writer re-saves each backup once")
	resaved := snapRows(t, st, encSigningKeys...)
	for k, r := range resaved {
		assert.True(t, strings.HasPrefix(r.value, "enc:v2:k2:"), "%s was not re-saved under the new writer", k)
	}
	for i := range 2 {
		srv := encServer(t, st, next, true)
		assert.Equal(t, resaved, snapRows(t, st, encSigningKeys...), "restart %d after the re-save wrote a backup", i)
		got := signingKeyBytes(t, srv)
		for k, b := range keys {
			assert.True(t, bytes.Equal(b, got[k]), "restart %d: %s changed", i, k)
		}
	}
}

// The skip needs the same key bytes: a writer-sealed backup holding
// another key than the one the backend resolves is still overwritten,
// and one holding the same key is left alone.
func TestBackupResave_ComparesKeyBytes(t *testing.T) {
	for name, tc := range map[string]struct {
		sameKey bool
	}{"same key": {true}, "different key": {false}} {
		t.Run(name, func(t *testing.T) {
			st := encStore(t)
			c := v2Cipher(t, "k2", "k2")
			resolved, raw := randomB64Key(t)
			stored := resolved
			if !tc.sameKey {
				stored, _ = randomB64Key(t)
			}
			sealed, err := c.Encrypt(stored)
			require.NoError(t, err)
			seedInfraRow(t, st, SecretKeyAgentSigningKey, sealed, "")
			before := snapRows(t, st, SecretKeyAgentSigningKey)[SecretKeyAgentSigningKey]

			cfg := DefaultServerConfig()
			cfg.HubID = encTestHubID
			cfg.ValueCipher = c
			cfg.SecretBackend = &externalBackend{values: map[string]string{SecretKeyAgentSigningKey: resolved}}
			srv, err := newTestHubServer(t, cfg, st)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(raw, srv.agentTokenService.config.SigningKey))

			after := snapRows(t, st, SecretKeyAgentSigningKey)[SecretKeyAgentSigningKey]
			if tc.sameKey {
				assert.Equal(t, before, after, "a current backup of the same key was re-saved")
				return
			}
			assert.Equal(t, before.version+1, after.version, "a backup of another key must be overwritten")
			pt, ok := c.DecryptWriter(after.value)
			require.True(t, ok)
			assert.Equal(t, resolved, pt)
		})
	}
}

// The skip needs the active writer key: a v1 backup sealed under another
// legacy v1 reader (which Decrypt opens) is re-saved under the writer.
func TestBackupResave_V1NonWriterResaves(t *testing.T) {
	st := encStore(t)
	encoded, _ := randomB64Key(t)
	legacy := ciphertest.Cipher(t, ciphertest.Ring{Active: keyring.LegacyID, IDs: []string{keyring.LegacyID},
		WriteFormat: keyring.WriteV1, V1Readers: []string{keyring.LegacyID}})
	sealed, err := legacy.Encrypt(encoded)
	require.NoError(t, err)
	seedInfraRow(t, st, SecretKeyAgentSigningKey, sealed, "")
	before := snapRows(t, st, SecretKeyAgentSigningKey)[SecretKeyAgentSigningKey]

	ring := ciphertest.Cipher(t, ciphertest.Ring{Active: "n1", IDs: []string{"n1", keyring.LegacyID},
		WriteFormat: keyring.WriteV1, V1Readers: []string{"n1", keyring.LegacyID}})
	// The control: the ring reads the old value, so only the writer check
	// can tell it apart.
	pt, err := ring.Decrypt(sealed)
	require.NoError(t, err)
	require.Equal(t, encoded, pt)
	_, ok := ring.DecryptWriter(sealed)
	require.False(t, ok)

	cfg := DefaultServerConfig()
	cfg.HubID = encTestHubID
	cfg.ValueCipher = ring
	cfg.SecretBackend = &externalBackend{values: map[string]string{SecretKeyAgentSigningKey: encoded}}
	_, err = newTestHubServer(t, cfg, st)
	require.NoError(t, err)
	after := snapRows(t, st, SecretKeyAgentSigningKey)[SecretKeyAgentSigningKey]
	assert.Equal(t, before.version+1, after.version, "a backup under a non-writer v1 reader must be re-saved")
	pt, ok = ring.DecryptWriter(after.value)
	require.True(t, ok, "the re-saved backup is under the writer")
	assert.Equal(t, encoded, pt)

	// It is now current: the next restart leaves it alone.
	_, err = newTestHubServer(t, cfg, st)
	require.NoError(t, err)
	assert.Equal(t, after, snapRows(t, st, SecretKeyAgentSigningKey)[SecretKeyAgentSigningKey])
}

// Without a configured ValueCipher, the server takes the local secret
// backend's cipher (never a second one) and refuses one that does not
// match the configured keyring.
func TestServerValueCipher_NilValueCipherUsesBackendCipher(t *testing.T) {
	st := encStore(t)
	k := ciphertest.Keyring(t, ciphertest.Ring{Active: "k2", IDs: []string{"k2"}})
	onRing, err := secret.NewValueCipher(k)
	require.NoError(t, err)

	got, err := serverValueCipher(ServerConfig{Keyring: k, SecretBackend: secret.NewLocalBackendWithCipher(st, encTestHubID, onRing)})
	require.NoError(t, err)
	assert.Same(t, onRing, got, "keyring mode: the backend's cipher is the shared one")

	// Same keys, another ring object: refused.
	mismatched := v2Cipher(t, "k2", "k2")
	_, err = serverValueCipher(ServerConfig{Keyring: k, SecretBackend: secret.NewLocalBackendWithCipher(st, encTestHubID, mismatched)})
	require.Error(t, err, "keyring mode: a backend cipher over another ring must be refused")
	_, err = serverValueCipher(ServerConfig{Keyring: k, SecretBackend: secret.NewLocalBackend(st, encTestHubID, "FAKE-legacy-secret-A")})
	require.Error(t, err, "keyring mode: a legacy backend cipher must be refused")
	_, err = serverValueCipher(ServerConfig{Keyring: k, SecretBackend: secret.NewLocalBackendWithCipher(st, encTestHubID, nil)})
	require.Error(t, err, "a backend without a cipher must be refused")

	// Legacy mode: the backend's cipher, by identity; a managed one is refused.
	lb := secret.NewLocalBackend(st, encTestHubID, "FAKE-legacy-secret-A")
	got, err = serverValueCipher(ServerConfig{SharedSigningSecret: "FAKE-legacy-secret-A", SecretBackend: lb})
	require.NoError(t, err)
	assert.Same(t, lb.Cipher(), got, "legacy mode: no second cipher is built")
	_, err = serverValueCipher(ServerConfig{SecretBackend: secret.NewLocalBackendWithCipher(st, encTestHubID, mismatched)})
	require.Error(t, err, "a managed backend cipher needs its keyring file")
	_, err = serverValueCipher(ServerConfig{SecretBackend: secret.NewLocalBackendWithCipher(st, encTestHubID, nil)})
	require.Error(t, err, "a backend without a cipher must be refused")

	// Through New: the server holds the backend's object.
	srv := legacyServer(t, st, "FAKE-legacy-secret-A")
	lbSrv, ok := srv.config.SecretBackend.(*secret.LocalBackend)
	require.True(t, ok)
	assert.Same(t, lbSrv.Cipher(), srv.cipher)
}
