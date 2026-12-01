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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// defaultBatchSize is the page size used when scanning messages.
const defaultBatchSize = 100

// BackfillConfig controls the behaviour of a backfill run.
type BackfillConfig struct {
	// DryRun when true computes statistics without making any changes.
	DryRun bool
	// BatchSize is the page size for scanning messages (default 100).
	BatchSize int
	// Checkpoint is a pagination cursor from a previous run's LastCheckpoint.
	// When set, the backfill resumes from this position in the message stream.
	// This is an opaque string produced by ListMessages' cursor mechanism.
	Checkpoint string
	// ProjectID scopes the backfill to a single project.
	ProjectID string
}

// BackfillResult summarises what a backfill run did (or would do in dry-run).
//
// Errors are recorded exclusively through the addDeriveFailure,
// addWriteFailure, and addResolutionFailure methods. This enforces the
// invariant by construction: every Errors entry is classified into
// exactly one bucket, so
//
//	sum(DeriveFailures) + WriteFailures + ResolutionFailures == len(Errors)
//
// holds by design, not by discipline.
type BackfillResult struct {
	TotalProcessed       int `json:"totalProcessed"`
	Attributed           int `json:"attributed"`
	Inferred             int `json:"inferred"`
	Skipped              int `json:"skipped"`
	ConversationsCreated int `json:"conversationsCreated"`
	HazardAEmailCount    int `json:"hazardAEmailCount"`
	HazardBSlugCount     int `json:"hazardBSlugCount"`
	// DeriveFailures counts refused messages by cause (DEF-114). Keys are
	// DeriveErr* constants from derive_key.go. This is the per-cause
	// breakdown that makes the dominant failure mode diagnosable.
	DeriveFailures map[string]int `json:"deriveFailures,omitempty"`
	// WriteFailures counts errors that occur AFTER key derivation succeeds —
	// e.g. participant-validation failures during persistGroup.
	WriteFailures int `json:"writeFailures,omitempty"`
	// ResolutionFailures counts errors from agent-ref resolution in
	// resolveGroup — store/database errors that are neither ErrNotFound
	// nor ErrInvalidInput.
	ResolutionFailures int `json:"resolutionFailures,omitempty"`
	// LastCheckpoint is the pagination cursor of the last completed page.
	// Pass this value as BackfillConfig.Checkpoint to resume from this position.
	// Empty when the backfill completed in a single page (no more data to process).
	LastCheckpoint string   `json:"lastCheckpoint,omitempty"`
	Errors         []string `json:"errors,omitempty"`
}

// addDeriveFailure records a key-derivation refusal with its cause.
func (r *BackfillResult) addDeriveFailure(cause, msg string) {
	r.Errors = append(r.Errors, msg)
	if r.DeriveFailures == nil {
		r.DeriveFailures = make(map[string]int)
	}
	r.DeriveFailures[cause]++
}

// addWriteFailure records a post-derivation persistence error.
func (r *BackfillResult) addWriteFailure(msg string) {
	r.Errors = append(r.Errors, msg)
	r.WriteFailures++
}

// addResolutionFailure records an agent-ref resolution error.
func (r *BackfillResult) addResolutionFailure(msg string) {
	r.Errors = append(r.Errors, msg)
	r.ResolutionFailures++
}

// conversationGroup collects messages that belong to the same conversation.
type conversationGroup struct {
	key             string // canonical key used for dedup
	kind            string // "direct" or "group"
	projectID       string
	participants    []participant // deduplicated participants
	agentRef        string        // agent reference for DefaultAgent resolution
	messageIDs      []string      // message IDs to stamp
	driftState      string        // computed drift state
	hazardA         bool          // Hazard (a): non-UUID sender/recipient
	hazardB         bool          // Hazard (b): slug-based agent reference
	surface         string        // derived surface for the group (DEF-156 P3)
	channel         string        // raw channel of first message in group (DEF-156 P3)
	channelConflict bool          // true if messages disagree on channel (DEF-156 P3)
}

// participant represents a conversation participant extracted from a message.
type participant struct {
	kind string // "user" or "agent"
	id   string // UUID (or non-UUID for hazard-a cases)
}

// BackfillService stamps existing messages with Conversation records.
type BackfillService struct {
	convStore store.ConversationStore
	msgStore  store.MessageStore
	agents    AgentLookup
}

// NewBackfillService creates a new BackfillService.
func NewBackfillService(convStore store.ConversationStore, msgStore store.MessageStore, agents AgentLookup) *BackfillService {
	return &BackfillService{
		convStore: convStore,
		msgStore:  msgStore,
		agents:    agents,
	}
}

// Run executes the backfill. It is safe to call multiple times (idempotent)
// and supports resumption via BackfillConfig.Checkpoint.
func (s *BackfillService) Run(ctx context.Context, cfg BackfillConfig) (*BackfillResult, error) {
	if cfg.ProjectID == "" {
		return nil, errors.New("BackfillConfig.ProjectID is required")
	}

	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultBatchSize
	}

	result := &BackfillResult{}

	// Phase 1: Scan all messages and group by conversation key.
	filter := store.MessageFilter{ProjectID: cfg.ProjectID}
	groups := make(map[string]*conversationGroup)
	cursor := cfg.Checkpoint // empty string = start from beginning; cursor string = resume

	// Nothing reads the page TotalCount, so skip it: the store would
	// otherwise COUNT every matching message on each page. The keyset
	// cursor alone decides when the scan ends.
	for {
		page, err := s.msgStore.ListMessages(ctx, filter, store.ListOptions{
			Limit:          cfg.BatchSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return nil, fmt.Errorf("listing messages: %w", err)
		}

		var legacyThreadIDs map[string]string
		if lr, ok := s.msgStore.(store.LegacyThreadIDReader); ok {
			unattributedIDs := make([]string, 0, len(page.Items))
			for i := range page.Items {
				m := &page.Items[i]
				if !m.Broadcasted && m.ConversationID == "" {
					unattributedIDs = append(unattributedIDs, m.ID)
				}
			}
			if len(unattributedIDs) > 0 {
				var lrErr error
				legacyThreadIDs, lrErr = lr.GetMessageLegacyThreadIDs(ctx, unattributedIDs)
				if lrErr != nil {
					return nil, fmt.Errorf("reading legacy message thread_ids: %w", lrErr)
				}
			}
		}

		for i := range page.Items {
			msg := &page.Items[i]
			result.TotalProcessed++

			// Skip broadcasted messages.
			if msg.Broadcasted {
				result.Skipped++
				continue
			}

			// Idempotent: skip messages that already have a conversation.
			if msg.ConversationID != "" {
				result.Skipped++
				continue
			}

			g, deriveErr := s.groupForMessage(msg, legacyThreadIDs[msg.ID], cfg.ProjectID, groups)
			if deriveErr != nil {
				// Classify and record the derive failure (DEF-114).
				var de *DeriveError
				if errors.As(deriveErr, &de) {
					result.addDeriveFailure(de.Cause,
						fmt.Sprintf("message %s: %v", msg.ID, deriveErr))

					// Hazard (a) fix: non-UUID principals are exactly what
					// makes principal-pair derivation fail, so the hazardA
					// counter must be updated here — not after a successful
					// derive where it structurally can never fire (DEF-114).
					if de.Cause == DeriveErrPrincipalPair {
						_, senderID := parsePrincipal(msg.Sender, msg.SenderID)
						_, recipientID := parsePrincipal(msg.Recipient, msg.RecipientID)
						if !isValidUUID(senderID) || !isValidUUID(recipientID) {
							result.HazardAEmailCount++
						}
					}
				} else {
					result.addDeriveFailure("unclassified",
						fmt.Sprintf("message %s: %v", msg.ID, deriveErr))
				}
				continue
			}
			g.messageIDs = append(g.messageIDs, msg.ID)
		}

		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
		result.LastCheckpoint = cursor
	}

	// Phase 2: Resolve agent references and determine drift state for groups.
	for _, g := range groups {
		s.resolveGroup(ctx, g, cfg.ProjectID, result)
	}

	// In dry-run mode, compute statistics and return without persisting.
	if cfg.DryRun {
		for _, g := range groups {
			// DEF-156 P3: model channel-conflict refusals in dry-run,
			// matching the persistGroup check in the real path.
			if g.channelConflict {
				for _, msgID := range g.messageIDs {
					result.addDeriveFailure(DeriveErrSurfaceConflict,
						fmt.Sprintf("message %s: channel conflict in group %q (first=%q)", msgID, g.key, g.channel))
				}
				continue
			}
			if g.hazardA {
				result.Inferred += len(g.messageIDs)
			} else {
				result.Attributed += len(g.messageIDs)
			}
			result.ConversationsCreated++
		}
		return result, nil
	}

	// Phase 3: Create conversations and stamp messages.
	for _, g := range groups {
		if err := s.persistGroup(ctx, g, result); err != nil {
			result.addWriteFailure(
				fmt.Sprintf("group %s: %v", g.key, err))
		}
	}

	return result, nil
}

// groupForMessage finds or creates the conversation group for a message.
// Returns (nil, err) when key derivation fails; the caller propagates the
// error into result.Errors with the actual cause (DEF-114).
func (s *BackfillService) groupForMessage(msg *store.Message, legacyThreadID, projectID string, groups map[string]*conversationGroup) (*conversationGroup, error) {
	senderKind, senderID := parsePrincipal(msg.Sender, msg.SenderID)
	recipientKind, recipientID := parsePrincipal(msg.Recipient, msg.RecipientID)

	extRef, derivedKind, _, deriveErr := DeriveConversationKey(KeyInputs{
		ThreadID:      legacyThreadID,
		ProjectID:     projectID,
		SenderKind:    senderKind,
		SenderID:      senderID,
		RecipientKind: recipientKind,
		RecipientID:   recipientID,
	})
	if deriveErr != nil {
		// Key derivation refused — return the error so the caller can
		// classify and report the actual cause (DEF-114).
		return nil, deriveErr
	}
	key := extRef
	kind := derivedKind

	g, ok := groups[key]
	if !ok {
		// DEF-156 P3: derive surface from the first message's channel.
		// Subsequent messages in the same group must agree; disagreement
		// is flagged and the group is refused in persistGroup.
		surface, surfErr := ChannelToSurfaceStrict(msg.Channel)
		if surfErr != nil {
			return nil, &DeriveError{
				Cause: DeriveErrSurfaceUnmap,
				Err:   fmt.Errorf("message %s: channel %q cannot be mapped to a surface: %w", msg.ID, msg.Channel, surfErr),
			}
		}
		g = &conversationGroup{
			key:        key,
			kind:       kind,
			projectID:  projectID,
			driftState: DriftStateActive,
			surface:    surface,
			channel:    msg.Channel,
		}
		groups[key] = g
	} else {
		// DEF-156 P3 / #1493: normalize channel to surface before
		// conflict detection. "" and "web" both map to "native" and
		// must not conflict.
		msgSurface, surfErr := ChannelToSurfaceStrict(msg.Channel)
		if surfErr != nil {
			return nil, &DeriveError{
				Cause: DeriveErrSurfaceUnmap,
				Err:   fmt.Errorf("message %s: channel %q cannot be mapped to a surface: %w", msg.ID, msg.Channel, surfErr),
			}
		}
		if msgSurface != g.surface {
			g.channelConflict = true
		}
	}

	// Collect participants (deduplicated in addParticipant).
	addParticipant(g, senderKind, senderID)
	addParticipant(g, recipientKind, recipientID)

	// Track the agent reference for DefaultAgent resolution.
	// Prefer the AgentID field, then fall back to a participant that is an agent.
	if msg.AgentID != "" && g.agentRef == "" {
		g.agentRef = msg.AgentID
	} else if senderKind == "agent" && g.agentRef == "" {
		g.agentRef = senderID
	} else if recipientKind == "agent" && g.agentRef == "" {
		g.agentRef = recipientID
	}

	// Hazard (a): check for non-UUID sender/recipient IDs.
	// This fires only when derivation succeeds despite non-UUID principals
	// (e.g. thread-keyed messages where the key comes from ThreadID, not
	// the principal pair). The dominant hazardA population — messages that
	// FAIL to derive because of non-UUID principals — is counted in Run
	// at the derive-error handling site (DEF-114).
	if !isValidUUID(senderID) || !isValidUUID(recipientID) {
		g.hazardA = true
	}

	return g, nil
}

// resolveGroup resolves the default agent reference and sets the drift state.
func (s *BackfillService) resolveGroup(ctx context.Context, g *conversationGroup, projectID string, result *BackfillResult) {
	if g.hazardA {
		// Hazard (a): flag the entire group as inferred.
		g.driftState = DriftStateActive // still create the record
		result.HazardAEmailCount += len(g.messageIDs)
		return
	}

	if g.agentRef == "" {
		return
	}

	// Hazard (b): resolve agent ref using NormalizeAgentRef (D2).
	resolvedID, err := NormalizeAgentRef(ctx, s.agents, projectID, g.agentRef)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Agent was deleted — mark orphaned.
			g.driftState = DriftStateOrphaned
			result.HazardBSlugCount += len(g.messageIDs)
			g.hazardB = true
		} else if errors.Is(err, store.ErrInvalidInput) {
			// Ref is neither UUID nor valid slug — flag as inferred.
			g.hazardA = true // treat same as hazard A for drift
			result.HazardBSlugCount += len(g.messageIDs)
			g.hazardB = true
		} else {
			result.addResolutionFailure(
				fmt.Sprintf("resolving agent ref %q: %v", g.agentRef, err))
		}
		return
	}

	// If the resolved ID differs from the original ref, it was a slug.
	if resolvedID != g.agentRef {
		result.HazardBSlugCount += len(g.messageIDs)
		g.hazardB = true
	}

	g.agentRef = resolvedID
}

// persistGroup creates the conversation and stamps all messages in the group.
func (s *BackfillService) persistGroup(ctx context.Context, g *conversationGroup, result *BackfillResult) error {
	// DEF-156 P3: refuse groups whose messages disagree on channel.
	// Each message is recorded as a DeriveFailure under surface_conflict
	// so the count is surfaced per message, not per group.
	if g.channelConflict {
		for _, msgID := range g.messageIDs {
			result.addDeriveFailure(DeriveErrSurfaceConflict,
				fmt.Sprintf("message %s: channel conflict in group %q (first=%q)", msgID, g.key, g.channel))
		}
		return nil
	}

	convID := uuid.NewString()

	conv := &store.Conversation{
		ID:          convID,
		Kind:        g.kind,
		Surface:     g.surface,
		ExternalRef: g.key,
		DriftState:  g.driftState,
	}

	if g.projectID != "" {
		conv.ProjectID = &g.projectID
	}

	// Set DefaultAgentID only if we have a resolved UUID.
	if g.agentRef != "" && isValidUUID(g.agentRef) && !g.hazardA {
		conv.DefaultAgentID = &g.agentRef
	}

	upserted, err := s.convStore.UpsertConversationByExternalRef(ctx, conv)
	if errors.Is(err, store.ErrConversationProjectMismatch) {
		// A conversation keeps the project it was created with. The key
		// already names a conversation of another project, so these
		// messages are left unstamped and counted as skipped.
		slog.InfoContext(ctx, "backfill: conversation key belongs to another project; group skipped",
			"external_ref", g.key, "project_id", g.projectID, "messages", len(g.messageIDs))
		result.Skipped += len(g.messageIDs)
		return nil
	}
	if err != nil {
		return fmt.Errorf("upserting conversation: %w", err)
	}

	// Track whether this was a new creation or an existing one.
	if upserted.ID == convID {
		result.ConversationsCreated++
	}
	actualConvID := upserted.ID

	// Add participants (idempotent — AddParticipant handles re-joins).
	for _, p := range g.participants {
		if err := s.convStore.AddParticipant(ctx, &store.ConversationParticipant{
			ID:             uuid.NewString(),
			ConversationID: actualConvID,
			PrincipalKind:  p.kind,
			PrincipalID:    p.id,
			Role:           "member",
		}); err != nil {
			// AddParticipant may return ErrAlreadyExists for re-joins;
			// the ent adapter handles this, but guard against other impls.
			if !errors.Is(err, store.ErrAlreadyExists) {
				result.addWriteFailure(
					fmt.Sprintf("adding participant %s:%s to %s: %v", p.kind, p.id, actualConvID, err))
			}
		}
	}

	// Stamp messages.
	for _, msgID := range g.messageIDs {
		if err := s.msgStore.SetMessageConversationID(ctx, msgID, actualConvID); err != nil {
			result.addWriteFailure(
				fmt.Sprintf("stamping message %s: %v", msgID, err))
			continue
		}

		if g.hazardA {
			result.Inferred++
		} else {
			result.Attributed++
		}
	}

	return nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// parsePrincipal extracts the kind and ID from a message's sender/recipient
// fields. The Sender/Recipient field has format "kind:name" (e.g. "user:alice",
// "agent:code-reviewer"). The SenderID/RecipientID field holds the actual
// identifier (usually a UUID, sometimes an email for legacy data).
func parsePrincipal(label, id string) (kind, principalID string) {
	// Extract kind from the label prefix.
	if idx := strings.Index(label, ":"); idx >= 0 {
		kind = label[:idx]
	} else {
		kind = "user" // default
	}

	// Prefer the explicit ID field; fall back to the name part of the label.
	if id != "" {
		principalID = id
	} else if idx := strings.Index(label, ":"); idx >= 0 {
		principalID = label[idx+1:]
	} else {
		principalID = label
	}

	return kind, principalID
}

// addParticipant adds a participant to the group if not already present.
func addParticipant(g *conversationGroup, kind, id string) {
	for _, p := range g.participants {
		if p.kind == kind && p.id == id {
			return
		}
	}
	g.participants = append(g.participants, participant{kind: kind, id: id})
}

// isValidUUID reports whether s is a valid UUID.
func isValidUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}
