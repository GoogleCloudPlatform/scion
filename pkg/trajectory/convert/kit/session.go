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

package kit

import (
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

const (
	// MaxParseErrorFirstErrorRunes caps stats.parse_error.first_error per
	// contract-v3 §E.
	MaxParseErrorFirstErrorRunes = 256

	// IndexOnlyReasonMaxSessions is recorded in session_meta.stats when a
	// session exceeds MaxSessionsPerRun (contract-v3 §F).
	IndexOnlyReasonMaxSessions = "max_sessions_per_run_exceeded"
)

type statCounter struct {
	key string
	val int
}

// Session holds run-wide aggregated metadata and counters for a single
// session_id across all files and generations.
//
// Harness-specific integer counters are stored in a compact flat slice rather
// than a per-session map to keep per-session heap overhead low when a run
// touches many sessions.
type Session struct {
	SessionID             string
	NativeRelativePath    string
	IsSubagent            bool
	ParentSessionID       string
	SubagentID            string
	AgentVersion          string
	DefaultModel          string
	IndexOnly             bool
	StepsEmitted          int
	SuppressedSteps       int
	UsageEmitted          int
	ParseErrors           int
	FirstParseError       string
	DuplicateUsageSkipped int
	DegradedRecords       int
	extraStats            []statCounter
}

// isReservedStatKey reports whether key is managed directly by Session /
// BuildSessionMeta and must not be overwritten via AddStat.
func isReservedStatKey(key string) bool {
	switch key {
	case "steps_emitted",
		"usage_records_emitted",
		"duplicate_usage_skipped",
		"degraded_records",
		"parse_error",
		"index_only",
		"index_only_reason",
		"suppressed_steps":
		return true
	default:
		return false
	}
}

// AddStat adds delta to a harness-specific integer counter on this session.
// Reserved kit-managed stat keys (such as "parse_error" or "steps_emitted")
// and empty keys are ignored so callers cannot corrupt canonical stats shapes.
func (s *Session) AddStat(key string, delta int) {
	if s == nil || delta == 0 || key == "" || isReservedStatKey(key) {
		return
	}
	for i := range s.extraStats {
		if s.extraStats[i].key == key {
			s.extraStats[i].val += delta
			return
		}
	}
	s.extraStats = append(s.extraStats, statCounter{key: key, val: delta})
}

// Stat returns the current value of a harness-specific integer counter.
func (s *Session) Stat(key string) int {
	if s == nil {
		return 0
	}
	for i := range s.extraStats {
		if s.extraStats[i].key == key {
			return s.extraStats[i].val
		}
	}
	return 0
}

// RecordParseError increments ParseErrors and captures the first error message
// (truncated to <= 256 runes on emission per contract-v3 §E).
func (s *Session) RecordParseError(msg string) {
	if s == nil {
		return
	}
	s.ParseErrors++
	if s.FirstParseError == "" && msg != "" {
		s.FirstParseError = msg
	}
}

// MergeFrom folds counters and fallback metadata from src into s. Used when
// folding a pending pre-event file session into a bound run-wide session.
func (s *Session) MergeFrom(src *Session) {
	if s == nil || src == nil || s == src {
		return
	}
	s.StepsEmitted += src.StepsEmitted
	s.SuppressedSteps += src.SuppressedSteps
	s.UsageEmitted += src.UsageEmitted
	s.ParseErrors += src.ParseErrors
	if s.FirstParseError == "" && src.FirstParseError != "" {
		s.FirstParseError = src.FirstParseError
	}
	s.DuplicateUsageSkipped += src.DuplicateUsageSkipped
	s.DegradedRecords += src.DegradedRecords
	for _, sc := range src.extraStats {
		s.AddStat(sc.key, sc.val)
	}
	if s.AgentVersion == "" && src.AgentVersion != "" {
		s.AgentVersion = src.AgentVersion
	}
	if s.DefaultModel == "" && src.DefaultModel != "" {
		s.DefaultModel = src.DefaultModel
	}
}

// SessionTracker aggregates session metadata, counters, and monotonic ATIF
// step IDs across all files and generations of a single run.
//
// Invariants enforced by default (contract-v3 §F):
//   - Every session_id is capped at <= MaxSessionIDBytes (256 bytes) via
//     deterministic "h:<sha256-prefix>" hashing.
//   - Exactly ONE session_meta is produced per session_id per run, in
//     deterministic first-seen order, with stats aggregated across all files
//     and generations.
//   - Sessions beyond maxSessions (default DefaultMaxSessionsPerRun = 10,000)
//     are marked IndexOnly so ATIF steps are suppressed with a counted reason
//     while Tier A usage_records and session_meta still emit.
//   - NextStepID is strictly monotonic (1, 2, 3, ...) per session_id across
//     files and generations.
type SessionTracker struct {
	maxSessions          int // >0 caps sessions, <0 disables cap (UnlimitedSessions)
	maxSessionIDBytes    int
	allowLegacyHPrefix   bool
	explicitAgentVersion string
	order                []string
	sessions             map[string]*Session
	stepIDBySession      map[string]int
}

// NewSessionTracker creates a run-wide SessionTracker with contract-v3 §F
// defaults (MaxSessionIDBytes = 256; maxSessions == 0 defaults to
// DefaultMaxSessionsPerRun = 10,000; pass UnlimitedSessions to disable the cap).
func NewSessionTracker(maxSessions int, explicitAgentVersion string) *SessionTracker {
	return NewSessionTrackerWithLimits(maxSessions, MaxSessionIDBytes, explicitAgentVersion)
}

// NewSessionTrackerWithLimits creates a run-wide SessionTracker with explicit
// per-converter limits. New converters should use NewSessionTracker(0, ver)
// to inherit contract-v3 §F defaults.
//
//   - maxSessions == 0 defaults to DefaultMaxSessionsPerRun (10,000);
//     maxSessions < 0 (UnlimitedSessions) disables the per-run session cap.
//   - maxSessionIDBytes <= 0 defaults to MaxSessionIDBytes (256).
func NewSessionTrackerWithLimits(maxSessions, maxSessionIDBytes int, explicitAgentVersion string) *SessionTracker {
	if maxSessions == 0 {
		maxSessions = DefaultMaxSessionsPerRun
	}
	if maxSessionIDBytes <= 0 {
		maxSessionIDBytes = MaxSessionIDBytes
	}
	return &SessionTracker{
		maxSessions:          maxSessions,
		maxSessionIDBytes:    maxSessionIDBytes,
		explicitAgentVersion: explicitAgentVersion,
		sessions:             make(map[string]*Session),
		stepIDBySession:      make(map[string]int),
	}
}

// MaxSessionIDBytes returns the session_id byte cap enforced by this tracker.
func (t *SessionTracker) MaxSessionIDBytes() int {
	if t == nil || t.maxSessionIDBytes <= 0 {
		return MaxSessionIDBytes
	}
	return t.maxSessionIDBytes
}

// MaxSessionsPerRun returns the per-run session cap enforced by this tracker
// (negative means unlimited).
func (t *SessionTracker) MaxSessionsPerRun() int {
	if t == nil {
		return DefaultMaxSessionsPerRun
	}
	return t.maxSessions
}

// SetAllowLegacySessionIDPrefix controls whether literal "h:" session IDs are
// preserved without re-hashing (for legacy claude-1 byte-identity only). New
// converters must leave this false (default).
func (t *SessionTracker) SetAllowLegacySessionIDPrefix(allow bool) {
	if t != nil {
		t.allowLegacyHPrefix = allow
	}
}

// AllowLegacySessionIDPrefix reports whether literal "h:" session IDs are
// preserved without re-hashing.
func (t *SessionTracker) AllowLegacySessionIDPrefix() bool {
	if t == nil {
		return false
	}
	return t.allowLegacyHPrefix
}

func (t *SessionTracker) normalizeSID(sid string) string {
	return normalizeSessionID(sid, t.maxSessionIDBytes, t.allowLegacyHPrefix)
}

// NormalizeID normalizes a raw session ID using this tracker's configured
// limits and prefix policy without registering a session. Converters that
// defer Ensure (e.g. pending per-file sessions) can call NormalizeID once and
// pass the normalized ID to Ensure/Emit* consistently.
func (t *SessionTracker) NormalizeID(rawSID string) string {
	if t == nil {
		return NormalizeSessionID(rawSID, MaxSessionIDBytes)
	}
	return t.normalizeSID(rawSID)
}

func (t *SessionTracker) getNormalized(normSID string) *Session {
	if t == nil {
		return nil
	}
	return t.sessions[normSID]
}

// Ensure returns the existing Session for sid (after normalizing sid via
// normalizeSessionID) or creates and registers a new one in first-seen order.
func (t *SessionTracker) Ensure(sid, relPath string, isSub bool, parentSID, subID string) *Session {
	normSID := t.normalizeSID(sid)
	if existing, ok := t.sessions[normSID]; ok {
		return existing
	}
	indexOnly := t.maxSessions > 0 && len(t.sessions) >= t.maxSessions
	sess := &Session{
		SessionID:          normSID,
		NativeRelativePath: relPath,
		IsSubagent:         isSub,
		ParentSessionID:    parentSID,
		SubagentID:         subID,
		AgentVersion:       t.explicitAgentVersion,
		IndexOnly:          indexOnly,
	}
	t.sessions[normSID] = sess
	t.order = append(t.order, normSID)
	return sess
}

// Get returns the tracked Session for the normalized sessionID (as returned by
// Ensure / Session.SessionID), or nil if absent. It does not re-hash raw IDs
// so a raw "h:..." input can never collide with an already-hashed session.
func (t *SessionTracker) Get(sessionID string) *Session {
	if t == nil {
		return nil
	}
	return t.sessions[sessionID]
}

// IsIndexOnly reports whether the normalized sessionID was marked index-only
// due to exceeding maxSessions.
func (t *SessionTracker) IsIndexOnly(sessionID string) bool {
	if sess := t.Get(sessionID); sess != nil {
		return sess.IndexOnly
	}
	return false
}

// NextStepID allocates the next strictly increasing 1-based ATIF step_id for
// the normalized sessionID (as returned by Ensure / Session.SessionID) across
// all files and generations, incrementing StepsEmitted on the tracked session
// (unless it is index-only).
func (t *SessionTracker) NextStepID(sessionID string) int {
	t.stepIDBySession[sessionID]++
	if sess := t.sessions[sessionID]; sess != nil && !sess.IndexOnly {
		sess.StepsEmitted++
	}
	return t.stepIDBySession[sessionID]
}

// RecordParseError records a native parse error on the tracked session for sid.
func (t *SessionTracker) RecordParseError(sid, msg string) {
	if sess := t.Get(sid); sess != nil {
		sess.RecordParseError(msg)
	}
}

// RecordDegraded increments degraded_records on the tracked session for sid.
func (t *SessionTracker) RecordDegraded(sid string) {
	if sess := t.Get(sid); sess != nil {
		sess.DegradedRecords++
	}
}

// RecordDuplicateUsage increments duplicate_usage_skipped on the tracked
// session for sid.
func (t *SessionTracker) RecordDuplicateUsage(sid string) {
	if sess := t.Get(sid); sess != nil {
		sess.DuplicateUsageSkipped++
	}
}

// RecordUsageEmitted increments usage_records_emitted on the tracked session
// for sid.
func (t *SessionTracker) RecordUsageEmitted(sid string) {
	if sess := t.Get(sid); sess != nil {
		sess.UsageEmitted++
	}
}

// Order returns a copy of tracked session IDs in deterministic first-seen order.
func (t *SessionTracker) Order() []string {
	if t == nil {
		return nil
	}
	out := make([]string, len(t.order))
	copy(out, t.order)
	return out
}

// Sessions returns all tracked sessions in deterministic first-seen order.
func (t *SessionTracker) Sessions() []*Session {
	if t == nil {
		return nil
	}
	out := make([]*Session, 0, len(t.order))
	for _, sid := range t.order {
		if sess := t.sessions[sid]; sess != nil {
			out = append(out, sess)
		}
	}
	return out
}

// BuildSessionMeta constructs the canonical convert.SessionMeta for sess,
// populating stats.parse_error = {count, first_error <= 256 chars},
// degraded_records (when > 0), index_only metadata (when over session cap),
// and any defaultZeroStatKeys + ExtraStats counters.
func BuildSessionMeta(
	sess *Session,
	agentName string,
	parserVersion string,
	fallbackAgentVersion string,
	defaultZeroStatKeys []string,
) *convert.SessionMeta {
	ver := sess.AgentVersion
	if ver == "" {
		ver = fallbackAgentVersion
	}
	if ver == "" {
		ver = "unknown"
	}
	var modelPtr *string
	if sess.DefaultModel != "" {
		m := sess.DefaultModel
		modelPtr = &m
	}
	var parentPtr *string
	if sess.IsSubagent && sess.ParentSessionID != "" {
		p := sess.ParentSessionID
		parentPtr = &p
	}

	stats := map[string]any{
		"steps_emitted":           sess.StepsEmitted,
		"usage_records_emitted":   sess.UsageEmitted,
		"duplicate_usage_skipped": sess.DuplicateUsageSkipped,
	}
	for _, k := range defaultZeroStatKeys {
		stats[k] = sess.Stat(k)
	}
	for _, sc := range sess.extraStats {
		stats[sc.key] = sc.val
	}
	if sess.DegradedRecords > 0 {
		stats["degraded_records"] = sess.DegradedRecords
	}
	if sess.IndexOnly {
		stats["index_only"] = true
		stats["index_only_reason"] = IndexOnlyReasonMaxSessions
		if sess.SuppressedSteps > 0 {
			stats["suppressed_steps"] = sess.SuppressedSteps
		}
	}
	if sess.ParseErrors > 0 {
		stats["parse_error"] = map[string]any{
			"count":       sess.ParseErrors,
			"first_error": TruncateRunes(sess.FirstParseError, MaxParseErrorFirstErrorRunes),
		}
	}

	return &convert.SessionMeta{
		SessionID:          sess.SessionID,
		NativeRelativePath: sess.NativeRelativePath,
		Agent: atifv18.Agent{
			Name:      agentName,
			Version:   ver,
			ModelName: modelPtr,
			Extra: map[string]any{
				"scion": map[string]any{
					"parser_version": parserVersion,
				},
			},
		},
		IsSubagent:      sess.IsSubagent,
		ParentSessionID: parentPtr,
		Stats:           stats,
	}
}
