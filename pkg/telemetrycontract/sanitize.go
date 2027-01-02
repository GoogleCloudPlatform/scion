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

package telemetrycontract

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// Strict typed ID patterns accepted by SanitizeTypedID (in addition to
// canonical hyphenated RFC 4122 UUIDs). Never widen these to a permissive
// alphanumeric pattern that could pass human names, slugs, or API keys.
var (
	ulidPattern  = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	rid1Pattern  = regexp.MustCompile(`^rid1_[0-9a-f]{16,64}$`)
	callPattern  = regexp.MustCompile(`^call_[0-9A-Za-z]{8,36}$`)
	tooluPattern = regexp.MustCompile(`^toolu_[0-9A-Za-z]{8,36}$`)
)

// ProducerBuild returns the short commit SHA identifying the Hub or converter
// build (or "unknown" when build metadata is unavailable).
func ProducerBuild() string {
	c := strings.TrimSpace(version.GetCommit())
	if c == "" || c == "unknown" {
		return "unknown"
	}
	if len(c) > 8 {
		return c[:8]
	}
	return c
}

// SanitizeUUID validates that s is a canonical hyphenated 36-byte RFC 4122 UUID
// (rejecting unhyphenated 32-char hex keys, URN wrappers, emails, paths, names,
// and control characters).
//
// Empty input returns ("", false) — not redacted.
// Any non-empty invalid value returns ("", true).
func SanitizeUUID(s string) (val string, redacted bool) {
	if s == "" {
		return "", false
	}
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return "", true
	}
	u, err := uuid.Parse(s)
	if err != nil {
		return "", true
	}
	return u.String(), false
}

// SanitizePrincipalID validates principal identifiers (sender_id, recipient_id,
// actor_id, owner_id, subject_ref), accepting ONLY canonical RFC 4122 UUIDs or
// ULIDs. Run IDs (rid1_), tool call IDs (call_/toolu_), emails, human names,
// and arbitrary alphanumeric tokens are rejected and suppressed ("", true).
// Empty input returns ("", false) — not redacted.
func SanitizePrincipalID(s string) (val string, redacted bool) {
	if s == "" {
		return "", false
	}
	if u, red := SanitizeUUID(s); !red && u != "" {
		return u, false
	}
	if ulidPattern.MatchString(s) {
		return s, false
	}
	return "", true
}

// SanitizeRunID validates run_id values, accepting ONLY canonical RFC 4122
// UUIDs, ULIDs, or Hub-minted rid1_ hex IDs (^rid1_[0-9a-f]{16,64}$).
// Empty input returns ("", false); any other value returns ("", true).
func SanitizeRunID(s string) (val string, redacted bool) {
	if s == "" {
		return "", false
	}
	if u, red := SanitizeUUID(s); !red && u != "" {
		return u, false
	}
	if ulidPattern.MatchString(s) || rid1Pattern.MatchString(s) {
		return s, false
	}
	return "", true
}

// SanitizeDeliveryID validates server-generated delivery_id values, accepting
// canonical RFC 4122 UUIDs, ULIDs, or Hub-minted rid1_ IDs.
// Empty input returns ("", false); any other value returns ("", true).
func SanitizeDeliveryID(s string) (val string, redacted bool) {
	return SanitizeRunID(s)
}

// SanitizeToolCallID validates native tool_call_id values, accepting canonical
// RFC 4122 UUIDs, ULIDs, ^call_[0-9A-Za-z]{8,36}$, or ^toolu_[0-9A-Za-z]{8,36}$.
// Any other non-empty value is pseudonymized via per-hub HMAC-SHA256
// ("hmac_<16-hex>") and flagged with redacted=true. Empty input returns ("", false).
func SanitizeToolCallID(hubSalt, s string) (val string, redacted bool) {
	if s == "" {
		return "", false
	}
	if u, red := SanitizeUUID(s); !red && u != "" {
		return u, false
	}
	if ulidPattern.MatchString(s) || callPattern.MatchString(s) || tooluPattern.MatchString(s) {
		return s, false
	}
	return PseudonymizeOpaqueID(hubSalt, s), true
}

// SanitizeTypedID validates that s is one of the strictly typed opaque ID
// formats allowed in analytics exports (UUID, ULID, rid1_, call_, toolu_).
// Prefer the field-specific helpers (SanitizeUUID, SanitizePrincipalID,
// SanitizeRunID, SanitizeDeliveryID, SanitizeToolCallID) whenever the field
// semantics are known.
//
// Empty input returns ("", false) — not redacted.
// Any other value (including emails, spaces, paths, human names, or arbitrary
// alphanumeric tokens) is suppressed, returning ("", true).
func SanitizeTypedID(s string) (val string, redacted bool) {
	if s == "" {
		return "", false
	}
	if u, red := SanitizeUUID(s); !red && u != "" {
		return u, false
	}
	if ulidPattern.MatchString(s) ||
		rid1Pattern.MatchString(s) ||
		callPattern.MatchString(s) ||
		tooluPattern.MatchString(s) {
		return s, false
	}
	return "", true
}

// SanitizeOpaqueID is an alias for SanitizeTypedID enforcing strict typed
// opaque ID validation (UUID, ULID, or strictly typed Hub/tool ID prefix).
// Empty input returns ("", false); any unrecognized value returns ("", true).
func SanitizeOpaqueID(s string) (val string, redacted bool) {
	return SanitizeTypedID(s)
}

// PseudonymizeOpaqueID returns a deterministic per-hub HMAC-SHA256 pseudonym
// ("hmac_" + 16 hex chars) for non-empty values such as custom harness_config
// slugs, session IDs, or non-standard tool call IDs. Empty input returns "".
func PseudonymizeOpaqueID(hubSalt, s string) string {
	if s == "" {
		return ""
	}
	key := hubSalt
	if key == "" {
		key = "scion-analytics-v1"
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte("scion-analytics-v1:"))
	_, _ = mac.Write([]byte(s))
	sum := mac.Sum(nil)
	return "hmac_" + hex.EncodeToString(sum[:8])
}

// validPrincipalKinds is the closed set of principal kinds accepted by
// ParsePrincipalKind.
var validPrincipalKinds = map[string]string{
	"user":        "user",
	"agent":       "agent",
	"system":      "system",
	"broker":      "broker",
	"thread":      "thread",
	"group":       "group",
	"delegate":    "delegate",
	"participant": "participant",
}

// ParsePrincipalKind extracts ONLY the kind prefix before ':' (or a bare
// closed-set kind token such as "system") and maps it to the closed set:
// user, agent, system, broker, thread, group, delegate, participant, unknown.
// The raw input string is discarded immediately and never returned.
func ParsePrincipalKind(raw string) string {
	if raw == "" {
		return "unknown"
	}
	prefix := raw
	if idx := strings.IndexByte(raw, ':'); idx >= 0 {
		prefix = raw[:idx]
	}
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if kind, ok := validPrincipalKinds[prefix]; ok {
		return kind
	}
	return "unknown"
}

// validMessageTypes is the closed allowlist of message types exported in
// MessageExportRecordV1.
var validMessageTypes = map[string]string{
	"instruction":       "instruction",
	"input-needed":      "input-needed",
	"state-change":      "state-change",
	"assistant-reply":   "assistant-reply",
	"group-set":         "group-set",
	"mention":           "mention",
	"system":            "system",
	"chat":              "chat",
	"reply":             "reply",
	"decision-prompt":   "decision-prompt",
	"decision-response": "decision-response",
	"secret-request":    "secret-request",
	"secret-response":   "secret-response",
	"command-request":   "command-request",
	"command-response":  "command-response",
	"reaction":          "reaction",
	"reaction-notice":   "reaction-notice",
	"event":             "event",
}

// SanitizeMessageType maps raw msg_type through the closed allowlist.
// Empty input returns "unknown"; unrecognized values return "other".
func SanitizeMessageType(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "unknown"
	}
	if v, ok := validMessageTypes[s]; ok {
		return v
	}
	return "other"
}

// IsBookkeepingMessage classifies whether a persisted message row is a
// bookkeeping event rather than a conversation message. Visible system notices
// (msg_type="system") are NOT classified as bookkeeping.
func IsBookkeepingMessage(msgType, recipientKind string) bool {
	return recipientKind == "participant" || msgType == "event"
}

// validChannels is the closed allowlist of message channels.
var validChannels = map[string]string{
	"web":      "web",
	"discord":  "discord",
	"telegram": "telegram",
	"slack":    "slack",
	"email":    "email",
	"cli":      "cli",
	"api":      "api",
	"voice":    "voice",
	"live":     "live",
	"github":   "github",
	"webhook":  "webhook",
	"schedule": "schedule",
	"trigger":  "trigger",
	"internal": "internal",
	"agent":    "agent",
}

// SanitizeChannel maps raw channel through the closed allowlist.
// Empty input returns nil; unrecognized values return a pointer to "other".
func SanitizeChannel(raw string) *string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return nil
	}
	if v, ok := validChannels[s]; ok {
		return &v
	}
	other := "other"
	return &other
}

// validDeliverySources is the closed allowlist of delivery_events producers.
var validDeliverySources = map[string]string{
	"hub_conduit":     "hub_conduit",
	"hub_stale_sweep": "hub_stale_sweep",
}

// SanitizeDeliverySource maps raw source through the closed allowlist.
func SanitizeDeliverySource(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if v, ok := validDeliverySources[s]; ok {
		return v
	}
	return "other"
}

// validDeliveryOps is the closed allowlist of conduit deliver ops.
var validDeliveryOps = map[string]string{
	"deliver":          "deliver",
	"paste":            "paste",
	"interrupt_paste":  "interrupt_paste",
	"submit_only":      "submit_only",
	"interrupt_submit": "interrupt_submit",
	"interrupt_only":   "interrupt_only",
	"unknown":          "unknown",
}

// SanitizeDeliveryOp maps raw op through the closed allowlist.
// Empty input returns nil; unrecognized values return a pointer to "other".
func SanitizeDeliveryOp(raw string) *string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return nil
	}
	if v, ok := validDeliveryOps[s]; ok {
		return &v
	}
	other := "other"
	return &other
}

// validDeliveryStages is the closed allowlist of conduit deliver stages.
var validDeliveryStages = map[string]string{
	"lock":         "lock",
	"ready":        "ready",
	"load_buffer":  "load_buffer",
	"paste":        "paste",
	"submit":       "submit",
	"extra_submit": "extra_submit",
	"confirm":      "confirm",
	"unknown":      "unknown",
}

// SanitizeDeliveryStage maps raw stage through the closed allowlist.
// Empty input returns nil; unrecognized values return a pointer to "other".
func SanitizeDeliveryStage(raw string) *string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return nil
	}
	if v, ok := validDeliveryStages[s]; ok {
		return &v
	}
	other := "other"
	return &other
}

// validDeliveryOutcomes is the closed allowlist of conduit deliver outcomes.
var validDeliveryOutcomes = map[string]string{
	"delivered":   "delivered",
	"unconfirmed": "unconfirmed",
	"partial":     "partial",
	"not_ready":   "not_ready",
	"busy":        "busy",
	"in_progress": "in_progress",
	"not_reached": "not_reached",
	"unknown":     "unknown",
	"bound":       "bound",
	"in_flight":   "in_flight",
	"invalid":     "invalid",
	"too_large":   "too_large",
}

// SanitizeDeliveryOutcome maps raw outcome through the closed allowlist.
// Empty input returns "unknown"; unrecognized values return "other".
func SanitizeDeliveryOutcome(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "unknown"
	}
	if v, ok := validDeliveryOutcomes[s]; ok {
		return v
	}
	return "other"
}

// validDeliveryReasons is the closed allowlist of Hub-owned delivery reasons.
var validDeliveryReasons = map[string]string{
	"no_session":       "no_session",
	"not_advertised":   "not_advertised",
	"hub_rejected":     "hub_rejected",
	"stale_delivering": "stale_delivering",
}

// SanitizeDeliveryReason maps raw reason through the closed allowlist.
// Empty input returns nil; unrecognized values return a pointer to "other".
func SanitizeDeliveryReason(raw string) *string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return nil
	}
	if v, ok := validDeliveryReasons[s]; ok {
		return &v
	}
	other := "other"
	return &other
}

// validReadyReasons is the closed allowlist of tmuxdeliver readiness diagnostic
// reason codes. ReadyDiag.Detail is never accepted or exported.
var validReadyReasons = map[string]string{
	"no_session":            "no_session",
	"session_unknown_start": "session_unknown_start",
	"ready_marker_missing":  "ready_marker_missing",
	"settling":              "settling",
	"pane_capture_failed":   "pane_capture_failed",
	"pane_unmatched":        "pane_unmatched",
	"pane_pattern_invalid":  "pane_pattern_invalid",
}

// SanitizeReadyReason maps raw ready_reason through the closed allowlist.
// Empty input returns nil; unrecognized values return a pointer to "other".
func SanitizeReadyReason(raw string) *string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return nil
	}
	if v, ok := validReadyReasons[s]; ok {
		return &v
	}
	other := "other"
	return &other
}

// validDeliveryVerifies is the closed allowlist of verification mechanism codes.
var validDeliveryVerifies = map[string]string{
	"none":                  "none",
	"busy":                  "busy",
	"hook":                  "hook",
	"hook:prompt-submit":    "hook:prompt-submit",
	"hook:model-start":      "hook:model-start",
	"hook:tool-start":       "hook:tool-start",
	"hook:agent-start":      "hook:agent-start",
	"hook:turn-start":       "hook:turn-start",
	"hook:message-received": "hook:message-received",
	"pane":                  "pane",
}

// SanitizeDeliveryVerify maps raw verify through the closed allowlist.
// Empty input returns nil; unrecognized values return a pointer to "other".
func SanitizeDeliveryVerify(raw string) *string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return nil
	}
	if v, ok := validDeliveryVerifies[s]; ok {
		return &v
	}
	other := "other"
	return &other
}

// validBuiltinHarnessConfigs is the closed allowlist of built-in harness config names.
var validBuiltinHarnessConfigs = map[string]string{
	"antigravity": "antigravity",
	"claude":      "claude",
	"codex":       "codex",
	"copilot":     "copilot",
	"gemini-cli":  "gemini-cli",
	"grok-build":  "grok-build",
	"hermes":      "hermes",
	"muse-code":   "muse-code",
	"opencode":    "opencode",
	"pi":          "pi",
}

// SanitizeHarnessConfig maps raw harness_config through the closed built-in
// allowlist. For custom user-defined config slugs, it emits "custom" plus a
// deterministic per-hub HMAC hash so joins remain safe without leaking slugs.
func SanitizeHarnessConfig(hubSalt, raw string) (config *string, hash *string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	lower := strings.ToLower(s)
	if v, ok := validBuiltinHarnessConfigs[lower]; ok {
		return &v, nil
	}
	custom := "custom"
	h := PseudonymizeOpaqueID(hubSalt, s)
	return &custom, &h
}
