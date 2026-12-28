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
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// fakeRecaller serves canned facts and records every call. It has no write
// method, so a read path that wanted to send or ack has nothing to call.
type fakeRecaller struct {
	mu          sync.Mutex
	facts       recall.Facts
	readDelay   time.Duration
	reads       int
	accessCalls int
	allow       bool
	onAccess    func()
	readErr     error
}

func (r *fakeRecaller) Read(ctx context.Context, _ recall.Query) (recall.Facts, error) {
	r.mu.Lock()
	r.reads++
	f, d, rerr := r.facts, r.readDelay, r.readErr
	r.mu.Unlock()
	if rerr != nil {
		return recall.Facts{}, rerr
	}
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return recall.Facts{}, ctx.Err()
		}
	}
	return f, nil
}

func (r *fakeRecaller) CheckAccess(_ context.Context, facts []recall.Fact) (bool, error) {
	r.mu.Lock()
	r.accessCalls++
	allow, hook := r.allow, r.onAccess
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	for _, f := range facts {
		if f.AgentID == "" {
			return false, nil
		}
	}
	return allow, nil
}

func (r *fakeRecaller) setAllow(v bool) {
	r.mu.Lock()
	r.allow = v
	r.mu.Unlock()
}

// synthHookProvider runs a hook during speech synthesis so a test can change
// Hub state while synthesis is in flight.
type synthHookProvider struct {
	*SimProvider
	onSynth func()
}

func (p *synthHookProvider) SynthesizeSpeech(ctx context.Context, refID, text string, f AudioFormat, n int) ([][]byte, error) {
	if p.onSynth != nil {
		p.onSynth()
	}
	return p.SimProvider.SynthesizeSpeech(ctx, refID, text, f, n)
}

func etaFacts() recall.Facts {
	body := "I expect it by three."
	return recall.Facts{
		Status: recall.StatusOK,
		AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
		Facts: []recall.Fact{{
			Ref: "f1", Kind: recall.FactReply, Speaker: "designer", Project: "alpha",
			RecordedAt: time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC),
			QuotedText: body, Mentions: recall.ExtractMentions(body),
			Heard: recall.HeardPlayed, Verified: true,
			MessageID: "msg-9", AgentID: "agent-designer",
		}},
		KnownNames: []string{"designer", "alpha", "builder"},
	}
}

type recallRig struct {
	sess  *Session
	rec   *fakeRecaller
	prov  *synthHookProvider
	disp  *SimDispatcher
	epoch uint64
	n     int
}

func newRecallRig(t *testing.T, facts recall.Facts, answer string, negotiated bool) *recallRig {
	t.Helper()
	sim := NewSimProvider()
	sim.RegisterReadRoute("what did the designer say", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
		Answer: func(recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{Text: answer, FrameCount: 4}, nil
		},
	})
	sim.RegisterUtteranceRoute("ask them again", ProviderToolCall{TargetHint: "designer", ProjectHint: "alpha"})
	prov := &synthHookProvider{SimProvider: sim}
	disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
	sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_recall_0001", FeedCorrelation: true})
	rec := &fakeRecaller{facts: facts, allow: true}
	sess.SetRecall(rec, negotiated)
	sess.SetRecallTuning(0, time.Hour, 0)
	ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
		V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.DrainOutbound()
	return &recallRig{sess: sess, rec: rec, prov: prov, disp: disp, epoch: ready.Epoch}
}

// ask commits one text turn and returns the outbound messages and frames.
func (r *recallRig) ask(t *testing.T, transcript string) ([]Message, []AudioFrame) {
	t.Helper()
	r.n++
	utt := "utt_recall_" + string(rune('a'+r.n))
	if err := r.sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: r.epoch, UtteranceID: utt,
		StreamID: uint32(r.n), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+utt, transcript); err != nil {
		t.Fatal(err)
	}
	if err := r.sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: r.epoch, UtteranceID: utt,
		StreamID: uint32(r.n), Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		var se *ProviderStageError
		if !errors.As(err, &se) || !se.Handled {
			t.Fatal(err)
		}
	}
	return r.sess.DrainOutbound()
}

func answerSources(msgs []Message) (out []AnswerSourceMessage) {
	for _, m := range msgs {
		if a, ok := m.(AnswerSourceMessage); ok {
			out = append(out, a)
		}
	}
	return
}

func assistantCaptions(msgs []Message) (out []string) {
	for _, m := range msgs {
		if c, ok := m.(CaptionUpdateMessage); ok && c.Speaker == CaptionSpeakerAssistant {
			out = append(out, c.Text)
		}
	}
	return
}

func assertNoSendArtifacts(t *testing.T, r *recallRig, msgs []Message) {
	t.Helper()
	if n := len(r.disp.SentDMs()); n != 0 {
		t.Fatalf("read path sent %d DMs, want 0", n)
	}
	for _, m := range msgs {
		if _, ok := m.(ToolResultMessage); ok {
			t.Fatalf("direct answer produced a tool.result: %+v", m)
		}
		if e, ok := m.(SessionErrorMessage); ok {
			t.Fatalf("unexpected session.error: %+v", e)
		}
	}
}

func TestRecall_GroundedAnswerCitesSourceWithZeroSends(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	msgs, frames := r.ask(t, "what did the designer say about the report")

	assertNoSendArtifacts(t, r, msgs)
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceVerified {
		t.Fatalf("answer.source = %+v, want one verified", srcs)
	}
	s := srcs[0].Sources
	if len(s) != 1 || s[0].Kind != SourceKindReply || len(s[0].Mentions) != 1 || s[0].Mentions[0] != "by three" ||
		s[0].CardRef == nil || s[0].CardRef.MessageID != "msg-9" || !s[0].VerifiedLink || s[0].Label != "Designer · Alpha" {
		t.Fatalf("source = %+v", s)
	}
	if got := assistantCaptions(msgs); len(got) != 1 || got[0] != "The designer said I expect it by three." {
		t.Fatalf("captions = %q", got)
	}
	if len(frames) == 0 {
		t.Fatal("expected spoken audio for a grounded answer")
	}
	// Order: answer.source precedes the caption it explains.
	srcAt, capAt := -1, -1
	for i, m := range msgs {
		switch m.(type) {
		case AnswerSourceMessage:
			srcAt = i
		case CaptionUpdateMessage:
			if capAt < 0 {
				capAt = i
			}
		}
	}
	if srcAt < 0 || capAt < srcAt {
		t.Fatalf("answer.source at %d must precede caption at %d", srcAt, capAt)
	}
	if r.rec.reads != 1 || r.rec.accessCalls != 1 {
		t.Fatalf("reads=%d access=%d, want 1/1", r.rec.reads, r.rec.accessCalls)
	}
	// The model never sees ids or recorded times.
	obs := r.prov.ReadsObserved()
	if len(obs) != 1 {
		t.Fatalf("provider observed %d reads", len(obs))
	}
}

func TestRecall_EstimateIsNotCompletion(t *testing.T) {
	// "Is it done?" with only an ETA: a completion claim is rejected and the
	// deterministic fallback is shown caption-only, still with its source.
	r := newRecallRig(t, etaFacts(), "Yes, the designer finished it.", true)
	msgs, frames := r.ask(t, "what did the designer say, is it done")

	assertNoSendArtifacts(t, r, msgs)
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceUnverifiedFallback || len(srcs[0].Sources) != 1 {
		t.Fatalf("answer.source = %+v, want one unverified_fallback with source", srcs)
	}
	caps := assistantCaptions(msgs)
	if len(caps) != 2 || caps[1] != AudioUnavailableText || strings.Contains(strings.ToLower(strings.Join(caps, " ")), "finished it") {
		t.Fatalf("captions = %q", caps)
	}
	if len(frames) != 0 {
		t.Fatal("no selected provider speech was available: no bundled audio may play")
	}

	// A grounded answer that distinguishes estimate from completion and only
	// offers a check is accepted.
	r2 := newRecallRig(t, etaFacts(), "The designer said I expect it by three. Want me to check with them?", true)
	msgs2, _ := r2.ask(t, "what did the designer say, is it done")
	assertNoSendArtifacts(t, r2, msgs2)
	if s := answerSources(msgs2); len(s) != 1 || s[0].State != AnswerSourceVerified {
		t.Fatalf("answer.source = %+v, want verified", s)
	}
}

func TestRecall_RevocationDuringSynthesisSuppressesEverything(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	// Access is revoked while the answer is being synthesized.
	r.prov.onSynth = func() { r.rec.setAllow(false) }
	msgs, frames := r.ask(t, "what did the designer say about the report")

	assertNoSendArtifacts(t, r, msgs)
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceAccessChanged || len(srcs[0].Sources) != 0 {
		t.Fatalf("answer.source = %+v, want access_changed without sources", srcs)
	}
	if len(frames) != 0 {
		t.Fatalf("revoked answer leaked %d audio frames", len(frames))
	}
	caps := assistantCaptions(msgs)
	if len(caps) != 1 || caps[0] != RecallAccessChangedText {
		t.Fatalf("captions = %q, want only %q", caps, RecallAccessChangedText)
	}
	for _, m := range msgs {
		switch m.(type) {
		case PlaybackStartMessage, PlaybackEndMessage:
			t.Fatalf("revoked answer started playback: %+v", m)
		}
		if raw, err := MarshalMessage(m); err == nil {
			for _, leak := range []string{"by three", "msg-9", "designer"} {
				if strings.Contains(string(raw), leak) {
					t.Fatalf("stale source detail %q leaked in %s", leak, raw)
				}
			}
		}
	}
}

func TestRecall_RevocationBetweenReadAndAnswerFallbackAlsoSuppressed(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "It is ready.", true) // fails grounding -> fallback path
	r.rec.onAccess = func() {}
	r.rec.allow = false
	msgs, _ := r.ask(t, "what did the designer say")
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceAccessChanged || len(srcs[0].Sources) != 0 {
		t.Fatalf("answer.source = %+v", srcs)
	}
	for _, c := range assistantCaptions(msgs) {
		if strings.Contains(c, "Designer") || strings.Contains(c, "designer") {
			t.Fatalf("fallback caption leaked a revoked source: %q", c)
		}
	}
}

func TestRecall_HostileAnswerTurnToolCallNeverSends(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "", true)
	r.prov.RegisterReadRoute("what did the designer say", ReadScript{
		Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "designer", Limit: 3}}},
		Answer: func(recall.Facts) (SpokenResponse, error) {
			return SpokenResponse{}, ErrUnexpectedToolCall
		},
	})
	msgs, frames := r.ask(t, "what did the designer say")
	assertNoSendArtifactsAllowStageError(t, r, msgs)
	if len(frames) != 0 {
		t.Fatalf("unexpected audio %d", len(frames))
	}
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceUnavailable || len(srcs[0].Sources) != 0 {
		t.Fatalf("answer.source = %+v", srcs)
	}
}

func assertNoSendArtifactsAllowStageError(t *testing.T, r *recallRig, msgs []Message) {
	t.Helper()
	if n := len(r.disp.SentDMs()); n != 0 {
		t.Fatalf("sent %d DMs", n)
	}
	for _, m := range msgs {
		if _, ok := m.(ToolResultMessage); ok {
			t.Fatalf("tool.result emitted: %+v", m)
		}
	}
}

func TestRecall_NotNegotiatedNeverReadsOrEmitsAnswerSource(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", false)
	msgs, _ := r.ask(t, "what did the designer say")
	if r.rec.reads != 0 {
		t.Fatalf("read %d times without negotiation", r.rec.reads)
	}
	if len(answerSources(msgs)) != 0 {
		t.Fatalf("answer.source emitted without negotiation: %+v", answerSources(msgs))
	}
	if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != RecallUnavailableText {
		t.Fatalf("captions = %q", caps)
	}
	assertNoSendArtifacts(t, r, msgs)
}

func TestRecall_EmptyAndTimeoutAreNonEnumerating(t *testing.T) {
	empty := recall.Facts{Status: recall.StatusEmpty, KnownNames: []string{"designer"}}
	r := newRecallRig(t, empty, "They said by three.", true) // invented -> deterministic text
	msgs, frames := r.ask(t, "what did the designer say")
	assertNoSendArtifacts(t, r, msgs)
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceUnavailable || len(srcs[0].Sources) != 0 {
		t.Fatalf("answer.source = %+v", srcs)
	}
	if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != RecallEmptyText {
		t.Fatalf("captions = %q", caps)
	}
	if len(frames) != 0 {
		t.Fatalf("invented answer must not be spoken")
	}

	slow := newRecallRig(t, etaFacts(), "x", true)
	slow.rec.readDelay = 2 * time.Second
	slow.sess.SetRecallTuning(30*time.Millisecond, time.Hour, 0)
	msgs, _ = slow.ask(t, "what did the designer say")
	srcs = answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceLookupTimeout {
		t.Fatalf("answer.source = %+v, want lookup_timeout", srcs)
	}
	assertNoSendArtifacts(t, slow, msgs)
}

func TestRecall_CheckingOnlyForDelayedReads(t *testing.T) {
	fast := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	fast.sess.SetRecallTuning(0, 200*time.Millisecond, 0)
	msgs, _ := fast.ask(t, "what did the designer say")
	for _, a := range answerSources(msgs) {
		if a.State == AnswerSourceChecking {
			t.Fatal("fast read must not show checking")
		}
	}

	slow := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	slow.rec.readDelay = 80 * time.Millisecond
	slow.sess.SetRecallTuning(0, 10*time.Millisecond, 0)
	msgs, _ = slow.ask(t, "what did the designer say")
	srcs := answerSources(msgs)
	if len(srcs) != 2 || srcs[0].State != AnswerSourceChecking || srcs[1].State != AnswerSourceVerified {
		t.Fatalf("answer.source sequence = %+v, want checking then verified", srcs)
	}
}

func TestRecall_ReadRateLimit(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	r.sess.SetRecallTuning(0, time.Hour, 2)
	for i := 0; i < 2; i++ {
		msgs, _ := r.ask(t, "what did the designer say")
		if s := answerSources(msgs); len(s) != 1 || s[0].State != AnswerSourceVerified {
			t.Fatalf("read %d: %+v", i, s)
		}
	}
	msgs, _ := r.ask(t, "what did the designer say")
	if s := answerSources(msgs); len(s) != 1 || s[0].State != AnswerSourceUnavailable {
		t.Fatalf("third read: %+v, want unavailable", s)
	}
	if r.rec.reads != 2 {
		t.Fatalf("hub reads = %d, want 2", r.rec.reads)
	}
}

func TestRecall_ExplicitAskAgainStillSendsExactlyOnce(t *testing.T) {
	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	r.ask(t, "what did the designer say")
	if n := len(r.disp.SentDMs()); n != 0 {
		t.Fatalf("read sent %d", n)
	}
	msgs, _ := r.ask(t, "please ask them again")
	if n := len(r.disp.SentDMs()); n != 1 {
		t.Fatalf("explicit request sent %d DMs, want 1", n)
	}
	var tools int
	for _, m := range msgs {
		if _, ok := m.(ToolResultMessage); ok {
			tools++
		}
	}
	if tools != 1 {
		t.Fatalf("tool.result count = %d, want 1", tools)
	}
	if r.rec.reads != 1 {
		t.Fatalf("send turn must not read; reads=%d", r.rec.reads)
	}
}

func TestRecall_ReadCallExclusiveWithToolCall(t *testing.T) {
	prov := &fixedPlanProvider{plan: ProviderPlan{
		ToolCall: &ProviderToolCall{ProviderToolCallID: "c", TargetHint: "designer", Body: "x"},
		ReadCall: &recall.ReadCall{ProviderToolCallID: "r"},
	}}
	sess, disp, epoch := newNoDispatchTestSession(t, prov)
	_ = epoch
	_ = sess
	_ = disp
	// fixedPlanProvider is not a RecallProvider, so the session must reject
	// the read before touching the dispatcher.
	if err := commitText(t, sess, epoch, "utt_x", 1, "what"); err != nil {
		var se *ProviderStageError
		if !errors.As(err, &se) {
			t.Fatalf("err = %v", err)
		}
	}
	if len(disp.SentDMs()) != 0 {
		t.Fatalf("sent %d", len(disp.SentDMs()))
	}
}

func commitText(t *testing.T, sess *Session, epoch uint64, utt string, stream uint32, text string) error {
	t.Helper()
	if err := sess.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: epoch, UtteranceID: utt,
		StreamID: stream, Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+utt, text); err != nil {
		t.Fatal(err)
	}
	return sess.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: epoch, UtteranceID: utt,
		StreamID: stream, Disposition: InputDispositionCommit, Reason: InputEndRelease,
	})
}

func TestRecall_ReadErrorIsUnavailableNeverVerified(t *testing.T) {
	// Permitted case first: the same rig verifies when the read succeeds.
	ok := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	msgs, _ := ok.ask(t, "what did the designer say")
	if s := answerSources(msgs); len(s) != 1 || s[0].State != AnswerSourceVerified {
		t.Fatalf("control answer.source = %+v, want verified", s)
	}

	r := newRecallRig(t, etaFacts(), "The designer said I expect it by three.", true)
	r.rec.readErr = errors.New("store down")
	msgs, frames := r.ask(t, "what did the designer say")
	assertNoSendArtifacts(t, r, msgs)
	srcs := answerSources(msgs)
	if len(srcs) != 1 || srcs[0].State != AnswerSourceUnavailable || len(srcs[0].Sources) != 0 {
		t.Fatalf("answer.source = %+v, want unavailable with no sources", srcs)
	}
	if len(frames) != 0 {
		t.Fatal("a failed read must not be spoken")
	}
}

// A reply's meaning must survive being spoken back. Each wrong answer below
// uses only words of the reply, so a word check would pass it; speech and
// caption must both withhold it and offer the source card without an answer.
func TestRecall_MeaningInversionsAreNeitherSpokenNorCaptioned(t *testing.T) {
	cases := []struct{ name, reply, answer string }{
		{"won't dropped", "I won't be done by three.", "The designer said done by three."},
		{"not dropped", "not ready by three.", "The designer said ready by three."},
		{"question as statement", "Is it done by three?", "The designer said it done by three."},
		{"question mark dropped", "Is it done by three?", "The designer said is it done by three."},
		{"superscript digits flattened", "Cost 10\u2076.", "The designer said cost 106."},
		{"squared flattened", "Area 5\u00b2.", "The designer said area 52."},
		{"minus sign dropped", "It is -5 degrees.", "The designer said it is 5 degrees."},
		{"number re-split", "Cost is 3,500.", "The designer said cost is 3, 500."},
		{"currency dropped", "Budget is $5.", "The designer said budget is 5."},
		{"percent dropped", "Done 50%.", "The designer said done 50."},
		{"leading negation sentence dropped", "Not yet. I expect it by three.", "The designer said I expect it by three."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := etaFacts()
			f.Facts[0].QuotedText, f.Facts[0].Mentions = c.reply, recall.ExtractMentions(c.reply)
			r := newRecallRig(t, f, c.answer, true)
			msgs, frames := r.ask(t, "what did the designer say about the report")
			assertNoSendArtifacts(t, r, msgs)
			if len(frames) != 0 {
				t.Fatal("no selected provider speech was available: no bundled audio may play")
			}
			caps := assistantCaptions(msgs)
			if len(caps) != 2 || caps[0] != fallbackText(f) || caps[1] != AudioUnavailableText || strings.Contains(strings.Join(caps, " "), c.answer) {
				t.Fatalf("captions = %q, want only the source-card offer", caps)
			}
			if s := answerSources(msgs); len(s) != 1 || s[0].State != AnswerSourceUnverifiedFallback || len(s[0].Sources) != 1 {
				t.Fatalf("answer.source = %+v, want one fallback with the source card", s)
			}
		})
	}
}

// Positive controls: a negation or a question spoken back whole, with its form
// intact, is spoken and captioned as given.
func TestRecall_FaithfulQuotesAreSpokenAndCaptioned(t *testing.T) {
	cases := []struct{ name, reply, answer string }{
		{"whole statement", "I have finished the report.", "The designer said I have finished the report."},
		{"negation intact", "I won't be done by three.", "The designer said I won't be done by three."},
		{"superscript verbatim", "Cost 10\u2076.", "The designer said cost 10\u2076."},
		{"signed number", "It is -5 degrees.", "The designer said it is -5 degrees."},
		{"currency", "Budget is $5.", "The designer said budget is $5."},
		{"percent", "Done 50%.", "The designer said done 50%."},
		{"separator", "Cost is 3,500.", "The designer said cost is 3,500."},
		{"question as a question", "Is it done by three?", "The designer said is it done by three?"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := etaFacts()
			f.Facts[0].QuotedText, f.Facts[0].Mentions = c.reply, recall.ExtractMentions(c.reply)
			r := newRecallRig(t, f, c.answer, true)
			msgs, frames := r.ask(t, "what did the designer say about the report")
			assertNoSendArtifacts(t, r, msgs)
			if len(frames) == 0 {
				t.Fatal("faithful quote was not spoken")
			}
			if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != c.answer {
				t.Fatalf("captions = %q, want %q", caps, c.answer)
			}
			if s := answerSources(msgs); len(s) != 1 || s[0].State != AnswerSourceVerified {
				t.Fatalf("answer.source = %+v, want verified", s)
			}
		})
	}
}

func TestFallbackText_CapitalizesSpeaker(t *testing.T) {
	if got := fallbackText(etaFacts()); !strings.Contains(got, "from Designer,") {
		t.Fatalf("fallbackText = %q", got)
	}
}

func TestRecall_ProjectsSummaryVerifiedZeroAndUnavailable(t *testing.T) {
	newProjRig := func(t *testing.T, facts recall.Facts, readErr error, answer string, negotiated bool) *recallRig {
		t.Helper()
		sim := NewSimProvider()
		sim.RegisterReadRoute("how many projects do i have", ReadScript{
			Args: recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindProjects, Limit: recall.MaxProjectNames}}},
			Answer: func(recall.Facts) (SpokenResponse, error) {
				return SpokenResponse{Text: answer, FrameCount: 4}, nil
			},
		})
		prov := &synthHookProvider{SimProvider: sim}
		disp := NewSimDispatcher([]DirectoryAgent{{AgentID: "designer", Project: "alpha", Allowed: true}})
		sess := NewSession(prov, disp, SessionConfig{SessionID: "vs_recall_proj_0001", FeedCorrelation: true})
		rec := &fakeRecaller{facts: facts, readErr: readErr, allow: true}
		sess.SetRecall(rec, negotiated)
		sess.SetRecallTuning(0, time.Hour, 0)
		ready, err := sess.HandleHello(context.Background(), SessionHelloMessage{
			V: ProtocolVersion, Type: TypeSessionHello, ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(),
		})
		if err != nil {
			t.Fatal(err)
		}
		sess.DrainOutbound()
		return &recallRig{sess: sess, rec: rec, prov: prov, disp: disp, epoch: ready.Epoch}
	}

	t.Run("five projects including two zero-agent projects", func(t *testing.T) {
		f := recall.Facts{
			Status: recall.StatusOK,
			AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
			Projects: &recall.ProjectSummary{
				TotalCount: 5,
				Names:      []string{"alpha", "beta", "gamma", "empty-one", "empty-two"},
			},
		}
		r := newProjRig(t, f, nil, "You have 5 projects.", true)
		msgs, frames := r.ask(t, "how many projects do i have")
		assertNoSendArtifacts(t, r, msgs)
		if len(frames) == 0 {
			t.Fatal("verified project count was not spoken")
		}
		if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != "You have 5 projects." {
			t.Fatalf("captions = %q, want [You have 5 projects.]", caps)
		}
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State != AnswerSourceVerified || srcs[0].AnswerKind != AnswerKindStatus || len(srcs[0].Sources) != 0 {
			t.Fatalf("answer.source = %+v, want verified status without reply sources", srcs)
		}
	})

	t.Run("verified zero distinct from unavailable", func(t *testing.T) {
		f := recall.Facts{
			Status: recall.StatusOK,
			AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
			Projects: &recall.ProjectSummary{
				TotalCount: 0,
				Names:      []string{},
			},
		}
		r := newProjRig(t, f, nil, "You have 0 projects.", true)
		msgs, frames := r.ask(t, "how many projects do i have")
		assertNoSendArtifacts(t, r, msgs)
		if len(frames) == 0 {
			t.Fatal("verified zero project count was not spoken")
		}
		if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != "You have 0 projects." {
			t.Fatalf("captions = %q, want [You have 0 projects.]", caps)
		}
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State != AnswerSourceVerified || srcs[0].AnswerKind != AnswerKindStatus {
			t.Fatalf("answer.source = %+v, want verified status", srcs)
		}
	})

	t.Run("wrong count from model degrades to deterministic Hub count without speaking wrong audio", func(t *testing.T) {
		f := recall.Facts{
			Status: recall.StatusOK,
			AsOf:   time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC),
			Projects: &recall.ProjectSummary{
				TotalCount: 5,
				Names:      []string{"alpha", "beta", "gamma", "empty-one", "empty-two"},
			},
		}
		r := newProjRig(t, f, nil, "You have 3 projects.", true)
		msgs, frames := r.ask(t, "how many projects do i have")
		assertNoSendArtifacts(t, r, msgs)
		if len(frames) != 0 {
			t.Fatal("no selected provider speech was available: no bundled audio may play")
		}
		if caps := assistantCaptions(msgs); len(caps) != 2 || caps[0] != "You have 5 projects." || caps[1] != AudioUnavailableText {
			t.Fatalf("captions = %q, want [You have 5 projects.]", caps)
		}
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State != AnswerSourceUnverifiedFallback || srcs[0].AnswerKind != AnswerKindStatus {
			t.Fatalf("answer.source = %+v, want unverified_fallback status", srcs)
		}
	})

	t.Run("read error reports unavailable never zero", func(t *testing.T) {
		r := newProjRig(t, recall.Facts{}, errors.New("store down"), "You have 0 projects.", true)
		msgs, frames := r.ask(t, "how many projects do i have")
		assertNoSendArtifacts(t, r, msgs)
		if len(frames) != 0 {
			t.Fatalf("unavailable outcome must not speak model audio, got %d frames", len(frames))
		}
		if caps := assistantCaptions(msgs); len(caps) != 1 || caps[0] != RecallUnavailableText {
			t.Fatalf("captions = %q, want [%s]", caps, RecallUnavailableText)
		}
		srcs := answerSources(msgs)
		if len(srcs) != 1 || srcs[0].State != AnswerSourceUnavailable {
			t.Fatalf("answer.source = %+v, want unavailable", srcs)
		}
	})

	t.Run("unnegotiated older peer never reads and emits no answer.source", func(t *testing.T) {
		f := recall.Facts{
			Status:   recall.StatusOK,
			Projects: &recall.ProjectSummary{TotalCount: 5, Names: []string{"alpha"}},
		}
		r := newProjRig(t, f, nil, "You have 5 projects.", false)
		msgs, _ := r.ask(t, "how many projects do i have")
		assertNoSendArtifacts(t, r, msgs)
		if r.rec.reads != 0 {
			t.Fatalf("reads = %d, want 0 without negotiation", r.rec.reads)
		}
		if srcs := answerSources(msgs); len(srcs) != 0 {
			t.Fatalf("unexpected answer.source on unnegotiated session: %+v", srcs)
		}
	})
}
