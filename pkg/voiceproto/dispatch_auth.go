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
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
)

// DispatchAuthorityKind identifies the valid pre-send authority that authorized
// a Voice Mode dispatch. Recent agent, directory match, active project, and
// model confidence are intentionally not authorities and have no value here.
type DispatchAuthorityKind string

const (
	// AuthoritySpeech authorizes a dispatch whose recipient and content were
	// grounded in sealed user-input evidence for the current turn.
	AuthoritySpeech DispatchAuthorityKind = "speech"
	// AuthorityUIGesture authorizes a dispatch triggered by a server-held UI
	// gesture (never a client-supplied destination).
	AuthorityUIGesture DispatchAuthorityKind = "ui_gesture"
	// AuthorityDraftConfirmed authorizes a dispatch from a single-use consumed
	// draft revision.
	AuthorityDraftConfirmed DispatchAuthorityKind = "draft_confirmed"
)

// Valid reports whether k is one of the recognized dispatch authority kinds.
func (k DispatchAuthorityKind) Valid() bool {
	switch k {
	case AuthoritySpeech, AuthorityUIGesture, AuthorityDraftConfirmed:
		return true
	default:
		return false
	}
}

// DispatchAuthorization is an unforgeable, single-use, session-bound token
// minted exclusively inside pkg/voiceproto by Session before invoking
// Dispatcher.Dispatch. All fields are unexported so external packages cannot
// fabricate a valid authorization; zero values fail Valid().
type DispatchAuthorization struct {
	kind      DispatchAuthorityKind
	sessionID string
	requestID string
	agentID   string
	nonce     [16]byte
	minted    bool
}

// Valid reports whether a was genuinely minted by a Session with valid fields
// and a non-zero cryptographic nonce.
func (a *DispatchAuthorization) Valid() bool {
	if a == nil || !a.minted {
		return false
	}
	if !a.kind.Valid() || a.sessionID == "" || a.requestID == "" {
		return false
	}
	var zero [16]byte
	return a.nonce != zero
}

// Kind returns the authority kind that authorized the dispatch.
func (a *DispatchAuthorization) Kind() DispatchAuthorityKind {
	if a == nil {
		return ""
	}
	return a.kind
}

// SessionID returns the voice session ID to which this token is bound.
func (a *DispatchAuthorization) SessionID() string {
	if a == nil {
		return ""
	}
	return a.sessionID
}

// RequestID returns the server-assigned request ID to which this token is bound.
func (a *DispatchAuthorization) RequestID() string {
	if a == nil {
		return ""
	}
	return a.requestID
}

// AgentID returns the pinned target agent ID when bound at authorization time
// (empty when not pinned).
func (a *DispatchAuthorization) AgentID() string {
	if a == nil {
		return ""
	}
	return a.agentID
}

// Nonce returns the per-mint 128-bit single-use nonce.
func (a *DispatchAuthorization) Nonce() [16]byte {
	if a == nil {
		return [16]byte{}
	}
	return a.nonce
}

// ErrDispatchAuthorizationMint indicates the session could not mint a valid
// dispatch authorization token.
var ErrDispatchAuthorizationMint = errors.New("unable to mint dispatch authorization")

// mintDispatchAuthorization mints a fresh single-use, session-bound
// DispatchAuthorization. Only Session (inside pkg/voiceproto) can mint tokens.
func (s *Session) mintDispatchAuthorization(kind DispatchAuthorityKind, requestID, agentID string) (*DispatchAuthorization, error) {
	if s == nil || s.sessionID == "" || !kind.Valid() || requestID == "" {
		return nil, ErrDispatchAuthorizationMint
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDispatchAuthorizationMint, err)
	}
	var zero [16]byte
	if nonce == zero {
		return nil, ErrDispatchAuthorizationMint
	}
	return &DispatchAuthorization{
		kind:      kind,
		sessionID: s.sessionID,
		requestID: requestID,
		agentID:   agentID,
		nonce:     nonce,
		minted:    true,
	}, nil
}

// MatchKind classifies how a target hint matched an authorized agent.
type MatchKind string

const (
	MatchKindNone      MatchKind = ""
	MatchKindExact     MatchKind = "exact"
	MatchKindToken     MatchKind = "token"
	MatchKindSubstring MatchKind = "substring"
)

// ResolveTargetRequest asks a Dispatcher to resolve a target/project hint
// read-only against the caller's live authorized directory, or to verify a
// previously pinned destination by AgentID + Fingerprint.
type ResolveTargetRequest struct {
	TargetHint  string
	ProjectHint string
	// PinnedAgentID and PinnedFingerprint, when PinnedAgentID is non-empty,
	// verify a previously pinned destination rather than re-resolving by hints.
	PinnedAgentID     string
	PinnedFingerprint string
}

// ResolvedTarget is a live-authorized destination resolved read-only before
// dispatch.
type ResolvedTarget struct {
	AgentID     string
	AgentSlug   string
	DisplayName string
	ProjectID   string
	ProjectSlug string
	ProjectName string
	MatchKind   MatchKind
	Fingerprint string
}

// ResolveTargetOutcome classifies the read-only resolution result.
type ResolveTargetOutcome string

const (
	ResolveOutcomeResolved         ResolveTargetOutcome = "resolved"
	ResolveOutcomeDenied           ResolveTargetOutcome = "denied"
	ResolveOutcomeAmbiguous        ResolveTargetOutcome = "ambiguous"
	ResolveOutcomeSubstringOnly    ResolveTargetOutcome = "substring_only"
	ResolveOutcomeStaleDestination ResolveTargetOutcome = "stale_destination"
)

// ResolveTargetResult is the read-only outcome of Dispatcher.ResolveTarget.
type ResolveTargetResult struct {
	Outcome    ResolveTargetOutcome
	Target     *ResolvedTarget
	Candidates []RecipientCandidate
	MatchKind  MatchKind
	Reason     string
}

// computeSimFingerprint computes a deterministic destination fingerprint for
// SimDispatcher targets matching the length-prefixed encoding used by delegate.
func computeSimFingerprint(a DirectoryAgent) string {
	h := sha256.New()
	for _, field := range []string{a.AgentID, a.AgentID, a.DisplayName, a.Project, a.Project, a.Project} {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(field), field)
	}
	return hex.EncodeToString(h.Sum(nil))
}
