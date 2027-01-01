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
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	hubdelegate "github.com/GoogleCloudPlatform/scion/pkg/hub/delegate"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/sourceref"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/voicememory"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/gemini"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/openai"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
)

// voiceDeps implements hubvoice.Deps as a live view over *Server.
type voiceDeps struct {
	s *Server
}

var (
	_ hubvoice.Deps       = voiceDeps{}
	_ hubvoice.MemoryDeps = voiceDeps{}
	_ hubvoice.InboxDeps  = voiceDeps{}
)

func (d voiceDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

// AutoTurnsEnabled reports whether the Hub may grant the auto_turns session
// capability: governed by hub.voice_mode (ptone/scion#12668).
func (d voiceDeps) AutoTurnsEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

// RecallEnabled reports whether verified reply recall may be offered: governed
// by hub.voice_mode (ptone/scion#12668).
func (d voiceDeps) RecallEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

// ReplyRendererEnabled reports whether optional single-reply summary rendering
// and reply_renderer_v1 may be offered: governed by hub.voice_mode
// (ptone/scion#12668).
func (d voiceDeps) ReplyRendererEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

// ReadRecall forwards a read-only recall query to the delegate area after the
// same live standing recheck sends use.
func (d voiceDeps) ReadRecall(ctx context.Context, snap hubvoice.AuthSnapshot, q recall.Query) (recall.Facts, error) {
	if isInboxQuery(q) {
		return d.readInbox(ctx, snap, q)
	}
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil || d.RecheckStanding(ctx, snap) != hubvoice.StandingAllowed {
		return recall.Facts{}, hubdelegate.ErrForbidden
	}
	return d.s.delegateArea().ReadRecall(ctx, caller, q)
}

// isInboxQuery reports whether q asks for the Inbox. Such a query is routed
// before the personal-delegate seam (it needs no delegate row);
// any other query that merely contains an inbox request is
// refused by the delegate area, never silently split.
func isInboxQuery(q recall.Query) bool {
	for _, fr := range q.Requests {
		if fr.Kind == recall.KindInbox {
			return true
		}
	}
	return false
}

// InboxReadAllowed is the single per-read Inbox predicate, called by the read
// and by the pre-playback access check: live standing (hub.voice_mode, token
// expiry, active human account, session generation), a human identity of
// exactly the dev or interactive type, a recorded credential kind that matches
// it, and web.inbox_dashboard. A zero or mismatched credential kind denies; it
// is never derived from the identity.
func (d voiceDeps) InboxReadAllowed(ctx context.Context, snap hubvoice.AuthSnapshot) bool {
	if d.RecheckStanding(ctx, snap) != hubvoice.StandingAllowed {
		return false
	}
	switch snap.Identity.(type) {
	case *DevUser:
		if snap.CredentialKind != hubvoice.CredentialKindDev {
			return false
		}
	case *AuthenticatedUser:
		if snap.CredentialKind != hubvoice.CredentialKindInteractive {
			return false
		}
	default:
		return false
	}
	if id, ok := snap.Identity.(principal.Identity); !ok || isDelegatedAgentIdentity(id) {
		return false
	}
	return d.s.experimentEnabled(experiments.InboxDashboard)
}

// readInbox answers a solo inbox query as the human caller only. Any failed
// term of InboxReadAllowed is the fixed unavailable-here result with no counts
// and no source detail.
func (d voiceDeps) readInbox(ctx context.Context, snap hubvoice.AuthSnapshot, q recall.Query) (recall.Facts, error) {
	if len(q.Requests) != 1 || q.Requests[0].Kind != recall.KindInbox || q.ValidateForKinds(recall.CanonicalKinds()) != nil {
		return recall.Facts{}, hubdelegate.ErrInvalidSendInput
	}
	now := time.Now().UTC()
	denied := recall.Facts{Status: recall.StatusUnavailable, Reason: "unavailable_here", AsOf: now}
	if !d.InboxReadAllowed(ctx, snap) {
		return denied, nil
	}
	user, ok := snap.Identity.(UserIdentity)
	if !ok {
		return denied, nil
	}
	ictx := voiceInboxContext(ctx, snap)
	// The Inbox classifies the credential from the context; it must read as an
	// interactive session or dev credential, never a token.
	if cls, _ := inboxCredentialOf(ictx); cls != inboxCredentialSession {
		return denied, nil
	}
	summary := recall.ProjectInbox(buildVoiceInboxRaw(ictx, d.s, inboxViewer{userID: user.ID(), user: user}))
	return recall.Facts{Status: recall.StatusOK, AsOf: now, Inbox: &summary}, nil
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
				UserID:         u.ID(),
				Identity:       u,
				IsDevUser:      true,
				CredentialKind: voiceCredentialKind(ctx, identity),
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
				CredentialKind:       voiceCredentialKind(ctx, identity),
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

// voiceCredentialKind records the kind of the credential that authenticated the
// upgrade, only when the authentication middleware recorded one and it pairs
// with the identity type (*DevUser with dev, *AuthenticatedUser with
// interactive). It never falls back to deriving a kind from the identity: an
// unrecorded or mismatched credential leaves the zero value, which denies the
// Inbox read (legacy voice behavior is unchanged).
func voiceCredentialKind(ctx context.Context, identity Identity) hubvoice.CredentialKind {
	kind := GetCredentialContextFromContext(ctx).Kind
	switch identity.(type) {
	case *DevUser:
		if kind == CredentialKindDev {
			return hubvoice.CredentialKindDev
		}
	case *AuthenticatedUser:
		if kind == CredentialKindInteractive {
			return hubvoice.CredentialKindInteractive
		}
	}
	return ""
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
		if strings.TrimSpace(req.PinnedFingerprint) == "" {
			resolved, err = d.s.delegateArea().LookupAuthorizedAgent(ctx, caller, req.PinnedAgentID)
		} else {
			resolved, err = d.s.delegateArea().VerifyPinnedTarget(ctx, caller, req.PinnedAgentID, req.PinnedFingerprint)
		}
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
	if resolved.StaleDestination {
		return voiceproto.DispatchReceipt{
			RequestID: req.RequestID,
			Outcome:   voiceproto.ToolOutcomeDenied,
			Recipient: req.TargetHint,
			Project:   req.ProjectHint,
			Reason:    "pinned destination changed; confirmation required",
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
		case errors.Is(sendErr, hubdelegate.ErrRateLimited):
			return voiceproto.DispatchReceipt{
				RequestID: req.RequestID,
				Outcome:   voiceproto.ToolOutcomeDenied,
				Recipient: target.Agent.Slug,
				Project:   target.ProjectSlug,
				Reason:    "delegate send rate limited",
			}, nil
		case errors.Is(sendErr, hubdelegate.ErrForbidden),
			errors.Is(sendErr, hubdelegate.ErrExperimentDisabled),
			errors.Is(sendErr, hubdelegate.ErrUnauthorized),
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
				Reason:    "delivery unconfirmed",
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
			Reason:    "delivery unconfirmed",
		}
	}
}

func (d voiceDeps) SubscribeMemoryInvalidations(ownerUserID string) (<-chan hubvoice.MemoryWake, func()) {
	if d.s == nil || d.s.events == nil || ownerUserID == "" {
		return nil, func() {}
	}
	subject := "user." + ownerUserID + ".voice.memory"
	rawCh, unsub := d.s.events.Subscribe(subject)
	out := make(chan hubvoice.MemoryWake, 16)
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
				var memEvt VoiceMemoryEvent
				if err := json.Unmarshal(evt.Data, &memEvt); err != nil || memEvt.UserID != ownerUserID {
					continue
				}
				select {
				case out <- hubvoice.MemoryWake{
					OwnerUserID:   memEvt.UserID,
					MemoryVersion: memEvt.MemoryVersion,
					Reason:        memEvt.Reason,
				}:
				case <-done:
					return
				}
			}
		}
	}()
	var unsubOnce sync.Once
	return out, func() {
		unsubOnce.Do(func() {
			close(done)
			unsub()
		})
	}
}

func (d voiceDeps) MemoryExperimentEnabled() bool {
	return voiceMemoryDeps(d).MemoryExperimentEnabled()
}

func (d voiceDeps) MemoryStore() hubvoice.MemoryStore {
	return voiceMemoryDeps(d).Store()
}

func (d voiceDeps) CheckMemoryProjectRead(ctx context.Context, snap hubvoice.AuthSnapshot, projectID string) (bool, string) {
	if d.s == nil || d.s.store == nil || d.s.authzService == nil {
		return false, ""
	}
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil {
		return false, ""
	}
	proj, err := d.s.store.GetProject(ctx, projectID)
	if err != nil || proj == nil {
		return false, ""
	}
	if !d.s.authzService.CheckAccess(ctx, caller, projectResource(proj), ActionRead).Allowed {
		return false, ""
	}
	label := proj.Name
	if label == "" {
		label = proj.Slug
	}
	return true, label
}

func (d voiceDeps) CheckMemoryAgentRead(ctx context.Context, snap hubvoice.AuthSnapshot, agentID string) (bool, string) {
	if d.s == nil || d.s.store == nil || d.s.authzService == nil {
		return false, ""
	}
	caller, ok := snap.Identity.(principal.Identity)
	if !ok || caller == nil {
		return false, ""
	}
	ag, err := d.s.store.GetAgent(ctx, agentID)
	if err != nil || ag == nil || !ag.DeletedAt.IsZero() {
		return false, ""
	}
	svc := d.s.authorizeSvc()
	if allowed, _ := svc.AuthorizeUserToAgent(ctx, caller, ag); !allowed {
		return false, ""
	}
	if !d.s.authzService.CheckAccess(ctx, caller, agentResource(ag), ActionRead).Allowed {
		return false, ""
	}
	label := ag.Name
	if label == "" {
		label = ag.Slug
	}
	return true, label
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
	var unsubOnce sync.Once
	return out, func() {
		unsubOnce.Do(func() {
			close(done)
			unsub()
		})
	}
}

func (d voiceDeps) SubscribeReplyStateChanges(ownerUserID string) (<-chan hubvoice.ReplyStateChanged, func()) {
	if d.s == nil || d.s.events == nil || ownerUserID == "" {
		return nil, func() {}
	}
	subject := "user." + ownerUserID + ".delegate.reply_state"
	rawCh, unsub := d.s.events.Subscribe(subject)
	out := make(chan hubvoice.ReplyStateChanged, 32)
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
				var stateEvt hubdelegate.ReplyStateChangedEvent
				if err := json.Unmarshal(evt.Data, &stateEvt); err != nil || stateEvt.Kind == "" {
					continue
				}
				select {
				case out <- hubvoice.ReplyStateChanged{
					DelegateID:              stateEvt.DelegateID,
					Revision:                stateEvt.Revision,
					Kind:                    stateEvt.Kind,
					DismissedMessageIDs:     stateEvt.DismissedMessageIDs,
					CompletedMessageIDs:     stateEvt.CompletedMessageIDs,
					ClearedPlayedMessageIDs: stateEvt.ClearedPlayedMessageIDs,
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
		parentQuestion   string
	)
	if parentView, pLabel, pQuestion, parentOK := d.s.delegateArea().ResolveAuthorizedParentWithLabelAndQuestion(ctx, del, senderAgent, rep, msg, nil); parentOK && parentView != nil {
		replyToMessageID = parentView.MessageID
		parentVerified = true
		parentLabel = pLabel
		parentQuestion = pQuestion
	}
	projectID := rep.ProjectID
	if projectID == "" {
		projectID = senderAgent.ProjectID
	}
	sourceKey := ""
	if msg.ID != "" {
		sourceKey = hubvoice.ProactiveSourceKeyMessagePrefix + msg.ID
	}
	var sourceRef *voiceproto.SourceRefView
	if srcView, srcOK := resolveAuthorizedSourceRef(ctx, d.s, caller, msg); srcOK && srcView != nil {
		sourceRef = toVoiceProtoSourceRef(srcView)
	}
	// Production has no persisted per-message sensitivity classification on
	// store.Message yet (producer dependency: ptone/scion#12725). Linkage and
	// identity alone do not establish a sensitivity decision, so leave
	// SensitivityChecked false until a trusted sensitivity source or approved
	// linked-reply policy provides one — keeping unknown-sensitivity replies
	// ineligible for external grouped rendering while preserving original cards.
	return &hubvoice.ResolvedReply{
		ReplyID:       rep.ID,
		DelegateID:    rep.DelegateID,
		SenderAgentID: rep.SenderAgentID,
		Incoming: voiceproto.IncomingReply{
			MessageID:          rep.MessageID,
			SourceKey:          sourceKey,
			ReplyToMessageID:   replyToMessageID,
			ParentQuestion:     parentQuestion,
			Sender:             senderLabel,
			Project:            projectLabel,
			Summary:            msg.Msg,
			SourceRef:          sourceRef,
			SenderAgentID:      rep.SenderAgentID,
			ProjectID:          projectID,
			ParentVerified:     parentVerified,
			ParentLabel:        parentLabel,
			Sensitive:          false,
			SensitivityChecked: false,
			CreatedAt:          rep.CreatedAt,
			Recapped:           rep.RecappedAt != nil,
			RecapOutcome:       rep.RecapOutcome,
			Revision:           del.ReplyStateRevision,
			CreatedRevision:    rep.CreatedRevision,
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
		ackRes, err := d.s.store.AckDelegateReplyWithResult(ctx, rep.ID, now, reason)
		if err != nil {
			return err
		}
		delegateDeps(d).RecordAudit(ctx, snap.UserID, del.ID, "delegate.replies.ack", "delegate_pending_reply", rep.ID, map[string]any{
			"state":      ackRes.State,
			"message_id": ackRes.MessageID,
			"detail":     detail,
			"outcome":    string(ackRes.Outcome),
			"revision":   ackRes.Revision,
		})
		if ackRes.Mutated {
			switch ackRes.Outcome {
			case store.DelegateReplyAckOutcomeDismissed:
				delegateDeps(d).PublishReplyStateChanged(snap.UserID, hubdelegate.ReplyStateChangedEvent{
					DelegateID:          del.ID,
					Revision:            ackRes.Revision,
					Kind:                hubdelegate.ReplyStateChangeDismissed,
					DismissedMessageIDs: []string{ackRes.MessageID},
				})
			case store.DelegateReplyAckOutcomeCompleted:
				delegateDeps(d).PublishReplyStateChanged(snap.UserID, hubdelegate.ReplyStateChangedEvent{
					DelegateID:          del.ID,
					Revision:            ackRes.Revision,
					Kind:                hubdelegate.ReplyStateChangeCompleted,
					CompletedMessageIDs: []string{ackRes.MessageID},
				})
			}
		}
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
	voiceReservedSecretPrefix            = "voice.provider."
	voiceSanitizedSecretPrefix           = "voice-provider-"
	voiceGeminiAPIKeySecret              = "voice.provider.gemini.api_key"
	voiceOpenAIAPIKeySecret              = "voice.provider.openai.api_key"
	voiceReplyRendererGeminiAPIKeySecret = "voice.provider.reply_renderer.gemini.api_key"
	voiceReplyRendererOpenAIAPIKeySecret = "voice.provider.reply_renderer.openai.api_key"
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

func voiceReplyRendererSystemSecretKey(provider string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case opsettings.VoiceProviderGemini:
		return voiceReplyRendererGeminiAPIKeySecret, true
	case opsettings.VoiceProviderOpenAI:
		return voiceReplyRendererOpenAIAPIKeySecret, true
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

// resolveHubVoiceInternalSecret loads a Hub-scoped SecretTypeInternal voice
// secret by exact key. Unexported: only Hub-internal voice session/discovery
// and reply-renderer code may call it. Fails closed on any secret-type mismatch
// or backend error.
func resolveHubVoiceInternalSecret(ctx context.Context, s *Server, key string, missingErr error) (string, error) {
	if s == nil || key == "" {
		return "", missingErr
	}
	if s.secretBackend != nil {
		meta, err := s.secretBackend.GetMeta(ctx, key, store.ScopeHub, s.hubID)
		if err != nil || meta == nil || meta.SecretType != store.SecretTypeInternal {
			return "", missingErr
		}
		sv, err := s.secretBackend.Get(ctx, key, store.ScopeHub, s.hubID)
		if err != nil || sv == nil || sv.SecretType != store.SecretTypeInternal {
			return "", missingErr
		}
		val, err := hubvoice.ValidateVoiceProviderSecret(sv.Value)
		if err != nil {
			return "", missingErr
		}
		return val, nil
	}
	if s.store == nil {
		return "", missingErr
	}
	sec, err := s.store.GetSecret(ctx, key, store.ScopeHub, s.hubID)
	if err != nil || sec == nil || sec.SecretType != store.SecretTypeInternal {
		return "", missingErr
	}
	val, err := s.openHubSecret(ctx, sec.EncryptedValue)
	if err != nil {
		return "", missingErr
	}
	val, err = hubvoice.ValidateVoiceProviderSecret(val)
	if err != nil {
		return "", missingErr
	}
	return val, nil
}

// resolveVoiceSystemSecret loads the Hub-scoped SecretTypeInternal API key for
// a voice provider. Unexported: only Hub-internal voice session/discovery code
// may call it. Fails closed on any secret-type mismatch or backend error.
func resolveVoiceSystemSecret(ctx context.Context, s *Server, provider string) (string, error) {
	key, ok := voiceSystemSecretKey(provider)
	if !ok {
		return "", gemini.ErrMissingCredentials
	}
	return resolveHubVoiceInternalSecret(ctx, s, key, gemini.ErrMissingCredentials)
}

func deleteVoiceSystemSecret(ctx context.Context, s *Server, provider string) error {
	key, ok := voiceSystemSecretKey(provider)
	if !ok || s == nil {
		return errors.New("unsupported voice provider")
	}
	return deleteHubVoiceInternalSecret(ctx, s, key, provider)
}

func setVoiceReplyRendererSystemSecret(ctx context.Context, s *Server, provider, value, userID string) error {
	key, ok := voiceReplyRendererSystemSecretKey(provider)
	if !ok || s == nil {
		return errors.New("unsupported reply renderer provider")
	}
	trimmed, err := hubvoice.ValidateVoiceProviderSecret(value)
	if err != nil {
		return err
	}
	if err := s.setHubSecret(ctx, key, trimmed, "Hub-managed Voice Mode reply-renderer API key", userID); err != nil {
		slog.Error("failed to store voice reply-renderer system secret",
			"provider", provider,
			"action", "set",
			"error", redactVoiceSecret(err.Error(), trimmed),
		)
		return errors.New("failed to store voice reply-renderer secret")
	}
	return nil
}

func hasVoiceReplyRendererSystemSecret(ctx context.Context, s *Server, provider string) bool {
	key, ok := voiceReplyRendererSystemSecretKey(provider)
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

// resolveVoiceReplyRendererSystemSecret loads the dedicated Hub-scoped
// SecretTypeInternal API key for the text-only reply renderer. Never falls
// back to Realtime voice secrets or generic env keys.
func resolveVoiceReplyRendererSystemSecret(ctx context.Context, s *Server, provider string) (string, error) {
	key, ok := voiceReplyRendererSystemSecretKey(provider)
	if !ok {
		return "", replyrender.ErrMissingCredentials
	}
	return resolveHubVoiceInternalSecret(ctx, s, key, replyrender.ErrMissingCredentials)
}

func deleteVoiceReplyRendererSystemSecret(ctx context.Context, s *Server, provider string) error {
	key, ok := voiceReplyRendererSystemSecretKey(provider)
	if !ok || s == nil {
		return errors.New("unsupported reply renderer provider")
	}
	return deleteHubVoiceInternalSecret(ctx, s, key, provider)
}

func deleteHubVoiceInternalSecret(ctx context.Context, s *Server, key, provider string) error {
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
			EndpointURL:             snap.EffectiveGeminiEndpoint,
			Model:                   snap.EffectiveGeminiModel,
			VoiceName:               snap.EffectiveGeminiVoice,
			AllowInsecureLoopbackWS: s != nil && s.devLocalAuthority.Load() && snap.GeminiEndpointSource == "environment" && isDevLoopbackWS(snap.EffectiveGeminiEndpoint),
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
			EndpointURL:             snap.EffectiveOpenAIEndpoint,
			Model:                   snap.EffectiveOpenAIModel,
			VoiceName:               snap.EffectiveOpenAIVoice,
			AllowInsecureLoopbackWS: s != nil && s.devLocalAuthority.Load() && snap.OpenAIEndpointSource == "environment" && isDevLoopbackWS(snap.EffectiveOpenAIEndpoint),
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

// isDevLoopbackWS returns true strictly for plain ws:// loopback URLs
// (127.0.0.1 or ::1). Used only when --dev-auth is active and the endpoint
// came from a deploy-time environment variable so offline HA tests can target
// loopback provider mocks without ever weakening production TLS/SSRF checks.
func isDevLoopbackWS(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "ws" {
		return false
	}
	host := u.Hostname()
	return host == "127.0.0.1" || host == "::1"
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

func resolveLiveHubReplyRendererConfig(s *Server) hubvoice.ReplyRendererConfig {
	var stored opsettings.VoiceSettings
	if s != nil {
		if ops := s.GetOperationalSettings(); ops != nil {
			stored = ops.Voice()
		}
	}
	snap := hubvoice.ResolveEffectiveReplyRendererSnapshot(
		context.Background(),
		stored,
		func(ctx context.Context, provider string) bool {
			return hasVoiceReplyRendererSystemSecret(ctx, s, provider)
		},
	)
	cfg := hubvoice.ReplyRendererConfig{
		Provider:       snap.EffectiveProvider,
		BudgetTokens:   hubvoice.DefaultHubReplyRendererBudgetTokens,
		BudgetMicroUSD: hubvoice.DefaultHubReplyRendererBudgetMicroUSD,
		Gemini: hubvoice.ReplyRendererProviderConfig{
			Model:        snap.EffectiveGeminiModel,
			EndpointBase: snap.EffectiveGeminiEndpoint,
		},
		OpenAI: hubvoice.ReplyRendererProviderConfig{
			Model:        snap.EffectiveOpenAIModel,
			EndpointBase: snap.EffectiveOpenAIEndpoint,
		},
	}
	switch snap.GeminiCredentialSource {
	case "system_secret":
		cfg.Gemini.CredentialLookup = func(ctx context.Context) (string, error) {
			return resolveVoiceReplyRendererSystemSecret(ctx, s, opsettings.VoiceProviderGemini)
		}
	case "environment":
		cfg.Gemini.CredentialLookup = func(context.Context) (string, error) {
			v := strings.TrimSpace(os.Getenv(hubvoice.EnvReplyRendererGeminiAPIKey))
			if v == "" {
				return "", replyrender.ErrMissingCredentials
			}
			return v, nil
		}
	}
	switch snap.OpenAICredentialSource {
	case "system_secret":
		cfg.OpenAI.CredentialLookup = func(ctx context.Context) (string, error) {
			return resolveVoiceReplyRendererSystemSecret(ctx, s, opsettings.VoiceProviderOpenAI)
		}
	case "environment":
		cfg.OpenAI.CredentialLookup = func(context.Context) (string, error) {
			v := strings.TrimSpace(os.Getenv(hubvoice.EnvReplyRendererOpenAIAPIKey))
			if v == "" {
				return "", replyrender.ErrMissingCredentials
			}
			return v, nil
		}
	}
	return cfg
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
	if out.SpokenConfirm == nil && s != nil {
		// Speech sends always go through spoken confirmation; the authority
		// reads the effective mode and both revisions from the live store.
		out.SpokenConfirm = &voiceproto.SpokenConfirmConfig{
			Authority: hubvoice.StoreAuthority{Source: func() store.Store { return s.store }},
		}
	}
	if out.HubInstanceID == "" && s != nil {
		out.HubInstanceID = s.InstanceID()
	}
	if out.ReplyRendererConfig == nil {
		out.ReplyRendererConfig = func() hubvoice.ReplyRendererConfig {
			return resolveLiveHubReplyRendererConfig(s)
		}
	}
	if out.ResolveEffectiveVoice == nil {
		out.ResolveEffectiveVoice = func(ctx context.Context, userID string, provider hubvoice.ProviderMode, model string) hubvoice.EffectiveVoiceResolution {
			return resolveSessionEffectiveVoice(ctx, s, userID, provider, model)
		}
	}
	if out.PublishContinuityHint == nil && s != nil {
		out.PublishContinuityHint = func(ownerUserID string, hint hubvoice.ContinuityHint) {
			publishVoiceContinuityHint(s, ownerUserID, hint)
		}
	}
	if out.SubscribeContinuityHints == nil && s != nil {
		out.SubscribeContinuityHints = func(ownerUserID string) (<-chan hubvoice.ContinuityHint, func()) {
			return subscribeVoiceContinuityHints(s, ownerUserID)
		}
	}
	if out.ProactiveStore == nil && s != nil {
		out.ProactiveStore = proactiveStoreFrom(s.store)
	}
	if out.ProactiveUpdatesEnabled == nil && s != nil {
		out.ProactiveUpdatesEnabled = func() bool {
			return proactiveSpeechExperimentEnabled(s)
		}
	}
	if out.VerifyProactiveSourceAccess == nil && s != nil {
		out.VerifyProactiveSourceAccess = func(ctx context.Context, snap hubvoice.AuthSnapshot, u *store.VoiceProactiveUpdate) (hubvoice.SourceAccessResult, error) {
			return voiceProactiveDeps{s}.VerifyUpdateSourceAccess(ctx, snap, u)
		}
	}
	if out.SubscribeProactiveWakes == nil && s != nil {
		out.SubscribeProactiveWakes = func(ownerUserID string) (<-chan hubvoice.ProactiveWakeEvent, func()) {
			return subscribeVoiceProactiveWakes(s, ownerUserID)
		}
	}
	if out.PublishProactiveWake == nil && s != nil {
		out.PublishProactiveWake = func(ctx context.Context, ownerUserID string, evt hubvoice.ProactiveWakeEvent) {
			voiceProactiveDeps{s}.PublishWake(ctx, ownerUserID, evt)
		}
	}
	return out
}

func publishVoiceContinuityHint(s *Server, ownerUserID string, hint hubvoice.ContinuityHint) {
	if s == nil || s.events == nil || ownerUserID == "" {
		return
	}
	s.events.PublishRaw("user."+ownerUserID+".voice.continuity", hint)
}

func subscribeVoiceContinuityHints(s *Server, ownerUserID string) (<-chan hubvoice.ContinuityHint, func()) {
	if s == nil || s.events == nil || ownerUserID == "" {
		return nil, func() {}
	}
	subject := "user." + ownerUserID + ".voice.continuity"
	rawCh, unsub := s.events.Subscribe(subject)
	out := make(chan hubvoice.ContinuityHint, 32)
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
				var hint hubvoice.ContinuityHint
				if err := json.Unmarshal(evt.Data, &hint); err != nil || hint.Kind == "" {
					continue
				}
				select {
				case out <- hint:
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

// proactiveSpeechExperimentEnabled is the single isolated experiment gate for
// Stage 2+ proactive speech scheduling (ptone/scion#12549). It reuses
// hub.voice_mode as the sole Voice experiment so swapping it later is a
// one-line change if an exception switch is ever requested.
func proactiveSpeechExperimentEnabled(s *Server) bool {
	return s != nil && s.experimentEnabled(experiments.VoiceMode)
}

func subscribeVoiceProactiveWakes(s *Server, ownerUserID string) (<-chan hubvoice.ProactiveWakeEvent, func()) {
	if s == nil || s.events == nil || ownerUserID == "" {
		return nil, func() {}
	}
	subject := "user." + ownerUserID + ".voice.proactive"
	rawCh, unsub := s.events.Subscribe(subject)
	out := make(chan hubvoice.ProactiveWakeEvent, 32)
	done := make(chan struct{})
	var closeOnce sync.Once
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
				var wake hubvoice.ProactiveWakeEvent
				if err := json.Unmarshal(evt.Data, &wake); err != nil || wake.Kind == "" {
					continue
				}
				select {
				case out <- wake:
				case <-done:
					return
				}
			}
		}
	}()
	return out, func() {
		closeOnce.Do(func() {
			close(done)
		})
		unsub()
	}
}

func pruneVoiceContinuity(ctx context.Context, s *Server) {
	if ps := proactiveStoreFrom(s.store); ps != nil {
		_, _ = ps.PruneRateEvents(ctx, time.Now().UTC())
	}
	st := voiceContinuityStoreFromServer(s)
	if st == nil {
		return
	}
	counts, err := st.PruneVoiceContinuity(ctx, time.Now().UTC(), store.DefaultDelegateSettledReplyRetention)
	if err != nil {
		slog.WarnContext(ctx, "voice continuity retention prune failed", "error", err)
		return
	}
	if counts.Continuations+counts.SendIntents+counts.PlaybackAttempts > 0 {
		slog.InfoContext(ctx, "voice continuity retention prune completed",
			"continuations_deleted", counts.Continuations,
			"send_intents_deleted", counts.SendIntents,
			"playback_attempts_deleted", counts.PlaybackAttempts,
		)
	}
}

func clearOwnerVoiceContinuity(ctx context.Context, s *Server, userID string) {
	if userID == "" {
		return
	}
	st := voiceContinuityStoreFromServer(s)
	if st == nil {
		return
	}
	if err := st.ClearOwnerVoiceContinuity(ctx, userID); err != nil {
		slog.WarnContext(ctx, "failed to clear owner voice continuity on revocation/suspension",
			"user_id", userID,
			"error", err,
		)
	}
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

func (d voiceAdminDeps) HasReplyRendererSystemSecret(ctx context.Context, provider string) bool {
	return hasVoiceReplyRendererSystemSecret(ctx, d.s, provider)
}

func (d voiceAdminDeps) SetReplyRendererSystemSecret(ctx context.Context, provider, value string) error {
	userID := ""
	if caller := GetUserIdentityFromContext(ctx); caller != nil {
		userID = caller.ID()
	}
	return setVoiceReplyRendererSystemSecret(ctx, d.s, provider, value, userID)
}

func (d voiceAdminDeps) DeleteReplyRendererSystemSecret(ctx context.Context, provider string) error {
	return deleteVoiceReplyRendererSystemSecret(ctx, d.s, provider)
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

func (d voiceAdminDeps) ReplyRendererExperimentEnabled() bool {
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

func (s *Server) handleVoiceContinuity(w http.ResponseWriter, r *http.Request) {
	s.voiceArea().ServeContinuityHTTP(w, r)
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

// ---------------------------------------------------------------------------
// Voice Mode Proactive Updates (ptone/scion#12549)
// ---------------------------------------------------------------------------

type voiceProactiveStoreProvider interface {
	VoiceProactive() *entadapter.VoiceProactiveStore
}

func proactiveStoreFrom(st store.Store) hubvoice.ProactiveStore {
	if p, ok := st.(voiceProactiveStoreProvider); ok {
		return p.VoiceProactive()
	}
	return nil
}

type voiceProactiveDeps struct {
	s *Server
}

var _ hubvoice.ProactiveDeps = voiceProactiveDeps{}

func (d voiceProactiveDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

func (d voiceProactiveDeps) Store() hubvoice.ProactiveStore {
	return proactiveStoreFrom(d.s.store)
}

func (d voiceProactiveDeps) WithTx(ctx context.Context, fn func(txStore store.Store, txProactive hubvoice.ProactiveStore) error) error {
	return d.s.store.WithTx(ctx, func(tx store.Store) error {
		ps := proactiveStoreFrom(tx)
		if ps == nil {
			return errors.New("proactive store unavailable in transaction")
		}
		return fn(tx, ps)
	})
}

func (d voiceProactiveDeps) AdmitUserRequest(r *http.Request) hubvoice.AdmitResult {
	return voiceDeps(d).AdmitRequest(r)
}

func (d voiceProactiveDeps) CheckOrigin(r *http.Request) bool {
	return checkVoiceOrigin(r)
}

func (d voiceProactiveDeps) PublishWake(_ context.Context, ownerUserID string, evt hubvoice.ProactiveWakeEvent) {
	if d.s.events == nil || ownerUserID == "" {
		return
	}
	d.s.events.PublishRaw("user."+ownerUserID+".voice.proactive", evt)
}

func (d voiceProactiveDeps) CheckAgentCanMessageUser(ctx context.Context, agent *store.Agent, userID string) (bool, error) {
	if agent == nil || !agent.DeletedAt.IsZero() || agent.ProjectID == "" || d.s.authzService == nil {
		return false, nil
	}
	u, err := d.s.store.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if u.Status != store.UserStatusActive || !u.IsHumanKind() || d.s.isTransportIdentity(u.Email) {
		return false, nil
	}
	if err := d.s.visitorRecipientRefusal(ctx, agent, u); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	proj, err := d.s.store.GetProject(ctx, agent.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	ownerIdent := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "")
	if !d.s.authzService.CheckAccess(ctx, ownerIdent, projectResource(proj), ActionRead).Allowed {
		return false, nil
	}
	return true, nil
}

func (d voiceProactiveDeps) VerifyPendingDecision(ctx context.Context, decisionID, projectID, senderAgentID, conversationID, ownerUserID string) (bool, error) {
	dec, err := d.s.store.GetDecision(ctx, decisionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if dec.Status != store.DecisionStatusPending {
		return false, nil
	}
	if dec.ProjectID != projectID {
		return false, nil
	}
	if senderAgentID != "" && dec.AskerAgentID != senderAgentID {
		return false, nil
	}
	if dec.ConversationID != "" {
		conv, convErr := d.s.store.GetConversation(ctx, dec.ConversationID)
		if convErr != nil {
			if errors.Is(convErr, store.ErrNotFound) {
				return false, nil
			}
			return false, convErr
		}
		if conv.DeletedAt != nil && !conv.DeletedAt.IsZero() {
			return false, nil
		}
		if conv.Kind == "direct" && strings.HasPrefix(conv.ExternalRef, "dm:") {
			kA, idA, kB, idB, parseErr := messages.ParseDMKey(conv.ExternalRef)
			isParticipant := (kA == "user" && idA == ownerUserID) || (kB == "user" && idB == ownerUserID)
			if parseErr != nil || !isParticipant {
				return false, nil
			}
		} else if conversationID != "" && dec.ConversationID != conversationID && conv.ProjectID != nil && *conv.ProjectID != projectID {
			return false, nil
		}
	}
	u, err := d.s.store.GetUser(ctx, ownerUserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if u.Status != store.UserStatusActive {
		return false, nil
	}
	proj, err := d.s.store.GetProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	ownerIdent := NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "")
	if !d.s.authzService.CheckAccess(ctx, ownerIdent, projectResource(proj), ActionRead).Allowed {
		return false, nil
	}
	return true, nil
}

func (d voiceProactiveDeps) EnsurePersonalDelegate(ctx context.Context, ownerUserID string) (*store.PersonalDelegate, error) {
	return d.s.store.GetOrCreatePersonalDelegate(ctx, ownerUserID)
}

func (d voiceProactiveDeps) VerifyUpdateSourceAccess(ctx context.Context, snap hubvoice.AuthSnapshot, u *store.VoiceProactiveUpdate) (hubvoice.SourceAccessResult, error) {
	if u == nil || u.OwnerUserID != snap.UserID {
		return hubvoice.SourceAccessResult{Allowed: false}, nil
	}
	caller, ok := snap.Identity.(Identity)
	if !ok || caller == nil {
		return hubvoice.SourceAccessResult{Allowed: false}, nil
	}
	if u.SourceMessageID == "" || u.SourceConversationID == "" || u.ProjectID == "" || u.SenderAgentID == "" {
		return hubvoice.SourceAccessResult{Allowed: false}, nil
	}
	msg, err := d.s.store.GetMessage(ctx, u.SourceMessageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return hubvoice.SourceAccessResult{Allowed: false}, nil
		}
		return hubvoice.SourceAccessResult{Allowed: false}, err
	}
	if msg == nil ||
		msg.ConversationID == "" || msg.ConversationID != u.SourceConversationID ||
		msg.RecipientID != u.OwnerUserID ||
		msg.SenderID != u.SenderAgentID ||
		msg.ProjectID != u.ProjectID {
		return hubvoice.SourceAccessResult{Allowed: false}, nil
	}
	proj, err := d.s.store.GetProject(ctx, u.ProjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return hubvoice.SourceAccessResult{Allowed: false}, nil
		}
		return hubvoice.SourceAccessResult{Allowed: false}, err
	}
	if !d.s.authzService.CheckAccess(ctx, caller, projectResource(proj), ActionRead).Allowed {
		return hubvoice.SourceAccessResult{Allowed: false}, nil
	}
	conv, err := d.s.store.GetConversation(ctx, u.SourceConversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return hubvoice.SourceAccessResult{Allowed: false}, nil
		}
		return hubvoice.SourceAccessResult{Allowed: false}, err
	}
	if conv.DeletedAt != nil && !conv.DeletedAt.IsZero() {
		return hubvoice.SourceAccessResult{Allowed: false}, nil
	}
	if conv.Kind == "direct" && strings.HasPrefix(conv.ExternalRef, "dm:") {
		kA, idA, kB, idB, parseErr := messages.ParseDMKey(conv.ExternalRef)
		isParticipant := (kA == "user" && idA == snap.UserID) || (kB == "user" && idB == snap.UserID)
		if parseErr != nil || !isParticipant {
			return hubvoice.SourceAccessResult{Allowed: false}, nil
		}
	}

	res := hubvoice.SourceAccessResult{
		Allowed:         true,
		SenderAgentSlug: u.SenderAgentSlug,
		ProjectSlug:     proj.Slug,
	}
	if ag, agErr := d.s.store.GetAgent(ctx, u.SenderAgentID); agErr == nil && ag != nil && ag.Slug != "" {
		res.SenderAgentSlug = ag.Slug
	}
	if u.DecisionID != "" {
		dec, decErr := d.s.store.GetDecision(ctx, u.DecisionID)
		if decErr != nil {
			if errors.Is(decErr, store.ErrNotFound) {
				return hubvoice.SourceAccessResult{Allowed: false}, nil
			}
			return hubvoice.SourceAccessResult{Allowed: false}, decErr
		}
		res.DecisionStatus = dec.Status
	}
	// Production has no persisted per-message sensitivity or full-body
	// disclosure policy on store.Message yet; an unset Sensitive bool is not
	// evidence of full-body permission. Leave FullBodyAuthorized false and
	// SourceMessageBody empty unless a positive policy explicitly authorizes
	// full-body use, preserving only the existing authorized preview.
	if res.FullBodyAuthorized && !res.Sensitive {
		res.SourceMessageBody = msg.Msg
	}
	if srcView, srcOK := resolveAuthorizedSourceRef(ctx, d.s, caller, msg); srcOK && srcView != nil {
		res.SourceRef = srcView
	}
	return res, nil
}

func handleAgentProactiveEligibilityCore(s *Server, w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	agentIdent := GetAgentIdentityFromContext(ctx)
	if agentIdent == nil {
		Unauthorized(w)
		return
	}
	if agentIdent.ID() != id {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, "Agents can only check proactive eligibility as themselves", nil)
		return
	}
	if !s.experimentEnabled(experiments.VoiceMode) {
		writeError(w, http.StatusNotFound, ErrCodeExperimentDisabled, "Voice mode is not enabled on this hub", nil)
		return
	}
	var req hubvoice.ProactiveEligibilityRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	agent, err := s.store.GetAgent(ctx, id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	svc := hubvoice.NewProactiveService(voiceProactiveDeps{s})
	eligible, err := svc.CheckEligibility(ctx, agent, req.Recipient, req.Category)
	if err != nil {
		switch {
		case errors.Is(err, hubvoice.ErrProactiveExperimentDisabled):
			writeError(w, http.StatusNotFound, ErrCodeExperimentDisabled, "Voice mode is not enabled on this hub", nil)
		case errors.Is(err, hubvoice.ErrProactiveAddrMalformed):
			writeError(w, http.StatusBadRequest, ErrCodeAddrMalformed, "recipient must be voice-delegate:<user-id> with a valid UUID", nil)
		case errors.Is(err, hubvoice.ErrProactiveInvalidInput):
			ValidationError(w, err.Error(), nil)
		default:
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to evaluate proactive eligibility", nil)
		}
		return
	}
	writeJSON(w, http.StatusOK, hubvoice.ProactiveEligibilityResponse{Eligible: eligible})
}

func resolveProactiveOutboundRouting(
	ctx context.Context,
	s *Server,
	w http.ResponseWriter,
	req *OutboundMessageRequest,
	agent *store.Agent,
) (*routingResult, error) {
	ownerID, err := hubvoice.ParseProactiveRecipient(req.Recipient)
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeAddrMalformed,
			"voice-delegate recipient must be voice-delegate:<user-id> with a valid UUID", nil)
		return nil, err
	}
	if !s.experimentEnabled(experiments.VoiceMode) {
		writeError(w, http.StatusNotFound, ErrCodeExperimentDisabled,
			"Voice mode is not enabled on this hub", nil)
		return nil, hubvoice.ErrProactiveExperimentDisabled
	}
	cleanUpdate, err := hubvoice.ValidateProactiveInput(req.Update)
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return nil, err
	}

	deps := voiceProactiveDeps{s}
	canMsg, err := deps.CheckAgentCanMessageUser(ctx, agent, ownerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to verify proactive recipient", nil)
		return nil, err
	}
	if !canMsg {
		writeError(w, http.StatusForbidden, "proactive_ineligible", "recipient is not eligible for proactive updates", nil)
		return nil, hubvoice.ErrProactiveIneligible
	}
	prefs, err := deps.Store().GetPreferences(ctx, ownerID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to load proactive preferences", nil)
		return nil, err
	}
	if !hubvoice.EvaluatePreferencesEligibility(prefs, agent, cleanUpdate.Kind) {
		writeError(w, http.StatusForbidden, "proactive_ineligible", "recipient is not eligible for proactive updates", nil)
		return nil, hubvoice.ErrProactiveIneligible
	}
	if cleanUpdate.Kind == store.VoiceProactiveCategoryDecision {
		ok, decErr := deps.VerifyPendingDecision(ctx, cleanUpdate.DecisionID, agent.ProjectID, agent.ID, "", ownerID)
		if decErr != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to verify decision reference", nil)
			return nil, decErr
		}
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_decision", "decision_id does not reference a pending authorized decision", nil)
			return nil, hubvoice.ErrProactiveInvalidDecision
		}
	}

	u, err := s.store.GetUser(ctx, ownerID)
	if err != nil {
		writeError(w, http.StatusForbidden, "proactive_ineligible", "recipient is not eligible for proactive updates", nil)
		return nil, hubvoice.ErrProactiveIneligible
	}

	// Resolve or create the ordinary user-addressed direct conversation only
	// after all eligibility, preference, and decision checks succeed (zero-write
	// invariant on any refusal).
	extRef, kind, projID, deriveErr := messaging.DeriveConversationKey(messaging.KeyInputs{
		ProjectID:     agent.ProjectID,
		SenderKind:    "agent",
		SenderID:      agent.ID,
		RecipientKind: "user",
		RecipientID:   u.ID,
	})
	if deriveErr != nil {
		writeError(w, http.StatusConflict, ErrCodeConversationNotResolved, "conversation key derivation failed: "+deriveErr.Error(), nil)
		return nil, deriveErr
	}
	// Validate reply_to_message_id (same-conversation or authorized cross-conv
	// source reference) BEFORE ResolveOrCreateConversationByKey so any refusal
	// leaves zero conversation rows behind (ptone/scion#13359).
	var (
		replyRefPrevalidated bool
		sameConvReplyToID    string
		sourceConvID         string
		sourceMsgID          string
	)
	if rawReplyTo := strings.TrimSpace(req.ReplyToMessageID); rawReplyTo != "" {
		existingConvID := ""
		if existingConv, lookupErr := s.store.GetConversationByExternalRef(ctx, "native", extRef); lookupErr == nil && existingConv != nil {
			existingConvID = existingConv.ID
		}
		var refOK bool
		sameConvReplyToID, sourceConvID, sourceMsgID, refOK = resolveOutboundReplyReference(
			ctx, s, w, deliveryProactiveUpdate, existingConvID, "", u.ID, agent, rawReplyTo,
		)
		if !refOK {
			return nil, errors.New("proactive reply_to_message_id validation failed")
		}
		replyRefPrevalidated = true
	}

	var keyOpts []messaging.ConversationByKeyOption
	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()
	if wcs != nil {
		keyOpts = append(keyOpts, messaging.WithKeyTopicLookup(wcs))
	}
	keyOpts = append(keyOpts, messaging.WithParticipants(s.store))
	convResult, convErr := messaging.ResolveOrCreateConversationByKey(ctx, s.store, s.messageLog, extRef, kind, projID, keyOpts...)
	if convErr != nil {
		s.messageLog.Error("proactive update conversation resolution failed", "agent_id", agent.ID, "owner_user_id", u.ID, "error", convErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to resolve conversation for proactive update", nil)
		return nil, convErr
	}

	return &routingResult{
		Recipient:             "user:" + userAddressName(u),
		RecipientID:           u.ID,
		ConversationID:        convResult.ConversationID,
		ConvResult:            convResult,
		Channel:               "web",
		ThreadID:              extRef,
		DeliveryPath:          deliveryProactiveUpdate,
		UserResolved:          true,
		ExplicitUserRecipient: true,
		ProactiveOwnerUserID:  u.ID,
		ReplyRefPrevalidated:  replyRefPrevalidated,
		SameConvReplyToID:     sameConvReplyToID,
		SourceConversationID:  sourceConvID,
		SourceMessageID:       sourceMsgID,
	}, nil
}

func deliverProactiveUpdateCore(
	ctx context.Context,
	s *Server,
	w http.ResponseWriter,
	agent *store.Agent,
	req *OutboundMessageRequest,
	result *routingResult,
	storeMsg *store.Message,
) (*hubvoice.SubmitUpdateResult, bool) {
	projectSlug := ""
	if agent.ProjectID != "" {
		if proj, err := s.store.GetProject(ctx, agent.ProjectID); err == nil && proj != nil {
			projectSlug = proj.Slug
		}
	}
	svc := hubvoice.NewProactiveService(voiceProactiveDeps{s})
	subRes, err := svc.SubmitUpdate(ctx, hubvoice.SubmitUpdateInput{
		OwnerUserID:    result.ProactiveOwnerUserID,
		Agent:          agent,
		ProjectSlug:    projectSlug,
		ConversationID: result.ConversationID,
		StoreMsg:       storeMsg,
		Update:         req.Update,
	})
	if err != nil {
		switch {
		case errors.Is(err, hubvoice.ErrProactiveExperimentDisabled):
			writeError(w, http.StatusNotFound, ErrCodeExperimentDisabled, "Voice mode is not enabled on this hub", nil)
		case errors.Is(err, hubvoice.ErrProactiveIneligible):
			writeError(w, http.StatusForbidden, "proactive_ineligible", "recipient is not eligible for proactive updates", nil)
		case errors.Is(err, hubvoice.ErrProactiveInvalidDecision):
			writeError(w, http.StatusBadRequest, "invalid_decision", "decision_id does not reference a pending authorized decision", nil)
		case errors.Is(err, hubvoice.ErrProactiveInvalidInput):
			ValidationError(w, err.Error(), nil)
		case errors.Is(err, store.ErrStaleTopicRevision):
			writeError(w, http.StatusConflict, "stale_topic_revision", "previous_revision does not match current topic revision", nil)
		case errors.Is(err, store.ErrIllegalTopicTransition):
			writeError(w, http.StatusConflict, "illegal_topic_transition", "topic state transition is not permitted", nil)
		default:
			s.messageLog.Error("Failed to record proactive update", "agent_id", agent.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to record proactive update", nil)
		}
		return nil, false
	}
	return subRes, true
}

func (s *Server) handleVoiceProactivePreferences(w http.ResponseWriter, r *http.Request) {
	hubvoice.NewProactiveHTTPHandler(voiceProactiveDeps{s}).HandlePreferences(w, r)
}

func (s *Server) handleVoiceProactiveDevice(w http.ResponseWriter, r *http.Request) {
	hubvoice.NewProactiveHTTPHandler(voiceProactiveDeps{s}).HandleDevicePermission(w, r)
}

func (s *Server) handleVoiceUpdatesList(w http.ResponseWriter, r *http.Request) {
	hubvoice.NewProactiveHTTPHandler(voiceProactiveDeps{s}).HandleListUpdates(w, r)
}

func (s *Server) handleVoiceUpdateAction(w http.ResponseWriter, r *http.Request) {
	hubvoice.NewProactiveHTTPHandler(voiceProactiveDeps{s}).HandleUpdateAction(w, r)
}

func (s *Server) handleAgentProactiveEligibility(w http.ResponseWriter, r *http.Request, id string) {
	handleAgentProactiveEligibilityCore(s, w, r, id)
}

func toVoiceProtoSourceRef(v *sourceref.View) *voiceproto.SourceRefView {
	if v == nil {
		return nil
	}
	return &voiceproto.SourceRefView{
		ConversationID:   v.ConversationID,
		MessageID:        v.MessageID,
		ConversationKind: v.ConversationKind,
		ConversationKey:  v.ConversationKey,
		ProjectID:        v.ProjectID,
		ProjectSlug:      v.ProjectSlug,
		ConversationName: v.ConversationName,
		SenderName:       v.SenderName,
		CreatedAt:        v.CreatedAt.UTC().Format(time.RFC3339),
		Permalink:        v.Permalink,
		Excerpt:          v.Excerpt,
	}
}

// resolveAuthorizedSourceRef resolves a Live message's cross-conversation
// source reference for the live human caller, failing closed on any missing
// row, conversation mismatch, soft-delete, non-native conversation, or revoked
// read permission (ptone/scion#13359).
func resolveAuthorizedSourceRef(ctx context.Context, s *Server, caller Identity, liveMsg *store.Message) (*sourceref.View, bool) {
	if s == nil || s.store == nil || caller == nil || liveMsg == nil {
		return nil, false
	}
	if liveMsg.SourceConversationID == "" || liveMsg.SourceMessageID == "" {
		return nil, false
	}
	if _, err := uuid.Parse(liveMsg.SourceConversationID); err != nil {
		return nil, false
	}
	if _, err := uuid.Parse(liveMsg.SourceMessageID); err != nil {
		return nil, false
	}

	sourceMsg, err := s.store.GetMessage(ctx, liveMsg.SourceMessageID)
	if err != nil || sourceMsg == nil {
		return nil, false
	}
	// Prove target conversation match to defend against row mismatch.
	if sourceMsg.ConversationID == "" || sourceMsg.ConversationID != liveMsg.SourceConversationID {
		return nil, false
	}

	sourceConv, err := s.store.GetConversation(ctx, liveMsg.SourceConversationID)
	if err != nil || sourceConv == nil {
		return nil, false
	}
	convKind, convKey, threadProjID, nativeOK := deriveNativeSourceChatKey(sourceConv)
	if !nativeOK {
		return nil, false
	}

	// Live re-authorization with the caller's actual Identity (preserving
	// *ScopedUserIdentity / UAT scopes and view_as_member session mode).
	if !s.canUserReadMessage(ctx, caller, sourceMsg) {
		return nil, false
	}
	if token, isScoped := caller.(*ScopedUserIdentity); isScoped {
		check := s.newSelfScopeCheck(ctx, token, permInboxRead)
		tokOK, tokErr := s.tokenMayReadConversation(ctx, token, check, sourceConv)
		if tokErr != nil || !tokOK {
			return nil, false
		}
	}

	s.mu.RLock()
	wcs := s.webChatStore
	s.mu.RUnlock()

	var (
		projectID        string
		projectSlug      string
		conversationName string
		permalink        string
	)
	if convKind == sourceref.KindThread {
		projectID = threadProjID
		if proj, pErr := s.store.GetProject(ctx, projectID); pErr == nil && proj != nil {
			projectSlug = proj.Slug
		}
		if wcs != nil {
			if topic, tErr := wcs.GetTopic(ctx, convKey); tErr == nil && topic != nil && strings.TrimSpace(topic.Name) != "" {
				conversationName = strings.TrimSpace(topic.Name)
			}
		}
		if conversationName == "" {
			conversationName = strings.TrimSpace(sourceConv.DisplayName)
		}
		if conversationName == "" {
			conversationName = convKey
		}
		permalink = sourceref.ThreadPermalink(projectID, convKey, sourceMsg.ID)
	} else {
		// Direct message: derive peer label and optional agent project.
		kA, idA, kB, idB, parseErr := messages.ParseDMKey(convKey)
		if parseErr != nil {
			return nil, false
		}
		peerKind, peerID := kA, idA
		if kA == caller.Type() && idA == caller.ID() {
			peerKind, peerID = kB, idB
		}
		switch {
		case !canonicalStarID(peerID):
			conversationName = starKindLabel(peerKind)
		case peerKind == "user":
			u, _ := s.store.GetUser(ctx, peerID)
			conversationName = starUserLabel(u)
		case peerKind == "agent":
			var ag *store.Agent
			if agents, aErr := s.store.GetAgentsByIDsIncludingDeleted(ctx, []string{peerID}); aErr == nil {
				ag = agents[peerID]
			}
			conversationName = starAgentLabel(ag)
			if ag != nil && ag.ProjectID != "" {
				if proj, pErr := s.store.GetProject(ctx, ag.ProjectID); pErr == nil && proj != nil {
					projectID = proj.ID
					projectSlug = proj.Slug
				}
			}
		default:
			conversationName = starLabelDM
		}
		permalink = sourceref.DMPermalink(convKey, sourceMsg.ID)
	}

	// Derive sender display label using the same rules as handlers_chat_stars.go.
	senderKind := starSenderKind(sourceMsg.Sender)
	var senderName string
	switch {
	case senderKind == "":
		senderName = starLabelSomeone
	case !canonicalStarID(sourceMsg.SenderID):
		senderName = starKindLabel(senderKind)
	case senderKind == "user":
		u, _ := s.store.GetUser(ctx, sourceMsg.SenderID)
		senderName = starUserLabel(u)
	default:
		var ag *store.Agent
		if agents, aErr := s.store.GetAgentsByIDsIncludingDeleted(ctx, []string{sourceMsg.SenderID}); aErr == nil {
			ag = agents[sourceMsg.SenderID]
		}
		senderName = starAgentLabel(ag)
	}

	return &sourceref.View{
		ConversationID:   sourceConv.ID,
		MessageID:        sourceMsg.ID,
		ConversationKind: convKind,
		ConversationKey:  convKey,
		ProjectID:        projectID,
		ProjectSlug:      projectSlug,
		ConversationName: conversationName,
		SenderName:       senderName,
		CreatedAt:        sourceMsg.CreatedAt.UTC(),
		Permalink:        permalink,
		Excerpt:          sourceref.BuildExcerpt(sourceMsg.Msg),
	}, true
}

type voiceSourceRefDeps struct {
	s *Server
}

var _ hubvoice.SourceRefDeps = voiceSourceRefDeps{}

func (d voiceSourceRefDeps) ExperimentEnabled() bool {
	return d.s.experimentEnabled(experiments.VoiceMode)
}

func (d voiceSourceRefDeps) AdmitUserRequest(r *http.Request) hubvoice.AdmitResult {
	return voiceProactiveDeps(d).AdmitUserRequest(r)
}

func (d voiceSourceRefDeps) ResolveAuthorizedSourceRefForLiveMessage(ctx context.Context, snap hubvoice.AuthSnapshot, liveMessageID string) (*sourceref.View, bool) {
	if d.s == nil || d.s.store == nil || snap.UserID == "" || liveMessageID == "" {
		return nil, false
	}
	caller, ok := snap.Identity.(Identity)
	if !ok || caller == nil {
		return nil, false
	}
	liveMsg, err := d.s.store.GetMessage(ctx, liveMessageID)
	if err != nil || liveMsg == nil || liveMsg.ID != liveMessageID {
		return nil, false
	}
	if liveMsg.SourceConversationID == "" || liveMsg.SourceMessageID == "" {
		return nil, false
	}

	// Verify caller is authorized to access liveMsg as an admitted Live item.
	// Covered-DM admission is intentionally kept off until ptone/scion#13355.
	admitted := false

	// 1. Personal delegate DM reply (deliveryDelegateDirect).
	if del, delErr := d.s.store.GetPersonalDelegateByOwner(ctx, snap.UserID); delErr == nil && del != nil {
		delegatePrincipal := hubdelegate.PrincipalKind + ":" + del.ID
		if liveMsg.RecipientID == del.ID && liveMsg.Recipient == delegatePrincipal &&
			strings.HasPrefix(liveMsg.Sender, "agent:") && liveMsg.SenderID != "" {
			if senderAgent, agErr := d.s.store.GetAgent(ctx, liveMsg.SenderID); agErr == nil &&
				senderAgent != nil && senderAgent.DeletedAt.IsZero() && liveMsg.ProjectID == senderAgent.ProjectID {
				svc := d.s.authorizeSvc()
				if allowed, _ := svc.AuthorizeUserToAgent(ctx, caller, senderAgent); allowed {
					admitted = true
				}
			}
		}
	}

	// 2. Proactive update backing message (deliveryProactiveUpdate).
	if !admitted {
		if p, hasProactive := d.s.store.(voiceProactiveStoreProvider); hasProactive {
			if ps := p.VoiceProactive(); ps != nil {
				if upd, uErr := ps.GetUpdateBySourceMessageID(ctx, snap.UserID, liveMsg.ID); uErr == nil && upd != nil {
					if access, vErr := voiceProactiveDeps(d).VerifyUpdateSourceAccess(ctx, snap, upd); vErr == nil && access.Allowed {
						admitted = true
					}
				}
			}
		}
	}

	if !admitted {
		return nil, false
	}
	return resolveAuthorizedSourceRef(ctx, d.s, caller, liveMsg)
}

func newVoiceSourceRefHandler(s *Server) *hubvoice.SourceRefHTTPHandler {
	return hubvoice.NewSourceRefHTTPHandler(voiceSourceRefDeps{s})
}

type voiceMemoryDeps struct {
	s *Server
}

var _ hubvoice.MemoryHandlerDeps = voiceMemoryDeps{}

func newVoiceMemoryHandler(s *Server) *hubvoice.MemoryHandler {
	return hubvoice.NewMemoryHandler(voiceMemoryDeps{s: s})
}

func (d voiceMemoryDeps) Store() hubvoice.MemoryStore {
	if d.s == nil {
		return nil
	}
	if d.s.voiceMemoryStore != nil {
		return d.s.voiceMemoryStore
	}
	if cs, ok := d.s.store.(*entadapter.CompositeStore); ok && cs != nil {
		return cs.VoiceMemory()
	}
	d.s.mu.RLock()
	client := d.s.entClient
	d.s.mu.RUnlock()
	if client != nil {
		return entadapter.NewVoiceMemoryStore(client)
	}
	return nil
}

func (d voiceMemoryDeps) MemoryExperimentEnabled() bool {
	if d.s == nil {
		return false
	}
	return d.s.experimentEnabled(experiments.VoiceMode)
}

func (d voiceMemoryDeps) AdmitUserRequest(r *http.Request) hubvoice.AdmitResult {
	return voiceDeps(d).AdmitRequest(r)
}

func (d voiceMemoryDeps) CheckOrigin(r *http.Request) bool {
	return checkVoiceOrigin(r)
}

func (d voiceMemoryDeps) RejectTestAdminWrite(w http.ResponseWriter, r *http.Request) bool {
	return voiceAdminDeps(d).RejectTestAdminWrite(w, r)
}

func (d voiceMemoryDeps) AuditActor(r *http.Request, ownerUserID string) voicememory.AuditActor {
	rec := &store.MutationAuditRecord{}
	auditActorFromContext(r.Context()).ApplyActor(rec)
	principalKind := rec.ActorPrincipalKind
	principalID := rec.ActorPrincipalID
	if principalKind == "" {
		principalKind = "user"
	}
	if principalID == "" {
		principalID = ownerUserID
	}
	return voicememory.AuditActor{
		PrincipalKind:  principalKind,
		PrincipalID:    principalID,
		CredentialID:   rec.ActorCredentialID,
		CredentialType: rec.ActorCredentialType,
		CorrelationID:  rec.CorrelationID,
		ExecutorKind:   "http",
		ExecutorID:     "voice-memory",
	}
}

func (d voiceMemoryDeps) CheckProjectRead(ctx context.Context, r *http.Request, projectID string) (bool, string) {
	if d.s == nil || d.s.store == nil || d.s.authzService == nil {
		return false, ""
	}
	caller := GetIdentityFromContext(r.Context())
	if isNilIdentity(caller) {
		return false, ""
	}
	proj, err := d.s.store.GetProject(ctx, projectID)
	if err != nil || proj == nil {
		return false, ""
	}
	if !d.s.authzService.CheckAccess(ctx, caller, projectResource(proj), ActionRead).Allowed {
		return false, ""
	}
	label := proj.Name
	if label == "" {
		label = proj.Slug
	}
	return true, label
}

func (d voiceMemoryDeps) CheckAgentRead(ctx context.Context, r *http.Request, agentID string) (bool, string) {
	if d.s == nil || d.s.store == nil || d.s.authzService == nil {
		return false, ""
	}
	caller := GetIdentityFromContext(r.Context())
	if isNilIdentity(caller) {
		return false, ""
	}
	ag, err := d.s.store.GetAgent(ctx, agentID)
	if err != nil || ag == nil || !ag.DeletedAt.IsZero() {
		return false, ""
	}
	svc := d.s.authorizeSvc()
	if allowed, _ := svc.AuthorizeUserToAgent(ctx, caller, ag); !allowed {
		return false, ""
	}
	if !d.s.authzService.CheckAccess(ctx, caller, agentResource(ag), ActionRead).Allowed {
		return false, ""
	}
	label := ag.Name
	if label == "" {
		label = ag.Slug
	}
	return true, label
}

func (d voiceMemoryDeps) ProposalVerifier() hubvoice.ProposalVerifier {
	if d.s == nil {
		return nil
	}
	if d.s.voiceMemoryProposalVerifier != nil {
		return d.s.voiceMemoryProposalVerifier
	}
	if d.s.voiceHandler != nil {
		return d.s.voiceHandler.Registry()
	}
	return nil
}

func (d voiceMemoryDeps) PublishMemoryChanged(ctx context.Context, ownerUserID string, memoryVersion int64, reason string) {
	if d.s == nil || d.s.events == nil {
		return
	}
	d.s.events.PublishVoiceMemoryChanged(ctx, ownerUserID, memoryVersion, reason)
}

func (d voiceMemoryDeps) EmitAuditEvent(r *http.Request, evt hubvoice.MemoryAuditEvent) {
	attrs := []any{
		"schema_version", auditevent.SchemaVersion,
		"phase", auditevent.PhaseCommit,
		"outcome", auditevent.OutcomeSucceeded,
		"severity", auditevent.SeverityInfo,
		"action", evt.Action,
		"actor", auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: evt.OwnerUserID},
		"request", auditevent.RequestRef{Method: r.Method, Route: r.Pattern, Surface: "voice-memory"},
		"target_id", evt.TargetID,
		"memory_version", evt.MemoryVersion,
	}
	if evt.Scope != "" {
		attrs = append(attrs, "scope", evt.Scope)
	}
	if evt.Kind != "" {
		attrs = append(attrs, "kind", evt.Kind)
	}
	if evt.Revision > 0 {
		attrs = append(attrs, "revision", evt.Revision)
	}
	if evt.DeletedCount > 0 {
		attrs = append(attrs, "deleted_count", evt.DeletedCount)
	}
	if evt.Paused != nil {
		attrs = append(attrs, "paused", *evt.Paused)
	}
	slog.InfoContext(r.Context(), auditevent.EventName, attrs...)
}

func (d voiceMemoryDeps) Now() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// voiceDebugDeps backs the owner-only Voice debug transcript endpoints
// (ptone/scion#12597). Capture is gated by hub.voice_mode AND
// hub.voice_debug_transcript, both default off.
type voiceDebugDeps struct {
	s *Server
}

var (
	_ hubvoice.DebugTranscriptDeps = voiceDebugDeps{}
	_ hubvoice.DebugCaptureDeps    = voiceDeps{}
)

func newVoiceDebugTranscriptHandler(s *Server) *hubvoice.DebugTranscriptHandler {
	return hubvoice.NewDebugTranscriptHandler(voiceDebugDeps{s: s})
}

func (s *Server) voiceDebugGateEnabled() bool {
	return s != nil && s.experimentEnabled(experiments.VoiceMode) && s.experimentEnabled(experiments.VoiceDebugTranscript)
}

func (s *Server) voiceDebugCaptureStore() *hubvoice.DebugCaptureStore {
	if s == nil {
		return nil
	}
	s.voiceDebugOnce.Do(func() {
		s.voiceDebugStore = hubvoice.NewDebugCaptureStore(hubvoice.DebugCaptureConfig{Gate: func() (bool, int64) {
			// The experiments revision revokes a capture on any later config change.
			return s.voiceDebugGateEnabled(), s.experimentsSnapshot().Revision
		}})
	})
	return s.voiceDebugStore
}

func (d voiceDebugDeps) DebugTranscriptGateEnabled() bool { return d.s.voiceDebugGateEnabled() }

func (d voiceDebugDeps) DebugCaptureStore() *hubvoice.DebugCaptureStore {
	return d.s.voiceDebugCaptureStore()
}

func (d voiceDebugDeps) AdmitUserRequest(r *http.Request) hubvoice.AdmitResult {
	return voiceDeps(d).AdmitRequest(r)
}

func (d voiceDebugDeps) CheckOrigin(r *http.Request) bool { return checkVoiceOrigin(r) }

func (d voiceDeps) DebugTranscriptGateEnabled() bool { return d.s.voiceDebugGateEnabled() }

func (d voiceDeps) DebugCaptureStore() *hubvoice.DebugCaptureStore {
	return d.s.voiceDebugCaptureStore()
}
