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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

// voiceDeps implements hubvoice.Deps as a live view over *Server.
type voiceDeps struct {
	s *Server
}

var _ hubvoice.Deps = voiceDeps{}

func (d voiceDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

// AutoTurnsEnabled reports whether the Hub may grant the auto_turns session
// capability: both voice mode and automatic turn detection must be on.
func (d voiceDeps) AutoTurnsEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode) && d.s.experimentEnabled(experiments.VoiceAutoTurnDetection)
}

// RecallEnabled reports whether verified reply recall may be offered: both
// voice mode and hub.voice_recall must be on.
func (d voiceDeps) RecallEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode) && d.s.experimentEnabled(experiments.VoiceRecall)
}

// ReadRecall forwards a read-only recall query to the delegate area after the
// same live standing recheck sends use.
func (d voiceDeps) ReadRecall(ctx context.Context, snap hubvoice.AuthSnapshot, q recall.Query) (recall.Facts, error) {
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil || d.RecheckStanding(ctx, snap) != hubvoice.StandingAllowed {
		return recall.Facts{}, hubdelegate.ErrForbidden
	}
	return d.s.delegateArea().ReadRecall(ctx, caller, q)
}

func (d voiceDeps) CheckOrigin(r *http.Request) bool {
	return checkVoiceOrigin(r)
}

func (d voiceDeps) Logger() *slog.Logger {
	if d.s != nil && d.s.requestLogger != nil {
		return d.s.requestLogger
	}
	return slog.Default()
}

// checkVoiceOrigin enforces strict same-origin Origin and Sec-Fetch-Site
// validation across all auth modes (including proxy auth mode), while
// permitting authenticated non-browser CLI clients that present an explicit
// Authorization: Bearer header with neither Origin nor Sec-Fetch-Site.
func checkVoiceOrigin(r *http.Request) bool {
	if requestIsCrossSite(r) {
		return false
	}
	origin := r.Header.Get("Origin")
	secFetchSite := r.Header.Get("Sec-Fetch-Site")
	if origin != "" {
		// Defense in depth: even when Sec-Fetch-Site is "same-origin" or
		// "none", Origin must match r.Host (never X-Forwarded-Host).
		return originMatchesHost(origin, r.Host)
	}
	// Origin is absent: reject browsers sending Sec-Fetch-Site without Origin,
	// and reject cookie-bridged sessions lacking a valid same-origin Origin.
	if secFetchSite != "" || authctx.IsCookieBridged(r.Context()) {
		return false
	}
	return strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (d voiceDeps) AdmitRequest(r *http.Request) hubvoice.AdmitResult {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if isNilIdentity(identity) {
		return hubvoice.AdmitResult{
			Status:  http.StatusUnauthorized,
			Code:    ErrCodeUnauthorized,
			Message: "authentication required",
		}
	}

	if isDelegatedAgentIdentity(identity) {
		return hubvoice.AdmitResult{
			Status:  http.StatusForbidden,
			Code:    ErrCodeForbidden,
			Message: "voice mode requires an interactive human user session",
		}
	}

	switch u := identity.(type) {
	case *DevUser:
		return hubvoice.AdmitResult{
			Status: http.StatusOK,
			Snapshot: hubvoice.AuthSnapshot{
				UserID:    u.ID(),
				Identity:  u,
				IsDevUser: true,
			},
		}

	case *AuthenticatedUser:
		if d.s.store != nil {
			row, err := checkUserAccount(ctx, d.s.store, PrincipalContext{Kind: PrincipalKindUser, ID: u.ID()})
			switch classifyUserAccount(row, err) {
			case accountAllowed:
				if !row.IsHumanKind() || d.s.isTransportIdentity(row.Email) {
					return hubvoice.AdmitResult{
						Status:  http.StatusForbidden,
						Code:    ErrCodeForbidden,
						Message: "voice mode requires an active human user account",
					}
				}
			case accountMissing, accountLookupFault:
				return hubvoice.AdmitResult{
					Status:  http.StatusUnauthorized,
					Code:    ErrCodeUnauthorized,
					Message: "active user account could not be verified",
				}
			default:
				return hubvoice.AdmitResult{
					Status:  http.StatusForbidden,
					Code:    ErrCodeForbidden,
					Message: "user account is not active",
				}
			}
		}

		stamped, ok := conduitCaptureSessionGeneration(ctx, identity)
		if d.s.store != nil && requestAuthType(ctx) == AuthTypeJWT && !ok {
			return hubvoice.AdmitResult{
				Status:  http.StatusUnauthorized,
				Code:    ErrCodeUnauthorized,
				Message: "session generation missing for JWT credential",
			}
		}
		var gen int64
		var hasGen bool
		if ok {
			gen, hasGen = conduitCapturedSessionGeneration(stamped)
		}
		exp, hasExp := authctx.TokenExpiry(ctx)

		return hubvoice.AdmitResult{
			Status: http.StatusOK,
			Snapshot: hubvoice.AuthSnapshot{
				UserID:               u.ID(),
				Identity:             u,
				HasSessionGeneration: hasGen,
				SessionGeneration:    gen,
				HasTokenExpiry:       hasExp,
				TokenExpiry:          exp,
			},
		}

	default:
		// Reject AgentIdentity, BrokerIdentity, FederatedIdentity,
		// *ScopedUserIdentity (UATs / MCP OAuth), *VisitorIdentity, and any
		// unrecognized principal type.
		return hubvoice.AdmitResult{
			Status:  http.StatusForbidden,
			Code:    ErrCodeForbidden,
			Message: "voice mode requires an interactive human user session",
		}
	}
}

func (d voiceDeps) RecheckStanding(ctx context.Context, snap hubvoice.AuthSnapshot) hubvoice.StandingResult {
	if !d.s.experimentEnabled(experiments.VoiceMode) {
		return hubvoice.StandingExperimentDisabled
	}
	if snap.HasTokenExpiry && time.Now().After(snap.TokenExpiry) {
		return hubvoice.StandingTokenExpired
	}
	if snap.IsDevUser || d.s.store == nil {
		return hubvoice.StandingAllowed
	}

	user, err := checkUserAccount(ctx, d.s.store, PrincipalContext{Kind: PrincipalKindUser, ID: snap.UserID})
	switch classifyUserAccount(user, err) {
	case accountAllowed:
		if !user.IsHumanKind() || d.s.isTransportIdentity(user.Email) {
			return hubvoice.StandingForbidden
		}
		if snap.HasSessionGeneration && !conduitSessionGenerationCurrent(user.SessionGeneration, snap.SessionGeneration) {
			return hubvoice.StandingRevoked
		}
		return hubvoice.StandingAllowed
	case accountMissing:
		return hubvoice.StandingRevoked
	case accountLookupFault:
		return hubvoice.StandingError
	default:
		return hubvoice.StandingForbidden
	}
}

func (d voiceDeps) ListAuthorizedDirectory(ctx context.Context, snap hubvoice.AuthSnapshot) ([]voiceproto.DirectoryAgent, error) {
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil {
		return nil, hubdelegate.ErrForbidden
	}
	agents, err := d.s.delegateArea().ListAuthorizedAgents(ctx, caller)
	if err != nil {
		if errors.Is(err, hubdelegate.ErrAuthorizedAgentScanTruncated) {
			d.Logger().Warn("voice authorized agent directory scan exceeded row limit; omitting directory hint", "user_id", snap.UserID)
			return nil, nil
		}
		return nil, err
	}
	out := make([]voiceproto.DirectoryAgent, 0, len(agents))
	for _, entry := range agents {
		out = append(out, voiceproto.DirectoryAgent{
			AgentID:     entry.Agent.Slug,
			Project:     entry.ProjectSlug,
			DisplayName: entry.Agent.Name,
			Allowed:     true,
		})
	}
	return out, nil
}

func (d voiceDeps) ResolveDelegateTarget(ctx context.Context, snap hubvoice.AuthSnapshot, req voiceproto.ResolveTargetRequest) (voiceproto.ResolveTargetResult, error) {
	if res := d.RecheckStanding(ctx, snap); res != hubvoice.StandingAllowed {
		return voiceproto.ResolveTargetResult{
			Outcome: voiceproto.ResolveOutcomeDenied,
			Reason:  "voice session standing revoked or disabled",
		}, nil
	}
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil {
		return voiceproto.ResolveTargetResult{
			Outcome: voiceproto.ResolveOutcomeDenied,
			Reason:  "caller identity unavailable",
		}, nil
	}

	var (
		resolved *hubdelegate.TargetResolution
		err      error
	)
	if req.PinnedAgentID != "" {
		resolved, err = d.s.delegateArea().VerifyPinnedTarget(ctx, caller, req.PinnedAgentID, req.PinnedFingerprint)
	} else {
		resolved, err = d.s.delegateArea().ResolveAuthorizedTargetWithOptions(ctx, caller, req.TargetHint, req.ProjectHint, hubdelegate.ResolveOptions{Voice: true})
	}
	if err != nil {
		return voiceproto.ResolveTargetResult{
			Outcome: voiceproto.ResolveOutcomeDenied,
			Reason:  "unable to resolve target agent",
		}, nil
	}
	return resolveResultFromDelegate(resolved), nil
}

func resolveResultFromDelegate(resolved *hubdelegate.TargetResolution) voiceproto.ResolveTargetResult {
	if resolved == nil {
		return voiceproto.ResolveTargetResult{
			Outcome: voiceproto.ResolveOutcomeDenied,
			Reason:  "no accessible agent matched request",
		}
	}
	matchKind := voiceproto.MatchKind(resolved.MatchKind)
	if resolved.StaleDestination {
		return voiceproto.ResolveTargetResult{
			Outcome:   voiceproto.ResolveOutcomeStaleDestination,
			MatchKind: matchKind,
			Reason:    resolved.Reason,
		}
	}
	if resolved.Denied {
		return voiceproto.ResolveTargetResult{
			Outcome:   voiceproto.ResolveOutcomeDenied,
			MatchKind: matchKind,
			Reason:    resolved.Reason,
		}
	}
	cands := make([]voiceproto.RecipientCandidate, 0, len(resolved.Candidates))
	for _, c := range resolved.Candidates {
		cands = append(cands, voiceproto.RecipientCandidate{
			AgentID:     c.Agent.Slug,
			Project:     c.ProjectSlug,
			DisplayName: c.Agent.Name,
		})
	}
	if resolved.Ambiguous {
		return voiceproto.ResolveTargetResult{
			Outcome:    voiceproto.ResolveOutcomeAmbiguous,
			MatchKind:  matchKind,
			Candidates: cands,
			Reason:     resolved.Reason,
		}
	}
	if resolved.Target == nil {
		if resolved.MatchKind == hubdelegate.MatchKindSubstring {
			return voiceproto.ResolveTargetResult{
				Outcome:    voiceproto.ResolveOutcomeSubstringOnly,
				MatchKind:  matchKind,
				Candidates: cands,
				Reason:     resolved.Reason,
			}
		}
		return voiceproto.ResolveTargetResult{
			Outcome: voiceproto.ResolveOutcomeDenied,
			Reason:  "no accessible agent matched request",
		}
	}
	t := resolved.Target
	return voiceproto.ResolveTargetResult{
		Outcome:   voiceproto.ResolveOutcomeResolved,
		MatchKind: matchKind,
		Target: &voiceproto.ResolvedTarget{
			AgentID:     t.Agent.ID,
			AgentSlug:   t.Agent.Slug,
			DisplayName: t.Agent.Name,
			ProjectID:   t.Agent.ProjectID,
			ProjectSlug: t.ProjectSlug,
			ProjectName: t.ProjectName,
			MatchKind:   matchKind,
			Fingerprint: resolved.Fingerprint,
		},
	}
}

func (d voiceDeps) DispatchDelegate(ctx context.Context, snap hubvoice.AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
	if !req.Authorization.Valid() ||
		req.RequestID == "" ||
		req.Authorization.RequestID() != req.RequestID ||
		req.Authorization.AgentID() != req.PinnedAgentID {
		return voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Reason:    "dispatch authorization required",
		}, nil
	}
	if res := d.RecheckStanding(ctx, snap); res != hubvoice.StandingAllowed {
		return voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Reason:    "voice session standing revoked or disabled",
		}, nil
	}
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil {
		return voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Reason:    "caller identity unavailable",
		}, nil
	}
	var (
		resolved *hubdelegate.TargetResolution
		err      error
	)
	if req.PinnedAgentID != "" {
		resolved, err = d.s.delegateArea().VerifyPinnedTarget(ctx, caller, req.PinnedAgentID, req.PinnedFingerprint)
	} else {
		resolved, err = d.s.delegateArea().ResolveAuthorizedTargetWithOptions(ctx, caller, req.TargetHint, req.ProjectHint, hubdelegate.ResolveOptions{Voice: true})
	}
	if err != nil {
		return voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Reason:    "unable to resolve target agent",
		}, nil
	}
	if resolved.Denied {
		return voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Recipient: req.TargetHint,
			Project:   req.ProjectHint,
			Reason:    resolved.Reason,
		}, nil
	}
	if resolved.Ambiguous {
		cands := make([]voiceproto.RecipientCandidate, 0, len(resolved.Candidates))
		for _, c := range resolved.Candidates {
			cands = append(cands, voiceproto.RecipientCandidate{
				AgentID:     c.Agent.Slug,
				Project:     c.ProjectSlug,
				DisplayName: c.Agent.Name,
			})
		}
		return voiceproto.DispatchReceipt{
			RequestID:  req.RequestID,
			Outcome:    voiceproto.ToolOutcomeAmbiguous,
			Candidates: cands,
			Reason:     resolved.Reason,
		}, nil
	}
	if resolved.Target == nil {
		return voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Recipient: req.TargetHint,
			Project:   req.ProjectHint,
			Reason:    resolved.Reason,
		}, nil
	}

	target := resolved.Target
	sendRes, sendErr := d.s.delegateArea().SendMessage(ctx, hubdelegate.SendInput{
		Caller:    caller,
		AgentID:   target.Agent.ID,
		Message:   req.Body,
		RequestID: req.RequestID,
	})
	if sendErr != nil {
		switch {
		case errors.Is(sendErr, hubdelegate.ErrForbidden),
			errors.Is(sendErr, hubdelegate.ErrExperimentDisabled),
			errors.Is(sendErr, hubdelegate.ErrUnauthorized),
			errors.Is(sendErr, hubdelegate.ErrRateLimited),
			errors.Is(sendErr, hubdelegate.ErrRequestConflict),
			errors.Is(sendErr, hubdelegate.ErrInvalidSendInput),
			errors.Is(sendErr, hubdelegate.ErrAgentNotFound):
			return voiceproto.DispatchReceipt{
				RequestID: req.RequestID,
				Outcome:   voiceproto.ToolOutcomeDenied,
				Recipient: target.Agent.Slug,
				Project:   target.ProjectSlug,
				Reason:    "delegate send denied",
			}, nil
		default:
			return voiceproto.DispatchReceipt{
				RequestID: req.RequestID,
				Outcome:   voiceproto.ToolOutcomeUnknown,
				Recipient: target.Agent.Slug,
				Project:   target.ProjectSlug,
				Reason:    "delivery status unknown; pending hub reconciliation",
			}, nil
		}
	}

	return receiptFromSendResult(req.RequestID, sendRes, target.ProjectSlug), nil
}

func (d voiceDeps) ReconcileDelegate(ctx context.Context, snap hubvoice.AuthSnapshot, requestID string) (voiceproto.DispatchReceipt, error) {
	if res := d.RecheckStanding(ctx, snap); res != hubvoice.StandingAllowed {
		return voiceproto.DispatchReceipt{
			RequestID: requestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Reason:    "voice session standing revoked or disabled",
		}, nil
	}
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil {
		return voiceproto.DispatchReceipt{
			RequestID: requestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Reason:    "caller identity unavailable",
		}, nil
	}
	sendRes, err := d.s.delegateArea().ReconcileSend(ctx, caller, requestID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return voiceproto.DispatchReceipt{
				RequestID: requestID,
				Outcome:   voiceproto.ToolOutcomeUnknown,
				Reason:    "no durable record found for request",
			}, nil
		}
		return voiceproto.DispatchReceipt{
			RequestID: requestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Reason:    "reconciliation denied",
		}, nil
	}
	projLabel := sendRes.ProjectID
	if d.s.store != nil {
		if p, pErr := d.s.store.GetProject(ctx, sendRes.ProjectID); pErr == nil && p != nil && p.Slug != "" {
			projLabel = p.Slug
		}
	}
	return receiptFromSendResult(requestID, sendRes, projLabel), nil
}

func receiptFromSendResult(requestID string, res *hubdelegate.SendResult, projectLabel string) voiceproto.DispatchReceipt {
	switch res.Status {
	case "sent":
		return voiceproto.DispatchReceipt{
			RequestID: requestID,
			Outcome:   voiceproto.ToolOutcomeAccepted,
			MessageID: res.MessageID,
			Recipient: res.RecipientSlug,
			Project:   projectLabel,
		}
	case "failed":
		return voiceproto.DispatchReceipt{
			RequestID: requestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Recipient: res.RecipientSlug,
			Project:   projectLabel,
			Reason:    "message delivery to target agent failed",
		}
	default:
		return voiceproto.DispatchReceipt{
			RequestID: requestID,
			Outcome:   voiceproto.ToolOutcomeUnknown,
			Recipient: res.RecipientSlug,
			Project:   projectLabel,
			Reason:    "delivery status unknown; pending hub reconciliation",
		}
	}
}

func (d voiceDeps) SubscribeReplyWakes(ownerUserID string) (<-chan hubvoice.ReplyWake, func()) {
	if d.s == nil || d.s.events == nil || ownerUserID == "" {
		return nil, func() {}
	}
	subject := "user." + ownerUserID + ".delegate.reply"
	rawCh, unsub := d.s.events.Subscribe(subject)
	out := make(chan hubvoice.ReplyWake, 32)
	done := make(chan struct{})
	go func() {
		defer close(out)
		for {
			select {
			case <-done:
				return
			case evt, ok := <-rawCh:
				if !ok {
					return
				}
				var wake hubdelegate.ReplyWakeEvent
				if err := json.Unmarshal(evt.Data, &wake); err != nil || wake.ReplyID == "" {
					continue
				}
				select {
				case out <- hubvoice.ReplyWake{
					ReplyID:         wake.ReplyID,
					DelegateID:      wake.DelegateID,
					ConversationID:  wake.ConversationID,
					MessageID:       wake.MessageID,
					SenderAgentID:   wake.SenderAgentID,
					SenderAgentSlug: wake.SenderAgentSlug,
				}:
				case <-done:
					return
				}
			}
		}
	}()
	return out, func() {
		select {
		case <-done:
		default:
			close(done)
		}
		unsub()
	}
}

func (d voiceDeps) resolveSinglePendingReply(ctx context.Context, snap hubvoice.AuthSnapshot, del *store.PersonalDelegate, rep store.DelegatePendingReply) (*hubvoice.ResolvedReply, bool) {
	if rep.OwnerUserID != snap.UserID || rep.DelegateID != del.ID {
		return nil, false
	}
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil {
		return nil, false
	}
	senderAgent, err := d.s.store.GetAgent(ctx, rep.SenderAgentID)
	if err != nil || senderAgent == nil || !senderAgent.DeletedAt.IsZero() {
		return nil, false
	}
	svc := d.s.authorizeSvc()
	if allowed, _ := svc.AuthorizeUserToAgent(ctx, caller, senderAgent); !allowed {
		return nil, false
	}
	msg, err := d.s.store.GetMessage(ctx, rep.MessageID)
	if err != nil || msg == nil || strings.TrimSpace(msg.Msg) == "" {
		return nil, false
	}
	projectLabel := rep.ProjectID
	if projectLabel == "" {
		projectLabel = senderAgent.ProjectID
	}
	if p, pErr := d.s.store.GetProject(ctx, senderAgent.ProjectID); pErr == nil && p != nil && p.Slug != "" {
		projectLabel = p.Slug
	}
	senderLabel := rep.SenderAgentSlug
	if senderLabel == "" {
		senderLabel = senderAgent.Slug
	}
	var (
		replyToMessageID string
		parentVerified   bool
		parentLabel      string
	)
	if parentView, pLabel, parentOK := d.s.delegateArea().ResolveAuthorizedParentWithLabel(ctx, del, senderAgent, rep, msg, nil); parentOK && parentView != nil {
		replyToMessageID = parentView.MessageID
		parentVerified = true
		parentLabel = pLabel
	}
	projectID := rep.ProjectID
	if projectID == "" {
		projectID = senderAgent.ProjectID
	}
	return &hubvoice.ResolvedReply{
		ReplyID:       rep.ID,
		DelegateID:    rep.DelegateID,
		SenderAgentID: rep.SenderAgentID,
		Incoming: voiceproto.IncomingReply{
			MessageID:        rep.MessageID,
			ReplyToMessageID: replyToMessageID,
			Sender:           senderLabel,
			Project:          projectLabel,
			Summary:          msg.Msg,
			SenderAgentID:    rep.SenderAgentID,
			ProjectID:        projectID,
			ParentVerified:   parentVerified,
			ParentLabel:      parentLabel,
			CreatedAt:        rep.CreatedAt,
			Recapped:         rep.RecappedAt != nil,
			RecapOutcome:     rep.RecapOutcome,
		},
	}, true
}

func (d voiceDeps) ListPendingReplies(ctx context.Context, snap hubvoice.AuthSnapshot) ([]hubvoice.ResolvedReply, error) {
	if d.RecheckStanding(ctx, snap) != hubvoice.StandingAllowed || d.s.store == nil {
		return nil, nil
	}
	del, err := d.s.store.GetPersonalDelegateByOwner(ctx, snap.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	pending, err := d.s.store.ListDelegatePendingReplies(ctx, del.ID, store.DefaultMaxDelegatePendingReplies)
	if err != nil {
		return nil, err
	}
	out := make([]hubvoice.ResolvedReply, 0, len(pending))
	for _, rep := range pending {
		if resolved, ok := d.resolveSinglePendingReply(ctx, snap, del, rep); ok {
			out = append(out, *resolved)
		}
	}
	return out, nil
}

func (d voiceDeps) ResolvePendingReply(ctx context.Context, snap hubvoice.AuthSnapshot, replyID string) (*hubvoice.ResolvedReply, bool, error) {
	if d.RecheckStanding(ctx, snap) != hubvoice.StandingAllowed || d.s.store == nil {
		return nil, false, nil
	}
	del, err := d.s.store.GetPersonalDelegateByOwner(ctx, snap.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	rep, err := d.s.store.GetDelegatePendingReply(ctx, replyID)
	if err != nil || rep == nil {
		return nil, false, nil
	}
	if rep.State != store.DelegateReplyStatePending && rep.State != store.DelegateReplyStatePresented {
		return nil, false, nil
	}
	resolved, ok := d.resolveSinglePendingReply(ctx, snap, del, *rep)
	return resolved, ok, nil
}

func (d voiceDeps) CheckReplyAccess(ctx context.Context, snap hubvoice.AuthSnapshot, senderAgentID string) bool {
	if d.RecheckStanding(ctx, snap) != hubvoice.StandingAllowed || d.s.store == nil {
		return false
	}
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil {
		return false
	}
	senderAgent, err := d.s.store.GetAgent(ctx, senderAgentID)
	if err != nil || senderAgent == nil || !senderAgent.DeletedAt.IsZero() {
		return false
	}
	svc := d.s.authorizeSvc()
	allowed, _ := svc.AuthorizeUserToAgent(ctx, caller, senderAgent)
	return allowed
}

func (d voiceDeps) AckPendingReply(ctx context.Context, snap hubvoice.AuthSnapshot, replyID string, action string, detail string) error {
	if d.s.store == nil || replyID == "" {
		return nil
	}
	del, err := d.s.store.GetPersonalDelegateByOwner(ctx, snap.UserID)
	if err != nil {
		return nil
	}
	rep, err := d.s.store.GetDelegatePendingReply(ctx, replyID)
	if err != nil || rep == nil || rep.OwnerUserID != snap.UserID || rep.DelegateID != del.ID {
		return nil
	}
	now := time.Now().UTC()
	if action == store.DelegateReplyStatePresented {
		return d.s.store.MarkDelegateReplyPresented(ctx, rep.ID, now)
	}
	if action == store.DelegateReplyStateAcknowledged {
		reason := ""
		if detail == store.DelegateReplyAckReasonCompleted || detail == store.DelegateReplyAckReasonDismissed {
			reason = detail
		}
		if err := d.s.store.AckDelegateReply(ctx, rep.ID, now, reason); err != nil {
			return err
		}
		delegateDeps(d).RecordAudit(ctx, snap.UserID, del.ID, "delegate.replies.ack", "delegate_pending_reply", rep.ID, map[string]any{
			"state":      store.DelegateReplyStateAcknowledged,
			"message_id": rep.MessageID,
			"detail":     detail,
		})
	}
	return nil
}

func (d voiceDeps) MarkRepliesRecapped(ctx context.Context, snap hubvoice.AuthSnapshot, replyIDs []string, outcome string) error {
	if d.s.store == nil || len(replyIDs) == 0 {
		return nil
	}
	del, err := d.s.store.GetPersonalDelegateByOwner(ctx, snap.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		d.Logger().Warn("failed to look up personal delegate while marking replies recapped",
			"user_id", snap.UserID,
			"outcome", outcome,
			"error", err,
		)
		return err
	}
	ownedIDs := make([]string, 0, len(replyIDs))
	for _, rid := range replyIDs {
		if rid == "" {
			continue
		}
		rep, err := d.s.store.GetDelegatePendingReply(ctx, rid)
		if err != nil || rep == nil || rep.OwnerUserID != snap.UserID || rep.DelegateID != del.ID {
			continue
		}
		ownedIDs = append(ownedIDs, rep.ID)
	}
	if len(ownedIDs) == 0 {
		return nil
	}
	if _, err := d.s.store.MarkDelegateRepliesRecapped(ctx, ownedIDs, time.Now().UTC(), outcome); err != nil {
		d.Logger().Warn("failed to mark delegate pending replies recapped",
			"user_id", snap.UserID,
			"delegate_id", del.ID,
			"outcome", outcome,
			"reply_count", len(ownedIDs),
			"error", err,
		)
		return err
	}
	return nil
}

const (
	voiceReservedSecretPrefix  = "voice.provider."
	voiceSanitizedSecretPrefix = "voice-provider-"
	voiceGeminiAPIKeySecret    = "voice.provider.gemini.api_key"
	voiceOpenAIAPIKeySecret    = "voice.provider.openai.api_key"
)

func voiceSystemSecretKey(provider string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case opsettings.VoiceProviderGemini:
		return voiceGeminiAPIKeySecret, true
	case opsettings.VoiceProviderOpenAI:
		return voiceOpenAIAPIKeySecret, true
	default:
		return "", false
	}
}

func hasVoiceReservedPrefix(s string) bool {
	sanitized := systemOneKeyNonIDChars.ReplaceAllString(s, "-")
	return strings.HasPrefix(strings.ToLower(sanitized), voiceSanitizedSecretPrefix)
}

// isVoiceReservedSecretKey reports whether key falls under the reserved
// "voice.provider." secret-key namespace (including case-folded and GCP Secret
// Manager character-sanitized forms such as "voice-provider-...").
func isVoiceReservedSecretKey(key string) bool {
	if hasVoiceReservedPrefix(key) {
		return true
	}
	trimmed := strings.TrimSpace(key)
	return trimmed != key && hasVoiceReservedPrefix(trimmed)
}

// rejectVoiceReservedSecretWrite rejects generic secret/env writes to the
// reserved "voice.provider." namespace. Callers run this after
// refuseInternalSecretMutation so mutations of an already-stored
// SecretTypeInternal row continue to answer 409 internal_secret.
func rejectVoiceReservedSecretWrite(w http.ResponseWriter, key string) bool {
	if !isVoiceReservedSecretKey(key) {
		return false
	}
	ValidationError(w, fmt.Sprintf("secret key prefix %q is reserved for system-managed voice provider secrets", voiceReservedSecretPrefix), map[string]interface{}{
		"field": "key",
		"value": key,
	})
	return true
}

func redactVoiceSecret(msg, secretVal string) string {
	if secretVal == "" || msg == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secretVal, "[REDACTED]")
}

func setVoiceSystemSecret(ctx context.Context, s *Server, provider, value, userID string) error {
	key, ok := voiceSystemSecretKey(provider)
	if !ok || s == nil {
		return errors.New("unsupported voice provider")
	}
	trimmed, err := hubvoice.ValidateVoiceProviderSecret(value)
	if err != nil {
		return err
	}
	if err := s.setHubSecret(ctx, key, trimmed, "Hub-managed Voice Mode provider API key", userID); err != nil {
		slog.Error("failed to store voice provider system secret",
			"provider", provider,
			"action", "set",
			"error", redactVoiceSecret(err.Error(), trimmed),
		)
		return errors.New("failed to store voice provider secret")
	}
	return nil
}

func hasVoiceSystemSecret(ctx context.Context, s *Server, provider string) bool {
	key, ok := voiceSystemSecretKey(provider)
	if !ok || s == nil {
		return false
	}
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, key, store.ScopeHub, s.hubID)
		return err == nil && meta != nil && meta.SecretType == store.SecretTypeInternal
	}
	if s.store != nil {
		sec, err := s.store.GetSecret(ctx, key, store.ScopeHub, s.hubID)
		return err == nil && sec != nil && sec.SecretType == store.SecretTypeInternal
	}
	return false
}

// resolveVoiceSystemSecret loads the Hub-scoped SecretTypeInternal API key for
// a voice provider. Unexported: only Hub-internal voice session/discovery code
// may call it. Fails closed on any secret-type mismatch or backend error.
func resolveVoiceSystemSecret(ctx context.Context, s *Server, provider string) (string, error) {
	key, ok := voiceSystemSecretKey(provider)
	if !ok || s == nil {
		return "", gemini.ErrMissingCredentials
	}
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, key, store.ScopeHub, s.hubID)
		if err != nil || meta == nil || meta.SecretType != store.SecretTypeInternal {
			return "", gemini.ErrMissingCredentials
		}
		sv, err := s.secretBackend.Get(ctx, key, store.ScopeHub, s.hubID)
		if err != nil || sv == nil || sv.SecretType != store.SecretTypeInternal {
			return "", gemini.ErrMissingCredentials
		}
		val, err := hubvoice.ValidateVoiceProviderSecret(sv.Value)
		if err != nil {
			return "", gemini.ErrMissingCredentials
		}
		return val, nil
	}
	if s.store == nil {
		return "", gemini.ErrMissingCredentials
	}
	sec, err := s.store.GetSecret(ctx, key, store.ScopeHub, s.hubID)
	if err != nil || sec == nil || sec.SecretType != store.SecretTypeInternal {
		return "", gemini.ErrMissingCredentials
	}
	val, err := s.openHubSecret(ctx, sec.EncryptedValue)
	if err != nil {
		return "", gemini.ErrMissingCredentials
	}
	val, err = hubvoice.ValidateVoiceProviderSecret(val)
	if err != nil {
		return "", gemini.ErrMissingCredentials
	}
	return val, nil
}

func deleteVoiceSystemSecret(ctx context.Context, s *Server, provider string) error {
	key, ok := voiceSystemSecretKey(provider)
	if !ok || s == nil {
		return errors.New("unsupported voice provider")
	}
	if s.secretBackend != nil {
		err := s.secretBackend.Delete(ctx, key, store.ScopeHub, s.hubID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			slog.Error("failed to delete voice provider system secret", "provider", provider, "action", "clear", "error", err.Error())
			return errors.New("failed to delete voice provider secret")
		}
		return nil
	}
	if s.store == nil {
		return nil
	}
	err := s.store.DeleteSecret(ctx, key, store.ScopeHub, s.hubID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("failed to delete voice provider system secret", "provider", provider, "action", "clear", "error", err.Error())
		return errors.New("failed to delete voice provider secret")
	}
	return nil
}

func resolveVoiceHubSecret(ctx context.Context, s *Server, refName string) (string, error) {
	if s == nil ||
		!opsettings.IsValidVoiceCredentialRefName(refName) ||
		isSystemOneReservedSecretKey(refName) ||
		isHubInfrastructureSecretKey(refName) {
		return "", gemini.ErrMissingCredentials
	}
	if s.secretBackend != nil {
		sv, err := s.secretBackend.Get(ctx, refName, store.ScopeHub, s.hubID)
		if err != nil || validateNamedSecretValue(sv) != nil {
			return "", gemini.ErrMissingCredentials
		}
		return sv.Value, nil
	}
	if s.store == nil {
		return "", gemini.ErrMissingCredentials
	}
	sec, err := s.store.GetSecret(ctx, refName, store.ScopeHub, s.hubID)
	if err != nil || sec == nil || !isAllowedNamedSecretType(sec.SecretType) {
		return "", gemini.ErrMissingCredentials
	}
	val, err := s.openHubSecret(ctx, sec.EncryptedValue)
	if err != nil || strings.TrimSpace(val) == "" || strings.ContainsAny(val, "\r\n\x00") {
		return "", gemini.ErrMissingCredentials
	}
	return val, nil
}

// resolveVoiceGeminiCredential resolves the active Gemini API key following
// the Hub's configured precedence: dedicated system secret -> legacy Hub
// secret reference -> deploy-time GEMINI_API_KEY env -> fail closed.
func resolveVoiceGeminiCredential(ctx context.Context, s *Server, snap hubvoice.EffectiveVoiceSnapshot) (string, error) {
	switch snap.GeminiCredentialSource {
	case "system_secret":
		return resolveVoiceSystemSecret(ctx, s, opsettings.VoiceProviderGemini)
	case "hub_secret":
		return resolveVoiceHubSecret(ctx, s, snap.EffectiveCredentialRef)
	case "environment":
		return gemini.EnvCredentialLookup(gemini.DefaultCredentialEnvVar)(ctx)
	default:
		return "", gemini.ErrMissingCredentials
	}
}

// resolveVoiceOpenAICredential resolves the active OpenAI API key following
// strict provider isolation: dedicated system secret (voice.provider.openai.api_key)
// -> deploy-time OPENAI_API_KEY env -> fail closed. Never reads Gemini secrets.
func resolveVoiceOpenAICredential(ctx context.Context, s *Server, snap hubvoice.EffectiveVoiceSnapshot) (string, error) {
	switch snap.OpenAICredentialSource {
	case "system_secret":
		return resolveVoiceSystemSecret(ctx, s, opsettings.VoiceProviderOpenAI)
	case "environment":
		return openai.EnvCredentialLookup(openai.DefaultCredentialEnvVar)(ctx)
	default:
		return "", voiceproto.ErrMissingCredentials
	}
}

func resolveLiveHubVoiceProvider(s *Server) hubvoice.ProviderSelectionConfig {
	var stored opsettings.VoiceSettings
	if s != nil {
		if ops := s.GetOperationalSettings(); ops != nil {
			stored = ops.Voice()
		}
	}
	snap := hubvoice.ResolveEffectiveVoiceSnapshot(
		context.Background(),
		stored,
		func(ctx context.Context, provider string) bool {
			return hasVoiceSystemSecret(ctx, s, provider)
		},
		func(ctx context.Context, refName string) bool {
			return voiceAdminDeps{s}.HasHubCredentialRef(ctx, refName)
		},
	)
	switch snap.EffectiveProvider {
	case hubvoice.ProviderModeGemini:
		gcfg := hubvoice.GeminiProviderConfig{
			EndpointURL: snap.EffectiveGeminiEndpoint,
			Model:       snap.EffectiveGeminiModel,
			VoiceName:   snap.EffectiveGeminiVoice,
		}
		if snap.GeminiCredentialSource != "unconfigured" {
			resolvedSnap := snap
			gcfg.CredentialLookup = func(ctx context.Context) (string, error) {
				return resolveVoiceGeminiCredential(ctx, s, resolvedSnap)
			}
		}
		return hubvoice.ProviderSelectionConfig{
			Mode:   hubvoice.ProviderModeGemini,
			Gemini: gcfg,
		}
	case hubvoice.ProviderModeOpenAI:
		ocfg := hubvoice.OpenAIProviderConfig{
			EndpointURL: snap.EffectiveOpenAIEndpoint,
			Model:       snap.EffectiveOpenAIModel,
			VoiceName:   snap.EffectiveOpenAIVoice,
		}
		if snap.OpenAICredentialSource != "unconfigured" {
			resolvedSnap := snap
			ocfg.CredentialLookup = func(ctx context.Context) (string, error) {
				return resolveVoiceOpenAICredential(ctx, s, resolvedSnap)
			}
		}
		return hubvoice.ProviderSelectionConfig{
			Mode:   hubvoice.ProviderModeOpenAI,
			OpenAI: ocfg,
		}
	case hubvoice.ProviderModeSimulator:
		return hubvoice.ProviderSelectionConfig{Mode: hubvoice.ProviderModeSimulator}
	default:
		return hubvoice.ProviderSelectionConfig{Mode: hubvoice.ProviderModeUnconfigured}
	}
}

func voiceContinuityStoreFromServer(s *Server) hubvoice.ContinuityStore {
	if s == nil {
		return nil
	}
	if cs, ok := s.store.(*entadapter.CompositeStore); ok && cs != nil {
		return cs.VoiceContinuity()
	}
	s.mu.RLock()
	client := s.entClient
	s.mu.RUnlock()
	if client != nil {
		return entadapter.NewVoiceContinuityStore(client)
	}
	return nil
}

func resolveHubVoiceConfig(s *Server, cfg *hubvoice.Config) hubvoice.Config {
	var out hubvoice.Config
	if cfg != nil {
		out = *cfg
	} else {
		out = hubvoice.DefaultConfig()
		out.ProviderConfig = func() hubvoice.ProviderSelectionConfig {
			return resolveLiveHubVoiceProvider(s)
		}
		out.ResolveEffectiveVoice = func(ctx context.Context, userID string, provider hubvoice.ProviderMode, model string) hubvoice.EffectiveVoiceResolution {
			return resolveSessionEffectiveVoice(ctx, s, userID, provider, model)
		}
	}
	if out.ContinuityStore == nil {
		out.ContinuityStore = voiceContinuityStoreFromServer(s)
	}
	if out.HubInstanceID == "" && s != nil {
		out.HubInstanceID = s.InstanceID()
	}
	return out
}

// checkAdminVoiceWriteOriginAndContentType enforces strict application/json
// Content-Type and same-origin Origin / Sec-Fetch-Site validation on
// state-changing /api/v1/admin/voice requests across all auth modes.
func checkAdminVoiceWriteOriginAndContentType(r *http.Request) (int, string, string) {
	mt, ok := requestMediaType(r)
	if !ok || mt != "application/json" {
		return http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json"
	}
	if requestIsCrossSite(r) {
		return http.StatusForbidden, ErrCodeForbidden, "Cross-site requests are not permitted"
	}
	origin := r.Header.Get("Origin")
	secFetchSite := r.Header.Get("Sec-Fetch-Site")
	if origin != "" {
		if !originMatchesHost(origin, r.Host) {
			return http.StatusForbidden, ErrCodeForbidden, "Cross-origin requests are not permitted"
		}
		return 0, "", ""
	}
	if secFetchSite != "" || authctx.IsCookieBridged(r.Context()) {
		return http.StatusForbidden, ErrCodeForbidden, "Same-origin Origin header is required"
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		return http.StatusForbidden, ErrCodeForbidden, "Same-origin Origin header is required"
	}
	return 0, "", ""
}

func resolveVoiceCredentialMeta(ctx context.Context, s *Server, snap hubvoice.EffectiveVoiceSnapshot, sectionRev int64) hubvoice.CredentialMeta {
	unconfigured := hubvoice.CredentialMeta{
		Source:     "unconfigured",
		Configured: false,
		Revision: hubvoice.CredentialRevision{
			SectionRevision:  sectionRev,
			CredentialSource: "unconfigured",
		},
	}
	if snap.EffectiveProvider == hubvoice.ProviderModeOpenAI {
		switch snap.OpenAICredentialSource {
		case "system_secret":
			key, ok := voiceSystemSecretKey(opsettings.VoiceProviderOpenAI)
			if !ok || s == nil {
				return unconfigured
			}
			if s.secretBackend != nil {
				meta, err := s.secretBackend.GetMeta(ctx, key, store.ScopeHub, s.hubID)
				if err != nil || meta == nil || meta.SecretType != store.SecretTypeInternal {
					return unconfigured
				}
				return hubvoice.CredentialMeta{
					Source:     "system_secret",
					Configured: true,
					Revision: hubvoice.CredentialRevision{
						SectionRevision:  sectionRev,
						CredentialSource: "system_secret",
						SecretID:         meta.ID,
						SecretVersion:    meta.Version,
						BackendVersion:   meta.BackendVersion,
					},
				}
			}
			if s.store != nil {
				sec, err := s.store.GetSecret(ctx, key, store.ScopeHub, s.hubID)
				if err != nil || sec == nil || sec.SecretType != store.SecretTypeInternal {
					return unconfigured
				}
				return hubvoice.CredentialMeta{
					Source:     "system_secret",
					Configured: true,
					Revision: hubvoice.CredentialRevision{
						SectionRevision:  sectionRev,
						CredentialSource: "system_secret",
						SecretID:         sec.ID,
						SecretVersion:    sec.Version,
					},
				}
			}
			return unconfigured
		case "environment":
			if !snap.OpenAICredentialConfigured {
				return unconfigured
			}
			return hubvoice.CredentialMeta{
				Source:     "environment",
				Configured: true,
				Revision: hubvoice.CredentialRevision{
					SectionRevision:  sectionRev,
					CredentialSource: "environment",
				},
			}
		default:
			return unconfigured
		}
	}
	switch snap.GeminiCredentialSource {
	case "system_secret":
		key, ok := voiceSystemSecretKey(opsettings.VoiceProviderGemini)
		if !ok || s == nil {
			return unconfigured
		}
		if s.secretBackend != nil {
			meta, err := s.secretBackend.GetMeta(ctx, key, store.ScopeHub, s.hubID)
			if err != nil || meta == nil || meta.SecretType != store.SecretTypeInternal {
				return unconfigured
			}
			return hubvoice.CredentialMeta{
				Source:     "system_secret",
				Configured: true,
				Revision: hubvoice.CredentialRevision{
					SectionRevision:  sectionRev,
					CredentialSource: "system_secret",
					SecretID:         meta.ID,
					SecretVersion:    meta.Version,
					BackendVersion:   meta.BackendVersion,
				},
			}
		}
		if s.store != nil {
			sec, err := s.store.GetSecret(ctx, key, store.ScopeHub, s.hubID)
			if err != nil || sec == nil || sec.SecretType != store.SecretTypeInternal {
				return unconfigured
			}
			return hubvoice.CredentialMeta{
				Source:     "system_secret",
				Configured: true,
				Revision: hubvoice.CredentialRevision{
					SectionRevision:  sectionRev,
					CredentialSource: "system_secret",
					SecretID:         sec.ID,
					SecretVersion:    sec.Version,
				},
			}
		}
		return unconfigured
	case "hub_secret":
		refName := snap.EffectiveCredentialRef
		if s == nil ||
			!opsettings.IsValidVoiceCredentialRefName(refName) ||
			isSystemOneReservedSecretKey(refName) ||
			isHubInfrastructureSecretKey(refName) {
			return unconfigured
		}
		if s.secretBackend != nil {
			meta, err := s.secretBackend.GetMeta(ctx, refName, store.ScopeHub, s.hubID)
			if err != nil || meta == nil || !isAllowedNamedSecretType(meta.SecretType) {
				return unconfigured
			}
			return hubvoice.CredentialMeta{
				Source:     "hub_secret",
				Configured: true,
				Revision: hubvoice.CredentialRevision{
					SectionRevision:  sectionRev,
					CredentialSource: "hub_secret",
					SecretID:         meta.ID,
					SecretVersion:    meta.Version,
					BackendVersion:   meta.BackendVersion,
				},
			}
		}
		if s.store != nil {
			sec, err := s.store.GetSecret(ctx, refName, store.ScopeHub, s.hubID)
			if err != nil || sec == nil || !isAllowedNamedSecretType(sec.SecretType) {
				return unconfigured
			}
			return hubvoice.CredentialMeta{
				Source:     "hub_secret",
				Configured: true,
				Revision: hubvoice.CredentialRevision{
					SectionRevision:  sectionRev,
					CredentialSource: "hub_secret",
					SecretID:         sec.ID,
					SecretVersion:    sec.Version,
				},
			}
		}
		return unconfigured
	case "environment":
		if !snap.CredentialConfigured {
			return unconfigured
		}
		return hubvoice.CredentialMeta{
			Source:     "environment",
			Configured: true,
			Revision: hubvoice.CredentialRevision{
				SectionRevision:  sectionRev,
				CredentialSource: "environment",
			},
		}
	default:
		return unconfigured
	}
}

func readUserVoicePreset(ctx context.Context, s *Server, userID, provider string) string {
	if s == nil || s.store == nil || userID == "" || provider == "" {
		return ""
	}
	u, err := s.store.GetUser(ctx, userID)
	if err != nil || u == nil || u.Preferences == nil {
		return ""
	}
	return u.Preferences.VoicePresets[provider]
}

func resolveSessionEffectiveVoice(
	ctx context.Context,
	s *Server,
	userID string,
	provider hubvoice.ProviderMode,
	model string,
) hubvoice.EffectiveVoiceResolution {
	stored, secRev, _ := (voiceAdminDeps{s}).ReadStoredSettings()
	snap := hubvoice.ResolveEffectiveVoiceSnapshot(
		ctx,
		stored,
		(voiceAdminDeps{s}).HasVoiceSystemSecret,
		(voiceAdminDeps{s}).HasHubCredentialRef,
	)
	targetSnap := snap
	targetSnap.EffectiveProvider = provider
	credMeta := resolveVoiceCredentialMeta(ctx, s, targetSnap, secRev)
	userVoice := readUserVoicePreset(ctx, s, userID, string(provider))

	var cachedVoices []hubvoice.PresetVoice
	var catalogKnown bool
	if cat := s.voiceCatalogArea(); cat != nil {
		cachedVoices, catalogKnown = cat.LookupCached(provider, model, credMeta)
	}
	return hubvoice.ResolveEffectiveVoice(string(provider), model, userVoice, snap.EffectiveVoiceFor(provider), cachedVoices, catalogKnown)
}

func initHubVoiceCatalog(s *Server) *hubvoice.VoiceCatalog {
	if s != nil && s.config.VoiceCatalog != nil {
		return s.config.VoiceCatalog
	}
	fetchers := map[hubvoice.ProviderMode]hubvoice.CatalogFetcher{}
	client, err := gemini.NewVoiceListClient(gemini.VoiceListClientConfig{
		CredentialLookup: func(ctx context.Context) (string, error) {
			sel := resolveLiveHubVoiceProvider(s)
			if sel.Mode != hubvoice.ProviderModeGemini || sel.Gemini.CredentialLookup == nil {
				return "", gemini.ErrMissingCredentials
			}
			return sel.Gemini.CredentialLookup(ctx)
		},
		Logger: (voiceDeps{s}).Logger(),
	})
	if err == nil && client != nil {
		fetchers[hubvoice.ProviderModeGemini] = &hubvoice.GeminiVoiceFetcher{Client: client}
	}
	return hubvoice.NewVoiceCatalog(hubvoice.VoiceCatalogConfig{
		Fetchers: fetchers,
	})
}

type voiceCatalogDeps struct {
	s *Server
}

var _ hubvoice.CatalogHandlerDeps = voiceCatalogDeps{}

func (d voiceCatalogDeps) Catalog() *hubvoice.VoiceCatalog {
	return d.s.voiceCatalogArea()
}

func (d voiceCatalogDeps) ReadEffectiveSnapshot(ctx context.Context) (hubvoice.EffectiveVoiceSnapshot, int64, bool) {
	stored, rev, hasOps := voiceAdminDeps(d).ReadStoredSettings()
	snap := hubvoice.ResolveEffectiveVoiceSnapshot(
		ctx,
		stored,
		voiceAdminDeps(d).HasVoiceSystemSecret,
		voiceAdminDeps(d).HasHubCredentialRef,
	)
	return snap, rev, hasOps
}

func (d voiceCatalogDeps) ResolveCredentialMeta(ctx context.Context, snap hubvoice.EffectiveVoiceSnapshot, sectionRev int64) hubvoice.CredentialMeta {
	return resolveVoiceCredentialMeta(ctx, d.s, snap, sectionRev)
}

func (d voiceCatalogDeps) ReadUserVoicePreset(ctx context.Context, userID string, provider string) string {
	return readUserVoicePreset(ctx, d.s, userID, provider)
}

func (d voiceCatalogDeps) CallerID(r *http.Request) string {
	if id := GetIdentityFromContext(r.Context()); !isNilIdentity(id) {
		return id.ID()
	}
	return ""
}

func (d voiceCatalogDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

func (d voiceCatalogDeps) CheckOrigin(r *http.Request) bool {
	return checkVoiceOrigin(r)
}

func (d voiceCatalogDeps) AdmitUserRequest(r *http.Request) hubvoice.AdmitResult {
	return voiceDeps(d).AdmitRequest(r)
}

func (d voiceCatalogDeps) RejectTestAdminWrite(w http.ResponseWriter, r *http.Request) bool {
	return voiceAdminDeps(d).RejectTestAdminWrite(w, r)
}

func (d voiceCatalogDeps) AuditCatalogRefresh(ctx context.Context, provider, model string) error {
	if d.s == nil || d.s.store == nil {
		return errors.New("no store for voice catalog refresh audit record")
	}
	rec := &store.MutationAuditRecord{
		MutationType:  hubvoice.AdminVoiceCatalogRefreshAuditMutation,
		TargetType:    gcpIAMAuditTarget,
		TargetID:      opsettings.VoiceSectionName,
		BeforeSummary: "",
		AfterSummary:  fmt.Sprintf("provider=%q,model=%q", provider, model),
		ExecutorKind:  gcpIAMSurfaceKind,
		ExecutorID:    hubvoice.AdminVoiceAuditSurface,
	}
	auditActorFromContext(ctx).ApplyActor(rec)
	if rec.ActorPrincipalKind == "" || rec.ActorPrincipalID == "" {
		return errors.New("recording voice catalog refresh: no actor")
	}
	rec.Timestamp = time.Now().UTC()
	if err := d.s.store.CreateMutationAudit(ctx, rec); err != nil {
		return fmt.Errorf("recording voice catalog refresh: %w", err)
	}
	return nil
}

type voiceAdminDeps struct {
	s *Server
}

var _ hubvoice.AdminSettingsDeps = voiceAdminDeps{}

func (d voiceAdminDeps) ReadStoredSettings() (opsettings.VoiceSettings, int64, bool) {
	if d.s == nil {
		return opsettings.DefaultVoiceSettings(), 0, false
	}
	ops := d.s.GetOperationalSettings()
	if ops == nil {
		return opsettings.DefaultVoiceSettings(), 0, false
	}
	return ops.Voice(), ops.SectionRevision(opsettings.VoiceSectionName), true
}

func (d voiceAdminDeps) UpdateStoredSettings(ctx context.Context, settings opsettings.VoiceSettings, expectedRev int64) (int64, error) {
	ops := d.s.GetOperationalSettings()
	if ops == nil {
		return 0, errors.New("operational settings unavailable")
	}
	doc, err := json.Marshal(settings)
	if err != nil {
		return 0, err
	}
	if errs := opsettings.Validate(opsettings.VoiceSectionName, doc); len(errs) > 0 {
		return 0, fmt.Errorf("invalid voice settings: %s", errs[0].Message)
	}
	updatedBy := ""
	if caller := GetUserIdentityFromContext(ctx); caller != nil {
		updatedBy = caller.Email()
	}
	return ops.Update(ctx, opsettings.VoiceSectionName, doc, updatedBy, expectedRev, "managed")
}

func (d voiceAdminDeps) HasVoiceSystemSecret(ctx context.Context, provider string) bool {
	return hasVoiceSystemSecret(ctx, d.s, provider)
}

func (d voiceAdminDeps) SetVoiceSystemSecret(ctx context.Context, provider, value string) error {
	userID := ""
	if caller := GetUserIdentityFromContext(ctx); caller != nil {
		userID = caller.ID()
	}
	return setVoiceSystemSecret(ctx, d.s, provider, value, userID)
}

func (d voiceAdminDeps) DeleteVoiceSystemSecret(ctx context.Context, provider string) error {
	return deleteVoiceSystemSecret(ctx, d.s, provider)
}

func (d voiceAdminDeps) HasHubCredentialRef(ctx context.Context, refName string) bool {
	if d.s == nil ||
		!opsettings.IsValidVoiceCredentialRefName(refName) ||
		isHubInfrastructureSecretKey(refName) ||
		isSystemOneReservedSecretKey(refName) {
		return false
	}
	if d.s.secretBackend != nil {
		meta, err := d.s.secretBackend.GetMeta(ctx, refName, store.ScopeHub, d.s.hubID)
		return err == nil && meta != nil && isAllowedNamedSecretType(meta.SecretType)
	}
	if d.s.store != nil {
		sec, err := d.s.store.GetSecret(ctx, refName, store.ScopeHub, d.s.hubID)
		return err == nil && sec != nil && isAllowedNamedSecretType(sec.SecretType)
	}
	return false
}

func (d voiceAdminDeps) AuditVoiceSettingsChange(ctx context.Context, mutation string, beforeSummary, afterSummary string) error {
	if d.s == nil || d.s.store == nil {
		return errors.New("no store for voice settings audit record")
	}
	rec := &store.MutationAuditRecord{
		MutationType:  mutation,
		TargetType:    gcpIAMAuditTarget,
		TargetID:      opsettings.VoiceSectionName,
		BeforeSummary: beforeSummary,
		AfterSummary:  afterSummary,
		ExecutorKind:  gcpIAMSurfaceKind,
		ExecutorID:    hubvoice.AdminVoiceAuditSurface,
	}
	auditActorFromContext(ctx).ApplyActor(rec)
	if rec.ActorPrincipalKind == "" || rec.ActorPrincipalID == "" {
		return errors.New("recording voice settings change: no actor")
	}
	rec.Timestamp = time.Now().UTC()
	if err := d.s.store.CreateMutationAudit(ctx, rec); err != nil {
		return fmt.Errorf("recording voice settings change: %w", err)
	}
	return nil
}

func (d voiceAdminDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

func (d voiceAdminDeps) OnConfigChanged(wsCode int, errCode, errMsg string) {
	onVoiceConfigChanged(d.s, wsCode, errCode, errMsg)
}

func (d voiceAdminDeps) RejectTestAdminWrite(w http.ResponseWriter, r *http.Request) bool {
	return d.s.rejectTestAdminSettingsWrite(w, r, []string{opsettings.VoiceSectionName}, nil)
}

func (d voiceAdminDeps) ValidateWriteOriginAndContentType(r *http.Request) (int, string, string) {
	return checkAdminVoiceWriteOriginAndContentType(r)
}

// RegisterVoiceConfigChangedHook registers a callback invoked whenever Hub
// voice configuration or credentials change (locally or via OperationalSettings
// propagation) or hub.voice_mode is disabled.
func RegisterVoiceConfigChangedHook(s *Server, fn func()) {
	if s == nil || fn == nil {
		return
	}
	s.voiceConfigChangedMu.Lock()
	s.voiceConfigChangedHooks = append(s.voiceConfigChangedHooks, fn)
	s.voiceConfigChangedMu.Unlock()
}

func onVoiceConfigChanged(s *Server, wsCode int, errCode, errMsg string) {
	if s == nil {
		return
	}
	s.invalidateVoiceCatalog()
	if s.voiceHandler != nil {
		s.voiceHandler.CloseAndEvictAll(wsCode, errCode, errMsg)
	}
	s.voiceConfigChangedMu.RLock()
	hooks := make([]func(), len(s.voiceConfigChangedHooks))
	copy(hooks, s.voiceConfigChangedHooks)
	s.voiceConfigChangedMu.RUnlock()
	for _, hook := range hooks {
		hook()
	}
}

func (s *Server) ensureVoiceInitialized() {
	s.voiceOnce.Do(func() {
		if s.voiceHandler == nil {
			s.voiceHandler = hubvoice.NewHandler(voiceDeps{s}, resolveHubVoiceConfig(s, s.config.VoiceConfig))
		}
	})
}

func (s *Server) voiceArea() *hubvoice.Handler {
	s.ensureVoiceInitialized()
	return s.voiceHandler
}

func (s *Server) handleVoiceWS(w http.ResponseWriter, r *http.Request) {
	s.voiceArea().ServeHTTP(w, r)
}

func (s *Server) handleAdminVoice(w http.ResponseWriter, r *http.Request) {
	hubvoice.NewAdminSettingsHandler(voiceAdminDeps{s}).ServeHTTP(w, r)
}

func (s *Server) voiceCatalogArea() *hubvoice.VoiceCatalog {
	s.voiceCatalogOnce.Do(func() {
		if s.voiceCatalog == nil {
			s.voiceCatalog = initHubVoiceCatalog(s)
		}
	})
	return s.voiceCatalog
}

func (s *Server) invalidateVoiceCatalog() {
	if s == nil {
		return
	}
	s.voiceCatalogArea().InvalidateAll()
}

func (s *Server) handleAdminVoiceCatalog(w http.ResponseWriter, r *http.Request) {
	hubvoice.NewCatalogHandler(voiceCatalogDeps{s}).HandleAdminList(w, r)
}

func (s *Server) handleAdminVoiceCatalogRefresh(w http.ResponseWriter, r *http.Request) {
	hubvoice.NewCatalogHandler(voiceCatalogDeps{s}).HandleAdminRefresh(w, r)
}

func (s *Server) handleUserVoiceCatalog(w http.ResponseWriter, r *http.Request) {
	hubvoice.NewCatalogHandler(voiceCatalogDeps{s}).HandleUserList(w, r)
}

func (s *Server) closeVoiceSessions(wsCode int, errCode, errMsg string) {
	onVoiceConfigChanged(s, wsCode, errCode, errMsg)
}
