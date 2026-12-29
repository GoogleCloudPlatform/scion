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

// Package replyrender implements an optional, provider-neutral ReplyRenderer
// for rendering spoken summaries of single linked agent replies in Voice Mode
// (ptone/scion#12447).
//
// All external text-generation calls are strictly optional, fail-closed,
// tool-disabled, bounded by timeout/concurrency/rate/cost caps, and post-validated
// before any text is returned for speech synthesis.
package replyrender

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

const (
	// DefaultTimeout bounds a single text-generation call.
	DefaultTimeout = 4 * time.Second
	// MaxTimeout is the upper bound for a single text-generation call.
	MaxTimeout = 8 * time.Second

	// DefaultMaxConcurrent caps Hub-wide concurrent reply-render calls.
	DefaultMaxConcurrent = 4

	// DefaultPerUserPerMinute caps per-user reply-render calls per minute.
	DefaultPerUserPerMinute = 12
	// DefaultPerUserBurst is the per-user token-bucket burst capacity.
	DefaultPerUserBurst = 4

	// DefaultMaxParentQuestionRunes bounds the originating question snippet.
	DefaultMaxParentQuestionRunes = 400
	// DefaultMaxReplyBodyRunes bounds the reply body passed to a text model.
	DefaultMaxReplyBodyRunes = 4000
	// DefaultTargetSummaryMinWords and DefaultTargetSummaryMaxWords define the
	// target spoken summary word range within existing output ceilings.
	DefaultTargetSummaryMinWords = 35
	DefaultTargetSummaryMaxWords = 50
	// DefaultMaxOutputTokens bounds model generation output tokens.
	DefaultMaxOutputTokens = 160
	// DefaultMaxOutputRunes bounds accepted spoken summary length in runes.
	DefaultMaxOutputRunes = 420
	// DefaultMaxOutputSentences bounds accepted spoken summary sentence count.
	DefaultMaxOutputSentences = 3

	// PartialCoverageDisclosure is prepended to both Spoken and Caption when a
	// single-reply summary was generated from a truncated source (> 4,000 runes).
	PartialCoverageDisclosure = "I summarized only the first part."

	// DefaultShortReplyMaxRunes is the rune threshold for short-reply bypass.
	DefaultShortReplyMaxRunes = 220
	// DefaultShortReplyMaxSentences is the sentence threshold for short-reply bypass.
	DefaultShortReplyMaxSentences = 2
	// DefaultMaxExactSpeechRunes bounds the sanitized reply length spoken
	// verbatim on exact/full-read requests before returning a truthful fallback
	// pointing to the written reply.
	DefaultMaxExactSpeechRunes = 1200

	// DefaultBudgetWindow is the rolling window for token/cost budget enforcement.
	DefaultBudgetWindow = time.Hour
)

var (
	// ErrInvalidConfig indicates an invalid adapter or renderer configuration.
	ErrInvalidConfig = errors.New("replyrender: invalid configuration")
	// ErrMissingCredentials indicates the dedicated text-model credential is missing.
	ErrMissingCredentials = errors.New("replyrender: missing text-model credentials")
	// ErrUnexpectedToolCall indicates the text provider returned a tool/function call
	// despite tools being disabled.
	ErrUnexpectedToolCall = errors.New("replyrender: provider returned unexpected tool call")
	// ErrProviderRequestFailed indicates an upstream HTTP, status, or decode failure.
	ErrProviderRequestFailed = errors.New("replyrender: provider request failed")
	// ErrResponseTooLarge indicates the upstream HTTP response exceeded the size cap.
	ErrResponseTooLarge = errors.New("replyrender: provider response exceeded size limit")
	// ErrIncompleteOutput indicates the provider terminated generation before normal
	// completion (e.g. token limit or safety truncation).
	ErrIncompleteOutput = errors.New("replyrender: provider returned truncated or incomplete output")
)

// Mode distinguishes why a reply is being rendered.
type Mode string

const (
	// ModeLinkedSummary renders a spoken summary for a single reply with a verified linked question.
	ModeLinkedSummary Mode = "linked_summary"
	// ModeProactiveSummary renders a spoken summary for a single confirmed proactive
	// message that has no parent question.
	ModeProactiveSummary Mode = "proactive_summary"
	// ModeProactiveRecap renders one short grouped proactive catch-up recap across
	// >= 2 eligible trusted pre-connect proactive items with named sections by
	// sender and project (ptone/scion#12731).
	ModeProactiveRecap Mode = "proactive_recap"
	// ModeLinkedRecap renders one short grouped catch-up recap across >= 2
	// eligible verified-parent linked replies via the shared text summarizer
	// bucket (ptone/scion#12179, ptone/scion#12600).
	ModeLinkedRecap Mode = "linked_recap"
	// ModeFullRead requests the sanitized full reply and MUST bypass the text model.
	ModeFullRead Mode = "full_read"
)

// Request carries minimal, authorized, ID-scrubbed context for rendering one reply.
type Request struct {
	// Verified sender & project labels (sanitized via speech.Label; never raw UUIDs).
	Sender         string
	Project        string
	SenderCollides bool

	// Verified originating question snippet (bounded <= 400 runes, ID-scrubbed).
	// Empty means no verified link -> ModeLinkedSummary MUST NOT invoke the model.
	// Always empty for ModeProactiveSummary (never invent a parent question).
	ParentQuestion string

	// Raw written reply body (treated strictly as untrusted data; never mutated).
	ReplyBody string

	// Listener focus context from pkg/voiceproto/speech.
	Focus speech.FocusMode

	// Known event instants pre-formatted in Go via speech.Context.EventTime.
	// The text model never converts UTC timestamps or guesses timezones.
	PreformattedEventTimes []string

	// Requested rendering mode.
	Mode Mode
}

// Usage records content-free token, cost, and latency metrics for one render call.
type Usage struct {
	Provider              string        `json:"provider"`
	Model                 string        `json:"model"`
	PromptTokens          int           `json:"prompt_tokens"`
	OutputTokens          int           `json:"output_tokens"`
	TotalTokens           int           `json:"total_tokens"`
	EstimatedCostMicroUSD int64         `json:"estimated_cost_micro_usd"`
	Latency               time.Duration `json:"latency"`
}

// Outcome classifies how the spoken text was produced.
type Outcome string

const (
	OutcomeSummarized             Outcome = "summarized"
	OutcomeBypassedMissingLink    Outcome = "bypassed_missing_link"
	OutcomeBypassedFullRead       Outcome = "bypassed_full_read"
	OutcomeBypassedVerbatimAsk    Outcome = "bypassed_verbatim_ask"
	OutcomeBypassedShortReply     Outcome = "bypassed_short_reply"
	OutcomeBypassedBelowThreshold Outcome = "bypassed_below_threshold"
	OutcomeFallbackUnconfigured   Outcome = "fallback_unconfigured"
	OutcomeFallbackTimeout        Outcome = "fallback_timeout"
	OutcomeFallbackRateLimited    Outcome = "fallback_rate_limited"
	OutcomeFallbackBudgetCap      Outcome = "fallback_budget_cap"
	OutcomeFallbackProviderErr    Outcome = "fallback_provider_err"
	OutcomeFallbackUnsafeOutput   Outcome = "fallback_unsafe_output"
	OutcomeFallbackExactTooLong   Outcome = "fallback_exact_too_long"
)

// Result is the validated spoken rendition returned to Session.
// Spoken and Caption are always identical; the original written card is never modified.
type Result struct {
	Spoken           string
	Caption          string
	IsSummary        bool // true ONLY when Outcome == OutcomeSummarized
	Truncated        bool // true when ReplyBody exceeded DefaultMaxReplyBodyRunes
	TechnicalOmitted bool // true if technical strings were omitted & disclosed once
	Outcome          Outcome
	Usage            Usage // zero-valued when model was bypassed
}

// TextGenerator is the minimal provider-neutral seam implemented by Gemini,
// OpenAI, and offline fakes.
type TextGenerator interface {
	ProviderName() string
	ModelName() string
	// Generate produces a single text-only completion with tools disabled.
	// Implementations MUST NOT log prompt or output text.
	Generate(ctx context.Context, systemInstruction, userPayload string, maxOutputTokens int) (text string, usage Usage, err error)
}

// ReplyRenderer orchestrates pre-routing, rate/concurrency/cost limits,
// provider generation, Go time formatting, and fail-closed post-validation.
type ReplyRenderer interface {
	Render(ctx context.Context, userID string, req Request) Result
}

// ModelPricing holds explicit per-million-token pricing used for deterministic
// cost estimation and budget-cap enforcement.
type ModelPricing struct {
	InputUSDPer1M  float64
	OutputUSDPer1M float64
}

// EstimateCostMicroUSD computes the modeled cost in micro-USD (1e-6 USD) for
// the given prompt and output token counts.
func EstimateCostMicroUSD(promptTokens, outputTokens int, pricing ModelPricing) int64 {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	if pricing.InputUSDPer1M <= 0 && pricing.OutputUSDPer1M <= 0 {
		return 0
	}
	// USD per 1M tokens == micro-USD per 1 token.
	cost := float64(promptTokens)*pricing.InputUSDPer1M + float64(outputTokens)*pricing.OutputUSDPer1M
	if cost <= 0 || math.IsNaN(cost) || math.IsInf(cost, 0) {
		return 0
	}
	return int64(math.Round(cost))
}
