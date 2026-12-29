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

package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/GoogleCloudPlatform/scion/pkg/util/ssrfclient"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// Compile-time checks that Adapter satisfies voiceproto.Provider,
// LocalSpeechDiscarder, memory.MemoryRefreshProvider, and
// memory.MemoryLifecycleProvider.
var (
	_ voiceproto.Provider                    = (*Adapter)(nil)
	_ voiceproto.LocalSpeechDiscarder        = (*Adapter)(nil)
	_ voiceproto.CatalogRefresher            = (*Adapter)(nil)
	_ voiceproto.VerifiedSpeechInputReporter = (*Adapter)(nil)
	_ memory.MemoryRefreshProvider           = (*Adapter)(nil)
	_ memory.MemoryLifecycleProvider         = (*Adapter)(nil)
)

// AdapterStats exposes thread-safe counters for observability and offline verification.
type AdapterStats struct {
	SuppressedPreambles  int
	WaitingCuesEmitted   int
	InvariantOverrides   int
	ToolCallsReceived    int
	DelayedRepliesSpoken int
}

// Adapter implements voiceproto.Provider against the Gemini Live
// BidiGenerateContent WebSocket API in turn-based mode.
type Adapter struct {
	cfg    Config
	dialer *websocket.Dialer

	// turnMu serializes WebSocket lifecycle and turn-based wire exchanges so
	// concurrent callers never interleave reads/writes on the connection.
	turnMu sync.Mutex
	conn   *websocket.Conn
	closed bool
	// lastOpDeadline is the effective deadline of the most recent I/O
	// operation, kept for content-free planning diagnostics (guarded by turnMu).
	lastOpDeadline                 time.Duration
	lastOpFromCtx                  bool // deadline clamped to an earlier parent-context deadline
	expectTrailingToolTurnComplete bool

	// stateMu guards audioCache, missingAudio, seenReceiptRefs, and stats
	// independently so SynthesizeSpeech cache hits and Stats reads do not block
	// on wire I/O.
	stateMu              sync.Mutex
	audioCache           map[string][]byte
	audioTranscripts     map[string]string
	audioCacheOrder      []string
	audioCacheBytes      int
	missingAudio         map[string]error
	missingAudioOrder    []string
	seenReceiptRefs      map[string]bool
	seenReceiptRefsOrder []string
	stats                AdapterStats

	// synthSem bounds concurrent isolated delayed-reply synthesis connections.
	synthSem chan struct{}

	// memMu guards pending personal memory snapshot updates independently of
	// turnMu so RefreshMemoryContext never blocks behind an in-flight provider
	// turn and enforces monotonic version + paused-precedence ordering.
	memMu         sync.Mutex
	memorySnap    memory.Snapshot
	memoryEnabled bool
	memoryDirty   bool
}

// NewAdapter validates cfg and constructs a Gemini Live turn-based adapter.
// No network connection is opened until Connect or the first provider call.
func NewAdapter(cfg Config) (*Adapter, error) {
	norm, err := cfg.normalized()
	if err != nil {
		return nil, err
	}
	dialer := &websocket.Dialer{
		HandshakeTimeout: norm.TurnTimeout,
	}
	if norm.RequireTLS {
		// Enforce dial-time SSRF protection (blocking private, loopback,
		// link-local/metadata, and special ranges, and dialing the validated
		// IP directly to close DNS-rebinding windows) and disable env proxies.
		transport := ssrfclient.NewTransport(ssrfclient.Config{
			Dialer: &net.Dialer{
				Timeout:   norm.TurnTimeout,
				KeepAlive: 30 * time.Second,
			},
		})
		dialer.Proxy = nil
		dialer.NetDialContext = transport.DialContext
	}
	return &Adapter{
		cfg:              norm,
		dialer:           dialer,
		memorySnap:       norm.Memory.Clone(),
		memoryEnabled:    norm.MemoryEnabled,
		audioCache:       make(map[string][]byte),
		audioTranscripts: make(map[string]string),
		missingAudio:     make(map[string]error),
		seenReceiptRefs:  make(map[string]bool),
		synthSem:         make(chan struct{}, norm.MaxConcurrentSyntheses),
	}, nil
}

// ProviderFamily implements voiceproto.ProviderFamilyReporter.
func (*Adapter) ProviderFamily() string { return "gemini" }

// HasVerifiedSpeechInput implements voiceproto.VerifiedSpeechInputReporter.
// Gemini Live audio-only turns do not enable inputAudioTranscription, so
// spoken follow-ups cannot carry independent verified input evidence.
func (*Adapter) HasVerifiedSpeechInput() bool { return false }

// Stats returns a point-in-time snapshot of adapter counters.
func (a *Adapter) Stats() AdapterStats {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.stats
}

// Connect resolves server-side credentials (failing closed if missing),
// dials the Gemini Live WebSocket endpoint using header auth, and completes
// the BidiGenerateContent setup handshake.
func (a *Adapter) Connect(ctx context.Context) error {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	return a.ensureConnectedLocked(ctx)
}

// Close closes any active Gemini Live WebSocket connection, clears cached
// audio state, and marks the adapter closed.
func (a *Adapter) Close() error {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	a.closed = true
	a.expectTrailingToolTurnComplete = false
	a.clearCaches()
	if a.conn == nil {
		return nil
	}
	err := a.conn.Close()
	a.conn = nil
	return err
}

// PlanUtterance sends a committed user utterance turn to Gemini Live and waits
// for either a send_agent_message tool call or an unmuted clarification reply.
//
// Quiet routing: any pre-outcome audio or transcript emitted before a toolCall
// is buffered and discarded so the assistant never states or implies a send
// succeeded prior to a Hub receipt. When WaitingCueEnabled is set, a short
// non-verbal PCM16 waiting cue is emitted via OnWaitingCue.
//
// No-tool direct outcome gating: when the turn completes without a tool call,
// replies are validated through voiceproto.ValidateDirectAnswer (bounded direct
// conversational answers, Hub-rendered canonical clarifications, and canonical
// truthful limitations). On verified text turns, rejected replies that target
// multiple authorized agents fall back to AmbiguousTranscriptFallback. All
// other unsupported no-tool speech and captions are suppressed so Session emits
// a safe, visible truthful limitation without exposing suppressed provider
// content or retrying the turn.
func (a *Adapter) PlanUtterance(ctx context.Context, req voiceproto.UtteranceRequest) (voiceproto.ProviderPlan, error) {
	hasAudio := len(req.AudioPCM16) > 0
	hasTranscript := strings.TrimSpace(req.Transcript) != ""
	if !hasAudio && !hasTranscript {
		return voiceproto.ProviderPlan{}, errors.New("gemini live: utterance audio or transcript is required")
	}

	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	a.lastOpDeadline, a.lastOpFromCtx = 0, false

	// If a previous toolCall turn never ran RespondToReceipt, reset the stream
	// before starting a new utterance so any stale trailing empty turnComplete
	// or unanswered server toolCall state cannot leak into this turn.
	if a.expectTrailingToolTurnComplete {
		a.resetConnLocked()
	}

	if err := a.ensureConnectedLocked(ctx); err != nil {
		return voiceproto.ProviderPlan{}, a.tagPlanPhase(ctx, voiceproto.PlanPhaseSetup, err)
	}

	// activityEndAt is when the activityEnd local socket write returned; zero
	// for text-only turns.
	var activityEndAt time.Time
	if hasAudio {
		if err := a.sendAudioUtteranceLocked(ctx, req.AudioPCM16, req.AudioFormat); err != nil {
			return voiceproto.ProviderPlan{}, a.tagPlanPhase(ctx, voiceproto.PlanPhaseAudioWrite, fmt.Errorf("gemini live: send audio utterance: %w", err))
		}
		activityEndAt = time.Now()
	} else {
		userText := req.Transcript
		if view := sanitizeActiveView(req.ActiveView); view != "" {
			userText = fmt.Sprintf("[active_view=%s] %s", view, req.Transcript)
		}
		turnMsg := clientContentEnvelope{
			ClientContent: clientContentPayload{
				Turns: []wireContent{
					{
						Role:  "user",
						Parts: []wirePart{{Text: userText}},
					},
				},
				TurnComplete: true,
			},
		}
		if err := a.writeJSONLocked(ctx, turnMsg); err != nil {
			return voiceproto.ProviderPlan{}, a.tagPlanPhase(ctx, voiceproto.PlanPhaseTextWrite, fmt.Errorf("gemini live: send utterance: %w", err))
		}
	}

	var audioBuf bytes.Buffer
	var transcriptParts []string

	diag := &voiceproto.EnvelopeDiagnostics{}
	for envelopes := 0; ; envelopes++ {
		env, err := a.readEnvelopeLocked(ctx)
		if err != nil {
			phase := voiceproto.PlanPhaseFirstRead
			if envelopes > 0 {
				phase = voiceproto.PlanPhaseLaterRead
			}
			tagged := a.tagPlanPhase(ctx, phase, fmt.Errorf("gemini live: read plan response: %w", err))
			if pe, ok := tagged.(*voiceproto.PlanPhaseError); ok {
				pe.Envelope = diag
			}
			return voiceproto.ProviderPlan{}, tagged
		}
		recordEnvelope(diag, env, activityEndAt)
		if env.GoAway != nil {
			a.resetConnLocked()
			return voiceproto.ProviderPlan{}, errors.New("gemini live: server sent goAway during utterance planning")
		}

		// Buffer pre-outcome audio and transcript chunks until we know whether
		// this turn routes to a tool call or resolves as an unmuted clarification.
		if env.ServerContent != nil {
			if err := appendServerContent(env.ServerContent, &audioBuf, &transcriptParts, a.cfg.MaxTurnAudioBytes); err != nil {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, err
			}
		}

		if env.ToolCall != nil && len(env.ToolCall.FunctionCalls) > 0 {
			if rc, isRead, err := a.extractReadCall(env.ToolCall.FunctionCalls, req.RequestID); isRead {
				if err != nil {
					a.resetConnLocked()
					return voiceproto.ProviderPlan{}, err
				}
				for _, fc := range env.ToolCall.FunctionCalls {
					if fc.Name == proposeMemoryToolName || fc.Name == listMemoryToolName {
						a.resetConnLocked()
						return voiceproto.ProviderPlan{}, fmt.Errorf("%w: gemini live emitted read_context with %s", voiceproto.ErrInvalidProviderResponse, fc.Name)
					}
				}
				// Quiet read: discard any buffered pre-call speech and mark the
				// trailing empty turnComplete boundary like a send call.
				audioBuf.Reset()
				transcriptParts = nil
				a.expectTrailingToolTurnComplete = true
				a.stateMu.Lock()
				a.stats.ToolCallsReceived++
				a.stateMu.Unlock()
				return voiceproto.ProviderPlan{
					ReadCall: rc,
					Evidence: &voiceproto.InputEvidence{
						Source:      "gemini_input_transcription",
						Unavailable: true,
					},
				}, nil
			}
			allowPropose := a.cfg.MemoryEnabled
			allowList := a.cfg.MemoryEnabled
			if a.cfg.Catalog != nil {
				allowPropose = a.cfg.Catalog.AllowsMemoryPropose()
				allowList = a.cfg.Catalog.AllowsMemoryList()
			}
			fc, err := extractPlanToolCallWithCaps(env.ToolCall.FunctionCalls, allowPropose, allowList, a.cfg.Catalog != nil, a.cfg.SpokenPlayTool)
			if err != nil {
				a.resetConnLocked()
				return voiceproto.ProviderPlan{}, err
			}

			// Quiet routing: discard any buffered pre-tool-call speech/captions.
			suppressed := audioBuf.Len() > 0 || len(transcriptParts) > 0
			audioBuf.Reset()
			transcriptParts = nil

			a.stateMu.Lock()
			a.stats.ToolCallsReceived++
			if suppressed {
				a.stats.SuppressedPreambles++
			}
			a.stateMu.Unlock()

			if fc.Name == catalog.RequestHelpToolName {
				mode := strings.ToLower(stringArg(fc.Args, "mode"))
				var negative bool
				switch mode {
				case "capabilities":
					negative = false
				case "limits":
					negative = true
				default:
					a.resetConnLocked()
					return voiceproto.ProviderPlan{}, fmt.Errorf("%w: invalid request_help mode %q", voiceproto.ErrInvalidProviderResponse, mode)
				}
				// Hub owns the prepared help answer (no toolResponse sent on
				// this upstream WebSocket); reset cleanly for the next turn.
				a.resetConnLocked()
				return voiceproto.ProviderPlan{
					RequestHelpCall: &voiceproto.RequestHelpCall{
						ProviderToolCallID: fc.ID,
						RequestID:          req.RequestID,
						Negative:           negative,
					},
				}, nil
			}

			if fc.Name == voiceproto.PendingReplyToolName {
				intent, perr := voiceproto.ParsePendingReplyArgs(fc.Args)
				if perr != nil {
					a.resetConnLocked()
					return voiceproto.ProviderPlan{}, fmt.Errorf("%w: %v", voiceproto.ErrInvalidProviderResponse, perr)
				}
				// Hub owns the spoken answer and playback; no toolResponse is
				// sent on this upstream WebSocket.
				a.resetConnLocked()
				return voiceproto.ProviderPlan{
					PendingReplyCall: &voiceproto.PendingReplyCall{
						ProviderToolCallID: fc.ID,
						RequestID:          req.RequestID,
						Intent:             intent,
					},
				}, nil
			}

			if fc.Name == proposeMemoryToolName {
				// Confirmation is asynchronous via the browser card (no immediate
				// toolResponse on this upstream WebSocket), so reset the upstream
				// connection cleanly for the next turn.
				a.resetConnLocked()
				return voiceproto.ProviderPlan{
					ProposeMemoryCall: &memory.ProposeMemoryCall{
						ProviderToolCallID: fc.ID,
						RequestID:          req.RequestID,
						Kind:               stringArg(fc.Args, "kind"),
						Key:                stringArg(fc.Args, "key"),
						Value:              stringArg(fc.Args, "value"),
						DisplayText:        stringArg(fc.Args, "display_text"),
						ScopeHint:          stringArg(fc.Args, "scope_hint"),
					},
				}, nil
			}
			if fc.Name == listMemoryToolName {
				// Deterministic Hub-authored read does not return a toolResponse
				// on this upstream WebSocket; reset cleanly for the next turn.
				a.resetConnLocked()
				return voiceproto.ProviderPlan{
					ListMemoryCall: &memory.ListMemoryCall{
						ProviderToolCallID: fc.ID,
						RequestID:          req.RequestID,
					},
				}, nil
			}

			// Gemini Live may emit one trailing empty serverContent.turnComplete
			// immediately after toolCall; mark the boundary so RespondToReceipt
			// does not misattribute it as the toolResponse completion.
			a.expectTrailingToolTurnComplete = true

			call := &voiceproto.ProviderToolCall{
				ProviderToolCallID: fc.ID,
				RequestID:          req.RequestID,
				TargetHint:         stringArg(fc.Args, "target_hint"),
				ProjectHint:        stringArg(fc.Args, "project_hint"),
				Body:               stringArg(fc.Args, "body"),
			}
			if call.Body == "" {
				call.Body = req.Transcript
			}

			// Optional short non-verbal waiting cue (never verbalizes a send claim).
			if a.cfg.WaitingCueEnabled {
				cuePCM := GenerateWaitingCuePCM(a.cfg.AudioFormat)
				a.stateMu.Lock()
				a.stats.WaitingCuesEmitted++
				a.stateMu.Unlock()
				if a.cfg.OnWaitingCue != nil {
					a.cfg.OnWaitingCue(ctx, call.RequestID, cuePCM)
				}
			}

			return voiceproto.ProviderPlan{
				ToolCall: call,
				Evidence: &voiceproto.InputEvidence{
					Source:      "gemini_input_transcription",
					Unavailable: true,
				},
			}, nil
		}

		if env.ServerContent != nil && env.ServerContent.TurnComplete {
			a.expectTrailingToolTurnComplete = false
			replyText := strings.TrimSpace(strings.Join(transcriptParts, " "))

			// Gate no-tool direct outcome through shared provider-neutral
			// ValidateDirectAnswer (direct answers, Hub-rendered canonical
			// clarifications, and truthful limitations).
			outcome, ok := ValidateDirectAnswer(replyText, voiceproto.DirectAnswerCheckContext{
				Transcript: req.Transcript,
				Directory:  a.cfg.Directory,
				Catalog:    a.cfg.Catalog,
			})
			if ok {
				if req.UtteranceID != "" {
					if audioBuf.Len() > 0 {
						a.putCachedAudioWithTranscript(req.UtteranceID, audioBuf.Bytes(), replyText)
					} else {
						a.markMissingAudio(req.UtteranceID, ErrReceiptAudioMissing)
					}
				}
				outCopy := outcome
				if outCopy.Kind == voiceproto.DirectOutcomeClarification && len(outCopy.Candidates) < 2 {
					// Standalone routing questions (no named candidates) must
					// preserve the validated question text so Session's
					// resolveDirectOutcome re-validates and Hub-renders
					// CanonicalClarificationText(nil) cleanly.
					outCopy.Text = replyText
				}
				return voiceproto.ProviderPlan{
					DirectReply: outCopy.Text,
					Direct:      &outCopy,
					Evidence: &voiceproto.InputEvidence{
						Source:      "gemini_input_transcription",
						Unavailable: true,
					},
				}, nil
			}

			// Rejected or empty no-tool reply: discard buffered model audio so
			// ungrounded or action-claiming speech can never be replayed.
			hadOutput := audioBuf.Len() > 0 || replyText != ""
			audioBuf.Reset()
			transcriptParts = nil

			// Deterministic clarification fallback ONLY for verified text turns
			// that explicitly target multiple authorized agents (never on
			// audio-only turns or withdrawals) — parity with OpenAI.
			if !hasAudio && hasTranscript {
				if fallback := voiceproto.AmbiguousTranscriptFallback(req.Transcript, a.cfg.Directory); fallback != "" {
					out, _ := ValidateDirectAnswer(fallback, voiceproto.DirectAnswerCheckContext{
						Transcript: req.Transcript,
						Directory:  a.cfg.Directory,
					})
					if out.Kind != voiceproto.DirectOutcomeClarification {
						out = voiceproto.DirectOutcome{
							Kind: voiceproto.DirectOutcomeClarification,
							Text: fallback,
						}
					}
					return voiceproto.ProviderPlan{
						DirectReply: out.Text,
						Direct:      &out,
						Evidence: &voiceproto.InputEvidence{
							Source:      "gemini_input_transcription",
							Unavailable: true,
						},
					}, nil
				}
			}

			if hadOutput {
				a.stateMu.Lock()
				a.stats.SuppressedPreambles++
				a.stateMu.Unlock()
			}
			return voiceproto.ProviderPlan{
				Evidence: &voiceproto.InputEvidence{
					Source:      "gemini_input_transcription",
					Unavailable: true,
				},
			}, nil
		}
	}
}

// RespondToReceipt delivers the Hub's authoritative ToolResultMessage back to
// Gemini Live as a toolResponse bound to providerToolCallID, collects the
// spoken response, and enforces the constrained canonical receipt invariant
// before returning.
func (a *Adapter) RespondToReceipt(ctx context.Context, providerToolCallID string, receipt voiceproto.ToolResultMessage) (voiceproto.SpokenResponse, error) {
	if strings.TrimSpace(providerToolCallID) == "" {
		return voiceproto.SpokenResponse{}, errors.New("gemini live: provider_tool_call_id is required")
	}
	if err := receipt.Validate(); err != nil {
		return voiceproto.SpokenResponse{}, fmt.Errorf("gemini live: invalid tool receipt: %w", err)
	}

	a.turnMu.Lock()
	defer a.turnMu.Unlock()

	if err := a.ensureConnectedLocked(ctx); err != nil {
		return voiceproto.SpokenResponse{}, err
	}

	respMsg := toolResponseEnvelope{
		ToolResponse: toolResponsePayload{
			FunctionResponses: []wireFunctionResponse{
				{
					ID:       providerToolCallID,
					Name:     sendAgentMessageToolName,
					Response: buildToolResponseMap(receipt),
				},
			},
		},
	}
	if err := a.writeJSONLocked(ctx, respMsg); err != nil {
		return voiceproto.SpokenResponse{}, fmt.Errorf("gemini live: send toolResponse: %w", err)
	}

	var audioBuf bytes.Buffer
	var transcriptParts []string

	for {
		env, err := a.readEnvelopeLocked(ctx)
		if err != nil {
			return voiceproto.SpokenResponse{}, fmt.Errorf("gemini live: read receipt response: %w", err)
		}
		if env.GoAway != nil {
			a.resetConnLocked()
			return voiceproto.SpokenResponse{}, errors.New("gemini live: server sent goAway during receipt response")
		}
		if env.ToolCall != nil && len(env.ToolCall.FunctionCalls) > 0 {
			a.resetConnLocked()
			return voiceproto.SpokenResponse{}, fmt.Errorf("%w: during receipt response", ErrUnexpectedToolCall)
		}
		if env.ServerContent != nil {
			if err := appendServerContent(env.ServerContent, &audioBuf, &transcriptParts, a.cfg.MaxTurnAudioBytes); err != nil {
				a.resetConnLocked()
				return voiceproto.SpokenResponse{}, err
			}
			if env.ServerContent.TurnComplete {
				// Absorb at most one stale empty turnComplete trailing the prior
				// toolCall turn so receipt audio cannot slip into a later turn.
				if a.expectTrailingToolTurnComplete && audioBuf.Len() == 0 && len(transcriptParts) == 0 {
					a.expectTrailingToolTurnComplete = false
					continue
				}
				a.expectTrailingToolTurnComplete = false
				break
			}
			if audioBuf.Len() > 0 || len(transcriptParts) > 0 {
				a.expectTrailingToolTurnComplete = false
			}
		}
	}

	rawText := strings.TrimSpace(strings.Join(transcriptParts, " "))
	if audioBuf.Len() == 0 && rawText == "" {
		// Uncertain/empty turn completion: reset stream state before reuse so
		// any late server frames cannot bleed into subsequent turns.
		a.resetConnLocked()
	}

	safeText, invReason := enforceReceiptWithDirectory(receipt, rawText, a.cfg.Directory)
	a.recordSeenReceiptRef(receipt.RequestID)
	if invReason != "" {
		a.stateMu.Lock()
		a.stats.InvariantOverrides++
		a.stateMu.Unlock()
		// Discard non-compliant provider audio; SynthesizeSpeech will either
		// use CanonicalSynthesizer for safeText or return ErrSpeechUnavailable.
		a.markMissingAudio(receipt.RequestID, &ReceiptInvariantError{Reason: invReason})
		return voiceproto.SpokenResponse{
			Text:                  safeText,
			FrameCount:            1,
			RawProviderTranscript: rawText,
			InvariantOverridden:   true,
		}, nil
	}

	if audioBuf.Len() == 0 {
		// Text-only provider output: never fabricate synthetic counter frames.
		a.markMissingAudio(receipt.RequestID, ErrReceiptAudioMissing)
		return voiceproto.SpokenResponse{
			Text:                  safeText,
			FrameCount:            1,
			RawProviderTranscript: rawText,
		}, nil
	}

	rawPCM := audioBuf.Bytes()
	a.putCachedAudioWithTranscript(receipt.RequestID, rawPCM, rawText)
	frameCount := 1
	if bpf := a.cfg.AudioFormat.BytesPerFrame(); bpf > 0 {
		frameCount = (len(rawPCM) + bpf - 1) / bpf
		if frameCount < 1 {
			frameCount = 1
		}
	}

	return voiceproto.SpokenResponse{
		Text:                  safeText,
		FrameCount:            frameCount,
		RawProviderTranscript: rawText,
	}, nil
}

// DiscardLocalSpeech immediately invalidates and zeroes any unused cached
// receipt or clarification audio (or missing-audio marker) for refID when
// Session skips playback (barge-in, presence away, queued turn, cancel, or
// disconnect), preventing an unused cache hit from ever being replayed.
func (a *Adapter) DiscardLocalSpeech(refID string) {
	if refID == "" {
		return
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if pcm, ok := a.audioCache[refID]; ok {
		a.audioCacheBytes -= len(pcm)
		clear(pcm)
		delete(a.audioCache, refID)
		delete(a.audioTranscripts, refID)
		a.audioCacheOrder = removeOrderKey(a.audioCacheOrder, refID)
	}
	if _, ok := a.missingAudio[refID]; ok {
		delete(a.missingAudio, refID)
		a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
	}
	if !a.seenReceiptRefs[refID] {
		a.seenReceiptRefs[refID] = true
		a.seenReceiptRefsOrder = append(a.seenReceiptRefsOrder, refID)
		for len(a.seenReceiptRefsOrder) > defaultMaxSeenReceiptRefs {
			oldest := a.seenReceiptRefsOrder[0]
			a.seenReceiptRefsOrder = a.seenReceiptRefsOrder[1:]
			delete(a.seenReceiptRefs, oldest)
		}
	}
}

// TryTakeLocalSpeech atomically checks and consumes any local-only speech
// outcome (non-verbal cue, cached receipt/clarification audio, local
// missing-audio failure, or receipt/stale-receipt guard) under lock with zero
// upstream network calls and zero budget charge.
//
// Network-capable CanonicalSynthesizer hooks are intentionally NOT invoked
// here; when a missingAudio entry has a CanonicalSynthesizer configured,
// TryTakeLocalSpeech returns handled=false so callers acquire rate-limiter
// budget before invoking SynthesizeSpeech.
//
// Receipt playback (SynthesisPurposeReceipt) ALWAYS stays local even after
// history eviction.
func (a *Adapter) TryTakeLocalSpeech(ctx context.Context, refID, text string, format voiceproto.AudioFormat) ([][]byte, bool, error) {
	frames, _, handled, err := a.tryTakeLocalSpeechWithTranscript(ctx, refID, text, format)
	return frames, handled, err
}

// TryTakeLocalSpeechWithTranscript is TryTakeLocalSpeech that also returns the
// provider's output transcript stored with cached audio. The transcript is
// empty when the provider reported none for this audio; it is never derived
// from text.
func (a *Adapter) TryTakeLocalSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat) ([][]byte, string, bool, error) {
	return a.tryTakeLocalSpeechWithTranscript(ctx, refID, text, format)
}

func (a *Adapter) tryTakeLocalSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat) ([][]byte, string, bool, error) {
	if err := format.Validate(); err != nil {
		return nil, "", true, fmt.Errorf("gemini live: invalid audio format: %w", err)
	}

	purpose := voiceproto.SynthesisPurposeFromContext(ctx)

	// 1. Non-verbal cues are generated locally with zero provider round-trips.
	if purpose == voiceproto.SynthesisPurposeCue || voiceproto.IsCueRequest(refID, text) {
		return [][]byte{GenerateWaitingCuePCM(format)}, "", true, nil
	}

	a.stateMu.Lock()
	// 2. If ctx is already cancelled, atomically evict & zero any pending local
	//    entry for refID so it cannot leak or fall through to remote synthesis.
	if err := ctx.Err(); err != nil {
		if refID != "" {
			if pcm, ok := a.audioCache[refID]; ok {
				a.audioCacheBytes -= len(pcm)
				clear(pcm)
				delete(a.audioCache, refID)
				delete(a.audioTranscripts, refID)
				a.audioCacheOrder = removeOrderKey(a.audioCacheOrder, refID)
			}
			if _, ok := a.missingAudio[refID]; ok {
				delete(a.missingAudio, refID)
				a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
			}
		}
		a.stateMu.Unlock()
		return nil, "", true, err
	}

	// 3. Single-use cached provider audio produced during PlanUtterance or RespondToReceipt.
	if refID != "" {
		if pcm, ok := a.audioCache[refID]; ok {
			transcript := a.audioTranscripts[refID]
			a.audioCacheBytes -= len(pcm)
			delete(a.audioCache, refID)
			delete(a.audioTranscripts, refID)
			a.audioCacheOrder = removeOrderKey(a.audioCacheOrder, refID)
			a.stateMu.Unlock()
			frames, err := framePCM16(pcm, format)
			clear(pcm)
			return frames, transcript, true, err
		}

		// 4. Missing-audio marker (overridden or text-only turn). Exact
		//    recall never falls back to canonical synthesis.
		if reason, ok := a.missingAudio[refID]; ok {
			if a.cfg.CanonicalSynthesizer != nil && purpose != voiceproto.SynthesisPurposeExactRecall {
				// Keep network-capable CanonicalSynthesizer outside the
				// local-only path so it remains subject to rate-limiter budget.
				a.stateMu.Unlock()
				return nil, "", false, nil
			}
			delete(a.missingAudio, refID)
			a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
			a.stateMu.Unlock()
			if reason == nil {
				reason = ErrSpeechUnavailable
			}
			return nil, "", true, reason
		}

		// 5. Stale/evicted/already-consumed receipt guard.
		if a.seenReceiptRefs[refID] {
			a.stateMu.Unlock()
			return nil, "", true, ErrSpeechUnavailable
		}
	}
	a.stateMu.Unlock()

	// 6. Receipt playback and exact recall ALWAYS stay local even after
	//    history eviction.
	if purpose == voiceproto.SynthesisPurposeReceipt || purpose == voiceproto.SynthesisPurposeExactRecall {
		return nil, "", true, ErrSpeechUnavailable
	}

	// 7. Explicit miss: caller may proceed to budgeted remote synthesis.
	return nil, "", false, nil
}

// SynthesizeSpeech returns framed PCM16 audio for refID.
func (a *Adapter) SynthesizeSpeech(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, error) {
	frames, _, err := a.synthesizeSpeech(ctx, refID, text, format, frameCount)
	return frames, err
}

// SynthesizeSpeechWithTranscript implements voiceproto.TranscriptSynthesizer.
// It follows exactly the same paths as SynthesizeSpeech (zero extra provider
// calls) and additionally returns the provider's output transcript for the
// buffered audio. The transcript is empty whenever the provider did not report
// one for this audio (local cues, cached routing audio, canonical fallback,
// or an isolated turn without outputTranscription); it is never fabricated
// from the input text.
func (a *Adapter) SynthesizeSpeechWithTranscript(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	return a.synthesizeSpeech(ctx, refID, text, format, frameCount)
}

// SynthesizeCatchupRecap implements voiceproto.CatchupRecapSynthesizer over an
// isolated, tool-free Gemini Live WebSocket turn using the shared grouped
// catch-up summarizer system instruction and structured JSON prompt.
func (a *Adapter) SynthesizeCatchupRecap(ctx context.Context, req voiceproto.CatchupRecapRequest, format voiceproto.AudioFormat) ([][]byte, string, error) {
	if len(req.Groups) == 0 {
		return nil, "", errors.New("gemini live: catch-up recap groups are required")
	}
	recapCtx := voiceproto.WithSynthesisPurpose(ctx, voiceproto.SynthesisPurposeCatchupRecap)
	return a.synthesizeIsolated(recapCtx, speech.FormatCatchupRecapPrompt(req), format)
}

func (a *Adapter) synthesizeSpeech(ctx context.Context, refID string, text string, format voiceproto.AudioFormat, _ int) ([][]byte, string, error) {
	frames, transcript, handled, err := a.tryTakeLocalSpeechWithTranscript(ctx, refID, text, format)
	if handled {
		return frames, transcript, err
	}

	// Budgeted CanonicalSynthesizer fallback for missing/overridden receipt audio.
	if reason, ok := a.takeMissingAudio(refID); ok {
		if reason == nil {
			reason = ErrSpeechUnavailable
		}
		if a.cfg.CanonicalSynthesizer != nil && voiceproto.SynthesisPurposeFromContext(ctx) != voiceproto.SynthesisPurposeExactRecall {
			frames, err := a.cfg.CanonicalSynthesizer(ctx, text, format)
			if err != nil {
				return nil, "", fmt.Errorf("%w: canonical synthesizer: %v", reason, err)
			}
			if len(frames) == 0 {
				return nil, "", reason
			}
			return frames, "", nil
		}
		return nil, "", reason
	}

	// Receipt playback must never open an isolated synthesis connection even if
	// a missing-audio marker was discarded between TryTakeLocalSpeech and
	// takeMissingAudio.
	if purpose := voiceproto.SynthesisPurposeFromContext(ctx); purpose == voiceproto.SynthesisPurposeReceipt || purpose == voiceproto.SynthesisPurposeExactRecall {
		return nil, "", ErrSpeechUnavailable
	}

	// Delayed reply or standalone speech synthesis over a dedicated,
	// short-lived, tool-free Gemini Live WebSocket connection isolated
	// from PlanUtterance routing state and history.
	if strings.TrimSpace(text) == "" {
		return nil, "", errors.New("gemini live: synthesis text is required")
	}

	return a.synthesizeIsolated(ctx, text, format)
}

func (a *Adapter) synthesizeIsolated(ctx context.Context, text string, format voiceproto.AudioFormat) ([][]byte, string, error) {
	a.turnMu.Lock()
	closed := a.closed
	a.turnMu.Unlock()
	if closed {
		return nil, "", errors.New("gemini live: adapter is closed")
	}

	select {
	case a.synthSem <- struct{}{}:
		defer func() { <-a.synthSem }()
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}

	secret, err := a.cfg.resolveCredential(ctx)
	if err != nil {
		return nil, "", err
	}

	headers := http.Header{}
	headers.Set("x-goog-api-key", secret)

	dialCtx, cancel := context.WithTimeout(ctx, a.cfg.TurnTimeout)
	defer cancel()

	conn, resp, err := a.dialer.DialContext(dialCtx, a.cfg.EndpointURL, headers)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, "", fmt.Errorf("gemini live: dial synthesis endpoint: %s", redactSecret(err.Error(), secret))
	}
	defer func() { _ = conn.Close() }()
	conn.SetReadLimit(a.cfg.MaxWSReadBytes)

	setupEnvReq := buildSynthesisSetupEnvelope(a.cfg)
	turnText := text
	switch voiceproto.SynthesisPurposeFromContext(ctx) {
	case voiceproto.SynthesisPurposeOffer:
		setupEnvReq = buildOfferSynthesisSetupEnvelope(a.cfg)
		turnText = speech.FormatOfferReadAloudPrompt(text)
	case voiceproto.SynthesisPurposeDelayedReply, voiceproto.SynthesisPurposeClarification:
		setupEnvReq = buildDelayedReplySynthesisSetupEnvelope(a.cfg)
		turnText = speech.FormatOfferReadAloudPrompt(text)
	case voiceproto.SynthesisPurposeCatchupRecap:
		setupEnvReq = buildRecapSynthesisSetupEnvelope(a.cfg)
	}

	if err := a.writeJSONConn(ctx, conn, setupEnvReq); err != nil {
		return nil, "", fmt.Errorf("gemini live: send synthesis setup: %s", redactSecret(err.Error(), secret))
	}
	setupEnv, err := a.readEnvelopeConn(ctx, conn)
	if err != nil {
		return nil, "", fmt.Errorf("gemini live: read synthesis setupComplete: %s", redactSecret(err.Error(), secret))
	}
	if setupEnv.SetupComplete == nil {
		return nil, "", errors.New("gemini live: expected setupComplete for synthesis connection")
	}

	turnMsg := clientContentEnvelope{
		ClientContent: clientContentPayload{
			Turns: []wireContent{
				{
					Role:  "user",
					Parts: []wirePart{{Text: turnText}},
				},
			},
			TurnComplete: true,
		},
	}
	if err := a.writeJSONConn(ctx, conn, turnMsg); err != nil {
		return nil, "", fmt.Errorf("gemini live: send synthesis turn: %w", err)
	}

	var audioBuf bytes.Buffer
	var transcriptParts []string
	for {
		env, err := a.readEnvelopeConn(ctx, conn)
		if err != nil {
			return nil, "", fmt.Errorf("gemini live: read synthesis response: %w", err)
		}
		if env.GoAway != nil {
			return nil, "", errors.New("gemini live: server sent goAway during speech synthesis")
		}
		if env.ToolCall != nil && len(env.ToolCall.FunctionCalls) > 0 {
			return nil, "", ErrUnexpectedToolCall
		}
		if env.ServerContent != nil {
			if err := appendServerContent(env.ServerContent, &audioBuf, nil, a.cfg.MaxTurnAudioBytes); err != nil {
				return nil, "", err
			}
			// Only the provider's audio transcription counts as a transcript;
			// model text parts are not evidence of what was spoken.
			if ot := env.ServerContent.OutputTranscription; ot != nil && ot.Text != "" {
				transcriptParts = append(transcriptParts, ot.Text)
			}
			if env.ServerContent.TurnComplete {
				break
			}
		}
	}
	// The provider may deliver output transcription deltas after turnComplete.
	// Collect trailing ones on the same connection for a short, bounded grace
	// period; this never issues another synthesis.
	onTurn := len(transcriptParts)
	transcriptParts = a.drainTrailingTranscript(ctx, conn, transcriptParts)
	voiceproto.ReportTranscriptShape(ctx, voiceproto.ShapeOfTranscriptDeltas(transcriptParts, len(transcriptParts)-onTurn))

	if audioBuf.Len() == 0 {
		return nil, "", ErrSpeechUnavailable
	}

	a.stateMu.Lock()
	a.stats.DelayedRepliesSpoken++
	a.stateMu.Unlock()

	frames, err := framePCM16(audioBuf.Bytes(), format)
	if err != nil {
		return nil, "", err
	}
	// Faithful provider transcript only; empty when none was reported. Deltas
	// are raw text slices (possibly mid-word) and are concatenated verbatim.
	return frames, joinTranscriptDeltas(transcriptParts), nil
}

// joinTranscriptDeltas concatenates raw deltas verbatim. A space is added only
// where a sentence-final mark directly meets the next word, so whole-sentence
// chunks stay separate while mid-word fragments ("Do", "ne") rejoin.
func joinTranscriptDeltas(parts []string) string {
	var b strings.Builder
	var last rune
	for _, p := range parts {
		if p == "" {
			continue
		}
		next, _ := utf8.DecodeRuneInString(p)
		if last != 0 && strings.ContainsRune(".!?", last) && (unicode.IsLetter(next) || unicode.IsDigit(next)) {
			b.WriteByte(' ')
		}
		b.WriteString(p)
		last, _ = utf8.DecodeLastRuneInString(p)
	}
	return strings.TrimSpace(b.String())
}

// trailingTranscriptGrace bounds how long synthesis waits after turnComplete
// for late output transcription deltas.
const trailingTranscriptGrace = 400 * time.Millisecond

func (a *Adapter) drainTrailingTranscript(ctx context.Context, conn *websocket.Conn, parts []string) []string {
	grace := trailingTranscriptGrace
	if a.cfg.TurnTimeout > 0 && a.cfg.TurnTimeout < grace {
		grace = a.cfg.TurnTimeout
	}
	if ctx.Err() != nil {
		return parts
	}
	// One deadline for the whole drain; context cancellation moves it to now
	// so a blocked read returns promptly.
	if err := conn.SetReadDeadline(time.Now().Add(grace)); err != nil {
		return parts
	}
	stopWatch := a.watchContextCancel(ctx, conn)
	defer stopWatch()
	for ctx.Err() == nil {
		var env serverEnvelope
		if err := conn.ReadJSON(&env); err != nil {
			break
		}
		if sc := env.ServerContent; sc != nil && sc.OutputTranscription != nil && sc.OutputTranscription.Text != "" {
			parts = append(parts, sc.OutputTranscription.Text)
		}
	}
	return parts
}

func (a *Adapter) sendAudioUtteranceLocked(ctx context.Context, pcm []byte, format voiceproto.AudioFormat) error {
	if format == (voiceproto.AudioFormat{}) {
		format = a.cfg.AudioFormat
	}
	if err := format.Validate(); err != nil {
		return fmt.Errorf("invalid utterance audio format: %w", err)
	}
	mimeType := fmt.Sprintf("audio/pcm;rate=%d", format.SampleRateHz)

	if err := a.writeJSONLocked(ctx, realtimeInputEnvelope{
		RealtimeInput: realtimeInputPayload{
			ActivityStart: &wireEmptyObject{},
		},
	}); err != nil {
		return err
	}

	chunkSize := DefaultAudioChunkBytes
	if chunkSize%2 != 0 {
		chunkSize--
	}
	for offset := 0; offset < len(pcm); offset += chunkSize {
		end := offset + chunkSize
		if end > len(pcm) {
			end = len(pcm)
		}
		chunk := pcm[offset:end]
		if err := a.writeJSONLocked(ctx, realtimeInputEnvelope{
			RealtimeInput: realtimeInputPayload{
				Audio: &wireBlob{
					MimeType: mimeType,
					Data:     base64.StdEncoding.EncodeToString(chunk),
				},
			},
		}); err != nil {
			return err
		}
	}

	return a.writeJSONLocked(ctx, realtimeInputEnvelope{
		RealtimeInput: realtimeInputPayload{
			ActivityEnd: &wireEmptyObject{},
		},
	})
}

// --- Internal helpers (caller must hold a.turnMu) ---

func (a *Adapter) ensureConnectedLocked(ctx context.Context) error {
	if a.closed {
		return errors.New("gemini live: adapter is closed")
	}
	a.applyPendingMemoryLocked()
	if a.conn != nil {
		return nil
	}

	secret, err := a.cfg.resolveCredential(ctx)
	if err != nil {
		return err
	}

	headers := http.Header{}
	headers.Set("x-goog-api-key", secret)

	dialDeadline, dialFromCtx := a.effectiveDeadline(ctx)
	a.lastOpDeadline, a.lastOpFromCtx = time.Until(dialDeadline), dialFromCtx
	dialCtx, cancel := context.WithTimeout(ctx, a.cfg.TurnTimeout)
	defer cancel()

	conn, resp, err := a.dialer.DialContext(dialCtx, a.cfg.EndpointURL, headers)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return newSanitizedIOError("gemini live: dial endpoint: "+redactSecret(err.Error(), secret), err)
	}

	conn.SetReadLimit(a.cfg.MaxWSReadBytes)
	a.conn = conn
	a.expectTrailingToolTurnComplete = false

	// Send BidiGenerateContent setup frame and wait for setupComplete.
	if err := a.writeJSONLocked(ctx, buildSetupEnvelope(a.cfg)); err != nil {
		a.resetConnLocked()
		return newSanitizedIOError("gemini live: send setup: "+redactSecret(err.Error(), secret), err)
	}

	env, err := a.readEnvelopeLocked(ctx)
	if err != nil {
		a.resetConnLocked()
		return newSanitizedIOError("gemini live: read setupComplete: "+redactSecret(err.Error(), secret), err)
	}
	if env.SetupComplete == nil {
		a.resetConnLocked()
		return errors.New("gemini live: expected setupComplete after setup handshake")
	}
	return nil
}

// RefreshMemoryContext records an updated personal memory snapshot for the
// next provider turn without acquiring turnMu or blocking on in-flight wire
// I/O. Monotonic version ordering and paused precedence prevent out-of-order
// refreshes from resurrecting stale memory.
func (a *Adapter) RefreshMemoryContext(snap memory.Snapshot) {
	a.memMu.Lock()
	defer a.memMu.Unlock()
	if snap.Version < a.memorySnap.Version {
		return
	}
	if snap.Version == a.memorySnap.Version && a.memorySnap.State == memory.StatePaused && snap.State != memory.StatePaused {
		return
	}
	a.memorySnap = snap.Clone()
	a.memoryDirty = true
}

// SetMemoryEnabled toggles whether personal memory instructions and the
// propose_memory tool are advertised on subsequent turns without blocking on
// turnMu.
func (a *Adapter) SetMemoryEnabled(enabled bool) {
	a.memMu.Lock()
	defer a.memMu.Unlock()
	if a.memoryEnabled == enabled {
		return
	}
	a.memoryEnabled = enabled
	a.memoryDirty = true
}

// ClearMemoryContext resets the adapter's stored memory snapshot, version (to 0),
// and enabled flag so a non-memory reconnect never reuses retained memory and a
// subsequent memory-enabled reconnect can re-hydrate cleanly from any version.
func (a *Adapter) ClearMemoryContext() {
	a.memMu.Lock()
	defer a.memMu.Unlock()
	a.memorySnap = memory.Snapshot{State: memory.StateEmpty, Version: 0}
	a.memoryEnabled = false
	a.memoryDirty = true
}

func (a *Adapter) applyPendingMemoryLocked() {
	a.memMu.Lock()
	if !a.memoryDirty {
		a.memMu.Unlock()
		return
	}
	a.cfg.Memory = a.memorySnap.Clone()
	a.cfg.MemoryEnabled = a.memoryEnabled
	a.memoryDirty = false
	a.memMu.Unlock()
	a.resetConnLocked()
}

func (a *Adapter) resetConnLocked() {
	a.expectTrailingToolTurnComplete = false
	a.clearCaches()
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
	}
}

func (a *Adapter) writeJSONConn(ctx context.Context, conn *websocket.Conn, payload any) error {
	if conn == nil {
		return errors.New("connection is not open")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, fromCtx := a.effectiveDeadline(ctx)
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	stopWatch := a.watchContextCancel(ctx, conn)
	err := conn.WriteJSON(payload)
	stopWatch()
	if err != nil {
		return classifyIOError(ctx, err, fromCtx)
	}
	return nil
}

func (a *Adapter) readEnvelopeConn(ctx context.Context, conn *websocket.Conn) (serverEnvelope, error) {
	if conn == nil {
		return serverEnvelope{}, errors.New("connection is not open")
	}
	if err := ctx.Err(); err != nil {
		return serverEnvelope{}, err
	}
	deadline, fromCtx := a.effectiveDeadline(ctx)
	if err := conn.SetReadDeadline(deadline); err != nil {
		return serverEnvelope{}, err
	}
	stopWatch := a.watchContextCancel(ctx, conn)
	var env serverEnvelope
	err := conn.ReadJSON(&env)
	stopWatch()
	if err != nil {
		return serverEnvelope{}, classifyIOError(ctx, err, fromCtx)
	}
	return env, nil
}

func (a *Adapter) writeJSONLocked(ctx context.Context, payload any) error {
	if a.conn == nil {
		return errors.New("connection is not open")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, fromCtx := a.effectiveDeadline(ctx)
	a.lastOpDeadline, a.lastOpFromCtx = time.Until(deadline), fromCtx
	if err := a.conn.SetWriteDeadline(deadline); err != nil {
		a.resetConnLocked()
		return err
	}
	stopWatch := a.watchContextCancel(ctx, a.conn)
	err := a.conn.WriteJSON(payload)
	stopWatch()
	if err != nil {
		a.resetConnLocked()
		return classifyIOError(ctx, err, fromCtx)
	}
	return nil
}

func (a *Adapter) readEnvelopeLocked(ctx context.Context) (serverEnvelope, error) {
	if a.conn == nil {
		return serverEnvelope{}, errors.New("connection is not open")
	}
	if err := ctx.Err(); err != nil {
		return serverEnvelope{}, err
	}
	deadline, fromCtx := a.effectiveDeadline(ctx)
	a.lastOpDeadline, a.lastOpFromCtx = time.Until(deadline), fromCtx
	if err := a.conn.SetReadDeadline(deadline); err != nil {
		a.resetConnLocked()
		return serverEnvelope{}, err
	}
	stopWatch := a.watchContextCancel(ctx, a.conn)
	var env serverEnvelope
	err := a.conn.ReadJSON(&env)
	stopWatch()
	if err != nil {
		a.resetConnLocked()
		return serverEnvelope{}, classifyIOError(ctx, err, fromCtx)
	}
	return env, nil
}

func (a *Adapter) effectiveDeadline(ctx context.Context) (time.Time, bool) {
	d := time.Now().Add(a.cfg.TurnTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(d) {
		return ctxDeadline, true
	}
	return d, false
}

func classifyIOError(ctx context.Context, err error, deadlineFromCtx bool) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if deadlineFromCtx {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return context.DeadlineExceeded
		}
	}
	return err
}

// watchContextCancel forces any blocked ReadJSON/WriteJSON to unblock promptly
// if ctx is cancelled, and cleanly joins the watcher goroutine before returning.
func (a *Adapter) watchContextCancel(ctx context.Context, conn *websocket.Conn) func() {
	if ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			_ = conn.SetReadDeadline(time.Now())
			_ = conn.SetWriteDeadline(time.Now())
		case <-done:
		}
	}()
	return func() {
		close(done)
		wg.Wait()
	}
}

func (a *Adapter) clearCaches() {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	for k, pcm := range a.audioCache {
		clear(pcm)
		delete(a.audioCache, k)
	}
	clear(a.audioTranscripts)
	a.audioCacheOrder = nil
	a.audioCacheBytes = 0
	clear(a.missingAudio)
	a.missingAudioOrder = nil
}

func removeOrderKey(order []string, key string) []string {
	return slices.DeleteFunc(order, func(k string) bool { return k == key })
}

func (a *Adapter) putCachedAudio(refID string, pcm []byte) {
	a.putCachedAudioWithTranscript(refID, pcm, "")
}

func (a *Adapter) putCachedAudioWithTranscript(refID string, pcm []byte, transcript string) {
	if refID == "" || len(pcm) == 0 {
		return
	}
	if a.cfg.MaxAudioCacheBytes > 0 && len(pcm) > a.cfg.MaxAudioCacheBytes {
		return
	}
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if _, missing := a.missingAudio[refID]; missing {
		delete(a.missingAudio, refID)
		a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
	}
	if prev, exists := a.audioCache[refID]; exists {
		a.audioCacheBytes -= len(prev)
		clear(prev)
	} else {
		a.audioCacheOrder = append(a.audioCacheOrder, refID)
	}
	a.audioCache[refID] = cp
	if a.audioTranscripts == nil {
		a.audioTranscripts = make(map[string]string)
	}
	if transcript != "" {
		a.audioTranscripts[refID] = transcript
	} else {
		delete(a.audioTranscripts, refID)
	}
	a.audioCacheBytes += len(cp)

	for len(a.audioCacheOrder) > 0 &&
		(len(a.audioCache) > a.cfg.MaxAudioCacheEntries || a.audioCacheBytes > a.cfg.MaxAudioCacheBytes) {
		oldest := a.audioCacheOrder[0]
		a.audioCacheOrder = a.audioCacheOrder[1:]
		if victim, ok := a.audioCache[oldest]; ok {
			a.audioCacheBytes -= len(victim)
			clear(victim)
			delete(a.audioCache, oldest)
			delete(a.audioTranscripts, oldest)
		}
	}
}

const defaultMaxSeenReceiptRefs = 128

func (a *Adapter) recordSeenReceiptRef(refID string) {
	if refID == "" {
		return
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if !a.seenReceiptRefs[refID] {
		a.seenReceiptRefs[refID] = true
		a.seenReceiptRefsOrder = append(a.seenReceiptRefsOrder, refID)
		for len(a.seenReceiptRefsOrder) > defaultMaxSeenReceiptRefs {
			oldest := a.seenReceiptRefsOrder[0]
			a.seenReceiptRefsOrder = a.seenReceiptRefsOrder[1:]
			delete(a.seenReceiptRefs, oldest)
		}
	}
}

func (a *Adapter) takeCachedAudio(refID string) ([]byte, bool) {
	if refID == "" {
		return nil, false
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	pcm, ok := a.audioCache[refID]
	if ok {
		a.audioCacheBytes -= len(pcm)
		delete(a.audioCache, refID)
		delete(a.audioTranscripts, refID)
		a.audioCacheOrder = removeOrderKey(a.audioCacheOrder, refID)
	}
	return pcm, ok
}

// markMissingAudio records why refID has no usable provider PCM so
// SynthesizeSpeech can report a distinct sanitized cause.
func (a *Adapter) markMissingAudio(refID string, reason error) {
	if refID == "" {
		return
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if prev, ok := a.audioCache[refID]; ok {
		a.audioCacheBytes -= len(prev)
		clear(prev)
		delete(a.audioCache, refID)
		delete(a.audioTranscripts, refID)
		a.audioCacheOrder = removeOrderKey(a.audioCacheOrder, refID)
	}
	if _, exists := a.missingAudio[refID]; !exists {
		a.missingAudioOrder = append(a.missingAudioOrder, refID)
	}
	a.missingAudio[refID] = reason
	for len(a.missingAudioOrder) > 0 && len(a.missingAudio) > a.cfg.MaxMissingAudioEntries {
		oldest := a.missingAudioOrder[0]
		a.missingAudioOrder = a.missingAudioOrder[1:]
		delete(a.missingAudio, oldest)
	}
}

func (a *Adapter) takeMissingAudio(refID string) (error, bool) {
	if refID == "" {
		return nil, false
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	reason, ok := a.missingAudio[refID]
	if ok {
		delete(a.missingAudio, refID)
		a.missingAudioOrder = removeOrderKey(a.missingAudioOrder, refID)
	}
	return reason, ok
}

func appendServerContent(sc *serverContentPayload, audioBuf *bytes.Buffer, transcriptParts *[]string, maxAudioBytes int) error {
	if sc == nil {
		return nil
	}
	if sc.OutputTranscription != nil {
		if t := strings.TrimSpace(sc.OutputTranscription.Text); t != "" && transcriptParts != nil {
			*transcriptParts = append(*transcriptParts, t)
		}
	}
	if sc.ModelTurn == nil {
		return nil
	}
	for _, p := range sc.ModelTurn.Parts {
		if p.Text != "" && transcriptParts != nil && sc.OutputTranscription == nil {
			if t := strings.TrimSpace(p.Text); t != "" {
				*transcriptParts = append(*transcriptParts, t)
			}
		}
		if p.InlineData != nil && p.InlineData.Data != "" && audioBuf != nil {
			decoded, err := base64.StdEncoding.DecodeString(p.InlineData.Data)
			if err == nil {
				if maxAudioBytes > 0 && audioBuf.Len()+len(decoded) > maxAudioBytes {
					return errors.New("gemini live: upstream audio response exceeded per-turn byte limit")
				}
				_, _ = audioBuf.Write(decoded)
			}
		}
	}
	return nil
}

// RefreshCatalog updates the adapter's session catalog snapshot so the next
// setup envelope projects the new filtered read_context schema, memory tools,
// and capability instructions.
func (a *Adapter) RefreshCatalog(snap catalog.Snapshot) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	if a.cfg.Catalog != nil && snap.Revision <= a.cfg.Catalog.Revision {
		return
	}
	s := snap
	a.cfg.Catalog = &s
	a.resetConnLocked()
}

func extractPlanToolCall(calls []wireFunctionCall, memoryEnabled bool) (wireFunctionCall, error) {
	return extractPlanToolCallWithCaps(calls, memoryEnabled, memoryEnabled, false, false)
}

func extractPlanToolCallWithCaps(calls []wireFunctionCall, allowPropose, allowList, allowHelp, allowPending bool) (wireFunctionCall, error) {
	if len(calls) == 0 {
		return wireFunctionCall{}, errors.New("gemini live: empty function calls")
	}
	var sendCall, proposeCall, listCall, helpCall, pendingCall *wireFunctionCall
	for i := range calls {
		fc := &calls[i]
		switch fc.Name {
		case sendAgentMessageToolName:
			if strings.TrimSpace(fc.ID) == "" {
				return wireFunctionCall{}, errors.New("gemini live: toolCall missing function call id")
			}
			if sendCall == nil {
				sendCall = fc
			}
		case proposeMemoryToolName:
			if !allowPropose {
				return wireFunctionCall{}, fmt.Errorf("%w: gemini live: unsupported function call %q", voiceproto.ErrInvalidProviderResponse, fc.Name)
			}
			if strings.TrimSpace(fc.ID) == "" {
				return wireFunctionCall{}, errors.New("gemini live: toolCall missing function call id")
			}
			if proposeCall == nil {
				proposeCall = fc
			}
		case listMemoryToolName:
			if !allowList {
				return wireFunctionCall{}, fmt.Errorf("%w: gemini live: unsupported function call %q", voiceproto.ErrInvalidProviderResponse, fc.Name)
			}
			if strings.TrimSpace(fc.ID) == "" {
				return wireFunctionCall{}, errors.New("gemini live: toolCall missing function call id")
			}
			if listCall == nil {
				listCall = fc
			}
		case catalog.RequestHelpToolName:
			if !allowHelp {
				return wireFunctionCall{}, fmt.Errorf("%w: gemini live: unsupported function call %q", voiceproto.ErrInvalidProviderResponse, fc.Name)
			}
			if strings.TrimSpace(fc.ID) == "" {
				return wireFunctionCall{}, errors.New("gemini live: toolCall missing function call id")
			}
			if helpCall == nil {
				helpCall = fc
			}
		case voiceproto.PendingReplyToolName:
			if !allowPending {
				return wireFunctionCall{}, fmt.Errorf("%w: gemini live: unsupported function call %q", voiceproto.ErrInvalidProviderResponse, fc.Name)
			}
			if strings.TrimSpace(fc.ID) == "" {
				return wireFunctionCall{}, errors.New("gemini live: toolCall missing function call id")
			}
			if pendingCall == nil {
				pendingCall = fc
			}
		default:
			return wireFunctionCall{}, fmt.Errorf("%w: gemini live: unsupported function call %q", voiceproto.ErrInvalidProviderResponse, fc.Name)
		}
	}
	if pendingCall != nil && len(calls) > 1 {
		return wireFunctionCall{}, fmt.Errorf("%w: gemini live emitted play_pending_reply combined with another call", voiceproto.ErrInvalidProviderResponse)
	}
	if helpCall != nil && len(calls) > 1 {
		return wireFunctionCall{}, fmt.Errorf("%w: gemini live emitted request_help combined with another call", voiceproto.ErrInvalidProviderResponse)
	}
	kinds := 0
	if sendCall != nil {
		kinds++
	}
	if proposeCall != nil {
		kinds++
	}
	if listCall != nil {
		kinds++
	}
	if helpCall != nil {
		kinds++
	}
	if pendingCall != nil {
		kinds++
	}
	if kinds > 1 {
		return wireFunctionCall{}, fmt.Errorf("%w: gemini live emitted mutually exclusive tool calls", voiceproto.ErrInvalidProviderResponse)
	}
	if pendingCall != nil {
		return *pendingCall, nil
	}
	if helpCall != nil {
		return *helpCall, nil
	}
	if proposeCall != nil {
		return *proposeCall, nil
	}
	if listCall != nil {
		return *listCall, nil
	}
	if sendCall != nil {
		return *sendCall, nil
	}
	return wireFunctionCall{}, fmt.Errorf("gemini live: unsupported function call %q", calls[0].Name)
}

// recordEnvelope folds one decoded envelope into content-free diagnostics. It
// reads only closed kinds and booleans, never provider keys, values or payloads.
func recordEnvelope(d *voiceproto.EnvelopeDiagnostics, env serverEnvelope, activityEndAt time.Time) {
	d.Count++
	if d.Count == 1 {
		d.First = env.kind
		// A near-zero delay cannot prove the envelope arrived after the write:
		// it may have been queued on the socket before activityEnd was sent.
		if !activityEndAt.IsZero() {
			ms := time.Since(activityEndAt).Milliseconds()
			d.FirstAfterActivityEndMS = &ms
		}
	}
	d.Last = env.kind
	if sc := env.ServerContent; sc != nil {
		d.SawModelContent = d.SawModelContent || sc.ModelTurn != nil || sc.OutputTranscription != nil
		d.SawInterrupted = d.SawInterrupted || sc.Interrupted
		d.SawGenerationComplete = d.SawGenerationComplete || sc.GenerationComplete
	}
}
