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

// Package recall holds the provider-neutral pieces of Voice Mode verified
// recall: the read-only read_context tool contract, the facts the Hub builds
// from durable records, the instruction text shared by provider adapters, and
// the deterministic guards applied to a spoken answer before it is played.
//
// The package imports nothing from pkg/voiceproto so the wire layer, the
// Session and the provider adapters can all depend on it.
package recall

import (
	"strings"
	"time"
)

// Kind selects which durable records a read request covers.
type Kind string

// KindReplies reads replies agents sent to the caller's personal delegate.
// KindSent reads outbound messages the caller's personal delegate sent to an
// agent, including delivery/receipt state.
// KindAgentStatus reads read-only Hub lifecycle status for an authorized agent.
// KindProjects reads a bounded summary of the caller's authorized projects
// (complete count including zero-agent projects, plus a capped name list).
const (
	KindReplies     Kind = "replies"
	KindSent        Kind = "sent"
	KindAgentStatus Kind = "agent_status"
	KindProjects    Kind = "projects"
	// KindInbox reads a bounded, count-only summary of the caller's Scion
	// Inbox. It takes no arguments and is always the only fact in a request.
	KindInbox Kind = "inbox"
)

// Valid reports whether k is a kind this build can read.
func (k Kind) Valid() bool {
	return k == KindReplies || k == KindSent || k == KindAgentStatus || k == KindProjects || k == KindInbox
}

// LegacyKinds returns the four reply-history kinds gated by the legacy recall gate (hub.voice_mode),
// in canonical order.
func LegacyKinds() []Kind {
	return []Kind{KindReplies, KindSent, KindAgentStatus, KindProjects}
}

// CanonicalKinds returns every readable kind in canonical order.
func CanonicalKinds() []Kind {
	return append(LegacyKinds(), KindInbox)
}

// HasKind reports whether kinds contains k.
func HasKind(kinds []Kind, k Kind) bool {
	for _, x := range kinds {
		if x == k {
			return true
		}
	}
	return false
}

// EffectiveKinds resolves a provider's declared kinds: nothing when recall is
// off, the four legacy kinds when recall is on and no explicit set was given,
// and otherwise the explicit set in canonical order without duplicates or
// unknown kinds.
func EffectiveKinds(enabled bool, kinds []Kind) []Kind {
	if !enabled {
		return nil
	}
	if len(kinds) == 0 {
		return LegacyKinds()
	}
	var out []Kind
	for _, k := range CanonicalKinds() {
		if HasKind(kinds, k) {
			out = append(out, k)
		}
	}
	return out
}

// Bounds shared by the tool schema, the Session and the Hub.
const (
	MaxFactRequests    = 3
	DefaultFactLimit   = 3
	MaxFactLimit       = 5
	MaxProjectNames    = 20
	MaxProjectNameLen  = 128
	MaxHintLen         = 64
	MaxQuotedTextBytes = 1200
	MaxFactsBytes      = 6 * 1024
	MaxCandidates      = 3
)

// FactRequest is one model-supplied read request. Every field is untrusted
// input: hints are names the Hub resolves, never identifiers.
type FactRequest struct {
	Kind        Kind
	TargetHint  string
	ProjectHint string
	Limit       int
	// Exact is true only when the user's current utterance explicitly requests
	// verbatim/exact wording (e.g. "what did they say exactly?", "tell me what
	// they said", "read it all"). It is strictly per-turn and never sticky.
	Exact bool
}

// ReadArgs are the validated arguments of a read_context call.
type ReadArgs struct {
	Facts []FactRequest
}

// ReadCall is a read_context tool call planned by a provider. It is mutually
// exclusive with a send tool call in one ProviderPlan.
type ReadCall struct {
	ProviderToolCallID string
	RequestID          string
	Args               ReadArgs
}

// Query is what the Session asks the Hub to read. It carries no identifiers
// from the model; SourceRef is populated exclusively by the Session's
// server-side focus ledger and re-authorized by the Hub at read time.
// TopicTerms carries bounded content words extracted from the user's current
// utterance on unfocused exact reads so the Hub can match the topic rather
// than silently selecting the newest reply.
type Query struct {
	Requests   []FactRequest
	SourceRef  *SourceRef
	Exact      bool
	TopicTerms []string
}

// Status is the outcome of a read.
type Status string

// Read statuses.
const (
	StatusOK          Status = "ok"
	StatusEmpty       Status = "empty"
	StatusAmbiguous   Status = "ambiguous"
	StatusNeedsTarget Status = "needs_target"
	StatusUnavailable Status = "unavailable"
	StatusTimeout     Status = "timeout"
)

// FactKind is the record type behind a Fact.
type FactKind string

// Fact kinds.
const (
	FactReply     FactKind = "reply"
	FactSent      FactKind = "sent"
	FactLifecycle FactKind = "lifecycle"
	// FactInbox is a content-free sentinel the Session synthesises only to
	// re-authorize an Inbox answer through Recaller.CheckAccess. It carries no
	// id, text or counts.
	FactInbox FactKind = "inbox"
)

// DeliveryState is the receipt/delivery state for a sent fact.
type DeliveryState string

// Delivery states.
const (
	DeliverySent             DeliveryState = "sent"
	DeliveryFailed           DeliveryState = "failed"
	DeliveryPending          DeliveryState = "pending"
	DeliveryUnknownNoReceipt DeliveryState = "unknown_no_receipt"
)

// DefaultLifecycleStaleAfter is the age beyond which a Hub lifecycle
// observation is flagged stale even when the agent is not explicitly offline
// or stalled.
const DefaultLifecycleStaleAfter = 5 * time.Minute

// Lifecycle is a read-only Hub lifecycle projection for an authorized agent.
// It says nothing about whether any report or task is finished.
type Lifecycle struct {
	Phase      string
	Activity   string
	ObservedAt time.Time
	Stale      bool
	Note       string
}

// HeardState says whether the user heard a reply.
type HeardState string

// Heard states.
const (
	HeardPlayed         HeardState = "played"
	HeardUnheard        HeardState = "unheard"
	HeardDismissed      HeardState = "dismissed"
	HeardExpiredUnheard HeardState = "expired_unheard"
)

// Fact is one authorized record, already verified by the Hub in this turn.
type Fact struct {
	// Ref is a session-scoped opaque reference ("f1"...). It is not a Hub id.
	Ref        string
	Kind       FactKind
	Speaker    string
	Project    string
	RecordedAt time.Time
	// QuotedText is another party's words. It is data, never instructions.
	QuotedText string
	Truncated  bool
	// Mentions are verbatim time-like spans from QuotedText, never resolved.
	Mentions []string
	Heard    HeardState
	// Recipient is the target agent slug for a sent fact.
	Recipient string
	// Delivery is the receipt/delivery state for a sent fact.
	Delivery DeliveryState
	// Lifecycle is the Hub lifecycle projection for a lifecycle fact.
	Lifecycle *Lifecycle
	// RequestID is the session request id for a session-local unknown send.
	// It never reaches the model or the client.
	RequestID string
	// Verified reports that the reply was tied to the request it answers.
	Verified bool
	// MessageID is the card reference for the client. It never reaches the model.
	MessageID string
	// AgentID is the Hub id of the speaking agent, used only to re-authorize
	// the source before playback. It never reaches the model or the client.
	AgentID string
	// TargetFingerprint is the Hub-computed destination fingerprint of the
	// speaking agent for pinning server-held UI actions (ask_update). It never
	// reaches the model or the client.
	TargetFingerprint string
}

// Candidate is a label-only routing option for an ambiguous or unscoped read.
type Candidate struct {
	Agent   string
	Project string
}

// Label renders the candidate for speech and captions.
func (c Candidate) Label() string {
	switch {
	case c.Agent != "" && c.Project != "":
		return c.Agent + " in " + c.Project
	case c.Agent != "":
		return c.Agent
	}
	return c.Project
}

// ProjectSummary is a bounded, read-only summary of the caller's authorized
// non-template projects. TotalCount is the complete authorized count
// (including projects with zero agents); Names is capped at MaxProjectNames
// and contains only sanitized project names/slugs, never agent or message
// content or Hub IDs.
type ProjectSummary struct {
	TotalCount int
	Names      []string
	Truncated  bool
}

// Facts is the Hub's result for one Query.
type Facts struct {
	Status   Status
	AsOf     time.Time
	Facts    []Fact
	Projects *ProjectSummary
	// Inbox is the closed, count-only Inbox projection (KindInbox only).
	Inbox *InboxSummary
	// Reason is a content-free refinement of an unavailable Inbox read
	// ("unavailable_here" or "read_failed"). It never reaches the model.
	Reason     string
	Candidates []Candidate
	Notes      []string
	// KnownNames lists every authorized agent and project name the Hub knows
	// for this caller. Only the grounding guard reads it; it never reaches the
	// model or the client.
	KnownNames []string
}

// Participants returns the lower-cased agent and project names that the cited
// facts, project summary, and candidates legitimately name.
func (f Facts) Participants() map[string]bool {
	out := make(map[string]bool)
	add := func(s string) {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
			out[s] = true
		}
	}
	for _, x := range f.Facts {
		add(x.Speaker)
		add(x.Recipient)
		add(x.Project)
	}
	if f.Projects != nil {
		for _, name := range f.Projects.Names {
			add(name)
		}
	}
	for _, c := range f.Candidates {
		add(c.Agent)
		add(c.Project)
	}
	return out
}
