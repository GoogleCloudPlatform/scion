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
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	// UserTokenIssuer is the issuer claim for user tokens.
	UserTokenIssuer = "scion-hub"
	// UserTokenAudience is the audience claim for user tokens.
	UserTokenAudience = "scion-hub-api"
	// TestLoginAudience is the audience claim for test-login challenge tokens.
	// It is distinct from UserTokenAudience so a test-login token cannot be
	// used as a regular access token and vice versa.
	TestLoginAudience = "scion-test-login"
	// DefaultAccessTokenDuration is the default validity for access tokens.
	DefaultAccessTokenDuration = 15 * time.Minute
	// DefaultCLIAccessTokenDuration is the longer validity for CLI access tokens.
	DefaultCLIAccessTokenDuration = 30 * 24 * time.Hour // 30 days
	// DefaultRefreshTokenDuration is the default validity for refresh tokens.
	DefaultRefreshTokenDuration = 7 * 24 * time.Hour // 7 days
	// DefaultTestLoginTokenDuration is the default validity for test-login
	// challenge tokens. Kept short because these are single-use-ish tokens
	// minted immediately before calling the test-login endpoint.
	DefaultTestLoginTokenDuration = 5 * time.Minute
)

// UserTokenType represents the type of user token.
type UserTokenType string

const (
	// TokenTypeAccess is a short-lived access token.
	TokenTypeAccess UserTokenType = "access"
	// TokenTypeRefresh is a longer-lived refresh token.
	TokenTypeRefresh UserTokenType = "refresh"
	// TokenTypeCLI is a long-lived CLI token.
	TokenTypeCLI UserTokenType = "cli"
)

// isBearerTokenType reports whether t is permitted for bearer authentication.
// Only access and CLI tokens may authenticate bearer requests; refresh tokens
// and any other or empty type are refused.
func isBearerTokenType(t UserTokenType) bool {
	return t == TokenTypeAccess || t == TokenTypeCLI
}

// ClientType represents the type of client.
type ClientType string

const (
	// ClientTypeWeb represents a web browser client.
	ClientTypeWeb ClientType = "web"
	// ClientTypeCLI represents a CLI client.
	ClientTypeCLI ClientType = "cli"
	// ClientTypeAPI represents a programmatic API client.
	ClientTypeAPI ClientType = "api"
)

// UserTokenClaims represents the custom claims in a user JWT.
type UserTokenClaims struct {
	jwt.Claims
	UserID      string        `json:"uid"`
	Email       string        `json:"email"`
	DisplayName string        `json:"name,omitempty"`
	Role        string        `json:"role"`
	TokenType   UserTokenType `json:"type"`
	ClientType  ClientType    `json:"client"`
	// SessionGeneration is the user's session generation at the time the
	// credential behind this token was established. Validation compares it
	// with the users row (see sessionGenerationRefusal). A token without the
	// claim decodes to 0.
	SessionGeneration int64 `json:"sg"`
	// ViewAsMember marks a web-session token whose session has hub-level
	// admin grants dropped (ptone/scion#8648). Only ClientTypeWeb tokens
	// may carry it. It only ever removes authority.
	ViewAsMember bool `json:"vam,omitempty"`
	// LoginIdentityID, LoginEmail, LoginHostedDomain, and AuthTime record the
	// specific external_identities binding and interactive authentication time
	// that established this session (ptone/scion#12661). Preserved verbatim
	// across token refreshes and session re-mints.
	LoginIdentityID   string `json:"lid,omitempty"`
	LoginEmail        string `json:"lemail,omitempty"`
	LoginHostedDomain string `json:"lhd,omitempty"`
	AuthTime          int64  `json:"auth_time,omitempty"`
}

// UserTokenSubject holds the subject identity and session attributes carried
// in a minted hub user JWT. Passing a struct ensures every mint call site
// explicitly sets or preserves ViewAsMember and login-identity metadata.
type UserTokenSubject struct {
	UserID            string
	Email             string
	DisplayName       string
	Role              string
	SessionGeneration int64
	ClientType        ClientType
	ViewAsMember      bool
	LoginIdentityID   string
	LoginEmail        string
	LoginHostedDomain string
	AuthTime          int64
}

// UserTokenConfig holds configuration for user token generation.
type UserTokenConfig struct {
	// SigningKey is the secret key used for HS256 signing.
	// In production, use RS256 with a proper key pair.
	SigningKey []byte
	// AccessTokenDuration is how long access tokens remain valid.
	AccessTokenDuration time.Duration
	// CLIAccessTokenDuration is how long CLI access tokens remain valid.
	CLIAccessTokenDuration time.Duration
	// RefreshTokenDuration is how long refresh tokens remain valid.
	RefreshTokenDuration time.Duration
}

// UserTokenService handles user token generation and validation.
type UserTokenService struct {
	config UserTokenConfig
	signer jose.Signer
	// ring, when set, replaces config.SigningKey and signer: a keyring
	// file's signing ring signs and verifies (ptone/scion#1530 Phase 3).
	ring *ringJWTKeys
	// now is the token clock (nil: time.Now).
	now func() time.Time
}

// newRingUserTokenService returns a user token service that signs and
// verifies with the signing ring's user JWT purpose (access, refresh, CLI
// and test-login tokens). cfg.SigningKey must be empty (an explicit key is
// refused with a keyring file). now is the clock of token times and ring
// deadlines (nil: time.Now).
func newRingUserTokenService(ring *keyring.SigningRing, cfg UserTokenConfig, now func() time.Time) (*UserTokenService, error) {
	if len(cfg.SigningKey) > 0 {
		return nil, errors.New("an explicit user token signing key cannot be combined with a keyring file")
	}
	applyUserTokenDurationDefaults(&cfg)
	keys := &ringJWTKeys{ring: ring, purpose: userJWTPurpose,
		newSigner: func(key jose.SigningKey, opts *jose.SignerOptions) (jose.Signer, error) {
			return jose.NewSigner(key, opts)
		}}
	return &UserTokenService{config: cfg, ring: keys, now: now}, nil
}

// applyUserTokenDurationDefaults fills the zero token durations.
func applyUserTokenDurationDefaults(cfg *UserTokenConfig) {
	if cfg.AccessTokenDuration == 0 {
		cfg.AccessTokenDuration = DefaultAccessTokenDuration
	}
	if cfg.CLIAccessTokenDuration == 0 {
		cfg.CLIAccessTokenDuration = DefaultCLIAccessTokenDuration
	}
	if cfg.RefreshTokenDuration == 0 {
		cfg.RefreshTokenDuration = DefaultRefreshTokenDuration
	}
}

// clock returns the service's current time.
func (s *UserTokenService) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// signClaims serializes claims under the service's signing key.
func (s *UserTokenService) signClaims(claims any, now time.Time) (string, error) {
	if s.ring != nil {
		return s.ring.sign(claims, now)
	}
	return jwt.Signed(s.signer).Claims(claims).Serialize()
}

// verifyClaims checks tok's signature and decodes its claims into dst.
// Without a ring (legacy mode) the token's key ID must be absent or
// "legacy" (checkLegacyJWTKeyID).
func (s *UserTokenService) verifyClaims(tok *jwt.JSONWebToken, now time.Time, dst any) error {
	if s.ring != nil {
		return s.ring.verify(tok, now, dst)
	}
	if err := checkLegacyJWTKeyID(tok); err != nil {
		return err
	}
	return tok.Claims(s.config.SigningKey, dst)
}

// NewUserTokenService creates a new user token service.
// If signingKey is empty, a random key is generated (suitable for development).
func NewUserTokenService(config UserTokenConfig) (*UserTokenService, error) {
	if len(config.SigningKey) == 0 {
		// Generate a random key for development/testing
		config.SigningKey = make([]byte, 32)
		if _, err := rand.Read(config.SigningKey); err != nil {
			return nil, fmt.Errorf("failed to generate signing key: %w", err)
		}
	}

	applyUserTokenDurationDefaults(&config)

	// Create signer using HS256 (symmetric)
	// In production, consider RS256 (asymmetric) for better security
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.HS256, Key: config.SigningKey},
		(&jose.SignerOptions{}).WithType("JWT"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create signer: %w", err)
	}

	return &UserTokenService{
		config: config,
		signer: signer,
	}, nil
}

// MintTokenPair generates an access token and refresh token for a user.
// sub.SessionGeneration is carried in both tokens as the sg claim. Callers pass
// the users-row value for a fresh authentication, or the value captured in
// the presented credential for a re-mint, never a fresh row read.
func (s *UserTokenService) MintTokenPair(sub UserTokenSubject) (accessToken, refreshToken string, expiresIn int64, err error) {
	// Determine access token duration based on client type
	var accessDuration time.Duration
	var tokenType UserTokenType
	if sub.ClientType == ClientTypeCLI {
		accessDuration = s.config.CLIAccessTokenDuration
		tokenType = TokenTypeCLI
	} else {
		accessDuration = s.config.AccessTokenDuration
		tokenType = TokenTypeAccess
	}

	// Generate access token
	accessToken, err = s.generateToken(sub, tokenType, accessDuration)
	if err != nil {
		return "", "", 0, fmt.Errorf("failed to generate access token: %w", err)
	}

	// Generate refresh token
	refreshToken, err = s.generateToken(sub, TokenTypeRefresh, s.config.RefreshTokenDuration)
	if err != nil {
		return "", "", 0, fmt.Errorf("failed to generate refresh token: %w", err)
	}

	expiresIn = int64(accessDuration.Seconds())
	return accessToken, refreshToken, expiresIn, nil
}

// MintAccessToken generates just an access token for a user, carrying
// sub.SessionGeneration as the sg claim (see MintTokenPair).
func (s *UserTokenService) MintAccessToken(sub UserTokenSubject) (string, int64, error) {
	var duration time.Duration
	var tokenType UserTokenType
	if sub.ClientType == ClientTypeCLI {
		duration = s.config.CLIAccessTokenDuration
		tokenType = TokenTypeCLI
	} else {
		duration = s.config.AccessTokenDuration
		tokenType = TokenTypeAccess
	}

	token, err := s.generateToken(sub, tokenType, duration)
	if err != nil {
		return "", 0, err
	}
	return token, int64(duration.Seconds()), nil
}

// MintAccessTokenWithTTL generates an access token with a specific duration,
// carrying sub.SessionGeneration as the sg claim (see MintTokenPair).
// Used by GE exchange to cryptographically cap the token lifetime at
// min(configured TTL, upstream credential expiry).
func (s *UserTokenService) MintAccessTokenWithTTL(sub UserTokenSubject, ttl time.Duration) (string, int64, error) {
	token, err := s.generateToken(sub, TokenTypeAccess, ttl)
	if err != nil {
		return "", 0, err
	}
	return token, int64(ttl.Seconds()), nil
}

// generateToken creates a signed JWT token.
func (s *UserTokenService) generateToken(sub UserTokenSubject, tokenType UserTokenType, duration time.Duration) (string, error) {
	if sub.ViewAsMember && sub.ClientType != ClientTypeWeb {
		return "", errors.New("view-as-member claim is only permitted on web tokens")
	}

	now := s.clock()

	claims := UserTokenClaims{
		Claims: jwt.Claims{
			Issuer:    UserTokenIssuer,
			Subject:   sub.UserID,
			Audience:  jwt.Audience{UserTokenAudience},
			IssuedAt:  jwt.NewNumericDate(now),
			Expiry:    jwt.NewNumericDate(now.Add(duration)),
			NotBefore: jwt.NewNumericDate(now),
			ID:        generateUserTokenID(),
		},
		UserID:            sub.UserID,
		Email:             sub.Email,
		DisplayName:       sub.DisplayName,
		Role:              sub.Role,
		TokenType:         tokenType,
		ClientType:        sub.ClientType,
		SessionGeneration: sub.SessionGeneration,
		ViewAsMember:      sub.ViewAsMember,
		LoginIdentityID:   sub.LoginIdentityID,
		LoginEmail:        sub.LoginEmail,
		LoginHostedDomain: sub.LoginHostedDomain,
		AuthTime:          sub.AuthTime,
	}

	token, err := s.signClaims(claims, now)
	if err != nil {
		return "", fmt.Errorf("failed to sign token: %w", err)
	}

	return token, nil
}

// ValidateUserToken validates a JWT and returns the claims if valid.
func (s *UserTokenService) ValidateUserToken(tokenString string) (*UserTokenClaims, error) {
	token, err := jwt.ParseSigned(tokenString, []jose.SignatureAlgorithm{jose.HS256})
	if err != nil {
		return nil, fmt.Errorf("failed to parse token: %w", err)
	}

	now := s.clock()
	var claims UserTokenClaims
	if err := s.verifyClaims(token, now, &claims); err != nil {
		if s.ring == nil {
			fp := sha256.Sum256(s.config.SigningKey)
			slog.Debug("Token verification failed", "error", err, "key_fingerprint", hex.EncodeToString(fp[:8]), "key_len", len(s.config.SigningKey))
		} else {
			slog.Debug("Token verification failed", "error", err)
		}
		return nil, fmt.Errorf("failed to verify token: %w", err)
	}

	// go-jose only validates exp when it is present — a token without exp
	// would pass and never expire. Require it explicitly so a user token
	// cannot be accepted without an expiration time.
	if claims.Expiry == nil {
		return nil, fmt.Errorf("token validation failed: missing exp claim")
	}

	// Validate standard claims
	expected := jwt.Expected{
		Issuer:      UserTokenIssuer,
		AnyAudience: jwt.Audience{UserTokenAudience},
		Time:        now,
	}

	if err := claims.Validate(expected); err != nil {
		return nil, fmt.Errorf("token validation failed: %w", err)
	}

	return &claims, nil
}

// ValidateRefreshToken validates a refresh token and returns the claims.
func (s *UserTokenService) ValidateRefreshToken(tokenString string) (*UserTokenClaims, error) {
	claims, err := s.ValidateUserToken(tokenString)
	if err != nil {
		return nil, err
	}

	if claims.TokenType != TokenTypeRefresh {
		return nil, fmt.Errorf("not a refresh token")
	}

	return claims, nil
}

// sessionGenerationRefusal compares the session generation carried by a
// credential (claim) with the users row (row). It returns "" when they are
// equal and a stable reason otherwise: any inequality refuses. A credential
// without a generation reads as 0.
//
// The any-inequality rule relies on every read of the users row being
// authoritative: there is no read replica and no user-row cache on the user
// read path. If either is introduced, revisit this rule before it ships.
func sessionGenerationRefusal(claim, row int64) string {
	switch {
	case claim == row:
		return ""
	case row > claim:
		return sessionGenerationReasonRevoked
	default:
		return sessionGenerationReasonAhead
	}
}

const (
	// sessionGenerationReasonRevoked: the users row has moved past the
	// credential's generation (sessions were revoked after it was issued).
	sessionGenerationReasonRevoked = "session_revoked"
	// sessionGenerationReasonAhead: the credential's generation is ahead of
	// the users row, which only happens after a rollback or restore.
	sessionGenerationReasonAhead = "session_generation_ahead"
)

// logSessionGenerationRefusal logs a refusal from sessionGenerationRefusal to
// log (the caller's own logger; the default logger when nil): at Warn for a
// revoked session, at Error for a credential ahead of the row.
func logSessionGenerationRefusal(ctx context.Context, log *slog.Logger, path, userID string, claim, row int64, reason string) {
	if log == nil {
		log = slog.Default()
	}
	level := slog.LevelWarn
	if reason == sessionGenerationReasonAhead {
		level = slog.LevelError
	}
	log.Log(ctx, level, "Session generation mismatch",
		"path", path, "user_id", userID, "claim", claim, "row", row, "reason", reason)
}

// GetTokenExpiry extracts the expiry time from a token without full validation.
func (s *UserTokenService) GetTokenExpiry(tokenString string) (time.Time, error) {
	token, err := jwt.ParseSigned(tokenString, []jose.SignatureAlgorithm{jose.HS256})
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to parse token: %w", err)
	}

	var claims UserTokenClaims
	if err := s.verifyClaims(token, s.clock(), &claims); err != nil {
		return time.Time{}, fmt.Errorf("failed to verify token: %w", err)
	}

	if claims.Expiry == nil {
		return time.Time{}, fmt.Errorf("token has no expiry")
	}

	return claims.Expiry.Time(), nil
}

// GenerateTestLoginToken mints a short-lived JWT for authenticating to the
// test-login endpoint. The token uses the same signing key as user tokens
// but a dedicated audience ("scion-test-login") so it cannot be used as a
// regular access token and vice versa.
func (s *UserTokenService) GenerateTestLoginToken(subject string) (string, error) {
	now := s.clock()

	claims := jwt.Claims{
		Issuer:    UserTokenIssuer,
		Subject:   subject,
		Audience:  jwt.Audience{TestLoginAudience},
		IssuedAt:  jwt.NewNumericDate(now),
		Expiry:    jwt.NewNumericDate(now.Add(DefaultTestLoginTokenDuration)),
		NotBefore: jwt.NewNumericDate(now),
		ID:        generateUserTokenID(),
	}

	token, err := s.signClaims(claims, now)
	if err != nil {
		return "", fmt.Errorf("failed to sign test-login token: %w", err)
	}

	return token, nil
}

// ValidateTestLoginToken validates a test-login challenge JWT. It verifies
// the signature, issuer, audience ("scion-test-login"), and expiry. Returns
// nil on success or an error describing the validation failure.
func (s *UserTokenService) ValidateTestLoginToken(tokenString string) error {
	token, err := jwt.ParseSigned(tokenString, []jose.SignatureAlgorithm{jose.HS256})
	if err != nil {
		return fmt.Errorf("failed to parse token: %w", err)
	}

	now := s.clock()
	var claims jwt.Claims
	if err := s.verifyClaims(token, now, &claims); err != nil {
		return fmt.Errorf("failed to verify token: %w", err)
	}

	// go-jose only validates exp when it is present — a token without exp
	// would pass and never expire. Require it explicitly so a challenge
	// token cannot be replayed indefinitely.
	if claims.Expiry == nil {
		return fmt.Errorf("token validation failed: missing exp claim")
	}

	expected := jwt.Expected{
		Issuer:      UserTokenIssuer,
		AnyAudience: jwt.Audience{TestLoginAudience},
		Time:        now,
	}

	if err := claims.Validate(expected); err != nil {
		return fmt.Errorf("token validation failed: %w", err)
	}

	return nil
}

// generateUserTokenID generates a unique token ID.
func generateUserTokenID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
