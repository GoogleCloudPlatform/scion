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

package delegate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const maxDelegateRequestIDLen = 128

var (
	// ErrExperimentDisabled indicates hub.voice_mode is disabled.
	ErrExperimentDisabled = errors.New("voice mode is not enabled on this hub")
	// ErrUnauthorized indicates no authenticated caller identity is present.
	ErrUnauthorized = errors.New("authentication required")
	// ErrForbidden indicates caller standing or target authorization was denied.
	ErrForbidden = errors.New("delegate send not authorized")
	// ErrRateLimited indicates the owning user's human send rate limit was exceeded.
	ErrRateLimited = errors.New("human send rate limit exceeded")
	// ErrAgentNotFound indicates the target agent does not exist or was deleted.
	ErrAgentNotFound = errors.New("target agent not found")
	// ErrRequestConflict indicates a request_id was reused with a different target or body.
	ErrRequestConflict = errors.New("delegate request_id reused with conflicting target or body")
	// ErrInvalidSendInput indicates a malformed send request.
	ErrInvalidSendInput = errors.New("invalid delegate send input")
	// ErrInvalidReplyParent indicates a malformed reply_to_message_id value.
	ErrInvalidReplyParent = errors.New("invalid reply_to_message_id")
	// ErrReplyParentForbidden indicates a reply_to_message_id failed
	// authorization, conversation, direction, owner, or project validation.
	ErrReplyParentForbidden = errors.New("reply_to_message_id not authorized for this reply")
	// ErrAuthorizedAgentScanTruncated indicates the hub-wide agent scan
	// exceeded the bounded row limit before exhausting all pages, so target
	// resolution cannot guarantee uniqueness and must fail closed.
	ErrAuthorizedAgentScanTruncated = errors.New("authorized agent directory scan exceeded maximum row limit")
)

// SendInput carries the verified inputs for an outbound personal-delegate send.
type SendInput struct {
	Caller        principal.Identity
	AgentID       string
	Message       string
	Metadata      map[string]string
	RequestID     string
	SkipRateLimit bool
}

// SendResult describes the durable outcome of an outbound personal-delegate send
// or reconciliation lookup.
type SendResult struct {
	MessageID      string
	ConversationID string
	DelegateID     string
	DMKey          string
	RecipientID    string
	RecipientSlug  string
	ProjectID      string
	Status         string // "sent" | "failed" | "unknown"
	Reconciled     bool
}

// AuthorizedAgent describes an active agent that the caller is currently
// authorized to message through their personal delegate.
type AuthorizedAgent struct {
	Agent       *store.Agent
	ProjectSlug string
	ProjectName string
}

// MatchKind classifies how a target hint matched an authorized agent.
type MatchKind string

const (
	MatchKindNone      MatchKind = ""
	MatchKindExact     MatchKind = "exact"
	MatchKindToken     MatchKind = "token"
	MatchKindSubstring MatchKind = "substring"
)

// ResolveOptions controls target resolution strictness.
type ResolveOptions struct {
	// Voice enables strict voice-mode resolution: spoken-name, display-name,
	// and project collisions always surface as ambiguous, and substring-only
	// matches are returned as non-authoritative candidates rather than a
	// resolved auto-send Target.
	Voice bool
}

// TargetResolution is the outcome of resolving a model-supplied target/project
// hint strictly against the caller's live authorized agents.
type TargetResolution struct {
	Target           *AuthorizedAgent
	Candidates       []AuthorizedAgent
	MatchKind        MatchKind
	Fingerprint      string
	Ambiguous        bool
	Denied           bool
	StaleDestination bool
	Reason           string
}

// TargetFingerprint computes a deterministic SHA-256 hex digest over the
// destination's identity and display labels (agent ID, slug, name; project ID,
// slug, name). Confirm-time verification compares this fingerprint against the
// live authorized agent so renamed or moved destinations fail as stale.
func TargetFingerprint(entry AuthorizedAgent) string {
	if entry.Agent == nil {
		return ""
	}
	return ComputeTargetFingerprint(
		entry.Agent.ID,
		entry.Agent.Slug,
		entry.Agent.Name,
		entry.Agent.ProjectID,
		entry.ProjectSlug,
		entry.ProjectName,
	)
}

// ComputeTargetFingerprint computes the destination fingerprint from raw
// identity and label fields using length-prefixed encoding to avoid delimiter
// collisions.
func ComputeTargetFingerprint(agentID, agentSlug, agentName, projectID, projectSlug, projectName string) string {
	h := sha256.New()
	for _, field := range []string{agentID, agentSlug, agentName, projectID, projectSlug, projectName} {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(field), field)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// DelegateRequestKey formats the owner-scoped durable idempotency key stored on
// messages.delegate_request_key.
func DelegateRequestKey(ownerUserID, requestID string) string {
	return ownerUserID + ":" + requestID
}

func statusFromDispatchState(state string) string {
	switch state {
	case store.MessageDispatchDispatched, store.MessageDispatchDelivered:
		return "sent"
	case store.MessageDispatchFailed:
		return "failed"
	default:
		return "unknown"
	}
}

func (h *Handlers) verifyActiveCaller(ctx context.Context, caller principal.Identity) (*store.User, error) {
	if !h.deps.ExperimentEnabled(experiments.VoiceMode) {
		return nil, ErrExperimentDisabled
	}
	if caller == nil {
		return nil, ErrUnauthorized
	}
	userIdent, ok := caller.(principal.UserIdentity)
	if !ok {
		return nil, ErrForbidden
	}
	st := h.deps.Store()
	if st == nil {
		return nil, errors.New("store unavailable")
	}
	u, err := st.GetUser(ctx, userIdent.ID())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrForbidden
		}
		return nil, err
	}
	if u.Status != store.UserStatusActive {
		return nil, ErrForbidden
	}
	return u, nil
}

// SendMessage is the single shared Hub-internal send service invoked by both
// POST /api/v1/delegate/messages and Voice Mode's delegate dispatcher.
//
// It re-verifies experiment enablement, live active owner standing, the owning
// user's shared human send rate limit, and live user-to-agent authorization
// under in.Caller verbatim (preserving session caveats such as view_as_member).
// When in.RequestID is non-empty, idempotency is enforced atomically with
// message persistence via messages.delegate_request_key; only the winning
// creation dispatches to the target agent, and conflicting reuse is rejected.
func (h *Handlers) SendMessage(ctx context.Context, in SendInput) (*SendResult, error) {
	user, err := h.verifyActiveCaller(ctx, in.Caller)
	if err != nil {
		return nil, err
	}

	agentID := strings.TrimSpace(in.AgentID)
	body := strings.TrimSpace(in.Message)
	reqID := strings.TrimSpace(in.RequestID)
	if agentID == "" {
		return nil, fmt.Errorf("%w: agentId is required", ErrInvalidSendInput)
	}
	if _, err := uuid.Parse(agentID); err != nil {
		return nil, fmt.Errorf("%w: agentId must be a valid UUID", ErrInvalidSendInput)
	}
	if body == "" {
		return nil, fmt.Errorf("%w: message is required", ErrInvalidSendInput)
	}
	if len(body) > maxDelegateBodyBytes {
		return nil, fmt.Errorf("%w: message exceeds maximum length", ErrInvalidSendInput)
	}
	if len(reqID) > maxDelegateRequestIDLen {
		return nil, fmt.Errorf("%w: requestId exceeds maximum length", ErrInvalidSendInput)
	}

	if !in.SkipRateLimit && !h.deps.AllowHumanSendCheck(user.ID) {
		return nil, ErrRateLimited
	}

	st := h.deps.Store()
	targetAgent, err := st.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrAgentNotFound
		}
		return nil, err
	}
	if targetAgent == nil || !targetAgent.DeletedAt.IsZero() {
		return nil, ErrAgentNotFound
	}

	// Live authorization evaluated against caller's actual authenticated Identity.
	allowed, reason := h.deps.AuthorizeCallerToAgent(ctx, in.Caller, targetAgent)
	if !allowed {
		return nil, fmt.Errorf("%w: %s", ErrForbidden, reason)
	}

	del, err := st.GetOrCreatePersonalDelegate(ctx, user.ID)
	if err != nil {
		return nil, err
	}

	principalObj := Principal{
		DelegateID:  del.ID,
		OwnerUserID: user.ID,
		Kind:        del.Kind,
	}

	dmKey, err := messages.DMConversationKey("agent", targetAgent.ID, PrincipalKind, del.ID)
	if err != nil {
		return nil, err
	}

	conv, err := messaging.ResolveOrCreateConversationByKey(ctx, st, slog.Default(), dmKey, "direct", nil, messaging.WithParticipants(st))
	if err != nil {
		return nil, err
	}

	cleanMeta := sanitizeDelegateOutboundMetadata(in.Metadata)
	cleanMeta[messages.MetadataSenderKind] = messages.SenderKindLiveAgent
	// The owner address comes from the authenticated, active owner resolved
	// above, never from caller-supplied metadata (stripped by the sanitizer).
	onBehalfOf := "user:" + user.AddressName()
	cleanMeta[messages.MetadataOnBehalfOf] = onBehalfOf

	var reqKey string
	if reqID != "" {
		reqKey = DelegateRequestKey(user.ID, reqID)
	}

	msgID := uuid.NewString()
	now := time.Now().UTC()
	recipientProjID := targetAgent.ProjectID
	storeMsg := &store.Message{
		ID:                 msgID,
		ProjectID:          targetAgent.ProjectID,
		ConversationID:     conv.ConversationID,
		Sender:             principalObj.Address(),
		SenderID:           del.ID,
		Recipient:          "agent:" + targetAgent.Slug,
		RecipientID:        targetAgent.ID,
		RecipientProjectID: &recipientProjID,
		Msg:                body,
		Type:               messages.TypeInstruction,
		AgentID:            targetAgent.ID,
		DispatchState:      store.MessageDispatchPending,
		DelegateRequestKey: reqKey,
		OnBehalfOf:         onBehalfOf,
		CreatedAt:          now,
	}

	if err := st.CreateMessage(ctx, storeMsg); err != nil {
		if reqKey != "" && errors.Is(err, store.ErrAlreadyExists) {
			return h.reconcileExistingLockedKey(ctx, st, del.ID, dmKey, targetAgent, reqKey, body)
		}
		return nil, err
	}

	_ = st.AddAddressee(ctx, &store.MessageAddressee{
		MessageID:     storeMsg.ID,
		PrincipalKind: "agent",
		PrincipalID:   targetAgent.ID,
		Via:           "direct",
		DeliveryState: "pending",
	})

	h.deps.RecordAudit(ctx, user.ID, del.ID, "delegate.message.send", "agent", targetAgent.ID, map[string]any{
		"message_id":      storeMsg.ID,
		"conversation_id": conv.ConversationID,
		"project_id":      targetAgent.ProjectID,
		"dm_key":          dmKey,
	})

	structuredMsg := &messages.StructuredMessage{
		Version:        messages.Version,
		Timestamp:      now.Format(time.RFC3339),
		Sender:         principalObj.Address(),
		SenderID:       del.ID,
		Recipient:      "agent:" + targetAgent.Slug,
		RecipientID:    targetAgent.ID,
		ConversationID: conv.ConversationID,
		Msg:            body,
		Type:           messages.TypeInstruction,
		Metadata:       cleanMeta,
	}
	structuredMsg.DeliveryText = messaging.RenderDeliveryText(messaging.RenderDeliveryInput{
		MessageID:  storeMsg.ID,
		ConvResult: conv,
		Msg:        structuredMsg,
		CreatedAt:  storeMsg.CreatedAt,
	})
	res := &SendResult{
		MessageID:      storeMsg.ID,
		ConversationID: conv.ConversationID,
		DelegateID:     del.ID,
		DMKey:          dmKey,
		RecipientID:    targetAgent.ID,
		RecipientSlug:  targetAgent.Slug,
		ProjectID:      targetAgent.ProjectID,
		Status:         "sent",
	}
	if err := h.deps.DispatchToAgent(ctx, storeMsg, targetAgent, structuredMsg); err != nil {
		_ = st.MarkMessageFailed(ctx, storeMsg.ID, err.Error())
		res.Status = "failed"
		return res, err
	}
	_, _ = st.MarkMessageDispatched(ctx, storeMsg.ID)
	return res, nil
}

func (h *Handlers) reconcileExistingLockedKey(
	ctx context.Context,
	st store.Store,
	delegateID, dmKey string,
	targetAgent *store.Agent,
	reqKey, body string,
) (*SendResult, error) {
	existing, err := st.GetMessageByDelegateRequestKey(ctx, reqKey)
	if err != nil {
		return nil, err
	}
	if existing.SenderID != delegateID || existing.RecipientID != targetAgent.ID || existing.Msg != body {
		return nil, ErrRequestConflict
	}
	return &SendResult{
		MessageID:      existing.ID,
		ConversationID: existing.ConversationID,
		DelegateID:     delegateID,
		DMKey:          dmKey,
		RecipientID:    targetAgent.ID,
		RecipientSlug:  targetAgent.Slug,
		ProjectID:      existing.ProjectID,
		Status:         statusFromDispatchState(existing.DispatchState),
		Reconciled:     true,
	}, nil
}

// ReconcileSend looks up an existing outbound delegate send by owner-scoped
// requestID using durable storage without re-dispatching.
func (h *Handlers) ReconcileSend(ctx context.Context, caller principal.Identity, requestID string) (*SendResult, error) {
	user, err := h.verifyActiveCaller(ctx, caller)
	if err != nil {
		return nil, err
	}
	reqID := strings.TrimSpace(requestID)
	if reqID == "" || len(reqID) > maxDelegateRequestIDLen {
		return nil, fmt.Errorf("%w: invalid requestId", ErrInvalidSendInput)
	}

	st := h.deps.Store()
	existing, err := st.GetMessageByDelegateRequestKey(ctx, DelegateRequestKey(user.ID, reqID))
	if err != nil {
		return nil, err
	}

	targetAgent, err := st.GetAgent(ctx, existing.RecipientID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrAgentNotFound
		}
		return nil, err
	}
	if targetAgent == nil || !targetAgent.DeletedAt.IsZero() {
		return nil, ErrAgentNotFound
	}
	if allowed, reason := h.deps.AuthorizeCallerToAgent(ctx, caller, targetAgent); !allowed {
		return nil, fmt.Errorf("%w: %s", ErrForbidden, reason)
	}

	return &SendResult{
		MessageID:      existing.ID,
		ConversationID: existing.ConversationID,
		DelegateID:     existing.SenderID,
		RecipientID:    targetAgent.ID,
		RecipientSlug:  targetAgent.Slug,
		ProjectID:      existing.ProjectID,
		Status:         statusFromDispatchState(existing.DispatchState),
		Reconciled:     true,
	}, nil
}

const (
	defaultDelegateAgentPageSize      = 200
	defaultMaxAuthorizedAgentScanRows = 4000
)

// ListAuthorizedAgents returns all active, message-enabled agents that caller
// is currently authorized to contact via their personal delegate. It fails
// closed with ErrAuthorizedAgentScanTruncated if the hub-wide agent scan
// exceeds the bounded row limit before exhausting all pages.
func (h *Handlers) ListAuthorizedAgents(ctx context.Context, caller principal.Identity) ([]AuthorizedAgent, error) {
	if _, err := h.verifyActiveCaller(ctx, caller); err != nil {
		return nil, err
	}
	st := h.deps.Store()

	pageSize := h.agentPageSize
	if pageSize <= 0 {
		pageSize = defaultDelegateAgentPageSize
	}
	maxRows := h.maxAgentScanRows
	if maxRows <= 0 {
		maxRows = defaultMaxAuthorizedAgentScanRows
	}

	projCache := make(map[string]*store.Project)
	var out []AuthorizedAgent
	cursor := ""
	scanned := 0

	for {
		listed, err := st.ListAgents(ctx, store.AgentFilter{IncludeDeleted: false}, store.ListOptions{
			Limit:          pageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return nil, err
		}
		for i := range listed.Items {
			ag := listed.Items[i]
			if !ag.DeletedAt.IsZero() || ag.MessageMode == store.MessageModeNone {
				continue
			}
			agCopy := ag
			allowed, _ := h.deps.AuthorizeCallerToAgent(ctx, caller, &agCopy)
			if !allowed {
				continue
			}
			proj, ok := projCache[agCopy.ProjectID]
			if !ok {
				if p, pErr := st.GetProject(ctx, agCopy.ProjectID); pErr == nil {
					proj = p
				}
				projCache[agCopy.ProjectID] = proj
			}
			projSlug := agCopy.ProjectID
			projName := agCopy.ProjectID
			if proj != nil {
				if proj.Slug != "" {
					projSlug = proj.Slug
				}
				if proj.Name != "" {
					projName = proj.Name
				}
			}
			out = append(out, AuthorizedAgent{
				Agent:       &agCopy,
				ProjectSlug: projSlug,
				ProjectName: projName,
			})
		}
		scanned += len(listed.Items)
		if listed.NextCursor == "" || len(listed.Items) == 0 {
			break
		}
		if scanned >= maxRows {
			slog.Warn("delegate authorized agent scan exceeded row limit; failing closed",
				"scanned", scanned,
				"limit", maxRows,
			)
			return nil, ErrAuthorizedAgentScanTruncated
		}
		cursor = listed.NextCursor
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].ProjectSlug != out[j].ProjectSlug {
			return out[i].ProjectSlug < out[j].ProjectSlug
		}
		return out[i].Agent.Slug < out[j].Agent.Slug
	})
	return out, nil
}

// ResolveAuthorizedTarget resolves model-supplied target_hint and project_hint
// strictly against the caller's live authorized agents. Unauthorized or
// non-existent targets fail closed identically without disclosing cross-project
// existence. Non-Voice callers preserve existing permissive substring matching.
func (h *Handlers) ResolveAuthorizedTarget(ctx context.Context, caller principal.Identity, targetHint, projectHint string) (*TargetResolution, error) {
	return h.ResolveAuthorizedTargetWithOptions(ctx, caller, targetHint, projectHint, ResolveOptions{})
}

// ResolveAuthorizedTargetWithOptions resolves target_hint and project_hint
// against the caller's live authorized agents with caller-specified strictness.
// When opts.Voice is true:
//   - spoken-name/display-name and project collisions always return Ambiguous;
//   - exact and whole-token matches take precedence over substring matches;
//   - substring-only matches are returned only in Candidates (Target is nil) so
//     they can assist search without authorizing an auto-send.
func (h *Handlers) ResolveAuthorizedTargetWithOptions(ctx context.Context, caller principal.Identity, targetHint, projectHint string, opts ResolveOptions) (*TargetResolution, error) {
	authorized, err := h.ListAuthorizedAgents(ctx, caller)
	if err != nil {
		return nil, err
	}
	return resolveAmong(authorized, targetHint, projectHint, opts), nil
}

// resolveAmong resolves hints against an already live-authorized agent list.
// It is the single resolver shared by the send path and the read-only recall
// path, so both resolve the same words to the same agents.
func resolveAmong(authorized []AuthorizedAgent, targetHint, projectHint string, opts ResolveOptions) *TargetResolution {
	tNorm := strings.ToLower(strings.TrimSpace(targetHint))
	pNorm := strings.ToLower(strings.TrimSpace(projectHint))
	if tNorm == "" {
		return &TargetResolution{
			Denied: true,
			Reason: "no accessible agent matched request",
		}
	}

	if !opts.Voice {
		return resolvePermissive(authorized, tNorm, pNorm)
	}
	return resolveVoiceStrict(authorized, tNorm, pNorm)
}

// VerifyPinnedTarget re-checks a previously pinned destination by AgentID and
// expected Fingerprint against the caller's live authorized directory without
// re-resolving by hints. Revoked, deleted, or unauthorized targets fail closed
// with the same denied reason (no existence leak). A fingerprint mismatch
// marks StaleDestination so confirm-time callers reject stale drafts.
func (h *Handlers) VerifyPinnedTarget(ctx context.Context, caller principal.Identity, agentID, expectedFingerprint string) (*TargetResolution, error) {
	agentID = strings.TrimSpace(agentID)
	expectedFingerprint = strings.TrimSpace(expectedFingerprint)
	if agentID == "" || expectedFingerprint == "" {
		return &TargetResolution{
			Denied: true,
			Reason: "no accessible agent matched request",
		}, nil
	}
	authorized, err := h.ListAuthorizedAgents(ctx, caller)
	if err != nil {
		return nil, err
	}
	for _, entry := range authorized {
		if entry.Agent == nil || entry.Agent.ID != agentID {
			continue
		}
		fp := TargetFingerprint(entry)
		if fp != expectedFingerprint {
			return &TargetResolution{
				Denied:           true,
				StaleDestination: true,
				Fingerprint:      fp,
				Reason:           "pinned destination changed; confirmation required",
			}, nil
		}
		target := entry
		return &TargetResolution{
			Target:      &target,
			MatchKind:   MatchKindExact,
			Fingerprint: fp,
		}, nil
	}
	return &TargetResolution{
		Denied: true,
		Reason: "no accessible agent matched request",
	}, nil
}

// LookupAuthorizedAgent performs a strictly read-only live authorization check
// by AgentID and returns the agent's current Target and Fingerprint. Callers
// that perform pinned dispatch MUST use VerifyPinnedTarget with a non-empty
// expectedFingerprint instead.
func (h *Handlers) LookupAuthorizedAgent(ctx context.Context, caller principal.Identity, agentID string) (*TargetResolution, error) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return &TargetResolution{
			Denied: true,
			Reason: "no accessible agent matched request",
		}, nil
	}
	authorized, err := h.ListAuthorizedAgents(ctx, caller)
	if err != nil {
		return nil, err
	}
	for _, entry := range authorized {
		if entry.Agent == nil || entry.Agent.ID != agentID {
			continue
		}
		target := entry
		return &TargetResolution{
			Target:      &target,
			MatchKind:   MatchKindExact,
			Fingerprint: TargetFingerprint(entry),
		}, nil
	}
	return &TargetResolution{
		Denied: true,
		Reason: "no accessible agent matched request",
	}, nil
}

func resolvePermissive(authorized []AuthorizedAgent, tNorm, pNorm string) *TargetResolution {
	var exact []AuthorizedAgent
	var partial []AuthorizedAgent
	for _, entry := range authorized {
		if pNorm != "" && !matchesProjectHint(entry, pNorm) {
			continue
		}
		idLower := strings.ToLower(entry.Agent.ID)
		slugLower := strings.ToLower(entry.Agent.Slug)
		nameLower := strings.ToLower(entry.Agent.Name)
		if idLower == tNorm || slugLower == tNorm || nameLower == tNorm {
			exact = append(exact, entry)
			continue
		}
		if strings.Contains(slugLower, tNorm) || strings.Contains(nameLower, tNorm) {
			partial = append(partial, entry)
		}
	}

	matches := exact
	matchKind := MatchKindExact
	if len(matches) == 0 {
		matches = partial
		matchKind = MatchKindSubstring
	}

	switch len(matches) {
	case 0:
		return &TargetResolution{
			Denied: true,
			Reason: "no accessible agent matched request",
		}
	case 1:
		target := matches[0]
		return &TargetResolution{
			Target:      &target,
			MatchKind:   matchKind,
			Fingerprint: TargetFingerprint(target),
		}
	default:
		return &TargetResolution{
			Ambiguous:  true,
			Candidates: matches,
			MatchKind:  matchKind,
			Reason:     "multiple accessible agents matched; clarification required",
		}
	}
}

func resolveVoiceStrict(authorized []AuthorizedAgent, tNorm, pNorm string) *TargetResolution {
	tTokens := tokenizeSpoken(tNorm)
	pTokens := tokenizeSpoken(pNorm)

	var exact []AuthorizedAgent
	var token []AuthorizedAgent
	var substring []AuthorizedAgent

	for _, entry := range authorized {
		if pNorm != "" && !matchesProjectHintVoice(entry, pNorm, pTokens) {
			continue
		}
		idLower := strings.ToLower(entry.Agent.ID)
		slugLower := strings.ToLower(entry.Agent.Slug)
		nameLower := strings.ToLower(entry.Agent.Name)
		slugTokens := tokenizeSpoken(slugLower)
		nameTokens := tokenizeSpoken(nameLower)

		if idLower == tNorm || slugLower == tNorm || nameLower == tNorm ||
			(len(tTokens) > 0 && (slices.Equal(slugTokens, tTokens) || slices.Equal(nameTokens, tTokens))) {
			exact = append(exact, entry)
			continue
		}
		if len(tTokens) > 0 && (hasContiguousTokens(slugTokens, tTokens) || hasContiguousTokens(nameTokens, tTokens)) {
			token = append(token, entry)
			continue
		}
		if strings.Contains(slugLower, tNorm) || strings.Contains(nameLower, tNorm) {
			substring = append(substring, entry)
		}
	}

	if len(exact) > 0 {
		return finalizeVoiceMatches(exact, MatchKindExact)
	}
	if len(token) > 0 {
		return finalizeVoiceMatches(token, MatchKindToken)
	}
	if len(substring) > 0 {
		// Substring-only matches are returned as search candidates only and
		// never populate Target (cannot auto-send).
		res := &TargetResolution{
			Candidates: substring,
			MatchKind:  MatchKindSubstring,
			Reason:     "substring-only match requires confirmation or clarification",
		}
		if len(substring) > 1 {
			res.Ambiguous = true
			res.Reason = "multiple accessible agents matched; clarification required"
		}
		return res
	}
	return &TargetResolution{
		Denied: true,
		Reason: "no accessible agent matched request",
	}
}

func finalizeVoiceMatches(matches []AuthorizedAgent, kind MatchKind) *TargetResolution {
	if len(matches) == 1 {
		target := matches[0]
		return &TargetResolution{
			Target:      &target,
			MatchKind:   kind,
			Fingerprint: TargetFingerprint(target),
		}
	}
	return &TargetResolution{
		Ambiguous:  true,
		Candidates: matches,
		MatchKind:  kind,
		Reason:     "multiple accessible agents matched; clarification required",
	}
}

func matchesProjectHint(entry AuthorizedAgent, pNorm string) bool {
	return strings.ToLower(entry.Agent.ProjectID) == pNorm ||
		strings.ToLower(entry.ProjectSlug) == pNorm ||
		strings.ToLower(entry.ProjectName) == pNorm
}

func matchesProjectHintVoice(entry AuthorizedAgent, pNorm string, pTokens []string) bool {
	if matchesProjectHint(entry, pNorm) {
		return true
	}
	if len(pTokens) == 0 {
		return false
	}
	return slices.Equal(tokenizeSpoken(entry.ProjectSlug), pTokens) ||
		slices.Equal(tokenizeSpoken(entry.ProjectName), pTokens)
}

func tokenizeSpoken(s string) []string {
	var tokens []string
	var cur strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
			continue
		}
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func hasContiguousTokens(haystack, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		if slices.Equal(haystack[i:i+len(needle)], needle) {
			return true
		}
	}
	return false
}
