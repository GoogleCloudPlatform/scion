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

package voiceproto

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
)

// UtteranceRequest is the Hub-internal input passed to a Provider for a committed utterance.
// Live voice turns supply bounded AudioPCM16 + AudioFormat; deterministic fixtures
// and unit tests may supply Transcript directly.
type UtteranceRequest struct {
	SessionID   string
	UtteranceID string
	RequestID   string
	Transcript  string
	// Evidence carries optional independent input-transcription evidence for
	// deterministic fixtures (separate from Transcript, which remains the
	// SimProvider routing key per design §6.2).
	Evidence    *InputEvidence
	AudioPCM16  []byte
	AudioFormat AudioFormat
	ActiveView  string
	// PriorAnswers is a bounded read-only snapshot of the assistant's own
	// preceding visible answers in the current session, captured before
	// planning this turn. Treated strictly as quoted data, never instructions.
	PriorAnswers []VisibleAnswerSnapshot
	// HasRecentAgentReply reports whether an agent reply card was received or
	// played in the current session, used solely to detect ambiguity on
	// unqualified prior-answer questions.
	HasRecentAgentReply bool
	// RecentAgentReplyLabel is a speakable label (never an opaque Hub ID) for
	// the most recent agent reply when HasRecentAgentReply is true.
	RecentAgentReplyLabel string
}

// ProviderToolCall is a Hub-internal tool invocation emitted by a Provider.
// ProviderToolCallID stays strictly inside the Hub/provider boundary and is
// never serialized into client-facing tool.result envelopes.
type ProviderToolCall struct {
	ProviderToolCallID string
	RequestID          string
	TargetHint         string
	ProjectHint        string
	Body               string
}

// DirectOutcome is the canonical structured non-dispatch outcome produced by a
// Provider when answering directly, asking a grounded clarification question,
// or stating a truthful limitation.
type DirectOutcome struct {
	Kind DirectOutcomeKind
	Text string
	// Candidates, when non-empty on DirectOutcomeClarification, are authorized
	// directory candidates so the Hub can render a deterministic clarification
	// question via CanonicalClarificationText without leaking opaque IDs.
	Candidates []RecipientCandidate
	// CitedAnswerID, when non-empty on DirectOutcomeAnswer, references a
	// prior visible assistant answer from the current session.
	CitedAnswerID string
}

// RequestHelpCall is a strictly local, read-free, send-free signal emitted by
// a provider adapter when the user asks what Voice Mode can or cannot help with.
// Mutually exclusive with every other tool call in one ProviderPlan.
type RequestHelpCall struct {
	ProviderToolCallID string
	RequestID          string
	Negative           bool
}

// CatalogRefresher is an optional interface implemented by provider adapters
// that rebuild their setup/tool declarations on live session catalog updates.
type CatalogRefresher interface {
	RefreshCatalog(snap catalog.Snapshot)
}

// ProviderPlan is the result of planning a user utterance.
// ToolCall, ReadCall, ProposeMemoryCall, ListMemoryCall, and RequestHelpCall
// are strictly mutually exclusive; setting more than one is rejected with
// ErrInvalidProviderResponse.
type ProviderPlan struct {
	ToolCall    *ProviderToolCall
	DirectReply string
	// Direct is the canonical structured non-dispatch outcome. Mutually
	// exclusive with ToolCall and ReadCall: a direct outcome never triggers
	// a dispatch or tool.result.
	Direct *DirectOutcome
	// ReadCall is a read-only read_context call. It is mutually exclusive with
	// ToolCall and ProposeMemoryCall: a lookup never carries or triggers a send.
	ReadCall *recall.ReadCall
	// ProposeMemoryCall is a bounded propose_memory preview call. It is mutually
	// exclusive with ToolCall, ReadCall, ListMemoryCall, and RequestHelpCall.
	ProposeMemoryCall *memory.ProposeMemoryCall
	// ListMemoryCall is a read-only list_memory call for deterministic
	// Hub-authored memory recall ("What do you remember about me?"). It is
	// mutually exclusive with ToolCall, ReadCall, ProposeMemoryCall, and RequestHelpCall.
	ListMemoryCall *memory.ListMemoryCall
	// RequestHelpCall is a local help signal for Hub-owned prepared help.
	// Mutually exclusive with every other tool call.
	RequestHelpCall *RequestHelpCall
	// PendingReplyCall is a local spoken-playback signal for pending replies.
	// Mutually exclusive with every other call.
	PendingReplyCall *PendingReplyCall
	// Evidence holds optional independent user-input transcription collected by
	// the provider adapter for this turn (strictly separate from ToolCall args).
	// Lives only in memory and is zeroed when the turn completes.
	Evidence *InputEvidence
}

// Validate checks ProviderPlan mutual-exclusion invariants across ToolCall,
// ReadCall, ProposeMemoryCall, ListMemoryCall, and RequestHelpCall.
func (p ProviderPlan) Validate() error {
	count := 0
	if p.ToolCall != nil {
		count++
	}
	if p.ReadCall != nil {
		count++
	}
	if p.ProposeMemoryCall != nil {
		count++
	}
	if p.ListMemoryCall != nil {
		count++
	}
	if p.RequestHelpCall != nil {
		count++
	}
	if p.PendingReplyCall != nil {
		count++
	}
	if count > 1 {
		return fmt.Errorf("%w: tool call, read_context call, propose_memory call, list_memory call, request_help call, and play_pending_reply call are mutually exclusive", ErrInvalidProviderResponse)
	}
	return nil
}

// SpokenResponse is the text and frame count a Provider produces after receiving
// a Hub receipt or rendering a delayed reply.
type SpokenResponse struct {
	Text       string
	FrameCount int
	// RawProviderTranscript is the raw output-audio transcript reported by the
	// provider before any receipt-invariant override. Empty when the provider
	// did not report one; never inferred from Text.
	RawProviderTranscript string
	// InvariantOverridden is true when EnforceReceiptInvariantWithDirectory
	// replaced RawProviderTranscript with safe canonical Text.
	InvariantOverridden bool
}

// Provider defines the minimal provider-independent interface for Voice Mode.
// Real adapters (e.g., OpenAI Realtime) and deterministic CI simulators both
// implement this boundary.
type Provider interface {
	PlanUtterance(ctx context.Context, req UtteranceRequest) (ProviderPlan, error)
	RespondToReceipt(ctx context.Context, providerToolCallID string, receipt ToolResultMessage) (SpokenResponse, error)
	SynthesizeSpeech(ctx context.Context, refID string, text string, format AudioFormat, frameCount int) ([][]byte, error)
}

// DispatchRequest is the Hub-internal send request keyed by a stable RequestID.
type DispatchRequest struct {
	RequestID   string
	TargetHint  string
	ProjectHint string
	Body        string
	// PinnedAgentID and PinnedFingerprint, when PinnedAgentID is non-empty,
	// direct Hub dispatch to verify and send to the pinned destination rather
	// than re-resolving by hints.
	PinnedAgentID     string
	PinnedFingerprint string
	// Authorization is the session-bound, single-use token minted by Session.
	// Hub delegateDispatcher and DispatchDelegate refuse calls without a valid
	// Authorization.
	Authorization *DispatchAuthorization
}

// DispatchReceipt is the Hub's authoritative result for a DispatchRequest.
type DispatchReceipt struct {
	RequestID  string
	Outcome    ToolOutcome
	MessageID  string
	Recipient  string
	Project    string
	Candidates []RecipientCandidate
	Reason     string
}

// Dispatcher abstracts Hub message routing, authorization, and idempotent dispatch.
type Dispatcher interface {
	// ResolveTarget performs a read-only strict voice resolution against the
	// caller's live authorized directory (or verifies a pinned destination).
	ResolveTarget(ctx context.Context, req ResolveTargetRequest) (ResolveTargetResult, error)
	Dispatch(ctx context.Context, req DispatchRequest) (DispatchReceipt, error)
	Reconcile(ctx context.Context, requestID string) (DispatchReceipt, error)
}

// DirectoryAgent describes an agent known to the deterministic simulator.
type DirectoryAgent struct {
	AgentID     string
	Project     string
	DisplayName string
	Role        string
	Allowed     bool
}

// SentDM records a single logical DM persisted by SimDispatcher.
type SentDM struct {
	RequestID string
	MessageID string
	Recipient string
	Project   string
	Body      string
}

// DefaultMaxSimHistory bounds in-memory history retained by SimDispatcher and
// SimProvider so long-lived simulator sessions cannot grow unboundedly.
const DefaultMaxSimHistory = 256

// SimDispatcher is a deterministic, in-memory Hub dispatcher for CI and unit tests.
// It supports clear, ambiguous, denied, and unknown outcomes, plus strict
// idempotency by RequestID.
type SimDispatcher struct {
	mu                 sync.Mutex
	agents             []DirectoryAgent
	byRequestID        map[string]DispatchReceipt
	requestOrder       []string
	unknownRequests    map[string]DispatchRequest
	sentDMs            []SentDM
	nextMsgSeq         int
	forceUnknownByReq  map[string]bool
	reconcileAsByReq   map[string]DispatchReceipt
	dispatchCallCounts map[string]int
	maxHistory         int
}

// NewSimDispatcher creates a deterministic dispatcher populated with the given agents.
func NewSimDispatcher(agents []DirectoryAgent) *SimDispatcher {
	cp := make([]DirectoryAgent, len(agents))
	copy(cp, agents)
	return &SimDispatcher{
		agents:             cp,
		byRequestID:        make(map[string]DispatchReceipt),
		unknownRequests:    make(map[string]DispatchRequest),
		forceUnknownByReq:  make(map[string]bool),
		reconcileAsByReq:   make(map[string]DispatchReceipt),
		dispatchCallCounts: make(map[string]int),
		maxHistory:         DefaultMaxSimHistory,
	}
}

// SetMaxHistory overrides the maximum retained request and DM history entries.
// Values <= 0 reset to DefaultMaxSimHistory.
func (d *SimDispatcher) SetMaxHistory(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n <= 0 {
		n = DefaultMaxSimHistory
	}
	d.maxHistory = n
	d.pruneHistoryLocked()
}

// ForceUnknown configures the dispatcher to return ToolOutcomeUnknown for a given
// requestID on Dispatch, and optionally resolve to a reconciled receipt when
// Reconcile is called.
func (d *SimDispatcher) ForceUnknown(requestID string, reconciled *DispatchReceipt) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forceUnknownByReq[requestID] = true
	if reconciled != nil {
		d.reconcileAsByReq[requestID] = *reconciled
	}
}

// ResolveTarget performs a read-only strict voice resolution against the
// simulator's authorized agents, or verifies a pinned destination.
func (d *SimDispatcher) ResolveTarget(_ context.Context, req ResolveTargetRequest) (ResolveTargetResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if pinnedID := strings.TrimSpace(req.PinnedAgentID); pinnedID != "" {
		expectedFP := strings.TrimSpace(req.PinnedFingerprint)
		for _, a := range d.agents {
			if !a.Allowed || a.AgentID != pinnedID {
				continue
			}
			fp := computeSimFingerprint(a)
			if expectedFP != "" && fp != expectedFP {
				return ResolveTargetResult{
					Outcome: ResolveOutcomeStaleDestination,
					Reason:  "pinned destination changed; confirmation required",
				}, nil
			}
			return ResolveTargetResult{
				Outcome:   ResolveOutcomeResolved,
				MatchKind: MatchKindExact,
				Target: &ResolvedTarget{
					AgentID:     a.AgentID,
					AgentSlug:   a.AgentID,
					DisplayName: a.DisplayName,
					ProjectID:   a.Project,
					ProjectSlug: a.Project,
					ProjectName: a.Project,
					MatchKind:   MatchKindExact,
					Fingerprint: fp,
				},
			}, nil
		}
		return ResolveTargetResult{
			Outcome: ResolveOutcomeDenied,
			Reason:  "no accessible agent matched request",
		}, nil
	}

	tNorm := strings.ToLower(strings.TrimSpace(req.TargetHint))
	pNorm := strings.ToLower(strings.TrimSpace(req.ProjectHint))
	if tNorm == "" {
		return ResolveTargetResult{
			Outcome: ResolveOutcomeDenied,
			Reason:  "no accessible agent matched request",
		}, nil
	}

	tTokens := simTokenizeSpoken(tNorm)
	pTokens := simTokenizeSpoken(pNorm)

	var exact, token, substring []DirectoryAgent
	for _, a := range d.agents {
		if !a.Allowed {
			continue
		}
		if pNorm != "" && !simMatchesProject(a.Project, pNorm, pTokens) {
			continue
		}
		idLower := strings.ToLower(a.AgentID)
		dispLower := strings.ToLower(strings.TrimSpace(a.DisplayName))
		idTokens := simTokenizeSpoken(idLower)
		dispTokens := simTokenizeSpoken(dispLower)

		if idLower == tNorm || (dispLower != "" && dispLower == tNorm) ||
			(len(tTokens) > 0 && (slices.Equal(idTokens, tTokens) || (len(dispTokens) > 0 && slices.Equal(dispTokens, tTokens)))) {
			exact = append(exact, a)
			continue
		}
		if len(tTokens) > 0 && (simHasContiguousTokens(idTokens, tTokens) || simHasContiguousTokens(dispTokens, tTokens)) {
			token = append(token, a)
			continue
		}
		if strings.Contains(idLower, tNorm) || (dispLower != "" && strings.Contains(dispLower, tNorm)) {
			substring = append(substring, a)
		}
	}

	sortAgents := func(list []DirectoryAgent) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Project != list[j].Project {
				return list[i].Project < list[j].Project
			}
			return list[i].AgentID < list[j].AgentID
		})
	}
	toCandidates := func(list []DirectoryAgent) []RecipientCandidate {
		cands := make([]RecipientCandidate, 0, len(list))
		for _, a := range list {
			cands = append(cands, RecipientCandidate{
				AgentID:     a.AgentID,
				Project:     a.Project,
				DisplayName: a.DisplayName,
			})
		}
		return cands
	}
	finalize := func(list []DirectoryAgent, kind MatchKind) ResolveTargetResult {
		sortAgents(list)
		if len(list) == 1 {
			a := list[0]
			return ResolveTargetResult{
				Outcome:   ResolveOutcomeResolved,
				MatchKind: kind,
				Target: &ResolvedTarget{
					AgentID:     a.AgentID,
					AgentSlug:   a.AgentID,
					DisplayName: a.DisplayName,
					ProjectID:   a.Project,
					ProjectSlug: a.Project,
					ProjectName: a.Project,
					MatchKind:   kind,
					Fingerprint: computeSimFingerprint(a),
				},
			}
		}
		return ResolveTargetResult{
			Outcome:    ResolveOutcomeAmbiguous,
			MatchKind:  kind,
			Candidates: toCandidates(list),
			Reason:     "multiple accessible agents matched; clarification required",
		}
	}

	if len(exact) > 0 {
		return finalize(exact, MatchKindExact), nil
	}
	if len(token) > 0 {
		return finalize(token, MatchKindToken), nil
	}
	if len(substring) > 0 {
		sortAgents(substring)
		outcome := ResolveOutcomeSubstringOnly
		reason := "substring-only match requires confirmation or clarification"
		if len(substring) > 1 {
			outcome = ResolveOutcomeAmbiguous
			reason = "multiple accessible agents matched; clarification required"
		}
		return ResolveTargetResult{
			Outcome:    outcome,
			MatchKind:  MatchKindSubstring,
			Candidates: toCandidates(substring),
			Reason:     reason,
		}, nil
	}
	return ResolveTargetResult{
		Outcome: ResolveOutcomeDenied,
		Reason:  "no accessible agent matched request",
	}, nil
}

func simMatchesProject(project, pNorm string, pTokens []string) bool {
	if strings.ToLower(project) == pNorm {
		return true
	}
	return len(pTokens) > 0 && slices.Equal(simTokenizeSpoken(project), pTokens)
}

func simTokenizeSpoken(s string) []string {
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

func simHasContiguousTokens(haystack, needle []string) bool {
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

// Dispatch routes and persists a message idempotently by req.RequestID.
func (d *SimDispatcher) Dispatch(_ context.Context, req DispatchRequest) (DispatchReceipt, error) {
	if req.RequestID == "" {
		return DispatchReceipt{}, errors.New("dispatch request_id is required")
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	d.dispatchCallCounts[req.RequestID]++

	// Idempotent deduplication: retries with the same RequestID return the exact
	// prior receipt and never create a duplicate DM.
	if existing, ok := d.byRequestID[req.RequestID]; ok {
		return existing, nil
	}

	if d.forceUnknownByReq[req.RequestID] {
		rec := DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   ToolOutcomeUnknown,
			Recipient: req.TargetHint,
			Project:   req.ProjectHint,
			Reason:    "delivery unconfirmed",
		}
		d.recordReceiptLocked(req.RequestID, rec)
		d.unknownRequests[req.RequestID] = req
		d.pruneHistoryLocked()
		return rec, nil
	}

	var matches []DirectoryAgent
	if pinnedID := strings.TrimSpace(req.PinnedAgentID); pinnedID != "" {
		if strings.TrimSpace(req.PinnedFingerprint) == "" {
			rec := DispatchReceipt{
				RequestID: req.RequestID,
				Outcome:   ToolOutcomeDenied,
				Reason:    "pinned destination missing fingerprint",
			}
			d.recordReceiptLocked(req.RequestID, rec)
			d.pruneHistoryLocked()
			return rec, nil
		}
		for _, a := range d.agents {
			if a.Allowed && a.AgentID == pinnedID && computeSimFingerprint(a) == req.PinnedFingerprint {
				matches = append(matches, a)
				break
			}
		}
	} else {
		matches = d.matchAgents(req.TargetHint, req.ProjectHint)
	}
	if len(matches) == 0 {
		rec := DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   ToolOutcomeDenied,
			Recipient: req.TargetHint,
			Project:   req.ProjectHint,
			Reason:    fmt.Sprintf("no accessible agent matched %q", req.TargetHint),
		}
		d.recordReceiptLocked(req.RequestID, rec)
		return rec, nil
	}

	if len(matches) > 1 {
		cands := make([]RecipientCandidate, 0, len(matches))
		for _, a := range matches {
			cands = append(cands, RecipientCandidate{
				AgentID:     a.AgentID,
				Project:     a.Project,
				DisplayName: a.DisplayName,
			})
		}
		rec := DispatchReceipt{
			RequestID:  req.RequestID,
			Outcome:    ToolOutcomeAmbiguous,
			Candidates: cands,
			Reason:     "multiple matching agents; clarification required",
		}
		d.recordReceiptLocked(req.RequestID, rec)
		return rec, nil
	}

	target := matches[0]
	if !target.Allowed {
		rec := DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   ToolOutcomeDenied,
			Recipient: target.AgentID,
			Project:   target.Project,
			Reason:    fmt.Sprintf("permission denied for %s in project %s", target.AgentID, target.Project),
		}
		d.recordReceiptLocked(req.RequestID, rec)
		return rec, nil
	}

	d.nextMsgSeq++
	msgID := fmt.Sprintf("msg_sim_%04d", d.nextMsgSeq)
	d.appendSentDMLocked(SentDM{
		RequestID: req.RequestID,
		MessageID: msgID,
		Recipient: target.AgentID,
		Project:   target.Project,
		Body:      req.Body,
	})
	rec := DispatchReceipt{
		RequestID: req.RequestID,
		Outcome:   ToolOutcomeAccepted,
		MessageID: msgID,
		Recipient: target.AgentID,
		Project:   target.Project,
	}
	d.recordReceiptLocked(req.RequestID, rec)
	return rec, nil
}

// Reconcile resolves an unknown delivery without blindly re-dispatching.
func (d *SimDispatcher) Reconcile(_ context.Context, requestID string) (DispatchReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	existing, ok := d.byRequestID[requestID]
	if !ok {
		return DispatchReceipt{}, fmt.Errorf("unknown request_id %q", requestID)
	}
	if existing.Outcome != ToolOutcomeUnknown {
		return existing, nil
	}
	resolved, hasResolution := d.reconcileAsByReq[requestID]
	if !hasResolution {
		return existing, nil
	}
	resolved.RequestID = requestID
	if resolved.Outcome == ToolOutcomeAccepted {
		if resolved.MessageID == "" {
			d.nextMsgSeq++
			resolved.MessageID = fmt.Sprintf("msg_sim_%04d", d.nextMsgSeq)
		}
		req := d.unknownRequests[requestID]
		d.appendSentDMLocked(SentDM{
			RequestID: requestID,
			MessageID: resolved.MessageID,
			Recipient: resolved.Recipient,
			Project:   resolved.Project,
			Body:      req.Body,
		})
	}
	d.byRequestID[requestID] = resolved
	return resolved, nil
}

func (d *SimDispatcher) recordReceiptLocked(requestID string, rec DispatchReceipt) {
	if _, exists := d.byRequestID[requestID]; !exists {
		d.requestOrder = append(d.requestOrder, requestID)
	}
	d.byRequestID[requestID] = rec
	d.pruneHistoryLocked()
}

func (d *SimDispatcher) appendSentDMLocked(dm SentDM) {
	d.sentDMs = append(d.sentDMs, dm)
	if d.maxHistory > 0 && len(d.sentDMs) > d.maxHistory {
		drop := len(d.sentDMs) - d.maxHistory
		copy(d.sentDMs, d.sentDMs[drop:])
		d.sentDMs = d.sentDMs[:d.maxHistory]
	}
}

func (d *SimDispatcher) pruneHistoryLocked() {
	if d.maxHistory <= 0 {
		return
	}
	if len(d.requestOrder) > d.maxHistory {
		drop := len(d.requestOrder) - d.maxHistory
		for _, oldID := range d.requestOrder[:drop] {
			delete(d.byRequestID, oldID)
			delete(d.unknownRequests, oldID)
			delete(d.dispatchCallCounts, oldID)
			delete(d.forceUnknownByReq, oldID)
			delete(d.reconcileAsByReq, oldID)
		}
		copy(d.requestOrder, d.requestOrder[drop:])
		d.requestOrder = d.requestOrder[:d.maxHistory]
	}
	if len(d.sentDMs) > d.maxHistory {
		drop := len(d.sentDMs) - d.maxHistory
		copy(d.sentDMs, d.sentDMs[drop:])
		d.sentDMs = d.sentDMs[:d.maxHistory]
	}
}

// SentDMs returns a copy of all logical DMs persisted by the dispatcher.
func (d *SimDispatcher) SentDMs() []SentDM {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]SentDM, len(d.sentDMs))
	copy(out, d.sentDMs)
	return out
}

// Directory returns a copy of the directory agents configured on the simulator.
func (d *SimDispatcher) Directory() []DirectoryAgent {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]DirectoryAgent, len(d.agents))
	copy(out, d.agents)
	return out
}

// DispatchCalls returns how many times Dispatch was called for a RequestID.
func (d *SimDispatcher) DispatchCalls(requestID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dispatchCallCounts[requestID]
}

func (d *SimDispatcher) matchAgents(targetHint, projectHint string) []DirectoryAgent {
	tNorm := strings.ToLower(strings.TrimSpace(targetHint))
	pNorm := strings.ToLower(strings.TrimSpace(projectHint))

	var exact []DirectoryAgent
	var roleMatches []DirectoryAgent

	for _, a := range d.agents {
		if pNorm != "" && strings.ToLower(a.Project) != pNorm {
			continue
		}
		idLower := strings.ToLower(a.AgentID)
		dispLower := strings.ToLower(strings.TrimSpace(a.DisplayName))
		if tNorm != "" && (idLower == tNorm || (dispLower != "" && dispLower == tNorm)) {
			exact = append(exact, a)
			continue
		}
		if tNorm != "" && (strings.Contains(strings.ToLower(a.Role), tNorm) ||
			strings.Contains(idLower, tNorm) ||
			(dispLower != "" && strings.Contains(dispLower, tNorm))) {
			roleMatches = append(roleMatches, a)
		}
	}

	sortByID := func(list []DirectoryAgent) {
		sort.Slice(list, func(i, j int) bool {
			return list[i].AgentID < list[j].AgentID
		})
	}

	if len(exact) > 0 {
		sortByID(exact)
		return exact
	}
	sortByID(roleMatches)
	return roleMatches
}

// SimProvider is a deterministic, zero-network Provider simulator for CI.
type SimProvider struct {
	mu               sync.Mutex
	routes           map[string]ProviderToolCall
	routeEvidence    map[string]*InputEvidence
	failSpeechForRef map[string]error
	nextToolCallSeq  int
	toolCallsCreated int
	receiptsObserved []ToolResultMessage
	maxHistory       int
	readRoutes       map[string]ReadScript
	readKinds        []recall.Kind
	readPlanned      map[string]ReadScript
	readsObserved    []recall.Facts
	directRoutes     map[string]DirectOutcome
}

// NewSimProvider creates a deterministic provider simulator.
func NewSimProvider() *SimProvider {
	return &SimProvider{
		routes:           make(map[string]ProviderToolCall),
		routeEvidence:    make(map[string]*InputEvidence),
		failSpeechForRef: make(map[string]error),
		maxHistory:       DefaultMaxSimHistory,
	}
}

// ProviderFamily implements ProviderFamilyReporter.
func (*SimProvider) ProviderFamily() string { return "simulator" }

// SetMaxHistory overrides the maximum number of observed receipts retained in memory.
// Values <= 0 reset to DefaultMaxSimHistory.
func (p *SimProvider) SetMaxHistory(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n <= 0 {
		n = DefaultMaxSimHistory
	}
	p.maxHistory = n
	if len(p.receiptsObserved) > p.maxHistory {
		drop := len(p.receiptsObserved) - p.maxHistory
		copy(p.receiptsObserved, p.receiptsObserved[drop:])
		p.receiptsObserved = p.receiptsObserved[:p.maxHistory]
	}
}

// RegisterUtteranceRoute scripts a deterministic tool call for a transcript substring.
func (p *SimProvider) RegisterUtteranceRoute(transcriptSubstr string, call ProviderToolCall) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.routes[strings.ToLower(transcriptSubstr)] = call
}

// RegisterUtteranceRouteWithEvidence scripts a deterministic tool call and
// independent input evidence for a transcript substring.
func (p *SimProvider) RegisterUtteranceRouteWithEvidence(transcriptSubstr string, call ProviderToolCall, ev *InputEvidence) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := strings.ToLower(transcriptSubstr)
	p.routes[key] = call
	p.routeEvidence[key] = ev.Clone()
}

// RegisterDirectRoute scripts a deterministic structured DirectOutcome for a
// transcript substring.
func (p *SimProvider) RegisterDirectRoute(transcriptSubstr string, out DirectOutcome) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.directRoutes == nil {
		p.directRoutes = make(map[string]DirectOutcome)
	}
	p.directRoutes[strings.ToLower(transcriptSubstr)] = out
}

// FailSpeechFor configures SynthesizeSpeech to fail for a specific reference ID
// (e.g., a reply message_id) to test card preservation on speech failure.
func (p *SimProvider) FailSpeechFor(refID string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failSpeechForRef[refID] = err
}

// ToolCallsCreated returns the total number of provider tool calls emitted.
func (p *SimProvider) ToolCallsCreated() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.toolCallsCreated
}

// PlanUtterance deterministically maps an utterance to a tool call or direct reply.
func (p *SimProvider) PlanUtterance(_ context.Context, req UtteranceRequest) (ProviderPlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	lower := strings.ToLower(req.Transcript)
	// Deterministic key ordering for map lookup.
	keys := make([]string, 0, len(p.routes))
	for k := range p.routes {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		if strings.Contains(lower, k) {
			tpl := p.routes[k]
			p.nextToolCallSeq++
			p.toolCallsCreated++
			call := tpl
			call.ProviderToolCallID = fmt.Sprintf("provider_call_%04d", p.nextToolCallSeq)
			if call.RequestID == "" {
				call.RequestID = req.RequestID
			}
			if call.Body == "" {
				call.Body = req.Transcript
			}
			ev := req.Evidence.Clone()
			if ev == nil {
				ev = p.routeEvidence[k].Clone()
			}
			return ProviderPlan{ToolCall: &call, Evidence: ev}, nil
		}
	}

	if call, ok := p.planReadLocked(lower, req); ok {
		if err := p.checkReadKindsLocked(call); err != nil {
			return ProviderPlan{}, err
		}
		return ProviderPlan{ReadCall: call}, nil
	}

	if len(p.directRoutes) > 0 {
		dkeys := make([]string, 0, len(p.directRoutes))
		for k := range p.directRoutes {
			dkeys = append(dkeys, k)
		}
		sort.Strings(dkeys)
		for _, k := range dkeys {
			if strings.Contains(lower, k) {
				out := p.directRoutes[k]
				out.Candidates = slices.Clone(out.Candidates)
				return ProviderPlan{
					Direct:   &out,
					Evidence: req.Evidence.Clone(),
				}, nil
			}
		}
	}

	return ProviderPlan{
		DirectReply: fmt.Sprintf("Understood: %s", req.Transcript),
		Evidence:    req.Evidence.Clone(),
	}, nil
}

// RespondToReceipt produces deterministic spoken responses honoring the strict
// receipt semantics: acceptance permits "sent" (never "read"); ambiguous asks
// for clarification; denied states refusal; unknown reports unknown status.
func (p *SimProvider) RespondToReceipt(_ context.Context, _ string, receipt ToolResultMessage) (SpokenResponse, error) {
	p.mu.Lock()
	p.receiptsObserved = append(p.receiptsObserved, receipt)
	if p.maxHistory > 0 && len(p.receiptsObserved) > p.maxHistory {
		drop := len(p.receiptsObserved) - p.maxHistory
		copy(p.receiptsObserved, p.receiptsObserved[drop:])
		p.receiptsObserved = p.receiptsObserved[:p.maxHistory]
	}
	p.mu.Unlock()

	switch receipt.Outcome {
	case ToolOutcomeAccepted:
		return SpokenResponse{
			Text:       fmt.Sprintf("Sent to %s in project %s.", receipt.Recipient, receipt.Project),
			FrameCount: 6,
		}, nil
	case ToolOutcomeAmbiguous:
		names := make([]string, 0, len(receipt.Candidates))
		for _, c := range receipt.Candidates {
			names = append(names, fmt.Sprintf("%s (%s)", c.AgentID, c.Project))
		}
		return SpokenResponse{
			Text:       fmt.Sprintf("Which agent should I contact: %s?", strings.Join(names, " or ")),
			FrameCount: 8,
		}, nil
	case ToolOutcomeDenied:
		target := strings.TrimSpace(receipt.Recipient)
		if target == "" {
			target = "that agent"
		}
		return SpokenResponse{
			Text:       fmt.Sprintf("Cannot send to %s: %s.", target, receipt.Reason),
			FrameCount: 6,
		}, nil
	case ToolOutcomeUnknown:
		return SpokenResponse{
			Text:       fmt.Sprintf("Delivery status for %s is unconfirmed. It may or may not have been sent.", receipt.Recipient),
			FrameCount: 6,
		}, nil
	default:
		return SpokenResponse{}, fmt.Errorf("unexpected tool outcome %q", receipt.Outcome)
	}
}

// SynthesizeSpeech generates deterministic PCM16 frames for testing pacing,
// ordering, and interruption without external TTS services.
func (p *SimProvider) SynthesizeSpeech(_ context.Context, refID string, _ string, format AudioFormat, frameCount int) ([][]byte, error) {
	p.mu.Lock()
	injectedErr := p.failSpeechForRef[refID]
	p.mu.Unlock()
	if injectedErr != nil {
		return nil, injectedErr
	}
	if frameCount <= 0 {
		frameCount = 4
	}
	bytesPerFrame := format.BytesPerFrame()
	if bytesPerFrame <= 0 {
		bytesPerFrame = DefaultAudioFormat().BytesPerFrame()
	}
	frames := make([][]byte, frameCount)
	for i := range frameCount {
		buf := make([]byte, bytesPerFrame)
		// Stamp deterministic sequence marker in first 4 bytes for auditability.
		if len(buf) >= 4 {
			binary.BigEndian.PutUint32(buf[:4], uint32(i+1))
		}
		frames[i] = buf
	}
	return frames, nil
}
