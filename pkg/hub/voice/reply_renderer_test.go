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

package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
	"github.com/gorilla/websocket"
)

const (
	hubNoCaveatTwinReply = "No agents are waiting for cleanup. Historical agents from earlier runs: " +
		"`garden-planner` (2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78, /workspace/runs/2026-12-20/log.txt), " +
		"`patio-scheduler` (commit a8b4c9d), and `border-helper` (id 9f8e7d6c-5b4a-3210-fedc-ba9876543210)."

	hubLateCaveatReply = "No agents are pending cleanup. Historical agents from earlier runs: " +
		"`garden-planner` (2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78, /workspace/runs/2026-12-20/log.txt), " +
		"`patio-scheduler` (commit a8b4c9d), and `border-helper`. " +
		"Note: `patio-scheduler` still needs a manual log check before Friday."
)

func TestResolveEffectiveReplyRendererSnapshot_StrictIsolation(t *testing.T) {
	// Set Realtime env vars to prove ReplyRenderer NEVER falls back to them.
	t.Setenv("GEMINI_API_KEY", "realtime-gemini-secret-must-not-be-used")
	t.Setenv("OPENAI_API_KEY", "realtime-openai-secret-must-not-be-used")
	t.Setenv("SCION_HUB_VOICE_GEMINI_MODEL", "gemini-4-live")
	t.Setenv("SCION_HUB_VOICE_OPENAI_MODEL", "gpt-realtime-2.1")
	t.Setenv(EnvReplyRendererProvider, "")
	t.Setenv(EnvReplyRendererGeminiModel, "")
	t.Setenv(EnvReplyRendererGeminiEndpoint, "")
	t.Setenv(EnvReplyRendererGeminiAPIKey, "")
	t.Setenv(EnvReplyRendererOpenAIModel, "")
	t.Setenv(EnvReplyRendererOpenAIEndpoint, "")
	t.Setenv(EnvReplyRendererOpenAIAPIKey, "")

	t.Run("unconfigured_by_default_no_default_model_no_realtime_key_fallback", func(t *testing.T) {
		stored := opsettings.VoiceSettings{
			Provider:    opsettings.VoiceProviderGemini,
			GeminiModel: "gemini-4-live",
			OpenAIModel: "gpt-realtime-2.1",
		}
		snap := ResolveEffectiveReplyRendererSnapshot(context.Background(), stored, nil)
		if snap.EffectiveProvider != "" || snap.ProviderSource != "default" {
			t.Errorf("provider = (%q, %q), want empty/default", snap.EffectiveProvider, snap.ProviderSource)
		}
		if snap.EffectiveGeminiModel != "" || snap.GeminiModelSource != "unconfigured" {
			t.Errorf("gemini model = (%q, %q), want empty/unconfigured (NO default)", snap.EffectiveGeminiModel, snap.GeminiModelSource)
		}
		if snap.EffectiveOpenAIModel != "" || snap.OpenAIModelSource != "unconfigured" {
			t.Errorf("openai model = (%q, %q), want empty/unconfigured (NO default)", snap.EffectiveOpenAIModel, snap.OpenAIModelSource)
		}
		if snap.GeminiCredentialConfigured || snap.GeminiCredentialSource != "unconfigured" {
			t.Errorf("gemini credential leaked from Realtime env: %+v", snap)
		}
		if snap.OpenAICredentialConfigured || snap.OpenAICredentialSource != "unconfigured" {
			t.Errorf("openai credential leaked from Realtime env: %+v", snap)
		}
	})

	t.Run("dedicated_env_and_system_secret_isolated_per_provider", func(t *testing.T) {
		t.Setenv(EnvReplyRendererProvider, "openai")
		t.Setenv(EnvReplyRendererOpenAIModel, "gpt-4.1-mini")
		t.Setenv(EnvReplyRendererOpenAIAPIKey, "dedicated-openai-text-key")

		snap := ResolveEffectiveReplyRendererSnapshot(context.Background(), opsettings.VoiceSettings{}, func(_ context.Context, p string) bool {
			return p == opsettings.VoiceProviderGemini
		})
		if snap.EffectiveProvider != opsettings.VoiceProviderOpenAI || snap.ProviderSource != "environment" {
			t.Errorf("provider = (%q, %q)", snap.EffectiveProvider, snap.ProviderSource)
		}
		if snap.EffectiveOpenAIModel != "gpt-4.1-mini" || snap.OpenAICredentialSource != "environment" || !snap.OpenAICredentialConfigured {
			t.Errorf("openai snap = %+v", snap)
		}
		if snap.GeminiCredentialSource != "system_secret" || !snap.GeminiSystemSecretConfigured {
			t.Errorf("gemini snap = %+v", snap)
		}
	})

	t.Run("default_hub_budget_caps_are_non_zero", func(t *testing.T) {
		if DefaultHubReplyRendererBudgetTokens <= 0 {
			t.Errorf("DefaultHubReplyRendererBudgetTokens = %d, want > 0", DefaultHubReplyRendererBudgetTokens)
		}
		if DefaultHubReplyRendererBudgetMicroUSD <= 0 {
			t.Errorf("DefaultHubReplyRendererBudgetMicroUSD = %d, want > 0", DefaultHubReplyRendererBudgetMicroUSD)
		}
	})

	t.Run("build_fails_closed_when_model_or_key_missing_or_wrong_provider", func(t *testing.T) {
		// Gemini configured, but OpenAI selected -> MUST NOT fall back to Gemini.
		r := BuildReplyRenderer(ReplyRendererConfig{
			Provider: opsettings.VoiceProviderOpenAI,
			Gemini: ReplyRendererProviderConfig{
				Model:            "gemini-2.5-flash-lite",
				CredentialLookup: func(context.Context) (string, error) { return "k", nil },
			},
			OpenAI: ReplyRendererProviderConfig{
				Model:            "", // missing model
				CredentialLookup: func(context.Context) (string, error) { return "k", nil },
			},
		})
		res := r.Render(context.Background(), "u1", replyrender.Request{
			Sender:         "coordinator",
			Project:        "scion",
			ParentQuestion: "Anything pending cleanup?",
			ReplyBody:      hubNoCaveatTwinReply,
			Mode:           replyrender.ModeLinkedSummary,
		})
		if res.Outcome != replyrender.OutcomeFallbackUnconfigured || res.IsSummary {
			t.Fatalf("got outcome=%q isSummary=%v, want fallback_unconfigured/false", res.Outcome, res.IsSummary)
		}
	})
}

func TestAdminSettings_ReplyRendererSecretIsolation(t *testing.T) {
	deps := &fakeAdminDeps{
		hasOps:                 true,
		expEnabled:             true,
		replyRendererExpEnable: true,
		systemSecrets:          map[string]string{"gemini": "realtime-key"},
	}
	h := NewAdminSettingsHandler(deps)

	// PUT sets dedicated reply-renderer model & API key without touching Realtime secret.
	putBody := `{
		"expected_revision": 0,
		"reply_renderer_provider": "gemini",
		"reply_renderer_gemini_model": "gemini-2.5-flash-lite",
		"reply_renderer_gemini_api_key": "dedicated-rr-gemini-key"
	}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", strings.NewReader(putBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if deps.systemSecrets["gemini"] != "realtime-key" {
		t.Fatalf("Realtime gemini secret was overwritten: %q", deps.systemSecrets["gemini"])
	}
	if deps.replyRendererSecrets["gemini"] != "dedicated-rr-gemini-key" {
		t.Fatalf("ReplyRenderer gemini secret = %q", deps.replyRendererSecrets["gemini"])
	}
	if deps.configChanged != 1 {
		t.Fatalf("configChanged = %d, want 1", deps.configChanged)
	}

	var resp AdminVoiceResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !resp.ReplyRendererExperimentEnabled ||
		resp.EffectiveReplyRendererProvider != "gemini" ||
		resp.EffectiveReplyRendererGeminiModel != "gemini-2.5-flash-lite" ||
		!resp.ReplyRendererGeminiSystemSecretConfigured ||
		resp.ReplyRendererGeminiCredentialSource != "system_secret" {
		t.Errorf("unexpected response: %+v", resp)
	}
	if strings.Contains(rec.Body.String(), "dedicated-rr-gemini-key") {
		t.Fatalf("response leaked raw API key")
	}
	if len(deps.auditCalls) != 1 {
		t.Fatalf("auditCalls = %d, want 1", len(deps.auditCalls))
	}
	afterAudit := deps.auditCalls[0].after
	for _, wantSubstr := range []string{
		`reply_renderer_provider="gemini"`,
		`reply_renderer_gemini_model="gemini-2.5-flash-lite"`,
		`reply_renderer_gemini_credential_source="system_secret"`,
		`reply_renderer_gemini_system_secret_configured=true`,
	} {
		if !strings.Contains(afterAudit, wantSubstr) {
			t.Errorf("audit afterSummary missing %q: %s", wantSubstr, afterAudit)
		}
	}
	if strings.Contains(afterAudit, "dedicated-rr-gemini-key") {
		t.Fatalf("audit summary leaked raw API key")
	}

	// Reject modifying both Realtime and ReplyRenderer keys in one request.
	conflictBody := `{
		"expected_revision": 1,
		"gemini_api_key": "new-rt-key",
		"reply_renderer_gemini_api_key": "new-rr-key",
		"confirm_secret_change": true
	}`
	req2 := httptest.NewRequest(http.MethodPut, "/api/v1/admin/voice", strings.NewReader(conflictBody))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("multi-key PUT status = %d, want 400", rec2.Code)
	}
}

type replyWakeTestDeps struct {
	*fakeDeps
	wakeCh  chan ReplyWake
	replies map[string]ResolvedReply
}

func newReplyWakeTestDeps(replyRenderer bool) *replyWakeTestDeps {
	d := newFakeDeps()
	d.replyRenderer = replyRenderer
	return &replyWakeTestDeps{
		fakeDeps: d,
		wakeCh:   make(chan ReplyWake, 4),
		replies:  make(map[string]ResolvedReply),
	}
}

func (d *replyWakeTestDeps) SubscribeReplyWakes(_ string) (<-chan ReplyWake, func()) {
	return d.wakeCh, func() {}
}

func (d *replyWakeTestDeps) ResolvePendingReply(_ context.Context, _ AuthSnapshot, replyID string) (*ResolvedReply, bool, error) {
	r, ok := d.replies[replyID]
	if !ok {
		return nil, false, nil
	}
	return &r, true, nil
}

func TestHandler_ReplyRenderer_OfflineWS_BothProvidersAndFlagOff(t *testing.T) {
	type providerCase struct {
		name      string
		provider  string
		model     string
		wantPath  string
		replyBody string
		wantText  string
		encodeOK  func(text string) string
	}

	cases := []providerCase{
		{
			name:      "gemini_late_caveat",
			provider:  opsettings.VoiceProviderGemini,
			model:     "gemini-2.5-flash-lite",
			wantPath:  "/v1beta/models/gemini-2.5-flash-lite:generateContent",
			replyBody: hubLateCaveatReply,
			wantText:  "The coordinator says no agents are pending cleanup, though patio scheduler still needs a manual log check before Friday.",
			encodeOK: func(text string) string {
				b, _ := json.Marshal(map[string]any{
					"candidates": []any{
						map[string]any{
							"finishReason": "STOP",
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"text": text}},
							},
						},
					},
					"usageMetadata": map[string]any{"promptTokenCount": 140, "candidatesTokenCount": 22, "totalTokenCount": 162},
				})
				return string(b)
			},
		},
		{
			name:      "openai_no_caveat_twin",
			provider:  opsettings.VoiceProviderOpenAI,
			model:     "gpt-4.1-mini",
			wantPath:  "/v1/responses",
			replyBody: hubNoCaveatTwinReply,
			wantText:  "The coordinator says no agents are waiting for cleanup.",
			encodeOK: func(text string) string {
				b, _ := json.Marshal(map[string]any{
					"status":             "completed",
					"incomplete_details": nil,
					"output": []any{
						map[string]any{
							"type":    "message",
							"content": []any{map[string]any{"type": "output_text", "text": text}},
						},
					},
					"usage": map[string]any{"input_tokens": 136, "output_tokens": 12, "total_tokens": 148},
				})
				return string(b)
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int64
			textSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.URL.Path != tc.wantPath {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.encodeOK(tc.wantText)))
			}))
			defer textSrv.Close()

			deps := newReplyWakeTestDeps(true)
			deps.replies["rep-ws-1"] = ResolvedReply{
				ReplyID:       "rep-ws-1",
				DelegateID:    "del-1",
				SenderAgentID: "agent-coord",
				Incoming: voiceproto.IncomingReply{
					MessageID:        "msg-ws-1",
					ReplyToMessageID: "req-ws-1",
					ParentQuestion:   "Anything pending cleanup?",
					Sender:           "coordinator",
					Project:          "scion",
					Summary:          tc.replyBody,
					FrameCount:       2,
				},
			}

			rrCfg := ReplyRendererConfig{
				Provider:                     tc.provider,
				AllowInsecureLoopbackForTest: true,
			}
			if tc.provider == opsettings.VoiceProviderGemini {
				rrCfg.Gemini = ReplyRendererProviderConfig{
					Model:            tc.model,
					EndpointBase:     textSrv.URL,
					CredentialLookup: func(context.Context) (string, error) { return "offline-fake-gemini-key", nil },
				}
			} else {
				rrCfg.OpenAI = ReplyRendererProviderConfig{
					Model:            tc.model,
					EndpointBase:     textSrv.URL,
					CredentialLookup: func(context.Context) (string, error) { return "offline-fake-openai-key", nil },
				}
			}

			cfg := DefaultConfig()
			cfg.ProviderMode = ProviderModeSimulator
			cfg.ReplyRendererConfig = func() ReplyRendererConfig { return rrCfg }
			h := NewHandler(deps, cfg)
			wsSrv := httptest.NewServer(h)
			defer wsSrv.Close()

			wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
			hdr := http.Header{
				"Origin":        []string{wsSrv.URL},
				"Authorization": []string{"Bearer user:user-1"},
			}
			dialer := websocket.Dialer{Subprotocols: []string{SubprotocolV1Feed, SubprotocolV1}}
			conn, _, err := dialer.Dial(wsURL, hdr)
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer func() { _ = conn.Close() }()

			hello := voiceproto.SessionHelloMessage{
				V:            voiceproto.ProtocolVersion,
				Type:         voiceproto.TypeSessionHello,
				ClientKind:   voiceproto.ClientKindWeb,
				Audio:        voiceproto.DefaultAudioFormat(),
				Capabilities: []string{voiceproto.CapabilityReplyRendererV1, voiceproto.CapabilityPlayRetryV1},
			}
			rawHello, _ := voiceproto.MarshalMessage(hello)
			if err := conn.WriteMessage(websocket.TextMessage, rawHello); err != nil {
				t.Fatalf("write hello: %v", err)
			}

			var ready voiceproto.SessionReadyMessage
			readUntil(t, conn, func(m voiceproto.Message) bool {
				if r, ok := m.(voiceproto.SessionReadyMessage); ok {
					ready = r
					return true
				}
				return false
			})
			if !ready.ReplyRendererV1 {
				t.Fatalf("session.ready.reply_renderer_v1 = false, want true")
			}

			// Mark user present on the live session, then trigger a real Hub wake.
			h.registry.mu.Lock()
			rec := h.registry.bySessionID[ready.SessionID]
			h.registry.mu.Unlock()
			if rec == nil {
				t.Fatalf("session record not found")
			}
			if err := rec.Session.HandleActivityUpdate(context.Background(), voiceproto.ActivityUpdateMessage{
				V:        voiceproto.ProtocolVersion,
				Type:     voiceproto.TypeActivityUpdate,
				Epoch:    ready.Epoch,
				Presence: voiceproto.PresenceActive,
			}); err != nil {
				t.Fatalf("HandleActivityUpdate: %v", err)
			}
			deps.wakeCh <- ReplyWake{
				ReplyID:         "rep-ws-1",
				DelegateID:      "del-1",
				MessageID:       "msg-ws-1",
				SenderAgentID:   "agent-coord",
				SenderAgentSlug: "coordinator",
			}

			var gotCaption voiceproto.CaptionUpdateMessage
			var gotPlayingCard voiceproto.ReplyCardMessage
			readUntil(t, conn, func(m voiceproto.Message) bool {
				switch msg := m.(type) {
				case voiceproto.CaptionUpdateMessage:
					gotCaption = msg
				case voiceproto.ReplyCardMessage:
					if msg.PlaybackState == voiceproto.CardPlaybackPlaying {
						gotPlayingCard = msg
						return true
					}
				}
				return false
			})
			if hits.Load() != 1 {
				t.Fatalf("text model HTTP hits = %d, want 1", hits.Load())
			}
			if gotCaption.Rendition != voiceproto.RenditionSummary || gotCaption.Text != tc.wantText {
				t.Errorf("summary caption = (%q, %q), want (summary, %q)", gotCaption.Rendition, gotCaption.Text, tc.wantText)
			}
			if !gotPlayingCard.HasSummary || gotPlayingCard.ActiveRendition != voiceproto.RenditionSummary || gotPlayingCard.Summary != tc.replyBody {
				t.Errorf("playing card = HasSummary:%v ActiveRendition:%q SummaryEq:%v", gotPlayingCard.HasSummary, gotPlayingCard.ActiveRendition, gotPlayingCard.Summary == tc.replyBody)
			}

			// Explicit full read over WS: NEVER invokes text model, includes one-time disclosure.
			rawFull, _ := voiceproto.MarshalMessage(voiceproto.CardActionMessage{
				V:         voiceproto.ProtocolVersion,
				Type:      voiceproto.TypeCardAction,
				Epoch:     ready.Epoch,
				MessageID: "msg-ws-1",
				Action:    voiceproto.CardActionSelected,
				Rendition: voiceproto.RenditionFull,
				AttemptID: "pa-full-1",
			})
			if err := conn.WriteMessage(websocket.TextMessage, rawFull); err != nil {
				t.Fatalf("write full card.action: %v", err)
			}

			var fullCap voiceproto.CaptionUpdateMessage
			readUntil(t, conn, func(m voiceproto.Message) bool {
				if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && c.Rendition == voiceproto.RenditionFull {
					fullCap = c
					return true
				}
				return false
			})
			if hits.Load() != 1 {
				t.Fatalf("explicit full read invoked text model: hits = %d, want 1", hits.Load())
			}
			if fullCap.AttemptID != "pa-full-1" || strings.Count(fullCap.Text, speech.TechnicalDetailsDisclosure) != 1 {
				t.Errorf("full caption = (attempt=%q, text=%q)", fullCap.AttemptID, fullCap.Text)
			}
		})
	}

	t.Run("flag_off_zero_behavior_change_over_ws", func(t *testing.T) {
		var hits atomic.Int64
		textSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer textSrv.Close()

		deps := newFakeDeps()
		deps.replyRenderer = false // default-off

		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.ReplyRendererConfig = func() ReplyRendererConfig {
			return ReplyRendererConfig{
				Provider:                     opsettings.VoiceProviderGemini,
				AllowInsecureLoopbackForTest: true,
				Gemini: ReplyRendererProviderConfig{
					Model:            "gemini-2.5-flash-lite",
					EndpointBase:     textSrv.URL,
					CredentialLookup: func(context.Context) (string, error) { return "k", nil },
				},
			}
		}
		h := NewHandler(deps, cfg)
		wsSrv := httptest.NewServer(h)
		defer wsSrv.Close()

		wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
		hdr := http.Header{"Origin": []string{wsSrv.URL}, "Authorization": []string{"Bearer user:user-1"}}
		conn, _, err := (&websocket.Dialer{Subprotocols: []string{SubprotocolV1}}).Dial(wsURL, hdr)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()

		hello := voiceproto.SessionHelloMessage{
			V:            voiceproto.ProtocolVersion,
			Type:         voiceproto.TypeSessionHello,
			ClientKind:   voiceproto.ClientKindWeb,
			Audio:        voiceproto.DefaultAudioFormat(),
			Capabilities: []string{voiceproto.CapabilityReplyRendererV1},
		}
		rawHello, _ := voiceproto.MarshalMessage(hello)
		_ = conn.WriteMessage(websocket.TextMessage, rawHello)

		var ready voiceproto.SessionReadyMessage
		readUntil(t, conn, func(m voiceproto.Message) bool {
			if r, ok := m.(voiceproto.SessionReadyMessage); ok {
				ready = r
				return true
			}
			return false
		})
		if ready.ReplyRendererV1 {
			t.Fatalf("flag off granted reply_renderer_v1")
		}
		if hits.Load() != 0 {
			t.Fatalf("flag off made HTTP calls: %d", hits.Load())
		}
	})
	t.Run("older_peer_without_capability_decodes_strictly_over_ws", func(t *testing.T) {
		textSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[{"text":"The coordinator says no agents are waiting for cleanup."}]}}]}`))
		}))
		defer textSrv.Close()

		deps := newReplyWakeTestDeps(true)
		deps.replies["rep-legacy-ws"] = ResolvedReply{
			ReplyID:       "rep-legacy-ws",
			DelegateID:    "del-legacy",
			SenderAgentID: "agent-coord",
			Incoming: voiceproto.IncomingReply{
				MessageID:        "msg-legacy-ws",
				ReplyToMessageID: "req-legacy",
				ParentQuestion:   "Anything pending cleanup?",
				Sender:           "coordinator",
				Project:          "scion",
				Summary:          hubNoCaveatTwinReply,
				FrameCount:       2,
			},
		}

		cfg := DefaultConfig()
		cfg.ProviderMode = ProviderModeSimulator
		cfg.ReplyRendererConfig = func() ReplyRendererConfig {
			return ReplyRendererConfig{
				Provider:                     opsettings.VoiceProviderGemini,
				AllowInsecureLoopbackForTest: true,
				Gemini: ReplyRendererProviderConfig{
					Model:            "gemini-2.5-flash-lite",
					EndpointBase:     textSrv.URL,
					CredentialLookup: func(context.Context) (string, error) { return "k", nil },
				},
			}
		}
		h := NewHandler(deps, cfg)
		wsSrv := httptest.NewServer(h)
		defer wsSrv.Close()

		wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
		hdr := http.Header{"Origin": []string{wsSrv.URL}, "Authorization": []string{"Bearer user:user-legacy"}}
		conn, _, err := (&websocket.Dialer{Subprotocols: []string{SubprotocolV1}}).Dial(wsURL, hdr)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()

		// Legacy client omits CapabilityReplyRendererV1.
		hello := voiceproto.SessionHelloMessage{
			V:          voiceproto.ProtocolVersion,
			Type:       voiceproto.TypeSessionHello,
			ClientKind: voiceproto.ClientKindWeb,
			Audio:      voiceproto.DefaultAudioFormat(),
		}
		rawHello, _ := voiceproto.MarshalMessage(hello)
		_ = conn.WriteMessage(websocket.TextMessage, rawHello)

		var ready voiceproto.SessionReadyMessage
		readUntil(t, conn, func(m voiceproto.Message) bool {
			if r, ok := m.(voiceproto.SessionReadyMessage); ok {
				ready = r
				return true
			}
			return false
		})
		if ready.ReplyRendererV1 {
			t.Fatalf("older peer unexpectedly received reply_renderer_v1=true")
		}

		h.registry.mu.Lock()
		rec := h.registry.bySessionID[ready.SessionID]
		h.registry.mu.Unlock()
		if err := rec.Session.HandleActivityUpdate(context.Background(), voiceproto.ActivityUpdateMessage{
			V:        voiceproto.ProtocolVersion,
			Type:     voiceproto.TypeActivityUpdate,
			Epoch:    ready.Epoch,
			Presence: voiceproto.PresenceActive,
		}); err != nil {
			t.Fatalf("HandleActivityUpdate: %v", err)
		}
		deps.wakeCh <- ReplyWake{
			ReplyID:         "rep-legacy-ws",
			DelegateID:      "del-legacy",
			MessageID:       "msg-legacy-ws",
			SenderAgentID:   "agent-coord",
			SenderAgentSlug: "coordinator",
		}

		// Verify raw JSON frames contain no reply_renderer_v1 keys.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			_ = conn.SetReadDeadline(deadline)
			mt, data, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("ReadMessage: %v", err)
			}
			if mt != websocket.TextMessage {
				continue
			}
			var raw map[string]any
			dec := json.NewDecoder(bytes.NewReader(data))
			if err := dec.Decode(&raw); err != nil {
				t.Fatalf("decode raw: %v", err)
			}
			for _, forbidden := range []string{"has_summary", "active_rendition", "rendition", "attempt_id", "reply_renderer_v1"} {
				if _, exists := raw[forbidden]; exists {
					t.Fatalf("older peer received unexpected key %q in %s", forbidden, string(data))
				}
			}
			if raw["type"] == string(voiceproto.TypeReplyCard) && raw["playback_state"] == string(voiceproto.CardPlaybackPlaying) {
				break
			}
		}
	})
}

func readUntil(t *testing.T, conn *websocket.Conn, match func(voiceproto.Message) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		msg, err := voiceproto.UnmarshalMessage(data)
		if err != nil {
			t.Fatalf("UnmarshalMessage(%s): %v", string(data), err)
		}
		if match(msg) {
			return
		}
	}
	t.Fatalf("timed out waiting for matching WS message")
}

func TestReplyRenderer_DiagnosticsContentFreeRenderOutcome(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	tracker := newConnDiagTracker(logger, time.Now)

	tracker.LogSessionReplyEvent(voiceproto.ReplyDiagEvent{
		Stage:                       "reply.render",
		Outcome:                     "failed",
		MessageID:                   "msg-secret-123",
		RenderOutcome:               string(replyrender.OutcomeFallbackUnsafeOutput),
		RenderModelInvoked:          true,
		RenderPromptTokens:          180,
		RenderOutputTokens:          22,
		RenderTotalTokens:           202,
		RenderEstimatedCostMicroUSD: 53,
	}, "vr-opaque-1", "vt-opaque-1")

	tracker.LogSessionReplyEvent(voiceproto.ReplyDiagEvent{
		Stage:              "reply.render",
		Outcome:            "skipped",
		MessageID:          "msg-secret-456",
		RenderOutcome:      "arbitrary_user_reply_text_must_not_log",
		RenderModelInvoked: false,
	}, "vr-opaque-2", "vt-opaque-2")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 log lines, got %d: %s", len(lines), buf.String())
	}

	var rec1, rec2 map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec1); err != nil {
		t.Fatalf("unmarshal line 1: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &rec2); err != nil {
		t.Fatalf("unmarshal line 2: %v", err)
	}

	if rec1["stage"] != string(DiagStageReplyRender) ||
		rec1["outcome"] != string(DiagOutcomeFailed) ||
		rec1["render_outcome"] != string(replyrender.OutcomeFallbackUnsafeOutput) ||
		rec1["model_invoked"] != true ||
		rec1["prompt_tokens"] != float64(180) ||
		rec1["output_tokens"] != float64(22) ||
		rec1["total_tokens"] != float64(202) ||
		rec1["estimated_cost_micro_usd"] != float64(53) {
		t.Errorf("unexpected first render diag log: %+v", rec1)
	}
	if strings.Contains(lines[0], "msg-secret-123") {
		t.Errorf("raw MessageID leaked into structured log: %s", lines[0])
	}

	if rec2["stage"] != string(DiagStageReplyRender) ||
		rec2["render_outcome"] != "unknown" ||
		rec2["model_invoked"] != false {
		t.Errorf("expected unknown sanitized render_outcome, got: %+v", rec2)
	}
	if strings.Contains(lines[1], "arbitrary_user_reply_text_must_not_log") {
		t.Errorf("unsanitized RenderOutcome leaked into structured log: %s", lines[1])
	}

	for _, outcome := range []replyrender.Outcome{
		replyrender.OutcomeSummarized,
		replyrender.OutcomeBypassedMissingLink,
		replyrender.OutcomeBypassedFullRead,
		replyrender.OutcomeBypassedVerbatimAsk,
		replyrender.OutcomeBypassedShortReply,
		replyrender.OutcomeFallbackUnconfigured,
		replyrender.OutcomeFallbackTimeout,
		replyrender.OutcomeFallbackRateLimited,
		replyrender.OutcomeFallbackBudgetCap,
		replyrender.OutcomeFallbackProviderErr,
		replyrender.OutcomeFallbackUnsafeOutput,
		replyrender.OutcomeFallbackExactTooLong,
	} {
		if got := SanitizeRenderOutcome(string(outcome)); got != string(outcome) {
			t.Errorf("SanitizeRenderOutcome(%q) = %q, want %q", outcome, got, outcome)
		}
	}
}
