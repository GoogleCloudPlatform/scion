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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

func TestClassifyPendingQueueAsk(t *testing.T) {
	for _, u := range []string{
		"pending agent messages", "What are my pending agent messages?", "Do I have any pending agent messages?",
		"any pending replies", "how many pending agent messages do I have", "Read me my pending agent messages",
		"what agent messages are pending", "Summarize the pending agent replies please", "are there any waiting agent replies",
		"What's pending agent messages", "recap my pending messages",
	} {
		if got := ClassifyPendingQueueAsk(u); got != PendingQueuePlural {
			t.Errorf("%q: got %v, want plural", u, got)
		}
	}
	// Cue-bearing new/unread asks match; the same words without a pending or
	// agent cue stay with existing source routing.
	for _, u := range []string{"what are my new agent messages", "do I have any unread agent replies", "any unread voice messages"} {
		if got := ClassifyPendingQueueAsk(u); got != PendingQueuePlural {
			t.Errorf("%q: got %v, want plural", u, got)
		}
	}
	for _, u := range []string{"new messages", "unread messages", "what are my unread messages", "do I have any new messages", "any new replies", "messages waiting"} {
		if got := ClassifyPendingQueueAsk(u); got != PendingQueueNone {
			t.Errorf("%q: got %v, want none", u, got)
		}
	}
	for _, u := range []string{"pending", "Pending.", "what's pending", "anything pending", "is anything pending", "please pending"} {
		if got := ClassifyPendingQueueAsk(u); got != PendingQueueBare {
			t.Errorf("%q: got %v, want bare", u, got)
		}
	}
	for _, u := range []string{
		"Do I have messages?", "Do I have any messages?", "do i have messages", "DO I HAVE ANY MESSAGES?!",
		"Do I have messages.", "  Do  I  have   any   messages?  ",
		"Hey, do I have any messages?", "Please do I have messages?", "Do I have any messages, please?",
	} {
		if got := ClassifyPendingQueueAsk(u); got != PendingQueueMessages {
			t.Errorf("%q: got %v, want messages", u, got)
		}
	}
	for _, u := range []string{
		"", "check my scion inbox", "what's pending in my inbox", "pending messages in my inbox",
		"pending messages from Holly", "what did Holly say", `Holly said "pending"`, `she said "pending agent messages"`,
		"the pending deploy is stuck", "send pending to Build", "catch me up",
		"Do I have any messages in my inbox?", "Do I have messages in my Scion inbox?",
		"Do I have messages from Holly?", "Do I have any messages from Build?",
		"Do I have any messages about the deploy?", "Do I have any updates?",
		"Do I have any requests?", "Do I have any replies?",
		`Holly said "Do I have messages?"`, `She asked "Do I have any messages?"`,
		"Do I have messages to send?",
	} {
		if got := ClassifyPendingQueueAsk(u); got != PendingQueueNone {
			t.Errorf("%q: got %v, want none", u, got)
		}
	}
}

func TestClassifySourceMismatch_PendingQueueWrongTool(t *testing.T) {
	snap := Resolve(SessionFacts{
		RecallEnabled: true, InboxReadAvailable: true, VoiceQueueReadAvailable: true,
		ProviderSupportsRecall: true, ClientSupportsRecall: true,
	})
	proposals := map[string][]recall.FactRequest{
		"inbox":             {{Kind: recall.KindInbox}},
		"replies":           {{Kind: recall.KindReplies}},
		"replies_with_hint": {{Kind: recall.KindReplies, TargetHint: "build"}},
	}
	for name, reqs := range proposals {
		for _, pending := range []int{0, 1, 4} {
			if act, _ := ClassifySourceMismatchWithPending("What are my pending agent messages?", reqs, snap, pending); act != SourceMismatchPendingQueueRecap {
				t.Errorf("%s pending=%d plural: got %q", name, pending, act)
			}
			if act, _ := ClassifySourceMismatchWithPending("pending", reqs, snap, pending); act != SourceMismatchPendingQueueBare {
				t.Errorf("%s pending=%d bare: got %q", name, pending, act)
			}
			for _, u := range []string{"Do I have messages?", "Do I have any messages?"} {
				if act, _ := ClassifySourceMismatchWithPending(u, reqs, snap, pending); act != SourceMismatchPendingQueueMessages {
					t.Errorf("%s pending=%d %q: got %q, want %q", name, pending, u, act, SourceMismatchPendingQueueMessages)
				}
			}
		}
	}
	// Explicit Inbox asks keep the Inbox read.
	inbox := proposals["inbox"]
	for _, u := range []string{"check my scion inbox", "what's pending in my inbox", "summarize my inbox", "do I have any messages in my inbox?"} {
		if act, _ := ClassifySourceMismatchWithPending(u, inbox, snap, 3); act != SourceMismatchNone {
			t.Errorf("%q: got %q, want none", u, act)
		}
	}
}
