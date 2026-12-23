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

// Package memory defines pure leaf domain types, deterministic token bounds,
// shared system-instruction formatting, and the provider context-refresh seam
// for Voice Mode sparse long-term user memory (ptone/scion#12551).
//
// This package has zero Hub or store dependencies so pkg/voiceproto, provider
// adapters (gemini, openai), and pkg/hub/voice can share one contract cleanly.
package memory

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultMaxSavedEntries is the default per-owner saved entry cap.
	DefaultMaxSavedEntries = 20
	// DefaultMaxStartupEntries is the default startup hydration entry cap.
	DefaultMaxStartupEntries = 5
	// DefaultMaxStartupTokens is the default startup hydration token budget.
	DefaultMaxStartupTokens = 600
	// DefaultHydrationTimeout bounds session-start memory hydration so slow
	// storage degrades cleanly to a memory-free session.
	DefaultHydrationTimeout = 500 * time.Millisecond
	// HeaderFramingTokens accounts for the fixed UserMemory system-instruction
	// header framing within MaxStartupTokens.
	HeaderFramingTokens = 40
)

// MemoryState classifies the active personal memory state for a Voice session.
type MemoryState string

const (
	StateActive       MemoryState = "active"
	StatePaused       MemoryState = "paused"
	StateEmpty        MemoryState = "empty"
	StateDegradedSlow MemoryState = "degraded_slow"
	StateUnavailable  MemoryState = "unavailable"
)

// Valid reports whether s is a supported MemoryState.
func (s MemoryState) Valid() bool {
	switch s {
	case StateActive, StatePaused, StateEmpty, StateDegradedSlow, StateUnavailable:
		return true
	default:
		return false
	}
}

// MemoryConfig holds configurable startup hydration and cap defaults.
type MemoryConfig struct {
	MaxSavedEntries   int
	MaxStartupEntries int
	MaxStartupTokens  int
	HydrationTimeout  time.Duration
}

// DefaultConfig returns the starting default bounds for Voice memory hydration.
func DefaultConfig() MemoryConfig {
	return MemoryConfig{
		MaxSavedEntries:   DefaultMaxSavedEntries,
		MaxStartupEntries: DefaultMaxStartupEntries,
		MaxStartupTokens:  DefaultMaxStartupTokens,
		HydrationTimeout:  DefaultHydrationTimeout,
	}
}

// WithDefaults fills zero/negative fields from DefaultConfig().
func (c MemoryConfig) WithDefaults() MemoryConfig {
	d := DefaultConfig()
	if c.MaxSavedEntries <= 0 {
		c.MaxSavedEntries = d.MaxSavedEntries
	}
	if c.MaxStartupEntries <= 0 {
		c.MaxStartupEntries = d.MaxStartupEntries
	}
	if c.MaxStartupTokens <= 0 {
		c.MaxStartupTokens = d.MaxStartupTokens
	}
	if c.HydrationTimeout <= 0 {
		c.HydrationTimeout = d.HydrationTimeout
	}
	return c
}

// HydratedEntry is a single live-authorized personal memory entry selected for
// session startup context. ID, ProjectID, RefKind, and RefID are strictly
// Hub-internal and are never serialized into model instructions.
type HydratedEntry struct {
	ID              string
	Kind            string // "alias" | "preference" | "fact"
	Scope           string // "global" | "project"
	ScopeLabel      string // "Global" or authorized project label
	ProjectID       string // Hub-internal; never serialized to model
	NormalizedKey   string
	NormalizedValue string
	DisplayText     string
	RefKind         string // Hub-internal; never serialized to model
	RefID           string // Hub-internal; never serialized to model
	Pinned          bool
}

// MemorySnapshot captures a versioned, bounded set of live-authorized memory
// entries hydrated for a Voice Mode session.
type MemorySnapshot struct {
	State           MemoryState
	Version         int64
	LoadedCount     int
	SavedCount      int
	Entries         []HydratedEntry
	EstimatedTokens int
	SerializedBytes int
	HydrationMs     int64
}

// Snapshot is an alias for MemorySnapshot for concise references in provider
// adapter configs (e.g., gemini.Config.Memory).
type Snapshot = MemorySnapshot

// Clone returns a deep copy of the snapshot so callers do not share slice backing.
func (s MemorySnapshot) Clone() MemorySnapshot {
	out := s
	if len(s.Entries) > 0 {
		out.Entries = make([]HydratedEntry, len(s.Entries))
		copy(out.Entries, s.Entries)
	} else {
		out.Entries = nil
	}
	return out
}

// ProposeMemoryCall represents a bounded model tool invocation requesting a
// client-visible confirmation preview card. It NEVER writes directly to storage.
type ProposeMemoryCall struct {
	ProviderToolCallID string
	RequestID          string
	Kind               string // "alias" | "preference" | "fact"
	Key                string
	Value              string
	DisplayText        string
	ScopeHint          string // "" | "global" | "current_project"
}

// ListMemoryCall represents a read-only list_memory tool invocation for
// deterministic Hub-authored memory recall ("What do you remember about me?").
// It is mutually exclusive with send_agent_message, read_context, and
// propose_memory.
type ListMemoryCall struct {
	ProviderToolCallID string
	RequestID          string
}

// MaxUsedRefs caps the number of memory_used references emitted on a single
// answer.source envelope.
const MaxUsedRefs = DefaultMaxSavedEntries

// UsedRef identifies a single personal memory entry that actually participated
// in resolving or answering a Voice Mode turn. It is serialized into
// answer.source.memory_used and matches the Slice P4 web MemoryUsedRef contract.
type UsedRef struct {
	EntryID      string `json:"entry_id"`
	Kind         string `json:"kind"`
	Key          string `json:"key"`
	Value        string `json:"value"`
	Scope        string `json:"scope"`
	ScopeLabel   string `json:"scope_label"`
	DisplayLabel string `json:"display_label"`
}

// Validate checks bounds and required fields for a UsedRef.
func (r UsedRef) Validate() error {
	if strings.TrimSpace(r.EntryID) == "" || len(r.EntryID) > 128 {
		return errors.New("entry_id is required and bounded")
	}
	switch r.Kind {
	case "alias", "preference", "fact":
	default:
		return fmt.Errorf("invalid memory_used kind %q", r.Kind)
	}
	if strings.TrimSpace(r.Key) == "" || utf8.RuneCountInString(r.Key) > 160 {
		return errors.New("key is required and bounded")
	}
	if strings.TrimSpace(r.Value) == "" || utf8.RuneCountInString(r.Value) > 200 {
		return errors.New("value is required and bounded")
	}
	switch r.Scope {
	case "global", "project":
	default:
		return fmt.Errorf("invalid memory_used scope %q", r.Scope)
	}
	if strings.TrimSpace(r.ScopeLabel) == "" || utf8.RuneCountInString(r.ScopeLabel) > 160 {
		return errors.New("scope_label is required and bounded")
	}
	if strings.TrimSpace(r.DisplayLabel) == "" || utf8.RuneCountInString(r.DisplayLabel) > 240 {
		return errors.New("display_label is required and bounded")
	}
	return nil
}

// EstimateEntryTokens bounds the serialized JSON/text footprint of one memory
// entry injected into the system instruction. Conservative (~1 token per 4
// runes + 12 token framing), deterministic and offline across all providers.
func EstimateEntryTokens(e HydratedEntry) int {
	runes := utf8.RuneCountInString(e.Kind) +
		utf8.RuneCountInString(e.ScopeLabel) +
		utf8.RuneCountInString(e.NormalizedKey) +
		utf8.RuneCountInString(e.NormalizedValue) +
		utf8.RuneCountInString(e.DisplayText)
	return (runes+3)/4 + 12
}

// EstimateSnapshotTokens returns the total estimated token footprint (including
// fixed HeaderFramingTokens) for entries. Returns 0 when entries is empty.
func EstimateSnapshotTokens(entries []HydratedEntry) int {
	if len(entries) == 0 {
		return 0
	}
	total := HeaderFramingTokens
	for _, e := range entries {
		total += EstimateEntryTokens(e)
	}
	return total
}
