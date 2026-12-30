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

// Exact quote readback over a real scripted adapter. The fake upstream returns
// provider audio plus an output transcript chosen per case. Audio is released
// only for a verbatim transcript; every other transcript, and a revocation at
// the post-synthesis access recheck, releases no frames or playback.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

const exactAudioLead = "The build-red agent said "

type exactAudioCase struct {
	name, quote, providerTranscript, class string
	revokeAtRecheck                        bool
	wantRelease                            bool
}

// Over the scripted adapters the spoken text is the provider's output
// transcript, so ValidateExactRead (case and whitespace folding only) already
// rejects every non-verbatim transcript before synthesis, including the
// spoken-number pair that VerifyExactTranscript would accept.
var exactAudioCases = []exactAudioCase{
	{"verbatim_3pm", "Deploy finished at 3pm.", exactAudioLead + "Deploy finished at 3pm.", "both-pass", false, true},
	{"spoken_digit_5_vs_five", "Ship 5 builds.", exactAudioLead + "Ship five builds.", "both-pass", false, false},
	{"relaxed_only_3pm_vs_three_p_m", "Deploy finished at 3pm.", exactAudioLead + "Deploy finished at three p m.", "relaxed-pass/exact-reject", false, false},
	{"relaxed_only_3pm_vs_3_PM", "Deploy finished at 3pm.", exactAudioLead + "Deploy finished at 3 PM.", "relaxed-pass/exact-reject", false, false},
	{"mismatch_decimal_2_5_vs_two_point_five", "Use version 2.5 now.", exactAudioLead + "Use version two point five now.", "both-reject", false, false},
	{"mismatch_altered_digit", "Ship 5 builds.", exactAudioLead + "Ship 6 builds.", "both-reject", false, false},
	{"empty_transcript_with_audio", "Deploy finished at 3pm.", "", "both-reject", false, false},
	{"revoked_at_post_synthesis_recheck", "Deploy finished at 3pm.", exactAudioLead + "Deploy finished at 3pm.", "both-pass", true, false},
}

// transcriptRecallRecorder forwards the adapter's synthesis transcript so the
// session can check exact readback audio, as it can with the adapter directly.
type transcriptRecallRecorder struct {
	*recallRecorder
	ts voiceproto.TranscriptSynthesizer
}

func (r *transcriptRecallRecorder) SynthesizeSpeechWithTranscript(ctx context.Context, refID, text string, format voiceproto.AudioFormat, frameCount int) ([][]byte, string, error) {
	return r.ts.SynthesizeSpeechWithTranscript(ctx, refID, text, format, frameCount)
}

const exactAudioTagBase uint32 = 0xF2F20000

// ExactAudioConformance runs the exact quote readback audio cases over f.
func ExactAudioConformance(t *testing.T, provider string, f RecallFactory) {
	t.Helper()
	readExact := &recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 1, Exact: true}}}
	for i, c := range exactAudioCases {
		tag := exactAudioTagBase + uint32(i+1)
		t.Run(c.name, func(t *testing.T) {
			sub := f(t, map[uint32]RecallScript{tag: {Read: readExact, Answer: c.providerTranscript}})
			rec := &planRecorder{Provider: sub.Provider}
			disp := voiceproto.NewSimDispatcher(Directory())
			gate := &gatedDispatcher{Dispatcher: disp}
			now := time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC)
			rp := sub.Provider.(voiceproto.RecallProvider)
			ts, ok := sub.Provider.(voiceproto.TranscriptSynthesizer)
			if !ok {
				t.Fatalf("%s adapter does not report synthesis transcripts", provider)
			}
			sess := voiceproto.NewSession(&transcriptRecallRecorder{recallRecorder: &recallRecorder{planRecorder: rec, rp: rp}, ts: ts}, gate, voiceproto.SessionConfig{
				SessionID: "vs_exact_audio_adapter", Clock: func() time.Time { return now }, FeedCorrelation: true,
			})
			sess.SetAutoTurnsAllowed(true)
			fact := recall.Fact{
				Ref: "f1", Kind: recall.FactReply, Speaker: "build-red", Project: "red",
				RecordedAt: time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC),
				QuotedText: c.quote, Heard: recall.HeardPlayed, Verified: true,
				MessageID: "msg-exact-audio-a", AgentID: "agent-build-red",
			}
			rcl := &s5RecordingRecaller{defaultList: []recall.Fact{fact}, knownNames: []string{"build-red", "red"}, revokedAtCB: map[string]bool{}}
			if c.revokeAtRecheck {
				rcl.revokedAtCB["agent-build-red"] = true
			}
			sess.SetRecall(rcl, true)
			sess.SetRecallTuning(2*time.Second, time.Minute, 20)
			ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeSessionHello, ClientKind: voiceproto.ClientKindWeb,
				Audio: voiceproto.DefaultAudioFormat(), Capabilities: []string{voiceproto.CapabilityAutoTurns},
			})
			if err != nil {
				t.Fatalf("HandleHello: %v", err)
			}
			sess.DrainOutbound()
			r := &rig{sess: sess, epoch: ready.Epoch, rec: rec, disp: disp, gate: gate, subj: sub.Subject}

			if err := sess.HandleInputStart(voiceproto.InputStartMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart, Epoch: r.epoch,
				UtteranceID: "u_exact_audio", StreamID: 7, Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
			}, "req_u_exact_audio", "What did build-red say exactly?"); err != nil {
				t.Fatalf("HandleInputStart: %v", err)
			}
			pcm := UtteranceAudio(tag, 6)
			bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
			for i := 0; i < len(pcm); i += bpf {
				if err := sess.HandleInputFrame(voiceproto.AudioFrame{
					Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
					StreamID: 7, Epoch: r.epoch, Sequence: uint64(i / bpf), Payload: pcm[i:min(i+bpf, len(pcm))],
				}); err != nil {
					t.Fatalf("HandleInputFrame: %v", err)
				}
			}
			res, err := sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
				V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd, Epoch: r.epoch,
				UtteranceID: "u_exact_audio", StreamID: 7, Disposition: voiceproto.InputDispositionCommit, Reason: voiceproto.InputEndRelease,
			})
			if err != nil {
				t.Fatalf("AdmitCommit: %v", err)
			}
			r.wantAdmitted(t, res)
			r.drain()
			msgs, frames := sess.DrainOutbound()
			var state voiceproto.AnswerSourceState
			var caps []string
			starts := 0
			leak := false
			for _, m := range msgs {
				switch v := m.(type) {
				case voiceproto.AnswerSourceMessage:
					state = v.State
				case voiceproto.CaptionUpdateMessage:
					if v.Speaker == voiceproto.CaptionSpeakerAssistant {
						caps = append(caps, v.Text)
					}
				case voiceproto.PlaybackStartMessage:
					starts++
				}
				if raw, err := voiceproto.MarshalMessage(m); err == nil && strings.Contains(string(raw), c.quote) {
					leak = true
				}
			}
			q, _ := rcl.lastQuery()
			t.Logf("EXACTAUDIO provider=%s case=%s class=%s query_exact=%v state=%s frames=%d playback_start=%d captions=%q quote_in_wire=%v sends=%d",
				provider, c.name, c.class, q.Exact, state, len(frames), starts, caps, leak, len(disp.SentDMs()))
			if !q.Exact {
				t.Fatalf("precondition: exact query not issued: %+v", q)
			}
			if len(disp.SentDMs()) != 0 {
				t.Fatalf("read path sent %d DMs", len(disp.SentDMs()))
			}
			if c.wantRelease {
				if state != voiceproto.AnswerSourceVerified || len(frames) == 0 || starts == 0 || len(caps) == 0 || caps[0] != exactAudioLead+c.quote {
					t.Fatalf("verbatim exact not released truthfully: state=%s frames=%d starts=%d caps=%q", state, len(frames), starts, caps)
				}
				return
			}
			if len(frames) != 0 || starts != 0 {
				t.Fatalf("%s released frames=%d playback.start=%d", c.class, len(frames), starts)
			}
			if tr := c.providerTranscript; tr != "" && tr != exactAudioLead+c.quote {
				for _, m := range msgs {
					if raw, err := voiceproto.MarshalMessage(m); err == nil && strings.Contains(string(raw), tr) {
						t.Fatalf("unverified transcript reached the wire: %s", raw)
					}
				}
			}
			if c.revokeAtRecheck && (state != voiceproto.AnswerSourceAccessChanged || leak) {
				t.Fatalf("revoked: state=%s leak=%v", state, leak)
			}
		})
	}
}
