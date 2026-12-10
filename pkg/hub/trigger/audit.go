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

package trigger

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// Audit event type names and rate-limit constants (§8.1; mixed-rule-arrays §5).
const (
	AuditEventReceived        = "trigger.event.received"
	AuditEventSignatureFailed = "trigger.webhook.signature_failed"
	AuditFirePrefix           = "trigger.fire."
	AuditFireTemplateRefused  = AuditFirePrefix + "template_refused"
	AuditTriggerSimulate      = "trigger.simulate"

	FailureAuditInterval   = time.Minute
	maxFailureAuditEntries = 10000
)

// ReceiptAuditRecord carries content-free metadata for an accepted (queued or
// duplicate) webhook event (§8.1). It never carries the request body, secret
// material, or header values other than the validated X-Scion-Event name.
type ReceiptAuditRecord struct {
	ProjectID    string
	EndpointID   string
	EventID      string
	WebhookEvent string
	PayloadBytes int
	Result       string // "queued" | "duplicate"
	RemoteIP     string
	Test         bool
	TestBy       string
}

// Closed-set reason classes for webhook signature verification failures
// (ptone/scion#9879). Every failure point maps onto one of these non-secret
// constants so hub-side audit records and logs stay bounded and never carry
// free-text errors, signatures, secrets, headers, or payload content.
const (
	SignatureFailureReasonPrecheck = source.SignatureFailureReasonPrecheck
	SignatureFailureReasonReplay   = source.SignatureFailureReasonReplay
	SignatureFailureReasonMismatch = source.SignatureFailureReasonMismatch
)

// NormalizeSignatureFailureReason returns reason if it is one of the closed
// SignatureFailureReason* constants, "" if empty, or "unknown" for any
// unrecognized non-empty value so free text can never enter audit logs.
func NormalizeSignatureFailureReason(reason string) string {
	switch reason {
	case "":
		return ""
	case SignatureFailureReasonPrecheck,
		SignatureFailureReasonReplay,
		SignatureFailureReasonMismatch:
		return reason
	default:
		return "unknown"
	}
}

// SignatureFailureAuditRecord carries content-free metadata for a webhook
// signature verification failure (§8.1).
type SignatureFailureAuditRecord struct {
	ProjectID  string
	EndpointID string
	RemoteIP   string
	Reason     string // optional closed SignatureFailureReason* constant
}

// AuditSink records webhook receipt and signature-failure audit events.
type AuditSink interface {
	RecordReceipt(ctx context.Context, rec ReceiptAuditRecord)
	RecordSignatureFailure(ctx context.Context, rec SignatureFailureAuditRecord)
}

type failureAuditWindow struct {
	lastEmitted time.Time
	suppressed  int
}

// SlogAuditSink emits content-free structured audit records to a *slog.Logger
// (defaulting to logging.Subsystem("hub.audit")) and rate-limits signature
// failure records to at most one per endpoint per minute (§8.1).
type SlogAuditSink struct {
	log      *slog.Logger
	now      func() time.Time
	interval time.Duration

	mu       sync.Mutex
	failures *boundedTable[string, failureAuditWindow]
}

// SlogAuditConfig configures a SlogAuditSink.
type SlogAuditConfig struct {
	Logger          *slog.Logger
	FailureInterval time.Duration
	MaxEntries      int
	Now             func() time.Time
	OnEvictScan     func(steps int)
}

// NewSlogAuditSink constructs a SlogAuditSink with Stage 1 defaults.
func NewSlogAuditSink(cfg SlogAuditConfig) *SlogAuditSink {
	l := cfg.Logger
	if l == nil {
		l = logging.Subsystem("hub.audit")
	}
	interval := cfg.FailureInterval
	if interval <= 0 {
		interval = FailureAuditInterval
	}
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = maxFailureAuditEntries
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &SlogAuditSink{
		log:      l,
		now:      nowFn,
		interval: interval,
		failures: newBoundedTable[string, failureAuditWindow](maxEntries, cfg.OnEvictScan, nil),
	}
}

// RecordReceipt emits one trigger.event.received structured audit record per
// accepted webhook event (§8.1).
func (s *SlogAuditSink) RecordReceipt(ctx context.Context, rec ReceiptAuditRecord) {
	if s == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("event_type", AuditEventReceived),
		slog.String("project_id", rec.ProjectID),
		slog.String("endpoint_id", rec.EndpointID),
		slog.String("event_id", rec.EventID),
		slog.String("webhook_event", rec.WebhookEvent),
		slog.Int("payload_bytes", rec.PayloadBytes),
		slog.String("result", rec.Result),
		slog.String("remote_ip", rec.RemoteIP),
	}
	if rec.Test {
		attrs = append(attrs, slog.Bool("test", true))
		if rec.TestBy != "" {
			attrs = append(attrs, slog.String("test_by", rec.TestBy))
		}
	}
	if reqID := logging.RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, slog.String(logging.AttrRequestID, reqID))
	}
	s.log.LogAttrs(ctx, slog.LevelInfo, AuditEventReceived, attrs...)
}

// RecordSignatureFailure emits at most one signature-failure audit record per
// endpoint per minute (§8.1) so an unauthenticated flood cannot fill the audit
// log.
func (s *SlogAuditSink) RecordSignatureFailure(ctx context.Context, rec SignatureFailureAuditRecord) {
	if s == nil || rec.EndpointID == "" {
		return
	}
	now := s.now()

	s.mu.Lock()
	win, exists := s.failures.get(rec.EndpointID)
	if exists && now.Sub(win.lastEmitted) < s.interval {
		win.suppressed++
		s.failures.setInPlace(rec.EndpointID, win)
		s.failures.recordScan(0)
		s.mu.Unlock()
		return
	}
	suppressed := win.suppressed
	s.failures.putEvictOldest(rec.EndpointID, failureAuditWindow{
		lastEmitted: now,
		suppressed:  0,
	})
	s.mu.Unlock()

	attrs := []slog.Attr{
		slog.String("event_type", AuditEventSignatureFailed),
		slog.String("project_id", rec.ProjectID),
		slog.String("endpoint_id", rec.EndpointID),
		slog.String("remote_ip", rec.RemoteIP),
	}
	if reason := NormalizeSignatureFailureReason(rec.Reason); reason != "" {
		attrs = append(attrs, slog.String("reason", reason))
	}
	if suppressed > 0 {
		attrs = append(attrs, slog.Int("suppressed_count", suppressed))
	}
	if reqID := logging.RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, slog.String(logging.AttrRequestID, reqID))
	}
	s.log.LogAttrs(ctx, slog.LevelWarn, AuditEventSignatureFailed, attrs...)
}

// FailureWindowLen returns the number of tracked endpoint failure windows (for tests).
func (s *SlogAuditSink) FailureWindowLen() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failures.len()
}

// FireAuditRecord carries content-free metadata for a terminal trigger fire
// outcome (mixed-rule-arrays §5). It never carries rule expression text or
// event payload data.
type FireAuditRecord struct {
	ProjectID        string
	TriggerID        string
	EventID          string
	FireID           string
	ActionIndex      int
	ActionType       string
	Status           string // "fired" | "skipped" | "refused" | "failed"
	MatchedThrough   string
	DecidedDialect   string
	DeliveredVia     string // optional: "message" | "dispatch_agent"
	Reason           string // optional closed content-free reason token
	HistoryIncluded  int
	HistoryBytes     int
	HistoryTruncated bool
}

// FireAuditSink records content-free terminal trigger.fire.<status> audit events.
type FireAuditSink interface {
	RecordFire(ctx context.Context, rec FireAuditRecord)
}

type multiFireAuditSink struct {
	sinks []FireAuditSink
}

func (m multiFireAuditSink) RecordFire(ctx context.Context, rec FireAuditRecord) {
	for _, sink := range m.sinks {
		if sink != nil {
			sink.RecordFire(ctx, rec)
		}
	}
}

// MultiFireAuditSink fans RecordFire calls out to all non-nil sinks.
func MultiFireAuditSink(sinks ...FireAuditSink) FireAuditSink {
	var nonNil []FireAuditSink
	for _, s := range sinks {
		if s != nil {
			nonNil = append(nonNil, s)
		}
	}
	return multiFireAuditSink{sinks: nonNil}
}

func sanitizeAuditFireStatus(status string) string {
	switch status {
	case store.TriggerFireStatusFired,
		store.TriggerFireStatusWaiting,
		store.TriggerFireStatusSkipped,
		store.TriggerFireStatusRefused,
		store.TriggerFireStatusFailed,
		store.TriggerFireStatusExpired:
		return status
	default:
		return "unknown"
	}
}

// RecordFire emits one content-free trigger.fire.<status> audit record carrying
// matched_through and decided_dialect without ever logging rule text or payload (§5).
func (s *SlogAuditSink) RecordFire(ctx context.Context, rec FireAuditRecord) {
	if s == nil {
		return
	}
	status := sanitizeAuditFireStatus(rec.Status)
	evType := AuditFirePrefix + status
	attrs := []slog.Attr{
		slog.String("event_type", evType),
		slog.String("project_id", rec.ProjectID),
		slog.String("trigger_id", rec.TriggerID),
		slog.String("event_id", rec.EventID),
		slog.String("fire_id", rec.FireID),
		slog.Int("action_index", rec.ActionIndex),
		slog.String("action_type", rec.ActionType),
		slog.String("status", status),
		slog.String("matched_through", rec.MatchedThrough),
	}
	if rec.DecidedDialect != "" {
		attrs = append(attrs, slog.String("decided_dialect", triggerrule.SafeDialectName(rec.DecidedDialect)))
	}
	if rec.DeliveredVia != "" {
		attrs = append(attrs, slog.String("delivered_via", rec.DeliveredVia))
	}
	if rec.Reason != "" {
		attrs = append(attrs, slog.String("reason", rec.Reason))
	}
	if rec.HistoryIncluded > 0 || rec.HistoryBytes > 0 || rec.HistoryTruncated {
		attrs = append(attrs,
			slog.Int("history_included", rec.HistoryIncluded),
			slog.Int("history_bytes", rec.HistoryBytes),
			slog.Bool("history_truncated", rec.HistoryTruncated),
		)
	}
	if reqID := logging.RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, slog.String(logging.AttrRequestID, reqID))
	}
	s.log.LogAttrs(ctx, slog.LevelInfo, evType, attrs...)
}

// TemplateRefusalAuditRecord carries content-free metadata for a trigger fire
// refused during template compilation or rendering (Stage 2 design §5.2, §5.3).
// It carries only the slot name, placeholder path (when known), and closed
// refusal reason — never expanded event values or rendered text.
type TemplateRefusalAuditRecord struct {
	ProjectID string
	TriggerID string
	EventID   string
	FireID    string
	Slot      string
	Path      string
	Reason    string
}

// TemplateRefusalAuditSink records content-free trigger.fire.template_refused
// audit events.
type TemplateRefusalAuditSink interface {
	RecordTemplateRefusal(ctx context.Context, rec TemplateRefusalAuditRecord)
}

// RecordTemplateRefusal emits one content-free trigger.fire.template_refused
// audit record carrying slot, path, and reason without ever logging expanded
// values or rendered text.
func (s *SlogAuditSink) RecordTemplateRefusal(ctx context.Context, rec TemplateRefusalAuditRecord) {
	if s == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("event_type", AuditFireTemplateRefused),
		slog.String("project_id", rec.ProjectID),
		slog.String("trigger_id", rec.TriggerID),
		slog.String("event_id", rec.EventID),
		slog.String("fire_id", rec.FireID),
		slog.String("slot", rec.Slot),
		slog.String("path", rec.Path),
		slog.String("reason", rec.Reason),
	}
	if reqID := logging.RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, slog.String(logging.AttrRequestID, reqID))
	}
	s.log.LogAttrs(ctx, slog.LevelWarn, AuditFireTemplateRefused, attrs...)
}

// SimulateAuditRecord carries content-free metadata for a trigger.simulate
// dry-run evaluation (test-events-and-simulate-design §3.3). It records IDs
// and counts only; event payloads, attributes, subjects, and rendered values
// never reach audit logs.
type SimulateAuditRecord struct {
	ProjectID      string
	SourceKind     string
	SourceID       string
	EventID        string
	Synthetic      bool
	CandidateCount int
	MatchedCount   int
}

// SimulateAuditSink records content-free trigger.simulate audit events.
type SimulateAuditSink interface {
	RecordSimulate(ctx context.Context, rec SimulateAuditRecord)
}

// RecordSimulate emits one content-free trigger.simulate audit record carrying
// IDs and counts only.
func (s *SlogAuditSink) RecordSimulate(ctx context.Context, rec SimulateAuditRecord) {
	if s == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("event_type", AuditTriggerSimulate),
		slog.String("project_id", rec.ProjectID),
		slog.String("source_kind", rec.SourceKind),
		slog.String("source_id", rec.SourceID),
		slog.String("event_id", rec.EventID),
		slog.Bool("synthetic", rec.Synthetic),
		slog.Int("candidates", rec.CandidateCount),
		slog.Int("matched_count", rec.MatchedCount),
	}
	if reqID := logging.RequestIDFromContext(ctx); reqID != "" {
		attrs = append(attrs, slog.String(logging.AttrRequestID, reqID))
	}
	s.log.LogAttrs(ctx, slog.LevelInfo, AuditTriggerSimulate, attrs...)
}
