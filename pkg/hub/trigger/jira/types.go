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

package jira

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

// SourceKind identifies Jira trigger events in the Scion trigger pipeline.
const SourceKind = "jira"

// Wire header names used by Jira Cloud admin-registered webhooks.
const (
	HeaderSignature         = "X-Hub-Signature"
	HeaderWebhookIdentifier = "X-Atlassian-Webhook-Identifier"
	HeaderWebhookRetry      = "X-Atlassian-Webhook-Retry"
)

// Supported Jira Cloud webhookEvent values.
const (
	EventIssueCreated   = "jira:issue_created"
	EventIssueUpdated   = "jira:issue_updated"
	EventIssueDeleted   = "jira:issue_deleted"
	EventCommentCreated = "comment_created"
	EventCommentUpdated = "comment_updated"
)

// Canonical Scion trigger event types emitted by Normalize.
const (
	TypeIssueCreated   = "jira.issue.created"
	TypeIssueUpdated   = "jira.issue.updated"
	TypeIssueDeleted   = "jira.issue.deleted"
	TypeCommentCreated = "jira.comment.created"
	TypeCommentUpdated = "jira.comment.updated"
)

// IgnoreReason values set on Result when Handled is false.
const (
	IgnoreReasonUnsupportedEvent = "unsupported_event"
	IgnoreReasonSiteMismatch     = "site_mismatch"
)

// Freshness window bounds for Jira webhook delivery timestamps.
const (
	// MaxPastAge is the maximum allowed age of a signed webhook timestamp
	// (now - timestamp > MaxPastAge is rejected as stale).
	MaxPastAge = 6 * time.Hour
	// MaxFutureSkew is the maximum allowed forward clock skew of a signed
	// webhook timestamp (timestamp - now > MaxFutureSkew is rejected as stale).
	MaxFutureSkew = 5 * time.Minute
)

// Size bounds matching the shared trigger ingress contract.
const (
	DefaultMaxPayloadBytes    = 64 * 1024
	DefaultMaxAttributesBytes = 8 * 1024
	DefaultMaxListsBytes      = 8 * 1024
	DefaultMaxTextBytes       = 16 * 1024
	DefaultMaxSummaryRunes    = 256
	MaxDeliveryBytes          = 128
	MaxSubjectBytes           = 256

	maxIDBytes          = 128
	maxNameBytes        = 256
	maxIssueIDDigits    = 64
	maxSelfURLBytes     = 512
	maxListItems        = 100
	maxListElementBytes = 128
	maxRetryValue       = 1000
)

type wrappedSentinel struct {
	msg    string
	target error
}

func (e wrappedSentinel) Error() string { return e.msg }
func (e wrappedSentinel) Unwrap() error { return e.target }

type staleTimestampError struct{}

func (staleTimestampError) Error() string {
	return "jira trigger: webhook timestamp outside freshness window"
}

// Content-free sentinel errors returned by Jira verification, envelope parsing,
// and normalisation helpers. None of these include request payloads, header
// values, or secrets.
var (
	// ErrSecretNotConfigured is returned when no current webhook signing secret is configured.
	ErrSecretNotConfigured error = wrappedSentinel{
		msg:    "jira trigger: webhook secret is not configured",
		target: source.ErrSecretNotConfigured,
	}
	// ErrMissingSignature is returned when the X-Hub-Signature header is absent or empty.
	ErrMissingSignature error = wrappedSentinel{
		msg:    "jira trigger: missing webhook signature",
		target: source.ErrInvalidSignature,
	}
	// ErrMalformedSignature is returned when X-Hub-Signature does not match "sha256=<64 lowercase hex>"
	// or appears multiple times.
	ErrMalformedSignature error = wrappedSentinel{
		msg:    "jira trigger: malformed webhook signature",
		target: source.ErrInvalidSignature,
	}
	// ErrSignatureMismatch is returned when a well-formed X-Hub-Signature fails HMAC verification.
	ErrSignatureMismatch error = wrappedSentinel{
		msg:    "jira trigger: webhook signature mismatch",
		target: source.ErrInvalidSignature,
	}
	// ErrInvalidWebhookHeaders is returned when the HTTP request is nil or has malformed headers.
	ErrInvalidWebhookHeaders error = wrappedSentinel{
		msg:    "jira trigger: invalid webhook headers",
		target: source.ErrInvalidHeaders,
	}
	// ErrMissingWebhookIdentifier is returned when X-Atlassian-Webhook-Identifier is absent, blank, or duplicated.
	ErrMissingWebhookIdentifier error = wrappedSentinel{
		msg:    "jira trigger: missing webhook identifier header",
		target: source.ErrInvalidDeliveryID,
	}
	// ErrInvalidDeliveryID is returned when a delivery identifier exceeds MaxDeliveryBytes
	// or contains non-printable or whitespace characters.
	ErrInvalidDeliveryID error = wrappedSentinel{
		msg:    "jira trigger: invalid webhook delivery identifier",
		target: source.ErrInvalidDeliveryID,
	}

	// ErrInvalidPayload is returned when the webhook body is not a single valid UTF-8 JSON object.
	ErrInvalidPayload = errors.New("jira trigger: invalid JSON payload")
	// ErrMissingWebhookEvent is returned when the required webhookEvent string field is missing or empty.
	ErrMissingWebhookEvent = errors.New("jira trigger: missing webhookEvent")
	// ErrMissingTimestamp is returned when the required integer millisecond timestamp field is missing or invalid.
	ErrMissingTimestamp = errors.New("jira trigger: missing or invalid timestamp")
	// ErrMissingClock is returned when a caller omits the required reference time (Options.Now / now).
	ErrMissingClock = errors.New("jira trigger: reference clock time is required")
	// ErrMissingExpectedSiteHost is returned when Options.ExpectedSiteHost is empty or invalid.
	ErrMissingExpectedSiteHost = errors.New("jira trigger: expected site host is required")
	// ErrMissingIssueID is returned when a supported event payload omits issue.id.
	ErrMissingIssueID = errors.New("jira trigger: missing issue.id")
	// ErrInvalidIssueID is returned when issue.id is not a bounded numeric identifier.
	ErrInvalidIssueID = errors.New("jira trigger: invalid issue.id")

	// ErrAttributesCeilingExceeded is returned when normalised attributes exceed the ceiling even after shrinking.
	ErrAttributesCeilingExceeded = errors.New("jira trigger: normalised attributes exceed ceiling")
	// ErrListsCeilingExceeded is returned when normalised lists exceed the ceiling even after shrinking.
	ErrListsCeilingExceeded = errors.New("jira trigger: normalised lists exceed ceiling")
	// ErrPayloadCeilingExceeded is returned when the projected payload exceeds the ceiling even after shrinking.
	ErrPayloadCeilingExceeded = errors.New("jira trigger: projected payload exceeds ceiling")

	// ErrStaleTimestamp is the parent sentinel for webhook timestamps outside the
	// freshness window (either too old or too far in the future). It uses a
	// named error type so RouteDeps' errorClass surfaces "jira.staleTimestampError"
	// in server-side logs without exposing payload content.
	ErrStaleTimestamp error = staleTimestampError{}
	// ErrTimestampTooOld is returned when now - timestamp > MaxPastAge (6h).
	// It wraps ErrStaleTimestamp.
	ErrTimestampTooOld error = wrappedSentinel{
		msg:    "jira trigger: webhook timestamp is stale",
		target: ErrStaleTimestamp,
	}
	// ErrTimestampTooFarInFuture is returned when timestamp - now > MaxFutureSkew (5m).
	// It wraps ErrStaleTimestamp.
	ErrTimestampTooFarInFuture error = wrappedSentinel{
		msg:    "jira trigger: webhook timestamp is too far in the future",
		target: ErrStaleTimestamp,
	}

	// ErrUnsupportedEvent is returned by EventNormalizer.Normalize when a verified
	// delivery's webhookEvent is outside the supported set. It wraps source.ErrSkip.
	ErrUnsupportedEvent error = wrappedSentinel{
		msg:    "jira trigger: unsupported webhook event",
		target: source.ErrSkip{Reason: IgnoreReasonUnsupportedEvent},
	}
	// ErrSiteMismatch is returned by EventNormalizer.Normalize when issue.self does
	// not match Options.ExpectedSiteHost over https. It wraps source.ErrSkip.
	ErrSiteMismatch error = wrappedSentinel{
		msg:    "jira trigger: issue site host mismatch",
		target: source.ErrSkip{Reason: IgnoreReasonSiteMismatch},
	}

	// ErrUnsupportedPayload is returned by EventNormalizer when passed an unsupported payload type.
	ErrUnsupportedPayload = errors.New("jira trigger: unsupported payload type")
)

// SecretSet holds the current Jira webhook signing secret and an optional
// previous secret retained during a rotation grace period.
type SecretSet struct {
	// Current is the active HMAC-SHA256 signing secret (required).
	Current string
	// Previous is an optional prior signing secret accepted while
	// !PreviousExpiresAt.IsZero() && now.Before(PreviousExpiresAt).
	Previous string
	// PreviousExpiresAt is the UTC expiry instant for Previous. If zero,
	// Previous is never accepted (fail closed).
	PreviousExpiresAt time.Time
}

// Envelope holds the top-level routing and freshness fields parsed from a
// Jira Cloud webhook JSON body.
type Envelope struct {
	WebhookEvent string
	TimestampMs  int64
	OccurredAt   time.Time
	Supported    bool
}

// Options configures Jira webhook normalisation.
type Options struct {
	// Now is the caller-supplied reference clock time used for freshness
	// validation and Event.ReceivedAt. Required (must be non-zero).
	Now time.Time

	// ExpectedSiteHost is the configured Jira site host (e.g. "acme.atlassian.net"
	// or "https://acme.atlassian.net"). Required (fail closed): an empty or
	// non-https value causes Normalize to return ErrMissingExpectedSiteHost.
	// When issue.self is absent, non-https, or has a different host, Normalize
	// returns Result{Handled: false, IgnoredReason: IgnoreReasonSiteMismatch}.
	ExpectedSiteHost string

	// CloudID is the configured Jira site cloud UUID, propagated to
	// Event.SourceID and Attributes["cloud_id"].
	CloudID string

	// DeliveryID is the X-Atlassian-Webhook-Identifier header value, propagated
	// (lowercased) to Event.DeliveryID, Event.DedupKey, and Attributes["delivery"].
	// When non-empty it must be at most MaxDeliveryBytes (128) printable non-space bytes.
	DeliveryID string

	// Retry is the optional X-Atlassian-Webhook-Retry header value. It must parse
	// as a small non-negative integer to be emitted in Attributes["retry"];
	// invalid values are omitted.
	Retry string

	// Headers holds allow-listed delivery headers propagated onto Event.Headers.
	Headers map[string]string

	// Size bounds; zero or negative values fall back to package defaults.
	MaxPayloadBytes    int
	MaxAttributesBytes int
	MaxListsBytes      int
	MaxTextBytes       int
	MaxSummaryRunes    int
}

func (o Options) maxPayloadBytes() int {
	if o.MaxPayloadBytes > 0 {
		return o.MaxPayloadBytes
	}
	return DefaultMaxPayloadBytes
}

func (o Options) maxAttributesBytes() int {
	if o.MaxAttributesBytes > 0 {
		return o.MaxAttributesBytes
	}
	return DefaultMaxAttributesBytes
}

func (o Options) maxListsBytes() int {
	if o.MaxListsBytes > 0 {
		return o.MaxListsBytes
	}
	return DefaultMaxListsBytes
}

func (o Options) maxTextBytes() int {
	if o.MaxTextBytes > 0 {
		return o.MaxTextBytes
	}
	return DefaultMaxTextBytes
}

func (o Options) maxSummaryRunes() int {
	if o.MaxSummaryRunes > 0 {
		return o.MaxSummaryRunes
	}
	return DefaultMaxSummaryRunes
}

// Result holds the normalised Jira trigger event and ingress routing metadata.
type Result struct {
	// Handled is true when the webhook event is supported and passed site validation.
	// When false, IgnoredReason explains why (e.g. unsupported_event, site_mismatch).
	Handled       bool
	IgnoredReason string

	// Event is the provider-neutral trigger event ready for the trigger pipeline.
	Event source.Event

	// WebhookEvent is the raw Jira webhookEvent string (e.g. "jira:issue_updated").
	WebhookEvent string
	// SiteHost is the lowercased host extracted from issue.self, if present.
	SiteHost string

	// JiraProjectID is the numeric issue.fields.project.id used as the routing key,
	// or "" when fields.project was omitted from the payload.
	JiraProjectID string
	// JiraProjectKey is issue.fields.project.key, or the key prefix extracted from
	// issue.key when fields.project is absent.
	JiraProjectKey string
	// ProjectIDNeedsResolution is true when fields.project.id was absent and the
	// caller must resolve JiraProjectKey to a numeric Jira project ID via bindings.
	ProjectIDNeedsResolution bool

	// Actor identifies the Jira user who caused the event (comment author for
	// comment events, else top-level user). Mirrors Event.Sender.
	Actor source.Principal
}

// IsSupportedEvent reports whether webhookEvent is in the supported MVP set.
func IsSupportedEvent(webhookEvent string) bool {
	_, _, ok := canonicalEventType(webhookEvent)
	return ok
}

func canonicalEventType(webhookEvent string) (eventType, action string, ok bool) {
	switch webhookEvent {
	case EventIssueCreated:
		return TypeIssueCreated, "created", true
	case EventIssueUpdated:
		return TypeIssueUpdated, "updated", true
	case EventIssueDeleted:
		return TypeIssueDeleted, "deleted", true
	case EventCommentCreated:
		return TypeCommentCreated, "created", true
	case EventCommentUpdated:
		return TypeCommentUpdated, "updated", true
	default:
		return "", "", false
	}
}

// isValidDeliveryID reports whether s is a non-empty printable non-whitespace
// UTF-8 string of at most MaxDeliveryBytes bytes.
func isValidDeliveryID(s string) bool {
	if len(s) == 0 || len(s) > MaxDeliveryBytes || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// isValidIssueID reports whether s is a non-empty ASCII digit string of at most
// maxIssueIDDigits bytes.
func isValidIssueID(s string) bool {
	if len(s) == 0 || len(s) > maxIssueIDDigits {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// DedupKey formats the delivery-scoped deduplication key
// "jira:<lowercased-webhook-identifier>". Returns "" when deliveryID is blank.
func DedupKey(deliveryID string) string {
	id := strings.ToLower(strings.TrimSpace(deliveryID))
	if id == "" {
		return ""
	}
	return SourceKind + ":" + id
}

// allowedHeaderNames lists the non-secret Jira webhook headers retained on deliveries.
// X-Hub-Signature is intentionally excluded.
var allowedHeaderNames = []string{
	HeaderWebhookIdentifier,
	HeaderWebhookRetry,
	"User-Agent",
}

// FilterHeaders extracts allow-listed Jira webhook headers, excluding secrets
// such as X-Hub-Signature.
func FilterHeaders(h http.Header) map[string]string {
	out := make(map[string]string)
	if h == nil {
		return out
	}
	for _, k := range allowedHeaderNames {
		if v := strings.TrimSpace(h.Get(k)); v != "" {
			out[k] = v
		}
	}
	return out
}
