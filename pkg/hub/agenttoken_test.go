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
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func signUnitAgentToken(t *testing.T, svc *AgentTokenService, agentID, projectID string, scopes []AgentTokenScope, ancestry []string) string {
	t.Helper()
	tok, _, err := svc.SignAgentToken(AgentTokenGrant{
		AgentID:   agentID,
		ProjectID: projectID,
		Scopes:    scopes,
		Ancestry:  ancestry,
	}, "")
	require.NoError(t, err)
	return tok
}

func TestAgentTokenService_GenerateAndValidate(t *testing.T) {
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey:    make([]byte, 32),
		TokenDuration: time.Hour,
	})
	require.NoError(t, err)

	// Generate a token
	token := signUnitAgentToken(t, service, "agent-123", "project-456", []AgentTokenScope{ScopeAgentStatusUpdate}, nil)
	assert.NotEmpty(t, token)

	// Validate the token
	claims, err := service.ValidateAgentToken(token)
	require.NoError(t, err)
	assert.Equal(t, "agent-123", claims.Subject)
	assert.Equal(t, "project-456", claims.ProjectID)
	assert.Contains(t, claims.Scopes, ScopeAgentStatusUpdate)
	assert.Equal(t, AgentTokenIssuer, claims.Issuer)
}

// TestAgentTokenService_ScopeSchemaStampedOnEveryToken pins ptone/scion#2339's
// compatibility metadata: every token this service mints or re-mints (a
// refresh is just another call to SignAgentToken with the agent's
// current role scopes) carries the current scope schema on the wire. It also
// pins that AgentRoleFull's scope bundle carries both the agent-create and
// the service-account-assign agent scopes, so a role=full agent keeps both
// permissions once its token is next minted or refreshed.
func TestAgentTokenService_ScopeSchemaStampedOnEveryToken(t *testing.T) {
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey:    make([]byte, 32),
		TokenDuration: time.Hour,
	})
	require.NoError(t, err)

	token := signUnitAgentToken(t, service, "agent-full", "project-456", ScopesForRole(AgentRoleFull), nil)

	claims, err := service.ValidateAgentToken(token)
	require.NoError(t, err)
	assert.Equal(t, CurrentAgentScopeSchema, claims.ScopeSchema,
		"a freshly (re)generated token must carry the current scope schema")
	assert.Contains(t, claims.Scopes, ScopeAgentCreate)
	assert.Contains(t, claims.Scopes, ScopeAgentSAAssign)
}

// TestAgentTokenService_ValidateAgentToken_LegacyRoundTrip pins the
// wire-level discriminator: ValidateAgentToken reads a verified token that
// carries no scope_schema claim as a legacy pre-split token, and a verified
// token stamped with the current schema as not legacy. SignAgentToken is
// the only production minter and always stamps the current schema, so the
// "no claim" case is constructed directly here, using the service's own
// signer instead of SignAgentToken, to simulate a genuine token signed
// before AgentTokenClaims.ScopeSchema existed.
func TestAgentTokenService_ValidateAgentToken_LegacyRoundTrip(t *testing.T) {
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey:    make([]byte, 32),
		TokenDuration: time.Hour,
	})
	require.NoError(t, err)

	now := time.Now()
	legacyClaims := AgentTokenClaims{
		Claims: jwt.Claims{
			ID:        "jti-legacy-roundtrip",
			Issuer:    AgentTokenIssuer,
			Subject:   "legacy-agent",
			Audience:  jwt.Audience{AgentTokenAudience},
			IssuedAt:  jwt.NewNumericDate(now),
			Expiry:    jwt.NewNumericDate(now.Add(time.Hour)),
			NotBefore: jwt.NewNumericDate(now),
		},
		ProjectID: "proj-legacy",
		Scopes:    []AgentTokenScope{ScopeAgentCreate},
		// ScopeSchema is deliberately left unset (its zero value, omitted
		// from the wire via omitempty), simulating a token signed before
		// this field existed.
	}
	legacyToken, err := jwt.Signed(service.signer).Claims(legacyClaims).Serialize()
	require.NoError(t, err)

	legacyParsed, err := service.ValidateAgentToken(legacyToken)
	require.NoError(t, err)
	assert.True(t, isLegacyPreSplitAgentJWT(&agentIdentityWrapper{legacyParsed}),
		"a verified token with no scope_schema claim must read as a legacy pre-split token")

	currentToken := signUnitAgentToken(t, service, "current-agent", "proj-current", []AgentTokenScope{ScopeAgentCreate}, nil)
	currentParsed, err := service.ValidateAgentToken(currentToken)
	require.NoError(t, err)
	assert.False(t, isLegacyPreSplitAgentJWT(&agentIdentityWrapper{currentParsed}),
		"a freshly minted token must never read as a legacy pre-split token")
}

// TestAgentTokenService_ValidateAgentToken_UnknownScopeSchemaIsNotLegacy pins
// the non-widening direction for a scope_schema value this package does not
// recognize: only a MISSING claim (ScopeSchema's Go zero value after a
// verified parse) reads as legacy. A PRESENT but unknown value — a schema
// from a future split (CurrentAgentScopeSchema+1) or a malformed one (-1) —
// must not, since treating an unrecognized marker as legacy would resolve
// the ambiguity in the direction that regrants project:agent:sa_assign,
// which is exactly the widening the compatibility rule forbids.
func TestAgentTokenService_ValidateAgentToken_UnknownScopeSchemaIsNotLegacy(t *testing.T) {
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey:    make([]byte, 32),
		TokenDuration: time.Hour,
	})
	require.NoError(t, err)

	for _, schema := range []int{CurrentAgentScopeSchema + 1, -1} {
		t.Run(fmt.Sprintf("scope_schema=%d", schema), func(t *testing.T) {
			now := time.Now()
			claims := AgentTokenClaims{
				Claims: jwt.Claims{
					ID:        "jti-unknown-schema",
					Issuer:    AgentTokenIssuer,
					Subject:   "unknown-schema-agent",
					Audience:  jwt.Audience{AgentTokenAudience},
					IssuedAt:  jwt.NewNumericDate(now),
					Expiry:    jwt.NewNumericDate(now.Add(time.Hour)),
					NotBefore: jwt.NewNumericDate(now),
				},
				ProjectID:   "proj-unknown-schema",
				Scopes:      []AgentTokenScope{ScopeAgentCreate},
				ScopeSchema: schema,
			}
			token, err := jwt.Signed(service.signer).Claims(claims).Serialize()
			require.NoError(t, err)

			parsed, err := service.ValidateAgentToken(token)
			require.NoError(t, err)

			identity := &agentIdentityWrapper{parsed}
			assert.False(t, isLegacyPreSplitAgentJWT(identity),
				"a present, unrecognized scope_schema value must not read as legacy")
			assert.Equal(t, []AgentTokenScope{ScopeAgentCreate}, effectiveAgentScopes(identity),
				"an unrecognized scope_schema must not regain project:agent:sa_assign")
		})
	}
}

func TestAgentTokenService_DefaultScopes(t *testing.T) {
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey: make([]byte, 32),
	})
	require.NoError(t, err)

	// Generate a token with no scopes specified
	token := signUnitAgentToken(t, service, "agent-123", "project-456", nil, nil)

	// Validate the token has default scope
	claims, err := service.ValidateAgentToken(token)
	require.NoError(t, err)
	assert.Contains(t, claims.Scopes, ScopeAgentStatusUpdate)
}

func TestAgentTokenService_ExpiredToken(t *testing.T) {
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey:    make([]byte, 32),
		TokenDuration: -time.Hour, // Already expired
	})
	require.NoError(t, err)

	// Generate an expired token
	token := signUnitAgentToken(t, service, "agent-123", "project-456", nil, nil)

	// Validation should fail
	_, err = service.ValidateAgentToken(token)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "token validation failed")
}

func TestAgentTokenService_InvalidSignature(t *testing.T) {
	service1, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32},
	})
	require.NoError(t, err)

	service2, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey: []byte{32, 31, 30, 29, 28, 27, 26, 25, 24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1},
	})
	require.NoError(t, err)

	// Generate with service1
	token := signUnitAgentToken(t, service1, "agent-123", "project-456", nil, nil)

	// Validate with service2 should fail
	_, err = service2.ValidateAgentToken(token)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to verify token")
}

func TestAgentTokenClaims_HasScope(t *testing.T) {
	claims := &AgentTokenClaims{
		Scopes: []AgentTokenScope{ScopeAgentStatusUpdate, ScopeAgentLogAppend},
	}

	assert.True(t, claims.HasScope(ScopeAgentStatusUpdate))
	assert.True(t, claims.HasScope(ScopeAgentLogAppend))
	assert.False(t, claims.HasScope(ScopeProjectSecretRead))
}

func TestAgentTokenService_AgentCreateAndLifecycleScopes(t *testing.T) {
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey:    make([]byte, 32),
		TokenDuration: time.Hour,
	})
	require.NoError(t, err)

	// Generate a token with agent create and lifecycle scopes
	token := signUnitAgentToken(t, service, "agent-sub", tid("project-parent"), []AgentTokenScope{
		ScopeAgentStatusUpdate,
		ScopeAgentCreate,
		ScopeAgentLifecycle,
	}, nil)
	assert.NotEmpty(t, token)

	// Validate the token
	claims, err := service.ValidateAgentToken(token)
	require.NoError(t, err)
	assert.Equal(t, "agent-sub", claims.Subject)
	assert.Equal(t, tid("project-parent"), claims.ProjectID)
	assert.True(t, claims.HasScope(ScopeAgentStatusUpdate))
	assert.True(t, claims.HasScope(ScopeAgentCreate))
	assert.True(t, claims.HasScope(ScopeAgentLifecycle))
	assert.False(t, claims.HasScope(ScopeProjectSecretRead))
}

func TestAgentTokenService_RandomKeyGeneration(t *testing.T) {
	// When no signing key is provided, a random one should be generated
	service, err := NewAgentTokenService(AgentTokenConfig{})
	require.NoError(t, err)
	assert.NotNil(t, service)

	// Generate and validate should work
	token := signUnitAgentToken(t, service, "agent-123", "project-456", nil, nil)

	claims, err := service.ValidateAgentToken(token)
	require.NoError(t, err)
	assert.Equal(t, "agent-123", claims.Subject)
}

func TestGetAgentFromContext(t *testing.T) {
	t.Run("no agent in context", func(t *testing.T) {
		ctx := context.Background()
		claims := GetAgentFromContext(ctx)
		assert.Nil(t, claims)
	})

	t.Run("agent in context", func(t *testing.T) {
		claims := &AgentTokenClaims{
			ProjectID: "project-123",
		}
		ctx := context.WithValue(context.Background(), agentContextKey{}, claims)
		retrieved := GetAgentFromContext(ctx)
		assert.Equal(t, claims, retrieved)
	})
}

func TestHasScopePrefix(t *testing.T) {
	claims := &AgentTokenClaims{
		Scopes: []AgentTokenScope{
			ScopeAgentStatusUpdate,
			GCPTokenScopeForSA("sa-uuid-123"),
		},
	}

	t.Run("matching prefix", func(t *testing.T) {
		assert.True(t, claims.HasScopePrefix(ScopeGCPTokenPrefix))
	})

	t.Run("non-matching prefix", func(t *testing.T) {
		assert.False(t, claims.HasScopePrefix("project:gcp:wrong:"))
	})

	t.Run("exact scope match", func(t *testing.T) {
		assert.True(t, claims.HasScope(GCPTokenScopeForSA("sa-uuid-123")))
	})

	t.Run("wrong SA ID", func(t *testing.T) {
		assert.False(t, claims.HasScope(GCPTokenScopeForSA("sa-uuid-456")))
	})
}

func TestGCPTokenScopeForSA(t *testing.T) {
	scope := GCPTokenScopeForSA("my-sa-id")
	assert.Equal(t, AgentTokenScope("project:gcp:token:my-sa-id"), scope)
}

func TestGCPTokenScope_InToken(t *testing.T) {
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey:    make([]byte, 32),
		TokenDuration: time.Hour,
	})
	require.NoError(t, err)

	saID := "test-sa-uuid"
	gcpScope := GCPTokenScopeForSA(saID)
	scopes := []AgentTokenScope{ScopeAgentStatusUpdate, gcpScope}

	token := signUnitAgentToken(t, service, tid("agent-1"), tid("project-1"), scopes, nil)

	claims, err := service.ValidateAgentToken(token)
	require.NoError(t, err)

	assert.True(t, claims.HasScope(gcpScope))
	assert.True(t, claims.HasScopePrefix(ScopeGCPTokenPrefix))
	assert.False(t, claims.HasScope(GCPTokenScopeForSA("other-sa-uuid")))
}

func TestAgentTokenService_IdentityClaimParityAndOmitempty(t *testing.T) {
	signingKey := make([]byte, 32)
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey:    signingKey,
		TokenDuration: time.Hour,
	})
	require.NoError(t, err)

	parseRawClaims := func(t *testing.T, tok string) map[string]any {
		t.Helper()
		parsed, err := jwt.ParseSigned(tok, []jose.SignatureAlgorithm{jose.HS256})
		require.NoError(t, err)
		var raw map[string]any
		require.NoError(t, parsed.Claims(signingKey, &raw))
		return raw
	}

	t.Run("full identity claims present", func(t *testing.T) {
		tok, _, err := service.SignAgentToken(AgentTokenGrant{
			AgentID:   "agent-uuid-1",
			ProjectID: "project-uuid-1",
			AgentName: "worker-slug",
			Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate, ScopeIdentityToken},
			Ancestry:  []string{"user-root", "agent-parent"},
			Template:  "deployer",
			Role:      "baseline",
			Broker:    "broker-uuid-1",
		}, "run-uuid-1")
		require.NoError(t, err)

		claims, err := service.ValidateAgentToken(tok)
		require.NoError(t, err)
		assert.Equal(t, "agent-uuid-1", claims.Subject)
		assert.Equal(t, "project-uuid-1", claims.ProjectID)
		assert.Equal(t, "worker-slug", claims.AgentName)
		assert.Equal(t, []string{"user-root", "agent-parent"}, claims.Ancestry)
		assert.Equal(t, "user-root", claims.RootUser)
		assert.Equal(t, "agent", claims.TokenKind)
		assert.Equal(t, CurrentAgentScopeSchema, claims.ScopeSchema)
		assert.Equal(t, "run-uuid-1", claims.RunID)
		assert.Equal(t, "deployer", claims.Template)
		assert.Equal(t, "baseline", claims.Role)
		assert.Equal(t, "broker-uuid-1", claims.Broker)

		raw := parseRawClaims(t, tok)
		assert.Equal(t, "project-uuid-1", raw["project_id"])
		assert.Equal(t, "worker-slug", raw["agent_name"])
		assert.Equal(t, "user-root", raw["root_user"])
		assert.Equal(t, "agent", raw["scion_token_kind"])
		assert.Equal(t, "run-uuid-1", raw["run_id"])
		assert.Equal(t, "deployer", raw["template"])
		assert.Equal(t, "baseline", raw["role"])
		assert.Equal(t, "broker-uuid-1", raw["broker"])
		assert.Contains(t, raw, "scopes")
		assert.Equal(t, float64(CurrentAgentScopeSchema), raw["scope_schema"])
	})

	t.Run("empty optional claims omitted on wire", func(t *testing.T) {
		tok, _, err := service.SignAgentToken(AgentTokenGrant{
			AgentID:   "agent-uuid-2",
			ProjectID: "project-uuid-2",
			Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
		}, "")
		require.NoError(t, err)

		claims, err := service.ValidateAgentToken(tok)
		require.NoError(t, err)
		assert.Equal(t, "agent", claims.TokenKind)
		assert.Empty(t, claims.AgentName)
		assert.Empty(t, claims.Ancestry)
		assert.Empty(t, claims.RootUser)
		assert.Empty(t, claims.RunID)
		assert.Empty(t, claims.Template)
		assert.Empty(t, claims.Role)
		assert.Empty(t, claims.Broker)

		raw := parseRawClaims(t, tok)
		assert.Equal(t, "agent", raw["scion_token_kind"])
		for _, omitted := range []string{"agent_name", "ancestry", "root_user", "run_id", "template", "role", "broker"} {
			assert.NotContains(t, raw, omitted, "empty %s must be omitted from wire JSON", omitted)
		}
	})
}

func TestAgentTokenService_ValidateLegacyTokenWithoutParityClaims(t *testing.T) {
	service, err := NewAgentTokenService(AgentTokenConfig{
		SigningKey:    make([]byte, 32),
		TokenDuration: time.Hour,
	})
	require.NoError(t, err)

	now := time.Now()
	// Simulate an in-flight Hub Agent JWT minted before the parity claims existed.
	legacyWire := map[string]any{
		"iss":          AgentTokenIssuer,
		"sub":          "legacy-agent-uuid",
		"aud":          []string{AgentTokenAudience},
		"iat":          now.Unix(),
		"exp":          now.Add(time.Hour).Unix(),
		"nbf":          now.Unix(),
		"jti":          "jti-legacy-parity",
		"project_id":   "proj-legacy",
		"scopes":       []string{string(ScopeAgentStatusUpdate)},
		"ancestry":     []string{"user-legacy"},
		"scope_schema": CurrentAgentScopeSchema,
	}
	tok, err := jwt.Signed(service.signer).Claims(legacyWire).Serialize()
	require.NoError(t, err)

	claims, err := service.ValidateAgentToken(tok)
	require.NoError(t, err)
	assert.Equal(t, "legacy-agent-uuid", claims.Subject)
	assert.Equal(t, "proj-legacy", claims.ProjectID)
	assert.Equal(t, []string{"user-legacy"}, claims.Ancestry)
	assert.Empty(t, claims.AgentName)
	assert.Empty(t, claims.RootUser)
	assert.Empty(t, claims.TokenKind)
	assert.Empty(t, claims.RunID)
	assert.Empty(t, claims.Template)
	assert.Empty(t, claims.Role)
	assert.Empty(t, claims.Broker)
	assert.False(t, isLegacyPreSplitAgentJWT(&agentIdentityWrapper{claims}))
}
