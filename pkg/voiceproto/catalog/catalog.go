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

// Package catalog is the single Hub-owned session capability inventory for
// Voice Mode. It derives one immutable, revisioned Snapshot from actual Hub
// operations, policy, caller authorization, active provider capabilities, and
// negotiated client features, and projects it into:
//   - Hub-owned spoken help ("What can you help me with?" / "What can't you do?")
//   - Filtered read_context allowed kinds and compact provider instructions
//   - Direct-answer and execution-time validation
//   - /voice "What can I ask?" disclosure items
//
// The package is a dependency-light leaf importing only pkg/voiceproto/recall
// and the Go standard library.
package catalog

import (
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// TaskID identifies one closed-set Voice Mode user task.
type TaskID string

const (
	TaskHelp             TaskID = "help"
	TaskPreviousAnswer   TaskID = "previous_answer"
	TaskGeneralReasoning TaskID = "general_reasoning"
	TaskAgentReply       TaskID = "agent_reply"
	TaskSentMessages     TaskID = "sent_messages"
	TaskAgentStatus      TaskID = "agent_status"
	TaskProjectCount     TaskID = "project_count"
	TaskInboxSummary     TaskID = "inbox_summary"
	TaskVoicePending     TaskID = "voice_pending"
	TaskContactAgent     TaskID = "contact_agent"
	TaskMemoryUse        TaskID = "memory_use"     // applying saved memories (read-only context)
	TaskMemoryList       TaskID = "memory_list"    // listing saved memories (read-only)
	TaskMemoryPropose    TaskID = "memory_propose" // proposing a new memory via propose_memory
)

// Effect classifies the side-effect level of a task.
type Effect string

const (
	EffectLocal Effect = "local"
	EffectRead  Effect = "read"
	EffectDraft Effect = "draft"
	EffectSend  Effect = "send"
)

// Availability is the resolved status of a task in one session snapshot.
type Availability string

const (
	AvailabilityPendingDiscovery Availability = "pending_discovery"
	AvailabilityAvailable        Availability = "available"
	AvailabilityUnavailable      Availability = "unavailable"
	AvailabilityHidden           Availability = "hidden"
)

// SendMode describes the actual send/draft behavior active in the session,
// derived from Hub enforcement policy, provider evidence, and client draft
// support (never from wire draft capability alone).
type SendMode string

const (
	SendModeUnavailable   SendMode = "unavailable"    // no authorized targets or client cannot open composer
	SendModeImmediate     SendMode = "immediate"      // EnforcePreSendGround == false (no review promise)
	SendModeDraftConfirm  SendMode = "draft_confirm"  // EnforcePreSendGround == true, verified speech draft
	SendModeBlankComposer SendMode = "blank_composer" // EnforcePreSendGround == true, unbound speech + client draft cap
)

// InboxMode describes the actual Scion Inbox behavior active in the session,
// derived from Inbox read availability and whether the provider supplies
// verified speech input for audio-only turns.
type InboxMode string

const (
	InboxModeUnavailable     InboxMode = "unavailable"      // Inbox read not available in session
	InboxModeSpoken          InboxMode = "spoken"           // verified speech input available
	InboxModeUnverifiedVoice InboxMode = "unverified_voice" // audio-only turns cannot verify Inbox requests
)

// MaxWebHelpItems caps the number of items projected to /voice "What can I ask?".
const MaxWebHelpItems = 8

// TaskDef defines one closed-set task in the registry.
type TaskDef struct {
	ID               TaskID
	Effect           Effect
	ReadKind         recall.Kind // non-empty iff backed by read_context
	RequiredEvidence string
	Label            string // plain UI label (no internal IDs or flags)
	SpokenPhrase     string // concise spoken capability clause
	ExampleAsk       string // text-only example question
	BoundaryPhrase   string // concise boundary statement
	Priority         int    // lower number = higher priority in spoken/web help
}

// ResolvedTask pairs a TaskDef with its resolved Availability in a Snapshot.
type ResolvedTask struct {
	Def          TaskDef
	Availability Availability
}

// WebHelpItem is one sanitized, text-only item projected to /voice.
type WebHelpItem struct {
	TaskID     string `json:"task_id"`
	Label      string `json:"label"`
	ExampleAsk string `json:"example_ask"`
}

// SessionFacts holds the live Hub, caller, provider, and client facts used to
// resolve a session Snapshot. Resolve performs zero DB/Inbox reads.
type SessionFacts struct {
	Revision uint64
	Provider string // "gemini" | "openai" | "simulator"

	// Hub feature & runtime gates (no experiment names ever projected outward).
	RecallEnabled             bool
	InboxReadAvailable        bool // boolean seam owned by #12683 (hub.voice_mode + web.inbox_dashboard + reader + scope)
	ProjectCountReadAvailable bool // true when recall reader supports KindProjects + caller has project.list scope
	VoiceQueueReadAvailable   bool // true when a reliable Voice pending-queue reader is wired
	MemoryEnabled             bool
	MemorySnapshotLoaded      bool
	EnforcePreSendGround      bool

	// Caller & delegate live authorization facts.
	AuthorizedAgentCount int  // count of Directory entries with Allowed == true
	CallerCanOpenInbox   bool // separate check for "Open Inbox" recovery link

	// Provider adapter capabilities (declared by the adapter itself).
	ProviderSupportsRecall         bool
	ProviderSupportsProposeMemory  bool
	ProviderSupportsListMemory     bool
	ProviderSupportsMemoryContext  bool
	ProviderHasVerifiedSpeechInput bool // false for Gemini Live audio-only turns
	HasPreviousVisibleAnswer       bool // true iff len(visibleAnswers) > 0 in current session
	GeneralReasoningAvailable      bool // true only when bounded reasoning is enabled in session

	// Negotiated client wire capabilities.
	ClientSupportsDraft       bool
	ClientSupportsRecall      bool
	ClientSupportsDirect      bool
	ClientSupportsMemory      bool
	ClientSupportsHelpCatalog bool
}

// Snapshot is an immutable, revisioned session capability inventory.
type Snapshot struct {
	Revision                       uint64
	Provider                       string
	SendMode                       SendMode
	InboxMode                      InboxMode
	ProviderHasVerifiedSpeechInput bool
	CallerCanOpenBox               bool
	Tasks                          []ResolvedTask
	AllowedKinds                   []recall.Kind
}

// UnverifiedVoicePlayHint is the verbatim guidance for sessions where
// audio-only turns cannot verify spoken reply playback.
const UnverifiedVoicePlayHint = "Tap Play on the reply card."

// BlankComposerSpokenPhrase is the verbatim spoken phrase for Gemini's
// content-free blank-composer send mode.
const BlankComposerSpokenPhrase = "I can open a blank message. You choose the recipient and enter the text."

// DraftConfirmSpokenPhrase is the spoken phrase for verified-speech draft confirmation.
const DraftConfirmSpokenPhrase = "I can prepare a draft for you to review."

// UnverifiedVoiceInboxLimitationPhrase is the spoken help limitation when
// audio-only turns cannot verify an Inbox request and the caller cannot open
// the Scion Inbox page.
const UnverifiedVoiceInboxLimitationPhrase = "I can’t check your Scion Inbox by voice here."

// UnverifiedVoiceInboxOpenPhrase is the spoken help guidance when audio-only
// turns cannot verify an Inbox request and the caller is authorized to open
// the Scion Inbox page.
const UnverifiedVoiceInboxOpenPhrase = "I can’t check your Scion Inbox by voice here. Open Scion Inbox to review it."

var registry = []TaskDef{
	{
		ID:               TaskInboxSummary,
		Effect:           EffectRead,
		ReadKind:         recall.KindInbox,
		RequiredEvidence: "authorized_inbox_summary",
		Label:            "Check your Scion Inbox",
		SpokenPhrase:     "check your Scion Inbox",
		ExampleAsk:       "What needs my attention?",
		BoundaryPhrase:   "I can’t approve a decision for you.",
		Priority:         10,
	},
	{
		ID:               TaskContactAgent,
		Effect:           EffectSend,
		RequiredEvidence: "authorized_directory_target",
		Label:            "Message an agent",
		SpokenPhrase:     "send a message to an agent",
		ExampleAsk:       "Ask the designer for a status update.",
		BoundaryPhrase:   "I only contact agents when you ask.",
		Priority:         20,
	},
	{
		ID:               TaskAgentReply,
		Effect:           EffectRead,
		ReadKind:         recall.KindReplies,
		RequiredEvidence: "authorized_reply_read",
		Label:            "Check recent agent replies",
		SpokenPhrase:     "check recent agent replies",
		ExampleAsk:       "What did the designer say?",
		BoundaryPhrase:   "I only share replies you’re authorized to see.",
		Priority:         30,
	},
	{
		ID:               TaskAgentStatus,
		Effect:           EffectRead,
		ReadKind:         recall.KindAgentStatus,
		RequiredEvidence: "authorized_agent_status",
		Label:            "Check an agent’s Hub status",
		SpokenPhrase:     "check an agent’s Hub status",
		ExampleAsk:       "Is the builder running?",
		BoundaryPhrase:   "Hub status doesn’t confirm whether a task is finished.",
		Priority:         40,
	},
	{
		ID:               TaskProjectCount,
		Effect:           EffectRead,
		ReadKind:         recall.KindProjects,
		RequiredEvidence: "authorized_project_list",
		Label:            "Check your projects",
		SpokenPhrase:     "check your project count and names",
		ExampleAsk:       "How many projects do I have?",
		BoundaryPhrase:   "I only count projects you have access to.",
		Priority:         50,
	},
	{
		ID:               TaskSentMessages,
		Effect:           EffectRead,
		ReadKind:         recall.KindSent,
		RequiredEvidence: "authorized_sent_read",
		Label:            "Review messages you sent",
		SpokenPhrase:     "check messages you sent to agents",
		ExampleAsk:       "What did I ask the designer?",
		BoundaryPhrase:   "I only check messages sent from your session.",
		Priority:         60,
	},
	{
		ID:               TaskVoicePending,
		Effect:           EffectRead,
		RequiredEvidence: "authorized_voice_queue",
		Label:            "Check unplayed Voice replies",
		SpokenPhrase:     "check unplayed Voice replies",
		ExampleAsk:       "Which voice replies haven’t played?",
		BoundaryPhrase:   "Checking unplayed replies won’t mark them as read.",
		Priority:         65,
	},
	{
		ID:               TaskMemoryPropose,
		Effect:           EffectDraft,
		RequiredEvidence: "provider_propose_memory",
		Label:            "Save a personal preference",
		SpokenPhrase:     "save a personal preference after you confirm",
		ExampleAsk:       "Remember that I prefer concise answers.",
		BoundaryPhrase:   "I never save a memory without your confirmation.",
		Priority:         70,
	},
	{
		ID:               TaskMemoryList,
		Effect:           EffectRead,
		RequiredEvidence: "provider_list_memory",
		Label:            "Review saved memories",
		SpokenPhrase:     "list what I remember about your preferences",
		ExampleAsk:       "What do you remember about me?",
		BoundaryPhrase:   "I only list memories saved for your account.",
		Priority:         75,
	},
	{
		ID:               TaskMemoryUse,
		Effect:           EffectLocal,
		RequiredEvidence: "hydrated_memory_context",
		Label:            "Use saved preferences",
		SpokenPhrase:     "use your saved preferences",
		ExampleAsk:       "Use my saved preferences for this session.",
		BoundaryPhrase:   "Saved preferences apply only while still authorized.",
		Priority:         80,
	},
	{
		ID:               TaskPreviousAnswer,
		Effect:           EffectLocal,
		RequiredEvidence: "visible_previous_answer",
		Label:            "Repeat my last answer",
		SpokenPhrase:     "repeat my last answer",
		ExampleAsk:       "What did you just say?",
		BoundaryPhrase:   "I can only repeat answers from this session.",
		Priority:         85,
	},
	{
		ID:               TaskGeneralReasoning,
		Effect:           EffectLocal,
		RequiredEvidence: "bounded_reasoning",
		Label:            "Answer quick questions",
		SpokenPhrase:     "answer quick math or time questions",
		ExampleAsk:       "How many minutes are in two hours?",
		BoundaryPhrase:   "I don’t guess external Hub state.",
		Priority:         90,
	},
	{
		ID:               TaskHelp,
		Effect:           EffectLocal,
		RequiredEvidence: "session_catalog",
		Label:            "Explain what Voice can do",
		SpokenPhrase:     "explain what I can help with",
		ExampleAsk:       "What can you help me with?",
		BoundaryPhrase:   "I only describe tasks available in this session.",
		Priority:         100,
	},
}

// Resolve derives an immutable Snapshot from SessionFacts. Fail-closed: any
// missing prerequisite resolves to AvailabilityUnavailable.
func Resolve(facts SessionFacts) Snapshot {
	sendMode := resolveSendMode(facts)
	inboxMode := resolveInboxMode(facts)
	recallBase := facts.RecallEnabled && facts.ProviderSupportsRecall && facts.ClientSupportsRecall

	resolved := make([]ResolvedTask, 0, len(registry))
	var allowedKinds []recall.Kind

	for _, def := range registry {
		d := def
		avail := AvailabilityUnavailable

		switch def.ID {
		case TaskHelp:
			avail = AvailabilityAvailable
		case TaskInboxSummary:
			switch inboxMode {
			case InboxModeSpoken:
				avail = AvailabilityAvailable
			case InboxModeUnverifiedVoice:
				avail = AvailabilityAvailable
				d.Label = "Scion Inbox"
				d.SpokenPhrase = ""
				d.ExampleAsk = ""
				d.BoundaryPhrase = UnverifiedVoiceInboxLimitationPhrase
				if facts.CallerCanOpenInbox {
					d.Label = "Open Scion Inbox"
					d.BoundaryPhrase = UnverifiedVoiceInboxOpenPhrase
				}
			default:
				avail = AvailabilityUnavailable
			}
		case TaskContactAgent:
			switch sendMode {
			case SendModeImmediate:
				avail = AvailabilityAvailable
				d.Effect = EffectSend
				d.Label = "Send a message to an agent"
				d.SpokenPhrase = "send a message to an agent"
			case SendModeDraftConfirm:
				avail = AvailabilityAvailable
				d.Effect = EffectDraft
				d.Label = "Prepare a message draft to review"
				d.SpokenPhrase = "prepare a draft for you to review"
				d.BoundaryPhrase = "I won’t send a draft until you confirm."
			case SendModeBlankComposer:
				avail = AvailabilityAvailable
				d.Effect = EffectDraft
				d.Label = "Open a blank message composer"
				d.SpokenPhrase = "open a blank message for you to fill in"
				d.BoundaryPhrase = "You choose the recipient and enter the text."
			default:
				avail = AvailabilityUnavailable
			}
		case TaskAgentReply:
			if recallBase {
				avail = AvailabilityAvailable
			}
		case TaskSentMessages:
			if recallBase {
				avail = AvailabilityAvailable
			}
		case TaskAgentStatus:
			if recallBase {
				avail = AvailabilityAvailable
			}
		case TaskProjectCount:
			if recallBase && facts.ProjectCountReadAvailable {
				avail = AvailabilityAvailable
			}
		case TaskVoicePending:
			if facts.VoiceQueueReadAvailable {
				avail = AvailabilityAvailable
				if !facts.ProviderHasVerifiedSpeechInput {
					d.BoundaryPhrase = UnverifiedVoicePlayHint
				}
			}
		case TaskMemoryPropose:
			if facts.MemoryEnabled && facts.ProviderSupportsProposeMemory && facts.ClientSupportsMemory {
				avail = AvailabilityAvailable
			}
		case TaskMemoryList:
			if facts.MemoryEnabled && facts.ProviderSupportsListMemory && facts.ClientSupportsMemory {
				avail = AvailabilityAvailable
			}
		case TaskMemoryUse:
			if facts.MemoryEnabled && facts.MemorySnapshotLoaded && facts.ProviderSupportsMemoryContext {
				avail = AvailabilityAvailable
			}
		case TaskPreviousAnswer:
			if facts.HasPreviousVisibleAnswer {
				avail = AvailabilityAvailable
			}
		case TaskGeneralReasoning:
			if facts.GeneralReasoningAvailable {
				avail = AvailabilityAvailable
			}
		}

		if avail == AvailabilityAvailable && d.ReadKind != "" {
			allowedKinds = append(allowedKinds, d.ReadKind)
		}
		resolved = append(resolved, ResolvedTask{Def: d, Availability: avail})
	}

	return Snapshot{
		Revision:                       facts.Revision,
		Provider:                       facts.Provider,
		SendMode:                       sendMode,
		InboxMode:                      inboxMode,
		ProviderHasVerifiedSpeechInput: facts.ProviderHasVerifiedSpeechInput,
		CallerCanOpenBox:               facts.CallerCanOpenInbox,
		Tasks:                          resolved,
		AllowedKinds:                   normalizeAllowedKinds(allowedKinds),
	}
}

func normalizeAllowedKinds(allowed []recall.Kind) []recall.Kind {
	if len(allowed) == 0 {
		return nil
	}
	var out []recall.Kind
	for _, k := range recall.CanonicalKinds() {
		if recall.HasKind(allowed, k) {
			out = append(out, k)
		}
	}
	return out
}

func resolveInboxMode(facts SessionFacts) InboxMode {
	if !facts.InboxReadAvailable || !facts.ProviderSupportsRecall || !facts.ClientSupportsRecall {
		return InboxModeUnavailable
	}
	if facts.ProviderHasVerifiedSpeechInput {
		return InboxModeSpoken
	}
	return InboxModeUnverifiedVoice
}

func resolveSendMode(facts SessionFacts) SendMode {
	if facts.AuthorizedAgentCount <= 0 {
		return SendModeUnavailable
	}
	if !facts.EnforcePreSendGround {
		return SendModeImmediate
	}
	if facts.ProviderHasVerifiedSpeechInput {
		return SendModeDraftConfirm
	}
	if facts.ClientSupportsDraft {
		return SendModeBlankComposer
	}
	return SendModeUnavailable
}

// AllowedReadKinds returns the normalized slice of read_context kinds enabled
// in this Snapshot.
func (s Snapshot) AllowedReadKinds() []recall.Kind {
	return append([]recall.Kind(nil), s.AllowedKinds...)
}

// AllowsReadKind reports whether k is enabled in this Snapshot.
func (s Snapshot) AllowsReadKind(k recall.Kind) bool {
	return slices.Contains(s.AllowedKinds, k)
}

// AvailabilityOf returns the resolved availability of task id.
func (s Snapshot) AvailabilityOf(id TaskID) Availability {
	for _, t := range s.Tasks {
		if t.Def.ID == id {
			return t.Availability
		}
	}
	return AvailabilityUnavailable
}

// AllowsTask reports whether task id is AvailabilityAvailable.
func (s Snapshot) AllowsTask(id TaskID) bool {
	return s.AvailabilityOf(id) == AvailabilityAvailable
}

// ProjectCountReadAvailable reports whether KindProjects is enabled.
func (s Snapshot) ProjectCountReadAvailable() bool {
	return s.AllowsReadKind(recall.KindProjects)
}

// InboxReadAvailable reports whether KindInbox is enabled.
func (s Snapshot) InboxReadAvailable() bool {
	return s.AllowsReadKind(recall.KindInbox)
}

// AllowsMemoryPropose reports whether propose_memory is available.
func (s Snapshot) AllowsMemoryPropose() bool {
	return s.AllowsTask(TaskMemoryPropose)
}

// AllowsMemoryList reports whether list_memory is available.
func (s Snapshot) AllowsMemoryList() bool {
	return s.AllowsTask(TaskMemoryList)
}

// AllowsMemoryUse reports whether hydrated saved-memory context is active.
func (s Snapshot) AllowsMemoryUse() bool {
	return s.AllowsTask(TaskMemoryUse)
}

// AvailableTasks returns all AvailabilityAvailable tasks (excluding TaskHelp
// and TaskMemoryUse unless includeInternal is true) sorted by Priority.
func (s Snapshot) AvailableTasks(includeHelp bool) []ResolvedTask {
	var out []ResolvedTask
	for _, t := range s.Tasks {
		if t.Availability != AvailabilityAvailable {
			continue
		}
		if !includeHelp && (t.Def.ID == TaskHelp || t.Def.ID == TaskMemoryUse) {
			continue
		}
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b ResolvedTask) int {
		return a.Def.Priority - b.Def.Priority
	})
	return out
}

// WebHelpItems returns the sanitized, text-only items for /voice "What can I ask?".
func (s Snapshot) WebHelpItems() []WebHelpItem {
	avail := s.AvailableTasks(false)
	items := make([]WebHelpItem, 0, min(len(avail), MaxWebHelpItems))
	for _, t := range avail {
		if t.Def.ID == TaskInboxSummary && s.InboxMode == InboxModeUnverifiedVoice {
			// Inbox cannot be queried by voice here; surface the limitation
			// once in WebHelpBoundary rather than as a quoted voice example.
			continue
		}
		items = append(items, WebHelpItem{
			TaskID:     string(t.Def.ID),
			Label:      t.Def.Label,
			ExampleAsk: t.Def.ExampleAsk,
		})
		if len(items) == MaxWebHelpItems {
			break
		}
	}
	return items
}

// WebHelpStatus returns "ready" if at least one user task is available, else "limited".
func (s Snapshot) WebHelpStatus() string {
	if len(s.WebHelpItems()) > 0 {
		return "ready"
	}
	return "limited"
}

// WebHelpBoundary returns a single plain boundary sentence for /voice.
func (s Snapshot) WebHelpBoundary() string {
	if s.InboxMode == InboxModeUnverifiedVoice {
		if s.CallerCanOpenBox {
			return UnverifiedVoiceInboxOpenPhrase + " I can’t approve a decision for you."
		}
		return UnverifiedVoiceInboxLimitationPhrase + " I can’t approve a decision for you."
	}
	if s.AllowsTask(TaskInboxSummary) {
		return "I can’t approve a decision for you."
	}
	switch s.SendMode {
	case SendModeBlankComposer:
		return BlankComposerSpokenPhrase
	case SendModeDraftConfirm:
		return "I won’t send a message until you review and confirm the draft."
	case SendModeImmediate:
		return "I only contact agents when you ask."
	}
	if len(s.AvailableTasks(false)) == 0 {
		return "No Voice tasks are available in this session yet."
	}
	return "I only use information available in this session."
}
