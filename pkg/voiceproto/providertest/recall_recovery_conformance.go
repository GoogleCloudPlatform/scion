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
	"encoding/json"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// RecallRecoveryRun is the content-free per-case record emitted as JSON in the
// test log: stream shape, playback outcome and counts only.
type RecallRecoveryRun struct {
	Case          string `json:"case"`
	AnswerState   string `json:"answer_state"`
	PlaybackStart int    `json:"playback_starts"`
	TotalFrames   int    `json:"total_frames"`
	FramesSent    int    `json:"final_frames_sent"`
	Captions      int    `json:"captions"`
	Delivery      string `json:"delivery"`
	SendCount     int    `json:"send_count"`
	ReplyAcks     int    `json:"reply_acks"`
}

type recoveryTurn struct {
	msgs   []voiceproto.Message
	frames []voiceproto.AudioFrame
	start  *voiceproto.PlaybackStartMessage
	ended  bool
	last   int64
}

func (rt *recoveryTurn) absorb(streamID uint32, msgs []voiceproto.Message, frames []voiceproto.AudioFrame) {
	rt.msgs = append(rt.msgs, msgs...)
	rt.frames = append(rt.frames, frames...)
	for _, m := range msgs {
		switch v := m.(type) {
		case voiceproto.PlaybackStartMessage:
			cp := v
			if rt.start == nil {
				rt.start = &cp
			}
		case voiceproto.PlaybackEndMessage:
			rt.ended = true
		}
	}
	for _, f := range frames {
		if f.StreamID == streamID && int64(f.Sequence) > rt.last {
			rt.last = int64(f.Sequence)
		}
	}
}

func recoveryScenarioFacts() map[string]recall.Facts {
	asOf := time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC)
	return map[string]recall.Facts{
		"ambiguous": {
			Status: recall.StatusAmbiguous, AsOf: asOf,
			Candidates: []recall.Candidate{{Agent: "build-red", Project: "red"}, {Agent: "build-blue", Project: "blue"}},
		},
		"needs_target": {Status: recall.StatusNeedsTarget, AsOf: asOf},
	}
}

// RecallRecoveryConformance proves, for the provider built by f, that a recall
// turn that needs a clarification or falls back to the unverified wording never
// plays bundled or local speech when the selected provider cannot speak it: the
// authorized text is shown once with the display-only "Audio unavailable."
// status, no audio frame is sent, nothing is marked played or heard, and
// nothing is sent. Revoked access stays neutral.
func RecallRecoveryConformance(t *testing.T, f RecallFactory) {
	t.Helper()
	cases := []struct {
		name  string
		tag   uint32
		facts func() recall.Facts
		state voiceproto.AnswerSourceState
	}{
		{"ambiguous", TagRecallETA, func() recall.Facts { return recoveryScenarioFacts()["ambiguous"] }, voiceproto.AnswerSourceUnavailable},
		{"needs_target", TagRecallETA, func() recall.Facts { return recoveryScenarioFacts()["needs_target"] }, voiceproto.AnswerSourceUnavailable},
		{"unverified_reply", TagRecallDoneClaim, func() recall.Facts { return recallFacts(DefaultRecallReply) }, voiceproto.AnswerSourceUnverifiedFallback},
	}
	for _, c := range cases {
		t.Run("AudioUnavailable_"+c.name, func(t *testing.T) {
			r, rt := recoveryAsk(t, f, c.tag, c.facts(), false)
			run := recoveryRun(t, r, rt, "audio_unavailable_"+c.name, c.state)
			if len(rt.frames) != 0 {
				t.Fatalf("%s: %d audio frames sent with no selected speech source", c.name, len(rt.frames))
			}
			// A stray completion for a playback that was never issued cannot
			// mark the answer played.
			_ = r.sess.HandlePlaybackAck(context.Background(), voiceproto.PlaybackAckMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: r.epoch,
				PlaybackID: "pb_cue_marker", Generation: 1, Seq: 0, Status: voiceproto.PlaybackAckCompleted,
			})
			for _, va := range r.sess.VisibleAnswers() {
				if va.Delivery == voiceproto.VisibleDeliveryPlaybackCompleted || va.PlaybackID != "" || va.Text == voiceproto.AudioUnavailableText {
					t.Fatalf("%s: visible = %+v, want caption-only answers excluding the status", c.name, va)
				}
			}
			run.ReplyAcks = len(r.sess.DrainReplyAcks())
			run.Delivery = string(voiceproto.VisibleDeliveryEmittedCaptionOnly)
			logRecoveryRun(t, run)
			if run.ReplyAcks != 0 || len(r.disp.SentDMs()) != 0 {
				t.Fatalf("%s: reply acks=%d sends=%d, want 0/0", c.name, run.ReplyAcks, len(r.disp.SentDMs()))
			}
		})
	}

	t.Run("AwayStaysSilentWithoutStatus", func(t *testing.T) {
		r := newRecallRig(t, f, DefaultRecallReply)
		r.rcl.facts = recoveryScenarioFacts()["ambiguous"]
		if err := r.sess.HandleActivityUpdate(context.Background(), voiceproto.ActivityUpdateMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeActivityUpdate, Epoch: r.epoch, Presence: voiceproto.PresenceAway,
		}); err != nil {
			t.Fatal(err)
		}
		r.capture(t, "u1", 1, TagRecallETA)
		r.wantAdmitted(t, r.commit(t, "u1", 1))
		r.drain()
		msgs, frames := r.sess.DrainOutbound()
		if len(frames) != 0 {
			t.Fatalf("away session received %d audio frames", len(frames))
		}
		for _, m := range msgs {
			if _, ok := m.(voiceproto.PlaybackStartMessage); ok {
				t.Fatal("away session started playback")
			}
		}
		if n := len(r.sess.DrainReplyAcks()); n != 0 || len(r.disp.SentDMs()) != 0 {
			t.Fatalf("reply acks=%d sends=%d", n, len(r.disp.SentDMs()))
		}
	})

	t.Run("RevokedAccessIsNeutralCaptionOnly", func(t *testing.T) {
		r, rt := recoveryAsk(t, f, TagRecallDoneClaim, recallFacts(DefaultRecallReply), true)
		if rt.start != nil {
			t.Fatalf("revoked access still produced playback: %+v", rt.start)
		}
		run := recoveryRun(t, r, rt, "revoked_access", voiceproto.AnswerSourceAccessChanged)
		logRecoveryRun(t, run)
		for _, m := range rt.msgs {
			if c, ok := m.(voiceproto.CaptionUpdateMessage); ok && c.Speaker == voiceproto.CaptionSpeakerAssistant && c.Text != voiceproto.RecallAccessChangedText {
				t.Fatalf("revoked caption = %q", c.Text)
			}
		}
	})
}

func recoveryAsk(t *testing.T, f RecallFactory, tag uint32, facts recall.Facts, revoke bool) (*recallRigState, *recoveryTurn) {
	t.Helper()
	r := newRecallRig(t, f, DefaultRecallReply)
	r.rcl.facts = facts
	r.rcl.revoked = revoke
	r.capture(t, "u1", 1, tag)
	r.wantAdmitted(t, r.commit(t, "u1", 1))
	r.drain()
	rt := &recoveryTurn{last: -1}
	msgs, frames := r.sess.DrainOutbound()
	streamID := uint32(0)
	for _, m := range msgs {
		if ps, ok := m.(voiceproto.PlaybackStartMessage); ok {
			streamID = ps.StreamID
		}
	}
	rt.absorb(streamID, msgs, frames)
	return r, rt
}

func recoveryRun(t *testing.T, r *recallRigState, rt *recoveryTurn, name string, want voiceproto.AnswerSourceState) RecallRecoveryRun {
	t.Helper()
	run := RecallRecoveryRun{Case: name, SendCount: len(r.disp.SentDMs())}
	status := 0
	for _, m := range rt.msgs {
		switch v := m.(type) {
		case voiceproto.AnswerSourceMessage:
			run.AnswerState = string(v.State)
		case voiceproto.CaptionUpdateMessage:
			if v.Speaker == voiceproto.CaptionSpeakerAssistant {
				run.Captions++
				if v.Text == voiceproto.AudioUnavailableText {
					status++
				}
			}
		case voiceproto.PlaybackStartMessage:
			run.PlaybackStart++
			run.TotalFrames = v.TotalFrames
		case voiceproto.ToolResultMessage:
			t.Fatalf("%s: unexpected tool.result", name)
		case voiceproto.SessionErrorMessage:
			t.Fatalf("%s: unexpected session.error: %+v", name, v)
		}
	}
	if run.AnswerState != string(want) {
		t.Fatalf("%s: answer.source state = %q, want %q", name, run.AnswerState, want)
	}
	// Authorized text plus exactly one display-only status; a revoked source
	// shows only the neutral text and no status.
	wantCaps, wantStatus := 2, 1
	if want == voiceproto.AnswerSourceAccessChanged {
		wantCaps, wantStatus = 1, 0
	}
	if run.Captions != wantCaps || status != wantStatus {
		t.Fatalf("%s: captions = %d (status %d), want %d (status %d)", name, run.Captions, status, wantCaps, wantStatus)
	}
	if run.SendCount != 0 || r.disp.DispatchCalls("req_u1") != 0 {
		t.Fatalf("%s: sends = %d, want 0", name, run.SendCount)
	}
	if run.PlaybackStart != 0 {
		t.Fatalf("%s: playback starts = %d, want 0 (no bundled or local speech)", name, run.PlaybackStart)
	}
	return run
}

func logRecoveryRun(t *testing.T, run RecallRecoveryRun) {
	t.Helper()
	raw, _ := json.Marshal(run)
	t.Logf("RecallRecoveryRun %s", raw)
}

func ackRecovery(t *testing.T, r *recallRigState, pb *voiceproto.PlaybackStartMessage, status voiceproto.PlaybackAckStatus, seq int64) {
	t.Helper()
	if err := r.sess.HandlePlaybackAck(context.Background(), voiceproto.PlaybackAckMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypePlaybackAck, Epoch: r.epoch,
		PlaybackID: pb.PlaybackID, Generation: pb.Generation, Seq: seq, Status: status,
	}); err != nil {
		t.Fatalf("ack %s: %v", status, err)
	}
}

// recoveryPlayOut acknowledges progress until the Hub has sent every frame.
func recoveryPlayOut(t *testing.T, r *recallRigState, rt *recoveryTurn) {
	t.Helper()
	for range 400 {
		if rt.ended {
			return
		}
		if rt.last >= 0 {
			ackRecovery(t, r, rt.start, voiceproto.PlaybackAckProgress, rt.last)
		}
		msgs, frames := r.sess.DrainOutbound()
		rt.absorb(rt.start.StreamID, msgs, frames)
	}
	t.Fatalf("stream never finished: last=%d total=%d", rt.last, rt.start.TotalFrames)
}
