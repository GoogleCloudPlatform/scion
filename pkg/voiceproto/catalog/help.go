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

package catalog

import (
	"regexp"
	"slices"
	"strings"
)

// RequestHelpToolName is the strictly local, read-free, send-free tool
// declared on both Gemini and OpenAI adapters so audio-only turns can signal
// positive or negative help intent without letting the model invent capability
// prose.
const RequestHelpToolName = "request_help"

var (
	quotedSpanRe = regexp.MustCompile(`"[^"]*"|'[^']*'|“[^”]*”|‘[^’]*’`)

	positiveHelpRe = regexp.MustCompile(
		`^(?:` +
			`what can you do` +
			`|what are your capabilities` +
			`|what can you help(?: me)? with` +
			`|how can you help(?: me)?` +
			`|what do you do` +
			`|what can i ask(?: you)?` +
			`|help` +
			`)$`,
	)

	negativeHelpRe = regexp.MustCompile(
		`^(?:` +
			`what can(?:'t| not) you do` +
			`|what cannot you do` +
			`|what can you not do` +
			`|what are your limits` +
			`|what are your limitations` +
			`|what can(?:'t| not) you help(?: me)? with` +
			`|what are you unable to do` +
			`)$`,
	)
)

// StripQuotedSpans removes quoted phrases so quoted data inside an utterance
// never triggers help or Inbox routing.
func StripQuotedSpans(s string) string {
	return quotedSpanRe.ReplaceAllString(s, " ")
}

func normalizeUtterance(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "’", "'")
	s = strings.ReplaceAll(s, "‘", "'")
	s = strings.TrimRight(s, ".!? ")
	return strings.Join(strings.Fields(s), " ")
}

// MatchHelpIntent reports whether a trusted user transcript asks for Voice
// capabilities (negative=false) or limits (negative=true). Quoted phrases are
// excluded so quoting "what can you do?" as data never triggers help.
func MatchHelpIntent(transcript string) (matched bool, negative bool) {
	if strings.TrimSpace(transcript) == "" {
		return false, false
	}
	// If the entire utterance contains a quoted span (e.g. `Holly said "what can you do?"`),
	// strip quoted text before matching so quoted questions cannot trigger help.
	unquoted := normalizeUtterance(StripQuotedSpans(transcript))
	if unquoted == "" {
		return false, false
	}
	if negativeHelpRe.MatchString(unquoted) {
		return true, true
	}
	if positiveHelpRe.MatchString(unquoted) {
		return true, false
	}
	return false, false
}

// RenderSpokenHelp produces Hub-owned spoken help copy derived strictly from
// snap. Zero extra model planning turns, zero reads, zero sends.
func RenderSpokenHelp(snap Snapshot, negative bool) string {
	if negative {
		return renderNegativeHelp(snap)
	}
	return renderPositiveHelp(snap)
}

func renderPositiveHelp(snap Snapshot) string {
	avail := snap.AvailableTasks(false)
	if len(avail) == 0 {
		return "No Voice tasks are available in this session yet."
	}

	// Pick up to 3 highest-priority available tasks.
	top := avail
	if len(top) > 3 {
		top = top[:3]
	}

	// Special-case exact phrasing when contact_agent or inbox_summary requires
	// mode-specific copy (draft_confirm / blank_composer / unverified_voice).
	phrases := make([]string, 0, len(top))
	var sendSentence string
	var inboxSentence string
	for _, t := range top {
		if t.Def.ID == TaskInboxSummary && snap.InboxMode == InboxModeUnverifiedVoice {
			if snap.CallerCanOpenBox {
				inboxSentence = UnverifiedVoiceInboxOpenPhrase
			} else {
				inboxSentence = UnverifiedVoiceInboxLimitationPhrase
			}
			continue
		}
		if t.Def.ID == TaskContactAgent {
			switch snap.SendMode {
			case SendModeBlankComposer:
				sendSentence = BlankComposerSpokenPhrase
				continue
			case SendModeDraftConfirm:
				sendSentence = DraftConfirmSpokenPhrase
				continue
			}
		}
		phrases = append(phrases, t.Def.SpokenPhrase)
	}

	var parts []string
	if len(phrases) > 0 {
		parts = append(parts, "I can "+joinClauses(phrases)+".")
	}
	if sendSentence != "" {
		parts = append(parts, sendSentence)
	}
	if inboxSentence != "" {
		parts = append(parts, inboxSentence)
	}

	// Add 1 concrete example ask from the top available task that has one
	// (skipping blank composer and unverified-voice Inbox since neither works
	// from an unverified voice-only turn and their verbatim sentences already
	// explain them).
	for _, t := range top {
		if t.Def.ID == TaskContactAgent && snap.SendMode == SendModeBlankComposer {
			continue
		}
		if t.Def.ID == TaskInboxSummary && snap.InboxMode == InboxModeUnverifiedVoice {
			continue
		}
		if ex := strings.TrimSpace(t.Def.ExampleAsk); ex != "" {
			parts = append(parts, "Try asking: "+ex)
			break
		}
	}

	// Add 1 relevant boundary sentence.
	if boundary := positiveBoundary(snap, top); boundary != "" {
		parts = append(parts, boundary)
	}
	if snap.AllowsTask(TaskVoicePending) && !snap.ProviderHasVerifiedSpeechInput && !slices.Contains(parts, UnverifiedVoicePlayHint) {
		parts = append(parts, UnverifiedVoicePlayHint)
	}

	return strings.Join(parts, " ")
}

func renderNegativeHelp(snap Snapshot) string {
	avail := snap.AvailableTasks(false)

	var parts []string
	switch {
	case snap.InboxMode == InboxModeSpoken:
		parts = append(parts, "I can tell you what’s waiting in your Inbox. I can’t approve a decision for you.")
	case snap.InboxMode == InboxModeUnverifiedVoice:
		if snap.CallerCanOpenBox {
			parts = append(parts, UnverifiedVoiceInboxOpenPhrase+" I can’t approve a decision for you.")
		} else {
			parts = append(parts, UnverifiedVoiceInboxLimitationPhrase+" I can’t approve a decision for you.")
		}
	case snap.AllowsTask(TaskAgentReply):
		if snap.SendMode == SendModeImmediate || snap.SendMode == SendModeDraftConfirm {
			parts = append(parts, "I can check earlier agent replies, but I can’t send messages without your request.")
		} else {
			parts = append(parts, "I can check earlier agent replies, but I can’t contact agents from this session.")
		}
	case len(avail) > 0:
		parts = append(parts, "I can "+avail[0].Def.SpokenPhrase+", but I can’t take actions outside what you ask.")
	default:
		parts = append(parts, "No Voice tasks are available in this session yet.")
	}

	// Name specific unavailable core reads plainly without internal reasons.
	if !snap.InboxReadAvailable() {
		parts = append(parts, "I can’t access your Scion Inbox here.")
	} else if !snap.AllowsTask(TaskAgentReply) {
		parts = append(parts, "I can’t check earlier agent replies here.")
	}
	if snap.SendMode == SendModeUnavailable && len(avail) > 0 && !strings.Contains(parts[0], "contact agents") {
		parts = append(parts, "No agents are available to message in this session.")
	}
	if snap.AllowsTask(TaskVoicePending) && !snap.ProviderHasVerifiedSpeechInput && !slices.Contains(parts, UnverifiedVoicePlayHint) {
		parts = append(parts, UnverifiedVoicePlayHint)
	}
	return strings.Join(parts, " ")
}

func positiveBoundary(snap Snapshot, top []ResolvedTask) string {
	if snap.AllowsTask(TaskInboxSummary) {
		return "I can’t approve a decision for you."
	}
	switch snap.SendMode {
	case SendModeImmediate:
		return "I only contact agents when you ask."
	case SendModeDraftConfirm:
		return "I won’t send a message until you confirm."
	case SendModeBlankComposer:
		// BlankComposerSpokenPhrase already states the boundary.
		return ""
	}
	if len(top) > 0 {
		return top[0].Def.BoundaryPhrase
	}
	return ""
}

func joinClauses(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	default:
		return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
	}
}

// RequestHelpToolSchema returns the JSON schema for the local request_help
// tool shared by both Gemini and OpenAI adapters.
func RequestHelpToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode": map[string]any{
				"type":        "string",
				"enum":        []string{"capabilities", "limits"},
				"description": "capabilities: user asks what you can do or help with. limits: user asks what you can't do or your limitations.",
			},
		},
		"required": []string{"mode"},
	}
}

// RequestHelpToolDescription is the compact description for request_help.
const RequestHelpToolDescription = "Signal that the user is asking what Voice Mode can or cannot help with in this session. Strictly local, read-free, and send-free; mutually exclusive with every other tool."

// ProviderInstruction builds a compact, session-accurate instruction block for
// the model derived strictly from snap. Never leaks experiment names or
// internal permissions.
func ProviderInstruction(snap Snapshot) string {
	var b strings.Builder
	b.WriteString("Session capability rules:\n")
	b.WriteString("- When the user asks what you can do, how you can help, or what you cannot do, call request_help (mode=\"capabilities\" or mode=\"limits\") alone with no other tool. Do not invent a capability list.\n")
	switch snap.SendMode {
	case SendModeUnavailable:
		b.WriteString("- No agents are available to message in this session; do not offer to send messages.\n")
	case SendModeImmediate:
		b.WriteString("- Messaging an agent sends immediately when requested; never promise a draft review step.\n")
	case SendModeDraftConfirm:
		b.WriteString("- Messaging an agent prepares a draft for user review before sending.\n")
	case SendModeBlankComposer:
		b.WriteString("- Messaging opens a blank composer where the user chooses the recipient and enters the text.\n")
	}
	if !snap.ProjectCountReadAvailable() {
		b.WriteString("- Project-count reads are not available in this session; never estimate project counts.\n")
	}
	if !snap.InboxReadAvailable() {
		b.WriteString("- Consolidated Scion Inbox reads are not available in this session; never substitute agent replies for an Inbox question.\n")
	} else if snap.InboxMode == InboxModeUnverifiedVoice {
		if snap.CallerCanOpenBox {
			b.WriteString("- Scion Inbox cannot be checked by voice in this session; never claim you can read the Inbox by voice. Direct the user to open Scion Inbox to review it.\n")
		} else {
			b.WriteString("- Scion Inbox cannot be checked by voice in this session; never claim you can read the Inbox by voice.\n")
		}
	}
	if !snap.ProviderHasVerifiedSpeechInput {
		b.WriteString("- Pending replies cannot be played by voice in this session; never offer spoken playback commands. Direct the user: " + UnverifiedVoicePlayHint + "\n")
	}
	return b.String()
}
