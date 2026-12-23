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

package replyrender_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// Canonical synthetic long reply fixture from design-12447.md §4.1 (with late caveat).
const canonicalLongReply = "No agents are pending cleanup. Historical agents from earlier runs: " +
	"`garden-planner` (2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78, /workspace/runs/2026-12-20/log.txt), " +
	"`patio-scheduler` (commit a8b4c9d), and `border-helper`. " +
	"Note: `patio-scheduler` still needs a manual log check before Friday."

// No-caveat twin of canonicalLongReply: same status answer followed by a long
// purely historical list with technical tokens and no caveat or action item.
const canonicalNoCaveatTwinReply = "No agents are waiting for cleanup. Historical agents from earlier runs: " +
	"`garden-planner` (2026-12-20T14:00:00Z, id 37a7a707-8a8a-48f6-9328-1596f072ef78, /workspace/runs/2026-12-20/log.txt), " +
	"`patio-scheduler` (commit a8b4c9d), and `border-helper` (id 9f8e7d6c-5b4a-3210-fedc-ba9876543210)."

const syntheticJokeReply = "Why did the scarecrow win an award? Because he was outstanding in his field! " +
	"The autumn harvest festival had over twenty entries from nearby farms and every single judge agreed on the winner."

type providerHarness struct {
	name           string
	model          string
	pricing        replyrender.ModelPricing
	buildGen       func(t *testing.T, handler http.HandlerFunc) (replyrender.TextGenerator, *atomic.Int64, func())
	encodeOK       func(text string, promptTok, outTok int) string
	encodeTruncate func(text string, promptTok, outTok int) string
}

func providerHarnesses() []providerHarness {
	return []providerHarness{
		{
			name:    "gemini",
			model:   "gemini-2.5-flash-lite",
			pricing: replyrender.ModelPricing{InputUSDPer1M: 0.10, OutputUSDPer1M: 0.40},
			buildGen: func(t *testing.T, handler http.HandlerFunc) (replyrender.TextGenerator, *atomic.Int64, func()) {
				t.Helper()
				var hits atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					if r.Header.Get("x-goog-api-key") == "" || r.URL.RawQuery != "" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					handler(w, r)
				}))
				adapter, err := gemini.NewAdapter(gemini.Config{
					Model:        "gemini-2.5-flash-lite",
					EndpointBase: srv.URL,
					CredentialLookup: func(context.Context) (string, error) {
						return "offline-fake-gemini-text-key", nil
					},
					Pricing:                      replyrender.ModelPricing{InputUSDPer1M: 0.10, OutputUSDPer1M: 0.40},
					AllowInsecureLoopbackForTest: true,
				})
				if err != nil {
					srv.Close()
					t.Fatalf("gemini.NewAdapter: %v", err)
				}
				return adapter, &hits, srv.Close
			},
			encodeOK: func(text string, promptTok, outTok int) string {
				resp := map[string]any{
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
						"promptTokenCount":     promptTok,
						"candidatesTokenCount": outTok,
						"totalTokenCount":      promptTok + outTok,
					},
				}
				b, _ := json.Marshal(resp)
				return string(b)
			},
			encodeTruncate: func(text string, promptTok, outTok int) string {
				resp := map[string]any{
					"candidates": []any{
						map[string]any{
							"finishReason": "MAX_TOKENS",
							"content": map[string]any{
								"role":  "model",
								"parts": []any{map[string]any{"text": text}},
							},
						},
					},
					"usageMetadata": map[string]any{
						"promptTokenCount":     promptTok,
						"candidatesTokenCount": outTok,
						"totalTokenCount":      promptTok + outTok,
					},
				}
				b, _ := json.Marshal(resp)
				return string(b)
			},
		},
		{
			name:    "openai",
			model:   "gpt-4.1-mini",
			pricing: replyrender.ModelPricing{InputUSDPer1M: 0.40, OutputUSDPer1M: 1.60},
			buildGen: func(t *testing.T, handler http.HandlerFunc) (replyrender.TextGenerator, *atomic.Int64, func()) {
				t.Helper()
				var hits atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					if r.URL.Path != "/v1/responses" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					handler(w, r)
				}))
				adapter, err := openai.NewAdapter(openai.Config{
					Model:        "gpt-4.1-mini",
					EndpointBase: srv.URL,
					CredentialLookup: func(context.Context) (string, error) {
						return "offline-fake-openai-text-key", nil
					},
					Pricing:                      replyrender.ModelPricing{InputUSDPer1M: 0.40, OutputUSDPer1M: 1.60},
					AllowInsecureLoopbackForTest: true,
				})
				if err != nil {
					srv.Close()
					t.Fatalf("openai.NewAdapter: %v", err)
				}
				return adapter, &hits, srv.Close
			},
			encodeOK: func(text string, promptTok, outTok int) string {
				resp := map[string]any{
					"status":             "completed",
					"incomplete_details": nil,
					"output": []any{
						map[string]any{
							"type": "message",
							"content": []any{
								map[string]any{"type": "output_text", "text": text},
							},
						},
					},
					"usage": map[string]any{
						"input_tokens":  promptTok,
						"output_tokens": outTok,
						"total_tokens":  promptTok + outTok,
					},
				}
				b, _ := json.Marshal(resp)
				return string(b)
			},
			encodeTruncate: func(text string, promptTok, outTok int) string {
				resp := map[string]any{
					"status":             "incomplete",
					"incomplete_details": map[string]any{"reason": "max_output_tokens"},
					"output": []any{
						map[string]any{
							"type": "message",
							"content": []any{
								map[string]any{"type": "output_text", "text": text},
							},
						},
					},
					"usage": map[string]any{
						"input_tokens":  promptTok,
						"output_tokens": outTok,
						"total_tokens":  promptTok + outTok,
					},
				}
				b, _ := json.Marshal(resp)
				return string(b)
			},
		},
	}
}

func TestSyntheticProof_AllRequiredCases_BothProviders(t *testing.T) {
	for _, p := range providerHarnesses() {
		p := p
		t.Run(p.name, func(t *testing.T) {
			t.Run("1_status_with_late_caveat", func(t *testing.T) {
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK(
						"The coordinator says no agents are pending cleanup, though patio scheduler still needs a manual log check before Friday.",
						182, 24,
					)))
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				req := replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "Anything pending cleanup?",
					ReplyBody:      canonicalLongReply,
					Mode:           replyrender.ModeLinkedSummary,
				}
				res := r.Render(context.Background(), "listener-1", req)
				if res.Outcome != replyrender.OutcomeSummarized || !res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v", res.Outcome, res.IsSummary)
				}
				if hits.Load() != 1 {
					t.Fatalf("provider hits = %d, want 1", hits.Load())
				}
				if res.Spoken != res.Caption {
					t.Fatalf("Spoken != Caption")
				}
				if !strings.Contains(res.Spoken, "manual log check before Friday") {
					t.Errorf("lost late caveat: %q", res.Spoken)
				}
				if strings.Contains(res.Spoken, speech.TechnicalDetailsDisclosure) {
					t.Errorf("labeled summary should not append technical-details disclaimer for incidental history: %q", res.Spoken)
				}
				if !speech.Speakable(res.Spoken) {
					t.Errorf("output not speakable: %q", res.Spoken)
				}
				if req.ReplyBody != canonicalLongReply {
					t.Errorf("ReplyBody was mutated")
				}
			})

			t.Run("1b_status_no_caveat_twin", func(t *testing.T) {
				const wantSummary = "The coordinator says no agents are waiting for cleanup."
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK(wantSummary, 174, 12)))
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				req := replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "Anything pending cleanup?",
					ReplyBody:      canonicalNoCaveatTwinReply,
					Mode:           replyrender.ModeLinkedSummary,
				}
				res := r.Render(context.Background(), "listener-1", req)
				if res.Outcome != replyrender.OutcomeSummarized || !res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v", res.Outcome, res.IsSummary)
				}
				if hits.Load() != 1 {
					t.Fatalf("provider hits = %d, want 1", hits.Load())
				}
				if res.Spoken != wantSummary {
					t.Errorf("spoken = %q, want exact %q (no spoken technical-detail disclaimer)", res.Spoken, wantSummary)
				}
				if res.Caption != res.Spoken {
					t.Errorf("Caption != Spoken")
				}
				if strings.Contains(res.Spoken, speech.TechnicalDetailsDisclosure) {
					t.Errorf("unexpected technical-details disclaimer in labeled summary: %q", res.Spoken)
				}
				if strings.Count(strings.ToLower(res.Spoken), "coordinator") != 1 {
					t.Errorf("expected single attribution in %q", res.Spoken)
				}
				if req.ReplyBody != canonicalNoCaveatTwinReply {
					t.Errorf("ReplyBody was mutated")
				}

				// Explicit full read on the same twin fixture MUST bypass the
				// summarizer and keep the one-time technical-details disclosure.
				fullRes := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "Anything pending cleanup?",
					ReplyBody:      canonicalNoCaveatTwinReply,
					Mode:           replyrender.ModeFullRead,
				})
				if hits.Load() != 1 {
					t.Fatalf("explicit full read invoked summarizer: hits = %d, want 1", hits.Load())
				}
				if fullRes.Outcome != replyrender.OutcomeBypassedFullRead || fullRes.IsSummary {
					t.Errorf("full read outcome=%q isSummary=%v", fullRes.Outcome, fullRes.IsSummary)
				}
				if strings.Count(fullRes.Spoken, speech.TechnicalDetailsDisclosure) != 1 {
					t.Errorf("full read missing one-time technical-details disclosure: %q", fullRes.Spoken)
				}
			})

			t.Run("2_which_agents_speakable_names", func(t *testing.T) {
				gen, _, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK(
						"The coordinator lists garden planner, patio scheduler, and border helper, and notes patio scheduler still needs a manual log check before Friday.",
						186, 26,
					)))
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "Which agents were in the historical list?",
					ReplyBody:      canonicalLongReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if res.Outcome != replyrender.OutcomeSummarized || !res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v", res.Outcome, res.IsSummary)
				}
				for _, name := range []string{"garden planner", "patio scheduler", "border helper"} {
					if !strings.Contains(res.Spoken, name) {
						t.Errorf("missing speakable name %q in %q", name, res.Spoken)
					}
				}
				if strings.Contains(res.Spoken, "a technical detail") {
					t.Errorf("must not repeat technical detail placeholder: %q", res.Spoken)
				}
				if strings.Contains(res.Spoken, speech.TechnicalDetailsDisclosure) {
					t.Errorf("labeled summary should not append technical-details disclaimer: %q", res.Spoken)
				}
			})

			t.Run("3a_explicit_full_read_never_invokes_model", func(t *testing.T) {
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				res1 := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "Read it all",
					ReplyBody:      canonicalLongReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				res2 := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "Anything pending cleanup?",
					ReplyBody:      canonicalLongReply,
					Mode:           replyrender.ModeFullRead,
				})
				if hits.Load() != 0 {
					t.Fatalf("provider hits = %d, want 0", hits.Load())
				}
				if res1.Outcome != replyrender.OutcomeBypassedVerbatimAsk || res1.IsSummary {
					t.Errorf("read it all outcome=%q isSummary=%v", res1.Outcome, res1.IsSummary)
				}
				if res2.Outcome != replyrender.OutcomeBypassedFullRead || res2.IsSummary {
					t.Errorf("ModeFullRead outcome=%q isSummary=%v", res2.Outcome, res2.IsSummary)
				}
				if strings.Count(res2.Spoken, speech.TechnicalDetailsDisclosure) != 1 || !speech.Speakable(res2.Spoken) {
					t.Errorf("unexpected full read spoken text: %q", res2.Spoken)
				}
			})

			t.Run("3b_joke_and_exact_quote_bypass_model", func(t *testing.T) {
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "Tell me a joke",
					ReplyBody:      syntheticJokeReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if hits.Load() != 0 {
					t.Fatalf("provider hits = %d, want 0", hits.Load())
				}
				if res.Outcome != replyrender.OutcomeBypassedVerbatimAsk || res.IsSummary {
					t.Fatalf("outcome=%q isSummary=%v", res.Outcome, res.IsSummary)
				}
				if !strings.Contains(res.Spoken, "outstanding in his field") {
					t.Errorf("joke punchline missing: %q", res.Spoken)
				}
			})

			t.Run("4_missing_link_never_invokes_model", func(t *testing.T) {
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "",
					ReplyBody:      canonicalLongReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if hits.Load() != 0 {
					t.Fatalf("provider hits = %d, want 0", hits.Load())
				}
				if res.Outcome != replyrender.OutcomeBypassedMissingLink || res.IsSummary {
					t.Fatalf("outcome=%q isSummary=%v", res.Outcome, res.IsSummary)
				}
				if !speech.Speakable(res.Spoken) {
					t.Errorf("fallback not speakable: %q", res.Spoken)
				}
			})

			t.Run("5a_failed_summary_http500", func(t *testing.T) {
				gen, _, cleanup := p.buildGen(t, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "Anything pending cleanup?",
					ReplyBody:      canonicalLongReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if res.Outcome != replyrender.OutcomeFallbackProviderErr || res.IsSummary {
					t.Fatalf("outcome=%q isSummary=%v", res.Outcome, res.IsSummary)
				}
			})

			t.Run("5b_timeout_fallback", func(t *testing.T) {
				gen, _, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					select {
					case <-r.Context().Done():
					case <-time.After(2 * time.Second):
					}
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{
					Generator: gen,
					Timeout:   40 * time.Millisecond,
					Pricing:   p.pricing,
				})
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "listener-1",
					Project:        "scion",
					ParentQuestion: "Anything pending cleanup?",
					ReplyBody:      canonicalLongReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if res.Outcome != replyrender.OutcomeFallbackTimeout || res.IsSummary {
					t.Fatalf("outcome=%q isSummary=%v", res.Outcome, res.IsSummary)
				}
			})

			t.Run("5c_unsafe_raw_id_and_dropped_caveat_rejected", func(t *testing.T) {
				for _, tc := range []struct {
					name, badOut string
				}{
					{"raw_uuid", "The coordinator says 37a7a707-8a8a-48f6-9328-1596f072ef78 still needs a manual check."},
					{"dropped_caveat", "The coordinator says no agents are pending cleanup."},
				} {
					gen, _, cleanup := p.buildGen(t, func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(p.encodeOK(tc.badOut, 180, 18)))
					})
					r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
					res := r.Render(context.Background(), "listener-1", replyrender.Request{
						Sender:         "coordinator",
						Project:        "scion",
						ParentQuestion: "Anything pending cleanup?",
						ReplyBody:      canonicalLongReply,
						Mode:           replyrender.ModeLinkedSummary,
					})
					cleanup()
					if res.Outcome != replyrender.OutcomeFallbackUnsafeOutput || res.IsSummary {
						t.Errorf("%s: outcome=%q isSummary=%v", tc.name, res.Outcome, res.IsSummary)
					}
					if strings.Contains(res.Spoken, "37a7a707") || !speech.Speakable(res.Spoken) {
						t.Errorf("%s: leaked raw ID in fallback: %q", tc.name, res.Spoken)
					}
				}
			})

			t.Run("5d_interruption_and_stale_response_ignored", func(t *testing.T) {
				started := make(chan struct{})
				release := make(chan struct{})
				gen, _, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					close(started)
					select {
					case <-r.Context().Done():
						return
					case <-release:
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK("The coordinator says no agents are pending cleanup, though patio scheduler still needs a check.", 180, 20)))
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				ctx, cancel := context.WithCancel(context.Background())

				var activeFence atomic.Int64
				myFence := activeFence.Add(1)
				var acceptedSpoken string
				var mu sync.Mutex
				done := make(chan struct{})

				go func() {
					defer close(done)
					res := r.Render(ctx, "listener-1", replyrender.Request{
						Sender:         "coordinator",
						Project:        "scion",
						ParentQuestion: "Anything pending cleanup?",
						ReplyBody:      canonicalLongReply,
						Mode:           replyrender.ModeLinkedSummary,
					})
					if activeFence.Load() == myFence && ctx.Err() == nil {
						mu.Lock()
						acceptedSpoken = res.Spoken
						mu.Unlock()
					}
				}()

				<-started
				// User interrupts / switches rendition -> bump fence & cancel ctx.
				activeFence.Add(1)
				cancel()
				close(release)
				<-done

				mu.Lock()
				got := acceptedSpoken
				mu.Unlock()
				if got != "" {
					t.Fatalf("stale/interrupted response should have been ignored, got %q", got)
				}
			})

			t.Run("5e_truncated_incomplete_output_falls_back", func(t *testing.T) {
				gen, _, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeTruncate(
						"The coordinator says no agents are pending cleanup, though patio scheduler",
						182, 160,
					)))
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "coordinator",
					Project:        "scion",
					ParentQuestion: "Anything pending cleanup?",
					ReplyBody:      canonicalLongReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if res.Outcome != replyrender.OutcomeFallbackUnsafeOutput || res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v, want fallback_unsafe_output/false", res.Outcome, res.IsSummary)
				}
				if !strings.Contains(res.Spoken, "manual log check before Friday") {
					t.Errorf("fallback should preserve sanitized full reply caveat: %q", res.Spoken)
				}
				if !speech.Speakable(res.Spoken) {
					t.Errorf("fallback not speakable: %q", res.Spoken)
				}
			})
		})
	}
}

type comparisonRow struct {
	MeasurementClass      string  `json:"measurement_class"`
	Provider              string  `json:"provider"`
	Model                 string  `json:"model"`
	CaseID                string  `json:"case_id"`
	PromptTokens          int     `json:"prompt_tokens"`
	OutputTokens          int     `json:"output_tokens"`
	TotalTokens           int     `json:"total_tokens"`
	EstimatedCostMicroUSD int64   `json:"estimated_cost_micro_usd"`
	AdapterOverheadMS     float64 `json:"adapter_overhead_ms"`
	SimulatedTTFBMS       int     `json:"simulated_ttfb_ms"`
	TotalRenderMS         float64 `json:"total_render_ms"`
	ModelInvoked          bool    `json:"model_invoked"`
	Outcome               string  `json:"outcome"`
}

func TestSyntheticProofComparison(t *testing.T) {
	type proofCase struct {
		id              string
		req             replyrender.Request
		cannedOutput    string
		promptTokens    int
		outputTokens    int
		simulatedTTFBMS int
	}

	cases := []proofCase{
		{
			id: "status_caveat",
			req: replyrender.Request{
				Sender:         "coordinator",
				Project:        "scion",
				ParentQuestion: "Anything pending cleanup?",
				ReplyBody:      canonicalLongReply,
				Mode:           replyrender.ModeLinkedSummary,
			},
			cannedOutput:    "The coordinator says no agents are pending cleanup, though patio scheduler still needs a manual log check before Friday.",
			promptTokens:    182,
			outputTokens:    24,
			simulatedTTFBMS: 10,
		},
		{
			id: "which_agents",
			req: replyrender.Request{
				Sender:         "coordinator",
				Project:        "scion",
				ParentQuestion: "Which agents were in the historical list?",
				ReplyBody:      canonicalLongReply,
				Mode:           replyrender.ModeLinkedSummary,
			},
			cannedOutput:    "The coordinator lists garden planner, patio scheduler, and border helper, and notes patio scheduler still needs a manual log check before Friday.",
			promptTokens:    186,
			outputTokens:    26,
			simulatedTTFBMS: 10,
		},
		{
			id: "full_read_bypass",
			req: replyrender.Request{
				Sender:         "coordinator",
				Project:        "scion",
				ParentQuestion: "Read it all",
				ReplyBody:      canonicalLongReply,
				Mode:           replyrender.ModeFullRead,
			},
		},
		{
			id: "joke_bypass",
			req: replyrender.Request{
				Sender:         "coordinator",
				Project:        "scion",
				ParentQuestion: "Tell me a joke",
				ReplyBody:      syntheticJokeReply,
				Mode:           replyrender.ModeLinkedSummary,
			},
		},
		{
			id: "missing_link_bypass",
			req: replyrender.Request{
				Sender:         "coordinator",
				Project:        "scion",
				ParentQuestion: "",
				ReplyBody:      canonicalLongReply,
				Mode:           replyrender.ModeLinkedSummary,
			},
		},
		{
			id: "unsafe_fallback",
			req: replyrender.Request{
				Sender:         "coordinator",
				Project:        "scion",
				ParentQuestion: "Anything pending cleanup?",
				ReplyBody:      canonicalLongReply,
				Mode:           replyrender.ModeLinkedSummary,
			},
			cannedOutput:    "The coordinator says 37a7a707-8a8a-48f6-9328-1596f072ef78 is clear.",
			promptTokens:    182,
			outputTokens:    16,
			simulatedTTFBMS: 10,
		},
	}

	var rows []comparisonRow
	for _, p := range providerHarnesses() {
		for _, tc := range cases {
			tc := tc
			gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				if tc.simulatedTTFBMS > 0 {
					time.Sleep(time.Duration(tc.simulatedTTFBMS) * time.Millisecond)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(p.encodeOK(tc.cannedOutput, tc.promptTokens, tc.outputTokens)))
			})

			r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
			start := time.Now()
			res := r.Render(context.Background(), "proof-user", tc.req)
			totalMS := float64(time.Since(start).Microseconds()) / 1000.0
			cleanup()

			invoked := hits.Load() > 0
			overheadMS := totalMS - float64(tc.simulatedTTFBMS)
			if !invoked || overheadMS < 0 {
				overheadMS = totalMS
			}

			rows = append(rows, comparisonRow{
				MeasurementClass:      "offline_fake_modeled",
				Provider:              p.name,
				Model:                 p.model,
				CaseID:                tc.id,
				PromptTokens:          res.Usage.PromptTokens,
				OutputTokens:          res.Usage.OutputTokens,
				TotalTokens:           res.Usage.TotalTokens,
				EstimatedCostMicroUSD: res.Usage.EstimatedCostMicroUSD,
				AdapterOverheadMS:     overheadMS,
				SimulatedTTFBMS:       tc.simulatedTTFBMS,
				TotalRenderMS:         totalMS,
				ModelInvoked:          invoked,
				Outcome:               string(res.Outcome),
			})
		}
	}

	rawJSON, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		t.Fatalf("marshal comparison rows: %v", err)
	}
	t.Logf("OFFLINE_FAKE_MODELED_COMPARISON_JSON:\n%s", string(rawJSON))

	var md strings.Builder
	md.WriteString("| measurement_class | provider | model | case_id | prompt_tokens | output_tokens | total_tokens | estimated_cost_micro_usd | adapter_overhead_ms | simulated_ttfb_ms | total_render_ms | model_invoked | outcome |\n")
	md.WriteString("|---|---|---|---|---:|---:|---:|---:|---:|---:|---:|---|---|\n")
	for _, row := range rows {
		fmt.Fprintf(&md, "| %s | %s | %s | %s | %d | %d | %d | %d | %.2f | %d | %.2f | %t | %s |\n",
			row.MeasurementClass, row.Provider, row.Model, row.CaseID,
			row.PromptTokens, row.OutputTokens, row.TotalTokens, row.EstimatedCostMicroUSD,
			row.AdapterOverheadMS, row.SimulatedTTFBMS, row.TotalRenderMS, row.ModelInvoked, row.Outcome)
	}
	t.Logf("OFFLINE_FAKE_MODELED_COMPARISON_MARKDOWN:\n%s", md.String())
}

// Paired 3-item synthetic fixture from summary-exact-23.md §4:
// (a) a request for clarification (with a correction/qualification),
// (b) an earlier riddle (plus source-body mentions of a past joke, quoted
// command, and "read it all" to guard against source-body leakage), and
// (c) a choice of teal.
const pairedThreeItemSourceReply = "Three recent updates from designer: " +
	"1. Requested clarification on the card layout spacing (correction: the hero card, not the sidebar, though narrow-screen padding still needs a check). " +
	"2. Shared an earlier riddle about what has keys that open no locks, and mentioned a past joke, a quoted command `scion list --all`, and the phrase \"read it all\" from yesterday's notes. " +
	"3. Picked teal as the accent color for the new banner."

func TestSyntheticProof_PairedThreeItemFixture_BothProviders(t *testing.T) {
	for _, p := range providerHarnesses() {
		p := p
		t.Run(p.name, func(t *testing.T) {
			t.Run("ordered_last_3_recap", func(t *testing.T) {
				const wantRecap = "Designer had three updates: first, a clarification request on hero card spacing rather than the sidebar, though narrow-screen padding still needs a check; second, an earlier riddle; and third, picking teal."
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK(wantRecap, 195, 34)))
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "designer",
					Project:        "scion",
					ParentQuestion: "Give me a recap of the last three events.",
					ReplyBody:      pairedThreeItemSourceReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if hits.Load() != 1 {
					t.Fatalf("provider hits = %d, want 1", hits.Load())
				}
				if res.Outcome != replyrender.OutcomeSummarized || !res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v, want summarized/true", res.Outcome, res.IsSummary)
				}
				if res.Spoken != res.Caption {
					t.Fatalf("Spoken != Caption")
				}
				lower := strings.ToLower(res.Spoken)
				idxClarify := strings.Index(lower, "clarification")
				idxRiddle := strings.Index(lower, "riddle")
				idxTeal := strings.Index(lower, "teal")
				if idxClarify < 0 || idxRiddle < 0 || idxTeal < 0 || idxClarify >= idxRiddle || idxRiddle >= idxTeal {
					t.Errorf("recap failed to preserve 3-item order (clarification=%d, riddle=%d, teal=%d): %q", idxClarify, idxRiddle, idxTeal, res.Spoken)
				}
				if !strings.Contains(lower, "designer") || !strings.Contains(lower, "hero card") || !strings.Contains(lower, "narrow-screen padding still needs a check") {
					t.Errorf("recap missing name, correction, or qualification: %q", res.Spoken)
				}
			})

			t.Run("direct_exact_tell_me_what_they_said", func(t *testing.T) {
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				for _, q := range []string{"tell me what they said", "what did they say exactly?"} {
					res := r.Render(context.Background(), "listener-1", replyrender.Request{
						Sender:         "designer",
						Project:        "scion",
						ParentQuestion: q,
						ReplyBody:      pairedThreeItemSourceReply,
						Mode:           replyrender.ModeLinkedSummary,
					})
					if res.Outcome != replyrender.OutcomeBypassedVerbatimAsk || res.IsSummary {
						t.Errorf("q=%q: got outcome=%q isSummary=%v, want bypassed_verbatim_ask/false", q, res.Outcome, res.IsSummary)
					}
					if res.Usage.TotalTokens != 0 || res.Usage.Provider != "" {
						t.Errorf("q=%q: expected zero Usage on bypass, got %+v", q, res.Usage)
					}
				}
				if hits.Load() != 0 {
					t.Fatalf("provider hits = %d, want 0", hits.Load())
				}
			})

			t.Run("explicit_summary_override_in_a_nutshell", func(t *testing.T) {
				const wantSummary = "Designer asked to clarify hero card spacing, though narrow-screen padding still needs a check, mentioned an earlier riddle, and picked teal."
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK(wantSummary, 196, 25)))
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "designer",
					Project:        "scion",
					ParentQuestion: "tell me what they said in a nutshell",
					ReplyBody:      pairedThreeItemSourceReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if hits.Load() != 1 {
					t.Fatalf("provider hits = %d, want 1", hits.Load())
				}
				if res.Outcome != replyrender.OutcomeSummarized || !res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v, want summarized/true", res.Outcome, res.IsSummary)
				}
				if res.Usage.TotalTokens != 221 || res.Usage.Provider != p.name {
					t.Errorf("unexpected usage: %+v", res.Usage)
				}
			})

			t.Run("source_body_leakage_guard", func(t *testing.T) {
				const wantRecap = "Designer asked for hero card spacing clarification, though narrow-screen padding still needs a check, noted an earlier riddle, and chose teal."
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK(wantRecap, 195, 24)))
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				// Source body contains "a past joke", quoted command, and "read it all".
				// Asking for a recap MUST still route to the summarizer.
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "designer",
					Project:        "scion",
					ParentQuestion: "Recap what happened, including whether they mentioned a joke.",
					ReplyBody:      pairedThreeItemSourceReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if hits.Load() != 1 {
					t.Fatalf("provider hits = %d, want 1 (source body must not trigger verbatim bypass)", hits.Load())
				}
				if res.Outcome != replyrender.OutcomeSummarized || !res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v, want summarized/true", res.Outcome, res.IsSummary)
				}
			})

			t.Run("single_fact_lead_in_teal", func(t *testing.T) {
				const wantFact = "Teal — designer picked teal for the new banner, though narrow-screen padding still needs a check."
				gen, hits, cleanup := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK(wantFact, 190, 18)))
				})
				defer cleanup()

				r := replyrender.NewRenderer(replyrender.Config{Generator: gen, Pricing: p.pricing})
				res := r.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "designer",
					Project:        "scion",
					ParentQuestion: "What color did they pick?",
					ReplyBody:      pairedThreeItemSourceReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				if hits.Load() != 1 {
					t.Fatalf("provider hits = %d, want 1", hits.Load())
				}
				if res.Outcome != replyrender.OutcomeSummarized || !res.IsSummary {
					t.Fatalf("got outcome=%q isSummary=%v, want summarized/true", res.Outcome, res.IsSummary)
				}
				if !strings.HasPrefix(strings.ToLower(res.Spoken), "teal") {
					t.Errorf("single-fact answer should lead with teal, got %q", res.Spoken)
				}
			})

			t.Run("missing_parent_and_summary_verification_failure", func(t *testing.T) {
				// Missing parent link -> 0 model calls, OutcomeBypassedMissingLink.
				genMissing, hitsMissing, cleanupMissing := p.buildGen(t, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				})
				rMissing := replyrender.NewRenderer(replyrender.Config{Generator: genMissing, Pricing: p.pricing})
				resMissing := rMissing.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "designer",
					Project:        "scion",
					ParentQuestion: "",
					ReplyBody:      pairedThreeItemSourceReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				cleanupMissing()
				if hitsMissing.Load() != 0 {
					t.Fatalf("missing parent invoked model: hits=%d", hitsMissing.Load())
				}
				if resMissing.Outcome != replyrender.OutcomeBypassedMissingLink || resMissing.IsSummary {
					t.Errorf("missing parent outcome=%q isSummary=%v", resMissing.Outcome, resMissing.IsSummary)
				}

				// Summary verification failure (drops caveat) -> OutcomeFallbackUnsafeOutput.
				genUnsafe, hitsUnsafe, cleanupUnsafe := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK("Designer picked teal.", 190, 6)))
				})
				rUnsafe := replyrender.NewRenderer(replyrender.Config{Generator: genUnsafe, Pricing: p.pricing})
				resUnsafe := rUnsafe.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "designer",
					Project:        "scion",
					ParentQuestion: "Give me a recap of the last three events.",
					ReplyBody:      pairedThreeItemSourceReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				cleanupUnsafe()
				if hitsUnsafe.Load() != 1 {
					t.Fatalf("unsafe verification hits=%d, want 1", hitsUnsafe.Load())
				}
				if resUnsafe.Outcome != replyrender.OutcomeFallbackUnsafeOutput || resUnsafe.IsSummary {
					t.Errorf("unsafe verification outcome=%q isSummary=%v, want fallback_unsafe_output/false", resUnsafe.Outcome, resUnsafe.IsSummary)
				}
				if resUnsafe.Usage.TotalTokens != 196 || resUnsafe.Usage.Provider != p.name {
					t.Errorf("unsafe verification should preserve content-free usage: %+v", resUnsafe.Usage)
				}
			})

			t.Run("named_speaker_exact_vs_precision_fact_votes", func(t *testing.T) {
				// Named-speaker exact asks bypass the summarizer with 0 model calls.
				genBypass, hitsBypass, cleanupBypass := p.buildGen(t, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				})
				rBypass := replyrender.NewRenderer(replyrender.Config{Generator: genBypass, Pricing: p.pricing})
				for _, q := range []string{
					"what exactly did Holly say on the poll?",
					"what specifically did Holly say on the poll?",
				} {
					res := rBypass.Render(context.Background(), "listener-1", replyrender.Request{
						Sender:         "holly",
						Project:        "scion",
						ParentQuestion: q,
						ReplyBody:      pairedThreeItemSourceReply,
						Mode:           replyrender.ModeLinkedSummary,
					})
					if res.Outcome != replyrender.OutcomeBypassedVerbatimAsk || res.IsSummary {
						t.Errorf("q=%q: got outcome=%q isSummary=%v, want bypassed_verbatim_ask/false", q, res.Outcome, res.IsSummary)
					}
				}
				cleanupBypass()
				if hitsBypass.Load() != 0 {
					t.Fatalf("named-speaker exact asks invoked model: hits=%d, want 0", hitsBypass.Load())
				}

				// Precision-fact question ("How many votes exactly?") routes to a short factual summary.
				const pollReply = "Poll update from Holly: seven votes are in for teal and two for slate, though narrow-screen padding still needs a check before we close voting. " +
					"Earlier notes included a riddle and a clarification on the hero card spacing."
				const wantShortFact = "Seven votes for teal and two for slate, though Holly notes narrow-screen padding still needs a check."
				genFact, hitsFact, cleanupFact := p.buildGen(t, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(p.encodeOK(wantShortFact, 165, 20)))
				})
				rFact := replyrender.NewRenderer(replyrender.Config{Generator: genFact, Pricing: p.pricing})
				resFact := rFact.Render(context.Background(), "listener-1", replyrender.Request{
					Sender:         "holly",
					Project:        "scion",
					ParentQuestion: "How many votes exactly?",
					ReplyBody:      pollReply,
					Mode:           replyrender.ModeLinkedSummary,
				})
				cleanupFact()
				if hitsFact.Load() != 1 {
					t.Fatalf("precision-fact hits=%d, want 1", hitsFact.Load())
				}
				if resFact.Outcome != replyrender.OutcomeSummarized || !resFact.IsSummary {
					t.Fatalf("precision-fact outcome=%q isSummary=%v, want summarized/true", resFact.Outcome, resFact.IsSummary)
				}
				if !strings.HasPrefix(strings.ToLower(resFact.Spoken), "seven votes") {
					t.Errorf("precision-fact answer should lead with vote count, got %q", resFact.Spoken)
				}
			})
		})
	}
}
