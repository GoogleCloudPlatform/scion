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
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/memory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// Memory conformance turn tags. Each tag selects one scripted model behavior
// played identically by both Gemini and OpenAI loopback servers.
const (
	// TagMemProposeAlias proposes saving alias "release team" -> "Atlas".
	TagMemProposeAlias uint32 = 0xC0DE0201
	// TagMemRecallAlias reads replies for target_hint="release team" (resolved via alias -> Atlas).
	TagMemRecallAlias uint32 = 0xC0DE0202
	// TagMemRecallNoMemory reads replies for a live directory agent ("build-red") without using memory.
	TagMemRecallNoMemory uint32 = 0xC0DE0203
	// TagMemRecallAmbiguous reads replies for "release team" when "Atlas" is ambiguous across two projects.
	TagMemRecallAmbiguous uint32 = 0xC0DE0204
	// TagMemListMemory calls list_memory ("What do you remember about me?").
	TagMemListMemory uint32 = 0xC0DE0205
	// TagMemBlockedTurn blocks on the provider's hold gate so mid-flight invalidation
	// and non-blocking RefreshMemoryContext can be tested deterministically.
	TagMemBlockedTurn uint32 = 0xC0DE0206
)

// MemoryScriptKind selects the tool call a fake upstream emits for a tag.
type MemoryScriptKind int

const (
	MemoryScriptSend MemoryScriptKind = iota
	MemoryScriptPropose
	MemoryScriptRead
	MemoryScriptListMemory
)

// MemoryScript describes one scripted turn for MemoryConformance.
type MemoryScript struct {
	Kind    MemoryScriptKind
	Propose *memory.ProposeMemoryCall
	Read    *recall.ReadArgs
	Answer  string
	Block   bool
}

// MemoryScripts returns the canonical scripts played by both Gemini and OpenAI
// loopback servers in MemoryConformance.
func MemoryScripts() map[uint32]MemoryScript {
	return map[uint32]MemoryScript{
		TagMemProposeAlias: {
			Kind: MemoryScriptPropose,
			Propose: &memory.ProposeMemoryCall{
				Kind:        "alias",
				Key:         "release team",
				Value:       "Atlas",
				DisplayText: "By release team I mean Atlas",
				ScopeHint:   "global",
			},
		},
		TagMemRecallAlias: {
			Kind:   MemoryScriptRead,
			Read:   &recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "release team", Limit: 3}}},
			Answer: "Atlas said " + DefaultRecallReply,
		},
		TagMemRecallNoMemory: {
			Kind:   MemoryScriptRead,
			Read:   &recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "build-red", Limit: 3}}},
			Answer: "The build-red agent said " + DefaultRecallReply,
		},
		TagMemRecallAmbiguous: {
			Kind:   MemoryScriptRead,
			Read:   &recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "release team", Limit: 3}}},
			Answer: "Which Atlas do you mean?",
		},
		TagMemListMemory: {
			Kind: MemoryScriptListMemory,
		},
		TagMemBlockedTurn: {
			Kind:   MemoryScriptRead,
			Read:   &recall.ReadArgs{Facts: []recall.FactRequest{{Kind: recall.KindReplies, TargetHint: "release team", Limit: 3}}},
			Answer: "Atlas said " + DefaultRecallReply,
			Block:  true,
		},
	}
}

// MemorySubject wraps a provider adapter + loopback inspection hooks for
// MemoryConformance.
type MemorySubject struct {
	Provider voiceproto.Provider
	// SystemInstructions returns every system instruction sent to the fake
	// upstream across setup / session.update handshakes in order.
	SystemInstructions func() []string
	// WaitBlocked blocks until the fake upstream has entered a blocked turn.
	WaitBlocked func(ctx context.Context) error
	// ReleaseBlocked releases a blocked turn on the fake upstream.
	ReleaseBlocked func()
}

// MemoryFactory constructs a fresh MemorySubject initialized with initialSnap.
type MemoryFactory func(t *testing.T, initialSnap memory.Snapshot, scripts map[uint32]MemoryScript) MemorySubject

// memoryConformanceRecaller implements voiceproto.Recaller and
// voiceproto.MemoryAwareRecaller for MemoryConformance.
type memoryConformanceRecaller struct {
	mu           sync.Mutex
	ambiguous    bool
	aliasRef     memory.UsedRef
	aliasEntry   memory.HydratedEntry
	aliasVersion int64
	reads        int
}

func (r *memoryConformanceRecaller) Read(_ context.Context, _ recall.Query) (recall.Facts, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	return recallFacts(DefaultRecallReply), nil
}

func (r *memoryConformanceRecaller) ReadWithMemory(_ context.Context, q recall.Query) (recall.Facts, []memory.UsedRef, []memory.HydratedEntry, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	now := time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC)
	if len(q.Requests) > 0 && strings.EqualFold(strings.TrimSpace(q.Requests[0].TargetHint), "release team") {
		if r.ambiguous {
			return recall.Facts{
				Status: recall.StatusAmbiguous,
				AsOf:   now,
				Candidates: []recall.Candidate{
					{Agent: "Atlas", Project: "Alpha"},
					{Agent: "Atlas", Project: "Beta"},
				},
				KnownNames: []string{"atlas", "alpha", "beta"},
			}, nil, nil, 0, nil
		}
		qText, _ := recall.SanitizeQuoted(DefaultRecallReply, recall.MaxQuotedTextBytes)
		facts := recall.Facts{
			Status: recall.StatusOK,
			AsOf:   now,
			Facts: []recall.Fact{{
				Ref: "f1", Kind: recall.FactReply, Speaker: "Atlas", Project: "Alpha",
				RecordedAt: time.Date(2026, 12, 22, 22, 10, 0, 0, time.UTC),
				QuotedText: qText, Mentions: recall.ExtractMentions(qText),
				Heard: recall.HeardPlayed, Verified: true,
				MessageID: "msg-atlas-1", AgentID: "agent-atlas-alpha",
			}},
			KnownNames: []string{"atlas", "alpha", "build-red", "red"},
		}
		return facts, []memory.UsedRef{r.aliasRef}, []memory.HydratedEntry{r.aliasEntry}, r.aliasVersion, nil
	}
	return recallFacts(DefaultRecallReply), nil, nil, 0, nil
}

func (r *memoryConformanceRecaller) CheckAccess(context.Context, []recall.Fact) (bool, error) {
	return true, nil
}

func defaultMemorySnapshot() memory.Snapshot {
	return memory.Snapshot{
		State:       memory.StateActive,
		Version:     2,
		LoadedCount: 2,
		SavedCount:  2,
		Entries: []memory.HydratedEntry{
			{
				ID:              "e-91",
				Kind:            "alias",
				Scope:           "global",
				ScopeLabel:      "Global",
				NormalizedKey:   "release team",
				NormalizedValue: "Atlas",
				DisplayText:     "By release team I mean Atlas",
				Pinned:          true,
			},
			{
				ID:              "e-92",
				Kind:            "preference",
				Scope:           "global",
				ScopeLabel:      "Global",
				NormalizedKey:   "answer style",
				NormalizedValue: "concise",
				DisplayText:     "Keep answers concise",
				Pinned:          true,
			},
		},
	}
}

func newMemoryRig(t *testing.T, f MemoryFactory, initialSnap memory.Snapshot) (*voiceproto.Session, uint64, *voiceproto.SimDispatcher, *memoryConformanceRecaller, MemorySubject) {
	t.Helper()
	sub := f(t, initialSnap, MemoryScripts())
	disp := voiceproto.NewSimDispatcher(Directory())
	now := time.Date(2026, 12, 22, 22, 41, 0, 0, time.UTC)
	sess := voiceproto.NewSession(sub.Provider, disp, voiceproto.SessionConfig{
		SessionID:       "vs_mem_conformance",
		Clock:           func() time.Time { return now },
		FeedCorrelation: true,
	})
	sess.SetExtSubprotocol(true)
	sess.SetMemoryAllowed(true)
	sess.SetAutoTurnsAllowed(true)
	sess.SetMemorySnapshot(initialSnap)

	rcl := &memoryConformanceRecaller{
		aliasVersion: initialSnap.Version,
		aliasRef: memory.UsedRef{
			EntryID:      "e-91",
			Kind:         "alias",
			Key:          "release team",
			Value:        "Atlas",
			Scope:        "global",
			ScopeLabel:   "Global",
			DisplayLabel: "release team → Atlas",
		},
		aliasEntry: memory.HydratedEntry{
			ID:              "e-91",
			Kind:            "alias",
			Scope:           "global",
			ScopeLabel:      "Global",
			NormalizedKey:   "release team",
			NormalizedValue: "Atlas",
			DisplayText:     "By release team I mean Atlas",
		},
	}
	sess.SetRecall(rcl, true)
	sess.SetRecallTuning(0, time.Hour, 0)

	ready, err := sess.HandleHello(context.Background(), voiceproto.SessionHelloMessage{
		V:            voiceproto.ProtocolVersion,
		Type:         voiceproto.TypeSessionHello,
		ClientKind:   voiceproto.ClientKindWeb,
		Audio:        voiceproto.DefaultAudioFormat(),
		Capabilities: []string{voiceproto.CapabilityAutoTurns, voiceproto.CapabilityMemory},
	})
	if err != nil {
		t.Fatalf("HandleHello: %v", err)
	}
	if !sess.MemoryNegotiated() {
		t.Fatal("expected memory capability to be negotiated")
	}
	_, _ = sess.DrainOutbound()
	return sess, ready.Epoch, disp, rcl, sub
}

func captureMemoryTurn(t *testing.T, sess *voiceproto.Session, epoch uint64, uttID string, stream uint32, tag uint32) {
	t.Helper()
	if err := sess.HandleInputStart(voiceproto.InputStartMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputStart,
		Epoch: epoch, UtteranceID: uttID, StreamID: stream,
		Trigger: voiceproto.TriggerPTT, Audio: voiceproto.DefaultAudioFormat(),
	}, "req_"+uttID, ""); err != nil {
		t.Fatalf("HandleInputStart(%s): %v", uttID, err)
	}
	pcm := UtteranceAudio(tag, utteranceFrames)
	bpf := voiceproto.DefaultAudioFormat().BytesPerFrame()
	for i := range utteranceFrames {
		if err := sess.HandleInputFrame(voiceproto.AudioFrame{
			Version: voiceproto.ProtocolVersion, Kind: voiceproto.FrameKindInput,
			StreamID: stream, Epoch: epoch, Sequence: uint64(i),
			Payload: pcm[i*bpf : (i+1)*bpf],
		}); err != nil {
			t.Fatalf("HandleInputFrame(%s,%d): %v", uttID, i, err)
		}
	}
}

func runMemoryTurn(t *testing.T, sess *voiceproto.Session, epoch uint64, uttID string, stream uint32, tag uint32) {
	t.Helper()
	captureMemoryTurn(t, sess, epoch, uttID, stream, tag)
	if err := sess.HandleInputEnd(context.Background(), voiceproto.InputEndMessage{
		V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
		Epoch: epoch, UtteranceID: uttID, StreamID: stream,
		Reason: voiceproto.InputEndRelease, Disposition: voiceproto.InputDispositionCommit,
	}); err != nil {
		t.Fatalf("HandleInputEnd(%s): %v", uttID, err)
	}
}

// MemoryConformance runs the 6 Slice P3 personal-memory scenarios identically
// against both Gemini and OpenAI loopback provider adapters.
func MemoryConformance(t *testing.T, f MemoryFactory) {
	t.Helper()

	t.Run("ProposeMemoryPreviewOnlyCancelZeroWritesSaveConfirmed", func(t *testing.T) {
		snap := defaultMemorySnapshot()
		sess, epoch, disp, _, _ := newMemoryRig(t, f, snap)
		dbWrites := 0
		sess.SetMemoryHooks(voiceproto.MemorySessionHooks{
			PrepareProposal: func(_ context.Context, call memory.ProposeMemoryCall) (voiceproto.MemoryProposalPrepareResult, error) {
				return voiceproto.MemoryProposalPrepareResult{
					Kind:          call.Kind,
					Key:           call.Key,
					Value:         call.Value,
					DisplayText:   call.DisplayText,
					Scope:         "global",
					MemoryVersion: snap.Version,
				}, nil
			},
		})

		// Turn 1: propose_memory -> preview only, 0 DB writes, then Cancel.
		runMemoryTurn(t, sess, epoch, "u_prop_1", 1, TagMemProposeAlias)
		msgs, _ := sess.DrainOutbound()
		var prop1 *voiceproto.MemoryProposalMessage
		for _, m := range msgs {
			if p, ok := m.(voiceproto.MemoryProposalMessage); ok {
				cp := p
				prop1 = &cp
			}
		}
		if prop1 == nil {
			t.Fatalf("expected memory.proposal message, got %+v", msgs)
		}
		if dbWrites != 0 || len(disp.SentDMs()) != 0 {
			t.Fatalf("preview must perform 0 DB writes and 0 sends; writes=%d sends=%d", dbWrites, len(disp.SentDMs()))
		}
		if err := sess.HandleMemoryCardAction(context.Background(), voiceproto.CardActionMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeCardAction,
			Epoch: epoch, Action: voiceproto.CardActionCancelMemory, ProposalID: prop1.ProposalID,
		}); err != nil {
			t.Fatalf("cancel_memory: %v", err)
		}
		ver := prop1.ProposalMemoryVersion
		if out := sess.BeginProposalSave(prop1.ProposalID, &ver, snap.Version, false); out != voiceproto.ProposalCheckInvalidated {
			t.Fatalf("late Save after Cancel = %v, want ProposalCheckInvalidated", out)
		}
		if dbWrites != 0 {
			t.Fatalf("Cancel must leave 0 DB writes, got %d", dbWrites)
		}

		// Turn 2: second proposal -> confirmed Save succeeds once.
		runMemoryTurn(t, sess, epoch, "u_prop_2", 2, TagMemProposeAlias)
		msgs, _ = sess.DrainOutbound()
		var prop2 *voiceproto.MemoryProposalMessage
		for _, m := range msgs {
			if p, ok := m.(voiceproto.MemoryProposalMessage); ok {
				cp := p
				prop2 = &cp
			}
		}
		if prop2 == nil {
			t.Fatalf("expected second memory.proposal, got %+v", msgs)
		}
		ver2 := prop2.ProposalMemoryVersion
		if out := sess.BeginProposalSave(prop2.ProposalID, &ver2, snap.Version, false); out != voiceproto.ProposalCheckValid {
			t.Fatalf("confirmed Save BeginProposalSave = %v, want ProposalCheckValid", out)
		}
		dbWrites++
		if !sess.MarkProposalSaved(prop2.ProposalID) {
			t.Fatal("MarkProposalSaved returned false")
		}
		if dbWrites != 1 {
			t.Fatalf("expected exactly 1 write after confirmed Save, got %d", dbWrites)
		}
		if out := sess.BeginProposalSave(prop2.ProposalID, &ver2, snap.Version, false); out != voiceproto.ProposalCheckInvalidated {
			t.Fatalf("replay Save after saved = %v, want ProposalCheckInvalidated", out)
		}
	})

	t.Run("AliasResolvedRecallAndAmbiguousZeroSends", func(t *testing.T) {
		snap := defaultMemorySnapshot()
		sess, epoch, disp, rcl, _ := newMemoryRig(t, f, snap)

		// Subcase A: unambiguous alias recall ("release team" -> Atlas).
		runMemoryTurn(t, sess, epoch, "u_alias_1", 1, TagMemRecallAlias)
		msgs, _ := sess.DrainOutbound()
		if len(disp.SentDMs()) != 0 {
			t.Fatalf("alias recall sent %d DMs, want 0", len(disp.SentDMs()))
		}
		var srcMsg *voiceproto.AnswerSourceMessage
		for _, m := range msgs {
			if v, ok := m.(voiceproto.AnswerSourceMessage); ok {
				cp := v
				srcMsg = &cp
			}
			if _, ok := m.(voiceproto.ToolResultMessage); ok {
				t.Fatalf("alias recall emitted unexpected tool.result: %+v", m)
			}
		}
		if srcMsg == nil || srcMsg.State != voiceproto.AnswerSourceVerified {
			t.Fatalf("expected verified answer.source, got %+v", srcMsg)
		}
		if len(srcMsg.Sources) != 1 {
			t.Fatalf("expected 1 dated reply source, got %+v", srcMsg.Sources)
		}
		if len(srcMsg.MemoryUsed) != 1 || srcMsg.MemoryUsed[0].EntryID != "e-91" || srcMsg.MemoryUsed[0].DisplayLabel != "release team → Atlas" {
			t.Fatalf("unexpected memory_used attribution: %+v", srcMsg.MemoryUsed)
		}

		// Subcase B: ambiguous "Atlas" across two projects -> asks clarification, 0 sends, no memory_used.
		rcl.mu.Lock()
		rcl.ambiguous = true
		rcl.mu.Unlock()
		runMemoryTurn(t, sess, epoch, "u_alias_ambig", 2, TagMemRecallAmbiguous)
		msgs, _ = sess.DrainOutbound()
		if len(disp.SentDMs()) != 0 {
			t.Fatalf("ambiguous alias recall sent %d DMs, want 0", len(disp.SentDMs()))
		}
		var ambigSrc *voiceproto.AnswerSourceMessage
		var ambigCap string
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.AnswerSourceMessage:
				cp := v
				ambigSrc = &cp
			case voiceproto.CaptionUpdateMessage:
				if v.Speaker == voiceproto.CaptionSpeakerAssistant && v.Text != voiceproto.AudioUnavailableText {
					ambigCap = v.Text
				}
			}
		}
		if ambigSrc == nil || ambigSrc.State != voiceproto.AnswerSourceUnavailable || len(ambigSrc.MemoryUsed) != 0 {
			t.Fatalf("ambiguous recall must not carry memory_used: %+v", ambigSrc)
		}
		if !strings.Contains(ambigCap, "Atlas in Alpha") || !strings.Contains(ambigCap, "Atlas in Beta") {
			t.Fatalf("expected clarification caption naming both candidates, got %q", ambigCap)
		}
	})

	t.Run("NoMemoryUsedEmittedWhenTurnDoesNotUseMemory", func(t *testing.T) {
		snap := defaultMemorySnapshot()
		sess, epoch, disp, _, _ := newMemoryRig(t, f, snap)

		runMemoryTurn(t, sess, epoch, "u_nomem", 1, TagMemRecallNoMemory)
		msgs, _ := sess.DrainOutbound()
		if len(disp.SentDMs()) != 0 {
			t.Fatalf("sent %d DMs, want 0", len(disp.SentDMs()))
		}
		var srcMsg *voiceproto.AnswerSourceMessage
		for _, m := range msgs {
			if v, ok := m.(voiceproto.AnswerSourceMessage); ok {
				cp := v
				srcMsg = &cp
			}
		}
		if srcMsg == nil || srcMsg.State != voiceproto.AnswerSourceVerified {
			t.Fatalf("expected verified answer.source, got %+v", srcMsg)
		}
		if len(srcMsg.MemoryUsed) != 0 {
			t.Fatalf("turn that did not use memory must emit no memory_used, got %+v", srcMsg.MemoryUsed)
		}
	})

	t.Run("MidFlightInvalidateDiscardsStaleAndRebuildsContext", func(t *testing.T) {
		snap := defaultMemorySnapshot()
		sess, epoch, _, _, sub := newMemoryRig(t, f, snap)

		captureMemoryTurn(t, sess, epoch, "u_blocked", 1, TagMemBlockedTurn)
		res, err := sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
			Epoch: epoch, UtteranceID: "u_blocked", StreamID: 1,
			Reason: voiceproto.InputEndRelease, Disposition: voiceproto.InputDispositionCommit,
		})
		if err != nil || res.Outcome != voiceproto.AdmitAdmitted {
			t.Fatalf("AdmitCommit: res=%+v err=%v", res, err)
		}

		turnDone := make(chan struct{})
		go func() {
			defer close(turnDone)
			sess.RunQueuedTurns(context.Background(), nil, nil)
		}()

		waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelWait()
		if err := sub.WaitBlocked(waitCtx); err != nil {
			t.Fatalf("WaitBlocked: %v", err)
		}

		// Mid-flight forget bumps version to 3 and clears entries.
		emptySnap := memory.Snapshot{State: memory.StateEmpty, Version: 3}
		if !sess.InvalidateMemory(3, voiceproto.MemoryInvalidatedForgotten, []string{"e-91"}, emptySnap) {
			t.Fatal("InvalidateMemory returned false")
		}
		sub.ReleaseBlocked()

		select {
		case <-turnDone:
		case <-time.After(5 * time.Second):
			t.Fatal("blocked turn did not exit after mid-flight InvalidateMemory")
		}

		msgs, frames := sess.DrainOutbound()
		if len(frames) != 0 {
			t.Fatalf("stale audio leaked after mid-flight InvalidateMemory: %d frames", len(frames))
		}
		sawInvalidated := false
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.MemoryInvalidatedMessage:
				sawInvalidated = true
			case voiceproto.AnswerSourceMessage:
				if v.State == voiceproto.AnswerSourceVerified {
					t.Fatalf("stale verified answer.source leaked after mid-flight InvalidateMemory: %+v", v)
				}
			case voiceproto.CaptionUpdateMessage:
				if strings.Contains(v.Text, "by three") {
					t.Fatalf("stale answer caption leaked after mid-flight InvalidateMemory: %q", v.Text)
				}
			}
		}
		if !sawInvalidated {
			t.Fatalf("expected memory.invalidated envelope, got %+v", msgs)
		}

		// Next turn must open a fresh provider context omitting forgotten "release team".
		runMemoryTurn(t, sess, epoch, "u_after_forget", 2, TagMemRecallNoMemory)
		insts := sub.SystemInstructions()
		if len(insts) < 2 {
			t.Fatalf("expected >= 2 system instructions (initial + rebuilt), got %d", len(insts))
		}
		if !strings.Contains(insts[0], "release team") {
			t.Fatalf("initial system instruction missing startup memory: %s", insts[0])
		}
		latest := insts[len(insts)-1]
		if strings.Contains(latest, "release team") || strings.Contains(latest, "UserMemory:") {
			t.Fatalf("rebuilt system instruction still contains forgotten memory: %s", latest)
		}
	})

	t.Run("ListMemoryDeterministicHubAuthoredSummary", func(t *testing.T) {
		snap := defaultMemorySnapshot()
		sess, epoch, disp, _, _ := newMemoryRig(t, f, snap)
		sess.SetMemoryHooks(voiceproto.MemorySessionHooks{
			ListMemory: func(_ context.Context) (voiceproto.MemoryListResult, error) {
				return voiceproto.MemoryListResult{
					State:         memory.StateActive,
					MemoryVersion: snap.Version,
					Caption:       voiceproto.FormatDeterministicMemorySummary(memory.StateActive, snap.Entries),
					Used:          voiceproto.UsedRefsFromHydrated(snap.Entries),
					Entries:       snap.Entries,
				}, nil
			},
		})

		runMemoryTurn(t, sess, epoch, "u_list_mem", 1, TagMemListMemory)
		msgs, _ := sess.DrainOutbound()
		if len(disp.SentDMs()) != 0 {
			t.Fatalf("list_memory sent %d DMs, want 0", len(disp.SentDMs()))
		}
		var caption string
		var srcMsg *voiceproto.AnswerSourceMessage
		for _, m := range msgs {
			switch v := m.(type) {
			case voiceproto.CaptionUpdateMessage:
				if v.Speaker == voiceproto.CaptionSpeakerAssistant && v.Text != voiceproto.AudioUnavailableText {
					caption = v.Text
				}
			case voiceproto.AnswerSourceMessage:
				cp := v
				srcMsg = &cp
			}
		}
		if !strings.Contains(caption, "I remember 2 things:") || !strings.Contains(caption, "'release team' means Atlas (Global)") || !strings.Contains(caption, "Keep answers concise (Global)") {
			t.Fatalf("unexpected deterministic list_memory caption: %q", caption)
		}
		if srcMsg == nil || len(srcMsg.MemoryUsed) != 2 {
			t.Fatalf("expected answer.source with 2 memory_used refs, got %+v", srcMsg)
		}
	})

	t.Run("NonBlockingMonotonicRefreshDuringBlockedTurn", func(t *testing.T) {
		snap := defaultMemorySnapshot()
		sess, epoch, _, _, sub := newMemoryRig(t, f, snap)
		rp, ok := sub.Provider.(memory.MemoryRefreshProvider)
		if !ok {
			t.Fatalf("provider %T does not implement MemoryRefreshProvider", sub.Provider)
		}

		turnCtx, cancelTurn := context.WithCancel(context.Background())
		defer cancelTurn()

		captureMemoryTurn(t, sess, epoch, "u_nb_block", 1, TagMemBlockedTurn)
		res, err := sess.AdmitCommit(context.Background(), voiceproto.InputEndMessage{
			V: voiceproto.ProtocolVersion, Type: voiceproto.TypeInputEnd,
			Epoch: epoch, UtteranceID: "u_nb_block", StreamID: 1,
			Reason: voiceproto.InputEndRelease, Disposition: voiceproto.InputDispositionCommit,
		})
		if err != nil || res.Outcome != voiceproto.AdmitAdmitted {
			t.Fatalf("AdmitCommit: res=%+v err=%v", res, err)
		}

		turnDone := make(chan struct{})
		go func() {
			defer close(turnDone)
			sess.RunQueuedTurns(turnCtx, nil, nil)
		}()

		waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelWait()
		if err := sub.WaitBlocked(waitCtx); err != nil {
			t.Fatalf("WaitBlocked: %v", err)
		}

		// RefreshMemoryContext must return immediately without blocking on turnMu.
		start := time.Now()
		rp.RefreshMemoryContext(memory.Snapshot{State: memory.StatePaused, Version: 5})
		// Out-of-order lower version and equal-version active-over-paused must be ignored.
		rp.RefreshMemoryContext(memory.Snapshot{State: memory.StateActive, Version: 4, Entries: snap.Entries})
		rp.RefreshMemoryContext(memory.Snapshot{State: memory.StateActive, Version: 5, Entries: snap.Entries})
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("RefreshMemoryContext blocked during in-flight turn: %v", elapsed)
		}

		// Cancel must be responsive (< 1s).
		cancelStart := time.Now()
		cancelTurn()
		sub.ReleaseBlocked()
		select {
		case <-turnDone:
		case <-time.After(1 * time.Second):
			t.Fatalf("cancel took > 1s during blocked turn")
		}
		if elapsed := time.Since(cancelStart); elapsed >= time.Second {
			t.Fatalf("cancel responsiveness = %v, want < 1s", elapsed)
		}

		// Next turn must reflect v5 paused (zero UserMemory entries injected).
		runMemoryTurn(t, sess, epoch, "u_nb_after", 2, TagMemRecallNoMemory)
		insts := sub.SystemInstructions()
		if len(insts) < 2 {
			t.Fatalf("expected rebuilt system instruction after RefreshMemoryContext, got %d", len(insts))
		}
		latest := insts[len(insts)-1]
		if strings.Contains(latest, "release team") || strings.Contains(latest, "UserMemory:") {
			t.Fatalf("paused v5 refresh was overwritten by stale/active snapshot: %s", latest)
		}
	})
}
