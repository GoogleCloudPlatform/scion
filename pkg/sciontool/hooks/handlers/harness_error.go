/*
Copyright 2026 The Scion Authors.
*/

package handlers

import (
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// harnessErrorReasonMaxRunes caps the harness_error reason stored in
// detail.message and sent to the Hub.
const harnessErrorReasonMaxRunes = 300

// harnessErrorSourceModelAPI names the source of a turn-end error that a
// harness reported on its completion hook: the model API call failed.
const harnessErrorSourceModelAPI = "model API"

// isTurnEndError reports whether event is the parent agent's turn ending
// on an error the harness reported: agent-end with Data.Error set, or
// agent-error (a harness's dedicated failed-turn hook). Such a
// turn puts the agent in harness_error: the harness is alive at its prompt
// but its turn failed. A sub-agent's agent-end is not the parent's turn and
// does not count. model-end and tool-end errors do not count either: the
// harness may retry a model call, and a failed tool is normal work.
func isTurnEndError(event *hooks.Event) bool {
	if isSubagentEvent(event) {
		return false
	}
	switch event.Name {
	case hooks.EventAgentError:
		return true
	case hooks.EventAgentEnd:
		return strings.TrimSpace(event.Data.Error) != "" || isAntigravityErrorStop(event)
	}
	return false
}

// antigravityTerminationError is the Antigravity Stop.terminationReason that
// reports a failed turn.
const antigravityTerminationError = "ERROR"

// isAntigravityErrorStop reports whether event is an Antigravity Stop whose
// terminationReason is ERROR, whether or not it carries error text.
func isAntigravityErrorStop(event *hooks.Event) bool {
	return event.Dialect == "antigravity" && event.Name == hooks.EventAgentEnd &&
		event.Data.Reason == antigravityTerminationError
}

// antigravityStopMessage returns a concise detail.message for an Antigravity
// Stop that ended for a reason other than a normal finish, or "" for a
// normal (or unknown) reason.
func antigravityStopMessage(event *hooks.Event) string {
	if event.Dialect != "antigravity" || event.Name != hooks.EventAgentEnd {
		return ""
	}
	switch event.Data.Reason {
	case "MAX_TOKEN_BUDGET_EXCEEDED":
		return "Stopped: token budget exceeded"
	case "MAX_INVOCATIONS":
		return "Stopped: max invocations reached"
	case "MAX_FORCED_INVOCATIONS":
		return "Stopped: max forced invocations reached"
	case "USER_CANCELED":
		return "Stopped: canceled by user"
	case "TERMINAL_CUSTOM_HOOK":
		return "Stopped: terminated by hook"
	}
	return ""
}

// harnessErrorReason returns the harness_error reason for a turn-end error
// event, in the form "<source>: <text>".
func harnessErrorReason(event *hooks.Event) string {
	text := event.Data.Error
	if strings.TrimSpace(text) == "" && isAntigravityErrorStop(event) {
		text = "execution terminated with ERROR"
	}
	return formatHarnessErrorReason(harnessErrorSourceModelAPI, text)
}

// isHarnessFailureActivity reports whether a is a live-harness failure
// activity (harness_error, quota_exhausted, or degenerate_output). All share
// sticky, stale-reason cleanup, and watchdog update rules (degenerate_output
// has a stricter EventModelEnd clear rule in StatusHandler.stickyBlocksUpdate).
func isHarnessFailureActivity(a state.Activity) bool {
	return a == state.ActivityHarnessError || a == state.ActivityQuotaExhausted || a == state.ActivityDegenerateOutput
}

// turnEndError classifies a turn-end error event and formats its sanitized
// detail.message reason (including a normalized retry-after hint when
// quota_exhausted and one is present).
func turnEndError(event *hooks.Event) (state.Activity, string) {
	act := ClassifyHarnessError(0, event.Data.Error)
	if act == state.ActivityQuotaExhausted {
		return act, FormatQuotaExhaustedReason(harnessErrorSourceModelAPI, event.Data.Error, 0)
	}
	return state.ActivityHarnessError, harnessErrorReason(event)
}

// quotaStatus429Re matches HTTP 429 in an error/status context (for example
// "code 429", "status 429", "Error 429", "HTTP 429", or "429 Too Many
// Requests" / "429 rate limited") without matching unrelated numbers such as
// "line 429".
var (
	quotaStatus429Re = regexp.MustCompile(`(?i)(?:^|[\s(:])(?:(?:http(?:/[\d.]+)?|status|code|error)\s*[:=]?\s*429\b|429\s*(?:too many|rate|quota|resource_exhausted))`)
	quotaPhraseRe    = regexp.MustCompile(`(?i)\b(?:resource_exhausted|too many requests|rate_limit(?:_error|_exceeded|ed)?|rate[- ]limit(?:ed|s|\s+exceeded)?|(?:tpm|rpm|rpd)\s+quota|quota\s+(?:exceeded|exhausted)|(?:exceeded|exhausted)\s+(?:your\s+)?(?:current\s+)?quota)\b`)
)

// ClassifyHarnessError classifies a model API error into
// ActivityQuotaExhausted (HTTP 429 / RESOURCE_EXHAUSTED / rate-limit / quota
// exhaustion) or ActivityHarnessError.
func ClassifyHarnessError(status int, text string) state.Activity {
	if status == http.StatusTooManyRequests || isQuotaExhaustedText(text) {
		return state.ActivityQuotaExhausted
	}
	return state.ActivityHarnessError
}

func isQuotaExhaustedText(text string) bool {
	if text == "" {
		return false
	}
	return quotaStatus429Re.MatchString(text) || quotaPhraseRe.MatchString(text)
}

const maxRetryAfterDuration = 24 * time.Hour

var (
	// retryAfterJSONRe matches JSON-encoded retryDelay ("retryDelay": "60s")
	// or retry_after ("retry_after": 30 / "30s") inside provider error text.
	retryAfterJSONRe = regexp.MustCompile(`(?i)"(?:retryDelay|retry_after|retryAfter)"\s*:\s*"?([0-9]+(?:\.[0-9]+)?\s*(?:ms|s|m|h)?)"?`)
	// retryAfterHeaderRe matches "retry-after: 60", "retry_after=30s", etc.
	retryAfterHeaderRe = regexp.MustCompile(`(?i)\bretry[-_\s]+after\s*[:=]?\s*(\d+(?:\.\d+)?)\s*(ms|millis?(?:econds?)?|s|sec(?:onds?)?|m|min(?:utes?)?|h|hours?)?\b`)
	// retryAfterPhraseRe matches "retry in 45s", "try again in 2 minutes",
	// "wait 30 seconds", "resets in 5m".
	retryAfterPhraseRe = regexp.MustCompile(`(?i)\b(?:retry|try again|wait|resets?)\s+(?:in\s+|after\s+)?(\d+(?:\.\d+)?)\s*(ms|millis?(?:econds?)?|s|sec(?:onds?)?|m|min(?:utes?)?|h|hours?)\b`)
	// retryAfterNumberUnitRe matches a standalone number+unit value such as
	// "45 seconds", "5 minutes", or "1500 ms".
	retryAfterNumberUnitRe = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(ms|millis?(?:econds?)?|s|sec(?:onds?)?|m|min(?:utes?)?|h|hours?)$`)
)

// ParseRetryAfterValue parses a structured retry-after value (HTTP Retry-After
// delta-seconds or HTTP-date, RFC3339 timestamp, or duration string such as
// "60s", "5m", "1500ms") relative to now.
func ParseRetryAfterValue(raw string, now time.Time) (time.Duration, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	// Pure number -> seconds (HTTP Retry-After delta-seconds).
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || f > maxRetryAfterDuration.Seconds() {
			return 0, false
		}
		return boundRetryAfter(time.Duration(math.Round(f * float64(time.Second))))
	}
	// Go duration ("60s", "1m30s", "1500ms", "2m").
	if d, err := time.ParseDuration(strings.ToLower(s)); err == nil {
		return boundRetryAfter(d)
	}
	// Number + unit word ("45 seconds", "5 minutes").
	if m := retryAfterNumberUnitRe.FindStringSubmatch(s); len(m) == 3 {
		if d, ok := parseNumberUnit(m[1], m[2]); ok {
			return boundRetryAfter(d)
		}
	}
	// HTTP-date or RFC3339 timestamp.
	if !now.IsZero() {
		if t, err := http.ParseTime(s); err == nil {
			return boundRetryAfter(t.Sub(now))
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return boundRetryAfter(t.Sub(now))
		}
	}
	return 0, false
}

// ExtractRetryAfter extracts a provider retry-after duration from error text,
// returning (0, false) when absent or unparseable.
func ExtractRetryAfter(text string) (time.Duration, bool) {
	if text == "" {
		return 0, false
	}
	if m := retryAfterJSONRe.FindStringSubmatch(text); len(m) == 2 {
		if d, ok := ParseRetryAfterValue(m[1], time.Time{}); ok {
			return d, true
		}
	}
	if m := retryAfterHeaderRe.FindStringSubmatch(text); len(m) == 3 {
		unit := m[2]
		if unit == "" {
			unit = "s"
		}
		if d, ok := parseNumberUnit(m[1], unit); ok {
			return boundRetryAfter(d)
		}
	}
	if m := retryAfterPhraseRe.FindStringSubmatch(text); len(m) == 3 {
		if d, ok := parseNumberUnit(m[1], m[2]); ok {
			return boundRetryAfter(d)
		}
	}
	return 0, false
}

func parseNumberUnit(numStr, unit string) (time.Duration, bool) {
	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, false
	}
	u := strings.ToLower(strings.TrimSpace(unit))
	var mult time.Duration
	switch {
	case strings.HasPrefix(u, "ms") || strings.HasPrefix(u, "milli"):
		mult = time.Millisecond
	case u == "" || u == "s" || strings.HasPrefix(u, "sec"):
		mult = time.Second
	case u == "m" || strings.HasPrefix(u, "min"):
		mult = time.Minute
	case u == "h" || strings.HasPrefix(u, "hour"):
		mult = time.Hour
	default:
		return 0, false
	}
	if f > float64(maxRetryAfterDuration)/float64(mult) {
		return 0, false
	}
	return time.Duration(math.Round(f * float64(mult))), true
}

func boundRetryAfter(d time.Duration) (time.Duration, bool) {
	if d <= 0 || d > maxRetryAfterDuration {
		return 0, false
	}
	return d, true
}

// formatRetryAfterDuration renders a positive retry-after duration concisely
// (e.g. "45s", "5m", "1m30s", "2h"). Sub-second durations round up to "1s".
func formatRetryAfterDuration(d time.Duration) string {
	secs := int64(math.Ceil(d.Seconds()))
	if secs < 1 {
		secs = 1
	}
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	hours := secs / 3600
	rem := secs % 3600
	mins := rem / 60
	s := rem % 60
	switch {
	case hours > 0 && mins > 0:
		return fmt.Sprintf("%dh%dm", hours, mins)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	case s > 0:
		return fmt.Sprintf("%dm%ds", mins, s)
	default:
		return fmt.Sprintf("%dm", mins)
	}
}

// FormatQuotaExhaustedReason renders a quota_exhausted reason as
// "<source>: <text>" (sanitized and capped at harnessErrorReasonMaxRunes),
// appending " (retry after <dur>)" when retryAfter > 0 or when a retry-after
// duration is parsed from text. The hint suffix is preserved even if text
// must be truncated to fit the rune cap.
func FormatQuotaExhaustedReason(source, text string, retryAfter time.Duration) string {
	if retryAfter <= 0 {
		if d, ok := ExtractRetryAfter(text); ok {
			retryAfter = d
		}
	}
	suffix := ""
	if d, ok := boundRetryAfter(retryAfter); ok {
		suffix = " (retry after " + formatRetryAfterDuration(d) + ")"
	}
	sanitized := sanitizeHarnessText(text)
	base := source
	if sanitized != "" {
		base = source + ": " + sanitized
	}
	if suffix == "" {
		return truncateRunes(base, harnessErrorReasonMaxRunes)
	}
	suffixRunes := utf8.RuneCountInString(suffix)
	budget := harnessErrorReasonMaxRunes - suffixRunes
	if budget < 2 {
		return truncateRunes(base+suffix, harnessErrorReasonMaxRunes)
	}
	return truncateRunes(base, budget) + suffix
}

// FormatHarnessTailReason renders "<source>: <text>" for text that is a
// harness's last output, oldest first: sciontool init uses it to append a
// crashed harness's pane tail to its crash reason. The text gets the same
// escape stripping, single-lining and redaction as a harness_error reason,
// and the whole reason the same harnessErrorReasonMaxRunes cap, but the
// text is cut from its start ("…" then the newest output), so the last
// line, usually the error, survives.
func FormatHarnessTailReason(source, text string) string {
	text = sanitizeTailEnd(singleLine(terminalEscapeRe.ReplaceAllString(text, "")))
	if text == "" {
		return truncateRunes(source, harnessErrorReasonMaxRunes)
	}
	prefix := source + ": "
	budget := harnessErrorReasonMaxRunes - utf8.RuneCountInString(prefix)
	if budget < 2 {
		return truncateRunes(prefix+text, harnessErrorReasonMaxRunes)
	}
	return prefix + truncateRunesFromStart(text, budget)
}

// The sanitize window of a tail (sanitizeTailEnd), sized in runes: a TUI
// tail is often mostly box drawing, 3 bytes a rune, so a byte-sized window
// can hold fewer runes than the reason keeps.
const (
	// tailContextRunes is the leading part of a cut window that is
	// sanitized but never kept: whatever straddles the window's start
	// (a key such as "Bearer", "API_KEY:" or "token=" cut off from its
	// value) sits there.
	tailContextRunes = 64
	// tailWindowRunes is the window before it shrinks to fit
	// tailSanitizeMaxBytes: the rune budget plus the context, with room.
	tailWindowRunes = harnessErrorReasonMaxRunes + 2*tailContextRunes
	// tailSanitizeMaxBytes bounds the window passed to
	// logging.SanitizeText, under its MaxSanitizedTextBytes (past which it
	// cuts the end, the newest output), with room for redaction markers.
	tailSanitizeMaxBytes = logging.MaxSanitizedTextBytes - 128
)

// sanitizeTailEnd returns the end of a single-lined tail, redacted by
// logging.SanitizeText and single-lined again. A long tail is cut to a
// window of its last runes: tailWindowRunes, shrunk until it fits
// tailSanitizeMaxBytes and SanitizeText's result fits its cap. The window
// is split at the first space after its first tailContextRunes runes into
// a context part and a kept part, joined by a newline, and sanitized
// together, so a key in the context still redacts its value in the kept
// part (the key patterns' separators match a newline). Only what follows
// the newline is kept. If redaction swallowed the newline (a PEM block
// running to the end), nothing is kept.
func sanitizeTailEnd(text string) string {
	runes := []rune(text)
	window := tailWindowRunes
	for {
		n := min(window, len(runes))
		for n > 2*tailContextRunes && len(string(runes[len(runes)-n:])) > tailSanitizeMaxBytes {
			n = n * 9 / 10
		}
		if n == len(runes) {
			out := singleLine(logging.SanitizeText(text))
			if len(out) < logging.MaxSanitizedTextBytes || n <= 2*tailContextRunes {
				return out
			}
			window = n * 3 / 4
			continue
		}
		context := string(runes[len(runes)-n : len(runes)-n+tailContextRunes])
		rest := string(runes[len(runes)-n+tailContextRunes:])
		out, ok := sanitizeSplitAtWord(context, rest)
		if !ok {
			return ""
		}
		if len(out) >= logging.MaxSanitizedTextBytes && n > 2*tailContextRunes {
			window = n * 3 / 4
			continue
		}
		j := strings.IndexByte(out, '\n')
		return singleLine(out[j+1:])
	}
}

// tailSplitAttempts bounds how many word boundaries sanitizeSplitAtWord
// tries.
const tailSplitAttempts = 8

// sanitizeSplitAtWord sanitizes context+rest with a newline in place of a
// space of rest, and returns the result when it still holds that newline.
// A redaction that spans the newline (a "Bearer" in the last word before
// it, whose replacement takes in the whitespace after the scheme) removes
// it; the split then moves to the next space, so the redacted value lands
// in the context. It reports false when no space of rest is left.
func sanitizeSplitAtWord(context, rest string) (string, bool) {
	at := 0
	for range tailSplitAttempts {
		i := strings.IndexByte(rest[at:], ' ')
		if i < 0 {
			return "", false
		}
		at += i
		out := logging.SanitizeText(context + rest[:at] + "\n" + rest[at+1:])
		if strings.IndexByte(out, '\n') >= 0 {
			return out, true
		}
		at++
	}
	return "", false
}

// truncateRunesFromStart cuts s to at most maxRunes runes by dropping its
// start, beginning with "…" when it was cut.
func truncateRunesFromStart(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return "…" + strings.TrimLeft(string(runes[len(runes)-(maxRunes-1):]), " ")
}

// formatHarnessErrorReason renders a harness_error reason as
// "<source>: <text>". The text is untrusted harness output: it is stripped
// of terminal escapes, put on one line, passed through the free-text
// credential redaction log records use (logging.SanitizeText) and the
// whole reason is cut to harnessErrorReasonMaxRunes runes.
func formatHarnessErrorReason(source, text string) string {
	text = sanitizeHarnessText(text)
	reason := source
	if text != "" {
		reason = source + ": " + text
	}
	return truncateRunes(reason, harnessErrorReasonMaxRunes)
}

// sanitizeHarnessText makes untrusted harness error text safe to store or
// export: terminal escapes stripped, one line, and free-text credentials
// redacted (logging.SanitizeText). It does not cut the text.
func sanitizeHarnessText(text string) string {
	// singleLine before SanitizeText is deliberate; redaction survives it (TestFormatHarnessErrorReason).
	text = singleLine(terminalEscapeRe.ReplaceAllString(text, ""))
	return singleLine(logging.SanitizeText(text))
}

// telemetryErrorText returns a hook event's error string as the
// telemetry handler exports it (span status, span and log attributes):
// sanitized like a harness_error reason and cut to
// harnessErrorReasonMaxRunes runes. Harness error strings can carry
// provider messages (claude StopFailure, antigravity Stop.error,
// grok-build errorDetails), which can echo credentials.
func telemetryErrorText(text string) string {
	return truncateRunes(sanitizeHarnessText(text), harnessErrorReasonMaxRunes)
}

// terminalEscapeRe matches terminal escape sequences (CSI such as colours,
// OSC such as titles and links, and two-byte escapes). The hook handlers
// run in sciontool's PID-1 path, which must not reference pkg/util (see
// cmd/sciontool/commands/execaudit_test.go), so util.StripANSI is not used.
var terminalEscapeRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// singleLine replaces every run of whitespace and control characters in s
// with one space and trims the ends.
func singleLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
}

// truncateRunes cuts s to at most maxRunes runes, ending in "…" when it
// was cut.
func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}
