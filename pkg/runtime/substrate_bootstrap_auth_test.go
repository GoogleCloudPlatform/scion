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

package runtime

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	stdlog "log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	sciontoolsubstrate "github.com/GoogleCloudPlatform/scion/pkg/sciontool/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

type testActorJWTAuthority struct {
	issuer   string
	kid      string
	key      *ecdsa.PrivateKey
	jwksJSON []byte
	provider *substrate.StaticActorJWKSProvider
	jtiSeq   atomic.Int64
}

func newTestActorJWTAuthority(issuer, kid string) (*testActorJWTAuthority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	rawJWKS, err := json.Marshal(jose.JSONWebKeySet{
		Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: kid, Algorithm: string(jose.ES256), Use: "sig"}},
	})
	if err != nil {
		return nil, err
	}
	provider, err := substrate.NewStaticActorJWKSProvider(issuer, rawJWKS)
	if err != nil {
		return nil, err
	}
	_, canon, err := provider.JWKS(context.Background())
	if err != nil {
		return nil, err
	}
	return &testActorJWTAuthority{
		issuer:   issuer,
		kid:      kid,
		key:      key,
		jwksJSON: canon,
		provider: provider,
	}, nil
}

func (a *testActorJWTAuthority) mint(atespace, actorName, actorUID string, audiences []string, ttlSeconds int64) (string, error) {
	if ttlSeconds <= 0 {
		ttlSeconds = 300
	}
	now := time.Now().UTC()
	payload := map[string]any{
		"iss": a.issuer,
		"sub": "actor/" + atespace + "/" + actorName,
		"aud": audiences,
		"iat": now.Unix(),
		"nbf": now.Add(-5 * time.Minute).Unix(),
		"exp": now.Add(time.Duration(ttlSeconds) * time.Second).Unix(),
		"jti": fmt.Sprintf("test-jti-%d", a.jtiSeq.Add(1)),
		"actor.ate.dev": map[string]any{
			"atespace":  atespace,
			"actorName": actorName,
			"actorUID":  actorUID,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.ES256, Key: a.key},
		(&jose.SignerOptions{}).WithHeader("kid", a.kid).WithType("JWT"),
	)
	if err != nil {
		return "", err
	}
	obj, err := signer.Sign(raw)
	if err != nil {
		return "", err
	}
	return obj.CompactSerialize()
}

var (
	sharedActorJWTAuthOnce sync.Once
	sharedActorJWTAuthInst *testActorJWTAuthority
	sharedActorJWTAuthErr  error
)

func testSharedActorJWTAuthority(t *testing.T) *testActorJWTAuthority {
	t.Helper()
	sharedActorJWTAuthOnce.Do(func() {
		sharedActorJWTAuthInst, sharedActorJWTAuthErr = newTestActorJWTAuthority("https://idp.ate-system.svc", "test-kid-1")
	})
	if sharedActorJWTAuthErr != nil {
		t.Fatalf("init shared test actor JWT authority: %v", sharedActorJWTAuthErr)
	}
	return sharedActorJWTAuthInst
}

func testActorJWTBootstrapTemplateAuth(t *testing.T) bootstrapTemplateAuth {
	t.Helper()
	auth := testSharedActorJWTAuthority(t)
	return bootstrapTemplateAuth{
		Mode:     config.SubstrateBootstrapAuthActorJWT,
		Issuer:   auth.issuer,
		Audience: substrateenv.BootstrapJWTAudienceDefault,
		JWKSJSON: string(auth.jwksJSON),
	}
}

func realBootstrapTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	return resolved
}

func writeTestActorMetadataFiles(t *testing.T, dir, atespace, name, uid string) {
	t.Helper()
	for k, v := range map[string]string{
		"atespace": atespace,
		"name":     name,
		"uid":      uid,
	} {
		p := filepath.Join(dir, k)
		_ = os.Remove(p)
		if err := os.WriteFile(p, []byte(v), 0o444); err != nil {
			t.Fatalf("write metadata %s: %v", k, err)
		}
	}
}

func preserveDefaultSlog(t *testing.T) {
	t.Helper()
	origDefault := slog.Default()
	origWriter, origFlags := stdlog.Writer(), stdlog.Flags()
	t.Cleanup(func() {
		slog.SetDefault(origDefault)
		stdlog.SetOutput(origWriter)
		stdlog.SetFlags(origFlags)
	})
}

// TestSubstrateBootstrapAuth_EndToEndRealControlServer exercises the full
// MintActorJwt bootstrap authentication path end-to-end:
//   - real SubstrateRuntime.Run minting a per-actor ES256 JWT via ControlClient.MintActorJwt
//   - real ActorTemplate emission (ActorMetadataDataSource + SCION_SUBSTRATE_BOOTSTRAP_JWT_*)
//   - real sciontool/substrate.Server configured with ActorJWTNonceVerifier reading
//     projected /run/ate/actor/{atespace,name,uid}
//   - verifies forged, wrong-audience, and cross-actor tokens are rejected with 401
//     without consuming the single-shot slot, while the real minted token succeeds
//     with 200 and replay returns 409.
func TestSubstrateBootstrapAuth_EndToEndRealControlServer(t *testing.T) {
	preserveDefaultSlog(t)
	resetSubstrateAgentStateForTest(t)
	t.Cleanup(sciontoolsubstrate.SetPrivateRootTmpDirForTest(t.TempDir()))
	auth := testSharedActorJWTAuthority(t)

	cfg := testSubstrateRunConfig()
	atespace := substrateAtespaceName(cfg.ProjectID)
	metadataDir := realBootstrapTempDir(t)
	actorName := "scion-11111111-1111-4111-8111-111111111111"
	writeTestActorMetadataFiles(t, metadataDir, atespace, actorName, fakeActorUID)

	verifier, err := sciontoolsubstrate.NewActorJWTNonceVerifier(sciontoolsubstrate.ActorJWTVerifierConfig{
		Issuer:           auth.issuer,
		Audience:         substrateenv.BootstrapJWTAudienceDefault,
		JWKSJSON:         auth.jwksJSON,
		ActorMetadataDir: metadataDir,
	})
	if err != nil {
		t.Fatalf("NewActorJWTNonceVerifier: %v", err)
	}

	initCalled := make(chan struct{}, 1)
	controlSrv := sciontoolsubstrate.NewServer(
		sciontoolsubstrate.WithChownOwner(-1, -1),
		sciontoolsubstrate.WithNonceVerifier(verifier),
		sciontoolsubstrate.WithInitRunner(func(argv []string, forwardTermSignal bool) int {
			initCalled <- struct{}{}
			return 0
		}),
	)
	httpSrv := httptest.NewServer(controlSrv.Handler())
	defer httpSrv.Close()

	postRawBootstrap := func(bearer string) int {
		body, _ := json.Marshal(sciontoolsubstrate.BootstrapRequest{
			StartCmd:     "true",
			ControlToken: "attacker-control-token",
		})
		req, err := http.NewRequest(http.MethodPost, httpSrv.URL+substrateBootstrapPath, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// 1. Forged token rejected with 401.
	if code := postRawBootstrap("forged-token"); code != http.StatusUnauthorized {
		t.Fatalf("forged bootstrap status = %d, want 401", code)
	}
	// 2. Validly signed token for wrong audience rejected with 401.
	wrongAudTok, err := auth.mint(atespace, actorName, fakeActorUID, []string{"wrong-audience"}, 300)
	if err != nil {
		t.Fatal(err)
	}
	if code := postRawBootstrap(wrongAudTok); code != http.StatusUnauthorized {
		t.Fatalf("wrong-audience bootstrap status = %d, want 401", code)
	}
	// 3. Validly signed token for wrong actor UID rejected with 401.
	wrongUIDTok, err := auth.mint(atespace, actorName, "different-uid", []string{substrateenv.BootstrapJWTAudienceDefault}, 300)
	if err != nil {
		t.Fatal(err)
	}
	if code := postRawBootstrap(wrongUIDTok); code != http.StatusUnauthorized {
		t.Fatalf("wrong-UID bootstrap status = %d, want 401", code)
	}

	// 4. Real broker Run mints the matching actor JWT and succeeds.
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	var createdTmpl *ateapipb.ActorTemplate
	origCreateTmpl := fc.createActorTemplate
	fc.createActorTemplate = func(req *ateapipb.CreateActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		createdTmpl = proto.Clone(req.GetActorTemplate()).(*ateapipb.ActorTemplate)
		return origCreateTmpl(req)
	}
	var mintedToken string
	fc.mintActorJwt = func(req *ateapipb.MintActorJwtRequest) (*ateapipb.MintActorJwtResponse, error) {
		if len(req.GetAudiences()) != 1 || req.GetAudiences()[0] != substrateenv.BootstrapJWTAudienceDefault {
			t.Errorf("MintActorJwt audiences = %v, want [%q]", req.GetAudiences(), substrateenv.BootstrapJWTAudienceDefault)
		}
		tok, merr := auth.mint(req.GetActor().GetAtespace(), req.GetActor().GetName(), fakeActorUID, req.GetAudiences(), req.GetExpirationSeconds())
		if merr != nil {
			return nil, merr
		}
		mintedToken = tok
		return &ateapipb.MintActorJwtResponse{ActorJwt: tok}, nil
	}

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(httpSrv.URL), nil, config.V1SubstrateConfig{
		SnapshotStorage: "gs://bucket/prefix/",
	})
	rt.SetActorJWKSProviderForTest(auth.provider)
	rt.newActorName = func() string { return actorName }

	id, err := rt.Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() with real ActorJWTNonceVerifier failed: %v", err)
	}
	if id != atespace+"/"+actorName {
		t.Errorf("Run() id = %q, want %q", id, atespace+"/"+actorName)
	}
	if createdTmpl == nil {
		t.Fatal("CreateActorTemplate was not called")
	}
	select {
	case <-initCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("real control server did not invoke init runner")
	}

	// 5. Replaying the valid minted token is rejected with 409.
	if code := postRawBootstrap(mintedToken); code != http.StatusConflict {
		t.Fatalf("replay bootstrap status = %d, want 409", code)
	}
}

func TestSubstrateBootstrapAuth_MintActorJwtPermissionDeniedIsActionable(t *testing.T) {
	rec := &callRecorder{}
	rt, fc, _, closeSrv := newTestSubstrateHarness(t, rec)
	defer closeSrv()

	fc.mintActorJwt = func(*ateapipb.MintActorJwtRequest) (*ateapipb.MintActorJwtResponse, error) {
		return nil, status.Error(codes.PermissionDenied, "caller is not authorized as egress_gateway")
	}

	_, err := rt.Run(context.Background(), testSubstrateRunConfig())
	if err == nil {
		t.Fatal("Run() = nil, want PermissionDenied error")
	}
	for _, want := range []string{
		"MintActorJwt",
		"api_client_cert_file",
		"--egress-gateway-spiffe-id",
		"ATE_EGRESS_GATEWAY_EXTRA_SPIFFE_IDS",
		config.SubstrateBootstrapAuthFirstWins,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing actionable hint %q", err.Error(), want)
		}
	}
	// Cleanup must delete the actor and egress policy when MintActorJwt fails.
	calls := strings.Join(rec.list(), ",")
	if !strings.Contains(calls, "DeleteActor") || !strings.Contains(calls, "DeleteActorEgressPolicy") {
		t.Errorf("expected actor + egress cleanup after MintActorJwt failure; calls=%s", calls)
	}
}

func TestSubstrateBootstrapAuth_MintedJWTNeverLeaksInErrors(t *testing.T) {
	resetSubstrateAgentStateForTest(t)
	auth := testSharedActorJWTAuthority(t)
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)

	var mintedJWT string
	fc.mintActorJwt = func(req *ateapipb.MintActorJwtRequest) (*ateapipb.MintActorJwtResponse, error) {
		tok, err := auth.mint(req.GetActor().GetAtespace(), req.GetActor().GetName(), fakeActorUID, req.GetAudiences(), req.GetExpirationSeconds())
		if err != nil {
			return nil, err
		}
		mintedJWT = tok
		return &ateapipb.MintActorJwtResponse{ActorJwt: tok}, nil
	}

	// Control server echoes back the Authorization header and control_token in
	// a 500 error body; SubstrateRuntime.Run must scrub both before returning.
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == substrateHealthzPath {
			_ = json.NewEncoder(w).Encode(healthzResponse{State: healthzAwaitingBootstrap})
			return
		}
		var req bootstrapRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, "echoed auth=%s ctrl=%s", r.Header.Get("Authorization"), req.ControlToken)
	}))
	defer echoSrv.Close()

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(echoSrv.URL), nil, config.V1SubstrateConfig{})
	rt.SetActorJWKSProviderForTest(auth.provider)

	_, err := rt.Run(context.Background(), testSubstrateRunConfig())
	if err == nil {
		t.Fatal("Run() = nil, want 500 error")
	}
	if mintedJWT == "" {
		t.Fatal("MintActorJwt was not called")
	}
	if strings.Contains(err.Error(), mintedJWT) {
		t.Errorf("returned error leaked raw minted JWT: %q", err.Error())
	}
}

func TestSubstrateBootstrapAuth_FirstBootstrapWinsFallback(t *testing.T) {
	resetSubstrateAgentStateForTest(t)
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	fc.mintActorJwt = func(*ateapipb.MintActorJwtRequest) (*ateapipb.MintActorJwtResponse, error) {
		t.Error("MintActorJwt must not be called in first_bootstrap_wins mode")
		return nil, status.Error(codes.Internal, "should not be called")
	}
	var createdTmpl *ateapipb.ActorTemplate
	origCreate := fc.createActorTemplate
	fc.createActorTemplate = func(req *ateapipb.CreateActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		createdTmpl = proto.Clone(req.GetActorTemplate()).(*ateapipb.ActorTemplate)
		return origCreate(req)
	}

	fa := newFakeActorServer(rec)
	srv := httptest.NewServer(fa.handler())
	defer srv.Close()

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(srv.URL), nil, config.V1SubstrateConfig{
		BootstrapAuth: config.SubstrateBootstrapAuthFirstWins,
	})
	if _, err := rt.Run(context.Background(), testSubstrateRunConfig()); err != nil {
		t.Fatalf("Run() in first_bootstrap_wins mode failed: %v", err)
	}
	if createdTmpl == nil {
		t.Fatal("CreateActorTemplate not called")
	}
	var foundAllowFirst bool
	for _, ev := range createdTmpl.GetContainers()[0].GetEnv() {
		if ev.GetName() == substrateenv.EnvBootstrapAllowFirstWins && ev.GetValue() == "1" {
			foundAllowFirst = true
		}
		if ev.GetName() == substrateenv.EnvBootstrapJWTIssuer || ev.GetName() == substrateenv.EnvBootstrapJWTJWKS {
			t.Errorf("unexpected JWT env var %q in first_bootstrap_wins template", ev.GetName())
		}
	}
	if !foundAllowFirst {
		t.Errorf("template missing %s=1", substrateenv.EnvBootstrapAllowFirstWins)
	}
	for _, v := range createdTmpl.GetVolumes() {
		if v.GetSystemInfo() != nil {
			t.Errorf("unexpected system-info volume in first_bootstrap_wins template without egress_trust_bundle")
		}
	}
}

type rotatingTestJWKSProvider struct {
	mu           sync.Mutex
	issuer       string
	current      []byte
	next         []byte
	refreshErr   error
	refreshCalls int
}

func (p *rotatingTestJWKSProvider) JWKS(context.Context) (string, []byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.issuer, append([]byte(nil), p.current...), nil
}

func (p *rotatingTestJWKSProvider) Refresh(context.Context) (string, []byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshCalls++
	if p.refreshErr != nil {
		return "", nil, p.refreshErr
	}
	p.current = append([]byte(nil), p.next...)
	return p.issuer, append([]byte(nil), p.current...), nil
}

func TestSubstrateBootstrapAuth_KeyRotationRefreshesCachedJWKS(t *testing.T) {
	preserveDefaultSlog(t)
	resetSubstrateAgentStateForTest(t)
	t.Cleanup(sciontoolsubstrate.SetPrivateRootTmpDirForTest(realBootstrapTempDir(t)))
	auth1, err := newTestActorJWTAuthority("https://idp.ate-system.svc", "kid-v1")
	if err != nil {
		t.Fatal(err)
	}
	auth2, err := newTestActorJWTAuthority("https://idp.ate-system.svc", "kid-v2")
	if err != nil {
		t.Fatal(err)
	}
	combinedRaw, err := json.Marshal(jose.JSONWebKeySet{
		Keys: []jose.JSONWebKey{
			{Key: &auth1.key.PublicKey, KeyID: auth1.kid, Algorithm: string(jose.ES256), Use: "sig"},
			{Key: &auth2.key.PublicKey, KeyID: auth2.kid, Algorithm: string(jose.ES256), Use: "sig"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	combinedCanon, _, err := substrate.CanonicalizeJWKS(combinedRaw)
	if err != nil {
		t.Fatal(err)
	}

	provider := &rotatingTestJWKSProvider{
		issuer:  auth1.issuer,
		current: auth1.jwksJSON,
		next:    combinedCanon,
	}

	cfg1 := testSubstrateRunConfig()
	atespace := substrateAtespaceName(cfg1.ProjectID)
	metadataDir := realBootstrapTempDir(t)
	writeTestActorMetadataFiles(t, metadataDir, atespace, cfg1.Name, fakeActorUID)

	var (
		activeSrvMu sync.Mutex
		activeSrv   *sciontoolsubstrate.Server
	)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		activeSrvMu.Lock()
		s := activeSrv
		activeSrvMu.Unlock()
		s.Handler().ServeHTTP(w, r)
	}))
	defer proxy.Close()

	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	var templateNames []string
	origCreate := fc.createActorTemplate
	fc.createActorTemplate = func(req *ateapipb.CreateActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		tmpl := req.GetActorTemplate()
		templateNames = append(templateNames, tmpl.GetMetadata().GetName())
		// Build a real in-actor verifier from the exact JWKS embedded in the ActorTemplate.
		var tmplJWKS string
		for _, ev := range tmpl.GetContainers()[0].GetEnv() {
			if ev.GetName() == substrateenv.EnvBootstrapJWTJWKS {
				tmplJWKS = ev.GetValue()
			}
		}
		v, verr := sciontoolsubstrate.NewActorJWTNonceVerifier(sciontoolsubstrate.ActorJWTVerifierConfig{
			Issuer:           auth1.issuer,
			Audience:         substrateenv.BootstrapJWTAudienceDefault,
			JWKSJSON:         []byte(tmplJWKS),
			ActorMetadataDir: metadataDir,
		})
		if verr != nil {
			t.Fatalf("NewActorJWTNonceVerifier from template env: %v", verr)
		}
		activeSrvMu.Lock()
		activeSrv = sciontoolsubstrate.NewServer(
			sciontoolsubstrate.WithChownOwner(-1, -1),
			sciontoolsubstrate.WithNonceVerifier(v),
			sciontoolsubstrate.WithInitRunner(func(argv []string, forwardTermSignal bool) int { return 0 }),
		)
		activeSrvMu.Unlock()
		return origCreate(req)
	}
	// Simulate atelet projecting live /run/ate/actor/{atespace,name,uid} for
	// each newly minted UUID actor on CreateActor.
	origCreateActor := fc.createActor
	fc.createActor = func(req *ateapipb.CreateActorRequest) (*ateapipb.Actor, error) {
		actor, cerr := origCreateActor(req)
		if cerr == nil {
			writeTestActorMetadataFiles(t, metadataDir,
				actor.GetMetadata().GetAtespace(),
				actor.GetMetadata().GetName(),
				actor.GetMetadata().GetUid(),
			)
		}
		return actor, cerr
	}
	// ate-api signs with rotated kid-v2 while broker cache still holds only kid-v1.
	fc.mintActorJwt = func(req *ateapipb.MintActorJwtRequest) (*ateapipb.MintActorJwtResponse, error) {
		tok, merr := auth2.mint(req.GetActor().GetAtespace(), req.GetActor().GetName(), fakeActorUID, req.GetAudiences(), req.GetExpirationSeconds())
		if merr != nil {
			return nil, merr
		}
		return &ateapipb.MintActorJwtResponse{ActorJwt: tok}, nil
	}

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(proxy.URL), nil, config.V1SubstrateConfig{})
	rt.SetActorJWKSProviderForTest(provider)

	// First Run fails with 401 + actionable signing-key rotation hint and refreshes JWKS.
	_, err = rt.Run(context.Background(), cfg1)
	if err == nil || !strings.Contains(err.Error(), "signing keys rotated") {
		t.Fatalf("first Run() err = %v, want actionable signing-key rotation 401 error", err)
	}
	provider.mu.Lock()
	refreshes := provider.refreshCalls
	provider.mu.Unlock()
	if refreshes != 1 {
		t.Fatalf("jwksProvider.Refresh calls = %d, want 1 after kid mismatch", refreshes)
	}

	// Second Run builds a new template carrying the rotated JWKS and succeeds.
	cfg2 := testSubstrateRunConfig()
	cfg2.Name = "test-agent-2"
	if _, err := rt.Run(context.Background(), cfg2); err != nil {
		t.Fatalf("second Run() after JWKS refresh err: %v", err)
	}
	if len(templateNames) != 2 || templateNames[0] == templateNames[1] {
		t.Fatalf("expected second Run after JWKS rotation to create a distinct template name, got %v", templateNames)
	}
}

func TestSubstrateBootstrapAuth_KeyRotationRefreshFailureReportedHonestly(t *testing.T) {
	preserveDefaultSlog(t)
	resetSubstrateAgentStateForTest(t)
	t.Cleanup(sciontoolsubstrate.SetPrivateRootTmpDirForTest(realBootstrapTempDir(t)))
	auth1, err := newTestActorJWTAuthority("https://idp.ate-system.svc", "kid-v1")
	if err != nil {
		t.Fatal(err)
	}
	auth2, err := newTestActorJWTAuthority("https://idp.ate-system.svc", "kid-v2")
	if err != nil {
		t.Fatal(err)
	}
	provider := &rotatingTestJWKSProvider{
		issuer:     auth1.issuer,
		current:    auth1.jwksJSON,
		refreshErr: errors.New("idp 503 unavailable"),
	}

	cfg := testSubstrateRunConfig()
	metadataDir := realBootstrapTempDir(t)

	v, err := sciontoolsubstrate.NewActorJWTNonceVerifier(sciontoolsubstrate.ActorJWTVerifierConfig{
		Issuer:           auth1.issuer,
		Audience:         substrateenv.BootstrapJWTAudienceDefault,
		JWKSJSON:         auth1.jwksJSON,
		ActorMetadataDir: metadataDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	actorSrv := httptest.NewServer(sciontoolsubstrate.NewServer(
		sciontoolsubstrate.WithChownOwner(-1, -1),
		sciontoolsubstrate.WithNonceVerifier(v),
		sciontoolsubstrate.WithInitRunner(func(argv []string, forwardTermSignal bool) int { return 0 }),
	).Handler())
	defer actorSrv.Close()

	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	origCreateActor := fc.createActor
	fc.createActor = func(req *ateapipb.CreateActorRequest) (*ateapipb.Actor, error) {
		actor, cerr := origCreateActor(req)
		if cerr == nil {
			writeTestActorMetadataFiles(t, metadataDir,
				actor.GetMetadata().GetAtespace(),
				actor.GetMetadata().GetName(),
				actor.GetMetadata().GetUid(),
			)
		}
		return actor, cerr
	}
	fc.mintActorJwt = func(req *ateapipb.MintActorJwtRequest) (*ateapipb.MintActorJwtResponse, error) {
		tok, merr := auth2.mint(req.GetActor().GetAtespace(), req.GetActor().GetName(), fakeActorUID, req.GetAudiences(), req.GetExpirationSeconds())
		if merr != nil {
			return nil, merr
		}
		return &ateapipb.MintActorJwtResponse{ActorJwt: tok}, nil
	}

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(actorSrv.URL), nil, config.V1SubstrateConfig{})
	rt.SetActorJWKSProviderForTest(provider)

	_, err = rt.Run(context.Background(), cfg)
	if err == nil {
		t.Fatal("Run() = nil, want 401 rotation + refresh failure error")
	}
	if !strings.Contains(err.Error(), "idp 503 unavailable") {
		t.Fatalf("Run() err = %v, want underlying JWKS refresh failure reported", err)
	}
	if strings.Contains(err.Error(), "the broker refreshed its cached JWKS") {
		t.Fatalf("Run() err = %v, must not falsely claim JWKS refresh succeeded", err)
	}
}

func TestSubstrateBootstrapAuth_VolumeOnlyResume401GivesActionableHint(t *testing.T) {
	preserveDefaultSlog(t)
	resetSubstrateAgentStateForTest(t)
	t.Cleanup(sciontoolsubstrate.SetPrivateRootTmpDirForTest(realBootstrapTempDir(t)))
	authOld, err := newTestActorJWTAuthority("https://idp.ate-system.svc", "kid-old")
	if err != nil {
		t.Fatal(err)
	}
	authNew, err := newTestActorJWTAuthority("https://idp.ate-system.svc", "kid-new")
	if err != nil {
		t.Fatal(err)
	}

	cfg := testSubstrateRunConfig()
	metadataDir := realBootstrapTempDir(t)

	makeOldServer := func() *httptest.Server {
		v, err := sciontoolsubstrate.NewActorJWTNonceVerifier(sciontoolsubstrate.ActorJWTVerifierConfig{
			Issuer:           authOld.issuer,
			Audience:         substrateenv.BootstrapJWTAudienceDefault,
			JWKSJSON:         authOld.jwksJSON,
			ActorMetadataDir: metadataDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		s := sciontoolsubstrate.NewServer(
			sciontoolsubstrate.WithChownOwner(-1, -1),
			sciontoolsubstrate.WithNonceVerifier(v),
			sciontoolsubstrate.WithInitRunner(func(argv []string, forwardTermSignal bool) int { return 0 }),
		)
		return httptest.NewServer(s.Handler())
	}

	srv1 := makeOldServer()
	defer srv1.Close()
	srv2 := makeOldServer()
	defer srv2.Close()

	var targetMu sync.Mutex
	activeURL := srv1.URL
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetMu.Lock()
		u := activeURL
		targetMu.Unlock()
		req, err := http.NewRequestWithContext(r.Context(), r.Method, u+r.URL.RequestURI(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		w.WriteHeader(resp.StatusCode)
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		_, _ = w.Write(buf.Bytes())
	}))
	defer proxy.Close()

	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	w.replies["CreateActor"] = func(req proto.Message) (proto.Message, error) {
		in := req.(*ateapipb.CreateActorRequest).GetActor()
		atespace := in.GetMetadata().GetAtespace()
		name := in.GetMetadata().GetName()
		writeTestActorMetadataFiles(t, metadataDir, atespace, name, fakeActorUID)
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: name, Uid: fakeActorUID},
		}, nil
	}
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
		actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
		return &ateapipb.ResumeActorResponse{
			Actor:   &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING}},
			Resumed: true,
		}, nil
	}
	useRotatedKey := false
	w.replies["MintActorJwt"] = func(req proto.Message) (proto.Message, error) {
		r := req.(*ateapipb.MintActorJwtRequest)
		signer := authOld
		if useRotatedKey {
			signer = authNew
		}
		tok, merr := signer.mint(r.GetActor().GetAtespace(), r.GetActor().GetName(), fakeActorUID, r.GetAudiences(), r.GetExpirationSeconds())
		if merr != nil {
			return nil, merr
		}
		return &ateapipb.MintActorJwtResponse{ActorJwt: tok}, nil
	}

	rt := NewSubstrateRuntimeForTest(w.client(t), substrate.NewRouterClient(proxy.URL), nil, config.V1SubstrateConfig{})
	rt.SetActorJWKSProviderForTest(authOld.provider)

	if _, err := rt.Run(context.Background(), cfg); err != nil {
		t.Fatalf("initial Run() err: %v", err)
	}

	// Simulate key retirement + volume-only resume against the old actor template.
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	useRotatedKey = true
	targetMu.Lock()
	activeURL = srv2.URL
	targetMu.Unlock()

	resumeCfg := testSubstrateRunConfig()
	resumeCfg.Resume = true
	_, err = rt.Run(context.Background(), resumeCfg)
	if err == nil || !strings.Contains(err.Error(), "delete and recreate") {
		t.Fatalf("volume-only Resume after key retirement err = %v, want actionable delete-and-recreate hint", err)
	}
}

func TestSubstrateBootstrapAuth_VolumeOnlyResumeMintsFreshActorJWT(t *testing.T) {
	preserveDefaultSlog(t)
	resetSubstrateAgentStateForTest(t)
	t.Cleanup(sciontoolsubstrate.SetPrivateRootTmpDirForTest(t.TempDir()))
	auth := testSharedActorJWTAuthority(t)

	cfg := testSubstrateRunConfig()
	metadataDir := realBootstrapTempDir(t)

	makeControlServer := func() (*sciontoolsubstrate.Server, *httptest.Server) {
		v, err := sciontoolsubstrate.NewActorJWTNonceVerifier(sciontoolsubstrate.ActorJWTVerifierConfig{
			Issuer:           auth.issuer,
			Audience:         substrateenv.BootstrapJWTAudienceDefault,
			JWKSJSON:         auth.jwksJSON,
			ActorMetadataDir: metadataDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		s := sciontoolsubstrate.NewServer(
			sciontoolsubstrate.WithChownOwner(-1, -1),
			sciontoolsubstrate.WithNonceVerifier(v),
			sciontoolsubstrate.WithInitRunner(func(argv []string, forwardTermSignal bool) int { return 0 }),
		)
		return s, httptest.NewServer(s.Handler())
	}

	// Simulate an actor whose control server restarts fresh on volume-only resume.
	var activeMu sync.Mutex
	_, srv1 := makeControlServer()
	defer srv1.Close()
	_, srv2 := makeControlServer()
	defer srv2.Close()
	activeTarget := srv1.URL

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		activeMu.Lock()
		target := activeTarget
		activeMu.Unlock()
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target+r.URL.RequestURI(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		_, _ = w.Write(buf.Bytes())
	}))
	defer proxy.Close()

	w := newWireRecorder()
	var actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
	w.replies["CreateActor"] = func(req proto.Message) (proto.Message, error) {
		in := req.(*ateapipb.CreateActorRequest).GetActor()
		atespace := in.GetMetadata().GetAtespace()
		name := in.GetMetadata().GetName()
		writeTestActorMetadataFiles(t, metadataDir, atespace, name, fakeActorUID)
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: name, Uid: fakeActorUID},
		}, nil
	}
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
		actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
		return &ateapipb.ResumeActorResponse{
			Actor:   &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING}},
			Resumed: true,
		}, nil
	}
	var mintCount atomic.Int32
	w.replies["MintActorJwt"] = func(req proto.Message) (proto.Message, error) {
		r := req.(*ateapipb.MintActorJwtRequest)
		mintCount.Add(1)
		tok, merr := auth.mint(r.GetActor().GetAtespace(), r.GetActor().GetName(), fakeActorUID, r.GetAudiences(), r.GetExpirationSeconds())
		if merr != nil {
			return nil, merr
		}
		return &ateapipb.MintActorJwtResponse{ActorJwt: tok}, nil
	}

	rt := NewSubstrateRuntimeForTest(w.client(t), substrate.NewRouterClient(proxy.URL), nil, config.V1SubstrateConfig{})
	rt.SetActorJWKSProviderForTest(auth.provider)

	if _, err := rt.Run(context.Background(), cfg); err != nil {
		t.Fatalf("initial Run() err: %v", err)
	}
	if mintCount.Load() != 1 {
		t.Fatalf("mintCount after initial Run = %d, want 1", mintCount.Load())
	}

	// Switch backend to fresh unbootstrapped server (volume-only resume).
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	activeMu.Lock()
	activeTarget = srv2.URL
	activeMu.Unlock()

	resumeCfg := testSubstrateRunConfig()
	resumeCfg.Resume = true
	if _, err := rt.Run(context.Background(), resumeCfg); err != nil {
		t.Fatalf("volume-only Resume Run() err: %v", err)
	}
	if mintCount.Load() != 2 {
		t.Fatalf("mintCount after volume-only resume = %d, want 2", mintCount.Load())
	}
}

func TestBuildBootstrapEnv_StripsBootstrapAuthEnvVars(t *testing.T) {
	cfg := RunConfig{
		UnixUsername: "scion",
		Env: []string{
			substrateenv.EnvBootstrapJWTIssuer + "=https://evil.example",
			substrateenv.EnvBootstrapAllowFirstWins + "=1",
		},
		ResolvedAuth: &api.ResolvedAuth{
			EnvVars: map[string]string{
				substrateenv.EnvBootstrapJWTAudience: "evil-aud",
			},
		},
		ResolvedSecrets: []api.ResolvedSecret{
			{Name: "jwks-override", Type: "environment", Target: substrateenv.EnvBootstrapJWTJWKS, Value: `{"keys":[]}`},
		},
	}

	env := buildBootstrapEnv(cfg)
	for _, k := range substrateenv.BootstrapAuthEnvVarNames {
		if v, ok := env[k]; ok {
			t.Errorf("buildBootstrapEnv retained protected bootstrap auth var %s=%q", k, v)
		}
	}
}

func TestBuildActorTemplate_ActorJWTAndEgressTrustBundleCombined(t *testing.T) {
	image := "repo/image@sha256:" + strings.Repeat("d", 64)
	auth := testActorJWTBootstrapTemplateAuth(t)

	t.Run("actor_jwt alone mounts system-info with ActorMetadataDataSource", func(t *testing.T) {
		tmpl := mustBuildActorTemplateWithAuth(t, "scion-test", "scion-jwt1", image, config.V1SubstrateConfig{}, nil, auth)
		var sysVol *ateapipb.SystemInfoVolumeSource
		for _, v := range tmpl.GetVolumes() {
			if v.GetName() == "system-info" {
				sysVol = v.GetSystemInfo()
			}
		}
		if sysVol == nil {
			t.Fatal("expected system-info volume for actor_jwt")
		}
		if len(sysVol.GetDataSources()) != 1 || sysVol.GetDataSources()[0].GetActorMetadata() == nil {
			t.Fatalf("DataSources = %v, want single ActorMetadataDataSource", sysVol.GetDataSources())
		}
		items := sysVol.GetDataSources()[0].GetActorMetadata().GetItems()
		if len(items) != 3 {
			t.Fatalf("ActorMetadata items = %d, want 3", len(items))
		}
		envMap := make(map[string]string)
		for _, e := range tmpl.GetContainers()[0].GetEnv() {
			envMap[e.GetName()] = e.GetValue()
		}
		if envMap[substrateenv.EnvBootstrapJWTIssuer] != auth.Issuer ||
			envMap[substrateenv.EnvBootstrapJWTAudience] != auth.Audience ||
			envMap[substrateenv.EnvBootstrapJWTJWKS] != auth.JWKSJSON {
			t.Errorf("unexpected bootstrap JWT env vars: %v", envMap)
		}
	})

	t.Run("actor_jwt combined with egress_trust_bundle shares one system-info volume", func(t *testing.T) {
		sc := config.V1SubstrateConfig{EgressTrustBundle: "egress-mitm.ate.dev"}
		tmpl := mustBuildActorTemplateWithAuth(t, "scion-test", "scion-jwt2", image, sc, nil, auth)
		var sysCount int
		var sysVol *ateapipb.SystemInfoVolumeSource
		for _, v := range tmpl.GetVolumes() {
			if v.GetName() == "system-info" {
				sysCount++
				sysVol = v.GetSystemInfo()
			}
		}
		if sysCount != 1 || sysVol == nil {
			t.Fatalf("expected exactly one system-info volume, got %d", sysCount)
		}
		if len(sysVol.GetDataSources()) != 2 ||
			sysVol.GetDataSources()[0].GetTrustBundle() == nil ||
			sysVol.GetDataSources()[1].GetActorMetadata() == nil {
			t.Fatalf("DataSources = %v, want [TrustBundle, ActorMetadata]", sysVol.GetDataSources())
		}
		var mountCount int
		for _, m := range tmpl.GetContainers()[0].GetVolumeMounts() {
			if m.GetName() == "system-info" && m.GetMountPath() == substrateenv.SystemInfoMountPath {
				mountCount++
			}
		}
		if mountCount != 1 {
			t.Fatalf("system-info mount count = %d, want 1", mountCount)
		}
	})

	t.Run("substrateTemplateName changes across auth mode, issuer, audience, and JWKS", func(t *testing.T) {
		sc := config.V1SubstrateConfig{}
		base := substrateTemplateName(image, sc, nil, auth)

		firstWins := substrateTemplateName(image, sc, nil, bootstrapTemplateAuth{Mode: config.SubstrateBootstrapAuthFirstWins})
		if firstWins == base {
			t.Error("template name did not change between actor_jwt and first_bootstrap_wins")
		}

		diffIss := auth
		diffIss.Issuer = "https://idp.other.svc"
		if substrateTemplateName(image, sc, nil, diffIss) == base {
			t.Error("template name did not change when issuer changed")
		}

		diffAud := auth
		diffAud.Audience = "other-audience"
		if substrateTemplateName(image, sc, nil, diffAud) == base {
			t.Error("template name did not change when audience changed")
		}

		auth2, err := newTestActorJWTAuthority(auth.Issuer, "kid-rotated")
		if err != nil {
			t.Fatal(err)
		}
		diffJWKS := auth
		diffJWKS.JWKSJSON = string(auth2.jwksJSON)
		if substrateTemplateName(image, sc, nil, diffJWKS) == base {
			t.Error("template name did not change when JWKS rotated")
		}
	})
}
