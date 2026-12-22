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

package ground

// MaxEvidenceBytes caps the byte length of Evidence.Text and Call.Body
// accepted by Decide before any scanning or tokenization, bounding CPU/memory
// on adversarial inputs.
const MaxEvidenceBytes = 8 * 1024

// Origin identifies what initiated a proposed send.
type Origin string

const (
	OriginSpeech         Origin = "speech"
	OriginUIGesture      Origin = "ui_gesture"
	OriginDraftConfirmed Origin = "draft_confirmed"
)

// VerdictKind is the decision produced by Decide.
type VerdictKind string

const (
	VerdictSend              VerdictKind = "send"
	VerdictDraft             VerdictKind = "draft"
	VerdictAskRecipient      VerdictKind = "ask_recipient"
	VerdictAskBody           VerdictKind = "ask_body"
	VerdictQuiet             VerdictKind = "quiet"
	VerdictNoticeNothingSent VerdictKind = "notice_nothing_sent"
)

// Reason is a fixed, loggable category explaining a Verdict. It never contains
// transcript text or model-only recipient guesses.
type Reason string

const (
	ReasonGrounded             Reason = "grounded"
	ReasonVerbatimMatch        Reason = "verbatim_match"
	ReasonUIGesture            Reason = "ui_gesture"
	ReasonDraftConfirmed       Reason = "draft_confirmed"
	ReasonUnknownOrigin        Reason = "unknown_origin"
	ReasonMissingEvidence      Reason = "missing_evidence"
	ReasonPartialEvidence      Reason = "partial_evidence"
	ReasonConflictingEvidence  Reason = "conflicting_evidence"
	ReasonCanceledEvidence     Reason = "canceled_evidence"
	ReasonNoIntent             Reason = "no_intent"
	ReasonQuotedOrExample      Reason = "quoted_or_example"
	ReasonWithdrawn            Reason = "withdrawn"
	ReasonRecipientNotGrounded Reason = "recipient_not_grounded"
	ReasonRecipientInQuote     Reason = "recipient_in_quote"
	ReasonRecipientAmbiguous   Reason = "recipient_ambiguous"
	ReasonRecipientDenied      Reason = "recipient_denied"
	ReasonRecipientMismatch    Reason = "recipient_mismatch"
	ReasonMaterialMismatch     Reason = "material_mismatch"
	ReasonMaterialUncertain    Reason = "material_uncertain"
	ReasonWordingUncertain     Reason = "wording_uncertain"
	ReasonSelfCorrection       Reason = "self_correction"
	ReasonSubstringMatchOnly   Reason = "substring_match_only"
	ReasonEmptyBody            Reason = "empty_body"
	ReasonInputTooLong         Reason = "input_too_long"
)

// MatchKind describes how a target hint matched the authorized directory.
type MatchKind string

const (
	MatchNone      MatchKind = ""
	MatchExact     MatchKind = "exact"
	MatchToken     MatchKind = "token"
	MatchSubstring MatchKind = "substring"
)

// ResolutionStatus is the outcome of read-only target resolution against the
// live authorized directory.
type ResolutionStatus string

const (
	ResolutionNone      ResolutionStatus = "none"
	ResolutionResolved  ResolutionStatus = "resolved"
	ResolutionAmbiguous ResolutionStatus = "ambiguous"
	ResolutionDenied    ResolutionStatus = "denied"
)

// Candidate describes one authorized destination returned on an ambiguous
// resolution.
type Candidate struct {
	AgentID     string
	ProjectID   string
	ProjectName string
	DisplayName string
	Slug        string
}

// ResolvedTarget is the read-only resolution result produced before grounding.
type ResolvedTarget struct {
	Status      ResolutionStatus
	AgentID     string
	ProjectID   string
	ProjectName string
	DisplayName string
	Slug        string
	MatchKind   MatchKind
	Fingerprint string
	Candidates  []Candidate
}

// DirectoryEntry describes one agent in the caller's authorized directory.
type DirectoryEntry struct {
	AgentID     string
	ProjectID   string
	ProjectName string
	DisplayName string
	Slug        string
	Role        string
	Allowed     bool
}

// ProposedCall holds the model-proposed (or UI/draft-supplied) send arguments.
type ProposedCall struct {
	TargetHint  string
	ProjectHint string
	Body        string
}

// Input bundles all inputs to Decide.
type Input struct {
	Evidence         *SealedEvidence
	Call             ProposedCall
	Resolved         ResolvedTarget
	Directory        []DirectoryEntry
	Origin           Origin
	DeliberateCommit bool
}

// Verdict is the pure decision returned by Decide.
//
// When Kind == VerdictDraft (for OriginSpeech), DraftBody holds the exact
// byte-for-byte slice of Evidence.Text[DraftBodyStart:DraftBodyEnd] (trimmed
// only of outer whitespace, a single matched pair of outer quotes, and at most
// one trailing '.' or '!'). Normalized text never flows into DraftBody.
type Verdict struct {
	Kind           VerdictKind
	Reason         Reason
	Candidates     []Candidate
	DraftBody      string
	DraftBodyStart int
	DraftBodyEnd   int
}

// String returns a redacted summary safe for logs; it never includes DraftBody.
func (v Verdict) String() string {
	return "Verdict{kind=" + string(v.Kind) + " reason=" + string(v.Reason) + "}"
}
