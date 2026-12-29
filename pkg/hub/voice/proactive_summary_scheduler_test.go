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

//go:build !no_sqlite

package voice

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

const (
	proactiveLongFullBody = "Two things: approve the budget by Friday, and don't merge the branch unless QA signs off. " +
		"Also check the staging metrics before release. Let me know once security signs off on the rollout."
	proactiveShortPreview = "Two release items need your review before Friday."
	proactiveShortFull    = "Budget review is ready for Friday."
	proactiveSafeSummary  = "Scout says to approve the budget by Friday, don't merge the branch unless QA signs off, and check staging metrics."
	proactiveUnsafeDrop   = "Scout says to approve the budget by Friday and merge the branch."
)

type scriptedReplyRendererHTTP struct {
	server   *httptest.Server
	hits     atomic.Int64
	mu       sync.Mutex
	requests []string
	renderer replyrender.ReplyRenderer
}

func newScriptedReplyRendererHTTP(t *testing.T, providerName, responseText string) *scriptedReplyRendererHTTP {
	t.Helper()
	sr := &scriptedReplyRendererHTTP{}

	var wantPath string
	var encodeOK func(text string) []byte
	switch providerName {
	case opsettings.VoiceProviderGemini:
		wantPath = "/v1beta/models/gemini-2.5-flash-lite:generateContent"
		encodeOK = func(text string) []byte {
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
				"usageMetadata": map[string]any{
					"promptTokenCount":     140,
					"candidatesTokenCount": 24,
					"totalTokenCount":      164,
				},
			})
			return b
		}
	case opsettings.VoiceProviderOpenAI:
		wantPath = "/v1/responses"
		encodeOK = func(text string) []byte {
			b, _ := json.Marshal(map[string]any{
				"status":             "completed",
				"incomplete_details": nil,
				"output": []any{
					map[string]any{
						"type":    "message",
						"content": []any{map[string]any{"type": "output_text", "text": text}},
					},
				},
				"usage": map[string]any{
					"input_tokens":  136,
					"output_tokens": 24,
					"total_tokens":  160,
				},
			})
			return b
		}
	default:
		t.Fatalf("unsupported provider %q", providerName)
	}

	sr.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sr.hits.Add(1)
		bodyBytes, _ := io.ReadAll(r.Body)
		sr.mu.Lock()
		sr.requests = append(sr.requests, string(bodyBytes))
		sr.mu.Unlock()
		if r.URL.Path != wantPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encodeOK(responseText))
	}))
	t.Cleanup(sr.server.Close)

	cfg := ReplyRendererConfig{
		Provider:                     providerName,
		BudgetTokens:                 DefaultHubReplyRendererBudgetTokens,
		BudgetMicroUSD:               DefaultHubReplyRendererBudgetMicroUSD,
		AllowInsecureLoopbackForTest: true,
	}
	if providerName == opsettings.VoiceProviderGemini {
		cfg.Gemini = ReplyRendererProviderConfig{
			Model:            "gemini-2.5-flash-lite",
			EndpointBase:     sr.server.URL,
			CredentialLookup: func(context.Context) (string, error) { return "offline-fake-gemini-key", nil },
		}
	} else {
		cfg.OpenAI = ReplyRendererProviderConfig{
			Model:            "gpt-4.1-mini",
			EndpointBase:     sr.server.URL,
			CredentialLookup: func(context.Context) (string, error) { return "offline-fake-openai-key", nil },
		}
	}
	sr.renderer = BuildReplyRenderer(cfg)
	return sr
}

func (sr *scriptedReplyRendererHTTP) lastRequestBody() string {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	if len(sr.requests) == 0 {
		return ""
	}
	return sr.requests[len(sr.requests)-1]
}

func TestProactiveScheduler_SummaryFirst_BothAdapters(t *testing.T) {
	ctx := context.Background()

	for _, provider := range []string{opsettings.VoiceProviderGemini, opsettings.VoiceProviderOpenAI} {
		provider := provider
		t.Run(provider, func(t *testing.T) {
			t.Run("long_full_body_summarized_once_per_revision_distinct_from_preview_and_exact_followup", func(t *testing.T) {
				h := newParityHarness(t, provider, false, "")
				sr := newScriptedReplyRendererHTTP(t, provider, proactiveSafeSummary)
				h.sched.replyRenderer = sr.renderer
				h.sched.replyRendererEnabled = func() bool { return true }
				h.accessResult = SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "scout",
					ProjectSlug:        "atlas",
					FullBodyAuthorized: true,
					SourceMessageBody:  proactiveLongFullBody,
				}

				u := h.seedUpdate(proactiveShortPreview, h.clock())
				h.advance(2 * time.Second)

				require.True(t, h.sched.EvaluateAndSpeak(ctx))
				require.Equal(t, int64(1), sr.hits.Load(), "renderer should be called once for revision")
				require.Contains(t, sr.lastRequestBody(), "don't merge the branch unless QA signs off",
					"renderer must receive full original body, not 180-char preview")
				require.NotContains(t, sr.lastRequestBody(), proactiveShortPreview,
					"renderer must not summarize the 180-char preview")

				// Re-requesting render for the same (updateID, revision) must reuse the
				// single attempt and never re-invoke the renderer.
				cachedSpoken, cachedOK := h.sched.renderProactiveSummary(ctx, u, "scout", "atlas", h.accessResult)
				require.True(t, cachedOK)
				require.Equal(t, proactiveSafeSummary, cachedSpoken)
				require.Equal(t, int64(1), sr.hits.Load(), "second eval of same source revision must not re-invoke renderer")

				calls, prompts, tools := h.mock.snapshot()
				require.Equal(t, 1, calls)
				require.Equal(t, []int{0}, tools, "proactive speech must declare zero tools")
				require.Equal(t, proactiveSafeSummary, prompts[0])
				require.Equal(t, 1, strings.Count(strings.ToLower(prompts[0]), "scout"),
					"summary must carry single attribution without double prefix")
				require.NotContains(t, strings.ToLower(prompts[0]), "quick heads-up",
					"summarized speech must not prepend Quick heads-up on top of attribution")

				var gotCaption voiceproto.CaptionUpdateMessage
				var gotStart voiceproto.PlaybackStartMessage
				for _, it := range h.rec.Session.DrainOutboundOrdered() {
					switch m := it.Message.(type) {
					case voiceproto.CaptionUpdateMessage:
						gotCaption = m
					case voiceproto.PlaybackStartMessage:
						gotStart = m
					}
				}
				require.Equal(t, voiceproto.PlaybackKindProactiveUpdate, gotStart.Kind)
				require.Equal(t, proactiveSafeSummary, gotCaption.Text, "caption must match spoken summary")

				// Exact authorized follow-up from the same source reads the full original body
				// via ReadExactSource (separated from ordinary triage CheckAndReadUpdate).
				mismatchedDeps := &triageRecallFakeDeps{
					fakeDeps: newFakeDeps(),
					recallFacts: recall.Facts{
						Status: recall.StatusOK,
						Facts: []recall.Fact{{
							Kind:       recall.FactReply,
							Speaker:    "other-agent",
							Project:    "atlas",
							MessageID:  "other-message-id",
							AgentID:    "other-agent-id",
							QuotedText: "UNRELATED FIRST FACT MUST NOT BE SUBSTITUTED",
						}},
					},
				}
				triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
					Store: h.ps,
					Deps:  mismatchedDeps,
					Snapshot: func() AuthSnapshot {
						return AuthSnapshot{UserID: h.ownerID}
					},
					UserID: h.ownerID,
					VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
						h.mu.Lock()
						defer h.mu.Unlock()
						return h.accessResult, nil
					},
					Clock: h.clock,
				})
				ref := voiceproto.ProactiveUpdateRef{
					UpdateID:        u.ID,
					SourceMessageID: u.SourceMessageID,
					SenderAgentID:   u.SenderAgentID,
					Sender:          "scout",
					Project:         "atlas",
				}

				// Ordinary triage CheckAndReadUpdate must NOT substitute a mismatched first fact
				// and must NOT read the whole original DM.
				triageDetail, err := triager.CheckAndReadUpdate(ctx, ref)
				require.NoError(t, err)
				require.True(t, triageDetail.Allowed)
				require.NotContains(t, triageDetail.DetailText, "UNRELATED FIRST FACT",
					"CheckAndReadUpdate must never substitute facts.Facts[0] when MessageID mismatches")
				require.NotEqual(t, proactiveLongFullBody, triageDetail.DetailText,
					"ordinary triage CheckAndReadUpdate must stay separated from full DM readback")
				require.Equal(t, proactiveShortPreview, triageDetail.DetailText)

				// Explicit exact readback returns only the reauthorized original DM.
				exactDetail, err := triager.ReadExactSource(ctx, ref)
				require.NoError(t, err)
				require.True(t, exactDetail.Allowed)
				require.Equal(t, proactiveLongFullBody, exactDetail.DetailText,
					"ReadExactSource must return full original source body when positively authorized")

				// Missing source body returns empty DetailText (never labels preview as exact).
				h.mu.Lock()
				h.accessResult.SourceMessageBody = ""
				h.mu.Unlock()
				missingDetail, err := triager.ReadExactSource(ctx, ref)
				require.NoError(t, err)
				require.True(t, missingDetail.Allowed)
				require.Empty(t, missingDetail.DetailText,
					"missing source body must never substitute preview as exact")

				// Revoking access fails closed on exact follow-up.
				h.mu.Lock()
				h.accessResult.Allowed = false
				h.accessResult.SourceMessageBody = proactiveLongFullBody
				h.mu.Unlock()
				deniedDetail, err := triager.ReadExactSource(ctx, ref)
				require.NoError(t, err)
				require.False(t, deniedDetail.Allowed)
				require.Empty(t, deniedDetail.DetailText)
			})

			t.Run("default_unknown_full_body_authorization_preserves_preview_zero_disclosure", func(t *testing.T) {
				h := newParityHarness(t, provider, false, "")
				sr := newScriptedReplyRendererHTTP(t, provider, proactiveSafeSummary)
				h.sched.replyRenderer = sr.renderer
				h.sched.replyRendererEnabled = func() bool { return true }
				// Unset Sensitive (false) AND unset FullBodyAuthorized (false) = unknown.
				// Even if SourceMessageBody is populated, zero body disclosure is permitted.
				h.accessResult = SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "scout",
					ProjectSlug:        "atlas",
					Sensitive:          false,
					FullBodyAuthorized: false,
					SourceMessageBody:  proactiveLongFullBody,
				}

				u := h.seedUpdate(proactiveShortPreview, h.clock())
				h.advance(2 * time.Second)
				require.True(t, h.sched.EvaluateAndSpeak(ctx))
				require.Equal(t, int64(0), sr.hits.Load(), "unknown/default FullBodyAuthorized must make 0 model calls")

				_, prompts, _ := h.mock.snapshot()
				require.Len(t, prompts, 1)
				require.Equal(t, "Quick heads-up from scout. "+proactiveShortPreview, prompts[0],
					"unknown/default must preserve only existing allowed preview")
				require.NotContains(t, prompts[0], "staging metrics", "unknown/default must disclose zero full body")

				triager := NewHubProactiveTriager(HubProactiveTriagerConfig{
					Store:    h.ps,
					Snapshot: func() AuthSnapshot { return AuthSnapshot{UserID: h.ownerID} },
					UserID:   h.ownerID,
					VerifyAccess: func(_ context.Context, _ AuthSnapshot, _ *store.VoiceProactiveUpdate) (SourceAccessResult, error) {
						return h.accessResult, nil
					},
					Clock: h.clock,
				})
				exactDetail, err := triager.ReadExactSource(ctx, voiceproto.ProactiveUpdateRef{
					UpdateID:        u.ID,
					SourceMessageID: u.SourceMessageID,
					SenderAgentID:   u.SenderAgentID,
				})
				require.NoError(t, err)
				require.True(t, exactDetail.Allowed)
				require.Empty(t, exactDetail.DetailText, "unknown/default must disclose zero body on ReadExactSource")
			})

			t.Run("short_full_body_bypasses_renderer_and_retains_authorized_preview", func(t *testing.T) {
				h := newParityHarness(t, provider, false, "")
				sr := newScriptedReplyRendererHTTP(t, provider, "Should never be called.")
				h.sched.replyRenderer = sr.renderer
				h.sched.replyRendererEnabled = func() bool { return true }
				h.accessResult = SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "scout",
					ProjectSlug:        "atlas",
					FullBodyAuthorized: true,
					SourceMessageBody:  proactiveShortFull,
				}

				_ = h.seedUpdate(proactiveShortPreview, h.clock())
				h.advance(2 * time.Second)
				require.True(t, h.sched.EvaluateAndSpeak(ctx))
				require.Equal(t, int64(0), sr.hits.Load(), "short source body must bypass renderer with 0 model calls")

				_, prompts, _ := h.mock.snapshot()
				require.Len(t, prompts, 1)
				require.Equal(t, "Quick heads-up from scout. "+proactiveShortPreview, prompts[0],
					"bypassed short body must retain existing authorized preview and never auto-read full body")
			})

			t.Run("unsafe_summary_retains_authorized_preview_never_auto_reads_full_body", func(t *testing.T) {
				h := newParityHarness(t, provider, false, "")
				sr := newScriptedReplyRendererHTTP(t, provider, proactiveUnsafeDrop)
				h.sched.replyRenderer = sr.renderer
				h.sched.replyRendererEnabled = func() bool { return true }
				h.accessResult = SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "scout",
					ProjectSlug:        "atlas",
					FullBodyAuthorized: true,
					SourceMessageBody:  proactiveLongFullBody,
				}

				_ = h.seedUpdate(proactiveShortPreview, h.clock())
				h.advance(2 * time.Second)
				require.True(t, h.sched.EvaluateAndSpeak(ctx))
				require.Equal(t, int64(1), sr.hits.Load(), "renderer attempted once")

				_, prompts, _ := h.mock.snapshot()
				require.Len(t, prompts, 1)
				require.Equal(t, "Quick heads-up from scout. "+proactiveShortPreview, prompts[0],
					"unsafe summary must retain authorized preview and never auto-read full body")
				require.NotContains(t, prompts[0], "staging metrics", "must never auto-read full body on unsafe summary")
			})

			t.Run("sensitive_stays_generic_with_zero_model_calls", func(t *testing.T) {
				h := newParityHarness(t, provider, false, "")
				sr := newScriptedReplyRendererHTTP(t, provider, proactiveSafeSummary)
				h.sched.replyRenderer = sr.renderer
				h.sched.replyRendererEnabled = func() bool { return true }
				h.accessResult = SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "scout",
					ProjectSlug:        "atlas",
					Sensitive:          true,
					FullBodyAuthorized: true,
					SourceMessageBody:  proactiveLongFullBody,
				}

				_ = h.seedUpdate(proactiveShortPreview, h.clock())
				h.advance(2 * time.Second)
				require.True(t, h.sched.EvaluateAndSpeak(ctx))
				require.Equal(t, int64(0), sr.hits.Load(), "sensitive source must make 0 model calls")

				_, prompts, _ := h.mock.snapshot()
				require.Len(t, prompts, 1)
				require.Equal(t, "Quick heads-up from scout. There is a new update to review.", prompts[0])
			})

			t.Run("access_denied_means_no_speech_and_zero_model_calls", func(t *testing.T) {
				h := newParityHarness(t, provider, false, "")
				sr := newScriptedReplyRendererHTTP(t, provider, proactiveSafeSummary)
				h.sched.replyRenderer = sr.renderer
				h.sched.replyRendererEnabled = func() bool { return true }
				h.accessResult = SourceAccessResult{
					Allowed:            false,
					SenderAgentSlug:    "scout",
					ProjectSlug:        "atlas",
					FullBodyAuthorized: true,
					SourceMessageBody:  proactiveLongFullBody,
				}

				_ = h.seedUpdate(proactiveShortPreview, h.clock())
				h.advance(2 * time.Second)
				require.False(t, h.sched.EvaluateAndSpeak(ctx))
				require.Equal(t, int64(0), sr.hits.Load(), "access denied must make 0 model calls")
				calls, _, _ := h.mock.snapshot()
				require.Equal(t, 0, calls, "access denied must emit 0 speech")
			})

			t.Run("preview_never_summarized_when_source_body_empty", func(t *testing.T) {
				h := newParityHarness(t, provider, false, "")
				sr := newScriptedReplyRendererHTTP(t, provider, proactiveSafeSummary)
				h.sched.replyRenderer = sr.renderer
				h.sched.replyRendererEnabled = func() bool { return true }
				h.accessResult = SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "scout",
					ProjectSlug:        "atlas",
					FullBodyAuthorized: true,
					SourceMessageBody:  "",
				}

				// Even a dense-list 180-char preview must NEVER be sent to the renderer.
				densePreview := "Completed workers: alpha, beta, gamma, delta, epsilon, zeta."
				_ = h.seedUpdate(densePreview, h.clock())
				h.advance(2 * time.Second)
				require.True(t, h.sched.EvaluateAndSpeak(ctx))
				require.Equal(t, int64(0), sr.hits.Load(), "180-char preview must never be fed to renderer")

				_, prompts, _ := h.mock.snapshot()
				require.Len(t, prompts, 1)
				require.Equal(t, "Quick heads-up from scout. "+densePreview, prompts[0])
			})

			t.Run("sensitivity_flip_before_claim_blocks_playback", func(t *testing.T) {
				h := newParityHarness(t, provider, false, "")
				sr := newScriptedReplyRendererHTTP(t, provider, proactiveSafeSummary)
				h.sched.replyRenderer = sr.renderer
				h.sched.replyRendererEnabled = func() bool { return true }
				h.accessResult = SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "scout",
					ProjectSlug:        "atlas",
					FullBodyAuthorized: true,
					SourceMessageBody:  proactiveLongFullBody,
				}
				h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
					if callNum == 1 {
						// Mutating on call 1 (pre-synthesis) takes effect on call 2 (claim recheck).
						h.mu.Lock()
						h.accessResult.Sensitive = true
						h.accessResult.SourceMessageBody = ""
						h.mu.Unlock()
					}
				}

				_ = h.seedUpdate(proactiveShortPreview, h.clock())
				h.advance(2 * time.Second)
				require.False(t, h.sched.EvaluateAndSpeak(ctx), "sensitivity flip at claim recheck must abort playback")
				for _, it := range h.rec.Session.DrainOutboundOrdered() {
					_, isStart := it.Message.(voiceproto.PlaybackStartMessage)
					require.False(t, isStart, "no playback.start may be emitted when sensitivity flips before claim")
				}
			})

			t.Run("preview_path_sensitivity_flip_before_claim_blocks_playback", func(t *testing.T) {
				h := newParityHarness(t, provider, false, "")
				sr := newScriptedReplyRendererHTTP(t, provider, proactiveSafeSummary)
				h.sched.replyRenderer = sr.renderer
				h.sched.replyRendererEnabled = func() bool { return true }
				h.accessResult = SourceAccessResult{
					Allowed:            true,
					SenderAgentSlug:    "scout",
					ProjectSlug:        "atlas",
					Sensitive:          false,
					FullBodyAuthorized: false,
					SourceMessageBody:  proactiveLongFullBody,
				}
				h.onVerifyAccess = func(callNum int, _ *store.VoiceProactiveUpdate) {
					if callNum == 1 {
						// Flip Sensitive=true before claim recheck while on the preview path (usedSummary==false).
						h.mu.Lock()
						h.accessResult.Sensitive = true
						h.mu.Unlock()
					}
				}

				_ = h.seedUpdate(proactiveShortPreview, h.clock())
				h.advance(2 * time.Second)
				require.False(t, h.sched.EvaluateAndSpeak(ctx), "preview-path sensitivity flip at claim recheck must abort playback")
				require.Equal(t, int64(0), sr.hits.Load(), "preview path must make 0 renderer calls")
				for _, it := range h.rec.Session.DrainOutboundOrdered() {
					_, isStart := it.Message.(voiceproto.PlaybackStartMessage)
					require.False(t, isStart, "no playback.start may be emitted when preview-path sensitivity flips before claim")
				}
				_, hasActive := h.rec.Session.ActiveUpdateRef()
				require.False(t, hasActive, "aborted playback must not record spoken update in session history")
			})
		})
	}
}

func TestSourceAccessResult_JSONOmitsSourceBodyAndAuthFlag(t *testing.T) {
	raw, err := json.Marshal(SourceAccessResult{
		Allowed:            true,
		SenderAgentSlug:    "scout",
		ProjectSlug:        "atlas",
		FullBodyAuthorized: true,
		SourceMessageBody:  "CONFIDENTIAL_DM_BODY_MUST_NOT_SERIALIZE",
	})
	require.NoError(t, err)
	s := string(raw)
	require.NotContains(t, s, "CONFIDENTIAL_DM_BODY_MUST_NOT_SERIALIZE")
	require.NotContains(t, s, "SourceMessageBody")
	require.NotContains(t, s, "FullBodyAuthorized")
}
