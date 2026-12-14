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

package messaging

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// ---------------------------------------------------------------------------
// Divergence logging (Phase 5 gate for S4 read-switch)
// ---------------------------------------------------------------------------

// DivergenceEntry records a comparison between old-model routing (thread_id,
// sender/recipient pairs) and new-model routing (conversation_id resolved via
// UpsertConversationByExternalRef).
type DivergenceEntry struct {
	MessageID  string `json:"message_id"`
	OldRouting string `json:"old_routing"`        // e.g. "thread:dm:abc123" or "sender:X->recipient:Y"
	NewRouting string `json:"new_routing"`        // e.g. "conv:uuid-of-conversation"
	Match      bool   `json:"match"`              // true when old and new agree
	Reason     string `json:"reason"`             // human-readable explanation
	Fallback   bool   `json:"fallback,omitempty"` // true when this is a fallback (e.g. conv-lookup-failed)
}

// DivergenceCounter tracks the total number of divergence entries logged,
// partitioned into matches and mismatches. Safe for concurrent use.
type DivergenceCounter struct {
	matches    atomic.Int64
	mismatches atomic.Int64
	fallbacks  atomic.Int64

	// DEF-138: explicit routing events — messages whose ConversationID was
	// supplied by the caller and authorized by P-2.  These bypass
	// ComputeDivergenceMatch entirely because there is no old-model routing
	// key to compare against (the conversation was named, not derived).
	explicitRoutes atomic.Int64

	// DEF-141: derived routing events — messages whose ConversationID was
	// derived by the hub from message fields (DeriveConversationKey) and
	// propagated onto StructuredMessage by P-3. These are NOT caller
	// assertions and must not be counted as explicit routes.
	derivedRoutes atomic.Int64
}

// Inc increments the appropriate counter.
func (c *DivergenceCounter) Inc(match bool) {
	if match {
		c.matches.Add(1)
	} else {
		c.mismatches.Add(1)
	}
}

// Matches returns the total number of matching entries logged.
func (c *DivergenceCounter) Matches() int64 { return c.matches.Load() }

// Mismatches returns the total number of mismatching entries logged.
func (c *DivergenceCounter) Mismatches() int64 { return c.mismatches.Load() }

// Total returns the total number of divergence entries logged.
func (c *DivergenceCounter) Total() int64 { return c.matches.Load() + c.mismatches.Load() }

// IncFallback increments the fallback counter.
// A fallback occurs when the read-switch flag is ON but conversation
// resolution returns nil, causing the code to fall back to the old read path.
func (c *DivergenceCounter) IncFallback() { c.fallbacks.Add(1) }

// Fallbacks returns the total number of read-path fallbacks recorded.
func (c *DivergenceCounter) Fallbacks() int64 { return c.fallbacks.Load() }

// IncExplicitRouting increments the explicit-routing counter.
// An explicit route is a message whose ConversationID was supplied by the
// caller and authorized by P-2 — no derivation or old-model comparison
// was performed.
func (c *DivergenceCounter) IncExplicitRouting() { c.explicitRoutes.Add(1) }

// ExplicitRoutes returns the total number of explicitly-routed messages.
func (c *DivergenceCounter) ExplicitRoutes() int64 { return c.explicitRoutes.Load() }

// IncDerivedRouting increments the derived-routing counter.
// A derived route is a message whose ConversationID was derived by the hub
// from message fields and propagated onto StructuredMessage — the caller
// did not assert a conversation identity.
func (c *DivergenceCounter) IncDerivedRouting() { c.derivedRoutes.Add(1) }

// DerivedRoutes returns the total number of derived-routed messages.
func (c *DivergenceCounter) DerivedRoutes() int64 { return c.derivedRoutes.Load() }

// DivergenceMetrics is the package-level counter for divergence events.
// Exported so that metrics collectors can read it.
var DivergenceMetrics = &DivergenceCounter{}

// ---------------------------------------------------------------------------
// DEF-127: DM-absent-on-read tracking
// ---------------------------------------------------------------------------

// DMAbsentCounter counts read-path requests that found no conversation row
// for a DM key. These are normal first-use states, not defects, but the
// counter preserves the observability that the former 409 provided. Each
// site that returns empty-200 for an absent DM increments this counter so
// that drift (if it happens) is still visible in metrics.
type DMAbsentCounter struct {
	count atomic.Int64
}

// Inc records one DM-absent-on-read event.
func (c *DMAbsentCounter) Inc() { c.count.Add(1) }

// Count returns the total DM-absent events recorded.
func (c *DMAbsentCounter) Count() int64 { return c.count.Load() }

// DMAbsentMetrics is the package-level counter for DM-absent-on-read events.
var DMAbsentMetrics = &DMAbsentCounter{}

// ---------------------------------------------------------------------------
// Write-denial tracking (G2 — write-path enforcement)
// ---------------------------------------------------------------------------

// WriteDenialCounter tracks write-path conversation resolution denials,
// partitioned by denial site. Safe for concurrent use.
type WriteDenialCounter struct {
	counts sync.Map // site string → *atomic.Int64
}

// Inc increments the counter for the given site.
func (c *WriteDenialCounter) Inc(site string) {
	v, _ := c.counts.LoadOrStore(site, &atomic.Int64{})
	v.(*atomic.Int64).Add(1)
}

// Get returns the count for a given site.
func (c *WriteDenialCounter) Get(site string) int64 {
	v, ok := c.counts.Load(site)
	if !ok {
		return 0
	}
	return v.(*atomic.Int64).Load()
}

// Total returns the sum of all denial counts across all sites.
func (c *WriteDenialCounter) Total() int64 {
	var total int64
	c.counts.Range(func(_, v any) bool {
		total += v.(*atomic.Int64).Load()
		return true
	})
	return total
}

// Sites returns a snapshot of all site names and their counts.
func (c *WriteDenialCounter) Sites() map[string]int64 {
	result := make(map[string]int64)
	c.counts.Range(func(k, v any) bool {
		result[k.(string)] = v.(*atomic.Int64).Load()
		return true
	})
	return result
}

// WriteDenialMetrics is the package-level counter for write-path denials.
// Exported so that metrics collectors can read it. Separate from
// DivergenceMetrics: divergence measures read-path coverage,
// write denials measure G2 enforcement.
var WriteDenialMetrics = &WriteDenialCounter{}

// LogDivergence logs a DivergenceEntry to the provided logger and increments
// the global divergence counter. Fallback entries increment only the fallback
// counter; all others increment matches or mismatches. Matching entries are
// logged at INFO; mismatches and fallbacks are logged at WARN for easy grep.
func LogDivergence(log *slog.Logger, entry DivergenceEntry) {
	if entry.Fallback {
		DivergenceMetrics.IncFallback()
	} else {
		DivergenceMetrics.Inc(entry.Match)
	}

	attrs := []any{
		"message_id", entry.MessageID,
		"old_routing", entry.OldRouting,
		"new_routing", entry.NewRouting,
		"match", entry.Match,
		"divergence_count", DivergenceMetrics.Total(),
	}
	if entry.Reason != "" {
		attrs = append(attrs, "reason", entry.Reason)
	}

	if entry.Fallback {
		log.Warn("conversation routing check: fallback", attrs...)
	} else if entry.Match {
		log.Info("conversation routing check: match", attrs...)
	} else {
		log.Warn("conversation routing check: DIVERGENCE", attrs...)
	}
}

// LogExplicitRouting records that a message was routed via an explicit,
// caller-supplied ConversationID that was authorized by the upstream handler
// (DEF-138 P-2). No ComputeDivergenceMatch comparison is performed because
// there is no old-model routing key to compare against — the conversation
// identity was asserted, not derived.
//
// This replaces the former code path that built a minimal ConversationResult
// with an empty ExternalRef and fed it to ComputeDivergenceMatch, which
// produced a false routing-type-mismatch on every correctly-routed message.
func LogExplicitRouting(log *slog.Logger, messageID, convID string) {
	DivergenceMetrics.IncExplicitRouting()
	log.Info("conversation routing check: explicit-routing",
		"message_id", messageID,
		"conversation_id", convID,
		"explicit_route_count", DivergenceMetrics.ExplicitRoutes(),
	)
}

// LogDerivedRouting records that a message was routed via a hub-derived
// ConversationID — the caller sent no conversation_id in the request, and
// the hub derived one from message fields (DeriveConversationKey) and
// propagated it onto StructuredMessage via P-3. No ComputeDivergenceMatch
// comparison is performed because the comparison would be tautological:
// both sides would be derived from the same input fields in the same request
// (DEF-139, [^72]/[^73]).
func LogDerivedRouting(log *slog.Logger, messageID, convID string) {
	DivergenceMetrics.IncDerivedRouting()
	log.Info("conversation routing check: derived-routing",
		"message_id", messageID,
		"conversation_id", convID,
		"derived_route_count", DivergenceMetrics.DerivedRoutes(),
	)
}

// NewRoutingStr formats a conversation ID for the divergence log's NewRouting
// field. Returns "conv:{id}" when convID is non-empty, "none" otherwise.
func NewRoutingStr(convID string) string {
	if convID == "" {
		return "none"
	}
	return "conv:" + convID
}

// ComputeDivergenceMatch compares old-model routing keys against the
// external_ref of the conversation the new model resolved. CAVEAT: both
// sides are derived from the same input fields within the same request —
// oldRouting is built from the message's sender/recipient/thread_id, and
// actualExternalRef is the external_ref that the resolver just upserted
// from those same fields. The comparison therefore cannot disagree under
// normal conditions and its "match" verdicts carry no independent signal.
//
// The one residual path to a genuine mismatch is when
// ResolveOrCreateThreadConversation with WithTopicLookup remaps a thread
// onto a pre-existing conversation whose external_ref differs from what
// the thread_id alone would produce.
//
// Parameters:
//   - oldRouting: the old-model routing key (from OldRoutingFromMessage)
//   - actualExternalRef: the external_ref read from the DB via ConversationResult
//   - convID: the conversation ID resolved by the new model (empty if resolution failed)
func ComputeDivergenceMatch(oldRouting, actualExternalRef, convID string) (match bool, reason string) {
	// New model failed
	if convID == "" {
		return false, "no-new-routing"
	}
	// Old model has no routing
	if oldRouting == "" {
		return false, "unknown/no-old-routing"
	}

	// DM comparison: old="sender-recipient:{sortedID}:{sortedID}",
	// new="dm:{kind}:{id}:{kind}:{id}" (kind-prefixed canonical key from
	// DMConversationKey). Extract the raw IDs from the kind-prefixed key
	// and sort them to compare against the old model's raw sorted pair.
	//
	// Case (c) ruling: a DM that carries a thread_id enters the thread
	// branch above via OldRoutingFromMessage, producing "thread:{threadID}".
	// The new model routes it by DM key, so it hits the routing-type-mismatch
	// fallback. This is the correct signal — the old model really did route
	// those by thread while the new model routes by DM key.
	//
	// Case (d) note: non-canonical raw IDs (e.g. uppercase UUIDs) in the old
	// routing will not match canonical IDs in the new key. Treated as latent;
	// not observed in production.
	if strings.HasPrefix(oldRouting, "sender-recipient:") && strings.HasPrefix(actualExternalRef, "dm:") {
		oldPair := strings.TrimPrefix(oldRouting, "sender-recipient:")
		// New format: "dm:kindA:idA:kindB:idB" → extract raw IDs, sort, join.
		newPair := strings.TrimPrefix(actualExternalRef, "dm:")
		if parts := strings.Split(actualExternalRef, ":"); len(parts) == 5 && parts[0] == "dm" {
			pair := []string{parts[2], parts[4]}
			sort.Strings(pair)
			newPair = strings.Join(pair, ":")
		}
		if oldPair == newPair {
			return true, "dm-routing-agreement"
		}
		return false, fmt.Sprintf("dm-routing-mismatch: old=%s new=%s", oldPair, newPair)
	}

	// Thread comparison: old="thread:{threadID}", new="thread:{projectID}:{threadID}"
	if strings.HasPrefix(oldRouting, "thread:") && strings.HasPrefix(actualExternalRef, "thread:") {
		oldThreadID := strings.TrimPrefix(oldRouting, "thread:")
		// New format is "thread:{projectID}:{threadID}" — extract the threadID part
		newAfterPrefix := strings.TrimPrefix(actualExternalRef, "thread:")
		// Split on first ":" to separate projectID from threadID
		if idx := strings.Index(newAfterPrefix, ":"); idx >= 0 {
			newThreadID := newAfterPrefix[idx+1:]
			if oldThreadID == newThreadID {
				return true, "thread-routing-agreement"
			}
			return false, fmt.Sprintf("thread-routing-mismatch: old=%s new=%s", oldThreadID, newThreadID)
		}
		// Unexpected format — no projectID separator
		return false, fmt.Sprintf("thread-format-unexpected: %s", actualExternalRef)
	}

	// Routing type mismatch (e.g., old says DM but new resolved a thread, or vice versa)
	return false, fmt.Sprintf("routing-type-mismatch: old=%s new=%s", oldRouting, actualExternalRef)
}

// OldRoutingFromMessage builds the old-model routing key from a message's
// sender/recipient pair and optional thread_id.
func OldRoutingFromMessage(senderID, recipientID, threadID string) string {
	if threadID != "" {
		return "thread:" + threadID
	}
	parts := []string{senderID, recipientID}
	sort.Strings(parts)
	return fmt.Sprintf("sender-recipient:%s", strings.Join(parts, ":"))
}
