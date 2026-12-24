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

package voice

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voicememory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
)

// HydrateVoiceMemory executes bounded, live-authorized session-start personal
// memory hydration (<= MaxStartupEntries, <= MaxStartupTokens, HydrationTimeout).
//
// Ranking order:
//  1. Pinned global entries (updated_at DESC, id ASC)
//  2. Deliberately selected project entries (only when focusedProjectID != "",
//     never inferred from a restored card; pinned DESC, updated_at DESC, id ASC)
//  3. Unpinned global entries (updated_at DESC, id ASC)
//
// Slow reads (> HydrationTimeout) degrade cleanly to memory.StateDegradedSlow;
// storage errors degrade cleanly to memory.StateUnavailable; paused state loads
// 0 entries and returns memory.StatePaused.
func HydrateVoiceMemory(
	ctx context.Context,
	deps MemoryDeps,
	snap AuthSnapshot,
	focusedProjectID string,
	cfg memory.MemoryConfig,
	now time.Time,
) memory.MemorySnapshot {
	cfg = cfg.WithDefaults()
	start := time.Now()

	if deps == nil || deps.MemoryStore() == nil || snap.UserID == "" {
		return memory.MemorySnapshot{
			State:       memory.StateUnavailable,
			HydrationMs: time.Since(start).Milliseconds(),
		}
	}
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	}

	hydrateCtx, cancel := context.WithTimeout(ctx, cfg.HydrationTimeout)
	defer cancel()

	res, err := deps.MemoryStore().ListVoiceMemory(hydrateCtx, snap.UserID, now)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(hydrateCtx.Err(), context.DeadlineExceeded) {
			return memory.MemorySnapshot{
				State:       memory.StateDegradedSlow,
				Version:     0,
				HydrationMs: time.Since(start).Milliseconds(),
			}
		}
		return memory.MemorySnapshot{
			State:       memory.StateUnavailable,
			Version:     0,
			HydrationMs: time.Since(start).Milliseconds(),
		}
	}

	if res.State.Paused {
		return memory.MemorySnapshot{
			State:       memory.StatePaused,
			Version:     res.State.MemoryVersion,
			LoadedCount: 0,
			SavedCount:  len(res.Entries),
			HydrationMs: time.Since(start).Milliseconds(),
		}
	}

	type authorizedCandidate struct {
		entry      voicememory.Entry
		scopeLabel string
	}

	var tier1PinnedGlobal []authorizedCandidate
	var tier2FocusedProject []authorizedCandidate
	var tier3UnpinnedGlobal []authorizedCandidate

	focusedProjectID = strings.TrimSpace(focusedProjectID)
	authorizedCount := 0

	type projAuthResult struct {
		allowed bool
		label   string
	}
	projCache := make(map[string]projAuthResult)
	agentCache := make(map[string]bool)
	checkProject := func(projectID string) (bool, string) {
		if cached, ok := projCache[projectID]; ok {
			return cached.allowed, cached.label
		}
		allowed, lbl := deps.CheckMemoryProjectRead(hydrateCtx, snap, projectID)
		projCache[projectID] = projAuthResult{allowed: allowed, label: lbl}
		return allowed, lbl
	}
	checkAgent := func(agentID string) bool {
		if allowed, ok := agentCache[agentID]; ok {
			return allowed
		}
		allowed, _ := deps.CheckMemoryAgentRead(hydrateCtx, snap, agentID)
		agentCache[agentID] = allowed
		return allowed
	}
	checkRef := func(refKind voicememory.RefKind, refID string) bool {
		if refID == "" || refKind == "" || refKind == voicememory.RefKindNone {
			return true
		}
		switch refKind {
		case voicememory.RefKindProject:
			allowed, _ := checkProject(refID)
			return allowed
		case voicememory.RefKindAgent:
			return checkAgent(refID)
		default:
			return false
		}
	}

	for _, e := range res.Entries {
		if hydrateCtx.Err() != nil {
			break
		}
		scopeLabel := "Global"
		if e.ProjectID != "" {
			allowed, lbl := checkProject(e.ProjectID)
			if !allowed {
				continue
			}
			if lbl == "" {
				lbl = "Project"
			}
			scopeLabel = lbl
		}
		if !checkRef(e.RefKind, e.RefID) {
			continue
		}
		authorizedCount++

		cand := authorizedCandidate{entry: e, scopeLabel: scopeLabel}
		switch {
		case e.ProjectID == "" && e.Pinned:
			tier1PinnedGlobal = append(tier1PinnedGlobal, cand)
		case focusedProjectID != "" && e.ProjectID == focusedProjectID:
			tier2FocusedProject = append(tier2FocusedProject, cand)
		case e.ProjectID == "" && !e.Pinned:
			tier3UnpinnedGlobal = append(tier3UnpinnedGlobal, cand)
		}
	}

	if err := hydrateCtx.Err(); err != nil {
		state := memory.StateUnavailable
		if errors.Is(err, context.DeadlineExceeded) {
			state = memory.StateDegradedSlow
		}
		return memory.MemorySnapshot{
			State:       state,
			Version:     0,
			HydrationMs: time.Since(start).Milliseconds(),
		}
	}

	sortByUpdatedDescIDAsc := func(list []authorizedCandidate) {
		sort.Slice(list, func(i, j int) bool {
			if !list[i].entry.UpdatedAt.Equal(list[j].entry.UpdatedAt) {
				return list[i].entry.UpdatedAt.After(list[j].entry.UpdatedAt)
			}
			return list[i].entry.ID < list[j].entry.ID
		})
	}
	sortByUpdatedDescIDAsc(tier1PinnedGlobal)
	sort.Slice(tier2FocusedProject, func(i, j int) bool {
		if tier2FocusedProject[i].entry.Pinned != tier2FocusedProject[j].entry.Pinned {
			return tier2FocusedProject[i].entry.Pinned
		}
		if !tier2FocusedProject[i].entry.UpdatedAt.Equal(tier2FocusedProject[j].entry.UpdatedAt) {
			return tier2FocusedProject[i].entry.UpdatedAt.After(tier2FocusedProject[j].entry.UpdatedAt)
		}
		return tier2FocusedProject[i].entry.ID < tier2FocusedProject[j].entry.ID
	})
	sortByUpdatedDescIDAsc(tier3UnpinnedGlobal)

	ranked := make([]authorizedCandidate, 0, len(tier1PinnedGlobal)+len(tier2FocusedProject)+len(tier3UnpinnedGlobal))
	ranked = append(ranked, tier1PinnedGlobal...)
	ranked = append(ranked, tier2FocusedProject...)
	ranked = append(ranked, tier3UnpinnedGlobal...)

	selected := make([]memory.HydratedEntry, 0, cfg.MaxStartupEntries)
	tokens := memory.HeaderFramingTokens
	for _, cand := range ranked {
		if len(selected) >= cfg.MaxStartupEntries {
			break
		}
		he := memory.HydratedEntry{
			ID:              cand.entry.ID,
			Kind:            string(cand.entry.Kind),
			Scope:           cand.entry.Scope(),
			ScopeLabel:      cand.scopeLabel,
			ProjectID:       cand.entry.ProjectID,
			NormalizedKey:   cand.entry.NormalizedKey,
			NormalizedValue: cand.entry.NormalizedValue,
			DisplayText:     cand.entry.DisplayText,
			RefKind:         string(cand.entry.RefKind),
			RefID:           cand.entry.RefID,
			Pinned:          cand.entry.Pinned,
		}
		est := memory.EstimateEntryTokens(he)
		if tokens+est > cfg.MaxStartupTokens {
			continue
		}
		tokens += est
		selected = append(selected, he)
	}

	var estTokens, serializedBytes int
	state := memory.StateEmpty
	if len(selected) > 0 {
		state = memory.StateActive
		estTokens = tokens
		if raw, err := memory.SerializeUserMemoryJSON(selected); err == nil {
			serializedBytes = len(raw)
		}
	}

	return memory.MemorySnapshot{
		State:           state,
		Version:         res.State.MemoryVersion,
		LoadedCount:     len(selected),
		SavedCount:      authorizedCount,
		Entries:         selected,
		EstimatedTokens: estTokens,
		SerializedBytes: serializedBytes,
		HydrationMs:     time.Since(start).Milliseconds(),
	}
}

func checkEntryRefAccess(ctx context.Context, deps MemoryDeps, snap AuthSnapshot, refKind voicememory.RefKind, refID string) bool {
	if refID == "" || refKind == "" || refKind == voicememory.RefKindNone {
		return true
	}
	switch refKind {
	case voicememory.RefKindProject:
		allowed, _ := deps.CheckMemoryProjectRead(ctx, snap, refID)
		return allowed
	case voicememory.RefKindAgent:
		allowed, _ := deps.CheckMemoryAgentRead(ctx, snap, refID)
		return allowed
	default:
		return false
	}
}

// PrepareMemoryProposal performs read-only validation, scope resolution,
// duplicate-key detection, and 20-entry limit checking for a model-emitted
// propose_memory call. Zero DB writes occur here.
func PrepareMemoryProposal(
	ctx context.Context,
	deps MemoryDeps,
	snap AuthSnapshot,
	focusedProjectID string,
	call memory.ProposeMemoryCall,
	now time.Time,
) (voiceproto.MemoryProposalPrepareResult, error) {
	if deps == nil || deps.MemoryStore() == nil {
		return voiceproto.MemoryProposalPrepareResult{
			Rejected:      true,
			RejectCaption: "Saved memory is unavailable right now.",
		}, nil
	}
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	}

	kind := voicememory.Kind(strings.TrimSpace(call.Kind))
	if !kind.Valid() {
		return voiceproto.MemoryProposalPrepareResult{
			Rejected:      true,
			RejectCaption: "Memory kind must be alias, preference, or fact.",
		}, nil
	}
	normKey, err := NormalizeMemoryKey(call.Key)
	if err != nil {
		return voiceproto.MemoryProposalPrepareResult{Rejected: true, RejectCaption: err.Error()}, nil
	}
	normVal, err := NormalizeMemoryText(call.Value, MaxMemoryValueRunes, "Memory value")
	if err != nil {
		return voiceproto.MemoryProposalPrepareResult{Rejected: true, RejectCaption: err.Error()}, nil
	}
	displayText := strings.TrimSpace(call.DisplayText)
	if displayText == "" {
		displayText = normKey + " -> " + normVal
	}
	displayText, err = NormalizeMemoryText(displayText, MaxMemoryDisplayTextRunes, "Display text")
	if err != nil {
		return voiceproto.MemoryProposalPrepareResult{Rejected: true, RejectCaption: err.Error()}, nil
	}
	if err := ValidateMemoryContent(normKey, normVal, displayText); err != nil {
		return voiceproto.MemoryProposalPrepareResult{Rejected: true, RejectCaption: err.Error()}, nil
	}

	res, err := deps.MemoryStore().ListVoiceMemory(ctx, snap.UserID, now)
	if err != nil {
		return voiceproto.MemoryProposalPrepareResult{}, err
	}
	if res.State.Paused {
		return voiceproto.MemoryProposalPrepareResult{
			Rejected:      true,
			RejectCaption: "Memory is paused. Resume it in Profile -> Voice -> Memory to save new memories.",
		}, nil
	}

	scope := "global"
	var projectID, projectLabel string
	focusedProjectID = strings.TrimSpace(focusedProjectID)
	if focusedProjectID != "" && strings.TrimSpace(call.ScopeHint) != "global" {
		if allowed, lbl := deps.CheckMemoryProjectRead(ctx, snap, focusedProjectID); allowed {
			scope = "project"
			projectID = focusedProjectID
			projectLabel = lbl
		}
	}

	scopeKey := ""
	if scope == "project" {
		scopeKey = projectID
	}
	var conflictID string
	for _, e := range res.Entries {
		if e.ScopeKey == scopeKey && e.Kind == kind && e.NormalizedKey == normKey {
			conflictID = e.ID
			break
		}
	}

	return voiceproto.MemoryProposalPrepareResult{
		Kind:               string(kind),
		Key:                normKey,
		Value:              normVal,
		DisplayText:        displayText,
		Scope:              scope,
		ProjectID:          projectID,
		ProjectLabel:       projectLabel,
		AtLimit:            len(res.Entries) >= voicememory.MaxSavedEntries,
		ConflictExistingID: conflictID,
		MemoryVersion:      res.State.MemoryVersion,
	}, nil
}

// VerifyTurnMemoryBeforeEmit implements Layer 3 pre-emit turn fencing:
// re-checks DB memory_version and live project/ref authorization for every
// hydrated entry before emitting captions or audio for a turn that used memory.
func VerifyTurnMemoryBeforeEmit(
	ctx context.Context,
	deps MemoryDeps,
	snap AuthSnapshot,
	focusedProjectID string,
	cfg memory.MemoryConfig,
	now time.Time,
	turnMemoryVersion int64,
	turnSnap memory.MemorySnapshot,
) (bool, memory.MemorySnapshot, voiceproto.MemoryInvalidatedReason, []string) {
	if deps == nil || deps.MemoryStore() == nil {
		return true, memory.MemorySnapshot{}, "", nil
	}
	st, err := deps.MemoryStore().GetVoiceMemoryVersion(ctx, snap.UserID)
	if err != nil {
		newSnap := HydrateVoiceMemory(ctx, deps, snap, focusedProjectID, cfg, now)
		return false, newSnap, voiceproto.MemoryInvalidatedAccessChanged, nil
	}
	if st.Paused {
		newSnap := memory.MemorySnapshot{
			State:       memory.StatePaused,
			Version:     st.MemoryVersion,
			LoadedCount: 0,
			SavedCount:  turnSnap.SavedCount,
		}
		return false, newSnap, voiceproto.MemoryInvalidatedPaused, nil
	}
	if st.MemoryVersion != turnMemoryVersion {
		newSnap := HydrateVoiceMemory(ctx, deps, snap, focusedProjectID, cfg, now)
		return false, newSnap, voiceproto.MemoryInvalidatedUpdated, nil
	}

	var revokedIDs []string
	for _, e := range turnSnap.Entries {
		if e.ProjectID != "" {
			if allowed, _ := deps.CheckMemoryProjectRead(ctx, snap, e.ProjectID); !allowed {
				revokedIDs = append(revokedIDs, e.ID)
				continue
			}
		}
		if !checkEntryRefAccess(ctx, deps, snap, voicememory.RefKind(e.RefKind), e.RefID) {
			revokedIDs = append(revokedIDs, e.ID)
		}
	}
	if len(revokedIDs) > 0 {
		newSnap := HydrateVoiceMemory(ctx, deps, snap, focusedProjectID, cfg, now)
		return false, newSnap, voiceproto.MemoryInvalidatedAccessChanged, revokedIDs
	}
	return true, memory.MemorySnapshot{}, "", nil
}

func mapMemoryInvalidatedReason(reason string) voiceproto.MemoryInvalidatedReason {
	switch strings.TrimSpace(reason) {
	case "forgotten":
		return voiceproto.MemoryInvalidatedForgotten
	case "paused":
		return voiceproto.MemoryInvalidatedPaused
	case "cleared":
		return voiceproto.MemoryInvalidatedCleared
	case "access_changed":
		return voiceproto.MemoryInvalidatedAccessChanged
	default:
		return voiceproto.MemoryInvalidatedUpdated
	}
}

// ResolvedAlias carries a live-authorized personal memory alias matched by
// ResolveMemoryAlias, including both the Hub-internal HydratedEntry (for Layer
// 3 VerifyBeforeEmit re-authorization) and the client-facing UsedRef (for
// answer.source.memory_used attribution).
type ResolvedAlias struct {
	Entry         memory.HydratedEntry
	UsedRef       memory.UsedRef
	MemoryVersion int64
}

// ResolveMemoryAlias looks up a live-authorized personal memory alias
// (kind="alias", normalized_key == normalize(targetHint)) for snap.UserID when
// hub.voice_memory is enabled and memory is not paused.
//
// Precedence: deliberately focused project first, then global scope. Unfocused
// project-scoped aliases are never selected. Project scope and (ref_kind, ref_id)
// are re-authorized live fail-closed on every lookup.
func ResolveMemoryAlias(
	ctx context.Context,
	deps MemoryDeps,
	snap AuthSnapshot,
	targetHint string,
	_ string,
	focusedProjectID string,
	now time.Time,
) (*ResolvedAlias, error) {
	if deps == nil || !deps.MemoryExperimentEnabled() || deps.MemoryStore() == nil || snap.UserID == "" {
		return nil, nil
	}
	normKey, err := NormalizeMemoryKey(targetHint)
	if err != nil || normKey == "" {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	}
	res, err := deps.MemoryStore().ListVoiceMemory(ctx, snap.UserID, now)
	if err != nil || res.State.Paused {
		return nil, nil
	}

	focusedProjectID = strings.TrimSpace(focusedProjectID)
	var focusedMatch *voicememory.Entry
	var globalMatch *voicememory.Entry
	for i := range res.Entries {
		e := &res.Entries[i]
		if e.Kind != voicememory.KindAlias || e.NormalizedKey != normKey {
			continue
		}
		if focusedProjectID != "" && e.ProjectID == focusedProjectID {
			focusedMatch = e
		} else if e.ProjectID == "" {
			globalMatch = e
		}
	}

	tryCandidate := func(e *voicememory.Entry) *ResolvedAlias {
		if e == nil {
			return nil
		}
		scopeLabel := "Global"
		if e.ProjectID != "" {
			allowed, lbl := deps.CheckMemoryProjectRead(ctx, snap, e.ProjectID)
			if !allowed {
				return nil
			}
			if lbl == "" {
				lbl = "Project"
			}
			scopeLabel = lbl
		}
		if !checkEntryRefAccess(ctx, deps, snap, e.RefKind, e.RefID) {
			return nil
		}
		he := memory.HydratedEntry{
			ID:              e.ID,
			Kind:            string(e.Kind),
			Scope:           e.Scope(),
			ScopeLabel:      scopeLabel,
			ProjectID:       e.ProjectID,
			NormalizedKey:   e.NormalizedKey,
			NormalizedValue: e.NormalizedValue,
			DisplayText:     e.DisplayText,
			RefKind:         string(e.RefKind),
			RefID:           e.RefID,
			Pinned:          e.Pinned,
		}
		ref := memory.UsedRef{
			EntryID:      e.ID,
			Kind:         string(e.Kind),
			Key:          e.NormalizedKey,
			Value:        e.NormalizedValue,
			Scope:        e.Scope(),
			ScopeLabel:   scopeLabel,
			DisplayLabel: e.NormalizedKey + " → " + e.NormalizedValue,
		}
		if ref.Validate() != nil {
			return nil
		}
		return &ResolvedAlias{
			Entry:         he,
			UsedRef:       ref,
			MemoryVersion: res.State.MemoryVersion,
		}
	}

	if ra := tryCandidate(focusedMatch); ra != nil {
		return ra, nil
	}
	return tryCandidate(globalMatch), nil
}

// ListAuthorizedMemorySummary reads all non-expired, currently authorized
// personal memory entries for snap.UserID directly from voice.MemoryStore
// (never delegate history) and builds the deterministic Hub-authored spoken
// and captioned summary for "What do you remember about me?".
func ListAuthorizedMemorySummary(
	ctx context.Context,
	deps MemoryDeps,
	snap AuthSnapshot,
	now time.Time,
) voiceproto.MemoryListResult {
	if deps == nil || !deps.MemoryExperimentEnabled() || deps.MemoryStore() == nil || snap.UserID == "" {
		return voiceproto.MemoryListResult{
			State:   memory.StateUnavailable,
			Caption: voiceproto.FormatDeterministicMemorySummary(memory.StateUnavailable, nil),
		}
	}
	if now.IsZero() {
		now = time.Now().UTC().Truncate(time.Microsecond)
	}
	res, err := deps.MemoryStore().ListVoiceMemory(ctx, snap.UserID, now)
	if err != nil {
		return voiceproto.MemoryListResult{
			State:   memory.StateUnavailable,
			Caption: voiceproto.FormatDeterministicMemorySummary(memory.StateUnavailable, nil),
		}
	}
	if res.State.Paused {
		return voiceproto.MemoryListResult{
			State:         memory.StatePaused,
			MemoryVersion: res.State.MemoryVersion,
			Caption:       voiceproto.FormatDeterministicMemorySummary(memory.StatePaused, nil),
		}
	}

	type authorizedItem struct {
		entry      voicememory.Entry
		scopeLabel string
	}
	var items []authorizedItem
	for _, e := range res.Entries {
		scopeLabel := "Global"
		if e.ProjectID != "" {
			allowed, lbl := deps.CheckMemoryProjectRead(ctx, snap, e.ProjectID)
			if !allowed {
				continue
			}
			if lbl == "" {
				lbl = "Project"
			}
			scopeLabel = lbl
		}
		if !checkEntryRefAccess(ctx, deps, snap, e.RefKind, e.RefID) {
			continue
		}
		items = append(items, authorizedItem{entry: e, scopeLabel: scopeLabel})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].entry.Pinned != items[j].entry.Pinned {
			return items[i].entry.Pinned
		}
		if (items[i].entry.ProjectID == "") != (items[j].entry.ProjectID == "") {
			return items[i].entry.ProjectID == ""
		}
		if !items[i].entry.UpdatedAt.Equal(items[j].entry.UpdatedAt) {
			return items[i].entry.UpdatedAt.After(items[j].entry.UpdatedAt)
		}
		return items[i].entry.ID < items[j].entry.ID
	})

	entries := make([]memory.HydratedEntry, 0, len(items))
	for _, it := range items {
		entries = append(entries, memory.HydratedEntry{
			ID:              it.entry.ID,
			Kind:            string(it.entry.Kind),
			Scope:           it.entry.Scope(),
			ScopeLabel:      it.scopeLabel,
			ProjectID:       it.entry.ProjectID,
			NormalizedKey:   it.entry.NormalizedKey,
			NormalizedValue: it.entry.NormalizedValue,
			DisplayText:     it.entry.DisplayText,
			RefKind:         string(it.entry.RefKind),
			RefID:           it.entry.RefID,
			Pinned:          it.entry.Pinned,
		})
	}

	state := memory.StateEmpty
	if len(entries) > 0 {
		state = memory.StateActive
	}
	return voiceproto.MemoryListResult{
		State:         state,
		MemoryVersion: res.State.MemoryVersion,
		Caption:       voiceproto.FormatDeterministicMemorySummary(state, entries),
		Used:          voiceproto.UsedRefsFromHydrated(entries),
		Entries:       entries,
	}
}
