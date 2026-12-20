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
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// Unit tests for ValidateToken, expandScopes, ScopedUserIdentity, IsUAT.
// These exercise internal helpers that do not require the bounded domain
// service (authorization, transactions, audit). The full integration matrix
// for CreateToken/RevokeToken/DeleteToken lives in rs4_credential_test.go.
// ---------------------------------------------------------------------------

// mockUATStore implements store.UserAccessTokenStore for validate-only tests.
// ValidateToken updates last-used from a background goroutine, so every
// access to tokens goes through mu. Tests that edit a stored row use mutate.
type mockUATStore struct {
	mu     sync.Mutex
	tokens map[string]*store.UserAccessToken
}

// mutate applies fn to the stored token with the given ID while holding mu.
func (m *mockUATStore) mutate(t *testing.T, id string, fn func(*store.UserAccessToken)) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	tok, ok := m.tokens[id]
	if !ok {
		t.Fatalf("token %q not found in mock store", id)
	}
	fn(tok)
}

func newMockUATStore() *mockUATStore {
	return &mockUATStore{tokens: make(map[string]*store.UserAccessToken)}
}

func (m *mockUATStore) CreateUserAccessToken(_ context.Context, token *store.UserAccessToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.tokens[token.ID]; exists {
		return store.ErrAlreadyExists
	}
	cp := *token
	m.tokens[token.ID] = &cp
	return nil
}

func (m *mockUATStore) GetUserAccessToken(_ context.Context, id string) (*store.UserAccessToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *t
	return &cp, nil
}

func (m *mockUATStore) GetUserAccessTokenByHash(_ context.Context, hash string) (*store.UserAccessToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tokens {
		if t.KeyHash == hash {
			cp := *t
			return &cp, nil
		}
	}
	return nil, store.ErrNotFound
}

func (m *mockUATStore) UpdateUserAccessTokenLastUsed(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[id]
	if !ok {
		return store.ErrNotFound
	}
	now := time.Now()
	t.LastUsed = &now
	return nil
}

func (m *mockUATStore) RevokeUserAccessToken(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[id]
	if !ok {
		return store.ErrNotFound
	}
	t.Revoked = true
	return nil
}

func (m *mockUATStore) DeleteUserAccessToken(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tokens[id]; !ok {
		return store.ErrNotFound
	}
	delete(m.tokens, id)
	return nil
}

func (m *mockUATStore) ListUserAccessTokens(_ context.Context, userID string) ([]store.UserAccessToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []store.UserAccessToken
	for _, t := range m.tokens {
		if t.UserID == userID {
			result = append(result, *t)
		}
	}
	return result, nil
}

func (m *mockUATStore) CountUserAccessTokens(_ context.Context, userID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, t := range m.tokens {
		if t.UserID == userID && !t.Revoked {
			count++
		}
	}
	return count, nil
}

func (m *mockUATStore) RevokeUserAccessTokensForUser(_ context.Context, userID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, t := range m.tokens {
		if t.UserID == userID && !t.Revoked {
			t.Revoked = true
			n++
		}
	}
	return n, nil
}

func (m *mockUATStore) RevokeUserAccessTokensForUserProject(_ context.Context, userID, projectID string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := []string{}
	for _, t := range m.tokens {
		if t.UserID == userID && t.ProjectID == projectID &&
			t.BoundaryKind == string(permissions.BoundaryKindProject) && !t.Revoked {
			t.Revoked = true
			ids = append(ids, t.ID)
		}
	}
	return ids, nil
}

func (m *mockUATStore) DeleteUserAccessTokensByProject(_ context.Context, projectID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for id, t := range m.tokens {
		if t.ProjectID == projectID {
			delete(m.tokens, id)
			count++
		}
	}
	return count, nil
}

func (m *mockUATStore) LockUserForTokens(_ context.Context, _ string) error {
	return nil
}

// newTestValidateService creates a minimal UAT service for ValidateToken tests.
func newTestValidateService() (*UserAccessTokenService, *mockUATStore, *mockUserStore) {
	tokenStore := newMockUATStore()
	userStore := &mockUserStore{
		users: map[string]*store.User{
			tid("user-1"): {ID: tid("user-1"), Email: "test@example.com", DisplayName: "Test User", Role: "member", Status: store.UserStatusActive},
		},
	}
	svc := &UserAccessTokenService{
		tokens:  tokenStore,
		users:   userStore,
		nowFunc: time.Now,
		logger:  slog.Default(),
	}
	return svc, tokenStore, userStore
}

// seedTestToken creates a real token (with proper hash) directly in the store.
type testTokenPair struct {
	plaintext string
	stored    *store.UserAccessToken
}

func seedTestToken(t *testing.T, tokenStore *mockUATStore, userID, projectID string, scopes []string) testTokenPair {
	t.Helper()

	randomBytes := make([]byte, UATRandomBytes)
	if _, err := rand.Read(randomBytes); err != nil {
		t.Fatalf("failed to generate random bytes: %v", err)
	}

	keyBody := base64.RawURLEncoding.EncodeToString(randomBytes)
	fullKey := store.UATPrefix + keyBody
	prefix := store.UATPrefix + keyBody[:UATPrefixLength]
	hash := sha256.Sum256([]byte(fullKey))
	hashStr := hex.EncodeToString(hash[:])

	future := time.Now().Add(90 * 24 * time.Hour)
	tok := &store.UserAccessToken{
		ID:           uuid.New().String(),
		UserID:       userID,
		Name:         "test-token",
		Prefix:       prefix,
		KeyHash:      hashStr,
		BoundaryKind: string(permissions.BoundaryKindProject),
		ProjectID:    projectID,
		Scopes:       scopes,
		ExpiresAt:    &future,
		Created:      time.Now(),
	}
	if err := tokenStore.CreateUserAccessToken(context.Background(), tok); err != nil {
		t.Fatalf("failed to seed token: %v", err)
	}
	return testTokenPair{plaintext: fullKey, stored: tok}
}

func TestValidateToken(t *testing.T) {
	svc, tokenStore, _ := newTestValidateService()
	ctx := context.Background()

	token := seedTestToken(t, tokenStore, tid("user-1"), tid("project-1"),
		[]string{"agent:attach", "agent:read"})

	t.Run("valid token", func(t *testing.T) {
		identity, err := svc.ValidateToken(ctx, token.plaintext)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if identity.ID() != tid("user-1") {
			t.Errorf("expected user ID 'user-1', got %q", identity.ID())
		}
		if identity.Boundary().ProjectID != tid("project-1") {
			t.Errorf("expected project 'project-1', got %q", identity.Boundary().ProjectID)
		}
		if identity.CredentialID() != token.stored.ID {
			t.Errorf("expected credential ID %q, got %q", token.stored.ID, identity.CredentialID())
		}
		if !identity.HasScope("agent:attach") {
			t.Error("expected identity to have scope agent:attach")
		}
		if identity.HasScope("agent:delete") {
			t.Error("expected identity NOT to have scope agent:delete")
		}
	})

	t.Run("invalid token", func(t *testing.T) {
		_, err := svc.ValidateToken(ctx, "scion_pat_invalid_token_value")
		if !errors.Is(err, ErrInvalidUAT) {
			t.Errorf("expected ErrInvalidUAT, got %v", err)
		}
	})

	t.Run("wrong prefix", func(t *testing.T) {
		_, err := svc.ValidateToken(ctx, "sk_live_something")
		if !errors.Is(err, ErrInvalidUATFormat) {
			t.Errorf("expected ErrInvalidUATFormat, got %v", err)
		}
	})

	t.Run("revoked token", func(t *testing.T) {
		revokedToken := seedTestToken(t, tokenStore, tid("user-1"), tid("project-1"),
			[]string{"agent:read"})
		tokenStore.mutate(t, revokedToken.stored.ID, func(tok *store.UserAccessToken) {
			tok.Revoked = true
		})
		_, err := svc.ValidateToken(ctx, revokedToken.plaintext)
		if !errors.Is(err, ErrUATRevoked) {
			t.Errorf("expected ErrUATRevoked, got %v", err)
		}
	})

	t.Run("expired token", func(t *testing.T) {
		expiredToken := seedTestToken(t, tokenStore, tid("user-1"), tid("project-1"),
			[]string{"agent:read"})
		past := time.Now().Add(-1 * time.Hour)
		tokenStore.mutate(t, expiredToken.stored.ID, func(tok *store.UserAccessToken) {
			tok.ExpiresAt = &past
		})
		_, err := svc.ValidateToken(ctx, expiredToken.plaintext)
		if !errors.Is(err, ErrUATExpired) {
			t.Errorf("expected ErrUATExpired, got %v", err)
		}
	})
}

// TestValidateToken_RejectsMalformedStoredBoundary pins that a stored row
// whose boundary_kind/project_id combination is invalid must never
// authenticate. Each case simulates a row a real database could never
// produce through CreateUserAccessToken's own ValidateBoundary call — the
// point is that ValidateToken denies it anyway, as a second, independent
// check at load, not just at write. An empty or malformed project ID is
// never coerced into a hub boundary.
func TestValidateToken_RejectsMalformedStoredBoundary(t *testing.T) {
	cases := []struct {
		name         string
		boundaryKind string
		projectID    string
	}{
		{"hub kind with a project id set", "hub", tid("mismatch-project")},
		{"empty kind", "", tid("mismatch-project")},
		{"unrecognized kind", "org", tid("mismatch-project")},
		{"project kind with an empty project id", "project", ""},
		{"project kind with the nil uuid as project id", "project", "00000000-0000-0000-0000-000000000000"},
		{"project kind with a non-uuid project id", "project", "not-a-uuid"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc, tokenStore, _ := newTestValidateService()
			token := seedTestToken(t, tokenStore, tid("user-1"), tid("mismatch-project"), []string{"agent:read"})

			// Overwrite the stored row directly: no production write path
			// (CreateUserAccessToken) can produce this shape, but a stored
			// row's own load-time validation must still catch it — belt and
			// suspenders, since a malformed row must never authenticate
			// regardless of how it came to exist.
			tokenStore.mutate(t, token.stored.ID, func(stored *store.UserAccessToken) {
				stored.BoundaryKind = c.boundaryKind
				stored.ProjectID = c.projectID
			})

			_, err := svc.ValidateToken(context.Background(), token.plaintext)
			if !errors.Is(err, ErrInvalidUAT) {
				t.Errorf("expected ErrInvalidUAT, got %v", err)
			}
			var rejection *UATRejection
			if !errors.As(err, &rejection) {
				t.Fatalf("expected a *UATRejection, got %T: %v", err, err)
			}
			if rejection.Reason != "invalid" {
				t.Errorf("expected reason %q, got %q", "invalid", rejection.Reason)
			}
			if !rejection.Found || rejection.TokenID != token.stored.ID {
				t.Errorf("expected Found=true and TokenID=%q (a matched, rejected record), got Found=%v TokenID=%q",
					token.stored.ID, rejection.Found, rejection.TokenID)
			}
		})
	}
}

// TestValidateToken_CarriesStoredBoundary pins that ValidateToken carries
// the stored row's boundary kind and project ID onto the ScopedUserIdentity,
// and that credentialContextForIdentity fills CredentialContext.Boundary
// from that identity, for both boundary kinds.
func TestValidateToken_CarriesStoredBoundary(t *testing.T) {
	projectID := tid("carried-project")
	cases := []struct {
		name           string
		boundaryKind   string
		projectID      string
		wantBoundary   TokenBoundary
		wantProjectID  string
		wantDecoration decorationBoundary
	}{
		{
			name:           "hub row",
			boundaryKind:   string(permissions.BoundaryKindHub),
			projectID:      "",
			wantBoundary:   TokenBoundary{Kind: BoundaryKindHub, ProjectID: ""},
			wantProjectID:  "",
			wantDecoration: decorationBoundary{Kind: "hub", ProjectID: ""},
		},
		{
			name:           "project row",
			boundaryKind:   string(permissions.BoundaryKindProject),
			projectID:      projectID,
			wantBoundary:   TokenBoundary{Kind: BoundaryKindProject, ProjectID: projectID},
			wantProjectID:  projectID,
			wantDecoration: decorationBoundary{Kind: "project", ProjectID: projectID},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc, tokenStore, _ := newTestValidateService()
			token := seedTestToken(t, tokenStore, tid("user-1"), projectID, []string{"agent:read"})
			tokenStore.mutate(t, token.stored.ID, func(stored *store.UserAccessToken) {
				stored.BoundaryKind = c.boundaryKind
				stored.ProjectID = c.projectID
			})

			identity, err := svc.ValidateToken(context.Background(), token.plaintext)
			if err != nil {
				t.Fatalf("ValidateToken: %v", err)
			}
			if got := identity.Boundary(); got != c.wantBoundary {
				t.Errorf("identity.Boundary() = %+v, want %+v", got, c.wantBoundary)
			}
			if got := identity.Boundary().ProjectID; got != c.wantProjectID {
				t.Errorf("identity.Boundary().ProjectID = %q, want %q", got, c.wantProjectID)
			}

			cc := credentialContextForIdentity(identity)
			if cc.Kind != CredentialKindUAT {
				t.Errorf("CredentialContext.Kind = %q, want %q", cc.Kind, CredentialKindUAT)
			}
			if cc.Boundary == nil {
				t.Fatalf("CredentialContext.Boundary is nil for a UAT identity")
			}
			if *cc.Boundary != c.wantBoundary {
				t.Errorf("CredentialContext.Boundary = %+v, want %+v", *cc.Boundary, c.wantBoundary)
			}
			if cc.ProjectID != c.wantProjectID {
				t.Errorf("CredentialContext.ProjectID = %q, want %q", cc.ProjectID, c.wantProjectID)
			}

			decoration := identity.Decoration()
			if decoration == nil {
				t.Fatalf("identity.Decoration() is nil for a UAT identity")
			}
			if decoration.Boundary != c.wantDecoration {
				t.Errorf("identity.Decoration().Boundary = %+v, want %+v", decoration.Boundary, c.wantDecoration)
			}
		})
	}
}

// TestCredentialContextForIdentity_BoundaryOnlyForUAT pins that
// CredentialContext.Boundary is nil for every identity that is not a
// non-nil UAT identity: each non-UAT arm of credentialContextForIdentity, a
// typed-nil *ScopedUserIdentity, and a nil Identity.
func TestCredentialContextForIdentity_BoundaryOnlyForUAT(t *testing.T) {
	var typedNilUAT *ScopedUserIdentity
	cases := []struct {
		name     string
		identity Identity
	}{
		{"nil identity", nil},
		{"typed-nil UAT identity", typedNilUAT},
		{"interactive user", &AuthenticatedUser{}},
		{"dev user", &DevUser{}},
		{"agent JWT identity", &agentIdentityWrapper{}},
		{"stored agent identity", &storedAgentIdentity{}},
		{"peer agent identity", &peerAgentIdentity{}},
		{"explain agent identity", &explainAgentIdentity{}},
		{"federated user", &FederatedUserIdentity{}},
		{"federated agent", &FederatedAgentIdentity{}},
		{"federated service", &FederatedServiceIdentity{}},
		{"broker", &brokerIdentityImpl{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if cc := credentialContextForIdentity(c.identity); cc.Boundary != nil {
				t.Errorf("CredentialContext.Boundary = %+v, want nil", *cc.Boundary)
			}
		})
	}
}

func TestExpandScopes(t *testing.T) {
	skillManageCount := len(permissions.UATManageScopesFor(permissions.ResourceSkill))
	templateManageCount := len(permissions.UATManageScopesFor(permissions.ResourceTemplate))
	harnessConfigManageCount := len(permissions.UATManageScopesFor(permissions.ResourceHarnessConfig))
	groupManageCount := len(permissions.UATManageScopesFor(permissions.ResourceGroup))

	tests := []struct {
		name     string
		input    []string
		expected int
	}{
		{"single scope", []string{"agent:read"}, 1},
		{"manage alias", []string{"agent:manage"}, len(store.UATManageScopes)},
		{"manage with extra", []string{"agent:manage", "project:read"}, len(store.UATManageScopes) + 1},
		{"dedup", []string{"agent:read", "agent:read"}, 1},
		{"manage dedup with explicit", []string{"agent:manage", "agent:read"}, len(store.UATManageScopes)},
		{"skill:manage alias", []string{"skill:manage"}, skillManageCount},
		{"template:manage alias", []string{"template:manage"}, templateManageCount},
		{"harness_config:manage alias", []string{"harness_config:manage"}, harnessConfigManageCount},
		{"group:manage alias", []string{"group:manage"}, groupManageCount},
		{"skill:manage with extra", []string{"skill:manage", "agent:read"}, skillManageCount + 1},
		{"skill:manage dedup with explicit", []string{"skill:manage", "skill:read"}, skillManageCount},
		{"multiple manage aliases", []string{"agent:manage", "skill:manage"}, len(store.UATManageScopes) + skillManageCount},
		{"group:manage with extra and dedup", []string{"group:manage", "group:read", "project:read"}, groupManageCount + 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := expandScopes(tc.input)
			if len(result) != tc.expected {
				t.Errorf("expected %d scopes, got %d: %v", tc.expected, len(result), result)
			}
		})
	}
}

func TestExpandScopes_ManageAliasesExpandToCorrectResource(t *testing.T) {
	for alias, resource := range permissions.UATManageAliases {
		t.Run(alias, func(t *testing.T) {
			result := expandScopes([]string{alias})
			if len(result) == 0 {
				t.Fatalf("%s expanded to zero scopes", alias)
			}
			prefix := resource + ":"
			for _, scope := range result {
				if !strings.HasPrefix(scope, prefix) {
					t.Errorf("%s expanded to non-%s scope %q", alias, resource, scope)
				}
			}
		})
	}
}

func TestScopedUserIdentity(t *testing.T) {
	base := NewAuthenticatedUser(tid("user-1"), "test@example.com", "Test", "member", "api")
	scoped := NewScopedUserIdentity(base, tid("project-1"), []string{"agent:attach", "agent:read"})

	if scoped.ID() != tid("user-1") {
		t.Errorf("expected ID 'user-1', got %q", scoped.ID())
	}
	if scoped.Email() != "test@example.com" {
		t.Errorf("expected email 'test@example.com', got %q", scoped.Email())
	}
	if scoped.Boundary().ProjectID != tid("project-1") {
		t.Errorf("expected project 'project-1', got %q", scoped.Boundary().ProjectID)
	}
	if !scoped.HasScope("agent:attach") {
		t.Error("expected HasScope('agent:attach') to be true")
	}
	if scoped.HasScope("agent:delete") {
		t.Error("expected HasScope('agent:delete') to be false")
	}
}

func TestIsUAT(t *testing.T) {
	if !IsUAT("scion_pat_abc123") {
		t.Error("expected IsUAT to return true for scion_pat_ prefix")
	}
	if IsUAT("sk_live_abc123") {
		t.Error("expected IsUAT to return false for sk_live_ prefix")
	}
	if IsUAT("Bearer something") {
		t.Error("expected IsUAT to return false for Bearer prefix")
	}
}

// newUATBearerCheckStore pairs proxyAuthStore (users) with mockUATStore (tokens)
// via hubstorefakes.HookStore so bearerStillValid can be unit-tested without SQLite.
func newUATBearerCheckStore(users *proxyAuthStore, tokens *mockUATStore) *hubstorefakes.HookStore {
	return &hubstorefakes.HookStore{
		Store:                users,
		OnGetUserAccessToken: tokens.GetUserAccessToken,
	}
}

// TestValidateToken_RejectsNonHumanAccountKinds verifies that all UAT
// validation paths (ValidateToken, UnifiedAuthMiddleware, and bearerStillValid)
// accept only human account kinds ("" or UserKindHuman) and refuse every
// non-human account kind, even when the user's email is an ordinary non-reserved
// address.
func TestValidateToken_RejectsNonHumanAccountKinds(t *testing.T) {
	cases := []struct {
		name      string
		kind      string
		wantAllow bool
	}{
		{"empty kind (default human)", "", true},
		{"explicit human kind", store.UserKindHuman, true},
		{"test_fixture kind", store.UserKindTestFixture, false},
		{"test_hub_admin kind", store.UserKindTestHubAdmin, false},
		{"test_super_admin kind", store.UserKindTestSuperAdmin, false},
		{"federated kind", store.UserKindFederated, false},
		{"unrecognized future kind", "future_non_human_kind", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			userID := tid("uat-kind-" + tc.name)
			projectID := tid("uat-kind-proj")
			email := "ordinary-user@example.com"
			if isReservedTestIdentityEmail(email) {
				t.Fatalf("test email %q must not be a reserved test identity email", email)
			}

			tokenStore := newMockUATStore()
			pStore := newProxyAuthStore()
			pStore.users[userID] = &store.User{
				ID:          userID,
				Email:       email,
				DisplayName: "Account",
				Role:        store.UserRoleMember,
				Status:      store.UserStatusActive,
				Kind:        tc.kind,
			}

			svc := &UserAccessTokenService{
				tokens:  tokenStore,
				users:   pStore,
				nowFunc: time.Now,
				logger:  slog.Default(),
			}
			tok := seedTestToken(t, tokenStore, userID, projectID, []string{"agent:read"})

			// 1. ValidateToken
			identity, err := svc.ValidateToken(ctx, tok.plaintext)
			if tc.wantAllow {
				if err != nil {
					t.Fatalf("ValidateToken unexpected error: %v", err)
				}
				if identity.ID() != userID {
					t.Fatalf("ValidateToken identity ID = %q, want %q", identity.ID(), userID)
				}
			} else {
				if !errors.Is(err, ErrInvalidUAT) {
					t.Fatalf("ValidateToken error = %v, want ErrInvalidUAT", err)
				}
				var rej *UATRejection
				if !errors.As(err, &rej) {
					t.Fatalf("ValidateToken error type = %T, want *UATRejection", err)
				}
				if rej.Reason != "non_human_account" {
					t.Errorf("UATRejection.Reason = %q, want %q", rej.Reason, "non_human_account")
				}
				if !rej.Found || rej.TokenID != tok.stored.ID {
					t.Errorf("UATRejection Found=%v TokenID=%q, want Found=true TokenID=%q",
						rej.Found, rej.TokenID, tok.stored.ID)
				}
			}

			// 2. UnifiedAuthMiddleware (auth.go tokenTypeUAT path)
			var logBuf bytes.Buffer
			mw := UnifiedAuthMiddleware(AuthConfig{
				UATSvc: svc,
				Logger: slog.New(slog.NewJSONHandler(&logBuf, nil)),
			})
			nextCalled := false
			handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
			req.Header.Set("Authorization", "Bearer "+tok.plaintext)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if tc.wantAllow {
				if rec.Code != http.StatusOK || !nextCalled {
					t.Fatalf("UnifiedAuthMiddleware status=%d nextCalled=%v, want 200 and nextCalled=true", rec.Code, nextCalled)
				}
			} else {
				if rec.Code != http.StatusUnauthorized || nextCalled {
					t.Fatalf("UnifiedAuthMiddleware status=%d nextCalled=%v, want 401 and nextCalled=false", rec.Code, nextCalled)
				}
				var logEntry map[string]any
				if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &logEntry); err != nil {
					t.Fatalf("expected structured rejection log, got %q (err: %v)", logBuf.String(), err)
				}
				if logEntry["msg"] != "credential rejected" {
					t.Errorf("log msg = %v, want %q", logEntry["msg"], "credential rejected")
				}
				if logEntry["reason"] != "non_human_account" {
					t.Errorf("log reason = %v, want %q", logEntry["reason"], "non_human_account")
				}
				if logEntry["credential.id"] != tok.stored.ID {
					t.Errorf("log credential.id = %v, want %q", logEntry["credential.id"], tok.stored.ID)
				}
			}

			// 3. bearerStillValid (live stream recheck path)
			srv := &Server{store: newUATBearerCheckStore(pStore, tokenStore)}
			authUser := NewAuthenticatedUser(userID, email, "Account", store.UserRoleMember, string(ClientTypeAPI))
			recheckCtx := contextWithCredentialContext(
				contextWithIdentity(ctx, authUser),
				CredentialContext{Kind: CredentialKindUAT, ID: tok.stored.ID},
			)
			if got := srv.bearerStillValid(recheckCtx); got != tc.wantAllow {
				t.Errorf("bearerStillValid() = %v, want %v", got, tc.wantAllow)
			}
		})
	}
}

// TestAccountKindConsistency_SessionAndUATValidation pins that web session
// validation (WebServer.proxyAuthMiddleware) and every UAT validation path
// (ValidateToken, UnifiedAuthMiddleware, bearerStillValid) make the exact same
// allow/refuse decision for every account kind, so a future change cannot make
// them diverge again.
func TestAccountKindConsistency_SessionAndUATValidation(t *testing.T) {
	kinds := []struct {
		name      string
		kind      string
		wantAllow bool
	}{
		{"empty", "", true},
		{"human", store.UserKindHuman, true},
		{"test_fixture", store.UserKindTestFixture, false},
		{"test_hub_admin", store.UserKindTestHubAdmin, false},
		{"test_super_admin", store.UserKindTestSuperAdmin, false},
		{"federated", store.UserKindFederated, false},
		{"unknown", "unknown_account_kind", false},
	}

	for _, tc := range kinds {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			userID := tid("parity-" + tc.name)
			projectID := tid("parity-proj")
			email := "parity-" + tc.name + "@example.com"

			pStore := newProxyAuthStore()
			pStore.users[userID] = &store.User{
				ID:          userID,
				Email:       email,
				DisplayName: "Parity User",
				Role:        store.UserRoleMember,
				Status:      store.UserStatusActive,
				Kind:        tc.kind,
			}

			// Session validation path (web.go proxyAuthMiddleware)
			ws := newTestWebServer(t, WebServerConfig{
				AuthMode: "proxy",
				ProxyAuthenticator: &mockProxyAuthenticator{
					err: errors.New("no proxy assertion expected for existing session"),
				},
			})
			ws.SetStore(pStore)

			sessRec := httptest.NewRecorder()
			sessReq := httptest.NewRequest(http.MethodGet, "/", nil)
			session, err := ws.sessionStore.New(sessReq, webSessionName)
			if err != nil {
				t.Fatalf("new session: %v", err)
			}
			session.Values[sessKeyUserID] = userID
			session.Values[sessKeyUserEmail] = email
			session.Values[sessKeyUserRole] = store.UserRoleMember
			if err := session.Save(sessReq, sessRec); err != nil {
				t.Fatalf("save session: %v", err)
			}

			sessionAllowed := false
			webReq := httptest.NewRequest(http.MethodGet, "/projects", nil)
			for _, c := range sessRec.Result().Cookies() {
				webReq.AddCookie(c)
			}
			webRec := httptest.NewRecorder()
			ws.proxyAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if getWebSessionUser(r.Context()) != nil {
					sessionAllowed = true
				}
				w.WriteHeader(http.StatusOK)
			})).ServeHTTP(webRec, webReq)

			// UAT validation paths
			tokenStore := newMockUATStore()
			tok := seedTestToken(t, tokenStore, userID, projectID, []string{"agent:read"})
			svc := &UserAccessTokenService{
				tokens:  tokenStore,
				users:   pStore,
				nowFunc: time.Now,
				logger:  slog.Default(),
			}

			_, validateErr := svc.ValidateToken(ctx, tok.plaintext)
			validateAllowed := validateErr == nil

			mwAllowed := false
			mwReq := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
			mwReq.Header.Set("Authorization", "Bearer "+tok.plaintext)
			mwRec := httptest.NewRecorder()
			UnifiedAuthMiddleware(AuthConfig{UATSvc: svc})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mwAllowed = true
				w.WriteHeader(http.StatusOK)
			})).ServeHTTP(mwRec, mwReq)

			srv := &Server{store: newUATBearerCheckStore(pStore, tokenStore)}
			authUser := NewAuthenticatedUser(userID, email, "Parity User", store.UserRoleMember, string(ClientTypeAPI))
			recheckCtx := contextWithCredentialContext(
				contextWithIdentity(ctx, authUser),
				CredentialContext{Kind: CredentialKindUAT, ID: tok.stored.ID},
			)
			recheckAllowed := srv.bearerStillValid(recheckCtx)

			if sessionAllowed != tc.wantAllow {
				t.Errorf("session validation allowed=%v (status=%d), want %v", sessionAllowed, webRec.Code, tc.wantAllow)
			}
			if validateAllowed != sessionAllowed {
				t.Errorf("ValidateToken allowed=%v diverged from session validation allowed=%v", validateAllowed, sessionAllowed)
			}
			if mwAllowed != sessionAllowed {
				t.Errorf("UnifiedAuthMiddleware allowed=%v diverged from session validation allowed=%v", mwAllowed, sessionAllowed)
			}
			if recheckAllowed != sessionAllowed {
				t.Errorf("bearerStillValid allowed=%v diverged from session validation allowed=%v", recheckAllowed, sessionAllowed)
			}
		})
	}
}

func TestValidateToken_SubDayExpiryAndBearerRecheck(t *testing.T) {
	ctx := context.Background()
	userID := tid("user-1")
	projectID := tid("project-1")

	presets := []struct {
		name     string
		duration time.Duration
	}{
		{"10m", 10 * time.Minute},
		{"1h", time.Hour},
		{"1d", 24 * time.Hour},
	}

	for _, tc := range presets {
		t.Run(tc.name, func(t *testing.T) {
			svc, tokenStore, _ := newTestValidateService()
			baseTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
			currentTime := baseTime
			svc.nowFunc = func() time.Time { return currentTime }

			tok := seedTestToken(t, tokenStore, userID, projectID, []string{"agent:read"})
			exp := baseTime.Add(tc.duration)
			tokenStore.mutate(t, tok.stored.ID, func(stored *store.UserAccessToken) {
				stored.ExpiresAt = &exp
			})

			// Valid just before expiry.
			currentTime = exp.Add(-time.Second)
			identity, err := svc.ValidateToken(ctx, tok.plaintext)
			if err != nil {
				t.Fatalf("ValidateToken before expiry (%s) failed: %v", tc.name, err)
			}
			if identity.CredentialID() != tok.stored.ID {
				t.Errorf("CredentialID = %q, want %q", identity.CredentialID(), tok.stored.ID)
			}

			// Rejected at exact expiry timestamp.
			currentTime = exp
			_, err = svc.ValidateToken(ctx, tok.plaintext)
			if !errors.Is(err, ErrUATExpired) {
				t.Fatalf("ValidateToken at exact expiry (%s) = %v, want ErrUATExpired", tc.name, err)
			}
			var rej *UATRejection
			if !errors.As(err, &rej) || rej.Reason != "expired" || !rej.Found || rej.TokenID != tok.stored.ID {
				t.Errorf("unexpected rejection at exact expiry: %+v", rej)
			}

			// Rejected immediately after expiry.
			currentTime = exp.Add(time.Second)
			_, err = svc.ValidateToken(ctx, tok.plaintext)
			if !errors.Is(err, ErrUATExpired) {
				t.Fatalf("ValidateToken after expiry (%s) = %v, want ErrUATExpired", tc.name, err)
			}
		})
	}

	t.Run("bearerStillValid enforces short-lived expiry", func(t *testing.T) {
		tokenStore := newMockUATStore()
		pStore := newProxyAuthStore()
		pStore.users[userID] = &store.User{
			ID:          userID,
			Email:       "short-lived@example.com",
			DisplayName: "Short Lived",
			Role:        store.UserRoleMember,
			Status:      store.UserStatusActive,
			Kind:        store.UserKindHuman,
		}
		tok := seedTestToken(t, tokenStore, userID, projectID, []string{"agent:read"})
		srv := &Server{store: newUATBearerCheckStore(pStore, tokenStore)}
		authUser := NewAuthenticatedUser(userID, "short-lived@example.com", "Short Lived", store.UserRoleMember, string(ClientTypeAPI))
		recheckCtx := contextWithCredentialContext(
			contextWithIdentity(ctx, authUser),
			CredentialContext{Kind: CredentialKindUAT, ID: tok.stored.ID},
		)

		liveExp := time.Now().Add(10 * time.Minute)
		tokenStore.mutate(t, tok.stored.ID, func(stored *store.UserAccessToken) {
			stored.ExpiresAt = &liveExp
		})
		if !srv.bearerStillValid(recheckCtx) {
			t.Fatal("bearerStillValid returned false for live 10m token")
		}

		expiredExp := time.Now().Add(-time.Second)
		tokenStore.mutate(t, tok.stored.ID, func(stored *store.UserAccessToken) {
			stored.ExpiresAt = &expiredExp
		})
		if srv.bearerStillValid(recheckCtx) {
			t.Fatal("bearerStillValid returned true for expired short-lived token")
		}
	})
}
