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

// Consolidated offline Gate 3b sender-regression suite for ptone/scion#13354
// (Preston ff2027e6 full-message-by-sender contract: "Read me the full message from Birch").
//
// Consolidates the 17 unchanged baseline tests from vm-13354-sender-fixtures
// with the 4 replacement fixtures (explicit #13355 OrdinaryLiveAuthorized for
// parentless Cedar, paired >400-rune PreviewOnly + FullOriginalLoader and
// RecapPreview wiring, and genuine supersession after exchange resolution)
// into a single green executable suite over d545502d + 51248508 + 48fe171b.
//
// Canonical synthetic IDs are coordinated with ptone/scion#13355
// (vm-13355-ordinary-msg-inv): every message uses canonical
// (conversation_id, message_id) UUIDs with source_key = "message:" + message_id.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

// Canonical synthetic IDs coordinated with ptone/scion#13355 (ordinary-messages
// schema: messages.id == delegate_pending_replies.message_id ==
// voice_proactive_updates.source_message_id; source_key = "message:" + id).
const (
	// Synthetic projects.
	vm13354ProjOrchardID   = "00000000-0000-4000-a000-000000000101"
	vm13354ProjOrchardName = "orchard"
	vm13354ProjMeadowID    = "00000000-0000-4000-a000-000000000102"
	vm13354ProjMeadowName  = "meadow"

	// Synthetic agents (botanical names per ff2027e6; zero real identities).
	vm13354AgentBirchOrchard = "00000000-0000-4000-b000-000000000201"
	vm13354AgentCedarOrchard = "00000000-0000-4000-b000-000000000202"
	vm13354AgentBirchMeadow  = "00000000-0000-4000-b000-000000000203"
	vm13354AgentElmOrchard   = "00000000-0000-4000-b000-000000000204"
	vm13354AgentMapleOrchard = "00000000-0000-4000-b000-000000000205"

	// Synthetic canonical conversation_ids.
	vm13354ConvBirchOrchard = "00000000-0000-4000-c000-000000000301"
	vm13354ConvCedarOrchard = "00000000-0000-4000-c000-000000000302"
	vm13354ConvBirchMeadow  = "00000000-0000-4000-c000-000000000303"
	vm13354ConvElmOrchard   = "00000000-0000-4000-c000-000000000304"
	vm13354ConvMapleOrchard = "00000000-0000-4000-c000-000000000305"

	// Synthetic canonical message_ids.
	vm13354MsgBirch1       = "00000000-0000-4000-d000-000000000401"
	vm13354MsgCedar1       = "00000000-0000-4000-d000-000000000402"
	vm13354MsgCedar2       = "00000000-0000-4000-d000-000000000403"
	vm13354MsgBirchEarly   = "00000000-0000-4000-d000-000000000404"
	vm13354MsgBirchLate    = "00000000-0000-4000-d000-000000000405"
	vm13354MsgBirchMeadow  = "00000000-0000-4000-d000-000000000406"
	vm13354MsgBirchNew     = "00000000-0000-4000-d000-000000000407"
	vm13354MsgElmHidden    = "00000000-0000-4000-d000-000000000408"
	vm13354MsgBirchLong    = "00000000-0000-4000-d000-000000000409"
	vm13354MsgMapleHistory = "00000000-0000-4000-d000-000000000410"
	vm13354MsgBirchSuper   = "00000000-0000-4000-d000-000000000411"
	vm13354MsgCedarSuper   = "00000000-0000-4000-d000-000000000412"

	// Distinct final sentence appended past rune 400 to detect 400-rune quote truncation
	// and ensure full playback uses original text rather than regenerating from summary.
	vm13354LongFinalSentence = "Final sentinel sentence: archive checksum verified on shard nine."
)

func vm13354LongBirchOriginal() string {
	// 13 * 34 = 442 runes before the distinct final sentence (total 507 runes > 400).
	return strings.Repeat("Audit stage check passed cleanly. ", 13) + vm13354LongFinalSentence
}

type vm13354Recaller struct {
	mu           sync.Mutex
	byMsgID      map[string]recall.Fact
	convByMsgID  map[string]string      // canonical (conversation_id, message_id) mapping per #13355
	latestByName map[string]recall.Fact // simulates live-latest store per speaker name
	revoked      map[string]bool
	queries      []recall.Query
}

func newVM13354Recaller(now time.Time) *vm13354Recaller {
	r := &vm13354Recaller{
		byMsgID:      make(map[string]recall.Fact),
		convByMsgID:  make(map[string]string),
		latestByName: make(map[string]recall.Fact),
		revoked:      make(map[string]bool),
	}
	add := func(id, convID, speaker, agentID, project, text string, verified bool, ts time.Time, setLatest bool) {
		f := recall.Fact{
			Ref:        "f_" + id[len(id)-4:],
			Kind:       recall.FactReply,
			Speaker:    speaker,
			Project:    project,
			QuotedText: text,
			Verified:   verified,
			MessageID:  id,
			AgentID:    agentID,
			RecordedAt: ts,
		}
		r.byMsgID[id] = f
		r.convByMsgID[id] = convID
		if setLatest {
			r.latestByName[strings.ToLower(speaker)] = f
		}
	}
	add(vm13354MsgBirch1, vm13354ConvBirchOrchard, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName,
		"Irrigation valves passed pressure check.", true, now.Add(-15*time.Minute), true)
	add(vm13354MsgCedar1, vm13354ConvCedarOrchard, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName,
		"Greenhouse temperature stayed steady overnight.", true, now.Add(-12*time.Minute), true)
	add(vm13354MsgCedar2, vm13354ConvCedarOrchard, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName,
		"East vent motor calibrated cleanly.", true, now.Add(-10*time.Minute), false)
	add(vm13354MsgBirchEarly, vm13354ConvBirchOrchard, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName,
		"Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC), false)
	add(vm13354MsgBirchLate, vm13354ConvBirchOrchard, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName,
		"Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC), false)
	add(vm13354MsgBirchMeadow, vm13354ConvBirchMeadow, "Birch", vm13354AgentBirchMeadow, vm13354ProjMeadowName,
		"Fence sensor battery replaced.", true, now.Add(-8*time.Minute), false)
	add(vm13354MsgBirchNew, vm13354ConvBirchOrchard, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName,
		"Afternoon soil moisture report is ready.", true, now.Add(-1*time.Minute), false)
	add(vm13354MsgElmHidden, vm13354ConvElmOrchard, "Elm", vm13354AgentElmOrchard, vm13354ProjOrchardName,
		"Elm confidential backlog: root cellar lock rotated.", true, now.Add(-20*time.Minute), true)
	add(vm13354MsgBirchLong, vm13354ConvBirchOrchard, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName,
		vm13354LongBirchOriginal(), true, now.Add(-9*time.Minute), false)
	add(vm13354MsgMapleHistory, vm13354ConvMapleOrchard, "Maple", vm13354AgentMapleOrchard, vm13354ProjOrchardName,
		"Maple history note: quarterly backup green.", true, now.Add(-30*time.Minute), true)
	add(vm13354MsgBirchSuper, vm13354ConvBirchOrchard, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName,
		"Release notes approved.", true, now.Add(-2*time.Minute), false)
	add(vm13354MsgCedarSuper, vm13354ConvCedarOrchard, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName,
		"Packaging archive signed.", true, now.Add(-1*time.Minute), false)
	return r
}

func (r *vm13354Recaller) Read(_ context.Context, q recall.Query) (recall.Facts, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = append(r.queries, q)
	now := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	known := []string{"Birch", "Cedar", "Elm", "Maple", vm13354ProjOrchardName, vm13354ProjMeadowName}
	if q.SourceRef != nil {
		f, ok := r.byMsgID[q.SourceRef.MessageID]
		if !ok || r.revoked[f.AgentID] {
			return recall.Facts{Status: recall.StatusEmpty, AsOf: now, KnownNames: known}, nil
		}
		return recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{f}, AsOf: now, KnownNames: known}, nil
	}
	for _, fr := range q.Requests {
		if fr.TargetHint != "" {
			if f, ok := r.latestByName[strings.ToLower(fr.TargetHint)]; ok && !r.revoked[f.AgentID] {
				return recall.Facts{Status: recall.StatusOK, Facts: []recall.Fact{f}, AsOf: now, KnownNames: known}, nil
			}
		}
	}
	return recall.Facts{Status: recall.StatusEmpty, AsOf: now, KnownNames: known}, nil
}

func (r *vm13354Recaller) CheckAccess(_ context.Context, facts []recall.Fact) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range facts {
		if r.revoked[f.AgentID] {
			return false, nil
		}
	}
	return true, nil
}

func (r *vm13354Recaller) setLatest(speaker, msgID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.byMsgID[msgID]; ok {
		r.latestByName[strings.ToLower(speaker)] = f
	}
}

func (r *vm13354Recaller) revoke(agentID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revoked[agentID] = true
}

func (r *vm13354Recaller) queryCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queries)
}

func (r *vm13354Recaller) queriesSince(n int) []recall.Query {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n >= len(r.queries) {
		return nil
	}
	out := make([]recall.Query, len(r.queries)-n)
	copy(out, r.queries[n:])
	return out
}

type vm13354Provider struct {
	*SimProvider
}

func (p *vm13354Provider) SynthesizeSpeechWithTranscript(ctx context.Context, utteranceID, text string, format AudioFormat, frameCount int) ([][]byte, string, error) {
	frames, err := p.SynthesizeSpeech(ctx, utteranceID, text, format, frameCount)
	return frames, text, err
}

type vm13354TurnOut struct {
	captions       []string
	sources        []AnswerSourceMessage
	starts         []PlaybackStartMessage
	replyCards     []ReplyCardMessage
	frames         int
	errors         []SessionErrorMessage
	newQueries     []recall.Query
	cardPlayRan    []*PendingCardPlay
	cardPlayErrs   []error
	cardPlayStarts []PlaybackStartMessage
	cardPlayCaps   []string
	cardPlayFrames int
}

func (o vm13354TurnOut) hasCaption(sub string) bool {
	for _, c := range o.captions {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

func (o vm13354TurnOut) allCaptions() string {
	all := make([]string, 0, len(o.captions)+len(o.cardPlayCaps))
	all = append(all, o.captions...)
	all = append(all, o.cardPlayCaps...)
	return strings.Join(all, " | ")
}

type vm13354Env struct {
	t      *testing.T
	s      *Session
	sim    *SimProvider
	disp   *SimDispatcher
	rec    *vm13354Recaller
	gen    *replyrender.FakeGenerator
	epoch  uint64
	turnNo int
	now    time.Time
}

func newVM13354Env(t *testing.T, recapCaption string) *vm13354Env {
	t.Helper()
	now := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	sim := NewSimProvider()
	disp := NewSimDispatcher(nil)
	rec := newVM13354Recaller(now)

	exactAnswer := func(f recall.Facts) (SpokenResponse, error) {
		if len(f.Facts) == 1 {
			return SpokenResponse{
				Text:       fmt.Sprintf("%s said: %s", f.Facts[0].Speaker, f.Facts[0].QuotedText),
				FrameCount: 3,
			}, nil
		}
		return SpokenResponse{Text: "I am not sure which message you mean.", FrameCount: 3}, nil
	}

	// Register read routes for utterances that fall through MatchSpokenPlayIntent
	// into LLM recall on the unpatched #13330 composition.
	sim.RegisterReadRoute("Read me the full message from Birch", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Birch", Limit: 1, Exact: true}}},
		Answer: exactAnswer,
	})
	sim.RegisterReadRoute("Read me the full message from Birch in meadow", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Birch", ProjectHint: vm13354ProjMeadowName, Limit: 1, Exact: true}}},
		Answer: exactAnswer,
	})
	sim.RegisterReadRoute("Read me the full message from Cedar", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Cedar", Limit: 1, Exact: true}}},
		Answer: exactAnswer,
	})
	sim.RegisterReadRoute("Read me the full message from Elm", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Elm", Limit: 1, Exact: true}}},
		Answer: exactAnswer,
	})
	sim.RegisterReadRoute("the second one", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, Limit: 1}}},
		Answer: exactAnswer,
	})
	sim.RegisterReadRoute("the deploy checklist one", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Birch", Limit: 1, Exact: true}}},
		Answer: exactAnswer,
	})
	sim.RegisterReadRoute("what did Maple say", ReadScript{
		Args:   recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "Maple", Limit: 1}}},
		Answer: exactAnswer,
	})

	gen := &replyrender.FakeGenerator{Provider: "sim", Model: "sim", Response: recapCaption}
	s := NewSession(&vm13354Provider{SimProvider: sim}, disp, SessionConfig{
		SessionID:       "vs_13354",
		Clock:           func() time.Time { return now },
		FeedCorrelation: true,
		IdleTimeout:     time.Minute,
	})
	s.SetExtSubprotocol(true)
	s.SetReplyRenderer(replyrender.NewRenderer(replyrender.Config{Generator: gen, BudgetTokens: 10000}), "user_13354", true)
	s.SetRecall(rec, true)
	s.SetRecallTuning(time.Second, time.Minute, 50)
	s.SetSpokenPlayAllowed(true)
	s.SetAccessChecker(func(_ context.Context, agentID string) bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return !rec.revoked[agentID]
	})
	s.BeginTransportConnect()

	ready, err := s.HandleHello(context.Background(), SessionHelloMessage{
		V:          ProtocolVersion,
		Type:       TypeSessionHello,
		ClientKind: ClientKindWeb,
		Audio:      DefaultAudioFormat(),
		SessionID:  "vs_13354",
		Visible:    true,
		AudioReady: true,
		Capabilities: []string{
			CapabilityOfferStatusV1,
			CapabilityCatchupRecapV1,
			CapabilityRecapPresentAckV1,
			CapabilityReplyRendererV1,
		},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	s.DrainOutboundOrdered()

	return &vm13354Env{t: t, s: s, sim: sim, disp: disp, rec: rec, gen: gen, epoch: ready.Epoch, now: now}
}

func vm13354Incoming(id, sender, agentID, project, projectID, parentLabel, body string, parentVerified bool, ts time.Time) IncomingReply {
	replyTo := ""
	if parentVerified {
		replyTo = "00000000-0000-4000-e000-" + id[len(id)-12:]
	}
	return IncomingReply{
		MessageID:          id,
		SourceKey:          "message:" + id,
		ReplyToMessageID:   replyTo,
		Sender:             sender,
		SenderAgentID:      agentID,
		Project:            project,
		ProjectID:          projectID,
		Summary:            body,
		FrameCount:         4,
		ParentVerified:     parentVerified,
		ParentLabel:        parentLabel,
		SensitivityChecked: true,
		CreatedAt:          ts,
	}
}

func (e *vm13354Env) startAndConfirmRecap(items []IncomingReply, confirm bool) (PlaybackStartMessage, CaptionUpdateMessage) {
	e.t.Helper()
	if err := e.s.DeliverInitialBacklog(context.Background(), items); err != nil {
		e.t.Fatalf("DeliverInitialBacklog: %v", err)
	}
	var ps PlaybackStartMessage
	var capMsg CaptionUpdateMessage
	var caps []CaptionUpdateMessage
	for _, it := range e.s.DrainOutboundOrdered() {
		if m, ok := it.Message.(PlaybackStartMessage); ok && m.Kind == PlaybackKindCatchupRecap {
			ps = m
		}
		if m, ok := it.Message.(CaptionUpdateMessage); ok {
			caps = append(caps, m)
			if m.RecapStatus == RecapStatusPlaying {
				capMsg = m
			}
		}
	}
	if ps.PlaybackID == "" || capMsg.RecapID == "" {
		e.t.Fatalf("recap did not start (ps=%+v cap=%+v allCaps=%+v timeline=%+v)", ps, capMsg, caps, e.s.Timeline())
	}
	if confirm {
		if err := e.s.HandleRecapPresented(RecapPresentedMessage{
			V: ProtocolVersion, Type: TypeRecapPresented, Epoch: e.epoch,
			RecapID: capMsg.RecapID, PlaybackID: ps.PlaybackID, Generation: ps.Generation,
		}); err != nil {
			e.t.Fatalf("HandleRecapPresented: %v", err)
		}
		last := int64(ps.TotalFrames - 1)
		if err := e.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: e.epoch,
			PlaybackID: ps.PlaybackID, Generation: ps.Generation,
			Status: PlaybackAckCompleted, Seq: last,
		}); err != nil {
			e.t.Fatalf("HandlePlaybackAck(recap completed): %v", err)
		}
		e.s.DrainOutboundOrdered()
	}
	return ps, capMsg
}

func (e *vm13354Env) sayAndDrainCardPlay(text string) vm13354TurnOut {
	e.t.Helper()
	e.turnNo++
	before := e.rec.queryCount()
	uid := fmt.Sprintf("u13354_%d", e.turnNo)
	if err := e.s.HandleInputStart(InputStartMessage{
		V: ProtocolVersion, Type: TypeInputStart, Epoch: e.epoch,
		UtteranceID: uid, StreamID: uint32(10 + e.turnNo), Trigger: TriggerPTT, Audio: DefaultAudioFormat(),
	}, "req_"+uid, text); err != nil {
		e.t.Fatalf("HandleInputStart(%q): %v", text, err)
	}
	if err := e.s.HandleInputEnd(context.Background(), InputEndMessage{
		V: ProtocolVersion, Type: TypeInputEnd, Epoch: e.epoch,
		UtteranceID: uid, StreamID: uint32(10 + e.turnNo), Disposition: InputDispositionCommit, Reason: InputEndRelease,
	}); err != nil {
		e.t.Fatalf("HandleInputEnd(%q): %v", text, err)
	}

	var out vm13354TurnOut
	for _, it := range e.s.DrainOutboundOrdered() {
		if it.Frame != nil {
			out.frames++
			continue
		}
		switch m := it.Message.(type) {
		case CaptionUpdateMessage:
			out.captions = append(out.captions, m.Text)
		case AnswerSourceMessage:
			out.sources = append(out.sources, m)
		case PlaybackStartMessage:
			out.starts = append(out.starts, m)
		case ReplyCardMessage:
			out.replyCards = append(out.replyCards, m)
		case SessionErrorMessage:
			out.errors = append(out.errors, m)
		}
	}

	// Drain any admitted PendingCardPlay through the real card-play runner.
	e.s.RunPendingCardPlay(context.Background(), nil, func(p *PendingCardPlay, err error) {
		cp := *p
		out.cardPlayRan = append(out.cardPlayRan, &cp)
		out.cardPlayErrs = append(out.cardPlayErrs, err)
	})
	for _, it := range e.s.DrainOutboundOrdered() {
		if it.Frame != nil {
			out.cardPlayFrames++
			continue
		}
		switch m := it.Message.(type) {
		case PlaybackStartMessage:
			out.cardPlayStarts = append(out.cardPlayStarts, m)
		case CaptionUpdateMessage:
			out.cardPlayCaps = append(out.cardPlayCaps, m.Text)
		case ReplyCardMessage:
			out.replyCards = append(out.replyCards, m)
		case SessionErrorMessage:
			out.errors = append(out.errors, m)
		}
	}
	out.newQueries = e.rec.queriesSince(before)
	return out
}

func (e *vm13354Env) ackPlaybackCompleted(ps PlaybackStartMessage) {
	e.t.Helper()
	if err := e.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
		V: ProtocolVersion, Type: TypePlaybackAck, Epoch: e.epoch,
		PlaybackID: ps.PlaybackID, Generation: ps.Generation,
		Status: PlaybackAckCompleted, Seq: int64(ps.TotalFrames - 1),
	}); err != nil {
		e.t.Fatalf("HandlePlaybackAck(completed %s): %v", ps.PlaybackID, err)
	}
}

func (e *vm13354Env) assertZeroDispatch() {
	e.t.Helper()
	if got := len(e.disp.SentDMs()); got != 0 {
		e.t.Fatalf("INVARIANT VIOLATION: zero reply dispatch required, got %d sends", got)
	}
}

func (e *vm13354Env) replyCompleted(msgID string) bool {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	rec, ok := e.s.replies[msgID]
	return ok && rec.Completed
}

func (e *vm13354Env) replyParentVerified(msgID string) bool {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	rec, ok := e.s.replies[msgID]
	return ok && rec.ParentVerified
}

// ============================================================================
// 1. Explicit phrase red proof (Objective 1 / GAP-F1)
// ============================================================================

func TestVM13354_PhraseIntent_ReadMeTheFullMessageFromBirch(t *testing.T) {
	// Control: existing grammar matches "play the reply from Birch" with Full:false.
	if got, ok := MatchSpokenPlayIntent("play the reply from Birch"); !ok || got.Kind != SpokenPlaySender || got.Sender != "birch" || got.Full {
		t.Fatalf("control phrase unexpected: got=%+v ok=%v", got, ok)
	}

	cases := []struct {
		phrase     string
		wantSender string
		wantFull   bool
	}{
		{"Read me the full message from Birch", "birch", true},
		{"Play the full message from Cedar", "cedar", true},
		{"Read Birch's full message", "birch", true},
		{"Read me the message from Birch in full", "birch", true},
	}
	for _, tc := range cases {
		t.Run(tc.phrase, func(t *testing.T) {
			got, ok := MatchSpokenPlayIntent(tc.phrase)
			if !ok {
				t.Fatalf("RED PROOF (GAP-F1): MatchSpokenPlayIntent(%q) returned ok=false (falls through to LLM recall instead of SpokenPlaySender{Sender:%q, Full:%v})",
					tc.phrase, tc.wantSender, tc.wantFull)
			}
			if got.Kind != SpokenPlaySender || got.Sender != tc.wantSender || got.Full != tc.wantFull {
				t.Fatalf("RED PROOF (GAP-F1): MatchSpokenPlayIntent(%q) = %+v, want {Kind:SpokenPlaySender Sender:%q Full:%v}",
					tc.phrase, got, tc.wantSender, tc.wantFull)
			}
		})
	}
}

// ============================================================================
// 2. FMS-01: Two agents in completed summary -> exact full original by sender
//    + Cross-source parentless ordinary message (no fabricated ParentVerified)
// ============================================================================

func TestVM13354_FMS01_TwoAgentsCompletedSummaryFullOriginalBySender(t *testing.T) {
	t.Run("linked_two_agents_birch_exact_full_playback", func(t *testing.T) {
		env := newVM13354Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight.")
		items := []IncomingReply{
			vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		env.startAndConfirmRecap(items, true)

		// Distinct completion state invariant: summary EOF must NOT mark originals played.
		if env.replyCompleted(vm13354MsgBirch1) || env.replyCompleted(vm13354MsgCedar1) {
			t.Fatalf("INVARIANT VIOLATION: summary completion must not mark originals played")
		}

		out := env.sayAndDrainCardPlay("Read me the full message from Birch")
		env.assertZeroDispatch()

		if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgBirch1 || out.cardPlayRan[0].Rendition != RenditionFull {
			t.Fatalf("RED PROOF (FMS-01 / GAP-F1): expected PendingCardPlay{MessageID:%s, Rendition:full}, got cardPlayRan=%+v recallQueries=%d captions=%q",
				vm13354MsgBirch1, out.cardPlayRan, len(out.newQueries), out.allCaptions())
		}
		if len(out.newQueries) != 0 {
			t.Fatalf("expected 0 recall queries when served via exact card-play, got %d", len(out.newQueries))
		}
		if !strings.Contains(out.allCaptions(), "Irrigation valves passed pressure check.") {
			t.Fatalf("expected full original text in card-play caption, got %q", out.allCaptions())
		}
		// Still not completed until validated EOF playback.ack(completed) on the original!
		if env.replyCompleted(vm13354MsgBirch1) {
			t.Fatalf("INVARIANT VIOLATION: original must not be marked completed before its own validated EOF ack")
		}
		if len(out.cardPlayStarts) != 1 {
			t.Fatalf("expected 1 card-play playback.start, got %d", len(out.cardPlayStarts))
		}
		ps := out.cardPlayStarts[0]
		if err := env.s.HandlePlaybackAck(context.Background(), PlaybackAckMessage{
			V: ProtocolVersion, Type: TypePlaybackAck, Epoch: env.epoch,
			PlaybackID: ps.PlaybackID, Generation: ps.Generation,
			Status: PlaybackAckCompleted, Seq: int64(ps.TotalFrames - 1),
		}); err != nil {
			t.Fatalf("HandlePlaybackAck(original EOF): %v", err)
		}
		if !env.replyCompleted(vm13354MsgBirch1) {
			t.Fatalf("expected Birch original to be marked completed after validated EOF ack")
		}
		if env.replyCompleted(vm13354MsgCedar1) {
			t.Fatalf("INVARIANT VIOLATION: Cedar original must remain unplayed")
		}
	})

	t.Run("cross_source_parentless_cedar_no_fabricated_parent", func(t *testing.T) {
		env := newVM13354Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight.")
		// Cedar's message is a parentless ordinary message (former proactive notice)
		// carrying explicit #13355 OrdinaryLiveAuthorized provenance:
		// ParentVerified MUST remain false (never fabricated!).
		cedar := vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"", "Greenhouse temperature stayed steady overnight.", false, env.now.Add(-12*time.Minute))
		cedar.OrdinaryLiveAuthorized = true
		items := []IncomingReply{
			vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
			cedar,
		}
		ps, _ := env.startAndConfirmRecap(items, true)
		if env.replyParentVerified(vm13354MsgCedar1) {
			t.Fatalf("INVARIANT VIOLATION: ParentVerified must never be fabricated for parentless ordinary message")
		}
		if ps.PlaybackID == "" || len(ps.MessageIDs) != 2 {
			t.Fatalf("expected parentless ordinary message (%s, ParentVerified=false, OrdinaryLiveAuthorized=true) included in catch-up summary; got playback.start=%+v",
				vm13354MsgCedar1, ps)
		}
		out := env.sayAndDrainCardPlay("Read me the full message from Cedar")
		env.assertZeroDispatch()
		if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgCedar1 || out.cardPlayRan[0].Rendition != RenditionFull || len(out.newQueries) != 0 {
			t.Fatalf("expected PendingCardPlay{%s, full} with 0 recall queries, got cardPlayRan=%+v queries=%d captions=%q",
				vm13354MsgCedar1, out.cardPlayRan, len(out.newQueries), out.allCaptions())
		}
	})
}

// ============================================================================
// 3. FMS-02: Mixed grouped summary (Birch 1 + Cedar 2)
//    - OrderedSlotsUnambiguous stays false (no ordinal relaxation!)
//    - Yet Birch is unambiguous by sender
// ============================================================================

func TestVM13354_FMS02_MixedGroupedSummaryPreservesOrdinalFenceAndSenderLookup(t *testing.T) {
	setupMixed := func(t *testing.T) *vm13354Env {
		t.Helper()
		env := newVM13354Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight, and east vent motor calibrated cleanly.")
		items := []IncomingReply{
			vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
			vm13354Incoming(vm13354MsgCedar2, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"vent", "East vent motor calibrated cleanly.", true, env.now.Add(-10*time.Minute)),
		}
		env.startAndConfirmRecap(items, true)
		return env
	}

	t.Run("grouped_ordinal_stays_fenced_green_guardrail", func(t *testing.T) {
		env := setupMixed(t)
		// Under #13330, OrderedSlotsUnambiguous must remain false -> FocusedAnswerSources empty!
		if got := env.s.FocusedAnswerSources(); len(got) != 0 {
			t.Fatalf("INVARIANT VIOLATION (#13330 ordinal fence): grouped recap must NOT populate ordered focus slots, got %+v", got)
		}
		out := env.sayAndDrainCardPlay("the second one")
		env.assertZeroDispatch()
		if len(out.newQueries) != 0 {
			t.Fatalf("INVARIANT VIOLATION (#13330): grouped ordinal must clarify with 0 source reads, got %d queries", len(out.newQueries))
		}
		if len(out.cardPlayRan) != 0 {
			t.Fatalf("INVARIANT VIOLATION (#13330): grouped ordinal must not admit card play, got %+v", out.cardPlayRan)
		}
	})

	t.Run("unambiguous_birch_by_sender_succeeds", func(t *testing.T) {
		env := setupMixed(t)
		out := env.sayAndDrainCardPlay("Read me the full message from Birch")
		env.assertZeroDispatch()
		if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgBirch1 || out.cardPlayRan[0].Rendition != RenditionFull {
			t.Fatalf("RED PROOF (FMS-02 / GAP-F2): in mixed grouped recap (Birch 1 + Cedar 2, OrderedSlotsUnambiguous=false), Birch must still resolve by sender to PendingCardPlay{%s, full}; got cardPlayRan=%+v recallQueries=%d captions=%q",
				vm13354MsgBirch1, out.cardPlayRan, len(out.newQueries), out.allCaptions())
		}
	})
}

// ============================================================================
// 4. FMS-03: Multiple items from one agent -> time/topic choice (never ordinal)
// ============================================================================

func TestVM13354_FMS03_MultiItemSameSenderTimeOrTopicChoice(t *testing.T) {
	env := newVM13354Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
	items := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
	}
	env.startAndConfirmRecap(items, true)

	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.assertZeroDispatch()
	if len(out1.cardPlayRan) != 0 {
		t.Fatalf("RED PROOF (FMS-03 / GAP-F3): multi-item Birch must clarify rather than guess, but admitted cardPlayRan=%+v", out1.cardPlayRan)
	}
	if len(out1.newQueries) != 0 {
		t.Fatalf("RED PROOF (FMS-03 / GAP-F3): multi-item Birch fell through to %d live recall query(ies) (captions=%q) instead of offering time/topic choice from summary",
			len(out1.newQueries), out1.allCaptions())
	}
	caps := strings.ToLower(out1.allCaptions())
	if strings.Contains(caps, "first one") || strings.Contains(caps, "second one") {
		t.Fatalf("RED PROOF (FMS-03 / GAP-F3): clarification must NOT offer grouped ordinals, got %q", out1.allCaptions())
	}
	if !strings.Contains(caps, "deploy checklist") && !strings.Contains(caps, "10:05") {
		t.Fatalf("RED PROOF (FMS-03 / GAP-F3): clarification must offer time or topic choice, got %q", out1.allCaptions())
	}

	out2 := env.sayAndDrainCardPlay("the deploy checklist one")
	env.assertZeroDispatch()
	if len(out2.cardPlayRan) != 1 || out2.cardPlayRan[0].MessageID != vm13354MsgBirchEarly || out2.cardPlayRan[0].Rendition != RenditionFull {
		t.Fatalf("RED PROOF (FMS-03 / GAP-F3): follow-up must resolve strictly to %s (full), got cardPlayRan=%+v", vm13354MsgBirchEarly, out2.cardPlayRan)
	}
}

// ============================================================================
// 5. FMS-04: Duplicate sender name across projects -> project disambiguation
// ============================================================================

func TestVM13354_FMS04_DuplicateSenderNameAcrossProjects(t *testing.T) {
	env := newVM13354Env(t, "Birch in orchard said irrigation valves passed pressure check. Birch in meadow said fence sensor battery replaced.")
	items := []IncomingReply{
		vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
		vm13354Incoming(vm13354MsgBirchMeadow, "Birch", vm13354AgentBirchMeadow, vm13354ProjMeadowName, vm13354ProjMeadowID,
			"fence", "Fence sensor battery replaced.", true, env.now.Add(-8*time.Minute)),
	}
	env.startAndConfirmRecap(items, true)

	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.assertZeroDispatch()
	caps1 := strings.ToLower(out1.allCaptions())
	if len(out1.cardPlayRan) != 0 || !strings.Contains(caps1, vm13354ProjOrchardName) || !strings.Contains(caps1, vm13354ProjMeadowName) {
		t.Fatalf("RED PROOF (FMS-04 / GAP-F3): duplicate Birch across projects must disambiguate by project (%s vs %s) without guessing; got cardPlayRan=%+v recallQueries=%d captions=%q",
			vm13354ProjOrchardName, vm13354ProjMeadowName, out1.cardPlayRan, len(out1.newQueries), out1.allCaptions())
	}

	out2 := env.sayAndDrainCardPlay("Read me the full message from Birch in meadow")
	env.assertZeroDispatch()
	if len(out2.cardPlayRan) != 1 || out2.cardPlayRan[0].MessageID != vm13354MsgBirchMeadow || out2.cardPlayRan[0].Rendition != RenditionFull {
		t.Fatalf("RED PROOF (FMS-04 / GAP-F3): qualified ask must play %s (full), got cardPlayRan=%+v captions=%q",
			vm13354MsgBirchMeadow, out2.cardPlayRan, out2.allCaptions())
	}
}

// ============================================================================
// 6. FMS-05: Newer same-sender arrival during/after summary cannot replace
//    summarized item (no fallback to live latest!)
// ============================================================================

func TestVM13354_FMS05_NewerSameSenderArrivalCannotReplaceSummarizedItem(t *testing.T) {
	// Use a mixed grouped summary (Birch 1 + Cedar 2) so #13330 clears recall.focus,
	// exposing the live-latest fallback hazard when a newer Birch message arrives!
	env := newVM13354Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight, and east vent motor calibrated cleanly.")
	items := []IncomingReply{
		vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		vm13354Incoming(vm13354MsgCedar2, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"vent", "East vent motor calibrated cleanly.", true, env.now.Add(-10*time.Minute)),
	}
	env.startAndConfirmRecap(items, true)

	// Newer Birch message arrives AFTER summary snapshot and becomes live-latest in store.
	env.rec.setLatest("Birch", vm13354MsgBirchNew)
	if err := env.s.DeliverDelayedReply(context.Background(), vm13354Incoming(
		vm13354MsgBirchNew, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
		"moisture", "Afternoon soil moisture report is ready.", true, env.now.Add(-1*time.Minute),
	)); err != nil {
		t.Fatalf("DeliverDelayedReply(newer Birch): %v", err)
	}
	env.s.DrainOutboundOrdered()

	out := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.assertZeroDispatch()

	if strings.Contains(out.allCaptions(), "Afternoon soil moisture report") {
		t.Fatalf("RED PROOF (FMS-05 / GAP-F2 / GAP-F5): LIVE-LATEST SUBSTITUTION! Returned newer arrival %s instead of summarized %s; captions=%q",
			vm13354MsgBirchNew, vm13354MsgBirch1, out.allCaptions())
	}
	if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgBirch1 || out.cardPlayRan[0].Rendition != RenditionFull {
		t.Fatalf("RED PROOF (FMS-05 / GAP-F2 / GAP-F5): expected summarized %s via card-play (full), got cardPlayRan=%+v recallQueries=%d captions=%q",
			vm13354MsgBirch1, out.cardPlayRan, len(out.newQueries), out.allCaptions())
	}
	if env.replyCompleted(vm13354MsgBirchNew) {
		t.Fatalf("INVARIANT VIOLATION: newer arrival %s must remain unplayed", vm13354MsgBirchNew)
	}
}

// ============================================================================
// 7. FMS-06: Sender absent from summary ("Elm") -> no hidden-backlog leak
// ============================================================================

func TestVM13354_FMS06_AbsentSenderElmNoHiddenBacklogLeak(t *testing.T) {
	env := newVM13354Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight.")
	items := []IncomingReply{
		vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
	}
	env.startAndConfirmRecap(items, true)

	// Elm was NOT in the summary, though Elm has a hidden message in the recall store.
	out := env.sayAndDrainCardPlay("Read me the full message from Elm")
	env.assertZeroDispatch()

	if strings.Contains(out.allCaptions(), "root cellar lock rotated") {
		t.Fatalf("RED PROOF (FMS-06 / GAP-F5): HIDDEN BACKLOG LEAK! Absent sender Elm leaked %s via live recall; recallQueries=%d captions=%q",
			vm13354MsgElmHidden, len(out.newQueries), out.allCaptions())
	}
	if len(out.newQueries) != 0 {
		t.Fatalf("RED PROOF (FMS-06 / GAP-F5): expected 0 broad/live recall reads for sender absent from summary, got %d queries", len(out.newQueries))
	}
	if len(out.cardPlayRan) != 0 {
		t.Fatalf("expected 0 card-play admissions for absent sender Elm, got %+v", out.cardPlayRan)
	}
}

// ============================================================================
// 8. FMS-07: Interrupted #13330 recap with named sender (incompleteRecapLocked)
// ============================================================================

func TestVM13354_FMS07_InterruptedRecapFencesNamedSender(t *testing.T) {
	setupInterrupted := func(t *testing.T) *vm13354Env {
		t.Helper()
		env := newVM13354Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight.")
		items := []IncomingReply{
			vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		ps, _ := env.startAndConfirmRecap(items, false)
		// Interrupt BEFORE recap.presented and BEFORE EOF ack.
		if err := env.s.HandleSessionCancel(SessionCancelMessage{
			V: ProtocolVersion, Type: TypeSessionCancel, Epoch: env.epoch,
			Generation: ps.Generation, PlaybackID: ps.PlaybackID, Reason: "user_stop",
		}); err != nil {
			t.Fatalf("HandleSessionCancel: %v", err)
		}
		env.s.DrainOutboundOrdered()
		return env
	}

	t.Run("explicit_full_message_phrase_fenced", func(t *testing.T) {
		env := setupInterrupted(t)
		out := env.sayAndDrainCardPlay("Read me the full message from Birch")
		env.assertZeroDispatch()
		if len(out.newQueries) != 0 || len(out.cardPlayRan) != 0 || !out.hasCaption(RecallIncompleteRecapText) {
			t.Fatalf("RED PROOF (FMS-07 / GAP-F2): interrupted recap must fence named sender with RecallIncompleteRecapText and 0 reads/plays; got recallQueries=%d cardPlayRan=%+v captions=%q",
				len(out.newQueries), out.cardPlayRan, out.allCaptions())
		}
	})

	t.Run("existing_spoken_play_sender_bypass_probe", func(t *testing.T) {
		env := setupInterrupted(t)
		// "play the reply from Birch" DOES match MatchSpokenPlayIntent today, exposing
		// spoken_play.go:438-445 where Fenced only checks SpokenPlayIt || SpokenPlayOrdinal
		// and lets SpokenPlaySender fall into presentPendingLocked!
		out := env.sayAndDrainCardPlay("play the reply from Birch")
		env.assertZeroDispatch()
		if !out.hasCaption(RecallIncompleteRecapText) {
			t.Fatalf("RED PROOF (FMS-07 / GAP-F2): spoken_play.go:438 failed to fence SpokenPlaySender on incompleteRecapLocked(); fell through to captions=%q",
				out.allCaptions())
		}
	})
}

// ============================================================================
// 9. FMS-08: Revoked access after summary -> unavailable at playback
// ============================================================================

func TestVM13354_FMS08_RevokedAccessAfterSummaryFailsClosed(t *testing.T) {
	env := newVM13354Env(t, "Birch said irrigation valves passed pressure check. Cedar said greenhouse temperature stayed steady overnight.")
	items := []IncomingReply{
		vm13354Incoming(vm13354MsgBirch1, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"irrigation", "Irrigation valves passed pressure check.", true, env.now.Add(-15*time.Minute)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
	}
	env.startAndConfirmRecap(items, true)

	// Revoke access to Birch after summary completed.
	env.rec.revoke(vm13354AgentBirchOrchard)

	out := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.assertZeroDispatch()

	// Must never leak Birch's text or substitute Cedar's text.
	if strings.Contains(out.allCaptions(), "irrigation valves") || strings.Contains(out.allCaptions(), "greenhouse temperature") {
		t.Fatalf("SECURITY VIOLATION (FMS-08): leaked revoked Birch or substituted Cedar: %q", out.allCaptions())
	}
	if len(out.cardPlayRan) != 0 {
		t.Fatalf("expected 0 card-play admissions after revocation, got %+v", out.cardPlayRan)
	}
	if env.replyCompleted(vm13354MsgBirch1) || env.replyCompleted(vm13354MsgCedar1) {
		t.Fatalf("INVARIANT VIOLATION: neither Birch nor Cedar may be marked completed")
	}
	// Under #13354, this refusal must happen locally via spoken-play access
	// recheck (0 recall queries), not via LLM recall fallthrough.
	if len(out.newQueries) != 0 {
		t.Fatalf("RED PROOF (FMS-08 / GAP-F1): revoked sender refused only after falling through to %d LLM recall query(ies) instead of local spoken-play access recheck; captions=%q",
			len(out.newQueries), out.allCaptions())
	}
}

// ============================================================================
// 10. >400 rune original with distinct final sentence (Objective 3)
//     Detects 400-rune quote truncation (session_recall_exact.go:735 / c4f18483:614)
// ============================================================================

func TestVM13354_Over400RuneOriginalDistinctFinalSentence(t *testing.T) {
	longOriginal := vm13354LongBirchOriginal()
	if n := utf8.RuneCountInString(longOriginal); n <= 400 {
		t.Fatalf("fixture error: longOriginal must exceed 400 runes, got %d", n)
	}

	t.Run("over_400_rune_original_hits_exact_recall_400_rune_cap", func(t *testing.T) {
		env := newVM13354Env(t, "Birch said audit stage check passed cleanly. Cedar said greenhouse temperature stayed steady overnight.")
		var loaderCalls int
		env.s.SetFullOriginalLoader(func(_ context.Context, messageID, sourceKey, senderAgentID string) (string, bool, error) {
			loaderCalls++
			if messageID == vm13354MsgBirchLong && sourceKey == "message:"+vm13354MsgBirchLong && senderAgentID == vm13354AgentBirchOrchard {
				return longOriginal, true, nil
			}
			return "", false, nil
		})
		// IncomingReply carries a <=400-rune preview marked PreviewOnly=true while
		// the canonical stored original (loaded by exact ID) is 507 runes ending
		// with vm13354LongFinalSentence.
		birch := vm13354Incoming(vm13354MsgBirchLong, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"audit", "Audit stage check passed cleanly.", true, env.now.Add(-9*time.Minute))
		birch.PreviewOnly = true
		items := []IncomingReply{
			birch,
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		env.startAndConfirmRecap(items, true)
		if env.replyCompleted(vm13354MsgBirchLong) || env.replyCompleted(vm13354MsgCedar1) {
			t.Fatalf("INVARIANT VIOLATION: summary completion must never grant full-original credit")
		}

		out := env.sayAndDrainCardPlay("Read me the full message from Birch")
		env.assertZeroDispatch()

		if len(out.newQueries) != 0 {
			t.Fatalf("expected 0 recall queries, got %d", len(out.newQueries))
		}
		if loaderCalls != 1 {
			t.Fatalf("expected 1 exact-ID FullOriginalLoader call, got %d", loaderCalls)
		}
		if out.hasCaption(RecallOriginalTooLongText) {
			t.Fatalf("unexpected 400-rune speech cap refusal (RecallOriginalTooLongText=%q), dropping distinct final sentence %q",
				RecallOriginalTooLongText, vm13354LongFinalSentence)
		}
		if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgBirchLong || out.cardPlayRan[0].Rendition != RenditionFull {
			t.Fatalf("expected PendingCardPlay{%s, full}, got cardPlayRan=%+v captions=%q",
				vm13354MsgBirchLong, out.cardPlayRan, out.allCaptions())
		}
		if !strings.Contains(out.allCaptions(), vm13354LongFinalSentence) {
			t.Fatalf("full original playback omitted distinct final sentence %q; got %q",
				vm13354LongFinalSentence, out.allCaptions())
		}
		if env.replyCompleted(vm13354MsgBirchLong) {
			t.Fatalf("INVARIANT VIOLATION: original must not be completed before validated EOF ack")
		}
		env.ackPlaybackCompleted(out.cardPlayStarts[0])
		if !env.replyCompleted(vm13354MsgBirchLong) || env.replyCompleted(vm13354MsgCedar1) {
			t.Fatalf("expected Birch completed after validated EOF ack and Cedar still unplayed")
		}
	})

	t.Run("over_400_rune_body_dropped_by_linked_recap_400_rune_limit", func(t *testing.T) {
		env := newVM13354Env(t, "Birch said audit stage check passed cleanly. Cedar said greenhouse temperature stayed steady overnight.")
		birch := vm13354Incoming(vm13354MsgBirchLong, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"audit", longOriginal, true, env.now.Add(-9*time.Minute))
		birch.RecapPreview = "Audit stage check passed cleanly."
		items := []IncomingReply{
			birch,
			vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
				"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
		}
		ps, _ := env.startAndConfirmRecap(items, true)
		if ps.PlaybackID == "" || len(ps.MessageIDs) != 2 {
			t.Fatalf("expected 2 summarized messages with explicit RecapPreview for >400-rune Birch original (%d runes); playback.start=%+v",
				utf8.RuneCountInString(longOriginal), ps)
		}
		if env.replyCompleted(vm13354MsgBirchLong) {
			t.Fatalf("INVARIANT VIOLATION: summary completion must never grant full-original credit")
		}

		out := env.sayAndDrainCardPlay("Read me the full message from Birch")
		env.assertZeroDispatch()
		if len(out.newQueries) != 0 {
			t.Fatalf("expected 0 recall queries, got %d", len(out.newQueries))
		}
		if len(out.cardPlayRan) != 1 || out.cardPlayRan[0].MessageID != vm13354MsgBirchLong || out.cardPlayRan[0].Rendition != RenditionFull {
			t.Fatalf("expected PendingCardPlay{%s, full}, got cardPlayRan=%+v captions=%q",
				vm13354MsgBirchLong, out.cardPlayRan, out.allCaptions())
		}
		if !strings.Contains(out.allCaptions(), vm13354LongFinalSentence) {
			t.Fatalf("full original playback omitted distinct final sentence %q; got %q",
				vm13354LongFinalSentence, out.allCaptions())
		}
		env.ackPlaybackCompleted(out.cardPlayStarts[0])
		if !env.replyCompleted(vm13354MsgBirchLong) {
			t.Fatalf("expected Birch completed after validated EOF ack")
		}
	})
}

// ============================================================================
// 11. Revoked choice between clarification prompt and follow-up (Objective 4a)
// ============================================================================

func TestVM13354_RevokedChoiceBetweenClarificationAndFollowUp(t *testing.T) {
	env := newVM13354Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
	items := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
	}
	env.startAndConfirmRecap(items, true)

	// Turn 1: user triggers multi-item clarification for Birch.
	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.assertZeroDispatch()
	if len(out1.newQueries) != 0 || !strings.Contains(strings.ToLower(out1.allCaptions()), "deploy checklist") {
		t.Fatalf("RED PROOF (REVOKED-CHOICE / GAP-F3): Turn 1 failed to offer bounded time/topic clarification choice before revocation; recallQueries=%d captions=%q",
			len(out1.newQueries), out1.allCaptions())
	}

	// Revoke access to Birch BEFORE user answers the clarification prompt.
	env.rec.revoke(vm13354AgentBirchOrchard)

	// Turn 2: user picks one of the offered choices -> must refuse safely.
	out2 := env.sayAndDrainCardPlay("the deploy checklist one")
	env.assertZeroDispatch()
	if len(out2.cardPlayRan) != 0 || strings.Contains(out2.allCaptions(), "Deploy checklist gates") {
		t.Fatalf("SECURITY VIOLATION (REVOKED-CHOICE): played or leaked revoked Birch message after clarification: cardPlayRan=%+v captions=%q",
			out2.cardPlayRan, out2.allCaptions())
	}
	if env.replyCompleted(vm13354MsgBirchEarly) || env.replyCompleted(vm13354MsgBirchLate) {
		t.Fatalf("INVARIANT VIOLATION: revoked messages must not be marked completed")
	}
}

// ============================================================================
// 12. Superseding summary invalidates old clarification choices (Objective 4b)
// ============================================================================

func TestVM13354_SupersedingSummaryInvalidatesOldClarificationChoices(t *testing.T) {
	env := newVM13354Env(t, "Birch said deploy checklist gates are green, and lint failure in synthetic fixture. Cedar said greenhouse temperature stayed steady overnight.")
	items1 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchEarly, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"deploy checklist", "Deploy checklist gates are green.", true, time.Date(2026, 12, 31, 10, 5, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgBirchLate, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"lint failure", "Lint failure in synthetic fixture.", true, time.Date(2026, 12, 31, 10, 40, 0, 0, time.UTC)),
		vm13354Incoming(vm13354MsgCedar1, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"greenhouse", "Greenhouse temperature stayed steady overnight.", true, env.now.Add(-12*time.Minute)),
	}
	env.startAndConfirmRecap(items1, true)

	// Turn 1: opens clarification choice bound to Summary 1; prompt finishes EOF.
	out1 := env.sayAndDrainCardPlay("Read me the full message from Birch")
	env.assertZeroDispatch()
	if len(out1.newQueries) != 0 || !strings.Contains(strings.ToLower(out1.allCaptions()), "deploy checklist") {
		t.Fatalf("Turn 1 did not establish bounded Summary-1 clarification choice; recallQueries=%d captions=%q",
			len(out1.newQueries), out1.allCaptions())
	}
	if len(out1.starts) != 1 || out1.starts[0].Kind != PlaybackKindClarification {
		t.Fatalf("Turn 1 expected 1 PlaybackKindClarification start, got %+v", out1.starts)
	}
	env.ackPlaybackCompleted(out1.starts[0])
	env.s.DrainOutboundOrdered()

	// Human resolves the active choice exchange with an unrelated turn (Maple),
	// completing its receipt before genuine later Summary 2 arrives.
	outResolve := env.sayAndDrainCardPlay("what did Maple say")
	env.assertZeroDispatch()
	if len(outResolve.starts) != 1 {
		t.Fatalf("expected 1 Maple receipt playback.start, got %d", len(outResolve.starts))
	}
	env.ackPlaybackCompleted(outResolve.starts[0])
	env.s.DrainOutboundOrdered()

	// Superseding Summary 2 arrives and completes over a fresh set of messages.
	env.gen.Response = "Birch said release notes approved. Cedar said packaging archive signed."
	items2 := []IncomingReply{
		vm13354Incoming(vm13354MsgBirchSuper, "Birch", vm13354AgentBirchOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"release notes", "Release notes approved.", true, env.now.Add(-2*time.Minute)),
		vm13354Incoming(vm13354MsgCedarSuper, "Cedar", vm13354AgentCedarOrchard, vm13354ProjOrchardName, vm13354ProjOrchardID,
			"packaging", "Packaging archive signed.", true, env.now.Add(-1*time.Minute)),
	}
	env.startAndConfirmRecap(items2, true)

	// Turn 2: stale choice from Summary 1 must NOT play msgBirchEarly and must NOT
	// silently substitute msgBirchSuper.
	out2 := env.sayAndDrainCardPlay("the deploy checklist one")
	env.assertZeroDispatch()
	if len(out2.cardPlayRan) != 0 {
		t.Fatalf("INVARIANT VIOLATION (SUPERSEDING-SUMMARY): stale Summary-1 choice admitted playback %+v after Summary 2 superseded it", out2.cardPlayRan)
	}
	if strings.Contains(out2.allCaptions(), "Deploy checklist gates") || strings.Contains(out2.allCaptions(), "Release notes approved") {
		t.Fatalf("INVARIANT VIOLATION (SUPERSEDING-SUMMARY): stale choice played old or substituted new message: %q", out2.allCaptions())
	}
}

// ============================================================================
// 13. Scope boundary (Objective 5): Preserve independent explicit history
//     queries OUTSIDE summary context (GREEN guardrail)
// ============================================================================

func TestVM13354_ScopeBoundary_ExplicitHistoryQueryOutsideSummaryContextPreserved(t *testing.T) {
	// Fresh session with NO summary context (no catch-up recap delivered).
	env := newVM13354Env(t, "")

	out := env.sayAndDrainCardPlay("what did Maple say")
	env.assertZeroDispatch()

	if len(out.newQueries) != 1 {
		t.Fatalf("expected 1 explicit history recall query outside summary context, got %d", len(out.newQueries))
	}
	if !strings.Contains(out.allCaptions(), "quarterly backup green") {
		t.Fatalf("expected independent explicit history query to return Maple's message, got %q", out.allCaptions())
	}
	if len(out.cardPlayRan) != 0 {
		t.Fatalf("independent history query outside summary context should not hijack card-play, got %+v", out.cardPlayRan)
	}
}
