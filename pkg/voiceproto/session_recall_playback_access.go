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
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// RecallPlaybackRevalidation is the outcome of RevalidateRecallPlayback.
type RecallPlaybackRevalidation string

const (
	// RecallPlaybackNotApplicable: no active playback carries cited recall
	// sources (no playback, a different kind, or a recall answer without
	// cites), so nothing was checked.
	RecallPlaybackNotApplicable RecallPlaybackRevalidation = "not_applicable"
	// RecallPlaybackRecent: a check of the cited sources completed with an
	// affirmative result less than the requested interval ago; no check was
	// made.
	RecallPlaybackRecent RecallPlaybackRevalidation = "recent"
	// RecallPlaybackPending: a check of the cited sources is in flight. No
	// frames are sent for that playback until it completes affirmatively.
	RecallPlaybackPending RecallPlaybackRevalidation = "pending"
	// RecallPlaybackAllowed: the cited sources are still authorized; credit
	// held back while the check was pending has been released.
	RecallPlaybackAllowed RecallPlaybackRevalidation = "allowed"
	// RecallPlaybackInterrupted: access was denied, the check failed, or it
	// timed out, and this call cancelled the playback it checked.
	RecallPlaybackInterrupted RecallPlaybackRevalidation = "interrupted"
	// RecallPlaybackSuperseded: the checked playback had already ended or
	// been replaced, or the epoch changed, so the result changed nothing.
	RecallPlaybackSuperseded RecallPlaybackRevalidation = "superseded"
	// RecallPlaybackAbandoned: the caller's context ended (for example on
	// disconnect) before the check completed. Nothing was cancelled, and the
	// next revalidation must check again before more frames are sent.
	RecallPlaybackAbandoned RecallPlaybackRevalidation = "abandoned"
)

// DefaultRecallPlaybackCheckTimeout bounds one re-authorization check of a
// playing recall answer. A check that does not complete in time fails closed.
const DefaultRecallPlaybackCheckTimeout = 2 * time.Second

// recallPlaybackAccess binds a receipt playback to the cited recall sources
// that authorized it. Only a recall answer that carried cited sources sets it.
type recallPlaybackAccess struct {
	cites       []recall.Fact
	utteranceID string
	requestID   string
	answerKind  AnswerKind
	// lastAllowedAt is when a check of the cited sources last completed with
	// an affirmative result: the pre-emit CheckAccess at playback start, then
	// each completed revalidation. The start of a check never updates it.
	lastAllowedAt time.Time
	// checking is the token of the check in flight, or 0. While it is set,
	// pumpPlaybackFramesLocked sends no frames for this playback.
	checking uint64
}

// recallPlaybackFence identifies one playback attempt in one epoch.
type recallPlaybackFence struct {
	epoch      uint64
	playbackID string
	generation uint64
}

// bindRecallPlaybackAccessLocked records the cited sources on the receipt
// playback just started for a recall answer. Answers without cited sources
// and Inbox summaries are not bound.
func (s *Session) bindRecallPlaybackAccessLocked(out recallOutcome, utteranceID, requestID string) {
	if !out.state.CarriesSources() || out.inbox != nil || len(out.cites) == 0 {
		return
	}
	pb := s.activePlayback
	if pb == nil || pb.Kind != PlaybackKindReceipt {
		return
	}
	kind := out.answerKind
	if kind == "" {
		kind = AnswerKindRecall
	}
	pb.RecallAccess = &recallPlaybackAccess{
		cites:         slices.Clone(out.cites),
		utteranceID:   utteranceID,
		requestID:     requestID,
		answerKind:    kind,
		lastAllowedAt: s.clock(),
	}
}

// recallRefillHeldLocked reports whether pb is a cited recall playback with a
// re-authorization check in flight, so no frames may be sent for it.
func recallRefillHeldLocked(pb *activePlaybackState) bool {
	return pb != nil && pb.RecallAccess != nil && pb.RecallAccess.checking != 0
}

// SetRecallPlaybackCheckTimeout sets the bound on one re-authorization check
// of a playing recall answer. d <= 0 restores
// DefaultRecallPlaybackCheckTimeout.
func (s *Session) SetRecallPlaybackCheckTimeout(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recallCheckTimeout = d
}

// RevalidateRecallPlayback re-authorizes the cited sources of the active
// recall answer playback and waits for the result. It is
// BeginRecallPlaybackRevalidation followed by running the returned check.
func (s *Session) RevalidateRecallPlayback(ctx context.Context, minInterval time.Duration) RecallPlaybackRevalidation {
	run, res := s.BeginRecallPlaybackRevalidation(minInterval)
	if run == nil {
		return res
	}
	return run(ctx)
}

// BeginRecallPlaybackRevalidation decides, under the session lock, whether
// the cited sources of the active recall answer playback need a check now.
//
// It returns a nil run with not_applicable when no cited recall playback is
// active, pending when a check is already in flight (rechecks are coalesced
// per playback), or recent when a check completed affirmatively less than
// minInterval ago (minInterval <= 0 never reports recent).
//
// Otherwise it marks a check in flight and returns run with pending. From
// that moment no frames are sent for the playback, so a progress ack records
// its sequence but its credit waits for the result. The caller must call run
// exactly once, from any goroutine. run calls the session Recaller without
// the session lock, bounded by the check timeout (an absolute deadline taken
// when run starts). Under the session lock, immediately before applying a
// result, it rechecks in order:
//  1. ctx ended (for example on disconnect): the check is abandoned without a
//     cancel, and the next revalidation checks again regardless of
//     minInterval;
//  2. the check timed out, failed, or its deadline has passed (including
//     while waiting for the session lock): denied;
//  3. the same epoch, playback, generation and check are still current,
//     otherwise the result changes nothing.
//
// Then an allowed result records the completion time and releases held
// credit, and a denied one cancels the playback (fail closed).
func (s *Session) BeginRecallPlaybackRevalidation(minInterval time.Duration) (run func(context.Context) RecallPlaybackRevalidation, res RecallPlaybackRevalidation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pb := s.activePlayback
	r := s.recall.recaller
	if pb == nil || pb.RecallAccess == nil || r == nil {
		return nil, RecallPlaybackNotApplicable
	}
	access := pb.RecallAccess
	if access.checking != 0 {
		return nil, RecallPlaybackPending
	}
	if minInterval > 0 && s.clock().Sub(access.lastAllowedAt) < minInterval {
		return nil, RecallPlaybackRecent
	}
	s.recallCheckSeq++
	token := s.recallCheckSeq
	access.checking = token
	fence := recallPlaybackFence{epoch: s.epoch, playbackID: pb.PlaybackID, generation: pb.Generation}
	cites := slices.Clone(access.cites)
	timeout := s.recallCheckTimeout
	if timeout <= 0 {
		timeout = DefaultRecallPlaybackCheckTimeout
	}
	return func(ctx context.Context) RecallPlaybackRevalidation {
		return s.runRecallPlaybackCheck(ctx, r, cites, pb, fence, token, timeout)
	}, RecallPlaybackPending
}

type recallCheckVerdict int

const (
	recallCheckAllowed recallCheckVerdict = iota
	recallCheckDenied
	recallCheckAbandoned
)

func (s *Session) runRecallPlaybackCheck(ctx context.Context, r Recaller, cites []recall.Fact, pb *activePlaybackState, fence recallPlaybackFence, token uint64, timeout time.Duration) RecallPlaybackRevalidation {
	deadline := time.Now().Add(timeout)
	checkCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	type result struct {
		ok  bool
		err error
	}
	// A Recaller that ignores its context cannot hold the session past the
	// timeout: the result is read from a buffered channel and dropped if late.
	done := make(chan result, 1)
	go func() {
		ok, err := r.CheckAccess(checkCtx, cites)
		done <- result{ok, err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var verdict recallCheckVerdict
	select {
	case res := <-done:
		switch {
		case ctx.Err() != nil:
			verdict = recallCheckAbandoned
		case res.err == nil && res.ok:
			verdict = recallCheckAllowed
		default:
			verdict = recallCheckDenied
		}
	case <-timer.C:
		verdict = recallCheckDenied
	case <-ctx.Done():
		verdict = recallCheckAbandoned
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// The verdict was reached without the session lock, and waiting for the
	// lock can outlast the deadline or a disconnect: recheck it now.
	verdict = settleRecallCheckVerdict(ctx, checkCtx, verdict, deadline, time.Now())
	return s.finishRecallPlaybackCheckLocked(pb, fence, token, verdict)
}

// settleRecallCheckVerdict rechecks a verdict immediately before it is
// applied. A cancelled caller abandons the check (a disconnect is not a
// denial); otherwise a check whose context ended or whose deadline has passed
// is denied, whatever the Recaller answered.
func settleRecallCheckVerdict(parent, check context.Context, v recallCheckVerdict, deadline, now time.Time) recallCheckVerdict {
	switch {
	case parent.Err() != nil:
		return recallCheckAbandoned
	case check.Err() != nil || !now.Before(deadline):
		return recallCheckDenied
	default:
		return v
	}
}

// finishRecallPlaybackCheckLocked applies a check result only to the check,
// playback, generation and epoch it was started for.
func (s *Session) finishRecallPlaybackCheckLocked(pb *activePlaybackState, f recallPlaybackFence, token uint64, verdict recallCheckVerdict) RecallPlaybackRevalidation {
	access := pb.RecallAccess
	if access == nil || access.checking != token {
		return RecallPlaybackSuperseded
	}
	access.checking = 0
	current := s.activePlayback == pb && s.epoch == f.epoch && pb.Epoch == f.epoch &&
		pb.PlaybackID == f.playbackID && pb.Generation == f.generation
	if !current || verdict == recallCheckAbandoned {
		// The playback may be retained across a reconnect: the next
		// revalidation of it must check again before more frames are sent.
		access.lastAllowedAt = time.Time{}
		if !current {
			return RecallPlaybackSuperseded
		}
		return RecallPlaybackAbandoned
	}
	if verdict == recallCheckAllowed {
		access.lastAllowedAt = s.clock()
		s.pumpPlaybackFramesLocked()
		return RecallPlaybackAllowed
	}
	if !s.interruptRecallPlaybackLocked(f) {
		return RecallPlaybackSuperseded
	}
	return RecallPlaybackInterrupted
}

// interruptRecallPlaybackLocked cancels the fenced recall playback. It returns
// false, changing nothing, when that playback is no longer the active one.
func (s *Session) interruptRecallPlaybackLocked(f recallPlaybackFence) bool {
	pb := s.activePlayback
	if pb == nil || pb.RecallAccess == nil || s.epoch != f.epoch || pb.Epoch != f.epoch ||
		pb.PlaybackID != f.playbackID || pb.Generation != f.generation {
		return false
	}
	access := pb.RecallAccess
	spanID := pb.CaptionSpanID
	// The stop below would re-emit the quote as an interrupted caption; the
	// replacement caption is emitted here instead.
	pb.CaptionSpanID = ""
	pb.CaptionText = RecallAccessChangedText
	s.recallAccessCancelled = f
	s.stopActivePlaybackLocked(stopPlaybackOptions{
		emitCancel:     true,
		cancelMessage:  "access to cited source changed",
		timelineDetail: "recall_access_revoked",
	})
	s.removeVisibleAnswerForPlaybackLocked(pb.PlaybackID)
	s.clearFocusForRecallAccessLocked(access)
	if !s.connected || !s.reconciled {
		return true
	}
	if spanID != "" {
		s.nextCaptionSeq++
		msg := CaptionUpdateMessage{
			V:           ProtocolVersion,
			Type:        TypeCaptionUpdate,
			Epoch:       s.epoch,
			Speaker:     CaptionSpeakerAssistant,
			SpanID:      spanID,
			Seq:         s.nextCaptionSeq,
			Text:        RecallAccessChangedText,
			Final:       true,
			Interrupted: true,
			PlaybackID:  pb.PlaybackID,
			Generation:  pb.Generation,
		}
		if s.feedCorrelation {
			msg.RequestID = access.requestID
			msg.UtteranceID = access.utteranceID
		}
		_ = s.emitMessageLocked(msg)
	}
	if s.recall.enabled && access.utteranceID != "" {
		_ = s.emitMessageLocked(AnswerSourceMessage{
			V: ProtocolVersion, Type: TypeAnswerSource, Epoch: s.epoch,
			UtteranceID: access.utteranceID, RequestID: access.requestID,
			State: AnswerSourceAccessChanged, AnswerKind: access.answerKind,
			AsOf: s.clock().UTC(),
		})
	}
	return true
}

// consumeRecallAccessCancelledAckLocked quietly consumes a late client ack for
// the playback most recently cancelled on recall access loss. It never pumps
// frames and never touches a successor playback, whose generation differs.
func (s *Session) consumeRecallAccessCancelledAckLocked(ack PlaybackAckMessage) bool {
	f := s.recallAccessCancelled
	if f.playbackID == "" || ack.Epoch != f.epoch || ack.PlaybackID != f.playbackID || ack.Generation != f.generation {
		return false
	}
	s.recordTimelineLocked(TimelineStaleRejected, ack.Generation, "", ack.PlaybackID, "recall_access_cancelled_late_ack")
	return true
}

// removeVisibleAnswerForPlaybackLocked drops the visible answer recorded for
// playbackID so a later "repeat that" cannot replay withdrawn content.
func (s *Session) removeVisibleAnswerForPlaybackLocked(playbackID string) {
	if playbackID == "" {
		return
	}
	s.visibleAnswers = slices.DeleteFunc(s.visibleAnswers, func(r VisibleAnswerRecord) bool {
		return r.PlaybackID == playbackID
	})
}

// clearFocusForRecallAccessLocked clears focus that came from this answer or
// points at one of its cited messages.
func (s *Session) clearFocusForRecallAccessLocked(access *recallPlaybackAccess) {
	fa := s.recall.focus
	if fa == nil {
		return
	}
	if access.utteranceID != "" && fa.UtteranceID == access.utteranceID {
		s.recall.focus = nil
		return
	}
	for _, src := range fa.Sources {
		for _, c := range access.cites {
			if src.MessageID != "" && src.MessageID == c.MessageID {
				s.recall.focus = nil
				return
			}
		}
	}
}
