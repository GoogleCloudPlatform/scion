// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package voice

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// Routine reply grouping contract (#13035).
//
// A producer opts a reply into grouping explicitly, with typed metadata and a
// stable topic key. The Hub never trusts a client-supplied group key: it
// validates the opt-in against Hub-verified evidence and derives an opaque,
// bounded routine_group itself. Absent, malformed or conflicting evidence means
// no group, which means an individual card. Nothing here inspects message text,
// and proactive completions never opt in.

const (
	// routineGroupPrefix marks an opaque Hub-derived group value.
	routineGroupPrefix = "rg_"
	// MaxRoutineTopicLen bounds the producer topic key.
	MaxRoutineTopicLen = voiceproto.MaxIdentifierLen
	// minRoutineGroupSize is the number of distinct eligible replies at which
	// a group collapses.
	minRoutineGroupSize = 2
)

// RoutineProducerMeta is the typed, explicit opt-in a producer attaches to a
// routine progress update. The zero value is not routine.
type RoutineProducerMeta struct {
	// Routine must be true for the update to be considered. It is never
	// inferred.
	Routine bool
	// Topic is the producer's stable topic key. It never reaches a label.
	Topic string
}

// RoutineEvidence is what the Hub itself verified about the reply. Callers
// fill it from authorized state, never from client input.
type RoutineEvidence struct {
	OwnerID         string
	ProjectID       string
	SenderID        string
	RecipientID     string
	ParentRequestID string
	// Positive verification. Each flag must be set by the Hub after it actually
	// performed the check; the zero value (check not done) fails closed.
	//
	// ProducerVerified: the sender authenticated as SenderID and the opt-in
	// came from that producer.
	ProducerVerified bool
	// ParentVerified: the parent request was verified against authorized
	// history.
	ParentVerified bool
	// UrgencyChecked: urgency, action, input, warning and remainder evidence
	// was evaluated, so the veto fields below are known rather than defaulted.
	UrgencyChecked bool
	// SourceChecked: source-access and sensitivity were evaluated.
	SourceChecked bool

	// Vetoes. Any true value keeps the reply an individual card. They only
	// mean something when the matching *Checked flag is set.
	Urgent          bool
	ActionRequested bool
	InputRequested  bool
	Warning         bool
	Sensitive       bool
	SourceBearing   bool
	HasRemainder    bool
	// Proactive marks a proactive completion or digest item, which never opts
	// in.
	Proactive bool
	// Conflicting is true when evidence sources disagree.
	Conflicting bool
}

// DeriveRoutineGroup returns the opaque routine_group for a reply, or "" when
// the reply must stay an individual card.
func DeriveRoutineGroup(meta *RoutineProducerMeta, ev RoutineEvidence) string {
	if meta == nil || !meta.Routine || !validRoutineTopic(meta.Topic) {
		return ""
	}
	if ev.Urgent || ev.ActionRequested || ev.InputRequested || ev.Warning ||
		ev.Sensitive || ev.SourceBearing || ev.HasRemainder ||
		ev.Proactive || ev.Conflicting {
		return ""
	}
	if !ev.ProducerVerified || !ev.ParentVerified || !ev.UrgencyChecked || !ev.SourceChecked {
		return ""
	}
	fields := []string{ev.OwnerID, ev.ProjectID, ev.SenderID, ev.RecipientID, ev.ParentRequestID, meta.Topic}
	for _, f := range fields[:5] {
		if !validRoutineID(f) {
			return ""
		}
	}
	h := sha256.New()
	var n [4]byte
	for _, f := range fields {
		binary.BigEndian.PutUint32(n[:], uint32(len(f)))
		h.Write(n[:])
		h.Write([]byte(f))
	}
	return routineGroupPrefix + hex.EncodeToString(h.Sum(nil)[:16])
}

// ValidRoutineGroup reports whether s is a well-formed opaque group value.
func ValidRoutineGroup(s string) bool {
	if len(s) != len(routineGroupPrefix)+32 || !strings.HasPrefix(s, routineGroupPrefix) {
		return false
	}
	for _, c := range s[len(routineGroupPrefix):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validRoutineID(s string) bool {
	return s != "" && len(s) <= voiceproto.MaxIdentifierLen && utf8.ValidString(s) && strings.TrimSpace(s) == s
}

func validRoutineTopic(s string) bool {
	return len(s) <= MaxRoutineTopicLen && validRoutineID(s)
}

// RoutineReplyItem is one reply revision as the projection sees it.
type RoutineReplyItem struct {
	ReplyID  string
	Revision int64
	// RoutineGroup is the Hub-derived value, "" when absent.
	RoutineGroup string
	ParentID     string
	State        voiceproto.CardPlaybackState
	At           time.Time
	// Withdrawn is true after dismissal or revocation.
	Withdrawn bool
}

// RoutineParentItem is an accepted request receipt.
type RoutineParentItem struct {
	ID      string
	Warning bool
}

// RoutineEntryKind distinguishes presentation entries.
type RoutineEntryKind string

const (
	RoutineEntryIndividual RoutineEntryKind = "individual"
	RoutineEntryGroup      RoutineEntryKind = "group"
)

// RoutineEntry is one History presentation entry.
type RoutineEntry struct {
	Kind RoutineEntryKind
	// Group is set for group entries only.
	Group string
	// ReplyIDs are chronological (oldest first).
	ReplyIDs []string
	Newest   time.Time
}

// RoutineParentPresentation describes how a parent receipt is shown.
type RoutineParentPresentation struct {
	ParentID string
	// ReceiptShown is always one: the receipt is visible exactly once and is
	// never counted as an update.
	ReceiptShown int
	// Heading is true when the receipt is the request heading over groups.
	Heading bool
	// Expanded is true when a parent warning keeps the request expanded.
	Expanded bool
}

// RoutineProjection is the result of ProjectRoutine.
type RoutineProjection struct {
	// Entries are sorted newest member first.
	Entries []RoutineEntry
	Parents []RoutineParentPresentation
}

// routineSnapshotKey is the comparable identity of a reply snapshot used to
// tell an exact replay from conflicting evidence at the same revision.
type routineSnapshotKey struct {
	group, parent string
	state         voiceproto.CardPlaybackState
	at            int64
	withdrawn     bool
}

func routineKey(r RoutineReplyItem) routineSnapshotKey {
	return routineSnapshotKey{r.RoutineGroup, r.ParentID, r.State, r.At.UnixNano(), r.Withdrawn}
}

type routineResolved struct {
	RoutineReplyItem
	// conflict is true when equal-revision snapshots disagree. The item stays
	// individual and never collapses.
	conflict bool
	// tied holds every non-superseded (equal latest revision) snapshot, so
	// conflicting associations are seen regardless of arrival order.
	tied []RoutineReplyItem
}

// ProjectRoutine groups replies. It is pure and session-local: it takes only
// already-authorized items, reads no clock and fetches nothing, so quiet hours,
// return and hydration cannot change which items collapse.
func ProjectRoutine(parents []RoutineParentItem, replies []RoutineReplyItem) RoutineProjection {
	// Parents: each valid ID once, in first-seen order; a warning in any
	// snapshot wins regardless of order.
	parentWarn := map[string]bool{}
	var parentOrder []string
	for _, p := range parents {
		if !validRoutineID(p.ID) {
			continue
		}
		if _, seen := parentWarn[p.ID]; !seen {
			parentOrder = append(parentOrder, p.ID)
		}
		parentWarn[p.ID] = parentWarn[p.ID] || p.Warning
	}

	// Replies: latest revision per valid ID. Exact replays collapse to one;
	// disagreeing equal-revision snapshots mark a conflict; withdrawal in any
	// snapshot excludes the item. Replies without a valid ID cannot be
	// counted as distinct updates, so each stays its own individual entry.
	byID := map[string][]RoutineReplyItem{}
	var idOrder []string
	var invalid []RoutineReplyItem
	for _, r := range replies {
		if !validRoutineID(r.ReplyID) {
			invalid = append(invalid, r)
			continue
		}
		if _, seen := byID[r.ReplyID]; !seen {
			idOrder = append(idOrder, r.ReplyID)
		}
		byID[r.ReplyID] = append(byID[r.ReplyID], r)
	}
	var live []routineResolved
	for _, id := range idOrder {
		snaps := byID[id]
		withdrawn := false
		top := snaps[0]
		for _, s := range snaps {
			withdrawn = withdrawn || s.Withdrawn
			if s.Revision > top.Revision {
				top = s
			}
		}
		if withdrawn {
			continue
		}
		res := routineResolved{RoutineReplyItem: top}
		for _, s := range snaps {
			if s.Revision == top.Revision {
				res.tied = append(res.tied, s)
				if routineKey(s) != routineKey(top) {
					res.conflict = true
				}
			}
		}
		live = append(live, res)
	}
	for _, r := range invalid {
		if !r.Withdrawn {
			live = append(live, routineResolved{RoutineReplyItem: r, conflict: true})
		}
	}
	slices.SortStableFunc(live, func(a, b routineResolved) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		return strings.Compare(a.ReplyID, b.ReplyID)
	})

	// A marker bound to more than one parent is a conflicting association:
	// none of its replies may collapse.
	markerParents := map[string]map[string]bool{}
	for _, r := range live {
		tied := r.tied
		if len(tied) == 0 {
			tied = []RoutineReplyItem{r.RoutineReplyItem}
		}
		for _, t := range tied {
			if markerParents[t.RoutineGroup] == nil {
				markerParents[t.RoutineGroup] = map[string]bool{}
			}
			markerParents[t.RoutineGroup][t.ParentID] = true
		}
	}

	buckets := map[string][]RoutineReplyItem{}
	var bucketOrder []string
	var individual []RoutineReplyItem
	for _, r := range live {
		warn, parentKnown := parentWarn[r.ParentID]
		if !r.conflict && r.State == voiceproto.CardPlaybackCompleted && ValidRoutineGroup(r.RoutineGroup) &&
			parentKnown && !warn && len(markerParents[r.RoutineGroup]) == 1 {
			if _, seen := buckets[r.RoutineGroup]; !seen {
				bucketOrder = append(bucketOrder, r.RoutineGroup)
			}
			buckets[r.RoutineGroup] = append(buckets[r.RoutineGroup], r.RoutineReplyItem)
			continue
		}
		individual = append(individual, r.RoutineReplyItem)
	}

	grouped := map[string]bool{} // reply ID -> collapsed
	var entries []RoutineEntry
	for _, g := range bucketOrder {
		members := buckets[g]
		if len(members) < minRoutineGroupSize {
			individual = append(individual, members...)
			continue
		}
		e := RoutineEntry{Kind: RoutineEntryGroup, Group: g}
		for _, m := range members {
			e.ReplyIDs = append(e.ReplyIDs, m.ReplyID)
			e.Newest = m.At // members are chronological
			grouped[m.ReplyID] = true
		}
		entries = append(entries, e)
	}
	for _, r := range individual {
		entries = append(entries, RoutineEntry{Kind: RoutineEntryIndividual, ReplyIDs: []string{r.ReplyID}, Newest: r.At})
	}
	slices.SortStableFunc(entries, func(a, b RoutineEntry) int {
		if c := b.Newest.Compare(a.Newest); c != 0 {
			return c
		}
		return strings.Compare(a.ReplyIDs[0], b.ReplyIDs[0])
	})

	// Parent presentation: one receipt each, heading only when every child is
	// grouped.
	var out []RoutineParentPresentation
	for _, id := range parentOrder {
		total, groupedN := 0, 0
		for _, r := range live {
			if r.ParentID == id {
				total++
				if grouped[r.ReplyID] {
					groupedN++
				}
			}
		}
		warn := parentWarn[id]
		out = append(out, RoutineParentPresentation{
			ParentID:     id,
			ReceiptShown: 1,
			Heading:      !warn && total > 0 && total == groupedN,
			Expanded:     warn,
		})
	}
	return RoutineProjection{Entries: entries, Parents: out}
}
