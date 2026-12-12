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

package substrate

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
)

const (
	// maxBootstrapJWTBytes caps the raw bearer JWT length accepted by
	// ActorJWTNonceVerifier so an unauthenticated caller cannot force large
	// allocations or expensive parsing.
	maxBootstrapJWTBytes = 16 * 1024

	// maxActorMetadataBytes bounds each atelet-projected actor identity file
	// (/run/ate/actor/{atespace,name,uid}). Atespace/actor names are <= 63
	// bytes and UIDs are UUIDs (~36 bytes).
	maxActorMetadataBytes = 1024

	// actorJWTClockSkew is the leeway allowed when validating exp, nbf, and
	// iat timestamps against the guest clock. Substrate's MintActorJwt sets
	// nbf = iat - 5m and exp >= iat + 300s.
	actorJWTClockSkew = 1 * time.Minute

	// minActorJWTRSAModulusBits enforces a minimum RSA key size.
	minActorJWTRSAModulusBits = 2048

	// maxActorJWTKeyIDLen bounds the length of an unauthenticated JOSE kid
	// header before map lookup or server-side error logging.
	maxActorJWTKeyIDLen = 256
)

// allowedActorJWTSignatureAlgs restricts JWT signature verification to
// Substrate's supported asymmetric algorithms (ES256/384/512 and RS256/384/512).
// Symmetric algorithms (HS*) and "none" are never accepted.
var allowedActorJWTSignatureAlgs = []jose.SignatureAlgorithm{
	jose.ES256,
	jose.ES384,
	jose.ES512,
	jose.RS256,
	jose.RS384,
	jose.RS512,
}

// ActorJWTVerifierConfig configures ActorJWTNonceVerifier.
type ActorJWTVerifierConfig struct {
	// Issuer is the exact trusted OIDC issuer URL (https://<host>[:<port>]),
	// matching the JWT's "iss" claim. Required.
	Issuer string
	// Audience is the required audience bound in the JWT's "aud" claim.
	// Defaults to substrateenv.BootstrapJWTAudienceDefault when empty.
	Audience string
	// JWKSJSON is the JSON Web Key Set containing Substrate's public signing
	// keys. Required; must contain at least one asymmetric public signing key
	// and must not contain any private or symmetric keys.
	JWKSJSON []byte
	// ActorMetadataDir is the directory containing atelet-projected per-actor
	// identity files ("atespace", "name", "uid"). Defaults to
	// substrateenv.ActorMetadataDir (/run/ate/actor) when empty.
	//
	// These files are intentionally read on every Verify call rather than
	// cached at construction time: an actor restored from a golden snapshot
	// inherits this verifier in memory while atelet regenerates
	// /run/ate/actor/* for the actual target actor on every Run/Restore.
	ActorMetadataDir string
	// Now overrides the clock used for exp/nbf/iat checks (tests only).
	// Defaults to time.Now when nil.
	Now func() time.Time
}

type verifiedActorJWK struct {
	key crypto.PublicKey
	alg string // optional pinned JWS alg from the JWK
}

// ActorJWTNonceVerifier verifies Substrate MintActorJwt bearer tokens on
// POST /scion/v1/bootstrap (substrate-runtime.md §5.2). It verifies:
//   - asymmetric cryptographic signature against the configured JWKS (matching
//     kid, alg, and public key type/curve);
//   - exact issuer ("iss"), expected audience ("aud"), non-empty "jti", and
//     validity timestamps ("exp", "nbf", "iat" all required and checked);
//   - actor-kind token enforcement (rejecting "worker-for-actor.ate.dev" and
//     requiring "actor.ate.dev" with subject "actor/<atespace>/<name>");
//   - live actor identity binding against atelet-projected files under
//     ActorMetadataDir (atespace, name, and uid), preventing cross-actor and
//     cross-incarnation replay even across golden snapshot restores.
type ActorJWTNonceVerifier struct {
	issuer           string
	audience         string
	actorMetadataDir string
	keys             map[string]verifiedActorJWK
	now              func() time.Time
}

// NewActorJWTNonceVerifier validates cfg and constructs an
// ActorJWTNonceVerifier. Any missing, malformed, or unsafe configuration
// returns an error so startup fails closed.
func NewActorJWTNonceVerifier(cfg ActorJWTVerifierConfig) (*ActorJWTNonceVerifier, error) {
	if err := validateActorJWTIssuer(cfg.Issuer); err != nil {
		return nil, err
	}
	audience := cfg.Audience
	if audience == "" {
		audience = substrateenv.BootstrapJWTAudienceDefault
	}
	metadataDir := cfg.ActorMetadataDir
	if metadataDir == "" {
		metadataDir = substrateenv.ActorMetadataDir
	}
	if !filepath.IsAbs(metadataDir) {
		return nil, fmt.Errorf("actor metadata directory %q must be an absolute path", metadataDir)
	}
	keys, err := parseActorJWKS(cfg.JWKSJSON)
	if err != nil {
		return nil, err
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &ActorJWTNonceVerifier{
		issuer:           cfg.Issuer,
		audience:         audience,
		actorMetadataDir: metadataDir,
		keys:             keys,
		now:              nowFn,
	}, nil
}

func validateActorJWTIssuer(issuer string) error {
	if issuer == "" {
		return errors.New("actor JWT issuer is required")
	}
	u, err := url.Parse(issuer)
	if err != nil {
		return fmt.Errorf("invalid actor JWT issuer %q: %w", issuer, err)
	}
	if u.Hostname() == "" || issuer != "https://"+u.Host {
		return fmt.Errorf("actor JWT issuer %q must be https://<host>[:<port>] with no path, query, or fragment", issuer)
	}
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("invalid actor JWT issuer %q: empty port", issuer)
	}
	if p := u.Port(); p != "" {
		if p[0] == '0' {
			return fmt.Errorf("invalid actor JWT issuer %q: invalid port %q", issuer, p)
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return fmt.Errorf("invalid actor JWT issuer %q: invalid port %q", issuer, p)
			}
		}
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid actor JWT issuer %q: port %q out of range 1..65535", issuer, p)
		}
	}
	return nil
}

type rawActorJWKSEnvelope struct {
	Keys []json.RawMessage `json:"keys"`
}

type rawActorJWKMeta struct {
	Kty    string          `json:"kty"`
	Kid    string          `json:"kid"`
	Use    string          `json:"use"`
	Crv    string          `json:"crv"`
	KeyOps json.RawMessage `json:"key_ops"`
	K      json.RawMessage `json:"k"`
	D      json.RawMessage `json:"d"`
	P      json.RawMessage `json:"p"`
	Q      json.RawMessage `json:"q"`
	DP     json.RawMessage `json:"dp"`
	DQ     json.RawMessage `json:"dq"`
	QI     json.RawMessage `json:"qi"`
	Oth    json.RawMessage `json:"oth"`
}

func actorJWKHasNonPublicMaterial(m rawActorJWKMeta) bool {
	if strings.EqualFold(m.Kty, "oct") {
		return true
	}
	for _, f := range []json.RawMessage{m.K, m.D, m.P, m.Q, m.DP, m.DQ, m.QI, m.Oth} {
		if isPresentJSON(f) {
			return true
		}
	}
	return false
}

func actorJWKAllowsVerify(m rawActorJWKMeta) bool {
	if m.Use != "" && m.Use != "sig" {
		return false
	}
	if isPresentJSON(m.KeyOps) {
		var ops []string
		if err := json.Unmarshal(m.KeyOps, &ops); err != nil {
			return false
		}
		if !slices.Contains(ops, "verify") {
			return false
		}
	}
	return true
}

func actorJWKSupportedHeader(kty, crv string) bool {
	switch kty {
	case "EC":
		return crv == "P-256" || crv == "P-384" || crv == "P-521"
	case "RSA":
		return true
	default:
		return false
	}
}

func parseActorJWKS(raw []byte) (map[string]verifiedActorJWK, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("actor JWT JWKS is required")
	}
	var env rawActorJWKSEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode actor JWT JWKS: %w", err)
	}
	if len(env.Keys) == 0 {
		return nil, errors.New("actor JWT JWKS contains no keys")
	}
	keys := make(map[string]verifiedActorJWK, len(env.Keys))
	for _, rawKey := range env.Keys {
		var meta rawActorJWKMeta
		if err := json.Unmarshal(rawKey, &meta); err != nil {
			return nil, fmt.Errorf("decode actor JWT JWKS key entry: %w", err)
		}
		if actorJWKHasNonPublicMaterial(meta) {
			return nil, fmt.Errorf("actor JWT JWKS key %q is not a public key", meta.Kid)
		}
		if meta.Kid == "" {
			continue
		}
		if !actorJWKAllowsVerify(meta) {
			continue
		}
		if !actorJWKSupportedHeader(meta.Kty, meta.Crv) {
			continue
		}
		var k jose.JSONWebKey
		if err := json.Unmarshal(rawKey, &k); err != nil {
			if errors.Is(err, jose.ErrUnsupportedKeyType) {
				continue
			}
			return nil, fmt.Errorf("decode actor JWT JWKS key %q: %w", meta.Kid, err)
		}
		if !k.IsPublic() {
			return nil, fmt.Errorf("actor JWT JWKS key %q is not a public key", k.KeyID)
		}
		pinnedAlg, ok := checkActorPublicKey(k.Key, k.Algorithm)
		if !ok {
			continue
		}
		if _, dup := keys[k.KeyID]; dup {
			return nil, fmt.Errorf("actor JWT JWKS contains duplicate key ID %q", k.KeyID)
		}
		keys[k.KeyID] = verifiedActorJWK{
			key: k.Key,
			alg: pinnedAlg,
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("actor JWT JWKS contains no usable asymmetric public signing keys")
	}
	return keys, nil
}

func checkActorPublicKey(key any, declaredAlg string) (string, bool) {
	switch pub := key.(type) {
	case *ecdsa.PublicKey:
		var wantAlg string
		switch pub.Curve {
		case elliptic.P256():
			wantAlg = string(jose.ES256)
		case elliptic.P384():
			wantAlg = string(jose.ES384)
		case elliptic.P521():
			wantAlg = string(jose.ES512)
		default:
			return "", false
		}
		if declaredAlg != "" && declaredAlg != wantAlg {
			return "", false
		}
		return wantAlg, true
	case *rsa.PublicKey:
		if pub.N == nil || pub.N.BitLen() < minActorJWTRSAModulusBits || pub.E < 3 || pub.E%2 == 0 || pub.E > 1<<31-1 {
			return "", false
		}
		switch declaredAlg {
		case "", string(jose.RS256), string(jose.RS384), string(jose.RS512):
			return declaredAlg, true
		default:
			return "", false
		}
	default:
		return "", false
	}
}

func algMatchesPublicKey(alg string, key crypto.PublicKey) bool {
	switch alg {
	case string(jose.ES256):
		ec, ok := key.(*ecdsa.PublicKey)
		return ok && ec.Curve == elliptic.P256()
	case string(jose.ES384):
		ec, ok := key.(*ecdsa.PublicKey)
		return ok && ec.Curve == elliptic.P384()
	case string(jose.ES512):
		ec, ok := key.(*ecdsa.PublicKey)
		return ok && ec.Curve == elliptic.P521()
	case string(jose.RS256), string(jose.RS384), string(jose.RS512):
		r, ok := key.(*rsa.PublicKey)
		return ok && r.N != nil && r.N.BitLen() >= minActorJWTRSAModulusBits && r.E >= 3 && r.E%2 == 1 && r.E <= 1<<31-1
	default:
		return false
	}
}

// VerifyNonce implements NonceVerifier. Failure details (never the raw token)
// are logged server-side; the caller receives only a boolean decision.
func (v *ActorJWTNonceVerifier) VerifyNonce(token string) bool {
	if err := v.Verify(token); err != nil {
		log.Error("bootstrap: actor JWT verification rejected: %v", err)
		return false
	}
	return true
}

type rawSubstrateJWTClaims struct {
	Actor          json.RawMessage `json:"actor.ate.dev"`
	WorkerForActor json.RawMessage `json:"worker-for-actor.ate.dev"`
}

type substrateActorIdentityClaims struct {
	Atespace  string `json:"atespace"`
	ActorName string `json:"actorName"`
	ActorUID  string `json:"actorUID"`
	Node      string `json:"node"`
}

// disallowedJWTHeaderNames are JOSE protected header parameters that must never
// appear on MintActorJwt bootstrap tokens. Inspected on the raw compact
// protected header JSON so go-jose sanitization differences (jwk -> JSONWebKey,
// x5c -> unexported certificates, dropped null values, empty x5c: []) cannot
// hide any disallowed parameter.
var disallowedJWTHeaderNames = []string{"crit", "b64", "jwk", "jku", "x5u", "x5c"}

func rejectDisallowedJWTProtectedHeaders(token string) error {
	protectedSeg, _, ok := strings.Cut(token, ".")
	if !ok {
		return errors.New("malformed or unsupported JWT")
	}
	rawProtected, err := base64.RawURLEncoding.DecodeString(protectedSeg)
	if err != nil {
		return errors.New("malformed or unsupported JWT")
	}
	var rawHdr map[string]json.RawMessage
	if err := json.Unmarshal(rawProtected, &rawHdr); err != nil {
		return errors.New("malformed or unsupported JWT")
	}
	for _, name := range disallowedJWTHeaderNames {
		if _, present := rawHdr[name]; present {
			return fmt.Errorf("unexpected JWT %s header", name)
		}
	}
	return nil
}

// Verify cryptographically verifies token and validates all issuer, audience,
// timestamp, kind, and live actor-identity claims. Returned errors never
// include the raw token string.
func (v *ActorJWTNonceVerifier) Verify(token string) error {
	if token == "" {
		return errors.New("empty bearer token")
	}
	if len(token) > maxBootstrapJWTBytes {
		return errors.New("bearer token exceeds size limit")
	}

	parsed, err := jwt.ParseSigned(token, allowedActorJWTSignatureAlgs)
	if err != nil {
		return errors.New("malformed or unsupported JWT")
	}
	if len(parsed.Headers) != 1 {
		return fmt.Errorf("unexpected JWS header count %d", len(parsed.Headers))
	}
	if err := rejectDisallowedJWTProtectedHeaders(token); err != nil {
		return err
	}
	hdr := parsed.Headers[0]
	if hdr.JSONWebKey != nil {
		return errors.New("unexpected JWT jwk header")
	}
	if typRaw, hasTyp := hdr.ExtraHeaders[jose.HeaderType]; hasTyp {
		typ, ok := typRaw.(string)
		if !ok || (typ != "" && typ != "JWT") {
			return errors.New("unexpected JWT typ header")
		}
	}
	if hdr.KeyID == "" {
		return errors.New("JWT header missing kid")
	}
	if len(hdr.KeyID) > maxActorJWTKeyIDLen {
		return errors.New("JWT header kid exceeds size limit")
	}
	jwkEntry, ok := v.keys[hdr.KeyID]
	if !ok {
		return fmt.Errorf("unknown JWT signing key ID %q", hdr.KeyID)
	}
	if jwkEntry.alg != "" && hdr.Algorithm != jwkEntry.alg {
		return fmt.Errorf("JWT alg %q does not match key %q alg %q", hdr.Algorithm, hdr.KeyID, jwkEntry.alg)
	}
	if !algMatchesPublicKey(hdr.Algorithm, jwkEntry.key) {
		return fmt.Errorf("JWT alg %q incompatible with signing key %q", hdr.Algorithm, hdr.KeyID)
	}

	// Verify signature BEFORE examining any payload claim.
	var stdClaims jwt.Claims
	var rawSubstrate rawSubstrateJWTClaims
	if err := parsed.Claims(jwkEntry.key, &stdClaims, &rawSubstrate); err != nil {
		return errors.New("invalid JWT signature or payload")
	}

	if stdClaims.Issuer != v.issuer {
		return fmt.Errorf("unexpected issuer %q", stdClaims.Issuer)
	}
	if !stdClaims.Audience.Contains(v.audience) {
		return errors.New("token audience does not match bootstrap audience")
	}
	if stdClaims.ID == "" {
		return errors.New("token missing jti claim")
	}
	if stdClaims.Expiry == nil || stdClaims.NotBefore == nil || stdClaims.IssuedAt == nil {
		return errors.New("token missing required exp, nbf, or iat claim")
	}
	if int64(*stdClaims.Expiry) <= 0 || int64(*stdClaims.NotBefore) <= 0 || int64(*stdClaims.IssuedAt) <= 0 {
		return errors.New("token exp, nbf, and iat must be positive timestamps")
	}

	now := v.now()
	exp := stdClaims.Expiry.Time()
	nbf := stdClaims.NotBefore.Time()
	iat := stdClaims.IssuedAt.Time()
	if !exp.After(iat) {
		return errors.New("token exp must be after iat")
	}
	if nbf.After(exp) {
		return errors.New("token nbf must not be after exp")
	}
	if now.After(exp.Add(actorJWTClockSkew)) {
		return errors.New("token has expired")
	}
	if now.Before(nbf.Add(-actorJWTClockSkew)) {
		return errors.New("token is not valid yet")
	}
	if now.Before(iat.Add(-actorJWTClockSkew)) {
		return errors.New("token issued in the future")
	}

	// Reject worker-for-actor tokens (even if actor.ate.dev is also present).
	if isPresentJSON(rawSubstrate.WorkerForActor) {
		return errors.New("worker-for-actor tokens are not accepted for bootstrap")
	}
	if !isPresentJSON(rawSubstrate.Actor) {
		return errors.New("token missing actor.ate.dev claim")
	}
	var actorClaims substrateActorIdentityClaims
	if err := json.Unmarshal(rawSubstrate.Actor, &actorClaims); err != nil {
		return errors.New("malformed actor.ate.dev claim")
	}
	if actorClaims.Atespace == "" || actorClaims.ActorName == "" || actorClaims.ActorUID == "" {
		return errors.New("actor.ate.dev claim missing atespace, actorName, or actorUID")
	}
	if actorClaims.Node != "" {
		return errors.New("actor.ate.dev claim must not set node")
	}
	wantSub := "actor/" + actorClaims.Atespace + "/" + actorClaims.ActorName
	if stdClaims.Subject != wantSub {
		return fmt.Errorf("token subject %q does not match actor claim %q", stdClaims.Subject, wantSub)
	}

	// Read live per-actor metadata projected by atelet on every Run/Restore.
	liveAtespace, liveName, liveUID, err := readActorMetadata(v.actorMetadataDir)
	if err != nil {
		return fmt.Errorf("read projected actor metadata: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(actorClaims.Atespace), []byte(liveAtespace)) != 1 ||
		subtle.ConstantTimeCompare([]byte(actorClaims.ActorName), []byte(liveName)) != 1 ||
		subtle.ConstantTimeCompare([]byte(actorClaims.ActorUID), []byte(liveUID)) != 1 {
		return errors.New("token actor identity does not match this actor")
	}
	return nil
}

func isPresentJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func readActorMetadata(dir string) (atespace, name, uid string, err error) {
	if dir == "" {
		return "", "", "", errors.New("actor metadata directory is empty")
	}
	atespace, err = readActorMetadataField(dir, "atespace")
	if err != nil {
		return "", "", "", err
	}
	name, err = readActorMetadataField(dir, "name")
	if err != nil {
		return "", "", "", err
	}
	uid, err = readActorMetadataField(dir, "uid")
	if err != nil {
		return "", "", "", err
	}
	return atespace, name, uid, nil
}

func readActorMetadataField(dir, field string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("actor metadata directory %q must be absolute", dir)
	}
	data, err := dirfd.ReadFileNoFollow(filepath.Join(dir, field), maxActorMetadataBytes)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", field, err)
	}
	val := strings.TrimSpace(string(data))
	if val == "" {
		return "", fmt.Errorf("%s is empty", field)
	}
	if strings.ContainsAny(val, "\x00\r\n") {
		return "", fmt.Errorf("%s contains invalid control characters", field)
	}
	return val, nil
}
