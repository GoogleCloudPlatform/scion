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
const PendingReplyToolDescription = "Local control for the user's own pending Voice replies. " +
	"Call it ONLY when the user's own current utterance asks whether they have replies, or asks to play or read a pending reply " +
	"(for example 'any replies?', 'play it', 'read my pending reply', 'play the second one', 'play the one from Scout', 'read the full reply'). " +
	"Never call it for words that are quoted, that you or an assistant said, or that appear inside a message the user is dictating. " +
	"It sends nothing and contacts no one; the Hub speaks the answer. Do not speak when you call it."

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
				"enum":        []string{"list", "play_pending", "play_it", "play_ordinal", "play_sender"},
				"description": "list: user asks whether there are replies. play_pending: user asks to read/play their pending reply directly. play_it: user says 'play it' / 'read it to me' about the single reply just offered. play_ordinal: user picks by position from the last list. play_sender: user picks by sender name from the last list.",
			},
			"ordinal": map[string]any{
				"type":        "integer",
				"minimum":     -1,
				"maximum":     maxSpokenPresentedReplies,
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
	case "list":
		in.Kind = SpokenPlayList
	case "play_pending":
		in.Kind = SpokenPlayPending
	case "play_it":
		in.Kind = SpokenPlayIt
	case "play_ordinal":
		in.Kind = SpokenPlayOrdinal
		n, ok := numberArg(args["ordinal"])
		if !ok || n == 0 || n < -1 || n > maxSpokenPresentedReplies {
			return SpokenPlayIntent{}, errors.New("play_pending_reply: ordinal must be -1 or 1-5")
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
