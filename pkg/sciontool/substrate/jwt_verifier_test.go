//go:build unix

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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
)

type testActorJWTFixture struct {
	issuer      string
	audience    string
	atespace    string
	actorName   string
	actorUID    string
	now         time.Time
	metadataDir string
	ecKey       *ecdsa.PrivateKey
	ecKID       string
	rsaKey      *rsa.PrivateKey
	rsaKID      string
	jwksJSON    []byte
}

func newTestActorJWTFixture(t *testing.T) *testActorJWTFixture {
	t.Helper()
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	jwksJSON, err := json.Marshal(jose.JSONWebKeySet{
		Keys: []jose.JSONWebKey{
			{Key: &ecKey.PublicKey, KeyID: "ec-key-1", Algorithm: string(jose.ES256), Use: "sig"},
			{Key: &rsaKey.PublicKey, KeyID: "rsa-key-1", Algorithm: string(jose.RS256), Use: "sig"},
		},
	})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}

	dir := realTempDir(t)
	f := &testActorJWTFixture{
		issuer:      "https://idp.ate-system.svc",
		audience:    substrateenv.BootstrapJWTAudienceDefault,
		atespace:    "scion-abc123",
		actorName:   "agent-one",
		actorUID:    "11111111-2222-3333-4444-555555555555",
		now:         time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC),
		metadataDir: dir,
		ecKey:       ecKey,
		ecKID:       "ec-key-1",
		rsaKey:      rsaKey,
		rsaKID:      "rsa-key-1",
		jwksJSON:    jwksJSON,
	}
	f.writeMetadata(t, f.atespace, f.actorName, f.actorUID)
	return f
}

func (f *testActorJWTFixture) writeMetadata(t *testing.T, atespace, name, uid string) {
	t.Helper()
	for k, v := range map[string]string{
		"atespace": atespace,
		"name":     name,
		"uid":      uid,
	} {
		p := filepath.Join(f.metadataDir, k)
		_ = os.Remove(p)
		if err := os.WriteFile(p, []byte(v), 0o444); err != nil {
			t.Fatalf("write actor metadata %s: %v", k, err)
		}
	}
}

func (f *testActorJWTFixture) newVerifier(t *testing.T) *ActorJWTNonceVerifier {
	t.Helper()
	v, err := NewActorJWTNonceVerifier(ActorJWTVerifierConfig{
		Issuer:           f.issuer,
		Audience:         f.audience,
		JWKSJSON:         f.jwksJSON,
		ActorMetadataDir: f.metadataDir,
		Now:              func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("NewActorJWTNonceVerifier: %v", err)
	}
	return v
}

func (f *testActorJWTFixture) validPayload() map[string]any {
	return map[string]any{
		"iss": f.issuer,
		"sub": "actor/" + f.atespace + "/" + f.actorName,
		"aud": []string{f.audience},
		"iat": f.now.Unix(),
		"nbf": f.now.Add(-5 * time.Minute).Unix(),
		"exp": f.now.Add(5 * time.Minute).Unix(),
		"jti": "jti-0001",
		"actor.ate.dev": map[string]any{
			"atespace":  f.atespace,
			"actorName": f.actorName,
			"actorUID":  f.actorUID,
		},
	}
}

func signTestJWT(t *testing.T, alg jose.SignatureAlgorithm, key any, kid, typ string, payload map[string]any) string {
	t.Helper()
	opts := (&jose.SignerOptions{}).WithHeader("kid", kid)
	if typ != "" {
		opts = opts.WithType(jose.ContentType(typ))
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, opts)
	if err != nil {
		t.Fatalf("NewSigner(%s): %v", alg, err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	obj, err := signer.Sign(raw)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	compact, err := obj.CompactSerialize()
	if err != nil {
		t.Fatalf("compact: %v", err)
	}
	return compact
}

func TestActorJWTNonceVerifier_AcceptsValidES256AndRS256(t *testing.T) {
	f := newTestActorJWTFixture(t)
	v := f.newVerifier(t)

	// ES256 with no typ header (matching Substrate's localjwtauthority).
	tokES := signTestJWT(t, jose.ES256, f.ecKey, f.ecKID, "", f.validPayload())
	if err := v.Verify(tokES); err != nil {
		t.Fatalf("Verify(ES256) unexpected error: %v", err)
	}
	if !v.VerifyNonce(tokES) {
		t.Fatalf("VerifyNonce(ES256) = false, want true")
	}

	// RS256 with typ: "JWT" and single string aud.
	pRSA := f.validPayload()
	pRSA["aud"] = f.audience
	tokRS := signTestJWT(t, jose.RS256, f.rsaKey, f.rsaKID, "JWT", pRSA)
	if err := v.Verify(tokRS); err != nil {
		t.Fatalf("Verify(RS256) unexpected error: %v", err)
	}
}

func TestActorJWTNonceVerifier_ReadsLiveActorMetadataAcrossGoldenRestore(t *testing.T) {
	f := newTestActorJWTFixture(t)
	// Construct verifier while golden-snapshot placeholder metadata is present.
	f.writeMetadata(t, "scion-golden", "golden-template", "00000000-0000-0000-0000-000000000000")
	v := f.newVerifier(t)

	// Simulate restore into real target actor: atelet updates /run/ate/actor/*
	// without restarting sciontool substrate-serve.
	f.writeMetadata(t, "scion-target", "real-agent", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")

	// Token for the old golden actor must be rejected.
	goldenPayload := f.validPayload()
	goldenPayload["sub"] = "actor/scion-golden/golden-template"
	goldenPayload["actor.ate.dev"] = map[string]any{
		"atespace":  "scion-golden",
		"actorName": "golden-template",
		"actorUID":  "00000000-0000-0000-0000-000000000000",
	}
	goldenTok := signTestJWT(t, jose.ES256, f.ecKey, f.ecKID, "JWT", goldenPayload)
	if err := v.Verify(goldenTok); err == nil {
		t.Fatalf("Verify(golden actor token after restore) succeeded, want rejection")
	}

	// Token for the live restored actor must succeed.
	livePayload := f.validPayload()
	livePayload["sub"] = "actor/scion-target/real-agent"
	livePayload["actor.ate.dev"] = map[string]any{
		"atespace":  "scion-target",
		"actorName": "real-agent",
		"actorUID":  "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	}
	liveTok := signTestJWT(t, jose.ES256, f.ecKey, f.ecKID, "JWT", livePayload)
	if err := v.Verify(liveTok); err != nil {
		t.Fatalf("Verify(live restored actor token) unexpected error: %v", err)
	}
}

func TestActorJWTNonceVerifier_RejectsInvalidTokensAndNeverLeaksRawToken(t *testing.T) {
	f := newTestActorJWTFixture(t)
	v := f.newVerifier(t)

	otherEC, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	algNonePayload, _ := json.Marshal(f.validPayload())
	algNoneHeader := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT","kid":"ec-key-1"}`))
	algNoneToken := algNoneHeader + "." + base64.RawURLEncoding.EncodeToString(algNonePayload) + "."

	hsSigner, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.HS256, Key: []byte("0123456789abcdef0123456789abcdef")},
		(&jose.SignerOptions{}).WithHeader("kid", f.ecKID),
	)
	if err != nil {
		t.Fatal(err)
	}
	hsObj, err := hsSigner.Sign(algNonePayload)
	if err != nil {
		t.Fatal(err)
	}
	hsToken, err := hsObj.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}

	validTok := signTestJWT(t, jose.ES256, f.ecKey, f.ecKID, "JWT", f.validPayload())
	parts := strings.Split(validTok, ".")
	tamperedSig := parts[0] + "." + parts[1] + "." + strings.Repeat("A", len(parts[2]))

	mut := func(fn func(map[string]any)) string {
		p := f.validPayload()
		fn(p)
		return signTestJWT(t, jose.ES256, f.ecKey, f.ecKID, "JWT", p)
	}

	cases := []struct {
		name    string
		token   string
		wantErr string
	}{
		{name: "empty token", token: "", wantErr: "empty bearer token"},
		{name: "oversized token", token: strings.Repeat("a", maxBootstrapJWTBytes+1), wantErr: "exceeds size limit"},
		{name: "garbage string", token: "not-a-jwt-token", wantErr: "malformed or unsupported JWT"},
		{name: "alg none rejected", token: algNoneToken, wantErr: "malformed or unsupported JWT"},
		{name: "HS256 alg confusion rejected", token: hsToken, wantErr: "malformed or unsupported JWT"},
		{name: "wrong signing key", token: signTestJWT(t, jose.ES256, otherEC, f.ecKID, "JWT", f.validPayload()), wantErr: "invalid JWT signature"},
		{name: "tampered signature", token: tamperedSig, wantErr: "invalid JWT signature"},
		{name: "missing kid", token: signTestJWT(t, jose.ES256, f.ecKey, "", "JWT", f.validPayload()), wantErr: "missing kid"},
		{name: "oversized kid", token: signTestJWT(t, jose.ES256, f.ecKey, strings.Repeat("k", maxActorJWTKeyIDLen+1), "JWT", f.validPayload()), wantErr: "kid exceeds size limit"},
		{name: "unknown kid", token: signTestJWT(t, jose.ES256, f.ecKey, "rotated-unknown", "JWT", f.validPayload()), wantErr: "unknown JWT signing key ID"},
		{name: "crit header rejected", token: func() string {
			opts := (&jose.SignerOptions{}).WithHeader("kid", f.ecKID).WithHeader(jose.HeaderKey("crit"), []string{})
			signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: f.ecKey}, opts)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(f.validPayload())
			obj, err := signer.Sign(raw)
			if err != nil {
				t.Fatal(err)
			}
			tok, _ := obj.CompactSerialize()
			return tok
		}(), wantErr: "crit header"},
		{name: "b64=false header rejected", token: func() string {
			hdrJSON := `{"alg":"ES256","typ":"JWT","kid":"` + f.ecKID + `","b64":false}`
			rawPayload, _ := json.Marshal(f.validPayload())
			return base64.RawURLEncoding.EncodeToString([]byte(hdrJSON)) + "." +
				base64.RawURLEncoding.EncodeToString(rawPayload) + "." +
				base64.RawURLEncoding.EncodeToString(make([]byte, 64))
		}(), wantErr: "b64 header"},
		{name: "wrong typ header", token: signTestJWT(t, jose.ES256, f.ecKey, f.ecKID, "at+jwt", f.validPayload()), wantErr: "unexpected JWT typ"},
		{name: "alg mismatch with pinned key", token: signTestJWT(t, jose.RS384, f.rsaKey, f.rsaKID, "JWT", f.validPayload()), wantErr: "does not match key"},
		{name: "wrong issuer", token: mut(func(p map[string]any) { p["iss"] = "https://idp.other.svc" }), wantErr: "unexpected issuer"},
		{name: "wrong audience", token: mut(func(p map[string]any) { p["aud"] = []string{"other-aud"} }), wantErr: "audience"},
		{name: "missing jti", token: mut(func(p map[string]any) { delete(p, "jti") }), wantErr: "missing jti"},
		{name: "missing exp", token: mut(func(p map[string]any) { delete(p, "exp") }), wantErr: "missing required exp, nbf, or iat"},
		{name: "missing nbf", token: mut(func(p map[string]any) { delete(p, "nbf") }), wantErr: "missing required exp, nbf, or iat"},
		{name: "missing iat", token: mut(func(p map[string]any) { delete(p, "iat") }), wantErr: "missing required exp, nbf, or iat"},
		{name: "non-positive nbf", token: mut(func(p map[string]any) { p["nbf"] = 0 }), wantErr: "positive timestamps"},
		{name: "nbf after exp", token: mut(func(p map[string]any) {
			p["iat"] = f.now.Add(-60 * time.Second).Unix()
			p["exp"] = f.now.Add(-30 * time.Second).Unix()
			p["nbf"] = f.now.Add(30 * time.Second).Unix()
		}), wantErr: "nbf must not be after exp"},
		{name: "exp not after iat", token: mut(func(p map[string]any) { p["exp"] = p["iat"] }), wantErr: "exp must be after iat"},
		{name: "expired token", token: mut(func(p map[string]any) {
			p["iat"] = f.now.Add(-10 * time.Minute).Unix()
			p["exp"] = f.now.Add(-2 * time.Minute).Unix()
		}), wantErr: "expired"},
		{name: "nbf in future", token: mut(func(p map[string]any) {
			p["nbf"] = f.now.Add(2 * time.Minute).Unix()
		}), wantErr: "not valid yet"},
		{name: "iat in future", token: mut(func(p map[string]any) {
			p["iat"] = f.now.Add(2 * time.Minute).Unix()
			p["exp"] = f.now.Add(10 * time.Minute).Unix()
		}), wantErr: "issued in the future"},
		{name: "worker-for-actor token rejected", token: mut(func(p map[string]any) {
			delete(p, "actor.ate.dev")
			p["sub"] = "worker-for-actor/" + f.atespace + "/" + f.actorName
			p["worker-for-actor.ate.dev"] = map[string]any{
				"atespace":  f.atespace,
				"actorName": f.actorName,
				"actorUID":  f.actorUID,
				"node":      "node-1",
			}
		}), wantErr: "worker-for-actor tokens are not accepted"},
		{name: "dual actor and worker-for-actor claims rejected", token: mut(func(p map[string]any) {
			p["worker-for-actor.ate.dev"] = map[string]any{
				"atespace":  f.atespace,
				"actorName": f.actorName,
				"actorUID":  f.actorUID,
				"node":      "node-1",
			}
		}), wantErr: "worker-for-actor tokens are not accepted"},
		{name: "missing actor.ate.dev claim", token: mut(func(p map[string]any) { delete(p, "actor.ate.dev") }), wantErr: "missing actor.ate.dev"},
		{name: "actor claim sets node", token: mut(func(p map[string]any) {
			p["actor.ate.dev"] = map[string]any{
				"atespace":  f.atespace,
				"actorName": f.actorName,
				"actorUID":  f.actorUID,
				"node":      "unexpected-node",
			}
		}), wantErr: "must not set node"},
		{name: "subject mismatch", token: mut(func(p map[string]any) { p["sub"] = "actor/other/agent" }), wantErr: "does not match actor claim"},
		{name: "cross-atespace token rejected", token: mut(func(p map[string]any) {
			p["sub"] = "actor/scion-other/" + f.actorName
			p["actor.ate.dev"] = map[string]any{
				"atespace":  "scion-other",
				"actorName": f.actorName,
				"actorUID":  f.actorUID,
			}
		}), wantErr: "does not match this actor"},
		{name: "cross-actor name rejected", token: mut(func(p map[string]any) {
			p["sub"] = "actor/" + f.atespace + "/other-agent"
			p["actor.ate.dev"] = map[string]any{
				"atespace":  f.atespace,
				"actorName": "other-agent",
				"actorUID":  f.actorUID,
			}
		}), wantErr: "does not match this actor"},
		{name: "cross-incarnation UID mismatch rejected", token: mut(func(p map[string]any) {
			p["actor.ate.dev"] = map[string]any{
				"atespace":  f.atespace,
				"actorName": f.actorName,
				"actorUID":  "99999999-9999-9999-9999-999999999999",
			}
		}), wantErr: "does not match this actor"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := v.Verify(tc.token)
			if err == nil {
				t.Fatalf("Verify() = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Verify() err = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if len(tc.token) >= 16 && strings.Contains(err.Error(), tc.token) {
				t.Errorf("Verify() leaked raw bearer token in error message: %q", err.Error())
			}
			if v.VerifyNonce(tc.token) {
				t.Errorf("VerifyNonce() = true, want false")
			}
		})
	}
}

func TestActorJWTNonceVerifier_MetadataFileSafety(t *testing.T) {
	f := newTestActorJWTFixture(t)
	v := f.newVerifier(t)
	validTok := signTestJWT(t, jose.ES256, f.ecKey, f.ecKID, "JWT", f.validPayload())

	t.Run("missing metadata file fails closed", func(t *testing.T) {
		dir := realTempDir(t)
		v2, err := NewActorJWTNonceVerifier(ActorJWTVerifierConfig{
			Issuer:           f.issuer,
			Audience:         f.audience,
			JWKSJSON:         f.jwksJSON,
			ActorMetadataDir: dir,
			Now:              func() time.Time { return f.now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := v2.Verify(validTok); err == nil || !strings.Contains(err.Error(), "read projected actor metadata") {
			t.Fatalf("Verify() err = %v, want metadata read failure", err)
		}
	})

	t.Run("empty metadata file fails closed", func(t *testing.T) {
		f.writeMetadata(t, f.atespace, f.actorName, "   \n")
		if err := v.Verify(validTok); err == nil || !strings.Contains(err.Error(), "uid is empty") {
			t.Fatalf("Verify() err = %v, want uid is empty", err)
		}
		f.writeMetadata(t, f.atespace, f.actorName, f.actorUID)
	})

	t.Run("symlink metadata file rejected", func(t *testing.T) {
		dir := realTempDir(t)
		realFile := filepath.Join(realTempDir(t), "real-uid")
		if err := os.WriteFile(realFile, []byte(f.actorUID), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "atespace"), []byte(f.atespace), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "name"), []byte(f.actorName), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realFile, filepath.Join(dir, "uid")); err != nil {
			t.Fatal(err)
		}
		v2, err := NewActorJWTNonceVerifier(ActorJWTVerifierConfig{
			Issuer:           f.issuer,
			Audience:         f.audience,
			JWKSJSON:         f.jwksJSON,
			ActorMetadataDir: dir,
			Now:              func() time.Time { return f.now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := v2.Verify(validTok); err == nil || !strings.Contains(err.Error(), "read projected actor metadata") {
			t.Fatalf("Verify() err = %v, want dirfd symlink rejection", err)
		}
	})

	t.Run("symlinked parent metadata directory rejected", func(t *testing.T) {
		parent := realTempDir(t)
		realDir := filepath.Join(parent, "real")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for k, val := range map[string]string{"atespace": f.atespace, "name": f.actorName, "uid": f.actorUID} {
			if err := os.WriteFile(filepath.Join(realDir, k), []byte(val), 0o444); err != nil {
				t.Fatal(err)
			}
		}
		linkDir := filepath.Join(parent, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		v2, err := NewActorJWTNonceVerifier(ActorJWTVerifierConfig{
			Issuer:           f.issuer,
			Audience:         f.audience,
			JWKSJSON:         f.jwksJSON,
			ActorMetadataDir: linkDir,
			Now:              func() time.Time { return f.now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := v2.Verify(validTok); err == nil || !strings.Contains(err.Error(), "read projected actor metadata") {
			t.Fatalf("Verify() err = %v, want symlinked parent rejection", err)
		}
	})

	t.Run("FIFO metadata file rejected without blocking", func(t *testing.T) {
		dir := realTempDir(t)
		if err := os.WriteFile(filepath.Join(dir, "atespace"), []byte(f.atespace), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "name"), []byte(f.actorName), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(dir, "uid"), 0o600); err != nil {
			t.Fatal(err)
		}
		v2, err := NewActorJWTNonceVerifier(ActorJWTVerifierConfig{
			Issuer:           f.issuer,
			Audience:         f.audience,
			JWKSJSON:         f.jwksJSON,
			ActorMetadataDir: dir,
			Now:              func() time.Time { return f.now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := v2.Verify(validTok); err == nil || !strings.Contains(err.Error(), "read projected actor metadata") {
			t.Fatalf("Verify() err = %v, want FIFO rejection", err)
		}
	})
}

func TestActorJWTNonceVerifier_SkipsUnsupportedPublicJWKInSet(t *testing.T) {
	f := newTestActorJWTFixture(t)
	validEntry, err := json.Marshal(jose.JSONWebKey{Key: &f.ecKey.PublicKey, KeyID: f.ecKID, Algorithm: string(jose.ES256), Use: "sig"})
	if err != nil {
		t.Fatal(err)
	}
	mixedJWKS := []byte(`{"keys":[` +
		`{"kty":"OKP","crv":"X25519","kid":"x25519-1","x":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},` +
		`{"kty":"EC","crv":"P-256","kid":"enc-ops","key_ops":["encrypt"],"x":"AAAA","y":"BBBB"},` +
		string(validEntry) + `]}`)
	v, err := NewActorJWTNonceVerifier(ActorJWTVerifierConfig{
		Issuer:           f.issuer,
		Audience:         f.audience,
		JWKSJSON:         mixedJWKS,
		ActorMetadataDir: f.metadataDir,
		Now:              func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("NewActorJWTNonceVerifier(mixed JWKS) err: %v", err)
	}
	tok := signTestJWT(t, jose.ES256, f.ecKey, f.ecKID, "JWT", f.validPayload())
	if err := v.Verify(tok); err != nil {
		t.Fatalf("Verify() err: %v", err)
	}
}

func TestNewActorJWTNonceVerifier_ConfigValidation(t *testing.T) {
	f := newTestActorJWTFixture(t)
	privJWKS, _ := json.Marshal(jose.JSONWebKeySet{
		Keys: []jose.JSONWebKey{{Key: f.ecKey, KeyID: "priv"}},
	})

	cases := []struct {
		name    string
		cfg     ActorJWTVerifierConfig
		wantErr string
	}{
		{name: "empty issuer", cfg: ActorJWTVerifierConfig{JWKSJSON: f.jwksJSON}, wantErr: "issuer is required"},
		{name: "http issuer", cfg: ActorJWTVerifierConfig{Issuer: "http://idp.ate-system.svc", JWKSJSON: f.jwksJSON}, wantErr: "must be https://"},
		{name: "issuer with path", cfg: ActorJWTVerifierConfig{Issuer: "https://idp.ate-system.svc/x", JWKSJSON: f.jwksJSON}, wantErr: "must be https://"},
		{name: "issuer with empty port", cfg: ActorJWTVerifierConfig{Issuer: "https://idp.ate-system.svc:", JWKSJSON: f.jwksJSON}, wantErr: "empty port"},
		{name: "issuer with zero port", cfg: ActorJWTVerifierConfig{Issuer: "https://idp.ate-system.svc:0", JWKSJSON: f.jwksJSON}, wantErr: "invalid port"},
		{name: "issuer with out-of-range port", cfg: ActorJWTVerifierConfig{Issuer: "https://idp.ate-system.svc:99999", JWKSJSON: f.jwksJSON}, wantErr: "out of range"},
		{name: "empty jwks", cfg: ActorJWTVerifierConfig{Issuer: f.issuer}, wantErr: "JWKS is required"},
		{name: "private key in jwks", cfg: ActorJWTVerifierConfig{Issuer: f.issuer, JWKSJSON: privJWKS}, wantErr: "not a public key"},
		{name: "relative metadata dir rejected", cfg: ActorJWTVerifierConfig{Issuer: f.issuer, JWKSJSON: f.jwksJSON, ActorMetadataDir: "relative/dir"}, wantErr: "must be an absolute path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewActorJWTNonceVerifier(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("NewActorJWTNonceVerifier() err = %v, want %q", err, tc.wantErr)
			}
		})
	}

	// Invalid RSA exponents (E=1, E=2, even E=4, E > 2^31-1) must all be rejected.
	rsaMod := base64.RawURLEncoding.EncodeToString(f.rsaKey.N.Bytes())
	for _, tc := range []struct {
		name string
		exp  []byte
	}{
		{name: "E=1", exp: []byte{1}},
		{name: "E=2", exp: []byte{2}},
		{name: "even E=4", exp: []byte{4}},
		{name: "E>2^31-1", exp: []byte{0x80, 0x00, 0x00, 0x01}},
	} {
		t.Run("invalid RSA exponent "+tc.name, func(t *testing.T) {
			badJWKS := []byte(`{"keys":[{"kty":"RSA","kid":"bad-rsa","alg":"RS256","use":"sig","n":"` + rsaMod + `","e":"` + base64.RawURLEncoding.EncodeToString(tc.exp) + `"}]}`)
			if _, err := NewActorJWTNonceVerifier(ActorJWTVerifierConfig{
				Issuer:           f.issuer,
				JWKSJSON:         badJWKS,
				ActorMetadataDir: f.metadataDir,
			}); err == nil {
				t.Fatalf("NewActorJWTNonceVerifier(RSA %s) = nil, want error", tc.name)
			}
		})
	}
}

func TestDenyAllNonceVerifier(t *testing.T) {
	var d DenyAllNonceVerifier
	for _, tok := range []string{"", "anything", "eyJhbGciOiJFUzI1NiJ9.e30.sig"} {
		if d.VerifyNonce(tok) {
			t.Errorf("DenyAllNonceVerifier.VerifyNonce(%q) = true, want false", tok)
		}
	}
}

// signRawHeaderES256JWT signs payload with a real ES256 signature over an
// arbitrary protected header JSON map, allowing tests to verify that tokens
// with otherwise-valid signatures and claims are rejected solely because of
// disallowed JOSE header parameters.
func signRawHeaderES256JWT(t *testing.T, key *ecdsa.PrivateKey, hdr map[string]any, payload map[string]any) string {
	t.Helper()
	rawHdr, err := json.Marshal(hdr)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(rawHdr) + "." + base64.RawURLEncoding.EncodeToString(rawPayload)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatalf("ecdsa.Sign: %v", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestActorJWTNonceVerifier_RejectsDisallowedProtectedHeaders(t *testing.T) {
	f := newTestActorJWTFixture(t)
	v := f.newVerifier(t)

	// Positive control: signRawHeaderES256JWT produces a valid token accepted by Verify.
	cleanTok := signRawHeaderES256JWT(t, f.ecKey, map[string]any{
		"alg": "ES256",
		"typ": "JWT",
		"kid": f.ecKID,
	}, f.validPayload())
	if err := v.Verify(cleanTok); err != nil {
		t.Fatalf("control Verify(cleanTok) unexpected error: %v", err)
	}

	// Self-signed DER cert so go-jose ParseSigned accepts x5c and reaches our header check.
	certTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-actor-jwt"},
		NotBefore:    f.now.Add(-time.Hour),
		NotAfter:     f.now.Add(time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, certTmpl, certTmpl, &f.ecKey.PublicKey, f.ecKey)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	embeddedPubJWK := jose.JSONWebKey{Key: &f.ecKey.PublicKey, KeyID: f.ecKID, Algorithm: string(jose.ES256), Use: "sig"}

	cases := []struct {
		name    string
		extra   map[string]any
		wantErr string
	}{
		{name: "jwk embedded public key", extra: map[string]any{"jwk": embeddedPubJWK}, wantErr: "unexpected JWT jwk header"},
		{name: "jwk null", extra: map[string]any{"jwk": nil}, wantErr: "unexpected JWT jwk header"},
		{name: "jku URL", extra: map[string]any{"jku": "https://attacker.example/jwks.json"}, wantErr: "unexpected JWT jku header"},
		{name: "jku null", extra: map[string]any{"jku": nil}, wantErr: "unexpected JWT jku header"},
		{name: "x5u URL", extra: map[string]any{"x5u": "https://attacker.example/cert.pem"}, wantErr: "unexpected JWT x5u header"},
		{name: "x5u null", extra: map[string]any{"x5u": nil}, wantErr: "unexpected JWT x5u header"},
		{name: "x5c valid DER cert", extra: map[string]any{"x5c": []string{base64.StdEncoding.EncodeToString(certDER)}}, wantErr: "unexpected JWT x5c header"},
		{name: "x5c empty array", extra: map[string]any{"x5c": []string{}}, wantErr: "unexpected JWT x5c header"},
		{name: "x5c null", extra: map[string]any{"x5c": nil}, wantErr: "unexpected JWT x5c header"},
		{name: "crit non-empty b64", extra: map[string]any{"crit": []string{"b64"}, "b64": true}, wantErr: "unexpected JWT crit header"},
		{name: "crit empty array", extra: map[string]any{"crit": []string{}}, wantErr: "unexpected JWT crit header"},
		{name: "crit null", extra: map[string]any{"crit": nil}, wantErr: "unexpected JWT crit header"},
		{name: "b64 true", extra: map[string]any{"b64": true}, wantErr: "unexpected JWT b64 header"},
		{name: "b64 null", extra: map[string]any{"b64": nil}, wantErr: "unexpected JWT b64 header"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hdr := map[string]any{
				"alg": "ES256",
				"typ": "JWT",
				"kid": f.ecKID,
			}
			for k, val := range tc.extra {
				hdr[k] = val
			}
			tok := signRawHeaderES256JWT(t, f.ecKey, hdr, f.validPayload())
			err := v.Verify(tok)
			if err == nil {
				t.Fatalf("Verify(%s) = nil, want error containing %q", tc.name, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Verify(%s) err = %v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}
}
