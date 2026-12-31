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
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Mock secret backend for OIDC tests ---

// oidcMockSecretBackend implements secret.SecretBackend for tests.
// It stores secrets in-memory and allows controlling Get/Set behavior.
type oidcMockSecretBackend struct {
	secrets map[string]*secret.SecretWithValue // keyed by "name/scope/scopeID"
	setErr  error                              // if set, Set() returns this error
	getErr  error                              // if set, Get() returns this error
}

func newOIDCMockSecretBackend() *oidcMockSecretBackend {
	return &oidcMockSecretBackend{
		secrets: make(map[string]*secret.SecretWithValue),
	}
}

func (m *oidcMockSecretBackend) secretKey(name, scope, scopeID string) string {
	return name + "/" + scope + "/" + scopeID
}

func (m *oidcMockSecretBackend) Get(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	sv, ok := m.secrets[m.secretKey(name, scope, scopeID)]
	if !ok {
		return nil, store.ErrNotFound
	}
	return sv, nil
}

func (m *oidcMockSecretBackend) Set(_ context.Context, input *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	if m.setErr != nil {
		return false, nil, m.setErr
	}
	key := m.secretKey(input.Name, input.Scope, input.ScopeID)
	_, existed := m.secrets[key]
	m.secrets[key] = &secret.SecretWithValue{
		Value: input.Value,
	}
	return !existed, &secret.SecretMeta{}, nil
}

func (m *oidcMockSecretBackend) SetIfNotExists(ctx context.Context, input *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	if m.setErr != nil {
		return false, nil, m.setErr
	}
	key := m.secretKey(input.Name, input.Scope, input.ScopeID)
	if _, existed := m.secrets[key]; existed {
		return false, &secret.SecretMeta{}, nil
	}
	return m.Set(ctx, input)
}

func (m *oidcMockSecretBackend) SetIfVersion(_ context.Context, _ *secret.SetSecretInput, _ int) (*secret.SecretMeta, error) {
	return nil, store.ErrNotFound
}

func (m *oidcMockSecretBackend) Delete(_ context.Context, name, scope, scopeID string) error {
	delete(m.secrets, m.secretKey(name, scope, scopeID))
	return nil
}

func (m *oidcMockSecretBackend) List(_ context.Context, _ secret.Filter) ([]secret.SecretMeta, error) {
	return nil, nil
}

func (m *oidcMockSecretBackend) GetMeta(_ context.Context, _, _, _ string) (*secret.SecretMeta, error) {
	return nil, nil
}

func (m *oidcMockSecretBackend) UpdateMeta(_ context.Context, _ *secret.UpdateMetaInput) (*secret.SecretMeta, error) {
	return nil, nil
}

func (m *oidcMockSecretBackend) Resolve(_ context.Context, _, _, _ string, _ *secret.ResolveOpts) ([]secret.SecretWithValue, error) {
	return nil, nil
}

func (m *oidcMockSecretBackend) HubID() string { return "test-hub" }

// HoldPending, ReadPending and DropPending satisfy secret.PendingHolder; the
// fake holds no pending values.
func (m *oidcMockSecretBackend) HoldPending(context.Context, string, []byte) (string, error) {
	return "", errors.New("pending secrets are not supported by this test backend")
}

func (m *oidcMockSecretBackend) ReadPending(context.Context, string) ([]byte, error) {
	return nil, errors.New("pending secrets are not supported by this test backend")
}

func (m *oidcMockSecretBackend) DropPending(context.Context, string) error { return nil }
func (m *oidcMockSecretBackend) ListHeldPending(context.Context) ([]secret.HeldPendingValue, error) {
	return nil, nil
}

// FetchValues is not exercised by the OIDC key tests in this file; this stub
// only satisfies secret.SecretBackend and reports every item not found, the
// same as the other minimal fakes in this codebase.
func (m *oidcMockSecretBackend) FetchValues(_ context.Context, metas []secret.SecretMeta) (map[string]secret.FetchResult, error) {
	results := make(map[string]secret.FetchResult, len(metas))
	for _, meta := range metas {
		results[meta.ID] = secret.FetchResult{Err: store.ErrNotFound}
	}
	return results, nil
}

// --- Tests ---

func TestGenerateRSAKeyPair(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "generates valid RSA-2048 key"},
		{name: "generates different key each call"},
	}

	var firstKey *rsa.PrivateKey
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			key, err := GenerateRSAKeyPair()
			require.NoError(t, err)
			require.NotNil(t, key)

			// Verify key size is 2048 bits
			assert.Equal(t, 2048, key.N.BitLen(), "RSA key should be 2048 bits")

			// Verify public key is extractable
			assert.NotNil(t, key.N)
			assert.NotNil(t, key.E)

			// Verify the key validates
			err = key.Validate()
			assert.NoError(t, err, "Generated RSA key should be valid")

			if i == 0 {
				firstKey = key
			} else {
				// Keys should be unique
				assert.NotEqual(t, firstKey.D.Bytes(), key.D.Bytes(),
					"Each call should generate a unique key")
			}
		})
	}
}

func TestPEMEncodingRoundTrip(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "round-trip preserves private key"},
		{name: "round-trip preserves public key"},
	}

	key, err := GenerateRSAKeyPair()
	require.NoError(t, err)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Encode to PEM
			pemData, err := EncodePEMPrivateKey(key)
			require.NoError(t, err)
			require.NotEmpty(t, pemData)

			// Verify PEM block type
			block, _ := pem.Decode(pemData)
			require.NotNil(t, block, "PEM decode should produce a block")
			assert.Equal(t, "PRIVATE KEY", block.Type, "PEM block type should be PRIVATE KEY")

			// Decode from PEM
			decoded, err := DecodePEMPrivateKey(pemData)
			require.NoError(t, err)
			require.NotNil(t, decoded)

			if tc.name == "round-trip preserves private key" {
				// Private key should match
				assert.Equal(t, key.D.Bytes(), decoded.D.Bytes(),
					"Private key exponent should be preserved")
				assert.Equal(t, key.N.Bytes(), decoded.N.Bytes(),
					"Modulus should be preserved")
			} else {
				// Public key should match
				assert.Equal(t, key.N.Bytes(), decoded.N.Bytes(),
					"Public key modulus should be preserved")
				assert.Equal(t, key.E, decoded.E,
					"Public key exponent should be preserved")
			}
		})
	}
}

func TestDecodePEMPrivateKey_Errors(t *testing.T) {
	tests := []struct {
		name    string
		input   []byte
		wantErr string
	}{
		{
			name:    "no PEM block",
			input:   []byte("not a PEM block"),
			wantErr: "no PEM block found",
		},
		{
			name: "wrong PEM block type",
			input: pem.EncodeToMemory(&pem.Block{
				Type:  "RSA PRIVATE KEY",
				Bytes: []byte("dummy"),
			}),
			wantErr: "unexpected PEM block type",
		},
		{
			name: "invalid DER data",
			input: pem.EncodeToMemory(&pem.Block{
				Type:  "PRIVATE KEY",
				Bytes: []byte("invalid-der"),
			}),
			wantErr: "failed to parse PKCS#8 private key",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodePEMPrivateKey(tc.input)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestComputeKeyID(t *testing.T) {
	key1, err := GenerateRSAKeyPair()
	require.NoError(t, err)
	key2, err := GenerateRSAKeyPair()
	require.NoError(t, err)

	tests := []struct {
		name       string
		pub        *rsa.PublicKey
		wantPrefix string
	}{
		{
			name:       "deterministic for same key",
			pub:        &key1.PublicKey,
			wantPrefix: oidcKIDPrefix,
		},
		{
			name:       "unique across different keys",
			pub:        &key2.PublicKey,
			wantPrefix: oidcKIDPrefix,
		},
	}

	var firstKID string
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kid := computeKeyID(tc.pub)

			// Should start with prefix
			assert.Contains(t, kid, tc.wantPrefix, "kid should start with scion-oidc- prefix")

			// Should be deterministic: calling again produces the same result
			kid2 := computeKeyID(tc.pub)
			assert.Equal(t, kid, kid2, "kid should be deterministic for the same key")

			// Should have correct length: prefix (11) + 12 hex chars = 23
			assert.Len(t, kid, len(oidcKIDPrefix)+12,
				"kid should be prefix + 12 hex chars")

			if i == 0 {
				firstKID = kid
			} else {
				// Different keys should produce different KIDs
				assert.NotEqual(t, firstKID, kid,
					"Different keys should produce different KIDs")
			}
		})
	}
}

func TestJoseSignerProducesValidRS256(t *testing.T) {
	key, err := GenerateRSAKeyPair()
	require.NoError(t, err)

	kid := computeKeyID(&key.PublicKey)

	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid),
	)
	require.NoError(t, err)

	tests := []struct {
		name   string
		claims map[string]interface{}
	}{
		{
			name: "signs basic claims",
			claims: map[string]interface{}{
				"sub": "agent-123",
				"iss": "https://hub.example.com",
				"aud": "https://vault.example.com",
			},
		},
		{
			name: "signs claims with nested fields",
			claims: map[string]interface{}{
				"sub":        "agent-456",
				"iss":        "https://hub.example.com",
				"project_id": "proj-789",
				"scopes":     []string{"identity"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Sign claims
			token, err := jwt.Signed(signer).Claims(tc.claims).Serialize()
			require.NoError(t, err)
			assert.NotEmpty(t, token)

			// Parse and verify with the public key
			parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
			require.NoError(t, err)

			var result map[string]interface{}
			err = parsed.Claims(&key.PublicKey, &result)
			require.NoError(t, err)

			assert.Equal(t, tc.claims["sub"], result["sub"])
			assert.Equal(t, tc.claims["iss"], result["iss"])

			// Verify that verifying with a different key fails
			wrongKey, err := GenerateRSAKeyPair()
			require.NoError(t, err)
			var wrongResult map[string]interface{}
			err = parsed.Claims(&wrongKey.PublicKey, &wrongResult)
			assert.Error(t, err, "Verification with wrong key should fail")
		})
	}
}

func TestOIDCKeyManager_JWKS(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       "test-hub",
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	tests := []struct {
		name  string
		check func(t *testing.T, jwks jose.JSONWebKeySet)
	}{
		{
			name: "returns non-empty key set",
			check: func(t *testing.T, jwks jose.JSONWebKeySet) {
				assert.NotEmpty(t, jwks.Keys, "JWKS should contain at least one key")
			},
		},
		{
			name: "key has correct algorithm and use",
			check: func(t *testing.T, jwks jose.JSONWebKeySet) {
				require.Len(t, jwks.Keys, 1)
				key := jwks.Keys[0]
				assert.Equal(t, string(jose.RS256), key.Algorithm)
				assert.Equal(t, "sig", key.Use)
			},
		},
		{
			name: "key has correct kid",
			check: func(t *testing.T, jwks jose.JSONWebKeySet) {
				require.Len(t, jwks.Keys, 1)
				key := jwks.Keys[0]
				assert.Contains(t, key.KeyID, oidcKIDPrefix)
				assert.Len(t, key.KeyID, len(oidcKIDPrefix)+12)
			},
		},
		{
			name: "key is an RSA public key",
			check: func(t *testing.T, jwks jose.JSONWebKeySet) {
				require.Len(t, jwks.Keys, 1)
				key := jwks.Keys[0]
				_, ok := key.Key.(*rsa.PublicKey)
				assert.True(t, ok, "JWKS key should be an RSA public key")
			},
		},
		{
			name: "JWKS key validates tokens from signer",
			check: func(t *testing.T, jwks jose.JSONWebKeySet) {
				require.Len(t, jwks.Keys, 1)

				// Sign a token with the manager's signer
				claims := map[string]interface{}{
					"sub": "agent-test",
					"iss": "https://hub.example.com",
				}
				token, err := jwt.Signed(mgr.Signer()).Claims(claims).Serialize()
				require.NoError(t, err)

				// Verify with the JWKS public key
				parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
				require.NoError(t, err)

				var result map[string]interface{}
				err = parsed.Claims(jwks.Keys[0].Key, &result)
				require.NoError(t, err)
				assert.Equal(t, "agent-test", result["sub"])
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			jwks := mgr.JWKS()
			tc.check(t, jwks)
		})
	}
}

func TestOIDCKeyManager_LoadFromStore(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-store"

	// First initialization: generates and stores a key
	mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)
	kid1 := mgr1.JWKS().Keys[0].KeyID

	// Second initialization with the same store: should load the same key
	mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)
	kid2 := mgr2.JWKS().Keys[0].KeyID

	assert.Equal(t, kid1, kid2, "Second initialization should load the same key from store")

	// Verify cross-validation: token signed by mgr1 can be verified with mgr2's JWKS
	claims := map[string]interface{}{"sub": "agent-cross"}
	token, err := jwt.Signed(mgr1.Signer()).Claims(claims).Serialize()
	require.NoError(t, err)

	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)

	var result map[string]interface{}
	err = parsed.Claims(mgr2.JWKS().Keys[0].Key, &result)
	require.NoError(t, err)
	assert.Equal(t, "agent-cross", result["sub"])
}

func TestOIDCKeyManager_LoadFromBackend(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-backend"
	backend := newOIDCMockSecretBackend()

	// First initialization with backend: generates and stores to both backend and store
	mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		Backend:     backend,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)
	kid1 := mgr1.JWKS().Keys[0].KeyID

	// Verify the key was stored in the backend
	sv, err := backend.Get(ctx, SecretKeyOIDCSigningKey, store.ScopeHub, hubID)
	require.NoError(t, err)
	assert.NotEmpty(t, sv.Value, "Key should be stored in backend")

	// Create a new store (simulating fresh start) but same backend
	s2 := createOIDCTestStore(t)
	mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s2,
		Backend:     backend,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)
	kid2 := mgr2.JWKS().Keys[0].KeyID

	assert.Equal(t, kid1, kid2, "Should load the same key from backend")
}

func TestOIDCKeyManager_GenerateWhenNoKey(t *testing.T) {
	s := createOIDCTestStore(t)
	backend := newOIDCMockSecretBackend()
	ctx := context.Background()

	tests := []struct {
		name    string
		backend secret.SecretBackend
	}{
		{
			name:    "generates key with no backend",
			backend: nil,
		},
		{
			name:    "generates key with empty backend",
			backend: backend,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
				ValueCipher: secret.NewLegacyValueCipher(""),
				Store:       s,
				Backend:     tc.backend,
				HubID:       "test-hub-gen-" + tc.name,
				IssuerURL:   "https://hub.example.com",
			})
			require.NoError(t, err)
			require.NotNil(t, mgr)

			// Verify signer works
			signer := mgr.Signer()
			require.NotNil(t, signer)

			// Verify JWKS is populated
			jwks := mgr.JWKS()
			require.Len(t, jwks.Keys, 1)

			// Verify IssuerURL
			assert.Equal(t, "https://hub.example.com", mgr.IssuerURL())
		})
	}
}

func TestOIDCKeyManager_RequireStableSigningKey(t *testing.T) {
	s := createOIDCTestStore(t)
	backend := newOIDCMockSecretBackend()
	ctx := context.Background()

	tests := []struct {
		name    string
		backend secret.SecretBackend
		wantErr string
	}{
		{
			name:    "fails with no backend and no existing key",
			backend: nil,
			wantErr: "RequireStableSigningKey is set",
		},
		{
			name:    "fails with empty backend and no existing key",
			backend: backend,
			wantErr: "RequireStableSigningKey is set",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
				ValueCipher:             secret.NewLegacyValueCipher(""),
				Store:                   s,
				Backend:                 tc.backend,
				HubID:                   "test-hub-require-stable-" + tc.name,
				IssuerURL:               "https://hub.example.com",
				RequireStableSigningKey: true,
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}

	// Verify that RequireStableSigningKey succeeds when a key exists
	t.Run("succeeds when key exists in backend", func(t *testing.T) {
		hubID := "test-hub-require-stable-exists"
		be := newOIDCMockSecretBackend()

		// First: create a key normally
		mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: secret.NewLegacyValueCipher(""),
			Store:       s,
			Backend:     be,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		kid1 := mgr1.JWKS().Keys[0].KeyID

		// Second: load with RequireStableSigningKey — should succeed
		mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher:             secret.NewLegacyValueCipher(""),
			Store:                   s,
			Backend:                 be,
			HubID:                   hubID,
			IssuerURL:               "https://hub.example.com",
			RequireStableSigningKey: true,
		})
		require.NoError(t, err)
		kid2 := mgr2.JWKS().Keys[0].KeyID
		assert.Equal(t, kid1, kid2)
	})
}

func TestOIDCKeyManager_IssuerURL(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()

	tests := []struct {
		name      string
		issuerURL string
	}{
		{name: "https URL", issuerURL: "https://hub.example.com"},
		{name: "localhost URL", issuerURL: "http://localhost:9810"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
				ValueCipher: secret.NewLegacyValueCipher(""),
				Store:       s,
				HubID:       "test-hub-issuer-" + tc.name,
				IssuerURL:   tc.issuerURL,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.issuerURL, mgr.IssuerURL())
		})
	}
}

func TestOIDCSigningKeySecretID(t *testing.T) {
	tests := []struct {
		name  string
		hubID string
	}{
		{name: "deterministic", hubID: "hub-1"},
		{name: "different hub IDs produce different IDs", hubID: "hub-2"},
	}

	var firstID string
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id := oidcSigningKeySecretID(tc.hubID)
			assert.NotEmpty(t, id)

			// Deterministic
			id2 := oidcSigningKeySecretID(tc.hubID)
			assert.Equal(t, id, id2, "Should be deterministic")

			if i == 0 {
				firstID = id
			} else {
				assert.NotEqual(t, firstID, id, "Different hub IDs should produce different secret IDs")
			}
		})
	}
}

func TestEncodePEMPrivateKey_PKCS8Format(t *testing.T) {
	key, err := GenerateRSAKeyPair()
	require.NoError(t, err)

	pemData, err := EncodePEMPrivateKey(key)
	require.NoError(t, err)

	// Should be valid PKCS#8
	block, _ := pem.Decode(pemData)
	require.NotNil(t, block)

	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(t, err)

	rsaKey, ok := parsed.(*rsa.PrivateKey)
	require.True(t, ok, "Parsed key should be RSA")
	assert.Equal(t, key.D.Bytes(), rsaKey.D.Bytes())
}

// --- Key Rotation and Cleanup Tests ---

func TestOIDCKeyManager_RotateKey(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       "test-hub-rotate",
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	originalKID := mgr.JWKS().Keys[0].KeyID
	originalSigner := mgr.Signer()

	// Sign a token with the original key before rotation.
	preRotationClaims := map[string]interface{}{
		"sub": "agent-pre-rotate",
		"iss": "https://hub.example.com",
	}
	preRotationToken, err := jwt.Signed(originalSigner).Claims(preRotationClaims).Serialize()
	require.NoError(t, err)

	// Rotate.
	err = mgr.RotateKey(ctx)
	require.NoError(t, err)

	tests := []struct {
		name  string
		check func(t *testing.T)
	}{
		{
			name: "rotation produces new kid",
			check: func(t *testing.T) {
				jwks := mgr.JWKS()
				require.NotEmpty(t, jwks.Keys)
				// Active key (first in JWKS) should have a different kid.
				newKID := jwks.Keys[0].KeyID
				assert.NotEqual(t, originalKID, newKID,
					"After rotation, active key should have a different kid")
			},
		},
		{
			name: "old key remains in JWKS",
			check: func(t *testing.T) {
				jwks := mgr.JWKS()
				require.Len(t, jwks.Keys, 2, "JWKS should contain both old and new keys")
				kids := []string{jwks.Keys[0].KeyID, jwks.Keys[1].KeyID}
				assert.Contains(t, kids, originalKID, "Old key should still be in JWKS")
			},
		},
		{
			name: "signing uses new key",
			check: func(t *testing.T) {
				newClaims := map[string]interface{}{
					"sub": "agent-post-rotate",
					"iss": "https://hub.example.com",
				}
				token, signErr := jwt.Signed(mgr.Signer()).Claims(newClaims).Serialize()
				require.NoError(t, signErr)

				parsed, parseErr := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
				require.NoError(t, parseErr)

				// The token's kid header should match the new active key.
				jwks := mgr.JWKS()
				newKID := jwks.Keys[0].KeyID
				assert.NotEqual(t, originalKID, newKID)

				// Token should verify with the new key.
				var result map[string]interface{}
				verifyErr := parsed.Claims(jwks.Keys[0].Key, &result)
				require.NoError(t, verifyErr)
				assert.Equal(t, "agent-post-rotate", result["sub"])
			},
		},
		{
			name: "old tokens still verifiable via JWKS",
			check: func(t *testing.T) {
				parsed, parseErr := jwt.ParseSigned(preRotationToken, []jose.SignatureAlgorithm{jose.RS256})
				require.NoError(t, parseErr)

				// Find the old key in JWKS.
				jwks := mgr.JWKS()
				var oldKey interface{}
				for _, k := range jwks.Keys {
					if k.KeyID == originalKID {
						oldKey = k.Key
						break
					}
				}
				require.NotNil(t, oldKey, "Old key must still be in JWKS")

				var result map[string]interface{}
				verifyErr := parsed.Claims(oldKey, &result)
				require.NoError(t, verifyErr, "Token signed before rotation should still verify with old key from JWKS")
				assert.Equal(t, "agent-pre-rotate", result["sub"])
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t)
		})
	}
}

func TestOIDCKeyManager_CleanupExpiredKeys(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       "test-hub-cleanup",
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	// Rotate to get a second key.
	err = mgr.RotateKey(ctx)
	require.NoError(t, err)
	require.Len(t, mgr.JWKS().Keys, 2, "Should have 2 keys after rotation")

	tests := []struct {
		name  string
		setup func()
		check func(t *testing.T)
	}{
		{
			name: "keeps recent inactive keys",
			setup: func() {
				// Inactive key is recent (created moments ago) — should be kept.
			},
			check: func(t *testing.T) {
				mgr.CleanupExpiredKeys()
				jwks := mgr.JWKS()
				assert.Len(t, jwks.Keys, 2, "Recent inactive key should not be removed")
			},
		},
		{
			name: "removes old inactive keys",
			setup: func() {
				// Artificially age the inactive key's deactivation time past the overlap window.
				mgr.mu.Lock()
				for _, k := range mgr.allKeys {
					if !k.Active {
						k.DeactivatedAt = time.Now().Add(-25 * time.Hour) // 25h ago
					}
				}
				mgr.mu.Unlock()
			},
			check: func(t *testing.T) {
				mgr.CleanupExpiredKeys()
				jwks := mgr.JWKS()
				assert.Len(t, jwks.Keys, 1, "Old inactive key should be removed")
				assert.True(t, jwks.Keys[0].KeyID != "", "Remaining key should have a kid")
			},
		},
		{
			name: "never removes active key regardless of age",
			setup: func() {
				// Age the active key past the overlap window.
				mgr.mu.Lock()
				for _, k := range mgr.allKeys {
					if k.Active {
						k.CreatedAt = time.Now().Add(-48 * time.Hour) // 48h ago
					}
				}
				mgr.mu.Unlock()
			},
			check: func(t *testing.T) {
				mgr.CleanupExpiredKeys()
				jwks := mgr.JWKS()
				assert.Len(t, jwks.Keys, 1, "Active key should never be removed")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()
			tc.check(t)
		})
	}
}

func TestOIDCKeyManager_RotateKey_MultipleRotations(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       "test-hub-multi-rotate",
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	// Rotate three times.
	kids := make([]string, 0, 4)
	kids = append(kids, mgr.JWKS().Keys[0].KeyID)

	for i := 0; i < 3; i++ {
		err = mgr.RotateKey(ctx)
		require.NoError(t, err)
		jwks := mgr.JWKS()
		kids = append(kids, jwks.Keys[0].KeyID)
	}

	t.Run("all kids are unique", func(t *testing.T) {
		seen := make(map[string]bool)
		for _, kid := range kids {
			assert.False(t, seen[kid], "kid %s should be unique", kid)
			seen[kid] = true
		}
	})

	t.Run("JWKS contains all keys", func(t *testing.T) {
		jwks := mgr.JWKS()
		assert.Len(t, jwks.Keys, 4, "JWKS should contain original + 3 rotated keys")
	})

	t.Run("only one key is active", func(t *testing.T) {
		mgr.mu.RLock()
		defer mgr.mu.RUnlock()
		activeCount := 0
		for _, k := range mgr.allKeys {
			if k.Active {
				activeCount++
			}
		}
		assert.Equal(t, 1, activeCount, "Exactly one key should be active")
	})
}

func TestOIDCKeyManager_RotateKey_WithBackend(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	backend := newOIDCMockSecretBackend()

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		Backend:     backend,
		HubID:       "test-hub-rotate-backend",
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	err = mgr.RotateKey(ctx)
	require.NoError(t, err)

	// Verify the rotated key was persisted to the backend.
	sv, err := backend.Get(ctx, SecretKeyOIDCSigningKey, store.ScopeHub, "test-hub-rotate-backend")
	require.NoError(t, err)
	assert.NotEmpty(t, sv.Value, "Rotated key should be persisted to backend")

	// The persisted key should be the new active key.
	privKey, err := DecodePEMPrivateKey([]byte(sv.Value))
	require.NoError(t, err)
	newKID := computeKeyID(&privKey.PublicKey)
	assert.Equal(t, mgr.JWKS().Keys[0].KeyID, newKID,
		"Persisted key should match the new active key")
}

func TestOIDCKeyManager_StartCleanupLoop(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       "test-hub-cleanup-loop",
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	// Rotate and age the old key past the overlap window.
	err = mgr.RotateKey(ctx)
	require.NoError(t, err)
	require.Len(t, mgr.JWKS().Keys, 2)

	mgr.mu.Lock()
	for _, k := range mgr.allKeys {
		if !k.Active {
			k.DeactivatedAt = time.Now().Add(-25 * time.Hour)
		}
	}
	mgr.mu.Unlock()

	// Manually call CleanupExpiredKeys to verify (we don't wait for the ticker
	// since the 1-hour interval is too long for a unit test).
	mgr.CleanupExpiredKeys()
	assert.Len(t, mgr.JWKS().Keys, 1, "Expired key should be cleaned up")

	// Verify the cleanup loop can be started and stopped via context cancellation
	// without panicking.
	mgr.StartCleanupLoop(ctx)
	cancel()
}

func TestOIDCKeyManager_CleanupUsesDeactivationTime(t *testing.T) {
	// Regression test for R1: CleanupExpiredKeys must use DeactivatedAt, not CreatedAt.
	// A key created 48h ago but deactivated just now should NOT be cleaned up.
	s := createOIDCTestStore(t)
	ctx := context.Background()

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       "test-hub-deactivation-time",
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	// Artificially age the initial key's CreatedAt to 48 hours ago.
	mgr.mu.Lock()
	mgr.activeKey.CreatedAt = time.Now().Add(-48 * time.Hour)
	mgr.mu.Unlock()

	// Rotate — the old key is now inactive with DeactivatedAt = now.
	err = mgr.RotateKey(ctx)
	require.NoError(t, err)
	require.Len(t, mgr.JWKS().Keys, 2, "Should have 2 keys after rotation")

	// Run cleanup — old key should NOT be removed because DeactivatedAt is recent.
	mgr.CleanupExpiredKeys()
	jwks := mgr.JWKS()
	assert.Len(t, jwks.Keys, 2,
		"Old key created 48h ago but deactivated just now should still be in JWKS")
}

func TestOIDCKeyManager_RotateKey_PersistFailure(t *testing.T) {
	// Regression test for R2: RotateKey should return an error and leave
	// in-memory state unchanged when all persistence paths fail.
	ctx := context.Background()
	backend := newOIDCMockSecretBackend()

	// Initialize with a backend (no store) so there is only one persistence path.
	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Backend:     backend,
		HubID:       "test-hub-persist-fail",
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	originalKID := mgr.JWKS().Keys[0].KeyID
	originalSigner := mgr.Signer()

	// Inject error on the backend — the only persistence path.
	backend.setErr = fmt.Errorf("backend unavailable")

	// Attempt rotation — should fail because all persistence paths fail.
	err = mgr.RotateKey(ctx)
	require.Error(t, err, "RotateKey should return an error when all persistence fails")
	assert.Contains(t, err.Error(), "all persistence paths failed")

	// Verify in-memory state is unchanged.
	assert.Equal(t, originalKID, mgr.JWKS().Keys[0].KeyID,
		"Active key should be unchanged after persist failure")
	assert.Len(t, mgr.JWKS().Keys, 1,
		"No new key should be added after persist failure")

	currentSigner := mgr.Signer()
	assert.Equal(t, originalSigner, currentSigner,
		"Signer should be unchanged after persist failure")

	// Verify the old key is still active.
	mgr.mu.RLock()
	assert.True(t, mgr.activeKey.Active, "Active key should still be marked active")
	mgr.mu.RUnlock()
}

// --- DB-backed keyset tests (multi-instance JWKS sharing) ---

func TestOIDCKeyManager_KeysetSaveAndLoad(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-keyset"

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	// The keyset should have been saved to DB on init.
	loaded, err := mgr.loadKeysetFromDB(ctx)
	require.NoError(t, err)
	keys := loaded.keys
	require.Len(t, keys, 1, "Keyset in DB should contain the active key")
	assert.Equal(t, mgr.JWKS().Keys[0].KeyID, keys[0].KeyID)
	assert.True(t, keys[0].Active)
}

func TestOIDCKeyManager_KeysetSaveAndLoadAfterRotation(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-keyset-rotate"

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	originalKID := mgr.JWKS().Keys[0].KeyID

	// Rotate the key.
	err = mgr.RotateKey(ctx)
	require.NoError(t, err)

	// The keyset in DB should contain both keys.
	loaded, err := mgr.loadKeysetFromDB(ctx)
	require.NoError(t, err)
	keys := loaded.keys
	require.Len(t, keys, 2, "Keyset in DB should contain active + rotated key")

	kids := []string{keys[0].KeyID, keys[1].KeyID}
	assert.Contains(t, kids, originalKID)

	// Exactly one should be active.
	activeCount := 0
	for _, k := range keys {
		if k.Active {
			activeCount++
		}
	}
	assert.Equal(t, 1, activeCount)
}

func TestOIDCKeyManager_RestoreRotatedKeysOnStartup(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-restore"

	// First manager: create key and rotate.
	mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	originalKID := mgr1.JWKS().Keys[0].KeyID

	err = mgr1.RotateKey(ctx)
	require.NoError(t, err)
	require.Len(t, mgr1.JWKS().Keys, 2, "After rotation, should have 2 keys")

	newKID := mgr1.JWKS().Keys[0].KeyID

	// Second manager: simulates a restart. Should restore the rotated key.
	mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	jwks2 := mgr2.JWKS()
	require.Len(t, jwks2.Keys, 2, "Restarted manager should restore rotated key from DB")

	kids := make([]string, len(jwks2.Keys))
	for i, k := range jwks2.Keys {
		kids[i] = k.KeyID
	}
	assert.Contains(t, kids, originalKID, "Original key should be restored")
	assert.Contains(t, kids, newKID, "New key should be present")
}

func TestOIDCKeyManager_RestoreSkipsExpiredKeys(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-restore-expired"

	// First manager: create key and rotate.
	mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	err = mgr1.RotateKey(ctx)
	require.NoError(t, err)

	// Artificially age the rotated key past the overlap window.
	mgr1.mu.Lock()
	for _, k := range mgr1.allKeys {
		if !k.Active {
			k.DeactivatedAt = time.Now().Add(-25 * time.Hour)
		}
	}
	mgr1.mu.Unlock()

	// Save the aged keyset to DB.
	err = mgr1.saveKeysetToDB(ctx)
	require.NoError(t, err)

	// Second manager: should NOT restore the expired key.
	mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	jwks2 := mgr2.JWKS()
	assert.Len(t, jwks2.Keys, 1, "Expired rotated key should not be restored")
}

func TestOIDCKeyManager_CASOnKeyGeneration(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-cas"

	// First manager: generates and persists a key.
	mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)
	kid1 := mgr1.JWKS().Keys[0].KeyID

	// Second manager with the SAME store: should load the existing key,
	// not generate a new one (the key already exists in the DB).
	mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)
	kid2 := mgr2.JWKS().Keys[0].KeyID

	assert.Equal(t, kid1, kid2,
		"Second instance should load existing key, not generate a new one")

	// Verify cross-validation: token from mgr1 verifiable with mgr2's JWKS.
	claims := map[string]interface{}{"sub": "agent-cas-test"}
	token, err := jwt.Signed(mgr1.Signer()).Claims(claims).Serialize()
	require.NoError(t, err)

	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)

	var result map[string]interface{}
	err = parsed.Claims(mgr2.JWKS().Keys[0].Key, &result)
	require.NoError(t, err)
	assert.Equal(t, "agent-cas-test", result["sub"])
}

func TestOIDCKeyManager_CASCreateKeyInStore_Direct(t *testing.T) {
	// Directly test the casCreateKeyInStore method to verify the
	// ErrAlreadyExists code path is exercised (not just the store-load path).
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-cas-direct"

	mgr := &OIDCKeyManager{
		store:  s,
		hubID:  hubID,
		log:    slog.Default(),
		cipher: secret.NewLegacyValueCipher(""),
	}

	// Generate two different keys.
	key1, err := GenerateRSAKeyPair()
	require.NoError(t, err)
	pem1, err := EncodePEMPrivateKey(key1)
	require.NoError(t, err)

	key2, err := GenerateRSAKeyPair()
	require.NoError(t, err)
	pem2, err := EncodePEMPrivateKey(key2)
	require.NoError(t, err)

	t.Run("first writer wins", func(t *testing.T) {
		// First call: should create successfully, return nil (caller uses theirs).
		result, err := mgr.casCreateKeyInStore(ctx, SecretKeyOIDCSigningKey, string(pem1), hubID)
		require.NoError(t, err)
		assert.Nil(t, result, "First writer should win — nil means 'use your own key'")

		// Verify the key was stored.
		val, err := s.GetSecretValue(ctx, SecretKeyOIDCSigningKey, "hub", hubID)
		require.NoError(t, err)
		assert.Equal(t, string(pem1), val)
	})

	t.Run("second writer loses and loads winner key", func(t *testing.T) {
		// Second call with a different key: should hit ErrAlreadyExists,
		// load the first writer's key, and return it.
		result, err := mgr.casCreateKeyInStore(ctx, SecretKeyOIDCSigningKey, string(pem2), hubID)
		require.NoError(t, err)
		require.NotNil(t, result, "Second writer should lose and return winner's key")

		// The returned key should be the FIRST key, not the second.
		kid1 := computeKeyID(&key1.PublicKey)
		kidResult := computeKeyID(&result.PublicKey)
		assert.Equal(t, kid1, kidResult,
			"CAS loser should return the winner's key, not their own")
	})
}

func TestOIDCKeyManager_RefreshKeysFromDB(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-refresh"

	// Create two managers sharing the same DB.
	mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	// Verify both start with the same key.
	assert.Equal(t, mgr1.JWKS().Keys[0].KeyID, mgr2.JWKS().Keys[0].KeyID)

	// Rotate key on mgr1. mgr2 should not see it yet.
	err = mgr1.RotateKey(ctx)
	require.NoError(t, err)
	require.Len(t, mgr1.JWKS().Keys, 2)
	assert.Len(t, mgr2.JWKS().Keys, 1, "mgr2 should not see rotation yet")

	// Refresh mgr2 from DB.
	mgr2.refreshKeysFromDB(ctx)

	// Now mgr2 should see both keys.
	jwks2 := mgr2.JWKS()
	assert.Len(t, jwks2.Keys, 2, "After refresh, mgr2 should see both keys")

	// mgr2 should now sign with the new key.
	newKID := mgr1.JWKS().Keys[0].KeyID
	assert.Equal(t, newKID, mgr2.JWKS().Keys[0].KeyID,
		"After refresh, mgr2 should use the new active key")
}

func TestOIDCKeyManager_CleanupPersistsToDB(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-cleanup-persist"

	mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	// Rotate and age the old key.
	err = mgr.RotateKey(ctx)
	require.NoError(t, err)

	mgr.mu.Lock()
	for _, k := range mgr.allKeys {
		if !k.Active {
			k.DeactivatedAt = time.Now().Add(-25 * time.Hour)
		}
	}
	mgr.mu.Unlock()

	// Cleanup should remove the expired key and persist to DB.
	mgr.CleanupExpiredKeys()
	assert.Len(t, mgr.JWKS().Keys, 1)

	// Verify DB was updated.
	loaded, err := mgr.loadKeysetFromDB(ctx)
	require.NoError(t, err)
	keys := loaded.keys
	assert.Len(t, keys, 1, "DB keyset should also have expired key removed")
}

func TestOIDCKeyManager_CrossInstanceTokenVerification(t *testing.T) {
	// Simulate two instances that share a DB. A token signed by one
	// instance should be verifiable using the other instance's JWKS.
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-cross-instance"

	mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: secret.NewLegacyValueCipher(""),
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)

	// Sign a token on instance 1.
	claims := map[string]interface{}{
		"sub": "agent-cross-instance",
		"iss": "https://hub.example.com",
	}
	token, err := jwt.Signed(mgr1.Signer()).Claims(claims).Serialize()
	require.NoError(t, err)

	// Verify using instance 2's JWKS.
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	require.NoError(t, err)

	// Since both instances share the same DB and loaded the same key,
	// the JWKS from instance 2 should contain the key to verify the token.
	jwks2 := mgr2.JWKS()
	require.Len(t, jwks2.Keys, 1)

	var result map[string]interface{}
	err = parsed.Claims(jwks2.Keys[0].Key, &result)
	require.NoError(t, err)
	assert.Equal(t, "agent-cross-instance", result["sub"])
}

func TestOIDCKeysetSecretID(t *testing.T) {
	id1 := oidcKeysetSecretID("hub-1")
	id2 := oidcKeysetSecretID("hub-2")

	// Should be deterministic.
	assert.Equal(t, id1, oidcKeysetSecretID("hub-1"))
	// Different hubIDs should produce different IDs.
	assert.NotEqual(t, id1, id2)
	// Should be different from the signing key secret ID.
	assert.NotEqual(t, id1, oidcSigningKeySecretID("hub-1"))
}

func TestOIDCKeyManager_BackupIsEncrypted(t *testing.T) {
	// Verify that backupKeyToStore encrypts the PEM-encoded private key
	// when an encryption key is configured, so key material is not stored
	// as cleartext in the EncryptedValue column (miller79/scion#5).
	s := createOIDCTestStore(t)
	hubID := "test-oidc-encrypt"
	sharedSecret := "test-oidc-secret"

	mgr, err := NewOIDCKeyManager(context.Background(), OIDCKeyManagerConfig{
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://example.com",
		ValueCipher: secret.NewLegacyValueCipher(sharedSecret),
		Log:         slog.Default(),
	})
	require.NoError(t, err, "NewOIDCKeyManager should succeed")
	require.NotNil(t, mgr)

	ctx := context.Background()

	// The OIDC signing key should be encrypted in the store.
	raw, err := s.GetSecretValue(ctx, SecretKeyOIDCSigningKey, store.ScopeHub, hubID)
	if err == nil && raw != "" {
		if !strings.HasPrefix(raw, secret.EncryptedPrefix) {
			t.Errorf("OIDC signing key backup should be encrypted (expected %q prefix), got: %s",
				secret.EncryptedPrefix, raw[:min(len(raw), 30)])
		}
	}

	// The OIDC keyset should also be encrypted.
	keysetRaw, err := s.GetSecretValue(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
	if err == nil && keysetRaw != "" {
		if !strings.HasPrefix(keysetRaw, secret.EncryptedPrefix) {
			t.Errorf("OIDC keyset backup should be encrypted (expected %q prefix), got: %s",
				secret.EncryptedPrefix, keysetRaw[:min(len(keysetRaw), 30)])
		}
	}
}

func TestOIDCKeyManager_StartupSkipsUnchangedKeysetWrite(t *testing.T) {
	s := createOIDCTestStore(t)
	ctx := context.Background()
	hubID := "test-hub-startup-unchanged"
	cipher := secret.NewLegacyValueCipher("")

	// First startup: no keyset stored yet, so it must be written (version 1).
	mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
		ValueCipher: cipher,
		Store:       s,
		HubID:       hubID,
		IssuerURL:   "https://hub.example.com",
	})
	require.NoError(t, err)
	require.NotNil(t, mgr1)

	first, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
	require.NoError(t, err)
	assert.Equal(t, 1, first.Version, "first startup should persist the initial keyset")

	// Two subsequent startups with an unchanged keyset must leave the stored version alone.
	for i := range 2 {
		mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		assert.Equal(t, mgr1.JWKS().Keys[0].KeyID, mgr.JWKS().Keys[0].KeyID)

		after, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, first.Version, after.Version, "restart %d should not bump stored keyset version when unchanged", i+1)
		assert.True(t, first.EncryptedValue == after.EncryptedValue, "restart %d should not rewrite stored keyset value when unchanged", i+1)
	}
}

func TestOIDCKeyManager_StartupKeysetPersistence(t *testing.T) {
	ctx := context.Background()

	t.Run("writes when signing key exists but no keyset is stored yet", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-startup-no-keyset"
		cipher := secret.NewLegacyValueCipher("")

		// Pre-seed only the signing key (e.g., upgraded hub with no keyset row yet).
		key, err := GenerateRSAKeyPair()
		require.NoError(t, err)
		pemBytes, err := EncodePEMPrivateKey(key)
		require.NoError(t, err)
		require.NoError(t, s.CreateSecret(ctx, &store.Secret{
			ID:             oidcSigningKeySecretID(hubID),
			Key:            SecretKeyOIDCSigningKey,
			EncryptedValue: string(pemBytes),
			Scope:          store.ScopeHub,
			ScopeID:        hubID,
			SecretType:     store.SecretTypeInternal,
		}))

		_, err = s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.ErrorIs(t, err, store.ErrNotFound)

		mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		require.Equal(t, computeKeyID(&key.PublicKey), mgr.JWKS().Keys[0].KeyID)

		stored, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, 1, stored.Version, "startup must write keyset when none is stored")
	})

	t.Run("rotation writes and bumps version; subsequent restarts leave version alone", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-startup-rotate-then-restart"
		cipher := secret.NewLegacyValueCipher("")

		mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		v1, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, 1, v1.Version)

		// RotateKey must persist and bump the keyset version.
		require.NoError(t, mgr1.RotateKey(ctx))
		afterRotate, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, v1.Version+1, afterRotate.Version, "RotateKey must bump stored keyset version")
		require.Len(t, mgr1.JWKS().Keys, 2)

		// Two restarts with the rotated (2-key) keyset must not bump version.
		for i := range 2 {
			mgr, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
				ValueCipher: cipher,
				Store:       s,
				HubID:       hubID,
				IssuerURL:   "https://hub.example.com",
			})
			require.NoError(t, err)
			assert.Len(t, mgr.JWKS().Keys, 2, "restart %d must preserve rotated key", i+1)

			afterRestart, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
			require.NoError(t, err)
			assert.Equal(t, afterRotate.Version, afterRestart.Version, "restart %d with unchanged rotated keyset must not bump version", i+1)
			assert.True(t, afterRotate.EncryptedValue == afterRestart.EncryptedValue, "restart %d must not rewrite unchanged rotated keyset", i+1)
		}
	})

	t.Run("writes when active key changes in secret backend", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-startup-active-changed"
		cipher := secret.NewLegacyValueCipher("")
		backend := newOIDCMockSecretBackend()

		mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			Backend:     backend,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		before, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)

		// Replace the active signing key in the secret backend with a new RSA key.
		newKey, err := GenerateRSAKeyPair()
		require.NoError(t, err)
		newPEM, err := EncodePEMPrivateKey(newKey)
		require.NoError(t, err)
		_, _, err = backend.Set(ctx, &secret.SetSecretInput{
			Name:       SecretKeyOIDCSigningKey,
			Value:      string(newPEM),
			SecretType: store.SecretTypeInternal,
			Scope:      store.ScopeHub,
			ScopeID:    hubID,
		})
		require.NoError(t, err)

		mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			Backend:     backend,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		assert.NotEqual(t, mgr1.JWKS().Keys[0].KeyID, mgr2.JWKS().Keys[0].KeyID)

		after, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, before.Version+1, after.Version, "startup must write keyset when active key changed")
	})

	t.Run("writes when expired rotated key is pruned on startup", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-startup-expired-pruned"
		cipher := secret.NewLegacyValueCipher("")

		mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		require.NoError(t, mgr1.RotateKey(ctx))

		// Age the rotated key past the overlap window and persist it.
		mgr1.mu.Lock()
		for _, k := range mgr1.allKeys {
			if !k.Active {
				k.DeactivatedAt = time.Now().Add(-25 * time.Hour)
			}
		}
		mgr1.mu.Unlock()
		require.NoError(t, mgr1.saveKeysetToDB(ctx))

		before, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)

		// Startup prunes the expired rotated key, changing keyset contents -> must write.
		mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		assert.Len(t, mgr2.JWKS().Keys, 1)

		after, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, before.Version+1, after.Version, "startup must write keyset when expired rotated keys are pruned")
	})

	t.Run("ignores JSON formatting and array order differences", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-startup-semantic-eq"
		cipher := secret.NewLegacyValueCipher("")

		mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		require.NoError(t, mgr1.RotateKey(ctx))

		// Rewrite stored keyset with reversed order and pretty-printed JSON.
		sec, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		var records []OIDCKeyRecord
		require.NoError(t, json.Unmarshal([]byte(sec.EncryptedValue), &records))
		require.Len(t, records, 2)
		records[0], records[1] = records[1], records[0]
		pretty, err := json.MarshalIndent(records, "", "  ")
		require.NoError(t, err)
		sec.EncryptedValue = string(pretty)
		require.NoError(t, s.UpdateSecret(ctx, sec))

		before, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)

		// Restart should compare semantically and NOT rewrite.
		mgr2, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		assert.Len(t, mgr2.JWKS().Keys, 2)

		after, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, before.Version, after.Version, "formatting and order differences must not trigger startup rewrite")
	})

	t.Run("encrypted v2 cipher skips unchanged restart and re-seals once on writer rotation", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-startup-v2-cipher"
		c1 := oidcCASV2Cipher(t, "k1", "k1")

		_, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: c1,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		v1, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, 1, v1.Version)
		assert.True(t, strings.HasPrefix(v1.EncryptedValue, "enc:v2:k1:"))

		// Restart with same writer key k1: must not rewrite.
		_, err = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: c1,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		afterSame, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, v1.Version, afterSame.Version)
		assert.True(t, v1.EncryptedValue == afterSame.EncryptedValue)

		// Restart with new writer key k2 (k1 still in reader ring): re-seals once.
		c2 := oidcCASV2Cipher(t, "k2", "k1", "k2")
		_, err = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: c2,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		resealed, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, v1.Version+1, resealed.Version, "writer rotation must re-seal keyset once")
		assert.True(t, strings.HasPrefix(resealed.EncryptedValue, "enc:v2:k2:"))

		// Subsequent restart with k2: must not rewrite again.
		_, err = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: c2,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		afterReseal, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, resealed.Version, afterReseal.Version)
		assert.True(t, resealed.EncryptedValue == afterReseal.EncryptedValue)
	})
}

type failingKeysetReadStore struct {
	store.Store
	readErr      error
	upsertCalled bool
}

func (f *failingKeysetReadStore) GetSecretValue(ctx context.Context, key, scope, scopeID string) (string, error) {
	if key == SecretKeyOIDCKeyset && f.readErr != nil {
		return "", f.readErr
	}
	return f.Store.GetSecretValue(ctx, key, scope, scopeID)
}

func (f *failingKeysetReadStore) UpsertSecret(ctx context.Context, sec *store.Secret) (bool, error) {
	if sec != nil && sec.Key == SecretKeyOIDCKeyset {
		f.upsertCalled = true
	}
	return f.Store.UpsertSecret(ctx, sec)
}

func TestOIDCKeyManager_StartupLoadErrorPreservesStoredKeyset(t *testing.T) {
	ctx := context.Background()

	t.Run("store read error does not overwrite stored keyset", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-load-err-store"
		cipher := secret.NewLegacyValueCipher("")

		_, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		before, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)

		wrapped := &failingKeysetReadStore{
			Store:   s,
			readErr: errors.New("transient db error"),
		}
		_, err = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       wrapped,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		assert.False(t, wrapped.upsertCalled, "startup must not overwrite keyset on store read error")

		after, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, before.Version, after.Version)
		assert.True(t, before.EncryptedValue == after.EncryptedValue)
	})

	t.Run("undecryptable stored keyset is preserved without overwrite", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-load-err-decrypt"
		cipher := oidcCASV2Cipher(t, "k2", "k2")

		_, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)

		// Replace stored keyset with ciphertext sealed by a foreign key.
		sec, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		sec.EncryptedValue = oidcCASSealForeign(t, "k2", `[{"kid":"foreign"}]`)
		require.NoError(t, s.UpdateSecret(ctx, sec))
		before, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)

		wrapped := &failingKeysetReadStore{Store: s}
		_, err = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       wrapped,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		assert.False(t, wrapped.upsertCalled, "startup must not overwrite undecryptable keyset")

		after, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, before.Version, after.Version)
		assert.True(t, before.EncryptedValue == after.EncryptedValue)
	})

	t.Run("corrupt JSON stored keyset is preserved without overwrite", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-load-err-json"
		cipher := secret.NewLegacyValueCipher("")

		_, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)

		sec, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		sec.EncryptedValue = "{not-valid-json"
		require.NoError(t, s.UpdateSecret(ctx, sec))
		before, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)

		wrapped := &failingKeysetReadStore{Store: s}
		_, err = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: cipher,
			Store:       wrapped,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		assert.False(t, wrapped.upsertCalled, "startup must not overwrite corrupt JSON keyset")

		after, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, before.Version, after.Version)
		assert.True(t, before.EncryptedValue == after.EncryptedValue)
	})

	t.Run("unparseable key record in stored keyset is preserved without overwrite", func(t *testing.T) {
		s := createOIDCTestStore(t)
		hubID := "test-hub-load-err-unparseable"
		c1 := oidcCASV2Cipher(t, "k1", "k1")

		mgr1, err := NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: c1,
			Store:       s,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		require.NoError(t, mgr1.RotateKey(ctx))

		// Age the rotated key past the overlap window so startup pruning
		// would otherwise change the keyset and trigger a rewrite.
		mgr1.mu.Lock()
		for _, k := range mgr1.allKeys {
			if !k.Active {
				k.DeactivatedAt = time.Now().Add(-25 * time.Hour)
			}
		}
		mgr1.mu.Unlock()
		require.NoError(t, mgr1.saveKeysetToDB(ctx))

		sec, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		plaintext, err := c1.Decrypt(sec.EncryptedValue)
		require.NoError(t, err)
		var records []OIDCKeyRecord
		require.NoError(t, json.Unmarshal([]byte(plaintext), &records))
		const unparseableKID = "scion-oidc-future000001"
		records = append(records, OIDCKeyRecord{
			KID:           unparseableKID,
			PrivateKeyPEM: "not-a-valid-pem",
			Active:        false,
			CreatedAt:     time.Now(),
		})
		data, err := json.Marshal(records)
		require.NoError(t, err)
		sealed, err := c1.Encrypt(string(data))
		require.NoError(t, err)
		sec.EncryptedValue = sealed
		require.NoError(t, s.UpdateSecret(ctx, sec))
		before, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)

		// Restart with both a cipher writer rotation (k1 -> k2, making
		// sealedByWriter=false) and an expired rotated key (making
		// keysetsEqual=false). Only the skippedUnparseable > 0 guard prevents
		// saveKeysetToDB from overwriting and dropping the unparseable record.
		c2 := oidcCASV2Cipher(t, "k2", "k1", "k2")
		wrapped := &failingKeysetReadStore{Store: s}
		_, err = NewOIDCKeyManager(ctx, OIDCKeyManagerConfig{
			ValueCipher: c2,
			Store:       wrapped,
			HubID:       hubID,
			IssuerURL:   "https://hub.example.com",
		})
		require.NoError(t, err)
		assert.False(t, wrapped.upsertCalled, "startup must not drop unparseable key entries even when rewrite triggers apply")

		after, err := s.GetSecret(ctx, SecretKeyOIDCKeyset, store.ScopeHub, hubID)
		require.NoError(t, err)
		assert.Equal(t, before.Version, after.Version)
		assert.True(t, before.EncryptedValue == after.EncryptedValue)

		afterPlain, err := c2.Decrypt(after.EncryptedValue)
		require.NoError(t, err)
		var afterRecords []OIDCKeyRecord
		require.NoError(t, json.Unmarshal([]byte(afterPlain), &afterRecords))
		kids := make([]string, 0, len(afterRecords))
		for _, rec := range afterRecords {
			kids = append(kids, rec.KID)
		}
		assert.Contains(t, kids, unparseableKID, "unparseable key record must remain in stored keyset")
	})
}

func TestKeysetsEqual(t *testing.T) {
	k1, err := GenerateRSAKeyPair()
	require.NoError(t, err)
	k2, err := GenerateRSAKeyPair()
	require.NoError(t, err)

	kid1 := computeKeyID(&k1.PublicKey)
	kid2 := computeKeyID(&k2.PublicKey)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	t0Plus2 := t0.In(time.FixedZone("UTC+2", 2*3600))

	mk := func(kid string, key *rsa.PrivateKey, active bool, created, deactivated time.Time) *OIDCSigningKey {
		var pub *rsa.PublicKey
		if key != nil {
			pub = &key.PublicKey
		}
		return &OIDCSigningKey{
			KeyID:         kid,
			PrivateKey:    key,
			PublicKey:     pub,
			Active:        active,
			CreatedAt:     created,
			DeactivatedAt: deactivated,
		}
	}

	t.Run("equal regardless of order, CreatedAt, and DeactivatedAt timezone", func(t *testing.T) {
		a := []*OIDCSigningKey{
			mk(kid1, k1, true, t0, time.Time{}),
			mk(kid2, k2, false, t0, t0),
		}
		b := []*OIDCSigningKey{
			mk(kid2, k2, false, t0.Add(time.Hour), t0Plus2),
			mk(kid1, k1, true, t0.Add(2*time.Hour), time.Time{}),
		}
		eq, cmpErr := keysetsEqual(a, b)
		require.NoError(t, cmpErr)
		assert.True(t, eq)
	})

	t.Run("different Active flag", func(t *testing.T) {
		a := []*OIDCSigningKey{mk(kid1, k1, true, t0, time.Time{})}
		b := []*OIDCSigningKey{mk(kid1, k1, false, t0, time.Time{})}
		eq, cmpErr := keysetsEqual(a, b)
		require.NoError(t, cmpErr)
		assert.False(t, eq)
	})

	t.Run("different DeactivatedAt instant", func(t *testing.T) {
		a := []*OIDCSigningKey{mk(kid2, k2, false, t0, t0)}
		b := []*OIDCSigningKey{mk(kid2, k2, false, t0, t0.Add(time.Second))}
		eq, cmpErr := keysetsEqual(a, b)
		require.NoError(t, cmpErr)
		assert.False(t, eq)
	})

	t.Run("different private key material under same KID", func(t *testing.T) {
		a := []*OIDCSigningKey{mk(kid1, k1, true, t0, time.Time{})}
		b := []*OIDCSigningKey{mk(kid1, k2, true, t0, time.Time{})}
		eq, cmpErr := keysetsEqual(a, b)
		require.NoError(t, cmpErr)
		assert.False(t, eq)
	})

	t.Run("duplicate KIDs", func(t *testing.T) {
		a := []*OIDCSigningKey{
			mk(kid1, k1, true, t0, time.Time{}),
			mk(kid1, k1, true, t0, time.Time{}),
		}
		b := []*OIDCSigningKey{
			mk(kid1, k1, true, t0, time.Time{}),
			mk(kid2, k2, false, t0, t0),
		}
		eq, cmpErr := keysetsEqual(a, b)
		require.NoError(t, cmpErr)
		assert.False(t, eq)
	})

	t.Run("nil private key returns comparison error", func(t *testing.T) {
		a := []*OIDCSigningKey{mk(kid1, k1, true, t0, time.Time{})}
		b := []*OIDCSigningKey{mk(kid1, nil, true, t0, time.Time{})}
		eq, cmpErr := keysetsEqual(a, b)
		require.Error(t, cmpErr)
		assert.False(t, eq)
	})
}
