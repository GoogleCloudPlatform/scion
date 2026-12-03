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

package oidckeys

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/keymaterial"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/ciphertest"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// The key manager's tests under the shared value cipher: the CAS create and
// the restart round-trip (moved from encryption_ring_test.go with copies of
// their helpers, since they read the manager's unexported state).

// oidcCASTestHubID is the hub ID of these tests (encTestHubID's value).
const oidcCASTestHubID = "enc-test-hub"

// oidcCASV2Cipher is a managed cipher writing enc:v2: under active, holding
// ids (a copy of v2Cipher, kept with the OIDC key manager's tests).
func oidcCASV2Cipher(t *testing.T, active string, ids ...string) *secret.ValueCipher {
	t.Helper()
	return ciphertest.Cipher(t, ciphertest.Ring{Active: active, IDs: ids, WriteFormat: keyring.WriteV2,
		V1Readers: oidcCASKeepIf(ids, keyring.LegacyID)})
}

func oidcCASKeepIf(ids []string, want string) []string {
	out := []string{}
	for _, id := range ids {
		if id == want {
			out = append(out, id)
		}
	}
	return out
}

// oidcCASSealForeign seals plaintext with a cipher whose key the code under
// test does not hold (same key ID, different bytes); a copy of sealForeign.
func oidcCASSealForeign(t *testing.T, kid, plaintext string) string {
	t.Helper()
	foreign := ciphertest.Cipher(t, ciphertest.Ring{Active: kid, IDs: []string{kid},
		Keys: map[string][]byte{kid: []byte("FAKE-FOREIGN-KEY-0000000000000000")[:32]}})
	v, err := foreign.Encrypt(plaintext)
	require.NoError(t, err)
	return v
}

// D2: a CAS loser that cannot decrypt the winner's key fails instead of
// continuing with (and later persisting) its own key.
func TestOIDCCASLoserUndecryptableFails(t *testing.T) {
	st := createOIDCTestStore(t)
	ctx := context.Background()
	winner, err := GenerateRSAKeyPair()
	require.NoError(t, err)
	winnerPEM, err := EncodePEMPrivateKey(winner)
	require.NoError(t, err)
	require.NoError(t, st.CreateSecret(ctx, &store.Secret{ID: oidcSigningKeySecretID(oidcCASTestHubID), Key: SecretKeyOIDCSigningKey,
		EncryptedValue: oidcCASSealForeign(t, "k2", string(winnerPEM)), Scope: store.ScopeHub, ScopeID: oidcCASTestHubID,
		SecretType: store.SecretTypeInternal}))
	before, err := st.GetSecret(ctx, SecretKeyOIDCSigningKey, store.ScopeHub, oidcCASTestHubID)
	require.NoError(t, err)

	mine, err := GenerateRSAKeyPair()
	require.NoError(t, err)
	minePEM, err := EncodePEMPrivateKey(mine)
	require.NoError(t, err)
	m := &OIDCKeyManager{store: st, hubID: oidcCASTestHubID, log: slog.Default(), cipher: oidcCASV2Cipher(t, "k2", "k2")}
	key, err := m.casCreateKeyInStore(ctx, SecretKeyOIDCSigningKey, string(minePEM), oidcCASTestHubID)
	require.Error(t, err)
	assert.Nil(t, key)
	assert.ErrorIs(t, err, secret.ErrDecrypt)
	assert.NotContains(t, err.Error(), "PRIVATE KEY")
	after, err := st.GetSecret(ctx, SecretKeyOIDCSigningKey, store.ScopeHub, oidcCASTestHubID)
	require.NoError(t, err)
	assert.Equal(t, before.EncryptedValue, after.EncryptedValue)
}

// OIDC acceptance: the RSA key and the keyset round-trip under an
// independent v2 key across a restart, with identical KIDs and JWKS.
func TestOIDCKeyManager_IndependentV2RestartKeepsKIDAndJWKS(t *testing.T) {
	st := createOIDCTestStore(t)
	ctx := context.Background()
	c := oidcCASV2Cipher(t, "k2", "k2")
	newMgr := func() *OIDCKeyManager {
		m, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{Store: st, HubID: oidcCASTestHubID,
			IssuerURL: "https://example.com", ValueCipher: c})
		require.NoError(t, err)
		return m
	}
	m1 := newMgr()
	require.NoError(t, m1.RotateKey(ctx))
	kids := func(m *OIDCKeyManager) []string {
		var out []string
		for _, k := range m.JWKS().Keys {
			out = append(out, k.KeyID)
		}
		sort.Strings(out)
		return out
	}
	wantKIDs, wantActive := kids(m1), m1.activeKey.KeyID
	require.Len(t, wantKIDs, 2)
	for _, key := range []string{SecretKeyOIDCSigningKey, SecretKeyOIDCKeyset} {
		v, err := st.GetSecretValue(ctx, key, store.ScopeHub, oidcCASTestHubID)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(v, "enc:v2:k2:"), "%s is not enc:v2:k2", key)
	}
	m2 := newMgr()
	assert.Equal(t, wantKIDs, kids(m2))
	assert.Equal(t, wantActive, m2.activeKey.KeyID)
}

// casBarrierState coordinates N concurrent NewOIDCKeyManager cold-start calls
// so every goroutine misses the initial GetSecretValue lookup and enters
// casCreateKeyInStore simultaneously, while recording CreateSecret outcomes.
type casBarrierState struct {
	n               int64
	readsSeen       atomic.Int64
	readsDoneOnce   sync.Once
	readsDone       chan struct{}
	createsReady    atomic.Int64
	createsGoOnce   sync.Once
	createsGo       chan struct{}
	createAttempts  atomic.Int64
	createWins      atomic.Int64
	createConflicts atomic.Int64
	createOtherErrs atomic.Int64
}

func newCASBarrierState(n int) *casBarrierState {
	return &casBarrierState{
		n:         int64(n),
		readsDone: make(chan struct{}),
		createsGo: make(chan struct{}),
	}
}

type casBarrierStore struct {
	store.Store
	state *casBarrierState
}

func (s *casBarrierStore) GetSecretValue(ctx context.Context, key, scope, scopeID string) (string, error) {
	val, err := s.Store.GetSecretValue(ctx, key, scope, scopeID)
	if key == SecretKeyOIDCSigningKey && errors.Is(err, store.ErrNotFound) {
		if s.state.readsSeen.Add(1) >= s.state.n {
			s.state.readsDoneOnce.Do(func() { close(s.state.readsDone) })
		}
		select {
		case <-s.state.readsDone:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return val, err
}

func (s *casBarrierStore) CreateSecret(ctx context.Context, sec *store.Secret) error {
	if sec != nil && sec.Key == SecretKeyOIDCSigningKey {
		s.state.createAttempts.Add(1)
		if s.state.createsReady.Add(1) >= s.state.n {
			s.state.createsGoOnce.Do(func() { close(s.state.createsGo) })
		}
		select {
		case <-s.state.createsGo:
		case <-ctx.Done():
			return ctx.Err()
		}
		err := s.Store.CreateSecret(ctx, sec)
		switch {
		case err == nil:
			s.state.createWins.Add(1)
		case errors.Is(err, store.ErrAlreadyExists):
			s.state.createConflicts.Add(1)
		default:
			s.state.createOtherErrs.Add(1)
		}
		return err
	}
	return s.Store.CreateSecret(ctx, sec)
}

func runConcurrentOIDCCASConvergence(t *testing.T, stores []store.Store, hubID string, cipher *secret.ValueCipher) {
	t.Helper()
	n := len(stores)
	require.GreaterOrEqual(t, n, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	state := newCASBarrierState(n)
	mgrs := make([]*OIDCKeyManager, n)
	errs := make([]error, n)

	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(idx int) {
			defer wg.Done()
			wrapped := &casBarrierStore{Store: stores[idx], state: state}
			mgrs[idx], errs[idx] = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
				Store:       wrapped,
				HubID:       hubID,
				IssuerURL:   "https://hub.example.com",
				ValueCipher: cipher,
			})
		}(i)
	}
	wg.Wait()

	for i := range n {
		require.NoError(t, errs[i], "manager %d failed to initialize", i)
		require.NotNil(t, mgrs[i], "manager %d is nil", i)
	}

	assert.Equal(t, int64(n), state.createAttempts.Load(), "every manager should attempt CAS create")
	assert.Equal(t, int64(1), state.createWins.Load(), "exactly one CAS create should win")
	assert.Equal(t, int64(n-1), state.createConflicts.Load(), "all other CAS creates should hit ErrAlreadyExists")
	assert.Equal(t, int64(0), state.createOtherErrs.Load(), "no unexpected CreateSecret errors")

	var generatedCount, storeCount int
	wantKID := mgrs[0].JWKS().Keys[0].KeyID
	require.NotEmpty(t, wantKID)
	for i, mgr := range mgrs {
		jwks := mgr.JWKS()
		require.Len(t, jwks.Keys, 1, "manager %d should expose exactly one active key", i)
		assert.Equal(t, wantKID, jwks.Keys[0].KeyID, "manager %d converged on a different key", i)
		switch mgr.Source() {
		case keymaterial.SourceGenerated:
			generatedCount++
		case keymaterial.SourceStore:
			storeCount++
		default:
			t.Errorf("manager %d unexpected source %q", i, mgr.Source())
		}
	}
	assert.Equal(t, 1, generatedCount, "exactly one manager should report SourceGenerated")
	assert.Equal(t, n-1, storeCount, "all losers should reload the winner key and report SourceStore")

	// Verify the persisted signing key matches the converged KID.
	storedVal, err := stores[0].GetSecretValue(ctx, SecretKeyOIDCSigningKey, store.ScopeHub, hubID)
	require.NoError(t, err)
	plaintext, err := cipher.Decrypt(storedVal)
	require.NoError(t, err)
	storedKey, err := DecodePEMPrivateKey([]byte(plaintext))
	require.NoError(t, err)
	assert.Equal(t, wantKID, computeKeyID(&storedKey.PublicKey))

	// Verify every manager signs tokens verifiable by every other manager's JWKS.
	pub0 := mgrs[0].JWKS().Keys[0].Key
	for i, mgr := range mgrs {
		tok, signErr := jwt.Signed(mgr.Signer()).Claims(map[string]any{"sub": "agent-cas-concurrent", "idx": i}).Serialize()
		require.NoError(t, signErr)
		parsed, parseErr := jwt.ParseSigned(tok, []jose.SignatureAlgorithm{jose.RS256})
		require.NoError(t, parseErr)
		var out map[string]any
		require.NoError(t, parsed.Claims(pub0, &out), "token signed by manager %d should verify with manager 0 JWKS", i)
		assert.Equal(t, "agent-cas-concurrent", out["sub"])
	}
}

// TestOIDCKeyManager_ConcurrentCASCreation verifies that multiple key managers
// cold-starting concurrently against a shared store (RequireStableSigningKey
// false) race through casCreateKeyInStore and converge on a single key.
func TestOIDCKeyManager_ConcurrentCASCreation(t *testing.T) {
	st := createOIDCTestStore(t)
	const workers = 6
	stores := make([]store.Store, workers)
	for i := range stores {
		stores[i] = st
	}
	runConcurrentOIDCCASConvergence(t, stores, "concurrent-cas-sqlite-hub", oidcCASV2Cipher(t, "k2", "k2"))
}

// TestOIDCKeyManager_ConcurrentCASCreation_Postgres verifies concurrent OIDC
// signing-key creation across independent Postgres client pools sharing one
// schema. Skips cleanly when Postgres is unavailable (requires -tags integration
// and SCION_TEST_POSTGRES_URL).
func TestOIDCKeyManager_ConcurrentCASCreation_Postgres(t *testing.T) {
	dsn := enttest.NewSchemaURL(t)
	const workers = 6
	stores := make([]store.Store, workers)
	for i := range workers {
		client, err := entc.OpenPostgres(dsn, entc.PoolConfig{MaxOpenConns: 2, MaxIdleConns: 1})
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		stores[i] = entadapter.NewCompositeStore(client)
	}
	runConcurrentOIDCCASConvergence(t, stores, "concurrent-cas-pg-hub", oidcCASV2Cipher(t, "k2", "k2"))
}
