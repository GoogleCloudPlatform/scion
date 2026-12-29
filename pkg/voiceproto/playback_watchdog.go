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

import "time"

const (
	// PlaybackWatchdogDrainGrace is the Phase 2 Hub grace added to exact
	// outstanding playable duration after playback.end(generated) (5s above
	// the client's 5s drain grace so live web clients settle first).
	PlaybackWatchdogDrainGrace = 10 * time.Second

	// PlaybackWatchdogSendWindowGrace is the Phase 1 Hub grace added to exact
	// outstanding playable duration while waiting for playback.ack(progress)
	// before playback.end(generated).
	PlaybackWatchdogSendWindowGrace = 12 * time.Second

	// PlaybackWatchdogReasonAckTimeout is the interruption reason when an
	// unacked post-generated playback drain exceeds its deadline.
	PlaybackWatchdogReasonAckTimeout = "playback_ack_timeout"

	// PlaybackWatchdogReasonSendWindowStalled is the interruption reason when
	// a pre-generated playback stalls waiting for progress acks.
	PlaybackWatchdogReasonSendWindowStalled = "playback_send_window_stalled"
)

// PlaybackWatchdogScope uniquely identifies a single active non-cue playback
// attempt so watchdog checks are fenced across sessions, reconnect epochs,
// playback IDs (including reused IDs on resume), generations, and attempts.
type PlaybackWatchdogScope struct {
	SessionID  string
	Epoch      uint64
	PlaybackID string
	Generation uint64
	AttemptID  string
}

func (s *Session) activePlaybackWatchdogScopeLocked() (PlaybackWatchdogScope, bool) {
	pb := s.activePlayback
	if pb == nil || !s.connected || !s.reconciled || pb.Kind == PlaybackKindCue || pb.Epoch != s.epoch {
		return PlaybackWatchdogScope{}, false
	}
	return PlaybackWatchdogScope{
		SessionID:  s.sessionID,
		Epoch:      pb.Epoch,
		PlaybackID: pb.PlaybackID,
		Generation: pb.Generation,
		AttemptID:  pb.AttemptID,
	}, true
}

// ActivePlaybackWatchdogScope returns the scope of the currently active
// non-cue playback attempt, if one is live on a connected reconciled session.
func (s *Session) ActivePlaybackWatchdogScope() (PlaybackWatchdogScope, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activePlaybackWatchdogScopeLocked()
}

// SweepStalePlayback checks the currently active non-cue playback attempt
// against the Phase 1 (pre-generated send window) or Phase 2 (post-generated
// unacked drain) watchdog deadline. When past deadline, it settles the attempt
// once idempotently as interrupted and returns (true, reason).
func (s *Session) SweepStalePlayback() (settled bool, reason string) {
	s.mu.Lock()
	scope, ok := s.activePlaybackWatchdogScopeLocked()
	if !ok {
		s.mu.Unlock()
		return false, ""
	}
	settled, reason = s.sweepStalePlaybackLocked(scope)
	notify := s.onOutboundReady
	s.mu.Unlock()
	if settled && notify != nil {
		notify()
	}
	return settled, reason
}

// SweepStalePlaybackIfEpoch runs SweepStalePlayback only while the session is
// still at epoch. A superseded WebSocket connection's periodic monitor uses it
// so it cannot interrupt a successor connection's active playback.
func (s *Session) SweepStalePlaybackIfEpoch(epoch uint64) (settled bool, reason string) {
	_, reason, settled = s.SweepStalePlaybackIfEpochWithScope(epoch)
	return settled, reason
}

// SweepStalePlaybackIfEpochWithScope runs SweepStalePlaybackIfEpoch and returns
// the exact PlaybackWatchdogScope that was settled so callers can bind
// downstream settlement side effects (such as playback lease attempts) strictly
// to the interrupted playback.
func (s *Session) SweepStalePlaybackIfEpochWithScope(epoch uint64) (scope PlaybackWatchdogScope, reason string, settled bool) {
	if epoch == 0 {
		return PlaybackWatchdogScope{}, "", false
	}
	s.mu.Lock()
	if s.epoch != epoch {
		s.mu.Unlock()
		return PlaybackWatchdogScope{}, "", false
	}
	candidate, ok := s.activePlaybackWatchdogScopeLocked()
	if !ok {
		s.mu.Unlock()
		return PlaybackWatchdogScope{}, "", false
	}
	settled, reason = s.sweepStalePlaybackLocked(candidate)
	notify := s.onOutboundReady
	s.mu.Unlock()
	if settled {
		if notify != nil {
			notify()
		}
		return candidate, reason, true
	}
	return PlaybackWatchdogScope{}, "", false
}

// SweepStalePlaybackScope settles the active playback only if its live
// (session, epoch, playback, generation, attempt) tuple matches expected and
// its watchdog deadline has elapsed.
func (s *Session) SweepStalePlaybackScope(expected PlaybackWatchdogScope) (settled bool, reason string) {
	s.mu.Lock()
	settled, reason = s.sweepStalePlaybackLocked(expected)
	notify := s.onOutboundReady
	s.mu.Unlock()
	if settled && notify != nil {
		notify()
	}
	return settled, reason
}

func (s *Session) outstandingPlayableDurationLocked(pb *activePlaybackState) time.Duration {
	if pb == nil || pb.LastSentSeq <= pb.LastAckedSeq {
		return 0
	}
	start := pb.LastAckedSeq + 1
	if start < 0 {
		start = 0
	}
	frameMs := s.audioFormat.FrameDurationMs
	if frameMs <= 0 {
		frameMs = DefaultFrameDurationMs
	}
	fallback := time.Duration(frameMs) * time.Millisecond

	var total time.Duration
	for seq := start; seq <= pb.LastSentSeq && int(seq) < len(pb.Frames); seq++ {
		d := s.spokenFrameDurationLocked(pb.Frames[seq])
		if d <= 0 {
			d = fallback
		}
		total += d
	}
	return total
}

func (s *Session) sweepStalePlaybackLocked(expected PlaybackWatchdogScope) (settled bool, reason string) {
	pb := s.activePlayback
	if pb == nil || !s.connected || !s.reconciled || pb.Kind == PlaybackKindCue {
		return false, ""
	}
	if s.epoch != expected.Epoch ||
		s.sessionID != expected.SessionID ||
		pb.Epoch != expected.Epoch ||
		pb.PlaybackID != expected.PlaybackID ||
		pb.Generation != expected.Generation ||
		pb.AttemptID != expected.AttemptID {
		return false, ""
	}

	now := s.clock()
	outstanding := s.outstandingPlayableDurationLocked(pb)

	var anchor time.Time
	var grace time.Duration
	if pb.GeneratedSent {
		anchor = pb.GeneratedSentAt
		if anchor.IsZero() {
			anchor = pb.StartedAt
		}
		if pb.LastProgressAckAt.After(anchor) {
			anchor = pb.LastProgressAckAt
		}
		grace = PlaybackWatchdogDrainGrace
		reason = PlaybackWatchdogReasonAckTimeout
	} else {
		anchor = pb.StartedAt
		if pb.LastProgressAckAt.After(anchor) {
			anchor = pb.LastProgressAckAt
		}
		grace = PlaybackWatchdogSendWindowGrace
		reason = PlaybackWatchdogReasonSendWindowStalled
	}
	if anchor.IsZero() {
		return false, ""
	}

	deadline := anchor.Add(outstanding + grace)
	if now.Before(deadline) {
		return false, ""
	}

	s.stopActivePlaybackLocked(stopPlaybackOptions{
		emitCancel:     true,
		cancelMessage:  reason,
		timelineDetail: reason,
		replyState:     CardPlaybackPending,
		hasRemainder:   true,
		emitCard:       true,
	})
	return true, reason
}
