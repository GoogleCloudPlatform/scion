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

package linkcipher

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestCipher_SealOpenRoundTripAndAAD(t *testing.T) {
	_, wrapper, err := GenerateKeyset()
	if err != nil {
		t.Fatalf("GenerateKeyset: %v", err)
	}
	c, err := New(wrapper)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const (
		artID  = "art-111"
		linkID = "link-222"
		token  = "s3cr3t-sh4r3-t0k3n-0123456789abcdef01234567"
	)

	env1, err := c.Seal(artID, linkID, token)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !strings.HasPrefix(env1, "alt:v1:k1:") {
		t.Fatalf("envelope = %q, want prefix alt:v1:k1:", env1)
	}
	if strings.Contains(env1, token) {
		t.Fatal("envelope must not contain plaintext token")
	}

	// Second seal produces a distinct ciphertext (fresh DEK & nonces).
	env2, err := c.Seal(artID, linkID, token)
	if err != nil {
		t.Fatalf("second Seal: %v", err)
	}
	if env1 == env2 {
		t.Fatal("two seals produced identical envelopes")
	}

	got, err := c.Open(artID, linkID, env1)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got != token {
		t.Fatalf("Open = %q, want %q", got, token)
	}

	// AAD binding: wrong artifactID or wrong linkID must fail closed.
	if _, err := c.Open("art-other", linkID, env1); !errors.Is(err, artifacts.ErrInvalidLinkEnvelope) {
		t.Fatalf("Open(wrong artifactID) err = %v, want ErrInvalidLinkEnvelope", err)
	}
	if _, err := c.Open(artID, "link-other", env1); !errors.Is(err, artifacts.ErrInvalidLinkEnvelope) {
		t.Fatalf("Open(wrong linkID) err = %v, want ErrInvalidLinkEnvelope", err)
	}
}

func TestCipher_OpenRejectsMalformedAndTampered(t *testing.T) {
	_, wrapper, err := GenerateKeyset()
	if err != nil {
		t.Fatalf("GenerateKeyset: %v", err)
	}
	c, err := New(wrapper)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	validEnv, err := c.Seal("art-1", "link-1", "token-value-123")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	parts := strings.Split(validEnv, ":")
	shortB64 := base64.RawURLEncoding.EncodeToString([]byte("short"))

	cases := []struct {
		name    string
		env     string
		wantErr error
	}{
		{"plaintext", "token-value-123", artifacts.ErrInvalidLinkEnvelope},
		{"empty", "", artifacts.ErrInvalidLinkEnvelope},
		{"wrong_prefix", "enc:v1:k1:" + parts[3] + ":" + parts[4], artifacts.ErrInvalidLinkEnvelope},
		{"wrong_version", "alt:v2:k1:" + parts[3] + ":" + parts[4], artifacts.ErrInvalidLinkEnvelope},
		{"unknown_kid", "alt:v1:k99:" + parts[3] + ":" + parts[4], artifacts.ErrUnknownLinkKeyID},
		{"bad_base64_dek", "alt:v1:k1:!!!:" + parts[4], artifacts.ErrInvalidLinkEnvelope},
		{"bad_base64_ct", "alt:v1:k1:" + parts[3] + ":!!!", artifacts.ErrInvalidLinkEnvelope},
		{"truncated_dek", "alt:v1:k1:" + shortB64 + ":" + parts[4], artifacts.ErrInvalidLinkEnvelope},
		{"truncated_ct", "alt:v1:k1:" + parts[3] + ":" + shortB64, artifacts.ErrInvalidLinkEnvelope},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.Open("art-1", "link-1", tc.env)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Open(%s) err = %v, want %v (got=%q)", tc.name, err, tc.wantErr, got)
			}
			if got != "" {
				t.Fatalf("Open(%s) returned non-empty plaintext on error", tc.name)
			}
		})
	}
}

func TestCipher_MultiKeyRotation(t *testing.T) {
	k1 := make([]byte, 32)
	k2 := make([]byte, 32)
	_, _ = rand.Read(k1)
	_, _ = rand.Read(k2)

	w1, err := NewLocalKeyWrapper("k1", map[string][]byte{"k1": k1})
	if err != nil {
		t.Fatalf("NewLocalKeyWrapper k1: %v", err)
	}
	c1, _ := New(w1)
	envK1, err := c1.Seal("art-1", "link-1", "rotated-token")
	if err != nil {
		t.Fatalf("Seal k1: %v", err)
	}

	w2, err := NewLocalKeyWrapper("k2", map[string][]byte{"k1": k1, "k2": k2})
	if err != nil {
		t.Fatalf("NewLocalKeyWrapper k2: %v", err)
	}
	c2, _ := New(w2)

	// Old k1 envelope opens cleanly under rotated keyset.
	got, err := c2.Open("art-1", "link-1", envK1)
	if err != nil || got != "rotated-token" {
		t.Fatalf("Open k1 under k2 = (%q, %v), want (rotated-token, nil)", got, err)
	}
	// New seals use k2.
	envK2, err := c2.Seal("art-1", "link-2", "new-token")
	if err != nil {
		t.Fatalf("Seal k2: %v", err)
	}
	if !strings.HasPrefix(envK2, "alt:v1:k2:") {
		t.Fatalf("new envelope = %q, want alt:v1:k2: prefix", envK2)
	}
	// k1-only cipher rejects k2 envelope with ErrUnknownLinkKeyID.
	if _, err := c1.Open("art-1", "link-2", envK2); !errors.Is(err, artifacts.ErrUnknownLinkKeyID) {
		t.Fatalf("Open k2 under k1 err = %v, want ErrUnknownLinkKeyID", err)
	}
}

func TestLocalKeyWrapper_Redaction(t *testing.T) {
	key := bytes.Repeat([]byte{0xAB}, 32)
	keyB64 := base64.StdEncoding.EncodeToString(key)
	w, err := NewLocalKeyWrapper("k1", map[string][]byte{"k1": key})
	if err != nil {
		t.Fatalf("NewLocalKeyWrapper: %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	logger.Info("wrapper", "w", w)

	jsonBytes, err := json.Marshal(w)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	outputs := []string{
		w.String(),
		w.GoString(),
		fmt.Sprintf("%v", w),
		fmt.Sprintf("%+v", w),
		fmt.Sprintf("%#v", w),
		logBuf.String(),
		string(jsonBytes),
	}
	for _, out := range outputs {
		if strings.Contains(out, keyB64) || strings.Contains(out, "ababab") {
			t.Fatalf("redacted output leaked key material: %s", out)
		}
		if !strings.Contains(out, "[redacted]") {
			t.Fatalf("output missing [redacted] marker: %s", out)
		}
	}
}

// memSecretBackend is a thread-safe in-memory secret.SecretBackend for
// LoadOrCreateKEK unit tests.
type memSecretBackend struct {
	secret.SecretBackend
	mu       sync.Mutex
	records  map[string]secret.SecretWithValue
	getErr   error
	setCalls atomic.Int32
}

func newMemSecretBackend() *memSecretBackend {
	return &memSecretBackend{records: make(map[string]secret.SecretWithValue)}
}

func (m *memSecretBackend) key(name, scope, scopeID string) string {
	return scope + "/" + scopeID + "/" + name
}

func (m *memSecretBackend) Get(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getErr != nil {
		return nil, m.getErr
	}
	rec, ok := m.records[m.key(name, scope, scopeID)]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := rec
	return &cp, nil
}

func (m *memSecretBackend) SetIfNotExists(_ context.Context, in *secret.SetSecretInput) (bool, *secret.SecretMeta, error) {
	m.setCalls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.key(in.Name, in.Scope, in.ScopeID)
	if _, exists := m.records[k]; exists {
		return false, nil, nil
	}
	rec := secret.SecretWithValue{
		SecretMeta: secret.SecretMeta{
			Name:          in.Name,
			Scope:         in.Scope,
			ScopeID:       in.ScopeID,
			SecretType:    in.SecretType,
			InjectionMode: in.InjectionMode,
		},
		Value: in.Value,
	}
	m.records[k] = rec
	meta := rec.SecretMeta
	return true, &meta, nil
}

func (m *memSecretBackend) SetIfVersion(_ context.Context, _ *secret.SetSecretInput, _ int) (*secret.SecretMeta, error) {
	return nil, store.ErrNotFound
}

func TestLoadOrCreateKEK_ConcurrentConvergence(t *testing.T) {
	sb := newMemSecretBackend()
	ctx := context.Background()

	const replicas = 6
	ciphers := make([]*Cipher, replicas)
	errs := make([]error, replicas)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range replicas {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ciphers[idx], errs[idx] = LoadOrCreateKEK(ctx, sb, "hub-1", "artifact_link_token_kek")
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("replica %d LoadOrCreateKEK failed: %v", i, err)
		}
	}
	env, err := ciphers[0].Seal("art-1", "link-1", "shared-token")
	if err != nil {
		t.Fatalf("replica 0 Seal: %v", err)
	}
	for i := 1; i < replicas; i++ {
		got, err := ciphers[i].Open("art-1", "link-1", env)
		if err != nil || got != "shared-token" {
			t.Fatalf("replica %d Open = (%q, %v), want (shared-token, nil)", i, got, err)
		}
	}
}

func TestLoadOrCreateKEK_RejectsNonInternalSecret(t *testing.T) {
	sb := newMemSecretBackend()
	rawJSON, _, err := GenerateKeyset()
	if err != nil {
		t.Fatalf("GenerateKeyset: %v", err)
	}
	sb.records[sb.key("artifact_link_token_kek", store.ScopeHub, "hub-1")] = secret.SecretWithValue{
		SecretMeta: secret.SecretMeta{
			Name:       "artifact_link_token_kek",
			Scope:      store.ScopeHub,
			ScopeID:    "hub-1",
			SecretType: store.SecretTypeEnvironment,
		},
		Value: rawJSON,
	}
	if _, err := LoadOrCreateKEK(context.Background(), sb, "hub-1", "artifact_link_token_kek"); err == nil {
		t.Fatal("LoadOrCreateKEK accepted non-internal secret; want fail-closed error")
	}
	if sb.setCalls.Load() != 0 {
		t.Fatalf("SetIfNotExists called %d times on non-internal collision, want 0", sb.setCalls.Load())
	}
}

func TestLoadOrCreateKEK_DoesNotOverwriteOnGetError(t *testing.T) {
	sb := newMemSecretBackend()
	sb.getErr = errors.New("backend temporarily unavailable")

	if _, err := LoadOrCreateKEK(context.Background(), sb, "hub-1", "artifact_link_token_kek"); err == nil {
		t.Fatal("LoadOrCreateKEK succeeded despite backend Get error")
	}
	if sb.setCalls.Load() != 0 {
		t.Fatalf("SetIfNotExists called %d times on Get error, want 0", sb.setCalls.Load())
	}
}
