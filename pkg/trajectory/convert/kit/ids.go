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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultMaxIdentifierBytes bounds free-form identifier strings ingested
	// from native transcripts (model, message ID, request ID, UUID, tool names,
	// tool call IDs, version, speed, service_tier, etc.). Even under worst-case
	// 6x JSON escaping, 256 bytes encodes to <= 1.5 KiB.
	DefaultMaxIdentifierBytes = 256

	// MaxSessionIDBytes caps session_id length per contract-v3 §F. Longer
	// values are deterministically hashed to "h:<32-hex-sha256-prefix>".
	MaxSessionIDBytes = 256

	// DefaultMaxSessionsPerRun caps full ATIF-emitting sessions per run per
	// contract-v3 §F. Extra sessions degrade to index-only with a counted reason.
	DefaultMaxSessionsPerRun = 10_000

	// UnlimitedSessions disables the per-run session cap when passed as
	// maxSessions to NewSessionTrackerWithLimits or Config.MaxSessionsPerRun.
	// Intended only for legacy converters (such as claude-1) that must preserve
	// pre-existing byte-identical output; new converters should leave
	// MaxSessionsPerRun unset (0) to inherit DefaultMaxSessionsPerRun.
	UnlimitedSessions = -1

	// DefaultUnknownSessionID is the sentinel session_id substituted when a
	// native transcript provides an empty session_id, ensuring all three record
	// types (atif_step, usage_record, session_meta) and SessionTracker always
	// resolve to the same valid non-empty key.
	DefaultUnknownSessionID = "unknown"
)

// SHA256Hex16 returns the lowercase hex encoding of the first 16 bytes
// (128 bits, 32 hex chars) of SHA-256(s).
func SHA256Hex16(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// HashKey16 returns the first 16 bytes of SHA-256(s) as a fixed-size map key.
func HashKey16(s string) [16]byte {
	sum := sha256.Sum256([]byte(s))
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

// sanitizeUTF8 replaces each invalid UTF-8 byte with U+FFFD, matching Go's
// encoding/json marshal/unmarshal wire semantics byte-for-byte (unlike
// strings.ToValidUTF8, which collapses contiguous invalid-byte runs into a
// single U+FFFD). Zero allocations when s is already valid UTF-8.
func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// CapIdentifier bounds an ingested identifier string to maxBytes. If
// len(s) <= maxBytes it is returned as-is; otherwise it is replaced with a
// deterministic hash stand-in ("h:<32-hex-chars>") so uniqueness and
// determinism survive while bounding encoded line size.
func CapIdentifier(s string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxIdentifierBytes
	}
	if len(s) <= maxBytes {
		return s
	}
	return "h:" + SHA256Hex16(s)
}

// normalizeSessionID is the internal single implementation of session_id
// normalization used across SessionTracker and Emitter:
//  1. Normalizes invalid UTF-8 to U+FFFD (matching JSON wire form).
//  2. Maps "" to DefaultUnknownSessionID ("unknown").
//  3. When !allowLegacyHPrefix, hashes inputs that already start with "h:" so
//     attacker-controlled literal "h:<sha(L)>" IDs cannot collide with hashed
//     oversized IDs.
//  4. Caps values longer than maxBytes to "h:<32-hex-sha256>".
func normalizeSessionID(s string, maxBytes int, allowLegacyHPrefix bool) string {
	s = sanitizeUTF8(s)
	if s == "" {
		return DefaultUnknownSessionID
	}
	if maxBytes <= 0 {
		maxBytes = MaxSessionIDBytes
	}
	if !allowLegacyHPrefix && strings.HasPrefix(s, "h:") {
		return "h:" + SHA256Hex16(s)
	}
	if len(s) <= maxBytes {
		return s
	}
	return "h:" + SHA256Hex16(s)
}

// NormalizeSessionID normalizes a session_id in one place for all record types
// (atif_step, usage_record, session_meta) and SessionTracker: invalid UTF-8 is
// sanitized to U+FFFD, empty maps to DefaultUnknownSessionID ("unknown"),
// literal "h:" prefixes are hashed to prevent hash-form collisions, and values
// exceeding maxBytes are deterministically hashed to "h:<32-hex-chars>".
func NormalizeSessionID(s string, maxBytes int) string {
	return normalizeSessionID(s, maxBytes, false)
}

// CapSessionID enforces contract-v3 §F's 256-byte cap and non-empty invariant
// on session_id via NormalizeSessionID(s, MaxSessionIDBytes).
func CapSessionID(s string) string {
	return NormalizeSessionID(s, MaxSessionIDBytes)
}

// EscapeDedupePart escapes '%' as "%25" and ':' as "%3A" so colon-separated
// dedupe_key components are injective and no raw identifier containing ":" or
// ":iter:" can collide across fields.
func EscapeDedupePart(s string) string {
	if !strings.ContainsAny(s, "%:") {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '%':
			sb.WriteString("%25")
		case ':':
			sb.WriteString("%3A")
		default:
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}

// BuildDedupeKey constructs an injective, deterministic dedupe_key of the form
// "<harness>:<esc(parts[0])>:<esc(parts[1])>:..." using EscapeDedupePart on
// each component.
func BuildDedupeKey(harness string, parts ...string) string {
	var sb strings.Builder
	total := len(harness) + len(parts)
	for _, p := range parts {
		total += len(p)
	}
	sb.Grow(total)
	sb.WriteString(harness)
	for _, p := range parts {
		sb.WriteByte(':')
		sb.WriteString(EscapeDedupePart(p))
	}
	return sb.String()
}

// BuildDedupeKeyLengthPrefixed constructs an injective, deterministic
// dedupe_key of the form "<harness>:<len0>/<p0>:<len1>/<p1>..." where each
// component is prefixed with its decimal byte length. Use this when raw
// components contain arbitrary punctuation and escaping is undesirable.
func BuildDedupeKeyLengthPrefixed(harness string, parts ...string) string {
	var sb strings.Builder
	total := len(harness) + len(parts)*4
	for _, p := range parts {
		total += len(p)
	}
	sb.Grow(total)
	sb.WriteString(harness)
	for _, p := range parts {
		sb.WriteByte(':')
		sb.WriteString(strconv.Itoa(len(p)))
		sb.WriteByte('/')
		sb.WriteString(p)
	}
	return sb.String()
}

// DedupeGuard enforces run-wide dedupe_key uniqueness across all files and
// generations.
//
// Memory cost is O(requests) using fixed 16-byte SHA-256 prefix keys
// (map[[16]byte]struct{}): ~32 B/request steady-state map overhead (~59 B/req
// peak with table growth), projecting to < 100 MiB at the 2 GiB raw cap.
type DedupeGuard struct {
	seen map[[16]byte]struct{}
}

// NewDedupeGuard creates an empty run-wide dedupe_key guard.
func NewDedupeGuard() *DedupeGuard {
	return &DedupeGuard{
		seen: make(map[[16]byte]struct{}),
	}
}

// HasHash reports whether the precomputed 16-byte key hash has already been
// marked in this run.
func (g *DedupeGuard) HasHash(kh [16]byte) bool {
	if g == nil {
		return false
	}
	_, ok := g.seen[kh]
	return ok
}

// CheckAndMarkHash marks the precomputed 16-byte key hash if absent (returning
// true) or returns false if it was already marked.
func (g *DedupeGuard) CheckAndMarkHash(kh [16]byte) bool {
	if g == nil {
		return true
	}
	if _, dup := g.seen[kh]; dup {
		return false
	}
	g.seen[kh] = struct{}{}
	return true
}

// Has reports whether key (after UTF-8 wire normalization) has already been
// marked in this run.
func (g *DedupeGuard) Has(key string) bool {
	return g.HasHash(HashKey16(sanitizeUTF8(key)))
}

// CheckAndMark checks whether key (after UTF-8 wire normalization) has already
// been seen. If it has NOT been seen, it marks key and returns true. If it is
// a duplicate, it returns false.
func (g *DedupeGuard) CheckAndMark(key string) bool {
	return g.CheckAndMarkHash(HashKey16(sanitizeUTF8(key)))
}

// AllocateUnique returns base if it has not yet been seen, or appends ":1",
// ":2", ... until an unused key is found, marking and returning it. Used when
// degrading an invalid or oversized dedupe_key so degraded rows remain unique.
func (g *DedupeGuard) AllocateUnique(base string) string {
	if g == nil {
		return base
	}
	for seq := 0; ; seq++ {
		k := base
		if seq > 0 {
			k = fmt.Sprintf("%s:%d", base, seq)
		}
		if g.CheckAndMark(k) {
			return k
		}
	}
}

// Len returns the number of unique keys recorded in this run.
func (g *DedupeGuard) Len() int {
	if g == nil {
		return 0
	}
	return len(g.seen)
}

// BoundedSet is a fixed-capacity FIFO string set with O(1) lookup and O(1)
// eviction so per-file dedupe tracking (such as event UUIDs or completed tool
// call IDs) uses strictly bounded O(1) memory regardless of transcript length.
type BoundedSet struct {
	cap   int
	ring  []string
	head  int
	count int
	items map[string]struct{}
}

// NewBoundedSet creates a BoundedSet holding at most capacity distinct strings.
// If capacity <= 0, capacity defaults to 1.
func NewBoundedSet(capacity int) *BoundedSet {
	if capacity <= 0 {
		capacity = 1
	}
	return &BoundedSet{
		cap:   capacity,
		ring:  make([]string, capacity),
		items: make(map[string]struct{}, capacity),
	}
}

// Has reports whether v is currently in the set.
func (s *BoundedSet) Has(v string) bool {
	if s == nil {
		return false
	}
	_, ok := s.items[v]
	return ok
}

// Add inserts v into the set, evicting the oldest entry if at capacity.
func (s *BoundedSet) Add(v string) {
	if s == nil {
		return
	}
	if _, ok := s.items[v]; ok {
		return
	}
	if s.count == s.cap {
		delete(s.items, s.ring[s.head])
	} else {
		s.count++
	}
	s.ring[s.head] = v
	s.head = (s.head + 1) % s.cap
	s.items[v] = struct{}{}
}
