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
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
)

// voiceDeps implements hubvoice.Deps as a live view over *Server.
type voiceDeps struct {
	s *Server
}

var _ hubvoice.Deps = voiceDeps{}

func (d voiceDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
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

func (d voiceDeps) DispatchDelegate(ctx context.Context, snap hubvoice.AuthSnapshot, req voiceproto.DispatchRequest) (voiceproto.DispatchReceipt, error) {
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
	resolved, err := d.s.delegateArea().ResolveAuthorizedTarget(ctx, caller, req.TargetHint, req.ProjectHint)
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
				default:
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
	return &hubvoice.ResolvedReply{
		ReplyID:       rep.ID,
		DelegateID:    rep.DelegateID,
		SenderAgentID: rep.SenderAgentID,
		Incoming: voiceproto.IncomingReply{
			MessageID: rep.MessageID,
			Sender:    senderLabel,
			Project:   projectLabel,
			Summary:   msg.Msg,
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
		if err := d.s.store.AckDelegateReply(ctx, rep.ID, now); err != nil {
			return err
		}
		delegateDeps{d.s}.RecordAudit(ctx, snap.UserID, del.ID, "delegate.replies.ack", "delegate_pending_reply", rep.ID, map[string]any{
			"state":      store.DelegateReplyStateAcknowledged,
			"message_id": rep.MessageID,
			"detail":     detail,
		})
	}
	return nil
}

func resolveHubVoiceConfig(cfg *hubvoice.Config) hubvoice.Config {
	if cfg != nil {
		return *cfg
	}
	out := hubvoice.DefaultConfig()
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("SCION_HUB_VOICE_PROVIDER")))
	switch mode {
	case string(hubvoice.ProviderModeGemini):
		out.ProviderMode = hubvoice.ProviderModeGemini
		out.Gemini = hubvoice.GeminiProviderConfig{
			EndpointURL:      strings.TrimSpace(os.Getenv("SCION_HUB_VOICE_GEMINI_ENDPOINT")),
			Model:            strings.TrimSpace(os.Getenv("SCION_HUB_VOICE_GEMINI_MODEL")),
			CredentialLookup: gemini.EnvCredentialLookup(gemini.DefaultCredentialEnvVar),
		}
	case string(hubvoice.ProviderModeSimulator):
		out.ProviderMode = hubvoice.ProviderModeSimulator
	default:
		out.ProviderMode = hubvoice.ProviderModeUnconfigured
	}
	return out
}

func (s *Server) ensureVoiceInitialized() {
	s.voiceOnce.Do(func() {
		if s.voiceHandler == nil {
			s.voiceHandler = hubvoice.NewHandler(voiceDeps{s}, resolveHubVoiceConfig(s.config.VoiceConfig))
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
