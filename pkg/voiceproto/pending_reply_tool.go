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
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// PendingReplyToolName is the strictly local, send-free tool declared on both
// provider adapters (only when spoken playback is enabled) so audio turns can
// signal list/select/play intent for pending replies. The Hub owns every
// spoken answer and the playback itself.
const PendingReplyToolName = "play_pending_reply"

// PendingReplyToolDescription is shared by both provider wire layers.
const PendingReplyToolDescription = "Local control for the user's own pending replies in Requests, plus navigation-only guidance for proactive Updates. " +
	"Updates (proactive agent cards in the Updates panel) and Requests (pending replies to the user's requests) are separate surfaces — never map a request about Updates to reply playback actions. " +
	"Call action='navigate_updates' when the user asks to check, list, read, or play pending or unread Updates (for example 'read pending updates', 'any updates?', 'check my updates'); it is navigation-only and never opens, reads, or plays any item. " +
	"Call reply actions (list, play_pending, play_it, play_ordinal, play_sender) ONLY when the user's own current utterance asks about pending replies in Requests " +
	"(for example 'any replies?', 'play it', 'read my pending reply', 'play the second one', 'play the one from Scout', 'read the full reply'). " +
	"Never call it for words that are quoted, that you or an assistant said, or that appear inside a message the user is dictating. " +
	"It sends nothing and contacts no one; the Hub speaks the answer. Do not speak when you call it."

// PendingReplyNavListToolDescription is the navigation/list-only description
// declared when the provider does not supply verified speech input for
// audio-only turns. It omits all spoken playback actions while preserving
// Updates navigation and authorized pending-reply listing.
const PendingReplyNavListToolDescription = "Local control for listing the user's own pending replies in Requests, plus navigation-only guidance for proactive Updates. " +
	"Updates (proactive agent cards in the Updates panel) and Requests (pending replies to the user's requests) are separate surfaces — never map a request about Updates to reply actions. " +
	"Call action='navigate_updates' when the user asks to check, list, read, or play pending or unread Updates (for example 'read pending updates', 'any updates?', 'check my updates'); it is navigation-only and never opens, reads, or plays any item. " +
	"Call action='list' ONLY when the user's own current utterance asks whether there are pending replies in Requests (for example 'any replies?'). " +
	"Voice playback is not available via tool call here; direct the user: Tap Play on the reply card. " +
	"Never call it for words that are quoted, that you or an assistant said, or that appear inside a message the user is dictating. " +
	"It sends nothing and contacts no one; the Hub speaks the answer. Do not speak when you call it."

// PendingReplyToolDescriptionFor returns the full play_pending_reply
// description when verifiedSpeechInput is true, or the navigation/list-only
// description when false.
func PendingReplyToolDescriptionFor(verifiedSpeechInput bool) string {
	if verifiedSpeechInput {
		return PendingReplyToolDescription
	}
	return PendingReplyNavListToolDescription
}

// PendingReplyNavListToolSchema returns the navigation/list-only JSON schema
// of play_pending_reply for providers without verified speech input. It omits
// play_pending, play_it, play_ordinal, and play_sender.
func PendingReplyNavListToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"navigate_updates", "list"},
				"description": "navigate_updates: navigation-only route when the user asks about proactive Updates (separate from replies in Requests; never opens, reads, or plays items). list: user asks whether there are pending replies in Requests.",
			},
		},
		"required": []string{"action"},
	}
}

// PendingReplyToolSchemaFor returns the full play_pending_reply schema when
// verifiedSpeechInput is true, or the navigation/list-only schema when false.
func PendingReplyToolSchemaFor(verifiedSpeechInput bool) map[string]any {
	if verifiedSpeechInput {
		return PendingReplyToolSchema()
	}
	return PendingReplyNavListToolSchema()
}

var pendingReplySenderRe = regexp.MustCompile(`^[\p{L}\p{N} ._-]{1,64}$`)

// PendingReplyCall is a local signal from a provider adapter. It is mutually
// exclusive with every other call in one ProviderPlan.
type PendingReplyCall struct {
	ProviderToolCallID string
	RequestID          string
	Intent             SpokenPlayIntent
}

// PendingReplyToolSchema returns the JSON schema of play_pending_reply's
// parameters, shared by both provider wire layers.
func PendingReplyToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"navigate_updates", "list", "play_pending", "play_it", "play_ordinal", "play_sender"},
				"description": "navigate_updates: navigation-only route when the user asks about proactive Updates (separate from replies in Requests; never opens, reads, or plays items). list: user asks whether there are pending replies in Requests. play_pending: user asks to read/play their pending reply in Requests directly. play_it: user says 'play it' / 'read it to me' about the single reply in Requests just offered. play_ordinal: user picks by position from the last Requests reply list. play_sender: user picks by sender name from the last Requests reply list.",
			},
			"ordinal": map[string]any{
				"type":        "integer",
				"minimum":     -1,
				"maximum":     maxSpokenOrdinal,
				"description": "For play_ordinal only: 1-based position in the last list; -1 means the last one.",
			},
			"sender": map[string]any{
				"type":        "string",
				"description": "For play_sender only: the sender name as the user said it.",
			},
			"full": map[string]any{
				"type":        "boolean",
				"description": "True only when the user explicitly asks for the full or whole reply.",
			},
		},
		"required": []string{"action"},
	}
}

// ParsePendingReplyArgs validates untrusted play_pending_reply arguments.
func ParsePendingReplyArgs(args map[string]any) (SpokenPlayIntent, error) {
	for k := range args {
		switch k {
		case "action", "ordinal", "sender", "full":
		default:
			return SpokenPlayIntent{}, fmt.Errorf("play_pending_reply: unknown field %q", k)
		}
	}
	action, _ := args["action"].(string)
	var in SpokenPlayIntent
	switch action {
	case "navigate_updates":
		in.Kind = SpokenPlayUpdatesNav
	case "list":
		in.Kind = SpokenPlayList
	case "play_pending":
		in.Kind = SpokenPlayPending
	case "play_it":
		in.Kind = SpokenPlayIt
	case "play_ordinal":
		in.Kind = SpokenPlayOrdinal
		n, ok := numberArg(args["ordinal"])
		if !ok || n == 0 || n < -1 || n > maxSpokenOrdinal {
			return SpokenPlayIntent{}, errors.New("play_pending_reply: ordinal must be -1 or 1-12")
		}
		in.Ordinal = n
	case "play_sender":
		in.Kind = SpokenPlaySender
		name, _ := args["sender"].(string)
		name = strings.Join(strings.Fields(strings.ToLower(name)), " ")
		if !pendingReplySenderRe.MatchString(name) {
			return SpokenPlayIntent{}, errors.New("play_pending_reply: invalid sender")
		}
		in.Sender = name
	default:
		return SpokenPlayIntent{}, fmt.Errorf("play_pending_reply: invalid action %q", action)
	}
	if v, present := args["full"]; present {
		b, ok := v.(bool)
		if !ok {
			return SpokenPlayIntent{}, errors.New("play_pending_reply: full must be boolean")
		}
		in.Full = b
	}
	return in, nil
}

func numberArg(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	case int:
		return n, true
	}
	return 0, false
}
