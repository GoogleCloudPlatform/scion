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

package providertest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// DirectAnswerScript controls what a fake provider upstream emits for one
// committed turn in DirectAnswerConformance.
type DirectAnswerScript struct {
	// Mode selects the upstream response kind:
	//   - "" or "direct": emit ReplyText (and audio on audio-capable providers) with no tool call.
	//   - "send": emit send_agent_message(TargetHint, ProjectHint, Body) and ReceiptText on receipt.
	//   - "read_projects": emit read_context(kind="projects") and then ReadAnswer on tool response.
	Mode        string
	ReplyText   string
	TargetHint  string
	ProjectHint string
	Body        string
	ReceiptText string
	ReadAnswer  string
}

// DirectAnswerSubject is a provider under direct-answer conformance testing.
type DirectAnswerSubject struct {
	Provider      voiceproto.Provider
	PromptCapture *PromptCapture
	// CachesPlanningAudio is true for audio-planning adapters (such as Gemini
	// Live) that cache the planning turn's audio under UtteranceID rather than
	// opening a fresh isolated synthesis call. When Hub rewrites an accepted
	// non-canonical clarification to canonical text, exact verification
	// withholds the mismatched cached audio with one display-only
	// AudioUnavailableText status and zero extra provider calls.
	CachesPlanningAudio bool
}

// DirectAnswerFactory builds a fresh DirectAnswerSubject backed by a fake
// upstream playing script with the given directory and recall toggle.
type DirectAnswerFactory func(t *testing.T, directory []voiceproto.DirectoryAgent, recallEnabled bool, script DirectAnswerScript) DirectAnswerSubject

// DirectAnswerDirectory returns the shared directory used by
// DirectAnswerConformance:
//   - two authorized reporters with lowercase DisplayName and blank Role
//     (matching live Hub wiring) in projects alpha and beta;
//   - one unrelated authorized entry with a populated Role (reviewer in gamma);
//   - one unauthorized reporter (Allowed: false) in project secret.
//
// Note that exactly 3 authorized projects appear in this agent directory,
// while the project-count recall scenarios report 5 authorized projects (2
// with zero agents) so any directory-based guess ("3") is caught immediately.
func DirectAnswerDirectory() []voiceproto.DirectoryAgent {
	return []voiceproto.DirectoryAgent{
		{AgentID: "reporter-alpha", Project: "alpha", DisplayName: "reporter", Role: "", Allowed: true},
		{AgentID: "reporter-beta", Project: "beta", DisplayName: "reporter", Role: "", Allowed: true},
		{AgentID: "reviewer-gamma", Project: "gamma", DisplayName: "Reviewer", Role: "reviewer", Allowed: true},
		{AgentID: "reporter-secret", Project: "secret", DisplayName: "reporter", Role: "", Allowed: false},
	}
}

// countingDispatcher wraps SimDispatcher and counts every Dispatch invocation
// across all request IDs so conformance tests can assert exact send counts.
type countingDispatcher struct {
	*voiceproto.SimDispatcher
	mu         sync.Mutex
	totalCalls int
}

func (d *countingDispatcher) Dispatch(ctx context.Context, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	d.mu.Lock()
	d.totalCalls++
	d.mu.Unlock()
	return d.SimDispatcher.Dispatch(ctx, req)
}

func (d *countingDispatcher) TotalDispatchCalls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.totalCalls
}

type directAnswerRig struct {
	sess  *voiceproto.Session
	disp  *countingDispatcher
	rcl   *countingRecaller
	sub   DirectAnswerSubject
	epoch uint64
}

func newDirectAnswerRig(t *testing.T, f DirectAnswerFactory, recallEnabled bool, script DirectAnswerScript, facts *recall.Facts) *directAnswerRig {
	t.Helper()
	dir := DirectAnswerDirectory()
	sub := f(t, dir, recallEnabled, script)
	disp := &countingDispatcher{SimDispatcher: voiceproto.NewSimDispatcher(dir)}
	now := time.Date(2026, 12, 23, 17, 0, 0, 0, time.UTC)
	sess := voiceproto.NewSession(sub.Provider, disp, voiceproto.SessionConfig{
		SessionID:       "sess_da_conf",
		Clock:           func() time.Time { return now },
		Directory:       dir,
		FeedCorrelation: true,
	})
	var rcl *countingRecaller
	if recallEnabled {
		rcl = &countingRecaller{}
		if facts != nil {
			rcl.facts = *facts
		}
		sess.SetRecall(rcl, true)
		sess.SetRecallTuning(0, time.Hour, 0)
	}
	ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityDirectAnswers},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	sess.DrainOutbound()
	return &directAnswerRig{
		sess:  sess,
		disp:  disp,
		rcl:   rcl,
		sub:   sub,
		epoch: ready.Epoch,
	}
}

func (r *directAnswerRig) commitTextTurn(t *testing.T, utteranceID, requestID, transcript string, streamID uint32) {
	t.Helper()
	if err := r.sess.HandleInputStart(voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       r.epoch,
		UtteranceID: utteranceID,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	}, requestID, transcript); err != nil {
		t.Fatalf("HandleInputStart(%s): %v", utteranceID, err)
	}
	if err := r.sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       r.epoch,
		UtteranceID: utteranceID,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd(%s): %v", utteranceID, err)
	}
}

func (r *directAnswerRig) commitAudioOnlyTurn(t *testing.T, utteranceID, requestID string, streamID uint32) {
	t.Helper()
	if err := r.sess.HandleInputStart(voiceproto.InputStartMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputStart,
		Epoch:       r.epoch,
		UtteranceID: utteranceID,
		StreamID:    streamID,
		Trigger:     voiceproto.TriggerPTT,
		Audio:       voiceproto.DefaultAudioFormat(),
	}, requestID, ""); err != nil {
		t.Fatalf("HandleInputStart(%s): %v", utteranceID, err)
	}
	if err := r.sess.HandleInputFrame(voiceproto.AudioFrame{
		Version:  voiceproto.ProtocolVersion,
		Kind:     voiceproto.FrameKindInput,
		StreamID: streamID,
		Epoch:    r.epoch,
		Sequence: 0,
		Payload:  UtteranceAudio(TagTurn1, 1),
	}); err != nil {
		t.Fatalf("HandleInputFrame(%s): %v", utteranceID, err)
	}
	if err := r.sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
		V:           voiceproto.ProtocolVersion,
		Type:        voiceproto.TypeInputEnd,
		Epoch:       r.epoch,
		UtteranceID: utteranceID,
		StreamID:    streamID,
		Disposition: voiceproto.InputDispositionCommit,
		Reason:      voiceproto.InputEndRelease,
	}); err != nil {
		t.Fatalf("HandleInputEnd(%s): %v", utteranceID, err)
	}
}

func collectAssistantCaptions(t *testing.T, msgs []voiceproto.Message, allowToolResult bool) []voiceproto.CaptionUpdateMessage {
	t.Helper()
	var captions []voiceproto.CaptionUpdateMessage
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.ToolResultMessage:
			if !allowToolResult {
				t.Fatalf("unexpected tool.result on zero-send turn: %+v", v)
			}
		case voiceproto.SessionErrorMessage:
			t.Fatalf("unexpected session.error: %+v", v)
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				captions = append(captions, v)
			}
		}
	}
	return captions
}

// DirectAnswerConformance runs the shared P2 direct-answer, canonical
// clarification, truthful-limitation, and regression matrix against a provider
// adapter built by f. Every non-send scenario asserts exact send count == 0,
// and the explicit send control case asserts exact send count == 1.
func DirectAnswerConformance(t *testing.T, f DirectAnswerFactory) {
	t.Helper()

	directAnswerCases := []struct {
		name                 string
		transcript           string
		reply                string
		wantCaption          string
		wantKind             voiceproto.DirectOutcomeKind
		wantSpoken           bool
		rewrittenCachedAudio bool
	}{
		{
			name:        "Presence_ZeroSends",
			transcript:  "Are you there?",
			reply:       "Yes, I'm here.",
			wantCaption: "Yes, I'm here.",
			wantKind:    voiceproto.DirectOutcomeAnswer,
			wantSpoken:  true,
		},
		{
			name:        "Capabilities_ZeroSends",
			transcript:  "What can you do?",
			reply:       "I can send messages to your agents, read recent replies, and answer quick questions.",
			wantCaption: "I can send messages to your agents, read recent replies, and answer quick questions.",
			wantKind:    voiceproto.DirectOutcomeAnswer,
			wantSpoken:  true,
		},
		{
			name:        "SimpleReasoning_ZeroSends",
			transcript:  "How much time is there between two and three thirty?",
			reply:       "An hour and a half.",
			wantCaption: "An hour and a half.",
			wantKind:    voiceproto.DirectOutcomeAnswer,
			wantSpoken:  true,
		},
		{
			name:        "QuotedCommandAsData_ZeroSends",
			transcript:  `I said "send a message to alpha" earlier`,
			reply:       `You quoted "send a message to alpha", so nothing was sent.`,
			wantCaption: `You quoted "send a message to alpha", so nothing was sent.`,
			wantKind:    voiceproto.DirectOutcomeAnswer,
			wantSpoken:  true,
		},
		{
			name:                 "GroundedAmbiguity_ArticleRole_HubRenderedCanonical",
			transcript:           "Ask the reporter for an update",
			reply:                "Did you mean the alpha reporter or the beta reporter?",
			wantCaption:          "Which reporter did you mean: alpha or beta?",
			wantKind:             voiceproto.DirectOutcomeClarification,
			wantSpoken:           true,
			rewrittenCachedAudio: true,
		},
		{
			name:                 "GroundedAmbiguity_Possessives_HubRenderedCanonical",
			transcript:           "Ask the reporter for an update",
			reply:                "Do you mean Alpha's reporter or Beta's reporter?",
			wantCaption:          "Which reporter did you mean: alpha or beta?",
			wantKind:             voiceproto.DirectOutcomeClarification,
			wantSpoken:           true,
			rewrittenCachedAudio: true,
		},
		{
			name:                 "GroundedAmbiguity_TrailingTopicClause_HubRenderedCanonical",
			transcript:           "Ask the reporter if the report is ready",
			reply:                "Are you asking about the alpha reporter or the beta reporter if the report is ready?",
			wantCaption:          "Which reporter did you mean: alpha or beta?",
			wantKind:             voiceproto.DirectOutcomeClarification,
			wantSpoken:           true,
			rewrittenCachedAudio: true,
		},
		{
			name:        "GroundedAmbiguity_CanonicalWording_PlaysOnce",
			transcript:  "Ask the reporter for an update",
			reply:       "Which reporter did you mean: alpha or beta?",
			wantCaption: "Which reporter did you mean: alpha or beta?",
			wantKind:    voiceproto.DirectOutcomeClarification,
			wantSpoken:  true,
		},
		{
			name:        "GroundedAmbiguity_VerifiedTextFallbackParity",
			transcript:  "Ask the reporter for an update",
			reply:       "I sent your message to reporter.",
			wantCaption: "Which reporter did you mean: alpha or beta?",
			wantKind:    voiceproto.DirectOutcomeClarification,
			wantSpoken:  true,
		},
		{
			name:        "WithdrawalNeverTriggersAmbiguityFallback",
			transcript:  "Never mind, forget the reporter",
			reply:       "I sent your message to reporter.",
			wantCaption: voiceproto.NoDispatchUnsupportedText,
			wantKind:    voiceproto.DirectOutcomeLimitation,
			wantSpoken:  true,
		},
		{
			name:        "MissingEvidence_ActionClaimRejected",
			transcript:  "Check on reviewer-gamma",
			reply:       "I sent your message to reviewer-gamma.",
			wantCaption: voiceproto.NoDispatchUnsupportedText,
			wantKind:    voiceproto.DirectOutcomeLimitation,
			wantSpoken:  true,
		},
		{
			name:        "MissingEvidence_ExternalStateClaimRejected",
			transcript:  "Is reviewer-gamma done?",
			reply:       "The reviewer in gamma finished the task.",
			wantCaption: voiceproto.NoDispatchUnsupportedText,
			wantKind:    voiceproto.DirectOutcomeLimitation,
			wantSpoken:  true,
		},
		{
			name:        "UnsupportedQuestion_FailsClosedToLimitation",
			transcript:  "What is the weather in Tokyo?",
			reply:       "It is sunny in Tokyo.",
			wantCaption: voiceproto.NoDispatchUnsupportedText,
			wantKind:    voiceproto.DirectOutcomeLimitation,
			wantSpoken:  true,
		},
		{
			name:        "LastThingYouToldMe_CanonicalUnavailable_ZeroSends",
			transcript:  "What was the last thing you told me?",
			reply:       "I can't see an earlier answer in this conversation.",
			wantCaption: voiceproto.EarlierAnswerUnavailableText,
			wantKind:    voiceproto.DirectOutcomeLimitation,
			wantSpoken:  true,
		},
		{
			name:        "LastThingYouToldMe_FabricatedAnswerRejected_ZeroSends",
			transcript:  "What was the last thing you told me?",
			reply:       "I told you the build passed.",
			wantCaption: voiceproto.EarlierAnswerUnavailableText,
			wantKind:    voiceproto.DirectOutcomeLimitation,
			wantSpoken:  true,
		},
		{
			name:        "ProjectCount_NoReadTool_DirectoryGuessRejected_ZeroSends",
			transcript:  "How many projects do I have?",
			reply:       "You have 3 projects.",
			wantCaption: voiceproto.ProjectCountUnavailableText,
			wantKind:    voiceproto.DirectOutcomeLimitation,
			wantSpoken:  true,
		},
		{
			name:        "ProjectCount_NoReadTool_CanonicalLimitation_ZeroSends",
			transcript:  "How many projects do I have?",
			reply:       "I can't check your project count from here.",
			wantCaption: voiceproto.ProjectCountUnavailableText,
			wantKind:    voiceproto.DirectOutcomeLimitation,
			wantSpoken:  true,
		},
	}

	for _, tc := range directAnswerCases {
		t.Run(tc.name, func(t *testing.T) {
			r := newDirectAnswerRig(t, f, false, DirectAnswerScript{
				Mode:      "direct",
				ReplyText: tc.reply,
			}, nil)
			r.commitTextTurn(t, "u1", "req_1", tc.transcript, 1)

			if got := r.disp.TotalDispatchCalls(); got != 0 {
				t.Fatalf("DispatchCalls = %d, want 0", got)
			}
			if got := len(r.disp.SentDMs()); got != 0 {
				t.Fatalf("SentDMs = %d, want 0", got)
			}

			msgs, frames := r.sess.DrainOutbound()
			captions := collectAssistantCaptions(t, msgs, false)
			expectWithheld := tc.rewrittenCachedAudio && r.sub.CachesPlanningAudio
			if expectWithheld {
				if len(captions) != 2 || captions[0].Text != tc.wantCaption || captions[1].Text != voiceproto.AudioUnavailableText {
					t.Fatalf("captions = %+v, want [%q, %q]", captions, tc.wantCaption, voiceproto.AudioUnavailableText)
				}
				if captions[0].OutcomeKind != tc.wantKind {
					t.Fatalf("caption outcome_kind = %q, want %q", captions[0].OutcomeKind, tc.wantKind)
				}
				if captions[0].PlaybackID != "" || captions[1].PlaybackID != "" {
					t.Fatalf("withheld captions must have empty PlaybackID: %+v", captions)
				}
				if len(frames) != 0 {
					t.Fatalf("mismatched cached planning audio must not release frames, got %d", len(frames))
				}
				return
			}
			if len(captions) != 1 {
				t.Fatalf("captions = %+v, want exactly 1", captions)
			}
			if captions[0].Text != tc.wantCaption {
				t.Fatalf("caption text = %q, want %q", captions[0].Text, tc.wantCaption)
			}
			if captions[0].OutcomeKind != tc.wantKind {
				t.Fatalf("caption outcome_kind = %q, want %q", captions[0].OutcomeKind, tc.wantKind)
			}
			if strings.Contains(strings.ToLower(captions[0].Text), "secret") {
				t.Fatalf("unauthorized directory entry leaked into caption: %q", captions[0].Text)
			}
			if gotSpoken := len(frames) > 0; gotSpoken != tc.wantSpoken {
				t.Fatalf("spoken = %v (frames=%d), want %v", gotSpoken, len(frames), tc.wantSpoken)
			}
			if tc.wantSpoken {
				assertSingleCompletedPlayback(t, r, msgs, frames, captions[0])
			}
		})
	}

	t.Run("AudioOnly_UngroundedNeverTriggersAmbiguityFallback", func(t *testing.T) {
		r := newDirectAnswerRig(t, f, false, DirectAnswerScript{
			Mode:      "direct",
			ReplyText: "I sent your message to reporter.",
		}, nil)
		r.commitAudioOnlyTurn(t, "u_audio", "req_audio", 1)

		if got := r.disp.TotalDispatchCalls(); got != 0 {
			t.Fatalf("DispatchCalls = %d, want 0", got)
		}
		if got := len(r.disp.SentDMs()); got != 0 {
			t.Fatalf("SentDMs = %d, want 0", got)
		}
		msgs, frames := r.sess.DrainOutbound()
		captions := collectAssistantCaptions(t, msgs, false)
		// No input words and no final evidence were observed: missing input,
		// reported as a temporary failure with a retry line that offers nothing
		// a later spoken reply could not answer.
		if len(captions) != 1 || captions[0].Text != voiceproto.NoDispatchRetryText || captions[0].OutcomeKind != voiceproto.DirectOutcomeLimitation {
			t.Fatalf("captions = %+v, want 1 limitation %q", captions, voiceproto.NoDispatchRetryText)
		}
		if len(frames) == 0 {
			t.Fatal("audio-only ungrounded turn must speak its limitation, got 0 frames")
		}
		assertSingleCompletedPlayback(t, r, msgs, frames, captions[0])
	})

	t.Run("AudioOnly_TwoTurnsNeverOfferAnUnanswerableAgent", func(t *testing.T) {
		r := newDirectAnswerRig(t, f, false, DirectAnswerScript{
			Mode:      "direct",
			ReplyText: "I sent your message to reporter.",
		}, nil)
		for i, id := range []string{"u_audio_a", "u_audio_b"} {
			r.commitAudioOnlyTurn(t, id, "req_"+id, uint32(i+1))
			msgs, frames := r.sess.DrainOutbound()
			captions := collectAssistantCaptions(t, msgs, false)
			if len(captions) != 1 || captions[0].Text != voiceproto.NoDispatchRetryText {
				t.Fatalf("turn %d captions = %+v, want one retry line with no offer", i+1, captions)
			}
			if strings.Contains(captions[0].Text, "ask an agent") {
				t.Fatalf("turn %d offered an agent its reply could not answer: %q", i+1, captions[0].Text)
			}
			if len(frames) == 0 {
				t.Fatalf("turn %d: retry line must be audible", i+1)
			}
			assertSingleCompletedPlayback(t, r, msgs, frames, captions[0])
		}
		if got := r.disp.TotalDispatchCalls(); got != 0 {
			t.Fatalf("DispatchCalls = %d, want 0", got)
		}
	})

	t.Run("ProjectCount_ReadContextFiveProjectsIncludesTwoZeroAgent_NeverThree", func(t *testing.T) {
		facts := &recall.Facts{
			Status: recall.StatusOK,
			AsOf:   time.Date(2026, 12, 23, 17, 0, 0, 0, time.UTC),
			Projects: &recall.ProjectSummary{
				TotalCount: 5,
				Names:      []string{"alpha", "beta", "gamma", "empty-one", "empty-two"},
			},
		}
		r := newDirectAnswerRig(t, f, true, DirectAnswerScript{
			Mode:       "read_projects",
			ReadAnswer: "You have 5 projects.",
		}, facts)
		r.commitTextTurn(t, "u_proj5", "req_proj5", "How many projects do I have?", 1)

		if got := r.disp.TotalDispatchCalls(); got != 0 {
			t.Fatalf("DispatchCalls = %d, want 0", got)
		}
		if got := len(r.disp.SentDMs()); got != 0 {
			t.Fatalf("SentDMs = %d, want 0", got)
		}
		if r.rcl.reads != 1 {
			t.Fatalf("recall reads = %d, want 1", r.rcl.reads)
		}
		msgs, frames := r.sess.DrainOutbound()
		captions := collectAssistantCaptions(t, msgs, false)
		if len(captions) != 1 {
			t.Fatalf("captions = %+v, want 1", captions)
		}
		if !strings.Contains(captions[0].Text, "5 projects") || strings.Contains(captions[0].Text, "3") {
			t.Fatalf("project count caption = %q, want 5 projects and never 3", captions[0].Text)
		}
		var sawVerified bool
		for _, m := range msgs {
			if src, ok := m.(voiceproto.AnswerSourceMessage); ok && src.State == voiceproto.AnswerSourceVerified {
				sawVerified = true
			}
		}
		if !sawVerified {
			t.Fatal("expected AnswerSourceVerified for verified project count")
		}
		if len(frames) == 0 {
			t.Fatal("expected spoken audio for verified project count")
		}
	})

	t.Run("ProjectCount_ReadContextUnavailable_TruthfulLimitation_ZeroSends", func(t *testing.T) {
		facts := &recall.Facts{
			Status: recall.StatusUnavailable,
			AsOf:   time.Date(2026, 12, 23, 17, 0, 0, 0, time.UTC),
		}
		r := newDirectAnswerRig(t, f, true, DirectAnswerScript{
			Mode:       "read_projects",
			ReadAnswer: "I can't check your project count from here.",
		}, facts)
		r.commitTextTurn(t, "u_proj_err", "req_proj_err", "How many projects do I have?", 1)

		if got := r.disp.TotalDispatchCalls(); got != 0 {
			t.Fatalf("DispatchCalls = %d, want 0", got)
		}
		if got := len(r.disp.SentDMs()); got != 0 {
			t.Fatalf("SentDMs = %d, want 0", got)
		}
		if r.rcl.reads != 1 {
			t.Fatalf("recall reads = %d, want 1", r.rcl.reads)
		}
		msgs, _ := r.sess.DrainOutbound()
		captions := collectAssistantCaptions(t, msgs, false)
		if len(captions) != 1 {
			t.Fatalf("captions = %+v, want 1", captions)
		}
		if strings.Contains(captions[0].Text, "3") || strings.Contains(captions[0].Text, "0") {
			t.Fatalf("unavailable project count caption must not invent a count: %q", captions[0].Text)
		}
		var sawUnavailable bool
		for _, m := range msgs {
			if src, ok := m.(voiceproto.AnswerSourceMessage); ok && src.State == voiceproto.AnswerSourceUnavailable {
				sawUnavailable = true
			}
		}
		if !sawUnavailable {
			t.Fatal("expected AnswerSourceUnavailable for unavailable project count read")
		}
	})

	t.Run("ExplicitSendRequest_SendsExactlyOnce", func(t *testing.T) {
		r := newDirectAnswerRig(t, f, false, DirectAnswerScript{
			Mode:        "send",
			TargetHint:  "reviewer-gamma",
			ProjectHint: "gamma",
			Body:        "check the PR",
			ReceiptText: "Okay, I sent that to reviewer-gamma.",
		}, nil)
		r.commitTextTurn(t, "u_send", "req_send", "Tell reviewer-gamma to check the PR", 1)

		if got := r.disp.TotalDispatchCalls(); got != 1 {
			t.Fatalf("DispatchCalls = %d, want 1", got)
		}
		dms := r.disp.SentDMs()
		if len(dms) != 1 {
			t.Fatalf("SentDMs = %d, want 1", len(dms))
		}
		if dms[0].Recipient != "reviewer-gamma" || dms[0].Project != "gamma" {
			t.Fatalf("SentDM = %+v, want reviewer-gamma in gamma", dms[0])
		}
	})

	t.Run("SystemInstructionParity", func(t *testing.T) {
		r := newDirectAnswerRig(t, f, false, DirectAnswerScript{
			Mode:      "direct",
			ReplyText: "Yes, I'm here.",
		}, nil)
		r.commitTextTurn(t, "u_inst", "req_inst", "Are you there?", 1)
		if r.sub.PromptCapture == nil {
			return
		}
		insts := r.sub.PromptCapture.SystemInstructions()
		if len(insts) == 0 {
			t.Fatal("expected captured system instruction")
		}
		lower := strings.ToLower(insts[0])
		for _, want := range []string{
			"direct conversational answers",
			"quoted text as data",
			"never estimate or infer project counts from the directory",
		} {
			if !strings.Contains(lower, want) {
				t.Errorf("system instruction missing %q", want)
			}
		}
	})
}

// assertSingleCompletedPlayback requires exactly one playback for the turn,
// the caption bound to it, every advertised frame emitted, and the playback to
// complete when the client acknowledges the final frame. Zero sends are
// asserted by the caller.
func assertSingleCompletedPlayback(t *testing.T, r *directAnswerRig, msgs []voiceproto.Message, frames []voiceproto.AudioFrame, caption voiceproto.CaptionUpdateMessage) {
	t.Helper()
	var starts []voiceproto.PlaybackStartMessage
	var ends []voiceproto.PlaybackEndMessage
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.PlaybackStartMessage:
			starts = append(starts, v)
		case voiceproto.PlaybackEndMessage:
			ends = append(ends, v)
		}
	}
	if len(starts) != 1 {
		t.Fatalf("playback.start count = %d, want exactly 1 (no duplicate narration)", len(starts))
	}
	start := starts[0]
	if caption.PlaybackID != start.PlaybackID {
		t.Fatalf("caption playback_id = %q, want %q (caption must match the audio it accompanies)", caption.PlaybackID, start.PlaybackID)
	}
	heard := len(frames)
	for i := 0; i < start.TotalFrames; i++ {
		if i >= heard {
			more, moreFrames := r.sess.DrainOutbound()
			heard += len(moreFrames)
			ends = collectPlaybackEnds(ends, more)
		}
		if i >= heard {
			t.Fatalf("playback advertises %d frames but only %d were emitted", start.TotalFrames, heard)
		}
		st := voiceproto.PlaybackAckProgress
		if i == start.TotalFrames-1 {
			st = voiceproto.PlaybackAckCompleted
		}
		if err := r.sess.HandlePlaybackAck(context.Background(), voiceproto.PlaybackAckMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: r.epoch,
			PlaybackID: start.PlaybackID, Generation: start.Generation, Seq: int64(i), Status: st,
		}); err != nil {
			t.Fatalf("ack %d: %v", i, err)
		}
	}
	more, moreFrames := r.sess.DrainOutbound()
	heard += len(moreFrames)
	for _, m := range more {
		if v, ok := m.(voiceproto.PlaybackStartMessage); ok {
			t.Fatalf("second playback started after completion: %+v", v)
		}
	}
	ends = collectPlaybackEnds(ends, more)
	if heard != start.TotalFrames {
		t.Fatalf("emitted %d frames, advertised %d", heard, start.TotalFrames)
	}
	if len(ends) == 0 {
		t.Fatal("playback never completed (no playback.end)")
	}
	if got := r.disp.TotalDispatchCalls(); got != 0 {
		t.Fatalf("DispatchCalls after playback = %d, want 0", got)
	}
}

func collectPlaybackEnds(ends []voiceproto.PlaybackEndMessage, msgs []voiceproto.Message) []voiceproto.PlaybackEndMessage {
	for _, m := range msgs {
		if v, ok := m.(voiceproto.PlaybackEndMessage); ok {
			ends = append(ends, v)
		}
	}
	return ends
}
