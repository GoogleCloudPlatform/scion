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

package artifacts

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
)

const (
	// AppBindingTTL is the lifetime of a signed interactive app adapter binding.
	AppBindingTTL = 5 * time.Minute
	// AppBindingVersion is the wire format version of an app binding token.
	AppBindingVersion = 1
	// AppSurfaceWeb identifies interactive app bindings issued for Scion Web.
	AppSurfaceWeb = "web"
	// AppSurfaceMCP identifies interactive app bindings issued for the MCP Apps adapter.
	AppSurfaceMCP = "mcp"

	appBindingDomain = "artifact-app-binding-v1"
)

type expectedAppSurfaceKey struct{}

// WithExpectedAppSurface attaches the server-derived expected app surface
// (AppSurfaceWeb or AppSurfaceMCP) to ctx. Only trusted in-process server
// adapters (such as the embedded MCP InProcessTransport) may call this;
// the Hub never derives expected surface from client headers or bodies.
func WithExpectedAppSurface(ctx context.Context, surface string) context.Context {
	if surface != AppSurfaceWeb && surface != AppSurfaceMCP {
		return ctx
	}
	return context.WithValue(ctx, expectedAppSurfaceKey{}, surface)
}

// ExpectedAppSurfaceFromContext returns the server-derived expected app
// surface for ctx, defaulting to AppSurfaceWeb for direct HTTP/Web callers.
func ExpectedAppSurfaceFromContext(ctx context.Context) string {
	if s, ok := ctx.Value(expectedAppSurfaceKey{}).(string); ok && (s == AppSurfaceWeb || s == AppSurfaceMCP) {
		return s
	}
	return AppSurfaceWeb
}

var (
	// ErrAppBindingUnconfigured is returned when the dedicated app binding
	// signing key is missing or unconfigured.
	ErrAppBindingUnconfigured = errors.New("app binding signing key is not configured")
	// ErrAppBindingInvalid is returned when a binding token is malformed or
	// fails signature verification.
	ErrAppBindingInvalid = errors.New("invalid app binding")
	// ErrAppBindingExpired is returned when a binding token is past expiresAt.
	ErrAppBindingExpired = errors.New("app binding expired")

	appBindingKIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
)

// AppBindingKeys holds the dedicated signing ring and purpose for interactive
// artifact app bindings. It mirrors ViewKeys while remaining completely
// separate from SecretKeyArtifactViewKey.
type AppBindingKeys struct {
	Ring    *keyring.SigningRing
	Purpose keyring.Purpose
	Now     func() time.Time
}

// Configured reports whether the app binding signing ring has at least one key.
func (k AppBindingKeys) Configured() bool {
	return k.Ring != nil && len(k.Ring.IDs()) > 0
}

func (k AppBindingKeys) clock() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

// AppBindingClaims are the signed, audience-bound claims embedded in an
// adapter binding returned by POST /api/v1/artifacts/{id}/app/load.
type AppBindingClaims struct {
	V              int    `json:"v"`
	KID            string `json:"kid,omitempty"`
	ViewerID       string `json:"viewerId"`
	ProjectID      string `json:"projectId"`
	OwnerAgentID   string `json:"ownerAgentId"`
	ArtifactID     string `json:"artifactId"`
	VersionID      string `json:"versionId"`
	Seq            int    `json:"seq"`
	ManifestDigest string `json:"manifestDigest"`
	MountID        string `json:"mountId"`
	Surface        string `json:"surface"`
	ExpiresAt      int64  `json:"exp"`
}

// SignAppBinding issues a signed 5-minute binding token using k.
func SignAppBinding(k AppBindingKeys, claims AppBindingClaims) (string, time.Time, error) {
	if !k.Configured() {
		return "", time.Time{}, ErrAppBindingUnconfigured
	}
	now := k.clock().UTC()
	key, err := k.Ring.Active(k.Purpose, now)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("%w: %v", ErrAppBindingUnconfigured, err)
	}
	exp := now.Add(AppBindingTTL).Truncate(time.Second)
	claims.V = AppBindingVersion
	if k.Ring.Emit() == keyring.EmitVersioned {
		claims.KID = key.ID
	} else {
		claims.KID = ""
	}
	claims.ExpiresAt = exp.Unix()

	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("marshal app binding claims: %w", err)
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	sig := computeAppBindingMAC(key.Bytes(), encodedPayload)
	encodedSig := base64.RawURLEncoding.EncodeToString(sig)
	return "ab1." + encodedPayload + "." + encodedSig, exp, nil
}

// VerifyAppBinding parses, verifies, and checks expiry on a binding token.
func VerifyAppBinding(k AppBindingKeys, token string) (AppBindingClaims, error) {
	if !k.Configured() {
		return AppBindingClaims{}, ErrAppBindingUnconfigured
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != "ab1" || parts[1] == "" || parts[2] == "" {
		return AppBindingClaims{}, ErrAppBindingInvalid
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return AppBindingClaims{}, ErrAppBindingInvalid
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigBytes) != sha256.Size {
		return AppBindingClaims{}, ErrAppBindingInvalid
	}
	var claims AppBindingClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return AppBindingClaims{}, ErrAppBindingInvalid
	}
	if claims.V != AppBindingVersion {
		return AppBindingClaims{}, ErrAppBindingInvalid
	}
	if claims.KID != "" && !appBindingKIDPattern.MatchString(claims.KID) {
		return AppBindingClaims{}, ErrAppBindingInvalid
	}
	now := k.clock().UTC()
	candidates := k.Ring.Candidates(k.Purpose, claims.KID, now)
	if len(candidates) == 0 {
		return AppBindingClaims{}, ErrAppBindingInvalid
	}
	verified := false
	for _, c := range candidates {
		expected := computeAppBindingMAC(c.Bytes(), parts[1])
		if hmac.Equal(sigBytes, expected) {
			verified = true
			break
		}
	}
	if !verified {
		return AppBindingClaims{}, ErrAppBindingInvalid
	}
	if claims.ExpiresAt <= now.Unix() {
		return AppBindingClaims{}, ErrAppBindingExpired
	}
	return claims, nil
}

func computeAppBindingMAC(key []byte, encodedPayload string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(appBindingDomain))
	mac.Write([]byte{0})
	mac.Write([]byte(encodedPayload))
	return mac.Sum(nil)
}
