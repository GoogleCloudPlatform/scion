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
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
)

func TestVoiceDeps_CheckVoiceOrigin(t *testing.T) {
	mkReq := func(host string, headers map[string]string, cookieBridged bool) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/v1/voice/ws", nil)
		r.Host = host
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		if cookieBridged {
			r = r.WithContext(authctx.WithCookieBridged(r.Context()))
		}
		return r
	}

	cases := []struct {
		name string
		req  *http.Request
		want bool
	}{
		{
			name: "browser_same_origin_cookie_bridged",
			req:  mkReq("hub.example.com", map[string]string{"Origin": "https://hub.example.com", "Sec-Fetch-Site": "same-origin", "Authorization": "Bearer tok"}, true),
			want: true,
		},
		{
			name: "cli_explicit_bearer_no_origin_no_sfs",
			req:  mkReq("hub.example.com", map[string]string{"Authorization": "Bearer tok"}, false),
			want: true,
		},
		{
			name: "reject_cross_site",
			req:  mkReq("hub.example.com", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site", "Authorization": "Bearer tok"}, true),
			want: false,
		},
		{
			name: "reject_unrecognized_sfs",
			req:  mkReq("hub.example.com", map[string]string{"Origin": "https://hub.example.com", "Sec-Fetch-Site": "weird", "Authorization": "Bearer tok"}, true),
			want: false,
		},
		{
			name: "reject_null_origin",
			req:  mkReq("hub.example.com", map[string]string{"Origin": "null", "Sec-Fetch-Site": "same-origin", "Authorization": "Bearer tok"}, true),
			want: false,
		},
		{
			name: "reject_same_site_mismatched_origin",
			req:  mkReq("hub.example.com", map[string]string{"Origin": "https://other.example.com", "Sec-Fetch-Site": "same-site", "Authorization": "Bearer tok"}, true),
			want: false,
		},
		{
			name: "reject_same_origin_sfs_with_mismatched_origin_defense_in_depth",
			req:  mkReq("hub.example.com", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "same-origin", "Authorization": "Bearer tok"}, true),
			want: false,
		},
		{
			name: "reject_cookie_bridged_without_origin",
			req:  mkReq("hub.example.com", map[string]string{"Authorization": "Bearer tok"}, true),
			want: false,
		},
		{
			name: "reject_sfs_without_origin",
			req:  mkReq("hub.example.com", map[string]string{"Sec-Fetch-Site": "same-origin", "Authorization": "Bearer tok"}, false),
			want: false,
		},
		{
			name: "reject_no_origin_no_bearer",
			req:  mkReq("hub.example.com", nil, false),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkVoiceOrigin(tc.req); got != tc.want {
				t.Fatalf("checkVoiceOrigin() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVoiceDeps_AdmitAndRecheckStanding(t *testing.T) {
	userRow := &store.User{
		ID:                "u-human",
		Email:             "alice@example.com",
		DisplayName:       "Alice",
		Status:            "active",
		SessionGeneration: 5,
	}
	var lookupErr error

	hs := &hubstorefakes.HookStore{
		OnGetUser: func(_ context.Context, id string) (*store.User, error) {
			if lookupErr != nil {
				return nil, lookupErr
			}
			if userRow != nil && userRow.ID == id {
				cp := *userRow
				return &cp, nil
			}
			return nil, store.ErrNotFound
		},
	}
	srv := &Server{store: hs}
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	deps := voiceDeps{s: srv}

	// 1. Unauthenticated -> 401
	r := httptest.NewRequest(http.MethodGet, "/api/v1/voice/ws", nil)
	if res := deps.AdmitRequest(r); res.Status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", res.Status)
	}

	// 2. Non-human / scoped UAT -> 403
	human := NewAuthenticatedUser("u-human", "alice@example.com", "Alice", "admin", string(ClientTypeWeb)).WithViewAsMember()
	scopedUAT := NewScopedUserIdentity(human, "project-1", []string{"project:read"})
	rUAT := httptest.NewRequest(http.MethodGet, "/api/v1/voice/ws", nil)
	rUAT = rUAT.WithContext(contextWithIdentity(rUAT.Context(), scopedUAT))
	if res := deps.AdmitRequest(rUAT); res.Status != http.StatusForbidden {
		t.Fatalf("scoped UAT status = %d, want 403", res.Status)
	}

	// 3. Hub JWT missing session_generation -> 401 (fail closed)
	rNoGen := httptest.NewRequest(http.MethodGet, "/api/v1/voice/ws", nil)
	ctxNoGen := contextWithIdentity(rNoGen.Context(), human)
	ctxNoGen = contextWithAuthType(ctxNoGen, AuthTypeJWT)
	rNoGen = rNoGen.WithContext(ctxNoGen)
	if res := deps.AdmitRequest(rNoGen); res.Status != http.StatusUnauthorized {
		t.Fatalf("JWT missing session_generation status = %d, want 401", res.Status)
	}

	// 4. Valid human AuthenticatedUser with ViewAsMember + session_generation + expiry -> 200, live Identity preserved verbatim
	exp := time.Now().Add(time.Hour)
	rOK := httptest.NewRequest(http.MethodGet, "/api/v1/voice/ws", nil)
	ctxOK := contextWithIdentity(rOK.Context(), human)
	ctxOK = contextWithAuthType(ctxOK, AuthTypeJWT)
	ctxOK = authctx.WithSessionGeneration(ctxOK, 5)
	ctxOK = authctx.WithTokenExpiry(ctxOK, exp)
	rOK = rOK.WithContext(ctxOK)

	admit := deps.AdmitRequest(rOK)
	if admit.Status != http.StatusOK {
		t.Fatalf("valid human admit status = %d, want 200 (code=%s msg=%s)", admit.Status, admit.Code, admit.Message)
	}
	preserved, ok := admit.Snapshot.Identity.(*AuthenticatedUser)
	if !ok || !preserved.ViewAsMember() || preserved.ID() != "u-human" {
		t.Fatalf("preserved Identity = %#v, want *AuthenticatedUser with ViewAsMember=true", admit.Snapshot.Identity)
	}
	if !admit.Snapshot.HasSessionGeneration || admit.Snapshot.SessionGeneration != 5 {
		t.Fatalf("captured session_generation = (%d, %v), want (5, true)", admit.Snapshot.SessionGeneration, admit.Snapshot.HasSessionGeneration)
	}

	// 5. RecheckStanding matrix on the admitted snapshot
	if got := deps.RecheckStanding(context.Background(), admit.Snapshot); got != hubvoice.StandingAllowed {
		t.Fatalf("RecheckStanding(active) = %v, want StandingAllowed", got)
	}

	// Session generation bumped -> StandingRevoked
	userRow.SessionGeneration = 6
	if got := deps.RecheckStanding(context.Background(), admit.Snapshot); got != hubvoice.StandingRevoked {
		t.Fatalf("RecheckStanding(gen bumped) = %v, want StandingRevoked", got)
	}
	userRow.SessionGeneration = 5

	// Suspended -> StandingForbidden
	userRow.Status = "suspended"
	if got := deps.RecheckStanding(context.Background(), admit.Snapshot); got != hubvoice.StandingForbidden {
		t.Fatalf("RecheckStanding(suspended) = %v, want StandingForbidden", got)
	}
	userRow.Status = "active"

	// Store lookup fault -> StandingError (fail closed)
	lookupErr = errors.New("db unavailable")
	if got := deps.RecheckStanding(context.Background(), admit.Snapshot); got != hubvoice.StandingError {
		t.Fatalf("RecheckStanding(store fault) = %v, want StandingError", got)
	}
	lookupErr = nil

	// Deleted user -> StandingRevoked
	savedRow := userRow
	userRow = nil
	if got := deps.RecheckStanding(context.Background(), admit.Snapshot); got != hubvoice.StandingRevoked {
		t.Fatalf("RecheckStanding(deleted) = %v, want StandingRevoked", got)
	}
	userRow = savedRow

	// Expired JWT -> StandingTokenExpired
	expiredSnap := admit.Snapshot
	expiredSnap.TokenExpiry = time.Now().Add(-time.Second)
	if got := deps.RecheckStanding(context.Background(), expiredSnap); got != hubvoice.StandingTokenExpired {
		t.Fatalf("RecheckStanding(expired) = %v, want StandingTokenExpired", got)
	}

	// Experiment toggled off -> StandingExperimentDisabled
	setServerExperimentDefault(t, srv, experiments.VoiceMode, false)
	if got := deps.RecheckStanding(context.Background(), admit.Snapshot); got != hubvoice.StandingExperimentDisabled {
		t.Fatalf("RecheckStanding(experiment off) = %v, want StandingExperimentDisabled", got)
	}
}

func TestVoiceWS_ExcludedFromPublicIngressAndContentHost(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/ws", nil)
	if _, ok := matchPublicIngressRoute(req, nil); ok {
		t.Fatal("/api/v1/voice/ws must never match matchPublicIngressRoute")
	}
	if servesOnContentHost(req) {
		t.Fatal("/api/v1/voice/ws must never match contentHostRouteFamilies")
	}
}

func TestVoiceDeps_ExternalBearerTokenExpiryPropagated(t *testing.T) {
	kp := newGCVTestKeyPair("voice-eb-kid")
	endpoints := newTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(gcvJWKSJSON(kp))
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected tokeninfo call") }),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected userinfo call") }),
	)
	defer endpoints.close()

	userStore := newFakeUserStore()
	extStore := newMemExtIDStore()
	resolver := NewGoogleIdentityResolver(userStore, extStore, alwaysAuthorized, nil, slog.Default())
	cfg := newExternalBearerConfig(t, newTestValidator(endpoints), resolver)

	wantExp := time.Now().Add(30 * time.Minute).UTC().Truncate(time.Second)
	claims := validIDTokenClaims()
	claims["aud"] = externalBearerTestAudience
	claims["exp"] = wantExp.Unix()
	token := signIDToken(kp, claims)

	srv := &Server{}
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	deps := voiceDeps{s: srv}

	var capturedExp time.Time
	var capturedHasExp bool
	var capturedAdmit hubvoice.AdmitResult
	handlerReached := false

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerReached = true
		capturedExp, capturedHasExp = authctx.TokenExpiry(r.Context())
		capturedAdmit = deps.AdmitRequest(r)
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/voice/ws", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	if handled := serveExternalBearer(rec, req, next, req.Context(), token, cfg, slog.Default()); !handled {
		t.Fatal("expected serveExternalBearer to handle valid Google ID token")
	}
	if !handlerReached {
		t.Fatalf("downstream handler not reached (status=%d body=%s)", rec.Code, rec.Body.String())
	}
	if !capturedHasExp || !capturedExp.Equal(wantExp) {
		t.Fatalf("authctx.TokenExpiry = (%v, %v), want (%v, true)", capturedExp, capturedHasExp, wantExp)
	}
	if capturedAdmit.Status != http.StatusOK {
		t.Fatalf("AdmitRequest status = %d, want 200", capturedAdmit.Status)
	}
	if !capturedAdmit.Snapshot.HasTokenExpiry || !capturedAdmit.Snapshot.TokenExpiry.Equal(wantExp) {
		t.Fatalf("AuthSnapshot token expiry = (%v, %v), want (%v, true)", capturedAdmit.Snapshot.TokenExpiry, capturedAdmit.Snapshot.HasTokenExpiry, wantExp)
	}
	if got := deps.RecheckStanding(context.Background(), capturedAdmit.Snapshot); got != hubvoice.StandingAllowed {
		t.Fatalf("RecheckStanding(before expiry) = %v, want StandingAllowed", got)
	}

	expiredSnap := capturedAdmit.Snapshot
	expiredSnap.TokenExpiry = time.Now().Add(-time.Second)
	if got := deps.RecheckStanding(context.Background(), expiredSnap); got != hubvoice.StandingTokenExpired {
		t.Fatalf("RecheckStanding(after expiry) = %v, want StandingTokenExpired", got)
	}
}

func TestVoiceDeps_ResolveCredentialMetaAndSessionVoice(t *testing.T) {
	ctx := context.Background()
	secVersion := 1
	hs := &hubstorefakes.HookStore{
		OnGetSecret: func(_ context.Context, key, scope, scopeID string) (*store.Secret, error) {
			if key == "VOICE_META_KEY" && scope == store.ScopeHub && scopeID == "hub-1" {
				return &store.Secret{
					ID:         "sec-id-1",
					Key:        key,
					SecretType: store.SecretTypeEnvironment,
					Scope:      scope,
					ScopeID:    scopeID,
					Version:    secVersion,
				}, nil
			}
			return nil, store.ErrNotFound
		},
		OnGetUser: func(_ context.Context, id string) (*store.User, error) {
			if id == "u-1" {
				return &store.User{
					ID: "u-1",
					Preferences: &store.UserPreferences{
						VoicePresets: map[string]string{"gemini": "Puck"},
					},
				}, nil
			}
			return nil, store.ErrNotFound
		},
	}

	srv := &Server{store: hs, hubID: "hub-1"}
	snap := hubvoice.EffectiveVoiceSnapshot{
		EffectiveProvider:      hubvoice.ProviderModeGemini,
		EffectiveGeminiModel:   "gemini-4-live",
		EffectiveCredentialRef: "VOICE_META_KEY",
		GeminiCredentialSource: "hub_secret",
		CredentialConfigured:   true,
	}

	meta1 := resolveVoiceCredentialMeta(ctx, srv, snap, 7)
	if !meta1.Configured || meta1.Source != "hub_secret" || meta1.Revision.SecretID != "sec-id-1" || meta1.Revision.SecretVersion != 1 || meta1.Revision.SectionRevision != 7 {
		t.Fatalf("unexpected meta1: %+v", meta1)
	}

	// Out-of-band secret version bump changes CredentialRevision immediately.
	secVersion = 2
	meta2 := resolveVoiceCredentialMeta(ctx, srv, snap, 7)
	if meta2.Revision.SecretVersion != 2 || meta2.Revision.String() == meta1.Revision.String() {
		t.Fatalf("expected bumped secret version in meta2: %+v", meta2)
	}

	// Unconfigured returns Configured=false.
	unconf := resolveVoiceCredentialMeta(ctx, srv, hubvoice.EffectiveVoiceSnapshot{GeminiCredentialSource: "unconfigured"}, 7)
	if unconf.Configured || unconf.Source != "unconfigured" {
		t.Fatalf("expected unconfigured meta, got %+v", unconf)
	}

	// Cold-cache non-blocking session voice resolution preserves user preference.
	res := resolveSessionEffectiveVoice(ctx, srv, "u-1", hubvoice.ProviderModeGemini, "gemini-4-live")
	if res.EffectiveVoice != "Puck" || res.EffectiveSource != hubvoice.EffectiveVoiceSourceUser {
		t.Fatalf("expected user voice Puck on cold cache, got %+v", res)
	}
}

func TestVoiceDeps_ResolveCredentialMeta_SystemSecretAndInvalidation(t *testing.T) {
	ctx := context.Background()
	sysSecretVersion := 1
	sysSecretPresent := true
	hs := &hubstorefakes.HookStore{
		OnGetSecret: func(_ context.Context, key, scope, scopeID string) (*store.Secret, error) {
			if sysSecretPresent && key == voiceGeminiAPIKeySecret && scope == store.ScopeHub && scopeID == "hub-1" {
				return &store.Secret{
					ID:         "sys-sec-1",
					Key:        key,
					SecretType: store.SecretTypeInternal,
					Scope:      scope,
					ScopeID:    scopeID,
					Version:    sysSecretVersion,
				}, nil
			}
			return nil, store.ErrNotFound
		},
	}

	now := time.Date(2026, 12, 21, 2, 0, 0, 0, time.UTC)
	cat := hubvoice.NewVoiceCatalog(hubvoice.VoiceCatalogConfig{
		Fetchers: map[hubvoice.ProviderMode]hubvoice.CatalogFetcher{
			hubvoice.ProviderModeGemini: &hubvoice.StaticCatalogProvider{
				Version:       "test-v1",
				DefaultVoices: []hubvoice.PresetVoice{{ID: "Aoede", DisplayName: "Aoede"}},
			},
		},
		Clock: func() time.Time { return now },
	})
	srv := &Server{
		store:  hs,
		hubID:  "hub-1",
		config: ServerConfig{VoiceCatalog: cat},
	}

	snap := hubvoice.EffectiveVoiceSnapshot{
		EffectiveProvider:      hubvoice.ProviderModeGemini,
		EffectiveGeminiModel:   "gemini-4-live",
		GeminiCredentialSource: "system_secret",
		SystemSecretConfigured: true,
		CredentialConfigured:   true,
	}

	meta1 := resolveVoiceCredentialMeta(ctx, srv, snap, 3)
	if !meta1.Configured || meta1.Source != "system_secret" || meta1.Revision.SecretID != "sys-sec-1" || meta1.Revision.SecretVersion != 1 || meta1.Revision.SectionRevision != 3 {
		t.Fatalf("unexpected system_secret meta1: %+v", meta1)
	}

	// Populate catalog under meta1, then fire onVoiceConfigChanged -> immediate invalidation.
	if _, err := cat.Get(ctx, hubvoice.ProviderModeGemini, "gemini-4-live", meta1, ""); err != nil {
		t.Fatalf("cat.Get: %v", err)
	}
	if cat.CacheLen() != 1 {
		t.Fatalf("CacheLen = %d, want 1", cat.CacheLen())
	}
	onVoiceConfigChanged(srv, 1001, "provider_error", "changed")
	if cat.CacheLen() != 0 {
		t.Fatalf("onVoiceConfigChanged must invalidate VoiceCatalog, CacheLen = %d", cat.CacheLen())
	}

	// Secret replacement bumps version and changes CredentialRevision.
	sysSecretVersion = 2
	meta2 := resolveVoiceCredentialMeta(ctx, srv, snap, 4)
	if !meta2.Configured || meta2.Revision.SecretVersion != 2 || meta2.Revision.String() == meta1.Revision.String() {
		t.Fatalf("expected replaced system_secret revision to change: meta1=%+v meta2=%+v", meta1, meta2)
	}

	// Cleared system secret fails closed to unconfigured.
	sysSecretPresent = false
	meta3 := resolveVoiceCredentialMeta(ctx, srv, snap, 5)
	if meta3.Configured || meta3.Source != "unconfigured" {
		t.Fatalf("expected cleared system_secret to return unconfigured, got %+v", meta3)
	}
}

func TestVoiceDeps_DispatchDelegate_RefusesMissingAuthorization(t *testing.T) {
	ctx := context.Background()
	srv := &Server{}
	setServerExperimentDefault(t, srv, experiments.VoiceMode, true)
	deps := voiceDeps{s: srv}

	for _, tc := range []struct {
		name string
		req  voiceproto.DispatchRequest
	}{
		{
			name: "nil_authorization",
			req: voiceproto.DispatchRequest{
				RequestID:  "req-nil",
				TargetHint: "agent-a",
				Body:       "hello",
			},
		},
		{
			name: "zero_value_authorization",
			req: voiceproto.DispatchRequest{
				RequestID:     "req-zero",
				TargetHint:    "agent-a",
				Body:          "hello",
				Authorization: &voiceproto.DispatchAuthorization{},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := deps.DispatchDelegate(ctx, hubvoice.AuthSnapshot{UserID: "u-1"}, tc.req)
			if err != nil {
				t.Fatalf("DispatchDelegate(%s): unexpected err: %v", tc.name, err)
			}
			if rec.Outcome != voiceproto.ToolOutcomeDenied || rec.MessageID != "" {
				t.Fatalf("DispatchDelegate(%s) = %+v, want denied with empty MessageID", tc.name, rec)
			}
		})
	}
}

func TestResolveHubVoiceConfig_EnforcePreSendGroundDefaultTrue(t *testing.T) {
	cfg := resolveHubVoiceConfig(nil, nil)
	if !cfg.EnforcePreSendGround {
		t.Fatal("resolveHubVoiceConfig(nil, nil).EnforcePreSendGround = false, want true (G4/G5 production default)")
	}
}

func TestVoiceDeps_OpenAICredentialIsolationAndMeta(t *testing.T) {
	ctx := context.Background()
	t.Setenv(gemini.DefaultCredentialEnvVar, "AIzaSyGeminiEnvOnly_12345")
	t.Setenv(openai.DefaultCredentialEnvVar, "")

	key, ok := voiceSystemSecretKey(opsettings.VoiceProviderOpenAI)
	if !ok || key != voiceOpenAIAPIKeySecret {
		t.Fatalf("voiceSystemSecretKey(openai) = (%q, %v), want (%q, true)", key, ok, voiceOpenAIAPIKeySecret)
	}
	if !isVoiceReservedSecretKey(voiceOpenAIAPIKeySecret) || !isVoiceReservedSecretKey("voice-provider-openai-api-key") {
		t.Fatal("OpenAI system secret key must be covered by reserved voice prefix")
	}

	secrets := map[string]*store.Secret{
		voiceGeminiAPIKeySecret: {
			ID:             "gem-sys-1",
			Key:            voiceGeminiAPIKeySecret,
			EncryptedValue: "AIzaSyGeminiSysKey_12345",
			SecretType:     store.SecretTypeInternal,
			Scope:          store.ScopeHub,
			ScopeID:        "hub-1",
			Version:        1,
		},
	}
	hs := &hubstorefakes.HookStore{
		OnGetSecret: func(_ context.Context, k, scope, scopeID string) (*store.Secret, error) {
			if scope == store.ScopeHub && scopeID == "hub-1" {
				if sec, exists := secrets[k]; exists {
					cp := *sec
					return &cp, nil
				}
			}
			return nil, store.ErrNotFound
		},
		OnGetUser: func(_ context.Context, id string) (*store.User, error) {
			if id == "u-oa" {
				return &store.User{
					ID: "u-oa",
					Preferences: &store.UserPreferences{
						VoicePresets: map[string]string{"gemini": "Puck", "openai": "sage"},
					},
				}, nil
			}
			return nil, store.ErrNotFound
		},
	}
	srv := &Server{store: hs, hubID: "hub-1"}

	// 1. Gemini system secret + GEMINI_API_KEY env NEVER satisfy OpenAI.
	if hasVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderOpenAI) {
		t.Fatal("Gemini system secret must not satisfy hasVoiceSystemSecret(openai)")
	}
	if _, err := resolveVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderOpenAI); !errors.Is(err, voiceproto.ErrMissingCredentials) {
		t.Fatalf("resolveVoiceSystemSecret(openai) = %v, want ErrMissingCredentials", err)
	}
	oaSnapUnconf := hubvoice.EffectiveVoiceSnapshot{
		EffectiveProvider:      hubvoice.ProviderModeOpenAI,
		GeminiCredentialSource: "system_secret",
		OpenAICredentialSource: "unconfigured",
	}
	if _, err := resolveVoiceOpenAICredential(ctx, srv, oaSnapUnconf); !errors.Is(err, voiceproto.ErrMissingCredentials) {
		t.Fatalf("resolveVoiceOpenAICredential(unconfigured) = %v, want ErrMissingCredentials", err)
	}

	// 2. Non-internal row squatting voice.provider.openai.api_key fails closed.
	secrets[voiceOpenAIAPIKeySecret] = &store.Secret{
		ID:             "oa-squat",
		Key:            voiceOpenAIAPIKeySecret,
		EncryptedValue: "sk-proj-squatted",
		SecretType:     store.SecretTypeEnvironment,
		Scope:          store.ScopeHub,
		ScopeID:        "hub-1",
		Version:        1,
	}
	if hasVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderOpenAI) {
		t.Fatal("non-internal row must not satisfy hasVoiceSystemSecret(openai)")
	}
	if _, err := resolveVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderOpenAI); !errors.Is(err, voiceproto.ErrMissingCredentials) {
		t.Fatalf("squatted OpenAI secret must fail closed, got %v", err)
	}

	// 3. Valid SecretTypeInternal OpenAI secret resolves strictly for OpenAI and never for Gemini.
	secrets[voiceOpenAIAPIKeySecret].SecretType = store.SecretTypeInternal
	secrets[voiceOpenAIAPIKeySecret].EncryptedValue = "sk-proj-ValidOpenAISysKey_999"
	delete(secrets, voiceGeminiAPIKeySecret)
	t.Setenv(gemini.DefaultCredentialEnvVar, "")

	oaSnap := hubvoice.EffectiveVoiceSnapshot{
		EffectiveProvider:            hubvoice.ProviderModeOpenAI,
		EffectiveOpenAIModel:         openai.DefaultModel,
		OpenAICredentialSource:       "system_secret",
		OpenAISystemSecretConfigured: true,
		OpenAICredentialConfigured:   true,
	}
	gotOA, err := resolveVoiceOpenAICredential(ctx, srv, oaSnap)
	if err != nil || gotOA != "sk-proj-ValidOpenAISysKey_999" {
		t.Fatalf("resolveVoiceOpenAICredential(system_secret) = (%q, %v)", gotOA, err)
	}
	if hasVoiceSystemSecret(ctx, srv, opsettings.VoiceProviderGemini) {
		t.Fatal("OpenAI system secret must not satisfy hasVoiceSystemSecret(gemini)")
	}
	gemSnapUnconf := hubvoice.EffectiveVoiceSnapshot{
		EffectiveProvider:      hubvoice.ProviderModeGemini,
		GeminiCredentialSource: "unconfigured",
		OpenAICredentialSource: "system_secret",
	}
	if _, err := resolveVoiceGeminiCredential(ctx, srv, gemSnapUnconf); !errors.Is(err, voiceproto.ErrMissingCredentials) {
		t.Fatalf("resolveVoiceGeminiCredential must fail closed when only OpenAI key exists, got %v", err)
	}

	// 4. resolveVoiceCredentialMeta resolves OpenAI system_secret metadata cleanly.
	meta := resolveVoiceCredentialMeta(ctx, srv, oaSnap, 9)
	if !meta.Configured || meta.Source != "system_secret" || meta.Revision.SecretID != "oa-squat" || meta.Revision.SectionRevision != 9 {
		t.Fatalf("unexpected OpenAI credential meta: %+v", meta)
	}

	// 5. resolveSessionEffectiveVoice for OpenAI uses userPresets["openai"].
	res := resolveSessionEffectiveVoice(ctx, srv, "u-oa", hubvoice.ProviderModeOpenAI, openai.DefaultModel)
	if res.EffectiveVoice != "sage" || res.EffectiveSource != hubvoice.EffectiveVoiceSourceUser {
		t.Fatalf("expected user openai voice sage, got %+v", res)
	}
}
