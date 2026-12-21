/*
Copyright 2026 The Scion Authors.
*/

package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// usageDeriverFlushTimeout bounds how long ProcessResourceLogs waits for the
// loopback ForceFlush to land in metricStreams. It never blocks the caller
// indefinitely.
var usageDeriverFlushTimeout = 5 * time.Second

// usageDedupeCapacity and usageDedupeTTL bound the dedupe LRU (design §3.3).
const (
	usageDedupeCapacity = 16384
	usageDedupeTTL      = 15 * time.Minute
)

// usageIncrement is what a usageRule derives from one matched native event.
type usageIncrement struct {
	Model  string
	Status string           // telemetrycontract.StatusSuccess | StatusError
	Calls  int64            // 0 or 1 for event rules; a delta count for metric rules
	Tokens map[string]int64 // token_type -> n (n > 0)

	// dedupeKey identifies the source data point for a metric-sourced
	// increment (design §3.3's "interval-fingerprint idea", the same one
	// metricStreams.remember uses): the metric name plus intervalKey's
	// canonicalized (start, end, point) triple. Empty for a log-sourced
	// increment, which dedupes on the log record itself (see
	// UsageDeriver.fingerprint) instead.
	dedupeKey string

	// Metric-sourced increments only: the source interval and temporality
	// (analytics interval_start/interval_end; see usage_analytics.go). For
	// a delta converted from a cumulative stream, intervalStartNanos is the
	// cumulative stream's start -- a superset of the delta's true interval.
	intervalStartNanos, intervalEndNanos uint64
	temporality                          string
	// rawTokens are a metric rule's raw per-type deltas before
	// canonicalization (copilot: inclusive input), for the analytics event,
	// which derives input only when every subtracted field was reported.
	rawTokens map[string]int64
}

// usageRule matches one per-request native event to a usageIncrement. Rules
// are filtered to SCION_HARNESS at construction (design §3.3). MatchLog
// returns matched=false when the record isn't one this rule recognizes, and
// a non-nil error when it recognizes the event but one or more of its token
// fields are malformed (non-numeric or negative); the caller counts that as
// usage_malformed but still records the returned increment (a call is a
// completed response, even when its token fields could not be parsed).
//
// eventName is normalizedLogEventName's result for record, computed once by
// the caller (observe) rather than a second time inside MatchLog: the
// fingerprint needs it too, and it isn't free (it walks record's attributes
// and must also honor a native LogRecord.EventName field, since a native SDK
// may carry the event name there instead of a bare attribute).
type usageRule interface {
	// Harness is the SCION_HARNESS value this rule applies to.
	Harness() string
	// MatchLog inspects one log record from the given instrumentation scope.
	MatchLog(scopeName, eventName string, record *logspb.LogRecord) (increment usageIncrement, matched bool, err error)
}

// claudeUsageScope is Claude Code's native OTel log instrumentation scope.
const claudeUsageScope = "com.anthropic.claude_code.events"

// claudeTokenFields maps Claude's api_request attribute names to canonical
// token_type values (design §5). Claude reports exclusive counts, so no
// subtraction is needed: total input = input + cache_read + cache_write
// holds because "input_tokens" already excludes cached tokens.
var claudeTokenFields = map[string]string{
	"input_tokens":          telemetrycontract.TokenTypeInput,
	"output_tokens":         telemetrycontract.TokenTypeOutput,
	"cache_read_tokens":     telemetrycontract.TokenTypeCacheRead,
	"cache_creation_tokens": telemetrycontract.TokenTypeCacheWrite,
}

// claudeUsageRule implements the Claude row of design §5: one completed
// api_request is one call with tokens; one api_error is one failed call with
// no tokens. Verified against a captured Claude Code 2.1.280 payload
// (testdata/usage/claude-2.1.280.pb.json).
type claudeUsageRule struct{}

func (claudeUsageRule) Harness() string { return "claude" }

func (claudeUsageRule) MatchLog(scopeName, eventName string, record *logspb.LogRecord) (usageIncrement, bool, error) {
	if scopeName != claudeUsageScope || record == nil || eventName == "" {
		return usageIncrement{}, false, nil
	}
	switch eventName {
	case "api_request":
		tokens := make(map[string]int64, len(claudeTokenFields))
		var malformed error
		for attrKey, tokenType := range claudeTokenFields {
			n, err := logAttrInt(record.Attributes, attrKey)
			if err != nil {
				// Keep checking the remaining fields (for a call still worth
				// counting), but drop every token for this event rather than
				// reporting a partial, misleading total.
				if malformed == nil {
					malformed = fmt.Errorf("claude api_request %s: %w", attrKey, err)
				}
				continue
			}
			if n > 0 {
				tokens[tokenType] = n
			}
		}
		increment := usageIncrement{
			Model:  logAttrString(record.Attributes, "model"),
			Status: telemetrycontract.StatusSuccess,
			Calls:  1,
		}
		if malformed == nil {
			increment.Tokens = tokens
		}
		return increment, true, malformed
	case "api_error":
		return usageIncrement{
			Model:  logAttrString(record.Attributes, "model"),
			Status: telemetrycontract.StatusError,
			Calls:  1,
		}, true, nil
	default:
		return usageIncrement{}, false, nil
	}
}

// codexUsageEventName and codexUsageEventKind identify the codex.* events
// this rule derives successful calls and tokens from: SSE frames of a model
// response, one of which is a completed response carrying the turn's token
// usage (design §5). codexAPIRequestEventName is the per-HTTP-attempt event
// the rule derives pre-stream failures from (ptone/scion#2246).
//
// This rule does not gate on instrumentation scope. A local capture (see
// loadCodexUsageFixture) shows codex's real log-export scope name is
// "codex_otel.log_only" --
// notably *not* the empty string opentelemetry-appender-tracing's
// OpenTelemetryTracingBridge::new/::builder documents as its default
// ("the default scope uses an empty scope name for the appender logger"),
// which is what reading codex-rs/otel/src/provider.rs's
// logger_export_layer in isolation would suggest. Regardless of which of
// the two is accurate for a given codex/appender release, the rule is
// already filtered to SCION_HARNESS=codex at construction, and
// "codex.sse_event" is a namespaced event name, so a scope check adds no
// real safety and only risks dropping codex's usage silently if the scope
// name changes again (design §5's codex row states no scope requirement,
// unlike Claude's, which does name one).
const (
	codexUsageEventName      = "codex.sse_event"
	codexUsageEventKind      = "response.completed"
	codexAPIRequestEventName = "codex.api_request"
	// codexResponsesEndpoint is the api_request endpoint attribute of a
	// model-response request (core/src/client.rs
	// RequestRouteTelemetry::for_endpoint("/responses")). Other endpoints
	// that share the event (for example /memories/trace_summarize, a unary
	// call whose success is never reported through sse_event_completed) are
	// not counted, so the error rate is not skewed by failures of a request
	// type whose successes are invisible to this rule.
	codexResponsesEndpoint = "/responses"
)

// codexUsageRule implements the codex row of design §5: one completed
// response is one call with tokens, or one call with no tokens and
// Status=error for a failed request whose source reports it (design §3.2).
// Originally verified against codex-rs at tag rust-v0.158.0 (commit
// 54e1bd264b4122fe9471ee7d54c4d021a76bb8ff of github.com/openai/codex), and
// re-verified against rust-v0.160.0 (the api_request arm and cache_write
// mapping were added then, ptone/scion#2245 and #2246) -- harnesses/codex's
// Dockerfile installs @openai/codex@latest, unpinned. See
// loadCodexUsageFixture and loadCodex160UsageFixture in usage_codex_test.go
// for the fixtures' capture provenance.
//
// Three distinct emitters share event.name=codex.sse_event and
// event.kind=response.completed, and this rule must tell them apart
// (getting this wrong either drops usage entirely or double-counts calls):
//
//   - sse_event(), called from log_sse_event for *every* SSE frame
//     (client.rs's ApiTelemetry::on_sse_poll calls this per frame,
//     session_telemetry.rs:1028-1046). For a plain "response.completed"
//     frame with a JSON body but no usage attached yet, this is the arm
//     taken, emitting event.kind=response.completed, duration_ms, and no
//     token fields. Matching this as a second, zero-token successful call
//     would double-count: it always carries duration_ms.
//   - sse_event_completed(), called once per response with the parsed
//     TokenUsage (client.rs's Ok(ResponseEvent::Completed{..}) arm,
//     session_telemetry.rs:1102-1117): the real, token-bearing event this
//     rule derives calls and tokens from. Never carries duration_ms.
//   - see_event_completed_failed(), called once per response on the
//     stream's Err(..) arm after provider.map_api_error (client.rs's
//     Err(err) arm calling session_telemetry.see_event_completed_failed(
//     &mapped), session_telemetry.rs:1086-1100): a failed request (a
//     transport or API error, not a parse failure), carrying error.message
//     and no token fields, and -- like sse_event_completed -- no
//     duration_ms.
//
// So duration_ms presence is the frame-vs-completion discriminator, and
// error.message presence (only ever set by the failed-request arm)
// distinguishes a failed response from a successful, token-bearing one,
// mirroring the Claude rule's api_request/api_error split.
//
// codex.api_request (record_api_request, emitted once per HTTP attempt by
// codex-api's run_with_request_telemetry) is the fourth emitter. It counts
// only a *failed* attempt: Status=error when error.message is set or
// http.response.status_code is present and not 2xx. That never
// double-counts the see_event_completed_failed arm for the same attempt,
// because the two are disjoint by construction: the HTTP transport's
// stream() returns Err for any non-2xx response before an SSE stream
// exists (http-client/src/transport.rs), so a failed api_request never has
// a stream that could also fail; and a stream that fails after a 2xx
// response was preceded by an api_request with status 200 and no
// error.message, which this rule ignores. A successful api_request is
// ignored for the same reason: its call is the sse_event_completed that
// follows. Each retried attempt is its own provider request, so a retry
// loop (including codex's "waiting for network" reconnect loop) counts one
// error call per failed attempt -- the same accounting codex's own
// codex.api_request.count metric uses (success=false per attempt). The
// codex-0.160.0 capture pins all three shapes: an HTTP 500 retried to
// success, a 2xx stream cut before response.completed, and a transport
// error with no status code.
//
// codex.websocket_request (record_websocket_request, one per request sent
// over the Responses websocket transport) is deliberately not matched,
// even when it reports success=false with error.message (ptone/scion#2995).
// Unlike the HTTP transport, the websocket transport's stream_request
// (codex-api/src/endpoint/responses_websocket.rs) returns the response
// stream before the request is sent, and a failed send is delivered as an
// Err on that stream. core/src/client.rs wraps websocket and HTTP streams
// in the same map_response_events, so that Err reaches
// see_event_completed_failed and is already counted once above. Matching
// websocket_request as well would count every failed websocket request
// twice. A successful websocket_request is ignored for the same reason a
// successful api_request is. Verified against codex rust-v0.161.0.
//
// Token mapping (design §5, §3.2), for the success case only: input =
// input_token_count − cached_token_count − cache_write_token_count; output
// = output_token_count; cache_read = cached_token_count; cache_write =
// cache_write_token_count; reasoning = reasoning_token_count, informational
// only. input_token_count is the Responses API's usage.input_tokens, and
// both cached_token_count and cache_write_token_count come from
// usage.input_tokens_details (codex-api/src/sse/responses.rs's
// From<ResponseCompletedUsage> for TokenUsage), i.e. they are subsets of
// input_token_count, not additions to it: codex's own
// parses_cache_write_token_usage test pins input_tokens=100 with
// cached_tokens=40 and cache_write_tokens=60, total_tokens=110 =
// input+output. Subtracting both keeps the §3.2 invariant (total input =
// input + cache_read + cache_write = input_token_count). codex's own
// non_cached_input() (protocol.rs) subtracts only cached tokens, so its
// "tokens used" display equals this rule's input + cache_write + output
// (the capture's "tokens used 580" = 200 + 300 + 80). tool_token_count
// (the turn total) is not part of the canonical contract and is ignored.
type codexUsageRule struct{}

func (codexUsageRule) Harness() string { return "codex" }

func (r codexUsageRule) MatchLog(_, eventName string, record *logspb.LogRecord) (usageIncrement, bool, error) {
	if record == nil {
		return usageIncrement{}, false, nil
	}
	switch eventName {
	case codexUsageEventName:
		return r.matchSSEEvent(record)
	case codexAPIRequestEventName:
		return r.matchAPIRequest(record)
	default:
		return usageIncrement{}, false, nil
	}
}

// matchAPIRequest counts a failed codex.api_request attempt as one error
// call (see codexUsageRule's doc comment for why this never double-counts
// the sse failure arm). A successful attempt, or one for an endpoint other
// than /responses, does not match.
func (codexUsageRule) matchAPIRequest(record *logspb.LogRecord) (usageIncrement, bool, error) {
	if logAttrPresent(record.Attributes, "endpoint") && logAttrString(record.Attributes, "endpoint") != codexResponsesEndpoint {
		return usageIncrement{}, false, nil
	}
	failed := logAttrPresent(record.Attributes, "error.message")
	if !failed && logAttrPresent(record.Attributes, "http.response.status_code") {
		// A status that is present but not an integer is treated as not
		// reported: only error.message or a parsed non-2xx status marks a
		// failure, so a malformed status alone never invents an error call.
		if status, err := logAttrInt(record.Attributes, "http.response.status_code"); err == nil {
			failed = status < 200 || status > 299
		}
	}
	if !failed {
		return usageIncrement{}, false, nil
	}
	return usageIncrement{
		Model:  logAttrString(record.Attributes, "model"),
		Status: telemetrycontract.StatusError,
		Calls:  1,
	}, true, nil
}

func (codexUsageRule) matchSSEEvent(record *logspb.LogRecord) (usageIncrement, bool, error) {
	if logAttrString(record.Attributes, "event.kind") != codexUsageEventKind {
		return usageIncrement{}, false, nil
	}
	// The per-SSE-frame marker record (sse_event()): never a completion,
	// never has tokens. Excluding it here, rather than requiring token
	// fields to be present below, keeps a malformed *and* a legitimately
	// zero-token completion both matching and countable as one call.
	if logAttrPresent(record.Attributes, "duration_ms") {
		return usageIncrement{}, false, nil
	}

	// see_event_completed_failed: a failed request. Mirrors the
	// Claude rule's api_error arm -- Calls=1, Status=error, no tokens, and
	// not malformed (a parse-able error is not a malformed event).
	if logAttrPresent(record.Attributes, "error.message") {
		return usageIncrement{
			Model:  logAttrString(record.Attributes, "model"),
			Status: telemetrycontract.StatusError,
			Calls:  1,
		}, true, nil
	}

	input, inputErr := logAttrInt(record.Attributes, "input_token_count")
	output, outputErr := logAttrInt(record.Attributes, "output_token_count")
	cached, cachedErr := logAttrInt(record.Attributes, "cached_token_count")
	cacheWrite, cacheWriteErr := logAttrInt(record.Attributes, "cache_write_token_count")
	reasoning, reasoningErr := logAttrInt(record.Attributes, "reasoning_token_count")

	var malformed error
	for _, err := range []error{inputErr, outputErr, cachedErr, cacheWriteErr, reasoningErr} {
		if err != nil && malformed == nil {
			malformed = fmt.Errorf("codex sse_event response.completed: %w", err)
		}
	}
	// Written as cacheWrite > input-cached (after cached <= input holds)
	// rather than cached+cacheWrite > input, so the check cannot overflow.
	if malformed == nil && (cached > input || cacheWrite > input-cached) {
		malformed = fmt.Errorf("codex sse_event response.completed: cached_token_count %d + cache_write_token_count %d exceeds input_token_count %d", cached, cacheWrite, input)
	}

	increment := usageIncrement{
		Model:  logAttrString(record.Attributes, "model"),
		Status: telemetrycontract.StatusSuccess,
		Calls:  1,
	}
	if malformed == nil {
		tokens := make(map[string]int64, 5)
		if remaining := input - cached - cacheWrite; remaining > 0 {
			tokens[telemetrycontract.TokenTypeInput] = remaining
		}
		if output > 0 {
			tokens[telemetrycontract.TokenTypeOutput] = output
		}
		if cached > 0 {
			tokens[telemetrycontract.TokenTypeCacheRead] = cached
		}
		if cacheWrite > 0 {
			tokens[telemetrycontract.TokenTypeCacheWrite] = cacheWrite
		}
		if reasoning > 0 {
			tokens[telemetrycontract.TokenTypeReasoning] = reasoning
		}
		increment.Tokens = tokens
	}
	return increment, true, malformed
}

// geminiCLIAPIResponseEvent and geminiCLIAPIErrorEvent are gemini-cli's
// per-model-call log events (packages/core/src/telemetry/types.ts
// EVENT_API_RESPONSE/EVENT_API_ERROR), emitted by LoggingContentGenerator
// once per attempt: api_response when a (streamed or unary) generateContent
// call completes, api_error when it throws -- either before the stream
// opens or mid-stream, never both for one attempt (loggingStreamWrapper
// logs api_response only after the stream finishes without error).
// Retries (retryWithBackoff in geminiChat) wrap the content generator, so
// every retried attempt emits its own event: the captured fixture shows
// exactly that, one api_error for an HTTP 503 followed by one api_response
// for the retried attempt.
const (
	geminiCLIAPIResponseEvent = "gemini_cli.api_response"
	geminiCLIAPIErrorEvent    = "gemini_cli.api_error"
)

// geminiCLIUsageRule implements the gemini-cli row of design §5
// (ptone/scion#2234). Verified against google-gemini/gemini-cli at tag
// v0.62.0 and a capture from @google/gemini-cli@0.62.0 (see
// loadGeminiCLIUsageFixture in usage_gemini_test.go).
//
// Like codex, it does not gate on instrumentation scope (gemini-cli's is
// its SERVICE_NAME, "gemini-cli", per logs.getLogger(SERVICE_NAME) in
// loggers.ts): the rule is filtered to the gemini-cli harness and both
// event names are namespaced. gemini-cli also emits a
// gen_ai.client.inference.operation.details record alongside every
// api_response/api_error, carrying gen_ai.usage.input_tokens/
// output_tokens; that record is deliberately not matched, or every call
// would be counted twice.
//
// Token mapping. gemini-cli copies the Gemini API's usageMetadata verbatim
// (ApiResponseEvent's constructor): input_token_count=promptTokenCount,
// output_token_count=candidatesTokenCount,
// cached_content_token_count=cachedContentTokenCount,
// thoughts_token_count=thoughtsTokenCount,
// tool_token_count=toolUsePromptTokenCount, and
// total_token_count=totalTokenCount. In the Gemini API, promptTokenCount
// already includes the cached content (so cached is subtracted, exactly as
// the CLI's own /stats "input" does in uiTelemetry.ts), while
// candidatesTokenCount, thoughtsTokenCount and toolUsePromptTokenCount are
// each separate: totalTokenCount = prompt + candidates + thoughts +
// tool-use prompt. The §3.2 contract defines output as *including*
// reasoning and input as all non-cached prompt tokens, so:
//
//   - input = input_token_count − cached_content_token_count +
//     tool_token_count (tool-use prompt tokens are model input the prompt
//     count excludes; 0 unless a server-side tool such as grounding ran)
//   - output = output_token_count + thoughts_token_count
//   - cache_read = cached_content_token_count
//   - reasoning = thoughts_token_count (informational subset of output)
//
// so input + cache_read + output = total_token_count. The design's original
// §5 sketch (output = output_token_count, no tool term) predates this
// check and was revised with it. Gemini has no cache-write count (explicit
// caches are created out of band), so cache_write is never emitted.
type geminiCLIUsageRule struct{}

func (geminiCLIUsageRule) Harness() string { return "gemini-cli" }

func (geminiCLIUsageRule) MatchLog(_, eventName string, record *logspb.LogRecord) (usageIncrement, bool, error) {
	if record == nil {
		return usageIncrement{}, false, nil
	}
	switch eventName {
	case geminiCLIAPIErrorEvent:
		return usageIncrement{
			Model:  logAttrString(record.Attributes, "model"),
			Status: telemetrycontract.StatusError,
			Calls:  1,
		}, true, nil
	case geminiCLIAPIResponseEvent:
	default:
		return usageIncrement{}, false, nil
	}

	prompt, promptErr := logAttrInt(record.Attributes, "input_token_count")
	candidates, candidatesErr := logAttrInt(record.Attributes, "output_token_count")
	cached, cachedErr := logAttrInt(record.Attributes, "cached_content_token_count")
	thoughts, thoughtsErr := logAttrInt(record.Attributes, "thoughts_token_count")
	toolPrompt, toolPromptErr := logAttrInt(record.Attributes, "tool_token_count")

	var malformed error
	for _, err := range []error{promptErr, candidatesErr, cachedErr, thoughtsErr, toolPromptErr} {
		if err != nil && malformed == nil {
			malformed = fmt.Errorf("gemini_cli.api_response: %w", err)
		}
	}
	if malformed == nil && cached > prompt {
		malformed = fmt.Errorf("gemini_cli.api_response: cached_content_token_count %d exceeds input_token_count %d", cached, prompt)
	}
	if malformed == nil && (toolPrompt > math.MaxInt64-(prompt-cached) || thoughts > math.MaxInt64-candidates) {
		malformed = errors.New("gemini_cli.api_response: token count overflows int64")
	}

	increment := usageIncrement{
		Model:  logAttrString(record.Attributes, "model"),
		Status: telemetrycontract.StatusSuccess,
		Calls:  1,
	}
	if malformed == nil {
		tokens := make(map[string]int64, 4)
		if input := prompt - cached + toolPrompt; input > 0 {
			tokens[telemetrycontract.TokenTypeInput] = input
		}
		if output := candidates + thoughts; output > 0 {
			tokens[telemetrycontract.TokenTypeOutput] = output
		}
		if cached > 0 {
			tokens[telemetrycontract.TokenTypeCacheRead] = cached
		}
		if thoughts > 0 {
			tokens[telemetrycontract.TokenTypeReasoning] = thoughts
		}
		increment.Tokens = tokens
	}
	return increment, true, malformed
}

// copilotCallsMetric is the histogram whose delta observation count stands
// in for calls (design §5 copilot row): each observation is one model call.
// A real capture confirms this is exactly one observation per model call
// (its count matches the number of chat spans, and
// gen_ai.invoke_agent.inference_calls' delta sum independently agrees).
const copilotCallsMetric = "gen_ai.client.inference.operation.input_tokens"

// copilotTokenCounters maps Copilot's per-type token usage counters to
// canonical token_type values (design §3.2). This is the post-CLI-1.0.45
// GenAI-semconv shape confirmed by `copilot help monitoring` on CLI 1.0.88
// and 1.0.89, and by a real capture on 1.0.89 (design §5 copilot row): the
// pre-1.0.45 gen_ai.client.token.usage histogram with a gen_ai.token.type
// attribute does not exist in any of them and is not supported here.
//
// reasoning.output_tokens maps to the informational "reasoning" token_type
// (§3.2: "never added to totals"): output_tokens is already the total,
// inclusive of reasoning, by the same naming convention the capture proves
// for cache_read.input_tokens/cache_write.input_tokens (both confirmed
// subsets of the raw input_tokens counter -- see
// copilotUsageRule.canonicalizeTokenGroups). input_tokens itself is NOT
// exclusive of cached tokens -- see canonicalizeTokenGroups for the
// subtraction this requires.
var copilotTokenCounters = map[string]string{
	"gen_ai.client.inference.usage.input_tokens":             telemetrycontract.TokenTypeInput,
	"gen_ai.client.inference.usage.output_tokens":            telemetrycontract.TokenTypeOutput,
	"gen_ai.client.inference.usage.cache_read.input_tokens":  telemetrycontract.TokenTypeCacheRead,
	"gen_ai.client.inference.usage.cache_write.input_tokens": telemetrycontract.TokenTypeCacheWrite,
	"gen_ai.client.inference.usage.reasoning.output_tokens":  telemetrycontract.TokenTypeReasoning,
}

// copilotUsageRule implements the copilot row of design §5 (revised): the
// only metric-sourced rule in this project (design §3.3), and the only rule
// that implements metricBatchDeriver (usage_copilot_metrics.go). It never
// matches a log record (Copilot's usage signal is metrics, not native log
// events).
//
// Unlike claudeUsageRule/codexUsageRule (stateless value types shared
// through usageRuleFactories), copilotUsageRule carries per-process state --
// converter, for cumulative-to-delta conversion, and the clamp diagnostics
// below -- so it must be constructed fresh per UsageDeriver via
// newCopilotUsageRule, never reused as a shared zero value.
type copilotUsageRule struct {
	converter     *cumulativeToDeltaConverter
	clampedInput  atomic.Int64
	clampWarnOnce sync.Once
}

// newCopilotUsageRule constructs a copilotUsageRule with a fresh converter
// state, anchored to the current time: only a stream whose Copilot-reported
// start_time is at or after this moment is trusted on first sighting (design
// decision, restart baseline; see cumulativeToDeltaConverter).
func newCopilotUsageRule() *copilotUsageRule {
	return &copilotUsageRule{
		converter: newCumulativeToDeltaConverter(uint64(time.Now().UnixNano()), copilotCumulativeStateCapacity),
	}
}

func (*copilotUsageRule) Harness() string { return "copilot" }

func (*copilotUsageRule) MatchLog(string, string, *logspb.LogRecord) (usageIncrement, bool, error) {
	return usageIncrement{}, false, nil
}

// copilotPointModel resolves the model for one Copilot metric point. When
// gen_ai.request.model is "auto" (or absent), prefers gen_ai.response.model so
// Copilot Auto routing attributes usage to the concrete routed model. For
// pinned request models, keeps gen_ai.request.model so pricing lookup matches
// the requested Copilot model ID even if the response carries a dated suffix.
// A real capture confirms these attributes are on the point itself; the
// resource fallback is kept defensively.
func copilotPointModel(pointAttrs, resourceAttrs []*commonpb.KeyValue) string {
	for _, attrs := range [][]*commonpb.KeyValue{pointAttrs, resourceAttrs} {
		req := logAttrString(attrs, "gen_ai.request.model")
		resp := logAttrString(attrs, "gen_ai.response.model")
		if req != "" && !strings.EqualFold(req, "auto") {
			return req
		}
		if resp != "" {
			return resp
		}
		if req != "" {
			return req
		}
	}
	return ""
}

// grokBuildAPIRequestEvent and grokBuildAPIErrorEvent are Grok Build's
// per-model-call native OTLP log events (scope "ai.xai.grok_code", carried in
// LogRecord.EventName). Verified against a live capture of grok 1.0.92
// (b06756fd6256) talking to real Vertex AI Model Garden (xai/grok-4.6,
// chat_completions backend) and exporting over OTLP/gRPC to a local receiver
// (see loadGrokBuildUsageFixture in usage_grok_test.go).
//
// Like codex and gemini-cli, this rule does not gate on instrumentation scope:
// it is already filtered to SCION_HARNESS=grok-build at construction and both
// event names are namespaced. Per-turn records (grok_code.turn_completed,
// including outcome="error" emitted alongside grok_code.api_error) and
// internal/synthetic CLI errors (grok_code.internal_error) are deliberately
// not matched, so per-turn records never inflate calls and non-provider errors
// are not counted as failed API calls.
//
// Capture note on failed calls (terminal failures only; internal retries not
// observable): an HTTP 500 that grok retries internally to a 200 emits only
// the successful grok_code.api_request (with the combined duration_ms);
// terminal failures (e.g. HTTP 400/404) emit one grok_code.api_error.
//
// Token mapping (design §3.1, §4.5): real Vertex AI xai/grok-4.6 responses
// satisfy prompt_tokens + completion_tokens + reasoning_tokens = total_tokens
// (e.g. call 1: 7378 + 29 + 30 = 7437; call 2: 7454 + 6 + 26 = 7486 with
// cached_tokens=7296), and grok 1.0.92 forwards prompt_tokens as input_tokens,
// completion_tokens as output_tokens, reasoning_tokens as reasoning_tokens,
// and cached_tokens as cache_read_tokens. Thus input_tokens is inclusive of
// cache_read_tokens, while output_tokens is *exclusive* of reasoning_tokens.
// The §3.1 canonical contract defines output as inclusive of reasoning, so:
//
//   - input = input_tokens − cache_read_tokens − cache_creation_tokens
//     (Note: cache_creation_tokens inclusivity in input_tokens is unverified
//     live; only 0 was observed on Vertex AI xai/grok-4.6.)
//   - output = output_tokens + reasoning_tokens
//   - cache_read = cache_read_tokens
//   - cache_write = cache_creation_tokens
//   - reasoning = reasoning_tokens (informational subset of output)
const (
	grokBuildAPIRequestEvent = "grok_code.api_request"
	grokBuildAPIErrorEvent   = "grok_code.api_error"
)

// GrokBuildVerifiedVersions lists the Grok Build (`grok`) CLI versions whose
// native OTLP log schema and token semantics have been verified against live
// captures and pinned by testdata/usage/grok-build-*.pb.json fixtures.
//
// Keep in sync with harnesses/grok-build/Dockerfile (ARG GROK_VERSION). See
// docs-site/src/content/docs/contributing/harness-cli-version-bump.md for the
// bump and re-verification process.
var GrokBuildVerifiedVersions = []string{
	"1.0.92",
}

// grokVersionTokenRe extracts a complete version token (optional leading "v",
// X.Y.Z, plus any extra numeric segments, prerelease "-...", or build metadata
// "+...") bounded by whitespace or parentheses/commas. Capturing the full token
// ensures prereleases ("1.0.92-rc.1"), extra segments ("1.0.92.1"), and build
// metadata ("1.0.92+build.1") are preserved verbatim and never silently
// normalized to a verified "1.0.92".
var grokVersionTokenRe = regexp.MustCompile(`(?:^|[\s(])v?(\d+\.\d+\.\d+(?:\.\d+)*(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?)(?:$|[\s),])`)

// matchGrokBuildVerifiedVersion extracts the version token from raw (for
// example "1.0.92 (b06756fd6256)" -> "1.0.92", "v1.0.92\n" -> "1.0.92",
// "grok v1.0.93" -> "1.0.93") and reports whether it matches an entry in
// GrokBuildVerifiedVersions exactly. Prereleases, extra version segments, and
// build metadata are not stripped and do not match a release entry. Empty or
// unparseable inputs return ("", false).
func matchGrokBuildVerifiedVersion(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	m := grokVersionTokenRe.FindStringSubmatch(s)
	if len(m) != 2 {
		return "", false
	}
	return m[1], slices.Contains(GrokBuildVerifiedVersions, m[1])
}

type grokBuildUsageRule struct{}

func (grokBuildUsageRule) Harness() string { return "grok-build" }

func (grokBuildUsageRule) MatchLog(_, eventName string, record *logspb.LogRecord) (usageIncrement, bool, error) {
	if record == nil {
		return usageIncrement{}, false, nil
	}
	switch eventName {
	case grokBuildAPIErrorEvent:
		return usageIncrement{
			Model:  logAttrString(record.Attributes, "model"),
			Status: telemetrycontract.StatusError,
			Calls:  1,
		}, true, nil
	case grokBuildAPIRequestEvent:
	default:
		return usageIncrement{}, false, nil
	}

	input, inputErr := logAttrInt(record.Attributes, "input_tokens")
	output, outputErr := logAttrInt(record.Attributes, "output_tokens")
	cached, cachedErr := logAttrInt(record.Attributes, "cache_read_tokens")
	cacheWrite, cacheWriteErr := logAttrInt(record.Attributes, "cache_creation_tokens")
	reasoning, reasoningErr := logAttrInt(record.Attributes, "reasoning_tokens")

	var malformed error
	for _, err := range []error{inputErr, outputErr, cachedErr, cacheWriteErr, reasoningErr} {
		if err != nil && malformed == nil {
			malformed = fmt.Errorf("grok_code.api_request: %w", err)
		}
	}
	if malformed == nil && (cached > input || cacheWrite > input-cached) {
		malformed = fmt.Errorf("grok_code.api_request: cache_read_tokens %d + cache_creation_tokens %d exceeds input_tokens %d", cached, cacheWrite, input)
	}
	if malformed == nil && reasoning > math.MaxInt64-output {
		malformed = errors.New("grok_code.api_request: output_tokens + reasoning_tokens overflows int64")
	}

	increment := usageIncrement{
		Model:  logAttrString(record.Attributes, "model"),
		Status: telemetrycontract.StatusSuccess,
		Calls:  1,
	}
	if malformed == nil {
		tokens := make(map[string]int64, 5)
		if remaining := input - cached - cacheWrite; remaining > 0 {
			tokens[telemetrycontract.TokenTypeInput] = remaining
		}
		if totalOutput := output + reasoning; totalOutput > 0 {
			tokens[telemetrycontract.TokenTypeOutput] = totalOutput
		}
		if cached > 0 {
			tokens[telemetrycontract.TokenTypeCacheRead] = cached
		}
		if cacheWrite > 0 {
			tokens[telemetrycontract.TokenTypeCacheWrite] = cacheWrite
		}
		if reasoning > 0 {
			tokens[telemetrycontract.TokenTypeReasoning] = reasoning
		}
		increment.Tokens = tokens
	}
	return increment, true, malformed
}

// antigravityUsageEventName is Antigravity's per-invocation native OTLP log
// event (scope "antigravity.language_server", carried in event.name and body).
// Verified against live captures of agy 1.5.31 and 1.6.1 exporting uncompressed
// application/x-protobuf over OTLP/HTTP to a local receiver (see
// loadAntigravityUsageFixture in usage_antigravity_test.go).
//
// Like codex, gemini-cli, and grok-build, this rule does not gate on
// instrumentation scope: it is filtered to SCION_HARNESS=antigravity at
// construction and "antigravity.gen_ai.usage" is namespaced. Sibling events
// (antigravity.step.completed, antigravity.hook, antigravity.tool.execution,
// antigravity.execution.completed) are deliberately not matched.
//
// Per-invocation granularity: each settled model invocation emits one
// antigravity.gen_ai.usage record. Internal retries that recover emit one INFO
// record with antigravity.retries > 0 and the recovered tokens; terminal
// failures emit one ERROR record with error.type (e.g. "generator_error") and
// antigravity.retry_reason, and zero tokens.
//
// Token mapping (verified against agy 1.5.31 and 1.6.1):
//   - input = gen_ai.usage.input_tokens (already exclusive of cache_read)
//   - output = gen_ai.usage.output_tokens (already inclusive of thinking_output_tokens)
//   - cache_read = gen_ai.usage.cache_read.input_tokens
//   - cache_write = gen_ai.usage.cache_creation.input_tokens
//   - reasoning = antigravity.usage.thinking_output_tokens (informational subset of output)
//
// Model resolution: prefer gen_ai.response.model (concrete model ID on
// success), falling back verbatim to gen_ai.request.model (e.g. internal
// MODEL_PLACEHOLDER_* enum on error when no response arrived).
const antigravityUsageEventName = "antigravity.gen_ai.usage"

// AntigravityVerifiedVersions lists the Antigravity (`agy`) CLI versions whose
// native OTLP log schema and token semantics have been verified against live
// captures and pinned by testdata/usage/antigravity-*.pb.json fixtures.
//
// See docs-site/src/content/docs/contributing/harness-cli-version-bump.md for
// the bump and re-verification process.
var AntigravityVerifiedVersions = []string{
	"1.5.31",
	"1.6.1",
}

// matchAntigravityVerifiedVersion extracts the version token from raw (using
// the same strict token extraction as matchGrokBuildVerifiedVersion) and
// reports whether it matches an entry in AntigravityVerifiedVersions exactly.
// Empty or unparseable inputs return ("", false).
func matchAntigravityVerifiedVersion(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	m := grokVersionTokenRe.FindStringSubmatch(s)
	if len(m) != 2 {
		return "", false
	}
	return m[1], slices.Contains(AntigravityVerifiedVersions, m[1])
}

func isAntigravityError(record *logspb.LogRecord) bool {
	if record == nil {
		return false
	}
	if record.GetSeverityNumber() >= logspb.SeverityNumber_SEVERITY_NUMBER_ERROR {
		return true
	}
	return strings.TrimSpace(logAttrString(record.Attributes, "error.type")) != ""
}

func antigravityModel(attrs []*commonpb.KeyValue) string {
	if m := logAttrString(attrs, "gen_ai.response.model"); m != "" {
		return m
	}
	return logAttrString(attrs, "gen_ai.request.model")
}

type antigravityUsageRule struct{}

func (antigravityUsageRule) Harness() string { return "antigravity" }

func (antigravityUsageRule) MatchLog(_, eventName string, record *logspb.LogRecord) (usageIncrement, bool, error) {
	if record == nil || eventName != antigravityUsageEventName {
		return usageIncrement{}, false, nil
	}
	model := antigravityModel(record.Attributes)
	if isAntigravityError(record) {
		return usageIncrement{
			Model:  model,
			Status: telemetrycontract.StatusError,
			Calls:  1,
		}, true, nil
	}

	input, inputErr := logAttrInt(record.Attributes, "gen_ai.usage.input_tokens")
	output, outputErr := logAttrInt(record.Attributes, "gen_ai.usage.output_tokens")
	cacheRead, cacheReadErr := logAttrInt(record.Attributes, "gen_ai.usage.cache_read.input_tokens")
	cacheWrite, cacheWriteErr := logAttrInt(record.Attributes, "gen_ai.usage.cache_creation.input_tokens")
	reasoning, reasoningErr := logAttrInt(record.Attributes, "antigravity.usage.thinking_output_tokens")

	var malformed error
	for _, err := range []error{inputErr, outputErr, cacheReadErr, cacheWriteErr, reasoningErr} {
		if err != nil && malformed == nil {
			malformed = fmt.Errorf("antigravity.gen_ai.usage: %w", err)
		}
	}

	increment := usageIncrement{
		Model:  model,
		Status: telemetrycontract.StatusSuccess,
		Calls:  1,
	}
	if malformed == nil {
		tokens := make(map[string]int64, 5)
		if input > 0 {
			tokens[telemetrycontract.TokenTypeInput] = input
		}
		if output > 0 {
			tokens[telemetrycontract.TokenTypeOutput] = output
		}
		if cacheRead > 0 {
			tokens[telemetrycontract.TokenTypeCacheRead] = cacheRead
		}
		if cacheWrite > 0 {
			tokens[telemetrycontract.TokenTypeCacheWrite] = cacheWrite
		}
		if reasoning > 0 {
			tokens[telemetrycontract.TokenTypeReasoning] = reasoning
		}
		increment.Tokens = tokens
	}
	return increment, true, malformed
}

// usageRuleFactories lists a constructor for every rule this build knows
// about. rulesForHarness calls each factory fresh and filters to the active
// harness, so an unrelated harness (or none) gets an empty, no-op deriver.
// A factory, rather than a shared prototype value, is required because
// copilotUsageRule carries per-process state (usage_copilot_metrics.go's
// converter): a package-level copilotUsageRule{} shared across every
// UsageDeriver in the process (or across tests in the same binary) would
// leak cumulative-to-delta state between otherwise-independent derivers.
var usageRuleFactories = []func() usageRule{
	func() usageRule { return claudeUsageRule{} },
	func() usageRule { return codexUsageRule{} },
	func() usageRule { return geminiCLIUsageRule{} },
	func() usageRule { return newCopilotUsageRule() },
	func() usageRule { return grokBuildUsageRule{} },
	func() usageRule { return antigravityUsageRule{} },
}

func rulesForHarness(harness string) []usageRule {
	if harness == "" {
		return nil
	}
	var out []usageRule
	for _, factory := range usageRuleFactories {
		rule := factory()
		if rule.Harness() == harness {
			out = append(out, rule)
		}
	}
	return out
}

// UsageDeriver turns native per-request log events into the canonical
// gen_ai.api.calls / scion.usage.tokens counters (design §3.3). It is
// enabled only when SCION_USAGE_SOURCE=native (D4) and filtered to
// SCION_HARNESS; with no matching rules it is a cheap no-op that builds no
// MeterProvider.
type UsageDeriver struct {
	rules            []usageRule
	seen             *boundedLRU
	providers        *Providers
	calls            otelmetric.Int64Counter
	tokens           otelmetric.Int64Counter
	resourceIdentity string

	derived, duplicate, malformed atomic.Int64
	malformedWarnOnce             sync.Once
	unverifiedVersionWarnOnce     sync.Once

	// WP3 population counters (wp3-design.md section 1.1): raw log
	// records seen and matched by a log rule; metric batches walked, those
	// with a malformed point, and the increments derived from them; and
	// recognized observations that carried no call and no tokens.
	logReceived, logRecognized, logMalformed atomic.Int64
	metricBatches, metricMalformed, metricIn atomic.Int64
	ignored                                  atomic.Int64
	// lastHarnessVersion is the harness version on the most recent
	// recognized native record that carried one (string).
	lastHarnessVersion atomic.Value

	// sessionUsage, if set, also receives each recorded increment for the
	// session metrics aggregator (see SessionUsageSink). Set by the
	// Pipeline before the deriver is published.
	sessionUsage func(SessionUsage)

	// apiOutcome, if set, receives the APIOutcome of each recorded log
	// increment (not a duplicate), for sciontool init's API-error watchdog
	// (ptone/scion#7858). Set by the Pipeline before the deriver is
	// published.
	apiOutcome func(APIOutcome)

	// analytics, if set, receives one agent.usage event per accepted
	// increment, appended to the outbox BEFORE the counters are updated
	// (WP2 design section 2). Set by the Pipeline before the deriver is
	// published, only when the GCP exporter is active.
	analytics *UsageAnalytics

	// suppressFlushFailed counts ForceFlush failures/timeouts before a
	// suppression switch (best-effort flip proceeded without confirming flush).
	suppressFlushFailed atomic.Int64

	// suppressGuard, if set by the Pipeline, holds the pipeline's suppression
	// read lock across the in-memory recordAnalytics + record pair so a
	// concurrent suppression switch flushes pending counter deltas under the
	// old decision before flipping the flag. Never held across ForceFlush.
	suppressGuard func(func())
}

// UsageDiagnostics are fixed-cardinality usage-derivation counters, exposed
// alongside the pipeline's other signal diagnostics (design §3.3
// "Diagnostics"). ClampedInput, StaleBackwards and BaselinedAfterCap are
// populated only by a rule that tracks them (usageRuleDiagnostics; today
// only copilotUsageRule, for its cumulative-to-delta conversion) and stay 0
// for every other harness.
//
// Populations (WP3 design section 1.1): LogRecordsReceived counts every raw
// log record offered to a log rule, mostly non-usage frames;
// LogRecordsRecognized those a rule matched. MetricBatchesReceived counts
// ResourceMetrics batches walked by a metric rule, MetricIncrements the
// increments derived from them. An observation is a recognized log record
// or a metric increment, and observations = Ignored + Duplicate + Derived.
// Malformed counts malformed log records plus malformed metric batches, so
// its units are mixed; LogRecordsMalformed and MetricBatchesMalformed are
// the per-unit counters. Each field is loaded separately, so a snapshot is
// not atomic across fields: invariants hold between updates only. The
// counters live on the deriver, which Pipeline.Start creates anew, so they
// are per pipeline run (they restart at 0 after an in-process Stop/Start).
// For copilot (metric-only) LogRecordsReceived counts log records offered to
// its log rule, which never matches.
type UsageDiagnostics struct {
	Derived, Duplicate, Malformed int64
	ClampedInput                  int64
	StaleBackwards                int64
	BaselinedAfterCap             int64

	LogRecordsReceived, LogRecordsRecognized int64
	LogRecordsMalformed                      int64
	MetricBatchesReceived                    int64
	MetricBatchesMalformed                   int64
	MetricIncrements                         int64
	Ignored                                  int64
	SuppressFlushFailed                      int64
	// HarnessVersion is the last harness version seen on a recognized
	// record, "" if none.
	HarnessVersion string
}

// usageRuleDiagnostics is implemented by a rule that tracks additional,
// rule-specific data-quality counters beyond the deriver's own
// derived/duplicate/malformed counts. Checked as an optional capability, the
// same way metricBatchDeriver is.
type usageRuleDiagnostics interface {
	clampedInputCount() int64
	staleBackwardsCount() int64
	baselinedAfterCapCount() int64
}

// UsageSourceNative is the only SCION_USAGE_SOURCE value that enables the
// native UsageDeriver.
const UsageSourceNative = "native"

// NewUsageDeriver constructs the deriver for the current process's
// environment. It never fails on a harness with no rule, or when usage
// derivation is not the active source (D10): both return a nil-safe no-op
// deriver rather than an error.
func NewUsageDeriver(ctx context.Context, config *Config) (*UsageDeriver, error) {
	return newUsageDeriverForSource(ctx, config, os.Getenv("SCION_USAGE_SOURCE"))
}

// newUsageDeriverForSource is NewUsageDeriver with the usage source passed
// explicitly rather than read from this process's environment, so a source
// selected after Pipeline.Start (see Pipeline.ActivateUsageSource) can be
// honored. Any value other than UsageSourceNative yields a no-op deriver.
func newUsageDeriverForSource(ctx context.Context, config *Config, source string) (*UsageDeriver, error) {
	if source != UsageSourceNative {
		return &UsageDeriver{}, nil
	}
	rules := rulesForHarness(os.Getenv("SCION_HARNESS"))
	if len(rules) == 0 {
		return &UsageDeriver{}, nil
	}
	providers, err := NewProviders(ctx, config, false)
	if err != nil {
		return nil, fmt.Errorf("creating usage deriver providers: %w", err)
	}
	if providers == nil || providers.MeterProvider == nil {
		return &UsageDeriver{}, nil
	}
	meter := providers.MeterProvider.Meter(usageMetricScope)
	calls, err := meter.Int64Counter(telemetrycontract.MetricAPICalls,
		otelmetric.WithUnit("{call}"),
		otelmetric.WithDescription("Number of LLM API calls, derived from native usage events"),
	)
	if err != nil {
		_ = providers.Shutdown(ctx)
		return nil, fmt.Errorf("creating usage calls counter: %w", err)
	}
	tokens, err := meter.Int64Counter(telemetrycontract.MetricUsageTokens,
		otelmetric.WithUnit("{token}"),
		otelmetric.WithDescription("Tokens attributed to model requests, derived from native usage events"),
	)
	if err != nil {
		_ = providers.Shutdown(ctx)
		return nil, fmt.Errorf("creating usage tokens counter: %w", err)
	}
	return &UsageDeriver{
		rules:            rules,
		seen:             newBoundedLRU(usageDedupeCapacity, usageDedupeTTL),
		providers:        providers,
		calls:            calls,
		tokens:           tokens,
		resourceIdentity: resourceIdentityFingerprint(),
	}, nil
}

// resourceIdentityFingerprint is the resource-identity component of the
// dedupe fingerprint (design §3.3): stable for the process lifetime, so it
// is computed once.
func resourceIdentityFingerprint() string {
	return strings.Join([]string{
		os.Getenv("SCION_AGENT_ID"),
		projectkeys.ProjectIDFromEnv(os.Getenv),
		os.Getenv("SCION_HARNESS"),
	}, "\x00")
}

// ProcessResourceLogs derives usage from raw, pre-filter log records. It
// must run before the event filter drops records (design §3.3: derivation
// must not depend on Filter.Include), and reads only the event name, model,
// status and numeric token attributes — nothing else leaves this function,
// except a failed call's HTTP status and error text, which go only to the
// in-process APIOutcomeObserver (see APIOutcome), never to an exporter.
// Called from Pipeline.handleLogs before the policy's event filter.
func (d *UsageDeriver) ProcessResourceLogs(ctx context.Context, resourceLogs []*logspb.ResourceLogs) {
	if d == nil || len(d.rules) == 0 {
		return
	}
	recorded := false
	for _, rl := range resourceLogs {
		if rl == nil {
			continue
		}
		for _, sl := range rl.ScopeLogs {
			if sl == nil {
				continue
			}
			scopeName := sl.GetScope().GetName()
			resourceAttrs := rl.GetResource().GetAttributes()
			for _, record := range sl.LogRecords {
				if record == nil {
					continue
				}
				if d.observeRecord(ctx, scopeName, resourceAttrs, record) {
					recorded = true
				}
			}
		}
	}
	if !recorded {
		return
	}
	// Force the loopback export now, through the same admission and
	// diagnostics path a hook counter uses, so the derived point reaches
	// metricStreams before the caller's next flush instead of waiting for
	// the periodic reader interval.
	flushCtx, cancel := context.WithTimeout(ctx, usageDeriverFlushTimeout)
	defer cancel()
	if err := d.providers.MeterProvider.ForceFlush(flushCtx); err != nil {
		log.Debug("Usage deriver flush failed: %v", err)
	}
}

// ProcessResourceMetrics derives usage from native metrics matched by a
// metric-sourced usage rule (design §3.3, "Consume semantics for
// metric-sourced rules"; Copilot only in this project, via metricBatchDeriver)
// and reports which metric names were matched, keyed by name alone (matching
// is name-based, not scope- or shape-qualified). The caller uses the
// returned set to apply the design's consume semantics itself: on GCP, strip
// matched metrics from the request before metricStreams.add; on generic
// OTLP, leave the request untouched. This method never mutates
// resourceMetrics.
//
// Called from Pipeline.handleMetrics on the raw, pre-policy input (like
// ProcessResourceLogs), so point attributes the deriver reads (for example
// the model) are never distorted by the policy's redactor — there is no
// metric-level event filter to route around here (processMetrics has none),
// but reading raw keeps both signal types' derivation on the same footing.
//
// Returns nil (a no-op) whenever no active rule implements metricBatchDeriver
// -- today that means every harness except copilot never even builds a
// resourceAttrs/scope/metric walk over the batch, since claude and codex
// have no metric-sourced rule at all.
func (d *UsageDeriver) ProcessResourceMetrics(ctx context.Context, resourceMetrics []*metricpb.ResourceMetrics) map[string]bool {
	if d == nil || len(d.rules) == 0 {
		return nil
	}
	var batchRules []metricBatchDeriver
	for _, rule := range d.rules {
		if br, ok := rule.(metricBatchDeriver); ok {
			batchRules = append(batchRules, br)
		}
	}
	if len(batchRules) == 0 {
		return nil
	}

	matched := make(map[string]bool)
	recorded := false
	for _, rm := range resourceMetrics {
		if rm == nil || isOnlyUsageDeriverScope(rm) {
			continue
		}
		for _, br := range batchRules {
			if d.observeMetricBatch(ctx, br, rm, matched) {
				recorded = true
			}
		}
	}
	if !recorded {
		return matched
	}
	// See ProcessResourceLogs: forces the derived points to reach
	// metricStreams now rather than waiting for the periodic reader.
	flushCtx, cancel := context.WithTimeout(ctx, usageDeriverFlushTimeout)
	defer cancel()
	if err := d.providers.MeterProvider.ForceFlush(flushCtx); err != nil {
		log.Debug("Usage deriver flush failed: %v", err)
	}
	return matched
}

// observeMetricBatch is ProcessResourceMetrics' path for a rule that
// implements metricBatchDeriver: called once per ResourceMetrics, since the
// correlation copilotUsageRule needs (input minus its cache siblings)
// requires seeing every sibling counter in the same export together. rule's
// own DeriveBatch already returns fully-qualified dedupeKeys (its stream/
// correlation keys already fold in the resource attributes and scope), so
// this passes an empty scope to metricFingerprint rather than double-keying
// on scope.
func (d *UsageDeriver) observeMetricBatch(ctx context.Context, rule metricBatchDeriver, rm *metricpb.ResourceMetrics, matched map[string]bool) bool {
	increments, names, err := rule.DeriveBatch(rm)
	d.metricBatches.Add(1)
	for name := range names {
		matched[name] = true
	}
	if err != nil {
		d.malformed.Add(1)
		d.metricMalformed.Add(1)
		d.malformedWarnOnce.Do(func() {
			slog.Warn("usage deriver observed a malformed native usage metric; the affected data points were dropped")
		})
	}
	recorded := false
	for _, increment := range increments {
		d.metricIn.Add(1)
		if increment.Calls == 0 && len(increment.Tokens) == 0 {
			d.ignored.Add(1)
			continue
		}
		fingerprint := d.metricFingerprint("", increment.dedupeKey)
		var obs UsageObservation
		if d.analytics != nil {
			obs = metricObservation(increment, fingerprint)
		}
		if d.seen.SeenBefore(fingerprint) {
			d.duplicate.Add(1)
			// The event path still sees the repeat; the outbox's persisted
			// index reports it as an ambiguous occurrence (design section 4).
			d.recordAnalytics(obs)
			continue
		}
		d.withSuppressGuard(func() {
			d.recordAnalytics(obs)
			d.record(ctx, increment)
		})
		d.derived.Add(1)
		recorded = true
	}
	return recorded
}

// metricFingerprint implements the dedupe key for a metric-sourced increment
// (design §3.3: "the same interval-fingerprint idea as metricStreams.remember"):
// resource identity and scope (as fingerprint does for logs) plus the data
// point's own dedupeKey (metric name and its canonicalized interval).
func (d *UsageDeriver) metricFingerprint(scopeName, dedupeKey string) string {
	h := sha256.New()
	h.Write([]byte(d.resourceIdentity))
	h.Write([]byte{0})
	h.Write([]byte(scopeName))
	h.Write([]byte{0})
	h.Write([]byte(dedupeKey))
	return hex.EncodeToString(h.Sum(nil))
}

// observe matches one record against every rule and records at most one
// increment. It reports whether anything was recorded.
//
// The event name comes from normalizedLogEventName, not a bare "event.name"
// attribute read: a native SDK may carry the event name in LogRecord's own
// EventName field instead, and this must recognize either.
func (d *UsageDeriver) observe(ctx context.Context, scopeName string, record *logspb.LogRecord) bool {
	return d.observeRecord(ctx, scopeName, nil, record)
}

// warnIfUnverifiedGrokVersion logs a one-time operator warning when a
// recognized grok-build OTLP record reports a parseable CLI version outside
// GrokBuildVerifiedVersions. Empty or unparseable versions are ignored silently
// so missing metadata never produces false-positive warnings or burns the
// sync.Once guard.
func (d *UsageDeriver) warnIfUnverifiedGrokVersion(rawVersion string) {
	ver, ok := matchGrokBuildVerifiedVersion(rawVersion)
	if ver == "" || ok {
		return
	}
	d.unverifiedVersionWarnOnce.Do(func() {
		slog.Warn(
			"grok-build CLI version differs from verified usage-decoding versions; usage reporting may silently degrade or miscount tokens — see docs-site/src/content/docs/contributing/harness-cli-version-bump.md",
			"harness", "grok-build",
			"installed_version", ver,
			"verified_versions", strings.Join(GrokBuildVerifiedVersions, ","),
		)
	})
}

// warnIfUnverifiedAntigravityVersion logs a one-time operator warning when a
// recognized antigravity OTLP record reports a parseable CLI version outside
// AntigravityVerifiedVersions. Empty or unparseable versions are ignored
// silently so missing metadata never produces false-positive warnings or burns
// the sync.Once guard.
func (d *UsageDeriver) warnIfUnverifiedAntigravityVersion(rawVersion string) {
	ver, ok := matchAntigravityVerifiedVersion(rawVersion)
	if ver == "" || ok {
		return
	}
	d.unverifiedVersionWarnOnce.Do(func() {
		slog.Warn(
			"antigravity CLI version differs from verified usage-decoding versions; usage reporting may silently degrade or miscount tokens — see docs-site/src/content/docs/contributing/harness-cli-version-bump.md",
			"harness", "antigravity",
			"installed_version", ver,
			"verified_versions", strings.Join(AntigravityVerifiedVersions, ","),
		)
	})
}

// observeRecord is observe with the record's resource attributes, which
// the analytics event reads the harness version from.
func (d *UsageDeriver) observeRecord(ctx context.Context, scopeName string, resourceAttrs []*commonpb.KeyValue, record *logspb.LogRecord) bool {
	d.logReceived.Add(1)
	eventName, err := normalizedLogEventName(record, scopeName)
	if err != nil || eventName == "" {
		return false
	}
	for _, rule := range d.rules {
		increment, matched, err := rule.MatchLog(scopeName, eventName, record)
		if !matched {
			continue
		}
		d.logRecognized.Add(1)
		if v := harnessVersionFromAttrs(record.GetAttributes(), resourceAttrs); v != "" {
			d.lastHarnessVersion.Store(v)
			switch rule.Harness() {
			case "grok-build":
				d.warnIfUnverifiedGrokVersion(v)
			case "antigravity":
				d.warnIfUnverifiedAntigravityVersion(v)
			}
		}
		if err != nil {
			d.malformed.Add(1)
			d.logMalformed.Add(1)
			// Warn, not Error: this is a data-quality degradation (tokens
			// dropped, the call is still counted), not a failure of
			// sciontool itself — matching pipeline.go's own slog.Warn calls
			// for comparable operator-visible degradations. log.Init installs
			// the package handler as slog.Default (pkg/sciontool/log), so
			// this lands in the same agent.log sink as everything logged
			// through the log package, just tagged [WARN] [slog]. One
			// malformed event tells the operator everything they need;
			// logging every occurrence would be noisy on a chatty, unpinned
			// CLI. Never includes the offending value, only the
			// (fixed-cardinality) event name.
			d.malformedWarnOnce.Do(func() {
				slog.Warn("usage deriver observed a malformed native usage event; its token fields were dropped, the call is still counted", "event", eventName)
			})
		}
		// A rule that recognizes the event but derives nothing usable from it
		// (no call, no tokens) has nothing to record or dedupe.
		if increment.Calls == 0 && len(increment.Tokens) == 0 {
			d.ignored.Add(1)
			return false
		}
		fingerprint := d.fingerprint(scopeName, eventName, record)
		var obs UsageObservation
		if d.analytics != nil {
			obs = logObservation(rule.Harness(), scopeName, eventName, record, resourceAttrs, increment)
		}
		if d.seen.SeenBefore(fingerprint) {
			d.duplicate.Add(1)
			// See observeMetricBatch: the outbox decides whether a repeat is
			// a certain duplicate (verified request ID) or ambiguous.
			d.recordAnalytics(obs)
			return false
		}
		// Outbox first, then counters (design section 2).
		d.withSuppressGuard(func() {
			d.recordAnalytics(obs)
			d.record(ctx, increment)
		})
		d.derived.Add(1)
		if d.apiOutcome != nil && increment.Calls != 0 {
			d.apiOutcome(apiOutcomeFromRecord(record, increment, time.Now()))
		}
		return true
	}
	return false
}

// fingerprint implements the dedupe key from design §3.3:
// sha256(resource-identity, scope, time_unix_nano, event.name,
// request_id-or-canonical-attrs).
func (d *UsageDeriver) fingerprint(scopeName, eventName string, record *logspb.LogRecord) string {
	h := sha256.New()
	h.Write([]byte(d.resourceIdentity))
	h.Write([]byte{0})
	h.Write([]byte(scopeName))
	h.Write([]byte{0})
	// time_unix_nano, else observed_time_unix_nano: a source that sets only
	// the observed time (codex) would otherwise key on 0 and merge distinct
	// same-millisecond calls with identical attributes. A retransmitted
	// record keeps both times, so replays still dedupe.
	recordTime := record.GetTimeUnixNano()
	if recordTime == 0 {
		recordTime = record.GetObservedTimeUnixNano()
	}
	var timeBuf [8]byte
	binary.BigEndian.PutUint64(timeBuf[:], recordTime)
	h.Write(timeBuf[:])
	h.Write([]byte{0})
	h.Write([]byte(eventName))
	h.Write([]byte{0})
	// Only a request ID that passes the source's shape check identifies a
	// request; a placeholder or redacted value would merge distinct calls,
	// so those fall back to the canonical attributes (which include it).
	if requestID := trustedRequestID(scopeName, record.Attributes); requestID != "" {
		h.Write([]byte("request_id\x00" + requestID))
	} else if key, err := canonicalAttrs(record.Attributes); err == nil {
		h.Write([]byte(key))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// recordAnalytics appends obs to the analytics outbox when analytics is
// enabled. A failure is counted by the outbox and never blocks the
// counters (design section 2: monitoring keeps working).
func (d *UsageDeriver) recordAnalytics(obs UsageObservation) {
	if d.analytics == nil {
		return
	}
	if _, err := d.analytics.Record(obs); err != nil {
		log.Debug("Usage analytics event not recorded: %v", err)
	}
}

// record emits the canonical increments. Point labels are exactly the
// producer set from design §3.2: gen_ai.api.calls gets harness, model,
// status (harness omitted when SCION_HARNESS is unset, matching the hook
// path, apiCallsAttrs); scion.usage.tokens gets harness, model, token_type
// only. Neither carries the unprefixed agent_id/project_id: the pipeline
// stamps the canonical scion_* identity labels on every exported point
// (ptone/scion#3668).
func (d *UsageDeriver) record(ctx context.Context, increment usageIncrement) {
	if d.sessionUsage != nil {
		if u := sessionUsageFromIncrement(increment); !u.IsZero() {
			d.sessionUsage(u)
		}
	}

	model := telemetrycontract.ResolveModelLabel(increment.Model, os.Getenv("SCION_MODEL"))
	harness := os.Getenv("SCION_HARNESS")

	if increment.Calls != 0 && d.calls != nil {
		attrs := contractLabelAttrs(telemetrycontract.APICallsPointAttrs(harness, model, increment.Status))
		d.calls.Add(ctx, increment.Calls, otelmetric.WithAttributes(attrs...))
	}
	if d.tokens == nil {
		return
	}
	baseTokenAttrs := contractLabelAttrs(telemetrycontract.UsageTokenPointAttrs(harness, model))
	for tokenType, n := range increment.Tokens {
		if n <= 0 {
			continue
		}
		pointAttrs := make([]attribute.KeyValue, len(baseTokenAttrs), len(baseTokenAttrs)+1)
		copy(pointAttrs, baseTokenAttrs)
		pointAttrs = append(pointAttrs, attribute.String(telemetrycontract.TokenTypeLabel, tokenType))
		d.tokens.Add(ctx, n, otelmetric.WithAttributes(pointAttrs...))
	}
}

func contractLabelAttrs(kvs []telemetrycontract.LabelKV) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, len(kvs))
	for i, kv := range kvs {
		attrs[i] = attribute.String(kv.Key, kv.Value)
	}
	return attrs
}

// Diagnostics returns the deriver's fixed-cardinality counters. Safe on a
// nil or no-op deriver.
func (d *UsageDeriver) Diagnostics() UsageDiagnostics {
	if d == nil {
		return UsageDiagnostics{}
	}
	diag := UsageDiagnostics{
		Derived:   d.derived.Load(),
		Duplicate: d.duplicate.Load(),
		Malformed: d.malformed.Load(),

		LogRecordsReceived:     d.logReceived.Load(),
		LogRecordsRecognized:   d.logRecognized.Load(),
		LogRecordsMalformed:    d.logMalformed.Load(),
		MetricBatchesReceived:  d.metricBatches.Load(),
		MetricBatchesMalformed: d.metricMalformed.Load(),
		MetricIncrements:       d.metricIn.Load(),
		Ignored:                d.ignored.Load(),
		SuppressFlushFailed:    d.suppressFlushFailed.Load(),
	}
	if v, ok := d.lastHarnessVersion.Load().(string); ok {
		diag.HarnessVersion = v
	}
	for _, rule := range d.rules {
		if rd, ok := rule.(usageRuleDiagnostics); ok {
			diag.ClampedInput += rd.clampedInputCount()
			diag.StaleBackwards += rd.staleBackwardsCount()
			diag.BaselinedAfterCap += rd.baselinedAfterCapCount()
		}
	}
	return diag
}

// HasMetricRule reports whether the deriver has at least one rule that
// derives from metrics (metricBatchDeriver) -- today, that means the active
// harness is copilot. Pipeline.handleMetrics gates its extra validateMetrics
// pass and the whole ProcessResourceMetrics walk on this, so claude/codex
// (and every harness with no usage rule at all) pay neither cost.
func (d *UsageDeriver) HasMetricRule() bool {
	if d == nil {
		return false
	}
	for _, rule := range d.rules {
		if _, ok := rule.(metricBatchDeriver); ok {
			return true
		}
	}
	return false
}

func (d *UsageDeriver) withSuppressGuard(fn func()) {
	if d != nil && d.suppressGuard != nil {
		d.suppressGuard(fn)
		return
	}
	fn()
}

// isOnlyUsageDeriverScope reports whether every ScopeMetrics in rm comes from
// UsageDeriver's own canonical-counter scope. Skipping these in
// ProcessResourceMetrics guarantees a flushed canonical-counter batch can never
// re-enter metric derivation or acquire suppressMu.
func isOnlyUsageDeriverScope(rm *metricpb.ResourceMetrics) bool {
	if rm == nil || len(rm.ScopeMetrics) == 0 {
		return false
	}
	for _, sm := range rm.ScopeMetrics {
		if sm.GetScope().GetName() != usageMetricScope {
			return false
		}
	}
	return true
}

// recordSuppressFlushFailure increments the diagnostic counter when a
// pre-flip ForceFlush fails or times out.
func (d *UsageDeriver) recordSuppressFlushFailure() {
	if d == nil {
		return
	}
	d.suppressFlushFailed.Add(1)
}

// ForceFlush flushes any pending canonical-counter deltas in the deriver's
// loopback MeterProvider through the receiver's handleMetrics path. Safe on a
// nil or no-op deriver.
func (d *UsageDeriver) ForceFlush(ctx context.Context) error {
	if d == nil || d.providers == nil || d.providers.MeterProvider == nil {
		return nil
	}
	return d.providers.MeterProvider.ForceFlush(ctx)
}

// Shutdown releases the deriver's loopback providers, if any were created.
func (d *UsageDeriver) Shutdown(ctx context.Context) error {
	if d == nil || d.providers == nil {
		return nil
	}
	return d.providers.Shutdown(ctx)
}

func logAttrString(attrs []*commonpb.KeyValue, key string) string {
	for _, kv := range attrs {
		if kv != nil && kv.Key == key {
			return kv.GetValue().GetStringValue()
		}
	}
	return ""
}

// logAttrPresent reports whether key is present in attrs at all, regardless
// of its value's type. Unlike logAttrString, this correctly detects a
// present non-string-typed attribute (for example an intValue or
// doubleValue), which logAttrString cannot distinguish from "absent" since
// GetStringValue() returns "" for either.
func logAttrPresent(attrs []*commonpb.KeyValue, key string) bool {
	for _, kv := range attrs {
		if kv != nil && kv.Key == key {
			return true
		}
	}
	return false
}

// logAttrInt reads a token count attribute. Absence is not malformed (it
// returns 0, nil): Claude only reports fields with a nonzero value in some
// payload shapes. A present but non-numeric or negative value is malformed.
//
// The captured fixture itself mixes value types across attributes on the
// same event (some numeric fields arrive as intValue, others as
// stringValue), and an unpinned CLI (harnesses/claude installs @latest) can
// change which encoding a given field uses from one release to the next.
// So besides IntValue, this also accepts a string that parses as a
// non-negative base-10 integer, and an integral DoubleValue — anything else
// (non-numeric string, fractional double) is malformed.
func logAttrInt(attrs []*commonpb.KeyValue, key string) (int64, error) {
	for _, kv := range attrs {
		if kv == nil || kv.Key != key {
			continue
		}
		switch v := kv.GetValue().GetValue().(type) {
		case *commonpb.AnyValue_IntValue:
			if v.IntValue < 0 {
				return 0, fmt.Errorf("attribute %q is negative", key)
			}
			return v.IntValue, nil
		case *commonpb.AnyValue_DoubleValue:
			if v.DoubleValue < 0 {
				return 0, fmt.Errorf("attribute %q is negative", key)
			}
			if math.Trunc(v.DoubleValue) != v.DoubleValue {
				return 0, fmt.Errorf("attribute %q is not an integer", key)
			}
			return int64(v.DoubleValue), nil
		case *commonpb.AnyValue_StringValue:
			n, err := strconv.ParseInt(v.StringValue, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("attribute %q is not an integer", key)
			}
			if n < 0 {
				return 0, fmt.Errorf("attribute %q is negative", key)
			}
			return n, nil
		default:
			return 0, fmt.Errorf("attribute %q is not an integer", key)
		}
	}
	return 0, nil
}

// metricPointInt64 reads a NumberDataPoint's value as a non-negative int64,
// the same tolerance logAttrInt applies to log attributes: an integral
// double is accepted, a negative or non-integral value is malformed. Unlike
// logAttrInt, absence has no meaning here (a data point always carries a
// value), so there is no zero-value "not present" case to special-case.
func metricPointInt64(point *metricpb.NumberDataPoint) (int64, error) {
	switch v := point.GetValue().(type) {
	case *metricpb.NumberDataPoint_AsInt:
		if v.AsInt < 0 {
			return 0, errors.New("value is negative")
		}
		return v.AsInt, nil
	case *metricpb.NumberDataPoint_AsDouble:
		if v.AsDouble < 0 {
			return 0, errors.New("value is negative")
		}
		if math.Trunc(v.AsDouble) != v.AsDouble {
			return 0, errors.New("value is not an integer")
		}
		return int64(v.AsDouble), nil
	default:
		return 0, errors.New("value is not numeric")
	}
}

// stripMatchedUsageMetrics returns a copy of resourceMetrics with every
// metric whose name is in matched removed (design §3.3 "Consume semantics
// for metric-sourced rules", GCP only). resourceMetrics is assumed to
// already be a policy-owned clone (Pipeline.handleMetrics calls this on
// decision.Data), so mutating its ScopeMetrics/Metrics slices in place is
// safe. A ScopeMetrics or ResourceMetrics left with nothing else in it is
// dropped, consistent with how an already-empty batch is handled elsewhere
// in this pipeline.
func stripMatchedUsageMetrics(resourceMetrics []*metricpb.ResourceMetrics, matched map[string]bool) []*metricpb.ResourceMetrics {
	if len(matched) == 0 {
		return resourceMetrics
	}
	result := make([]*metricpb.ResourceMetrics, 0, len(resourceMetrics))
	for _, rm := range resourceMetrics {
		if rm == nil {
			continue
		}
		keptScopes := rm.ScopeMetrics[:0]
		for _, sm := range rm.ScopeMetrics {
			if sm == nil {
				continue
			}
			keptMetrics := sm.Metrics[:0]
			for _, m := range sm.Metrics {
				if m == nil || matched[m.Name] {
					continue
				}
				keptMetrics = append(keptMetrics, m)
			}
			if len(keptMetrics) == 0 {
				continue
			}
			sm.Metrics = keptMetrics
			keptScopes = append(keptScopes, sm)
		}
		if len(keptScopes) == 0 {
			continue
		}
		rm.ScopeMetrics = keptScopes
		result = append(result, rm)
	}
	return result
}

// boundedLRU is a fixed-capacity, time-windowed "seen before" set used for
// dedupe (design §3.3: "16k entries / 15 min"). It dedupes discrete events
// across the whole process, keyed on a content fingerprint, which is a
// different problem from metricStreams.remember (that dedupes points within
// one metric stream, keyed on interval end).
//
// SeenBefore is called concurrently: the receiver runs each OTLP gRPC/HTTP
// export request on its own goroutine (Pipeline.handleLogs is not
// serialized), so the map and the eviction order slice are guarded by mu.
type boundedLRU struct {
	mu       sync.Mutex
	capacity int
	ttl      time.Duration
	now      func() time.Time
	seen     map[string]time.Time
	order    []lruEntry
}

type lruEntry struct {
	key string
	at  time.Time
}

func newBoundedLRU(capacity int, ttl time.Duration) *boundedLRU {
	return &boundedLRU{capacity: capacity, ttl: ttl, now: time.Now, seen: make(map[string]time.Time)}
}

// SeenBefore records fingerprint and reports whether it was already present
// within the TTL window. The check and the insert happen atomically under
// mu, so two concurrent replays of the same request cannot both observe
// "not seen before".
func (l *boundedLRU) SeenBefore(fingerprint string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.evictExpired(now)
	if at, ok := l.seen[fingerprint]; ok && now.Sub(at) < l.ttl {
		return true
	}
	l.seen[fingerprint] = now
	l.order = append(l.order, lruEntry{fingerprint, now})
	for len(l.order) > l.capacity {
		oldest := l.order[0]
		// Zero the evicted slot before reslicing, so its fingerprint string
		// isn't held reachable through the shared backing array (one entry
		// write, versus an O(n) memmove for a slices.Delete-style compaction).
		l.order[0] = lruEntry{}
		l.order = l.order[1:]
		if at, ok := l.seen[oldest.key]; ok && at.Equal(oldest.at) {
			delete(l.seen, oldest.key)
		}
	}
	return false
}

func (l *boundedLRU) evictExpired(now time.Time) {
	cut := 0
	for cut < len(l.order) && now.Sub(l.order[cut].at) >= l.ttl {
		if at, ok := l.seen[l.order[cut].key]; ok && at.Equal(l.order[cut].at) {
			delete(l.seen, l.order[cut].key)
		}
		cut++
	}
	if cut > 0 {
		// Zero the evicted prefix before reslicing, same reasoning as
		// SeenBefore's eviction loop above.
		for i := range cut {
			l.order[i] = lruEntry{}
		}
		l.order = l.order[cut:]
	}
}
