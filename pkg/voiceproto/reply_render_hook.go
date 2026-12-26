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
	"strings"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// SetReplyRenderer configures the optional single-reply ReplyRenderer and
// whether the Hub allows negotiating the reply_renderer_v1 capability
// (gated on hub.voice_mode). When allowed is false, Session behaves
// identically to the default sanitizer path and never negotiates
// reply_renderer_v1 or invokes renderer.
func (s *Session) SetReplyRenderer(renderer replyrender.ReplyRenderer, userID string, allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !allowed {
		s.replyRenderer = nil
		s.replyRendererUserID = ""
		s.replyRendererAllowed = false
		return
	}
	s.replyRenderer = renderer
	s.replyRendererUserID = userID
	s.replyRendererAllowed = true
}

// ReplyRendererNegotiated reports whether the active session epoch negotiated
// reply_renderer_v1 (client requested it and hub.voice_mode is on).
func (s *Session) ReplyRendererNegotiated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replyRendererV1
}

// resolveReplySpeechLocked computes the approved spoken text and rendition
// kind for rec. Caller holds s.mu (which may be temporarily released while an
// optional ReplyRenderer HTTP call runs, fenced by epoch/outputFence/synthID).
func (s *Session) resolveReplySpeechLocked(
	ctx context.Context,
	rec *ReplyRecord,
	requestedRendition RenditionKind,
	manualPlay bool,
) (string, RenditionKind, error) {
	// Flag-off zero-change invariant: behave identically to pre-12447 main.
	if !s.replyRendererAllowed {
		spokenBody, _ := speech.Body(rec.Summary)
		return s.replyIntroLocked(rec) + spokenBody, "", nil
	}

	// Explicit full read MUST bypass the text-model summarizer completely.
	if requestedRendition == RenditionFull {
		s.emitReplyRenderDiagLocked(rec.MessageID, manualPlay, replyrender.OutcomeBypassedFullRead, false, replyrender.Usage{})
		compactBody, _ := speech.CompactBody(rec.Summary)
		return s.replyIntroLocked(rec) + compactBody, RenditionFull, nil
	}

	// Reuse an already-approved summary rendition without re-invoking the model.
	if rec.CachedSummary != "" {
		s.emitReplyRenderDiagLocked(rec.MessageID, manualPlay, replyrender.OutcomeSummarized, false, replyrender.Usage{})
		return rec.CachedSummary, RenditionSummary, nil
	}

	// Attempt single-reply linked summary at most once per reply record.
	if !rec.SummaryAttempted {
		if s.replyRenderer == nil {
			rec.SummaryAttempted = true
			s.emitReplyRenderDiagLocked(rec.MessageID, manualPlay, replyrender.OutcomeFallbackUnconfigured, false, replyrender.Usage{})
			compactBody, _ := speech.CompactBody(rec.Summary)
			truncated := utf8.RuneCountInString(rec.Summary) > replyrender.DefaultMaxReplyBodyRunes
			if truncated || utf8.RuneCountInString(compactBody) > replyrender.DefaultMaxExactSpeechRunes {
				return replyrender.SummaryUnavailableFallback(rec.Sender, rec.Project, s.senderCollidesLocked(rec), truncated), RenditionFull, nil
			}
			return s.replyIntroLocked(rec) + compactBody, RenditionFull, nil
		}

		parentQ := strings.TrimSpace(rec.ParentQuestion)
		if parentQ == "" {
			parentQ = s.linkedSentQuestionLocked(rec)
		}
		mode := replyrender.ModeLinkedSummary
		if parentQ == "" {
			if !rec.isConfirmedProactive() {
				// Missing or unauthorized link on an ordinary reply: never invoke the text model.
				rec.SummaryAttempted = true
				s.emitReplyRenderDiagLocked(rec.MessageID, manualPlay, replyrender.OutcomeBypassedMissingLink, false, replyrender.Usage{})
				compactBody, _ := speech.CompactBody(rec.Summary)
				return s.replyIntroLocked(rec) + compactBody, RenditionFull, nil
			}
			mode = replyrender.ModeProactiveSummary
		}

		req := replyrender.Request{
			Sender:         rec.Sender,
			Project:        rec.Project,
			SenderCollides: s.senderCollidesLocked(rec),
			ParentQuestion: parentQ,
			ReplyBody:      rec.Summary,
			Mode:           mode,
		}

		res, err := s.runReplyRendererLocked(ctx, rec, req)
		if err != nil {
			return "", "", err
		}
		rec.SummaryAttempted = true
		modelInvoked := res.Usage.Provider != "" || res.Usage.TotalTokens > 0 || res.Usage.PromptTokens > 0 || res.Usage.OutputTokens > 0
		s.emitReplyRenderDiagLocked(rec.MessageID, manualPlay, res.Outcome, modelInvoked, res.Usage)
		if res.Outcome == replyrender.OutcomeSummarized && res.IsSummary && strings.TrimSpace(res.Spoken) != "" {
			rec.CachedSummary = res.Spoken
			rec.SummaryOmitted = res.TechnicalOmitted
			return res.Spoken, RenditionSummary, nil
		}
		// For proactive bypass/fallback outcomes (short reply, unsafe summary,
		// unconfigured, timeout, etc.), preserve the session's proactive or
		// neutral intro copy with the sanitized compact body on short/medium
		// messages, and never automatically full-read long/over-cap messages.
		if mode == replyrender.ModeProactiveSummary {
			compactBody, _ := speech.CompactBody(rec.Summary)
			if res.Outcome != replyrender.OutcomeBypassedShortReply &&
				(res.Truncated || utf8.RuneCountInString(compactBody) > replyrender.DefaultMaxExactSpeechRunes) &&
				strings.TrimSpace(res.Spoken) != "" {
				return res.Spoken, RenditionFull, nil
			}
			return s.replyIntroLocked(rec) + compactBody, RenditionFull, nil
		}
		if strings.TrimSpace(res.Spoken) != "" {
			return res.Spoken, RenditionFull, nil
		}
	}

	compactBody, _ := speech.CompactBody(rec.Summary)
	parentQ := strings.TrimSpace(rec.ParentQuestion)
	if parentQ == "" {
		parentQ = s.linkedSentQuestionLocked(rec)
	}
	if replyrender.IsVerbatimAsk(parentQ) && utf8.RuneCountInString(compactBody) > replyrender.DefaultMaxExactSpeechRunes {
		s.emitReplyRenderDiagLocked(rec.MessageID, manualPlay, replyrender.OutcomeFallbackExactTooLong, false, replyrender.Usage{})
		return replyrender.ExactTooLongFallback(rec.Sender, rec.Project, s.senderCollidesLocked(rec)), RenditionFull, nil
	}
	truncated := utf8.RuneCountInString(rec.Summary) > replyrender.DefaultMaxReplyBodyRunes
	if (truncated || utf8.RuneCountInString(compactBody) > replyrender.DefaultMaxExactSpeechRunes) &&
		(parentQ != "" || rec.isConfirmedProactive()) {
		return replyrender.SummaryUnavailableFallback(rec.Sender, rec.Project, s.senderCollidesLocked(rec), truncated), RenditionFull, nil
	}
	return s.replyIntroLocked(rec) + compactBody, RenditionFull, nil
}

// emitReplyRenderDiagLocked emits a strictly content-free ReplyDiagEvent for
// single-reply rendering outcomes. Never includes reply text, question text, or
// raw IDs beyond the existing session-internal MessageID correlation key.
func (s *Session) emitReplyRenderDiagLocked(
	messageID string,
	manualPlay bool,
	renderOutcome replyrender.Outcome,
	modelInvoked bool,
	usage replyrender.Usage,
) {
	stageOutcome := "failed"
	switch renderOutcome {
	case replyrender.OutcomeSummarized:
		stageOutcome = "ok"
	case replyrender.OutcomeBypassedMissingLink,
		replyrender.OutcomeBypassedFullRead,
		replyrender.OutcomeBypassedVerbatimAsk,
		replyrender.OutcomeBypassedShortReply:
		stageOutcome = "skipped"
	case replyrender.OutcomeFallbackTimeout:
		stageOutcome = "timeout"
	}
	s.emitReplyDiagLocked(ReplyDiagEvent{
		Stage:                       "reply.render",
		Outcome:                     stageOutcome,
		MessageID:                   messageID,
		ManualPlay:                  manualPlay,
		RenderOutcome:               string(renderOutcome),
		RenderModelInvoked:          modelInvoked,
		RenderPromptTokens:          usage.PromptTokens,
		RenderOutputTokens:          usage.OutputTokens,
		RenderTotalTokens:           usage.TotalTokens,
		RenderEstimatedCostMicroUSD: usage.EstimatedCostMicroUSD,
	})
}

// runReplyRendererLocked invokes s.replyRenderer.Render outside s.mu under the
// same epoch, outputFence, and inFlightSynthCancel fencing used for TTS.
// Caller holds s.mu on entry and exit.
func (s *Session) runReplyRendererLocked(
	ctx context.Context,
	rec *ReplyRecord,
	req replyrender.Request,
) (replyrender.Result, error) {
	if s.replyRenderer == nil {
		return replyrender.Result{}, nil
	}
	if !s.canEmitAudioLocked() || s.activePlayback != nil || s.activeSynthID != 0 {
		return replyrender.Result{}, errPlaybackSuperseded
	}

	renderer := s.replyRenderer
	userID := s.replyRendererUserID
	startEpoch := s.epoch
	startFence := s.outputFence
	s.nextSynthID++
	myID := s.nextSynthID
	renderCtx, cancel := context.WithCancel(ctx)
	s.activeSynthID = myID
	s.activeSynthMessageID = rec.MessageID
	s.inFlightSynthCancel = cancel

	s.mu.Unlock()
	res := renderer.Render(renderCtx, userID, req)
	s.mu.Lock()

	cancel()
	if s.activeSynthID == myID {
		s.activeSynthID = 0
		s.activeSynthMessageID = ""
		s.inFlightSynthCancel = nil
	}
	if !s.connected || !s.reconciled || s.epoch != startEpoch || s.outputFence != startFence ||
		!s.canEmitAudioLocked() || s.activePlayback != nil || rec.Dismissed || rec.Completed {
		return replyrender.Result{}, errPlaybackSuperseded
	}
	return res, nil
}
